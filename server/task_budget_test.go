package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

func TestRaiseTaskBudgetHTTPHandlerAndLiveLedger(t *testing.T) {
	skipWithoutDSN(t)

	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if m.pg == nil {
		db.SkipNoPG(t)
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := New(ctx, m, "", m.dir, m.dir)
	t.Cleanup(func() { stopTestServer(t, s, cancel) })

	// A task created with an explicit per-task token budget.
	task, err := m.CreateTaskWithOptions("budget-test", "Audit https://target.example.test", db.TaskCreateOptions{
		TaskBudgetTokens: 100000,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })

	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}

	post := func(id, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/tasks/"+id+"/budget", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. 400 on invalid bodies: no positive component, negatives, bad json.
	for _, body := range []string{`{}`, `{"task_budget_tokens":0}`, `{"task_budget_tokens":-5}`, `not-json`} {
		if rec := post(task.ID, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s: expected 400, got %d (%s)", body, rec.Code, rec.Body.String())
		}
	}

	// 2. 404 on an unknown task.
	if rec := post("999999", `{"task_budget_tokens":300000}`); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}

	// 3. 200 raises the stored budget AND the live ledger cap.
	rec := post(task.ID, `{"task_budget_tokens":300000,"intent_budget_tokens":40000}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		ID                 string `json:"id"`
		TaskBudgetTokens   int64  `json:"task_budget_tokens"`
		IntentBudgetTokens int64  `json:"intent_budget_tokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ID != task.ID || resp.TaskBudgetTokens != 300000 || resp.IntentBudgetTokens != 40000 {
		t.Fatalf("unexpected raise response: %+v", resp)
	}
	l, err := s.engine.budgetFor(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, intent := l.TaskBudget(); got.Tokens != 300000 || intent.Tokens != 40000 {
		t.Fatalf("live ledger not raised: task=%+v intent=%+v", got, intent)
	}

	// 4. A floor below the current cap never lowers it (idempotent), still 200.
	rec = post(task.ID, `{"task_budget_tokens":50000}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent raise expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if got, _ := l.TaskBudget(); got.Tokens != 300000 {
		t.Fatalf("a lower floor lowered the cap to %d", got.Tokens)
	}

	// 5. A floor below current spend + reserve is rejected with 409.
	l.Record(llm.Usage{InputTokens: 280000}) // spent 280k of the 300k cap
	rec = post(task.ID, `{"task_budget_tokens":290000}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for a floor below spend+reserve, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 6. Terminal task is refused with 409 (revive via the goal-edit path first).
	if err := m.SetTaskStatus(task.ID, "done"); err != nil {
		t.Fatal(err)
	}
	rec = post(task.ID, `{"task_budget_tokens":500000}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on a terminal task, got %d (%s)", rec.Code, rec.Body.String())
	}
}

// A per-task budget set at creation round-trips through the DB and the detail DTO,
// and RaiseTaskBudget persists the absolute-floor (GREATEST) semantics.
func TestCreateTaskWithBudgetAndDBRaise(t *testing.T) {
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

	// Floor semantics: raising below the stored value keeps it; above raises it.
	out, err := m.RaiseTaskBudget(task.ID, db.TaskBudget{TaskTokens: 100000, TaskTurns: 12})
	if err != nil {
		t.Fatal(err)
	}
	if out.TaskTokens != 150000 || out.TaskTurns != 12 {
		t.Fatalf("GREATEST floor semantics wrong: %+v", out)
	}
}
