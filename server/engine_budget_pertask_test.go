package server

import (
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/norma/llm"
)

// budgetFor uses the task's per-task override when set, and falls back to the env
// default for a task with no override (and to no ledger when neither is set).
func TestEngineBudgetPerTaskOverridesEnv(t *testing.T) {
	t.Setenv("ARTEX_TASK_BUDGET_TOKENS", "100000")
	t.Setenv("ARTEX_TASK_BUDGET_TURNS", "")
	t.Setenv("ARTEX_INTENT_BUDGET_TOKENS", "")
	t.Setenv("ARTEX_INTENT_BUDGET_TURNS", "")

	overridden := &Task{ID: "1", TaskBudgetTokens: 300000, IntentBudgetTurns: 7}
	envDefault := &Task{ID: "2"}
	m := &Manager{tasks: map[string]*Task{overridden.ID: overridden, envDefault.ID: envDefault}}
	e := NewEngine(m)

	l := testBudgetLedger(t, e, overridden.ID)
	task, intent := l.TaskBudget()
	if task.Tokens != 300000 {
		t.Fatalf("per-task override ignored: task cap=%d, want 300000", task.Tokens)
	}
	if intent.Turns != 7 {
		t.Fatalf("per-task intent-turn override ignored: %d", intent.Turns)
	}

	l2 := testBudgetLedger(t, e, envDefault.ID)
	if task2, _ := l2.TaskBudget(); task2.Tokens != 100000 {
		t.Fatalf("task without override should use the env default: %d", task2.Tokens)
	}
}

// With neither env nor a per-task budget there is still a live (Unlimited)
// metering ledger, so spend accumulates for a possible future raise — but it never
// gates: both caps stay Unlimited.
func TestEngineBudgetNoEnvNoOverrideMetersUnlimited(t *testing.T) {
	for _, k := range []string{"ARTEX_TASK_BUDGET_TOKENS", "ARTEX_TASK_BUDGET_TURNS", "ARTEX_INTENT_BUDGET_TOKENS", "ARTEX_INTENT_BUDGET_TURNS"} {
		t.Setenv(k, "")
	}
	task := &Task{ID: "3"}
	m := &Manager{tasks: map[string]*Task{task.ID: task}}
	e := NewEngine(m)
	l := testBudgetLedger(t, e, task.ID)
	if l == nil {
		t.Fatal("every task should get a live metering ledger, even with no budget")
	}
	gotTask, gotIntent := l.TaskBudget()
	if gotTask.Tokens != agent.Unlimited || gotTask.Turns != agent.Unlimited ||
		gotIntent.Tokens != agent.Unlimited || gotIntent.Turns != agent.Unlimited {
		t.Fatalf("no env/override should be an Unlimited ledger: task=%+v intent=%+v", gotTask, gotIntent)
	}
	// Spend meters into the ledger but never gates an Unlimited task.
	l.Record(llm.Usage{InputTokens: 5_000_000})
	if st := l.State(); !st.Dispatch || !st.Plan || st.HardExhausted {
		t.Fatalf("Unlimited ledger must never gate: %+v", st)
	}
	if e.budgetBlocksClaim(task.ID) {
		t.Fatal("Unlimited ledger blocked a worker claim")
	}
}

// Engine.RaiseTaskBudget raises the live ledger caps, clears the forced wrap-up
// and the settling flag, and rejects a floor below current spend + reserve.
func TestEngineRaiseTaskBudgetLiveLedger(t *testing.T) {
	for _, k := range []string{"ARTEX_TASK_BUDGET_TURNS", "ARTEX_INTENT_BUDGET_TOKENS", "ARTEX_INTENT_BUDGET_TURNS"} {
		t.Setenv(k, "")
	}
	t.Setenv("ARTEX_TASK_BUDGET_TOKENS", "")

	task := &Task{ID: "10", TaskBudgetTokens: 100000, notify: make(chan struct{}, 1)}
	m := &Manager{tasks: map[string]*Task{task.ID: task}}
	e := NewEngine(m)

	l := testBudgetLedger(t, e, task.ID)
	l.Record(llm.Usage{InputTokens: 60000}) // spent 60k of a 100k cap
	l.BeginWrapup()
	e.settling.Store(task.ID, true)

	// Below spend (60k) + reserve → rejected, nothing changes.
	if err := e.RaiseTaskBudget(task, agent.BudgetFloors{TaskTokens: 50000}); err == nil {
		t.Fatal("raise below spend+reserve should be rejected")
	}
	if !e.isSettling(task.ID) {
		t.Fatal("rejected raise cleared the settling flag")
	}
	if got, _ := l.TaskBudget(); got.Tokens != 100000 {
		t.Fatalf("rejected raise mutated the cap: %d", got.Tokens)
	}

	// Valid raise: live cap grows, wrap-up and settling clear, planner is nudged.
	if err := e.RaiseTaskBudget(task, agent.BudgetFloors{TaskTokens: 250000}); err != nil {
		t.Fatalf("valid raise failed: %v", err)
	}
	if got, _ := l.TaskBudget(); got.Tokens != 250000 {
		t.Fatalf("live ledger cap not raised: %d", got.Tokens)
	}
	if e.isSettling(task.ID) {
		t.Fatal("raise did not clear the settling flag")
	}
	if !l.State().Dispatch {
		t.Fatal("raise did not clear the forced wrap-up (still cannot dispatch)")
	}
	select {
	case <-task.notify:
	default:
		t.Fatal("raise did not notify the planner")
	}
}

// RaiseTaskBudget introduces a finite cap on the task's existing (Unlimited)
// metering ledger — the SAME canonical ledger spend was metering into — instead of
// building and storing a detached one, so no accumulated spend is lost (#4/#5).
func TestEngineRaiseTaskBudgetIntroducesCapOnLiveLedger(t *testing.T) {
	for _, k := range []string{"ARTEX_TASK_BUDGET_TOKENS", "ARTEX_TASK_BUDGET_TURNS", "ARTEX_INTENT_BUDGET_TOKENS", "ARTEX_INTENT_BUDGET_TURNS"} {
		t.Setenv(k, "")
	}
	task := &Task{ID: "11", notify: make(chan struct{}, 1)}
	m := &Manager{tasks: map[string]*Task{task.ID: task}}
	e := NewEngine(m)

	// The task meters into its live Unlimited ledger before any cap exists.
	live := testBudgetLedger(t, e, task.ID)
	if live == nil {
		t.Fatal("precondition: task should have a live metering ledger")
	}
	live.Record(llm.Usage{InputTokens: 70000}) // spend accumulated with no cap yet

	if err := e.RaiseTaskBudget(task, agent.BudgetFloors{TaskTokens: 200000}); err != nil {
		t.Fatalf("raise introducing a cap failed: %v", err)
	}
	after := testBudgetLedger(t, e, task.ID)
	if after != live {
		t.Fatal("raise replaced the canonical ledger instead of raising it in place")
	}
	got, _ := after.TaskBudget()
	if got.Tokens != 200000 {
		t.Fatalf("cap after raise = %d, want 200000", got.Tokens)
	}
	// The 70k spent BEFORE the cap existed is still counted (not lost to a reseed).
	if st := after.State(); st.Spent.Tokens != 70000 {
		t.Fatalf("pre-cap spend lost: spent=%d, want 70000", st.Spent.Tokens)
	}
}
