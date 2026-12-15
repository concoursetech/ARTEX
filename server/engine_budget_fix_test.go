package server

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/Autumn-27/artex/agent"
	pgdb "github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

var budgetEnvKeys = []string{
	"ARTEX_TASK_BUDGET_TOKENS", "ARTEX_TASK_BUDGET_TURNS",
	"ARTEX_INTENT_BUDGET_TOKENS", "ARTEX_INTENT_BUDGET_TURNS",
}

// #4/#5: many concurrent raises converge on the ONE canonical ledger (the same
// object every run meters into), every component's floor is applied, and spend
// accumulated before AND after the first cap is never lost to a reseed.
func TestConcurrentRaisesConvergeOnOneLedgerNoSpendLost(t *testing.T) {
	for _, k := range budgetEnvKeys {
		t.Setenv(k, "")
	}
	task := &Task{ID: "42", notify: make(chan struct{}, 1)}
	m := &Manager{tasks: map[string]*Task{task.ID: task}}
	e := NewEngine(m)

	// A running worker has already metered spend into the canonical (Unlimited)
	// ledger before any cap exists.
	live := testBudgetLedger(t, e, task.ID)
	live.Record(llm.Usage{InputTokens: 100000})

	floors := []agent.BudgetFloors{
		{TaskTokens: 500000},
		{IntentTokens: 40000},
		{TaskTurns: 300},
		{IntentTurns: 25},
	}
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		f := floors[i%len(floors)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.RaiseTaskBudget(task, f); err != nil {
				t.Errorf("raise failed: %v", err)
			}
		}()
	}
	wg.Wait()

	after := testBudgetLedger(t, e, task.ID)
	if after != live {
		t.Fatal("concurrent raises diverged onto different ledgers (clobber)")
	}
	gotTask, gotIntent := after.TaskBudget()
	if gotTask.Tokens != 500000 || gotTask.Turns != 300 || gotIntent.Tokens != 40000 || gotIntent.Turns != 25 {
		t.Fatalf("not every floor converged on the one ledger: task=%+v intent=%+v", gotTask, gotIntent)
	}
	// Spend metered before the cap is still counted (not reset by a one-time DB seed).
	if st := after.State(); st.Spent.Tokens != 100000 {
		t.Fatalf("pre-cap spend lost: spent=%d, want 100000", st.Spent.Tokens)
	}
	// Spend metered AFTER the cap keeps reaching the same live ledger.
	after.Record(llm.Usage{InputTokens: 50000})
	if st := after.State(); st.Spent.Tokens != 150000 {
		t.Fatalf("post-cap spend lost: spent=%d, want 150000", st.Spent.Tokens)
	}
}

