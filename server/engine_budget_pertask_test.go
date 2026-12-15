package server

import (
	"testing"
)

// budgetFor builds the task's ledger from its create-time per-task override when
// set, and falls back to the env default for a task with no override. A finite
// create-time budget produces a real gating ledger.
func TestEngineBudgetPerTaskOverridesEnv(t *testing.T) {
	t.Setenv("ARTEX_TASK_BUDGET_TOKENS", "100000")
	t.Setenv("ARTEX_TASK_BUDGET_TURNS", "")
	t.Setenv("ARTEX_INTENT_BUDGET_TOKENS", "")
	t.Setenv("ARTEX_INTENT_BUDGET_TURNS", "")

	overridden := &Task{ID: "1", TaskBudgetTokens: 300000, IntentBudgetTurns: 7}
	envDefault := &Task{ID: "2"}
	m := &Manager{tasks: map[string]*Task{overridden.ID: overridden, envDefault.ID: envDefault}}
	e := NewEngine(m)

	// The per-task override seeds the gating ledger (not the env default).
	l := testBudgetLedger(t, e, overridden.ID)
	if l == nil {
		t.Fatal("a finite per-task budget should build a gating ledger")
	}
	if got := l.State().Task; got.Tokens != 300000 {
		t.Fatalf("per-task override ignored: task cap=%d, want 300000", got.Tokens)
	}

	// A task with no override uses the env default.
	l2 := testBudgetLedger(t, e, envDefault.ID)
	if l2 == nil {
		t.Fatal("the env default should build a gating ledger")
	}
	if got := l2.State().Task; got.Tokens != 100000 {
		t.Fatalf("task without override should use the env default: %d", got.Tokens)
	}
}

// With neither env nor a per-task budget, budgetFor returns a nil (passthrough)
// ledger: an all-Unlimited task has no budget object and never gates.
func TestEngineBudgetNoEnvNoOverrideNilLedger(t *testing.T) {
	for _, k := range []string{"ARTEX_TASK_BUDGET_TOKENS", "ARTEX_TASK_BUDGET_TURNS", "ARTEX_INTENT_BUDGET_TOKENS", "ARTEX_INTENT_BUDGET_TURNS"} {
		t.Setenv(k, "")
	}
	task := &Task{ID: "3"}
	m := &Manager{tasks: map[string]*Task{task.ID: task}}
	e := NewEngine(m)
	l, err := e.budgetFor(task.ID)
	if err != nil {
		t.Fatalf("budgetFor: %v", err)
	}
	if l != nil {
		t.Fatalf("no env/override should yield a nil (passthrough) ledger, got %+v", l)
	}
	if e.budgetBlocksClaim(task.ID) {
		t.Fatal("a task with no budget blocked a worker claim")
	}
}
