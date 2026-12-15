package server

import (
	"context"
	"database/sql"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	pgdb "github.com/Autumn-27/artex/db"
)

// #2: the terminal check lives INSIDE the same settleLock boundary the settle's
// terminal commit uses, so a task that goes terminal while a raise is waiting for
// the lock is refused (409) and leaves no partial state. Here a goroutine holds
// settleLock (as the settle's terminal commit does) and marks the task terminal
// before releasing; the raise, which must take the same lock, then observes the
// terminal status and refuses without mutating the live ledger.
func TestCoordinatedRaiseRefusesTaskGoneTerminalMidRaise(t *testing.T) {
	for _, k := range budgetEnvKeys {
		t.Setenv(k, "")
	}
	id := "808"
	task := &Task{ID: id, notify: make(chan struct{}, 1)}
	m := &Manager{tasks: map[string]*Task{id: task}} // pg nil: the terminal refusal must never reach persist
	e := NewEngine(m)
	ledger := agent.NewMeteringLedger(agent.NewBudget(100000, 0), agent.NewBudget(0, 0))
	e.budgets.Store(id, ledger)
	beforeCap, _ := ledger.TaskBudget()

	// Hold settleLock, then start the raise: it runs budgetFor and blocks on the lock.
	mu := e.settleLock(id)
	mu.Lock()

	type res struct {
		code int
		err  error
	}
	out := make(chan res, 1)
	go func() {
		_, _, code, err := e.RaiseTaskBudgetCoordinated(task, agent.BudgetFloors{TaskTokens: 500000})
		out <- res{code, err}
	}()

	// Give the raise time to reach (and block on) settleLock, then — still holding the
	// lock, exactly as the settle's terminal commit would — mark the task terminal and
	// release. The raise can only proceed once it owns the lock, by which point the
	// task is terminal.
	time.Sleep(50 * time.Millisecond)
	task.updateLifecycle(func(s *taskLifecycleState) { s.Status = "timeout" })
	mu.Unlock()

	got := <-out
	if got.code != http.StatusConflict {
		t.Fatalf("raise on a task gone terminal mid-raise: code=%d err=%v, want 409", got.code, got.err)
	}
	if cap2, _ := ledger.TaskBudget(); cap2 != beforeCap {
		t.Fatalf("terminal refusal mutated the live ledger: %+v -> %+v", beforeCap, cap2)
	}
}

// #2: a raise against an already-terminal task is refused by the in-boundary check
// before any ledger mutation or persist (pg is nil, so a persist would panic — proof
// the terminal gate short-circuits).
func TestCoordinatedRaiseRefusesTerminalTask(t *testing.T) {
	for _, k := range budgetEnvKeys {
		t.Setenv(k, "")
	}
	id := "809"
	task := &Task{ID: id, notify: make(chan struct{}, 1)}
	task.updateLifecycle(func(s *taskLifecycleState) { s.Status = "done" })
	m := &Manager{tasks: map[string]*Task{id: task}} // pg nil on purpose
	e := NewEngine(m)
	ledger := agent.NewMeteringLedger(agent.NewBudget(100000, 0), agent.NewBudget(0, 0))
	e.budgets.Store(id, ledger)
	beforeCap, _ := ledger.TaskBudget()
	beforeDTO := task.BudgetSnapshot()

	_, changed, code, err := e.RaiseTaskBudgetCoordinated(task, agent.BudgetFloors{TaskTokens: 500000})
	if code != http.StatusConflict || changed {
		t.Fatalf("terminal task raise: code=%d changed=%v err=%v, want 409/false", code, changed, err)
	}
	if got, _ := ledger.TaskBudget(); got != beforeCap {
		t.Fatalf("terminal refusal mutated the live ledger: %+v -> %+v", beforeCap, got)
	}
	if got := task.BudgetSnapshot(); got != beforeDTO {
		t.Fatalf("terminal refusal mutated the DTO snapshot: %+v -> %+v", beforeDTO, got)
	}
}

// #8: an atomic validate+apply means a floor below current spend+reserve is refused
// (409) with the live ledger left exactly as it was — no 200-with-live-raised and no
// partial mutation.
func TestCoordinatedRaiseBelowSpendRefusedNoMutation(t *testing.T) {
	for _, k := range budgetEnvKeys {
		t.Setenv(k, "")
	}
	id := "810"
	task := &Task{ID: id, notify: make(chan struct{}, 1)}
	m := &Manager{tasks: map[string]*Task{id: task}}
	e := NewEngine(m)
	ledger := agent.NewMeteringLedger(agent.NewBudget(300000, 0), agent.NewBudget(0, 0))
	ledger.RestoreSpend(agent.Spend{Tokens: 280000}) // 280k spent of 300k; reserve floor 20k → need 300k
	e.budgets.Store(id, ledger)
	beforeCap, _ := ledger.TaskBudget()

	_, changed, code, err := e.RaiseTaskBudgetCoordinated(task, agent.BudgetFloors{TaskTokens: 290000})
	if code != http.StatusConflict || changed {
		t.Fatalf("floor below spend+reserve: code=%d changed=%v err=%v, want 409/false", code, changed, err)
	}
	if got, _ := ledger.TaskBudget(); got != beforeCap {
		t.Fatalf("rejected raise mutated the live ledger: %+v -> %+v", beforeCap, got)
	}
}

// A raise and a settle contend on the per-task settleLock (and the raise further
// takes the ledger's l.mu and the manager's state locks under it). The single
// documented lock order — settleLock before l.mu, never the reverse — means the two
// never deadlock. Hammer both across several tasks and require completion well
// within a watchdog. Run under -race for the lock-order/atomicity guarantees.
func TestCoordinatedRaiseAlongsideSettleNoDeadlock(t *testing.T) {
	for _, k := range budgetEnvKeys {
		t.Setenv(k, "")
	}
	closed, err := sql.Open("pgx", "")
	if err != nil {
		t.Fatal(err)
	}
	closed.Close() // persist fails; the point is the lock interleaving, not a successful write

	ids := []string{"9001", "9002", "9003", "9004"}
	tasks := map[string]*Task{}
	for _, id := range ids {
		tasks[id] = &Task{ID: id, notify: make(chan struct{}, 1)}
	}
	m := &Manager{pg: &pgdb.DB{DB: closed}, tasks: tasks}
	e := NewEngine(m)
	e.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return nil, nil })
	for _, id := range ids {
		l := agent.NewMeteringLedger(agent.NewBudget(100000, 0), agent.NewBudget(0, 0))
		l.RestoreSpend(agent.Spend{Tokens: 10000})
		e.budgets.Store(id, l)
	}

	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for _, id := range ids {
			task := tasks[id]
			// One settle per task (a pre-cancelled ctx makes the final round bail fast),
			// hammered by many concurrent coordinated raises.
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				e.settleTask(ctx, task, true)
			}()
			for r := 0; r < 20; r++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					e.RaiseTaskBudgetCoordinated(task, agent.BudgetFloors{TaskTokens: 250000})
				}()
			}
		}
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("deadlock: concurrent raise + settle did not complete within 30s")
	}
}
