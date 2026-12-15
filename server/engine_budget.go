package server

import (
	"context"
	"fmt"
	"log"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/llmrec"
)

// Hierarchical run budgets (agent/budget.go), off unless an ARTEX_*_BUDGET_* env
// var is set. Every helper here is a no-op when budgetFor returns nil.

// budgetFor returns the task's budget ledger, created on first use from the env;
// nil when no budget is configured (passthrough).
func (e *Engine) budgetFor(taskID string) (*agent.BudgetLedger, error) {
	if v, ok := e.budgets.Load(taskID); ok {
		return v.(*agent.BudgetLedger), nil
	}
	created := agent.NewBudgetLedger(agent.BudgetsFor(e.taskBudgetConfig(taskID)))
	if err := e.seedBudget(taskID, created); err != nil {
		// Leave the cache empty so a later successful read can restore the total.
		log.Printf("[budget] task %s: %v", taskID, err)
		return nil, err
	}
	v, _ := e.budgets.LoadOrStore(taskID, created)
	return v.(*agent.BudgetLedger), nil
}

// taskBudgetConfig returns the task's per-task budget overrides, each 0 meaning
// "use the env default for that component" (BudgetsFor). It falls back to an
// all-zero config (pure env, identical to today) when the task is not resolvable:
// no manager, or a task that is not registered (e.g. unit tests that construct a
// bare *Task and meter it directly).
func (e *Engine) taskBudgetConfig(taskID string) agent.TaskBudgetConfig {
	if e == nil || e.m == nil {
		return agent.TaskBudgetConfig{}
	}
	t, ok := e.m.Task(taskID)
	if !ok || t == nil {
		return agent.TaskBudgetConfig{}
	}
	return agent.TaskBudgetConfig{
		TaskTokens:   t.TaskBudgetTokens,
		TaskTurns:    t.TaskBudgetTurns,
		IntentTokens: t.IntentBudgetTokens,
		IntentTurns:  t.IntentBudgetTurns,
	}
}

// RaiseTaskBudget raises the task's live budget ledger caps to the given absolute
// floors and clears any budget-induced forced wrap-up, so a settling-but-not-yet-
// terminal task can dispatch workers and plan again (mirrors the timeout revival
// clearing settle state). It builds a ledger when the task had no budget before
// (env unset and no prior per-task override). It rejects a floor below the
// current spend plus wrap-up reserve. The caller persists the new per-task budget
// to the DB; this updates the in-memory ledger that enforces it.
func (e *Engine) RaiseTaskBudget(t *Task, floors agent.BudgetFloors) error {
	if e == nil || t == nil {
		return nil
	}
	l, err := e.budgetFor(t.ID)
	if err != nil {
		return err
	}
	if l == nil {
		// No budget was configured. Build one from the floors (0 floors stay the
		// env default / Unlimited) and seed its spend from llm_usage so prior spend
		// still counts. Validate before caching so a rejected raise changes nothing.
		created := agent.NewBudgetLedger(agent.BudgetsFor(agent.TaskBudgetConfig{
			TaskTokens: floors.TaskTokens, TaskTurns: floors.TaskTurns,
			IntentTokens: floors.IntentTokens, IntentTurns: floors.IntentTurns,
		}))
		if created == nil {
			return nil // all floors zero and no env budget → still no budget
		}
		if err := e.seedBudget(t.ID, created); err != nil {
			return err
		}
		if _, err := created.Raise(floors); err != nil {
			return err
		}
		e.budgets.Store(t.ID, created)
		e.clearBudgetSettle(t)
		return nil
	}
	changed, err := l.Raise(floors)
	if err != nil {
		return err
	}
	if changed {
		e.clearBudgetSettle(t)
	}
	return nil
}

// clearBudgetSettle lifts a budget-induced forced wrap-up on a NON-terminal task:
// it clears the settling flag so the planner and workers leave their drop-wakeups
// / stop-claiming branches, and nudges the planner. The ledger's own wrap-up flag
// is cleared by BudgetLedger.Raise. The caller guarantees the task is not
// terminal; this never revives a terminal task (that is the goal-edit path).
func (e *Engine) clearBudgetSettle(t *Task) {
	if e == nil || t == nil {
		return
	}
	e.settling.Delete(t.ID)
	t.Notify()
}

