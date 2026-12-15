package agent

import (
	"sync"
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

// OverridesFor computes the per-task override to STORE from the ledger's EFFECTIVE
// caps: a component equal to its env default (or Unlimited) stays inherited (0), and
// a component that differs from the env default is stored as that absolute cap. It
// is driven by the effective caps (which already fold in any existing override and
// the just-applied raise), so it is consistent with the live ledger regardless of
// how the cap got there.
func TestOverridesForStoresEffectiveCapsVsEnv(t *testing.T) {
	t.Setenv("ARTEX_TASK_BUDGET_TOKENS", "1000000") // finite env cap
	t.Setenv("ARTEX_TASK_BUDGET_TURNS", "")         // unset → Unlimited
	t.Setenv("ARTEX_INTENT_BUDGET_TOKENS", "")
	t.Setenv("ARTEX_INTENT_BUDGET_TURNS", "")

	// Effective cap equal to the finite env cap → not stored (stays inherited), so a
	// rebuild keeps the 1,000,000 env default (a sub-env raise never lowers the live
	// cap, so its effective cap is still the env default, and nothing is stored).
	if o := OverridesFor(NewBudget(1000000, 0), NewBudget(0, 0)); o.TaskTokens != 0 {
		t.Fatalf("effective cap equal to env stored as override %d, want 0 (inherited)", o.TaskTokens)
	}
	// Effective turns = Unlimited (env unset) → inherited.
	if o := OverridesFor(NewBudget(1000000, 0), NewBudget(0, 0)); o.TaskTurns != 0 {
		t.Fatalf("unlimited effective cap stored as override %d, want 0", o.TaskTurns)
	}
	// Effective cap above the env cap → stored as the raised absolute cap.
	if o := OverridesFor(NewBudget(2000000, 0), NewBudget(0, 0)); o.TaskTokens != 2000000 {
		t.Fatalf("supra-env effective cap = %d, want 2000000", o.TaskTokens)
	}
	// A finite effective cap on an unset (Unlimited) env component → stored.
	if o := OverridesFor(NewBudget(1000000, 0), NewBudget(40000, 0)); o.IntentTokens != 40000 {
		t.Fatalf("finite cap on an unset env component = %d, want 40000", o.IntentTokens)
	}

	// #1: env default 1,000,000, an existing EXPLICIT override of 100,000 (below the
	// env default), raised to 150,000 (still below the env default). The effective
	// cap is 150,000; OverridesFor must store 150,000 (not 0), so a GREATEST persist
	// and a rebuild both keep the raise instead of dropping back to the 100,000
	// override or the 1,000,000 env default.
	l := NewMeteringLedger(BudgetsFor(TaskBudgetConfig{TaskTokens: 100000})) // explicit sub-env override
	if got, _ := l.TaskBudget(); got.Tokens != 100000 {
		t.Fatalf("precondition: override should seed the ledger at 100000, got %d", got.Tokens)
	}
	out, _, err := l.RaiseResult(BudgetFloors{TaskTokens: 150000})
	if err != nil {
		t.Fatalf("raise above the existing override should succeed: %v", err)
	}
	if o := OverridesFor(out.Task, out.Intent); o.TaskTokens != 150000 {
		t.Fatalf("raise above an existing sub-env override stored as %d, want 150000 (#1)", o.TaskTokens)
	}
	// A ledger rebuilt from the stored override reproduces the raised cap exactly.
	reload := NewMeteringLedger(BudgetsFor(TaskBudgetConfig{TaskTokens: 150000}))
	if got, _ := reload.TaskBudget(); got.Tokens != 150000 {
		t.Fatalf("rebuilt cap = %d, want the persisted 150000", got.Tokens)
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

// RaiseResult validates and applies under l.mu with NO gap between the spend check
// and the cap change, so a worker's concurrent Record cannot slip spend past the
// floor between validation and application (the race the two-step CanRaise→Raise
// path allowed). Under a stress of interleaved Record + RaiseResult the ledger never
// deadlocks or tears, and every accepted raise leaves the live cap at or above the
// floor it just applied — never a reported success over a sub-floor live cap (#8).
func TestRaiseResultAtomicUnderConcurrentSpend(t *testing.T) {
	l := NewMeteringLedger(NewBudget(1_000_000, 0), NewBudget(0, 0))

	stop := make(chan struct{})
	var writers sync.WaitGroup
	for i := 0; i < 4; i++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					l.Record(llm.Usage{InputTokens: 100})
				}
			}
		}()
	}

	const floor = 5_000_000
	var raisers sync.WaitGroup
	for i := 0; i < 8; i++ {
		raisers.Add(1)
		go func() {
			defer raisers.Done()
			for r := 0; r < 2000; r++ {
				out, rollback, err := l.RaiseResult(BudgetFloors{TaskTokens: floor})
				if err != nil {
					continue // rejected because spend climbed past floor-reserve: fine, no mutation
				}
				_ = rollback // normal success keeps the raise; only a failed persist would roll back
				if out.Task.Tokens < floor {
					t.Errorf("accepted raise reported effective cap %d below the floor %d", out.Task.Tokens, floor)
					return
				}
			}
		}()
	}
	raisers.Wait()
	close(stop)
	writers.Wait()

	// The live cap settled at the floor (monotonic, never lowered) and spend was
	// metered throughout without corrupting the ledger.
	if got, _ := l.TaskBudget(); got.Tokens != floor {
		t.Fatalf("final live cap = %d, want the raised floor %d", got.Tokens, floor)
	}
	if st := l.State(); st.Spent.Tokens <= 0 {
		t.Fatalf("concurrent spend did not accumulate: %d", st.Spent.Tokens)
	}
}

// CanRaise validates a raise against current spend+reserve WITHOUT mutating the
// ledger, so the endpoint can reject before it persists anything (#3).
func TestBudgetLedgerCanRaiseIsNonMutating(t *testing.T) {
	l := NewBudgetLedger(NewBudget(100000, 0), NewBudget(0, 0))
	l.Record(llm.Usage{InputTokens: 60000}) // spent 60k; reserve floor 20k → need 80k

	before, _ := l.TaskBudget()
	if err := l.CanRaise(BudgetFloors{TaskTokens: 50000}); err == nil {
		t.Fatal("CanRaise should reject a floor below spend+reserve")
	}
	if err := l.CanRaise(BudgetFloors{TaskTokens: 250000}); err != nil {
		t.Fatalf("CanRaise should accept a sufficient floor: %v", err)
	}
	// Neither call changed the caps.
	if after, _ := l.TaskBudget(); after != before {
		t.Fatalf("CanRaise mutated the ledger: %+v -> %+v", before, after)
	}
	if st := l.State(); st.Spent.Tokens != 60000 {
		t.Fatalf("CanRaise mutated spend: %d", st.Spent.Tokens)
	}
}
