package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
)

// Hierarchical run budgets (agent/budget.go). Enforcement is off unless an
// ARTEX_*_BUDGET_* env var or a per-task override gives a finite cap, but every
// task gets a live metering ledger so a runtime raise sees real accumulated spend.

// budgetFor returns the task's budget ledger, created on first use. The ledger is
// always non-nil (NewMeteringLedger): an all-Unlimited ledger meters spend but
// never gates, so a later Raise that introduces a finite cap already has the full
// in-memory total and no spend from in-flight runs is lost. The returned ledger is
// the canonical LoadOrStore'd instance that every worker and planner round meters
// into, so concurrent first readers (and first raises) converge on one object.
func (e *Engine) budgetFor(taskID string) (*agent.BudgetLedger, error) {
	if v, ok := e.budgets.Load(taskID); ok {
		return v.(*agent.BudgetLedger), nil
	}
	created := agent.NewMeteringLedger(agent.BudgetsFor(e.taskBudgetConfig(taskID)))
	if err := e.seedBudget(taskID, created); err != nil {
		task, intent := created.TaskBudget()
		if isFiniteBudget(task) || isFiniteBudget(intent) {
			// A gating ledger must not run without its prior spend, or it could
			// under-count against a real cap and skip or over-run wrap-up. Leave the
			// cache empty so a later successful read restores the total.
			log.Printf("[budget] task %s: %v", taskID, err)
			return nil, err
		}
		// An all-Unlimited metering ledger never gates, so missing historical spend
		// is harmless. Proceeding (rather than propagating the error) keeps a
		// transient llm_usage failure from blocking admission or cancelling work
		// during settlement for a task that has no budget at all — the pre-budget
		// behaviour for unlimited tasks. The total is simply unknown until a later
		// read reseeds; a raise that introduces a cap first goes through here again.
		log.Printf("[budget] task %s: proceeding with an unmetered unlimited ledger (spend total unknown): %v", taskID, err)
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
	// Read the four override fields through the synchronized snapshot so a
	// concurrent multi-component raise cannot seed the ledger from a mixed view.
	b := t.BudgetSnapshot()
	return agent.TaskBudgetConfig{
		TaskTokens:   b.TaskTokens,
		TaskTurns:    b.TaskTurns,
		IntentTokens: b.IntentTokens,
		IntentTurns:  b.IntentTurns,
	}
}

// errRaiseTerminal is returned (mapped to 409) when a runtime budget raise is
// refused because the task is already terminal: the raise and the settle's terminal
// commit are mutually exclusive under settleLock, so this is also how a task that
// goes terminal mid-raise (in memory or, via the conditional UPDATE, in Postgres) is
// refused. Revive the task through the goal-edit path, then raise the budget.
var errRaiseTerminal = errors.New("cannot raise the budget of a terminal task; revive it first (edit its goals) and then raise the budget")

// RaiseTaskBudgetCoordinated is the single serialized, coordinated runtime budget
// raise. It replaces the former validate→persist→apply split, which let spend,
// settlement and terminal transitions interleave across the lock/DB boundaries and
// desynchronize the live ledger from the stored overrides (findings #1/#2/#8).
//
// Lock order (engine-wide invariant, also honored by settleTask and
// clearBudgetSettle): the per-task settleLock is ALWAYS acquired before a ledger's
// l.mu (and before the manager's state locks), and no code path holds l.mu while
// acquiring settleLock — Raise/RaiseResult release l.mu before any settleLock use,
// and the manager's status writers never take settleLock. So this nesting cannot
// deadlock. budgetFor runs BEFORE the lock, so the ledger seed's own l.mu use (and
// its DB read) never overlaps settleLock.
//
// Under settleLock(t.ID) — the same critical section settleTask uses for its
// terminal commit — it:
//  1. refuses a terminal task (409): checked inside the settle boundary, so a task
//     going terminal mid-raise is refused and a raise and a settle terminal commit
//     are mutually exclusive (#2); the DB write below also excludes terminal tasks;
//  2. atomically validates+applies the floors to the live ledger (RaiseResult): a
//     floor below spend+reserve is refused (409) with no mutation, and there is no
//     validate→apply gap for a concurrent worker's spend to turn an accepted raise
//     into a rejected one (#8);
//  3. persists the EFFECTIVE absolute caps (OverridesFor), so the stored overrides
//     equal the live ledger and a reload cannot drop the raise (#1); if the DB write
//     fails it rolls the ledger back to its pre-raise caps and returns 500 — live
//     and DB both stay on the old value, so no 200-with-disagreement path exists (#8);
//  4. supersedes any in-flight BUDGET settle (never a DEADLINE settle) when a cap
//     changed, so a settling-but-not-terminal task resumes.
//
// Returns the stored overrides (effective caps with env-inherited components as 0),
// whether a cap changed, and an HTTP status (0 on success, else 409/500 with err).
func (e *Engine) RaiseTaskBudgetCoordinated(t *Task, floors agent.BudgetFloors) (stored db.TaskBudget, changed bool, code int, err error) {
	if e == nil || t == nil {
		return db.TaskBudget{}, false, http.StatusInternalServerError, errors.New("budget engine unavailable")
	}
	l, err := e.budgetFor(t.ID)
	if err != nil {
		return db.TaskBudget{}, false, http.StatusInternalServerError, err
	}
	mu := e.settleLock(t.ID)
	mu.Lock()
	defer mu.Unlock()

	// (1) Terminal check inside the settle boundary.
	if e.m != nil && isTerminalStatus(e.m.TaskStatus(t.ID)) {
		return db.TaskBudget{}, false, http.StatusConflict, errRaiseTerminal
	}

	// (2) Atomic validate+apply on the canonical live ledger.
	out, rollback, err := l.RaiseResult(floors)
	if err != nil {
		return db.TaskBudget{}, false, http.StatusConflict, err
	}

	// (3) Persist the effective absolute caps; the stored overrides and the live
	// ledger are equal after this. The UPDATE is conditional on a non-terminal task,
	// so a task that went terminal in Postgres after the in-memory check matches no
	// row (sql.ErrNoRows): roll the ledger back and refuse as terminal, never a 500.
	persist := agent.OverridesFor(out.Task, out.Intent)
	stored, err = e.m.RaiseTaskBudget(t.ID, db.TaskBudget{
		TaskTokens: persist.TaskTokens, TaskTurns: persist.TaskTurns,
		IntentTokens: persist.IntentTokens, IntentTurns: persist.IntentTurns,
	})
	if err != nil {
		rollback() // live ledger returns to its pre-raise caps; the DB write did nothing
		if errors.Is(err, sql.ErrNoRows) {
			return db.TaskBudget{}, false, http.StatusConflict, errRaiseTerminal
		}
		return db.TaskBudget{}, false, http.StatusInternalServerError, err
	}

	// (4) Publish: supersede any in-flight BUDGET settle (we already hold settleLock).
	if out.Changed {
		e.supersedeBudgetSettle(t.ID)
	}
	return stored, out.Changed, 0, nil
}

// RaiseTaskBudget applies the absolute floors to the task's canonical live budget
// ledger (the one every worker and planner round meters into, via budgetFor's
// LoadOrStore) and, when a cap actually changes, lifts any budget-induced forced
// wrap-up so a settling-but-not-yet-terminal task can dispatch and plan again. It
// never hand-builds or replaces the ledger, so a concurrent first raise cannot
// clobber another's caps or detach in-flight workers from the metering sink. The
// endpoint persists the per-task override to the DB BEFORE calling this; here we
// only publish the live change. A floor below current spend plus the wrap-up
// reserve is rejected (it should already have been caught by ValidateRaise).
func (e *Engine) RaiseTaskBudget(t *Task, floors agent.BudgetFloors) error {
	if e == nil || t == nil {
		return nil
	}
	l, err := e.budgetFor(t.ID)
	if err != nil {
		return err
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
// it supersedes an in-flight BUDGET settle (so that settle declines to mark the
// task timed out) by clearing the settling flag under the per-task settle lock,
// and nudges the planner so it leaves its drop-wakeups / stop-claiming branches.
// It never touches a DEADLINE settle: a budget raise must not let work resume
// during a deadline drain or cancel the deadline's terminal write. The ledger's
// own wrap-up flag is cleared by BudgetLedger.Raise. The caller guarantees the
// task is not terminal; this never revives a terminal task (that is the goal-edit path).
func (e *Engine) clearBudgetSettle(t *Task) {
	if e == nil || t == nil {
		return
	}
	mu := e.settleLock(t.ID)
	mu.Lock()
	superseded := e.supersedeBudgetSettle(t.ID)
	mu.Unlock()
	if superseded {
		t.Notify()
	}
}

// supersedeBudgetSettle supersedes an in-flight BUDGET settle for taskID while the
// caller ALREADY holds settleLock(taskID): it clears the settling entry (so the
// settle's terminal commit, which rechecks its generation under this same lock,
// sees it gone and declines to mark the task timed out). It leaves a DEADLINE settle
// untouched — a budget raise must never let work resume during a deadline drain or
// cancel the deadline's terminal write — and returns false in that case. Callers
// that do not already hold settleLock use clearBudgetSettle.
func (e *Engine) supersedeBudgetSettle(taskID string) bool {
	if v, ok := e.settling.Load(taskID); ok {
		if ss, ok := v.(settleState); ok && ss.reason == reasonDeadline {
			return false // a deadline settle is in progress: a budget raise must not interfere
		}
	}
	e.settling.Delete(taskID)
	return true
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
	if isFiniteBudget(st.Task) {
		// Only log for a task that actually has a cap; an Unlimited metering ledger
		// runs for every task and would otherwise spam a line per planner round.
		log.Printf("[budget] task %s planner round: %s", t.ID, st.Line())
	}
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
	st := l.State()
	// An Unlimited metering ledger still meters (so a later raise sees real spend)
	// but must not inject a budget line into the planner prompt or clamp its turns:
	// leave Line empty unless the task actually has a finite cap.
	line := ""
	if isFiniteBudget(st.Task) {
		line = st.Line()
	}
	ctx = agent.WithBudgetRound(ctx, agent.BudgetRound{Line: line, WrapUp: wrapup, Meter: m})
	return llmrec.WithUsageSink(ctx, m.Record)
}

// isFiniteBudget reports whether a task budget actually caps a dimension (so the
// metering ledger gates and is worth surfacing), as opposed to a pure Unlimited
// metering ledger that only accumulates spend for a possible future raise.
func isFiniteBudget(task agent.Budget) bool {
	return task.Tokens != agent.Unlimited || task.Turns != agent.Unlimited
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
