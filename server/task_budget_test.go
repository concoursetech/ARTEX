package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/agent"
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

// #6: a budget value above the 32-bit int range (2,147,483,647) must be accepted
// on create — the insert params are cast to BIGINT — just as the raise path accepts
// them.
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

// #1: a runtime floor below a task's env-inherited cap must NOT be persisted as an
// explicit override (which a reload would then enforce in place of the larger env
// default). It stays inherited (NULL/0), so the effective cap survives a rebuild.
func TestRaiseBudgetSubEnvFloorStaysInherited(t *testing.T) {
	skipWithoutDSN(t)
	t.Setenv("ARTEX_TASK_BUDGET_TOKENS", "1000000") // finite env cap, inherited by the task
	t.Setenv("ARTEX_TASK_BUDGET_TURNS", "")
	t.Setenv("ARTEX_INTENT_BUDGET_TOKENS", "")
	t.Setenv("ARTEX_INTENT_BUDGET_TURNS", "")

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

	// No per-task override → the task inherits the 1,000,000 env cap.
	task, err := m.CreateTaskWithOptions("sub-env-floor", "goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })

	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/tasks/"+task.ID+"/budget", bytes.NewBufferString(`{"task_budget_tokens":500000}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("raise expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.PG().GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TaskBudgetTokens != 0 {
		t.Fatalf("sub-env floor persisted as override %d, want 0 (inherited)", got.TaskBudgetTokens)
	}
	// A ledger rebuilt from the reloaded override uses the env default, not 500k.
	if tb, _ := agent.BudgetsFor(agent.TaskBudgetConfig{TaskTokens: got.TaskBudgetTokens}); tb.Tokens != 1000000 {
		t.Fatalf("reload effective cap = %d, want the env default 1000000", tb.Tokens)
	}
}

// #1: a raise ABOVE an existing explicit (sub-env) override but still BELOW the env
// default must persist the RAISED value — the case floor-based persistence dropped
// (it compared the floor only to the env default, stored 0, and GREATEST kept the
// smaller stored override, so a rebuild lost the raise). Persisting the EFFECTIVE
// cap records 150,000, and a ledger rebuilt from it reproduces exactly that.
func TestRaiseBudgetAboveExistingOverrideBelowEnvPersistsRaise(t *testing.T) {
	skipWithoutDSN(t)
	t.Setenv("ARTEX_TASK_BUDGET_TOKENS", "1000000") // env default 1,000,000
	t.Setenv("ARTEX_TASK_BUDGET_TURNS", "")
	t.Setenv("ARTEX_INTENT_BUDGET_TOKENS", "")
	t.Setenv("ARTEX_INTENT_BUDGET_TURNS", "")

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

	// Explicit per-task override of 100,000 — below the 1,000,000 env default.
	task, err := m.CreateTaskWithOptions("override-raise", "goal", db.TaskCreateOptions{TaskBudgetTokens: 100000})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })

	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	// Raise to 150,000: above the 100,000 override, below the 1,000,000 env default.
	req := httptest.NewRequest("POST", "/api/tasks/"+task.ID+"/budget", bytes.NewBufferString(`{"task_budget_tokens":150000}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("raise expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	// The live ledger reflects the raise.
	l, err := s.engine.budgetFor(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := l.TaskBudget(); got.Tokens != 150000 {
		t.Fatalf("live ledger cap after raise = %d, want 150000", got.Tokens)
	}

	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.PG().GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	// Persisted as the raised value (NOT left at 100,000 and NOT dropped to 0/env).
	if got.TaskBudgetTokens != 150000 {
		t.Fatalf("raise above the existing override persisted as %d, want 150000 (#1)", got.TaskBudgetTokens)
	}
	// A rebuild from the stored override reproduces the raised cap — live == DB == reload.
	if tb, _ := agent.BudgetsFor(agent.TaskBudgetConfig{TaskTokens: got.TaskBudgetTokens}); tb.Tokens != 150000 {
		t.Fatalf("reload effective cap = %d, want the persisted 150000", tb.Tokens)
	}
}