// seedBudget rebuilds spent tokens and turns from llm_usage for every new
// ledger. budgetFor calls it on first use, and again after resetSettledRun or
// StopTask deletes the ledger in this same process. The in-memory sink runs
// before the row is inserted, so a call that happens after this seed is
// counted once. A nil ledger means no budget is configured and nothing is read.
// The restore does not rebuild per-worker averages, so the next worker estimate
// starts from the defaults until a worker finishes against this ledger.
func (e *Engine) seedBudget(taskID string, ledger *agent.BudgetLedger) error {
	if ledger == nil || e == nil || e.m == nil || e.m.pg == nil || taskID == "" {
		return nil
	}
	tokens, turns, err := e.m.pg.TaskLLMSpend(taskID)
	if err != nil {
		return fmt.Errorf("cannot restore spend from llm_usage: %w", err)
	}
	if tokens == 0 && turns == 0 {
		return nil
	}
	ledger.RestoreSpend(agent.Spend{Tokens: tokens, Turns: turns})
	log.Printf("[budget] task %s restored %d tokens / %d turns from llm_usage", taskID, tokens, turns)
	return nil
}

// budgetStop is the enforcement point of a planner round: it logs the remaining
// budget and, once no planner+worker cycle can be afforded any more, starts the
// forced wrap-up (exactly once: the settle sequence with the budget words) and
// returns the ledger used for the decision and whether the round must stop.
func (e *Engine) budgetStop(ctx context.Context, t *Task) (*agent.BudgetLedger, bool) {
	l, err := e.budgetFor(t.ID)
	if err != nil {
		return nil, true // unknown spend blocks this round without settling the task
	}
	if l == nil {
		return nil, false
	}
	st := l.State()
	log.Printf("[budget] task %s planner round: %s", t.ID, st.Line())
	if st.Plan {
		return l, false
	}
	if l.BeginWrapup() {
		log.Printf("[budget] task %s cannot afford another planner+worker cycle (planner estimate %d tokens / %d turns, worker estimate %d tokens / %d turns), forced wrap-up",
			t.ID, st.PlannerEstimate.Tokens, st.PlannerEstimate.Turns, st.Estimate.Tokens, st.Estimate.Turns)
		e.settleTask(ctx, t, true)
	}
	return l, true
}

// budgetRoundCtx attaches a planner round's budget (the one-line remaining
// budget, the wrap-up flag, and its per-round meter) and meters the round's
// own calls into both the round meter and the task ledger.
func budgetRoundCtx(ctx context.Context, l *agent.BudgetLedger, wrapup bool) context.Context {
	if l == nil {
		return ctx
	}
	m := l.StartPlannerRound(wrapup)
	ctx = agent.WithBudgetRound(ctx, agent.BudgetRound{Line: l.State().Line(), WrapUp: wrapup, Meter: m})
	return llmrec.WithUsageSink(ctx, m.Record)
}

// budgetBlocksClaim reports whether a worker must not claim a new intent: the
// remaining task budget is below one worker's cost estimate, or the wrap-up started.
func (e *Engine) budgetBlocksClaim(taskID string) bool {
	l, err := e.budgetFor(taskID)
	return err != nil || (l != nil && !l.State().Dispatch)
}

// checkPlanBudget distinguishes an exhausted budget from a failed restore.
func (e *Engine) checkPlanBudget(taskID string) error {
	l, err := e.budgetFor(taskID)
	if err != nil {
		return err
	}
	if l != nil && !l.State().Plan {
		return fmt.Errorf("task %s run budget is exhausted", taskID)
	}
	return nil
}

// budgetIntent opens the meter of one worker run: ctx meters its calls and
// clamps its turns; the returned meter feeds the tool hook. nil = no budget.
func budgetIntent(ctx context.Context, l *agent.BudgetLedger) (context.Context, *agent.IntentMeter) {
	if l == nil {
		return ctx, nil
	}
	m := l.StartIntent()
	return llmrec.WithUsageSink(agent.WithIntentMeter(ctx, m), m.Record), m
}