// #2: a sufficient runtime raise supersedes an in-flight BUDGET settle before it
// can mark the task timed out (it skips the final planner round), while a DEADLINE
// settle is never fenced — the raise still bumps the live caps but the deadline
// settle proceeds and is not cleared.
func TestRaiseFencesBudgetSettleButNotDeadlineSettle(t *testing.T) {
	// A budget settle blocked in drain is superseded by a sufficient raise: it never
	// runs the final planner round and the settling flag is cleared.
	t.Run("budget settle superseded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := NewEngine(nil)
			task := &Task{ID: "900", notify: make(chan struct{}, 1)}
			ledger := agent.NewMeteringLedger(agent.NewBudget(100000, 0), agent.NewBudget(0, 0))
			ledger.RestoreSpend(agent.Spend{Tokens: 50000})
			e.budgets.Store(task.ID, ledger)

			resolved := 0
			e.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) {
				resolved++
				return nil, nil
			})
			if !e.beginTaskOperation(task.ID) {
				t.Fatal("could not register the in-flight operation")
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() {
				e.settleTask(ctx, task, true)
				close(done)
			}()
			synctest.Wait() // settle is blocked in the drain loop

			if err := e.RaiseTaskBudget(task, agent.BudgetFloors{TaskTokens: 250000}); err != nil {
				t.Fatalf("raise failed: %v", err)
			}
			e.decInflight(task.ID) // let the drain finish
			<-done

			if resolved != 0 {
				t.Fatalf("superseded budget settle still ran the final planner round (%d)", resolved)
			}
			if e.isSettling(task.ID) {
				t.Fatal("raise did not supersede/clear the budget settle")
			}
			if got, _ := ledger.TaskBudget(); got.Tokens != 250000 {
				t.Fatalf("live cap after raise = %d, want 250000", got.Tokens)
			}
		})
	})

	// Without a raise, the same budget settle runs its final planner round (control).
	t.Run("budget settle runs without a raise", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := NewEngine(nil)
			task := &Task{ID: "901", notify: make(chan struct{}, 1)}
			ledger := agent.NewMeteringLedger(agent.NewBudget(100000, 0), agent.NewBudget(0, 0))
			ledger.RestoreSpend(agent.Spend{Tokens: 50000})
			e.budgets.Store(task.ID, ledger)

			resolved := 0
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) {
				resolved++
				cancel() // stop at the resolver without calling a model
				return nil, nil
			})
			e.settleTask(ctx, task, true)
			if resolved != 1 {
				t.Fatalf("budget settle without a raise should run the final round once, got %d", resolved)
			}
		})
	})

	// A raise during a DEADLINE settle must not fence it: the settle still runs its
	// final round and keeps its settling flag, though the live caps are raised.
	t.Run("deadline settle untouched by raise", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := NewEngine(nil)
			task := &Task{ID: "902", notify: make(chan struct{}, 1)}
			ledger := agent.NewMeteringLedger(agent.NewBudget(100000, 0), agent.NewBudget(0, 0))
			ledger.RestoreSpend(agent.Spend{Tokens: 50000})
			e.budgets.Store(task.ID, ledger)

			resolved := 0
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) {
				resolved++
				cancel()
				return nil, nil
			})
			if !e.beginTaskOperation(task.ID) {
				t.Fatal("could not register the in-flight operation")
			}
			done := make(chan struct{})
			go func() {
				e.settleTask(ctx, task, false) // deadline settle
				close(done)
			}()
			synctest.Wait()

			if err := e.RaiseTaskBudget(task, agent.BudgetFloors{TaskTokens: 250000}); err != nil {
				t.Fatalf("raise failed: %v", err)
			}
			e.decInflight(task.ID)
			<-done

			if resolved != 1 {
				t.Fatalf("deadline settle should still run its final round once, got %d", resolved)
			}
			if !e.isSettling(task.ID) {
				t.Fatal("a budget raise wrongly cleared a deadline settle")
			}
			if got, _ := ledger.TaskBudget(); got.Tokens != 250000 {
				t.Fatalf("raise should still bump live caps even during a deadline settle: %d", got.Tokens)
			}
		})
	})
}

// #3: when the Postgres persist fails, the request returns 500 and nothing else
// changes — the live ledger cap and the detail DTO snapshot both stay as they were
// (the live raise is only applied AFTER a successful persist).
func TestRaiseBudgetPersistFailureLeavesLiveAndDTOUnchanged(t *testing.T) {
	for _, k := range budgetEnvKeys {
		t.Setenv(k, "")
	}
	closed, err := sql.Open("pgx", "")
	if err != nil {
		t.Fatal(err)
	}
	closed.Close() // every query on this handle fails

	id := "321"
	task := &Task{ID: id, TaskBudgetTokens: 100000, notify: make(chan struct{}, 1)}
	m := &Manager{pg: &pgdb.DB{DB: closed}, tasks: map[string]*Task{id: task}}
	e := NewEngine(m)
	s := &Server{m: m, engine: e}

	// A live finite ledger is already cached, so ValidateRaise/budgetFor never touch
	// the DB: only the persist step hits (and fails on) the closed handle.
	ledger := agent.NewMeteringLedger(agent.NewBudget(100000, 0), agent.NewBudget(0, 0))
	e.budgets.Store(id, ledger)

	beforeCap, _ := ledger.TaskBudget()
	beforeDTO := task.BudgetSnapshot()

	req := httptest.NewRequest("POST", "/api/tasks/"+id+"/budget", strings.NewReader(`{"task_budget_tokens":300000}`))
	req.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	s.raiseTaskBudgetHandler(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed persist should 500, got %d (%s)", rec.Code, rec.Body.String())
	}
	if got, _ := ledger.TaskBudget(); got != beforeCap {
		t.Fatalf("failed persist mutated the live ledger: %+v -> %+v", beforeCap, got)
	}
	if got := task.BudgetSnapshot(); got != beforeDTO {
		t.Fatalf("failed persist mutated the DTO snapshot: %+v -> %+v", beforeDTO, got)
	}
}
