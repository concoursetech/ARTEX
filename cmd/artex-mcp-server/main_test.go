package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewAPIClientValidation(t *testing.T) {
	for _, bad := range []string{
		"",
		"   ",
		"file:///etc/passwd",
		"ftp://example.com",
		"http://user:pass@127.0.0.1:8787",
		"not-a-url",
	} {
		if _, err := newAPIClient(bad, "tok"); err == nil {
			t.Errorf("newAPIClient(%q) succeeded, want error", bad)
		}
	}
	c, err := newAPIClient("http://127.0.0.1:8787/", "secret-token")
	if err != nil {
		t.Fatalf("valid URL rejected: %v", err)
	}
	if c.baseURL != "http://127.0.0.1:8787" {
		t.Fatalf("baseURL = %q, want trimmed", c.baseURL)
	}
}

func TestAPIClientRefusesRedirectsAndRedactsToken(t *testing.T) {
	const secret = "artex-jwt-super-secret-value"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/redirect":
			http.Redirect(w, r, "http://evil.invalid/steal", http.StatusFound)
		case "/api/fail":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("echoed " + secret + " postgres://u:pw@db/artex"))
		}
	}))
	defer ts.Close()

	c, err := newAPIClient(ts.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.do(context.Background(), http.MethodGet, "/api/redirect", nil); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected redirect refusal, got %v", err)
	}
	_, err = c.do(context.Background(), http.MethodGet, "/api/fail", nil)
	if err == nil {
		t.Fatal("expected HTTP 500 error")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), ":pw@") {
		t.Fatalf("sensitive secret leaked in error: %v", err)
	}
}

