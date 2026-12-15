package agent

import (
	"testing"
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

// With no env budget at all, an all-zero config yields a nil (passthrough) ledger,
// while a per-task value still produces a real (non-nil) gating ledger.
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
	if got := l.State().Task; got.Tokens != 500000 || got.Turns != Unlimited {
		t.Fatalf("per-task-only ledger cap = %+v", got)
	}
}
