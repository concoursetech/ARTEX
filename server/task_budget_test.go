package server

import (
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// A per-task budget set at creation round-trips through the DB: each component is
// stored when set and left NULL (0 = env default) when omitted.
func TestCreateTaskWithBudgetPersists(t *testing.T) {
	skipWithoutDSN(t)

	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if m.pg == nil {
		db.SkipNoPG(t)
	}

	task, err := m.CreateTaskWithOptions("budget-create", "goal", db.TaskCreateOptions{
		TaskBudgetTokens:  150000,
		IntentBudgetTurns: 5,
		// TaskBudgetTurns / IntentBudgetTokens omitted → stay NULL (env default).
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })

	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.PG().GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TaskBudgetTokens != 150000 || got.IntentBudgetTurns != 5 || got.TaskBudgetTurns != 0 || got.IntentBudgetTokens != 0 {
		t.Fatalf("budget not persisted as set (0 = NULL/env default): %+v", got)
	}
}

// A budget value above the 32-bit int range (2,147,483,647) must be accepted on
// create — the insert params are cast to BIGINT.
func TestCreateTaskAcceptsBigIntBudget(t *testing.T) {
	skipWithoutDSN(t)

	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if m.pg == nil {
		db.SkipNoPG(t)
	}

	const big = int64(3_000_000_000) // > 2,147,483,647 (max int4)
	task, err := m.CreateTaskWithOptions("bigint-budget", "goal", db.TaskCreateOptions{
		TaskBudgetTokens:   big,
		IntentBudgetTokens: big,
	})
	if err != nil {
		t.Fatalf("create with a >2.1B budget failed (int4 inference?): %v", err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })

	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.PG().GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TaskBudgetTokens != big || got.IntentBudgetTokens != big {
		t.Fatalf("big budget not round-tripped: task=%d intent=%d, want %d", got.TaskBudgetTokens, got.IntentBudgetTokens, big)
	}
}