func TestMCPStdioServeFullProtocolAndTools(t *testing.T) {
	const token = "bearer-test-token-123"
	var seenAuth []string
	var seenPaths []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		seenPaths = append(seenPaths, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/health":
			_, _ = w.Write([]byte(`{"ok":true,"version":"1.0"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/tasks":
			_, _ = w.Write([]byte(`{"tasks":[{"id":"12","status":"running"}],"active":"12"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/tasks":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("bad create body: %v", err)
			}
			if body["task_mode"] != "coverage" || body["coverage_profile"] != "web_api" {
				t.Errorf("unexpected create payload: %#v", body)
			}
			_, _ = w.Write([]byte(`{"id":"13","status":"queued","task_mode":"coverage"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/tasks/12/coverage/frontier":
			_, _ = w.Write([]byte(`{"task_mode":"coverage","open_count":2,"total_count":5}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/exploration/findings":
			_, _ = w.Write([]byte(`{"findings":[{"id":9,"severity":"high"}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/exploration/findings/9/retests":
			_, _ = w.Write([]byte(`{"retest":{"id":4,"status":"running"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	defer ts.Close()

	client, err := newAPIClient(ts.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	srv := newMCPServer(client)

	requests := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"artex_health","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"artex_create_task","arguments":{"description":"target https://app.test","goal":"audit api","task_mode":"coverage","coverage_profile":"web_api"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"artex_get_task_frontier","arguments":{"task_id":"12","limit":25}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"artex_list_findings","arguments":{"task_id":"12"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"artex_start_finding_retest","arguments":{"finding_id":"9","notes":"verify fix"}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"artex_get_task","arguments":{"task_id":"../etc/passwd"}}}`,
		`{"jsonrpc":"2.0","id":10,"method":"unknown/method"}`,
		`{not-valid-json`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.serve(context.Background(), strings.NewReader(requests), &out); err != nil {
		t.Fatalf("serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	// 12 input lines minus 1 notification = 11 responses.
	if len(lines) != 11 {
		t.Fatalf("got %d responses, want 11:\n%s", len(lines), out.String())
	}

	// Verify initialize.
	if !strings.Contains(lines[0], `"protocolVersion":"2024-11-05"`) {
		t.Errorf("bad initialize response: %s", lines[0])
	}
	// Verify tools/list exposes read/operator tools and never exposes approval bypass.
	if !strings.Contains(lines[2], `"artex_get_task_frontier"`) || strings.Contains(lines[2], `"decide_approval"`) {
		t.Errorf("unexpected tools/list: %s", lines[2])
	}
	// Verify path traversal task_id was rejected with isError:true and never hit HTTP server.
	if !strings.Contains(lines[8], `"isError":true`) || !strings.Contains(lines[8], "positive integer") {
		t.Errorf("expected invalid task_id error, got %s", lines[8])
	}
	// Verify unknown method (-32601) and parse error (-32700).
	if !strings.Contains(lines[9], `-32601`) {
		t.Errorf("expected -32601, got %s", lines[9])
	}
	if !strings.Contains(lines[10], `-32700`) {
		t.Errorf("expected -32700, got %s", lines[10])
	}

	for _, auth := range seenAuth {
		if auth != "Bearer "+token {
			t.Errorf("unexpected Authorization header: %q", auth)
		}
	}
	wantPaths := []string{
		"GET /api/health",
		"POST /api/tasks",
		"GET /api/tasks/12/coverage/frontier?limit=25",
		"GET /api/exploration/findings?task=12",
		"POST /api/exploration/findings/9/retests",
	}
	if strings.Join(seenPaths, "|") != strings.Join(wantPaths, "|") {
		t.Fatalf("seen paths = %#v, want %#v", seenPaths, wantPaths)
	}
}

func TestTemplateTaskControlAndCredentialTools(t *testing.T) {
	var seen []string
	bodies := map[string]map[string]any{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.RequestURI()
		seen = append(seen, key)
		if r.Body != nil && r.Method != http.MethodGet {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
				bodies[key] = body
			}
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/task-templates":
			_, _ = w.Write([]byte(`{"templates":[{"id":7,"name":"tpl","description":"tpl desc https://app.test","goal":"tpl goal","category_id":3,` +
				`"intercept_rules":[{"enabled":true,"action":"allow","kind":"exact_domain","pattern":"app.test","note":""}]}]}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer ts.Close()

	client, err := newAPIClient(ts.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	srv := newMCPServer(client)
	call := func(name, args string) (string, error) {
		return srv.callTool(context.Background(), name, json.RawMessage(args))
	}

	// Create from a template, with accounts and a timeout; Turbo is not passed.
	if _, err := call("artex_create_task", `{"template_id":"7","name":"run","timeout_minutes":90,"llm_profile_ids":[1],"source_task_ids":["4"],`+
		`"target_gate":true,"credentials":[{"domain":"app.test","username":"a@x.test","password":"pw","note":"applicant"}]}`); err != nil {
		t.Fatalf("create from template: %v", err)
	}
	create := bodies["POST /api/tasks"]
	if create["description"] != "tpl desc https://app.test" || create["goal"] != "tpl goal" || create["category_id"] != float64(3) {
		t.Errorf("template fields not copied: %#v", create)
	}
	if create["turbo"] != false || create["timeout_seconds"] != float64(5400) || create["target_gate"] != true {
		t.Errorf("unexpected safety fields: %#v", create)
	}
	if rules, _ := create["intercept_rules"].([]any); len(rules) != 1 {
		t.Errorf("template rules not copied: %#v", create["intercept_rules"])
	}
	if creds, _ := create["credentials"].([]any); len(creds) != 1 || creds[0].(map[string]any)["password"] != "pw" {
		t.Errorf("credentials not passed: %#v", create["credentials"])
	}

	// Explicit arguments override the template.
	if _, err := call("artex_create_task", `{"template_id":"7","goal":"override goal","turbo":true,"intercept_rules":[]}`); err != nil {
		t.Fatalf("create with overrides: %v", err)
	}
	if b := bodies["POST /api/tasks"]; b["goal"] != "override goal" || b["turbo"] != true {
		t.Errorf("overrides not applied: %#v", b)
	}

	// PATCH sends only the fields passed.
	if _, err := call("artex_update_task_template", `{"template_id":"7","goal":"new goal"}`); err != nil {
		t.Fatalf("update template: %v", err)
	}
	if b := bodies["PATCH /api/task-templates/7"]; len(b) != 1 || b["goal"] != "new goal" {
		t.Errorf("template patch should carry only goal: %#v", b)
	}

	mustOK := []struct{ name, args string }{
		{"artex_create_task_template", `{"name":"n","description":"d","goal":"g","intercept_rules":[{"action":"block","kind":"domain_suffix","pattern":"prod.test"}]}`},
		{"artex_list_task_templates", `{}`},
		{"artex_list_task_goals", `{"task_id":"5"}`},
		{"artex_edit_goal", `{"task_id":"5","goal_id":"8","text":"clarified goal"}`},
		{"artex_list_task_intents", `{"task_id":"5"}`},
		{"artex_control_intent", `{"task_id":"5","intent_id":"12","action":"resume"}`},
		{"artex_control_task", `{"task_id":"5","action":"pause"}`},
		{"artex_list_pending_approvals", `{"task_id":"5"}`},
		{"artex_list_pending_approvals", `{}`},
		{"artex_list_task_credentials", `{"task_id":"5"}`},
		{"artex_add_task_credential", `{"task_id":"5","domain":"app.test","username":"b@x.test","password":"pw2"}`},
	}
	for _, c := range mustOK {
		if _, err := call(c.name, c.args); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if b := bodies["POST /api/task-templates"]; b["intercept_rules"].([]any)[0].(map[string]any)["enabled"] != true {
		t.Errorf("omitted rule enabled should default to true: %#v", b)
	}
	if b := bodies["POST /api/tasks/5/credentials"]; b["username"] != "b@x.test" || b["password"] != "pw2" {
		t.Errorf("credential body: %#v", b)
	}

	// Rejected before any HTTP call.
	before := len(seen)
	mustFail := []struct{ name, args string }{
		{"artex_control_intent", `{"task_id":"5","intent_id":"12","action":"cancel"}`},
		{"artex_control_task", `{"task_id":"5","action":"delete"}`},
		{"artex_edit_goal", `{"task_id":"5","goal_id":"../1","text":"x"}`},
		{"artex_update_task_template", `{"template_id":"7"}`},
		{"artex_add_task_credential", `{"task_id":"5","domain":"","username":"u"}`},
		{"artex_create_task", `{"description":"d"}`},
		{"artex_create_task", `{"description":"d","goal":"g","source_task_ids":["x"]}`},
	}
	for _, c := range mustFail {
		if _, err := call(c.name, c.args); err == nil {
			t.Errorf("%s %s: expected an error", c.name, c.args)
		}
	}
	if len(seen) != before {
		t.Errorf("invalid calls reached the server: %v", seen[before:])
	}

	want := []string{
		"GET /api/task-templates",
		"POST /api/tasks",
		"GET /api/task-templates",
		"POST /api/tasks",
		"PATCH /api/task-templates/7",
		"POST /api/task-templates",
		"GET /api/task-templates",
		"GET /api/tasks/5/goals",
		"PATCH /api/tasks/5/goals/8",
		"GET /api/exploration/intents?task=5",
		"POST /api/tasks/5/intents/12/control",
		"POST /api/tasks/5/control",
		"GET /api/intercept/task/5?status=pending&page=1&size=100",
		"GET /api/intercept/pending",
		"GET /api/tasks/5/credentials",
		"POST /api/tasks/5/credentials",
	}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Fatalf("seen = %#v\nwant = %#v", seen, want)
	}
}

// artex_extend_task_timeout hits the right route with the right payload and
// validates its arguments.
func TestMCPExtendTaskTimeoutTool(t *testing.T) {
	var seen []string
	var bodies []map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer ts.Close()

	client, err := newAPIClient(ts.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	srv := newMCPServer(client)
	ctx := context.Background()

	// tools/list exposes the extend tool.
	found := false
	for _, tl := range srv.tools {
		if tl.Name == "artex_extend_task_timeout" {
			found = true
		}
	}
	if !found {
		t.Fatal("artex_extend_task_timeout missing from tools/list")
	}

	// Valid call.
	if _, err := srv.callTool(ctx, "artex_extend_task_timeout", json.RawMessage(`{"task_id":"12","seconds":900}`)); err != nil {
		t.Fatalf("extend: %v", err)
	}

	// Validation errors never reach the HTTP server.
	for _, tc := range []struct {
		tool, args, wantMsg string
	}{
		{"artex_extend_task_timeout", `{"task_id":"12","seconds":5000}`, "between 1 and 3600"},
		{"artex_extend_task_timeout", `{"task_id":"0","seconds":10}`, "positive integer"},
	} {
		_, err := srv.callTool(ctx, tc.tool, json.RawMessage(tc.args))
		if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
			t.Fatalf("%s(%s): err=%v, want containing %q", tc.tool, tc.args, err, tc.wantMsg)
		}
	}

	want := []string{"POST /api/tasks/12/extend"}
	if strings.Join(seen, "|") != strings.Join(want, "|") {
		t.Fatalf("seen paths = %#v, want %#v", seen, want)
	}
	if bodies[0]["seconds"] != float64(900) {
		t.Fatalf("extend payload wrong: %#v", bodies[0])
	}
}

func TestCreateTaskForwardsPerTaskBudget(t *testing.T) {
	var body map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/tasks" {
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"9","status":"created"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()
	client, err := newAPIClient(ts.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	srv := newMCPServer(client)
	call := func(args string) (string, error) {
		return srv.callTool(context.Background(), "artex_create_task", json.RawMessage(args))
	}

	// All four budget fields reach the POST body; a zero component is omitted.
	if _, err := call(`{"description":"d","goal":"g","task_budget_tokens":30000000,"task_budget_turns":1000,"intent_budget_tokens":3000000,"intent_budget_turns":0}`); err != nil {
		t.Fatalf("create with budget: %v", err)
	}
	if body["task_budget_tokens"] != float64(30000000) || body["task_budget_turns"] != float64(1000) || body["intent_budget_tokens"] != float64(3000000) {
		t.Errorf("budget fields not forwarded: %#v", body)
	}
	if _, present := body["intent_budget_turns"]; present {
		t.Errorf("a zero budget component should be omitted, got %#v", body["intent_budget_turns"])
	}

	// Out-of-range is rejected before any task is started.
	body = nil
	if _, err := call(`{"description":"d","goal":"g","task_budget_tokens":4398046511105}`); err == nil {
		t.Errorf("expected an error for a budget above the max")
	}
	if body != nil {
		t.Errorf("an over-range budget must not start a task, but a POST body was sent: %#v", body)
	}
}

func TestGetTaskEnrichesCoverageGaps(t *testing.T) {
	coverageEnabled := true
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/tasks/5":
			_, _ = w.Write([]byte(`{"id":"5","status":"done","goals_met":8,"goals_total":8,"findings":{"critical":0,"high":0,"medium":0,"low":0},"tokens":{"input_tokens":21529844}}`))
		case "/api/tasks/5/coverage/summary":
			if !coverageEnabled {
				_, _ = w.Write([]byte(`{"enabled":false}`))
				return
			}
			_, _ = w.Write([]byte(`{"enabled":true,"unexamined":["broken access control","unrestricted file upload / stored xss"],"open_gap_count":2,"completeness":{"complete":true,"state":"complete","caveat":"Run ended normally."}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()
	client, err := newAPIClient(ts.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	srv := newMCPServer(client)

	out, err := srv.callTool(context.Background(), "artex_get_task", json.RawMessage(`{"task_id":"5"}`))
	if err != nil {
		t.Fatalf("get_task: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("result not JSON: %v\n%s", err, out)
	}
	// Original task fields preserved (big token count intact via UseNumber).
	if m["id"] != "5" || m["status"] != "done" {
		t.Errorf("task fields lost: %#v", m)
	}
	if !strings.Contains(out, `"input_tokens":21529844`) {
		t.Errorf("large token count not preserved as an integer in output: %s", out)
	}
	cg, ok := m["coverage_gaps"].(map[string]any)
	if !ok {
		t.Fatalf("no coverage_gaps in result: %s", out)
	}
	if cg["tracked"] != true || fmt.Sprint(cg["untested_risk_class_count"]) != "2" || fmt.Sprint(cg["open_gap_count"]) != "2" {
		t.Errorf("coverage_gaps wrong: %#v", cg)
	}
	if _, hasWarn := cg["warning"]; !hasWarn {
		t.Errorf("expected a warning when risk classes are untested: %#v", cg)
	}
	classes, _ := cg["untested_risk_classes"].([]any)
	if len(classes) != 2 {
		t.Errorf("untested_risk_classes: %#v", cg["untested_risk_classes"])
	}

	// Coverage disabled → tracked:false, and get_task still returns the task.
	coverageEnabled = false
	out, err = srv.callTool(context.Background(), "artex_get_task", json.RawMessage(`{"task_id":"5"}`))
	if err != nil {
		t.Fatalf("get_task (cov disabled): %v", err)
	}
	_ = json.Unmarshal([]byte(out), &m)
	if cg, _ := m["coverage_gaps"].(map[string]any); cg["tracked"] != false {
		t.Errorf("expected tracked:false when coverage disabled: %#v", m["coverage_gaps"])
	}
	if m["id"] != "5" {
		t.Errorf("task still expected when coverage disabled: %#v", m)
	}
}

func TestWithCoverageGapsGuardsNullAndTrailing(t *testing.T) {
	sum := map[string]any{"tracked": true}
	// JSON null decodes to a nil map — must not panic, must return input unchanged.
	if got := withCoverageGaps("null", sum); got != "null" {
		t.Errorf("null body: got %q, want unchanged", got)
	}
	// Trailing data after the object: leave untouched.
	in := `{"id":"5"} {"x":1}`
	if got := withCoverageGaps(in, sum); got != in {
		t.Errorf("trailing data: got %q, want unchanged", got)
	}
	// A normal object gets the field spliced in.
	got := withCoverageGaps(`{"id":"5"}`, sum)
	var m map[string]any
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatalf("result not JSON: %v", err)
	}
	if _, ok := m["coverage_gaps"].(map[string]any); !ok {
		t.Errorf("coverage_gaps not spliced: %s", got)
	}
}
