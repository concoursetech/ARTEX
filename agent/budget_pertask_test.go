package agent

import (
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// BudgetsFor uses a per-task override for each component when set (>0) and the
// env default otherwise; an all-zero config reproduces BudgetsFromEnv exactly.
func TestBudgetsForPerTaskOverridesElseEnv(t *testing.T) {
	t.Setenv("ARTEX_TASK_BUDGET_TOKENS", "100000")
	t.Setenv("ARTEX_TASK_BUDGET_TURNS", "")
	t.Setenv("ARTEX_INTENT_BUDGET_TOKENS", "30000")
	t.Setenv("ARTEX_INTENT_BUDGET_TURNS", "")

	// Unset config → identical to the env defaults.
	task, intent := BudgetsFor(TaskBudgetConfig{})
	envTask, envIntent := BudgetsFromEnv()
	if task != envTask || intent != envIntent {
		t.Fatalf("empty config diverged from env: task %+v/%+v intent %+v/%+v", task, envTask, intent, envIntent)
	}
	if task.Tokens != 100000 || task.Turns != Unlimited || intent.Tokens != 30000 {
		t.Fatalf("env fallback wrong: task=%+v intent=%+v", task, intent)
	}

	// Per-task values win component-by-component; unset components keep the env.
	task, intent = BudgetsFor(TaskBudgetConfig{TaskTokens: 250000, IntentTurns: 12})
	if task.Tokens != 250000 { // overridden
		t.Fatalf("task tokens override ignored: %d", task.Tokens)
	}
	if task.Turns != Unlimited { // env unset → stays unlimited
		t.Fatalf("task turns should fall back to unlimited: %d", task.Turns)
	}
	if intent.Tokens != 30000 { // env default kept
		t.Fatalf("intent tokens should keep env default: %d", intent.Tokens)
	}
	if intent.Turns != 12 { // overridden even though env unset
		t.Fatalf("intent turns override ignored: %d", intent.Turns)
	}
}

// With no env budget at all, a per-task value still produces a real (non-nil) ledger.
func TestBudgetsForCreatesLedgerWithoutEnv(t *testing.T) {
	for _, k := range []string{"ARTEX_TASK_BUDGET_TOKENS", "ARTEX_TASK_BUDGET_TURNS", "ARTEX_INTENT_BUDGET_TOKENS", "ARTEX_INTENT_BUDGET_TURNS"} {
		t.Setenv(k, "")
	}
	if l := NewBudgetLedger(BudgetsFor(TaskBudgetConfig{})); l != nil {
		t.Fatal("no env and no per-task budget should yield a nil (passthrough) ledger")
	}
	l := NewBudgetLedger(BudgetsFor(TaskBudgetConfig{TaskTokens: 500000}))
	if l == nil {
		t.Fatal("a per-task budget without env should build a ledger")
	}
	if got, _ := l.TaskBudget(); got.Tokens != 500000 || got.Turns != Unlimited {
		t.Fatalf("per-task-only ledger cap = %+v", got)
	}
}

// Raise raises caps to absolute floors, never lowers, clears forced wrap-up, and
// rejects a floor below current spend plus the wrap-up reserve.
func TestBudgetLedgerRaise(t *testing.T) {
	l := NewBudgetLedger(NewBudget(100000, 0), NewBudget(20000, 0))
	l.Record(llm.Usage{InputTokens: 60000}) // spent 60k against a 100k cap

	// Below spend (60k) + reserve (20k floor) = 80k → rejected, no change.
	if changed, err := l.Raise(BudgetFloors{TaskTokens: 50000}); err == nil || changed {
		t.Fatalf("floor below spend+reserve should be rejected: changed=%v err=%v", changed, err)
	}
	if got, _ := l.TaskBudget(); got.Tokens != 100000 {
		t.Fatalf("rejected raise mutated the cap: %d", got.Tokens)
	}

	// A floor at/under the current finite cap is a no-op (never lowers), no error.
	if changed, err := l.Raise(BudgetFloors{TaskTokens: 90000}); err != nil || changed {
		t.Fatalf("floor under current cap should be a no-op: changed=%v err=%v", changed, err)
	}

	// Forced wrap-up, then a real raise clears it and lets the task dispatch again.
	l.BeginWrapup()
	if l.State().Dispatch {
		t.Fatal("precondition: a wrapped-up ledger must not dispatch")
	}
	changed, err := l.Raise(BudgetFloors{TaskTokens: 250000, IntentTokens: 40000})
	if err != nil || !changed {
		t.Fatalf("valid raise should change caps: changed=%v err=%v", changed, err)
	}
	gotTask, gotIntent := l.TaskBudget()
	if gotTask.Tokens != 250000 || gotIntent.Tokens != 40000 {
		t.Fatalf("caps not raised: task=%+v intent=%+v", gotTask, gotIntent)
	}
	st := l.State()
	if !st.Dispatch || st.AtMargin {
		t.Fatalf("raise did not clear wrap-up / margin: %+v", st)
	}

	// A nil ledger is a safe no-op.
	if changed, err := (*BudgetLedger)(nil).Raise(BudgetFloors{TaskTokens: 1}); err != nil || changed {
		t.Fatalf("nil ledger raise = (%v,%v), want (false,nil)", changed, err)
	}
}
