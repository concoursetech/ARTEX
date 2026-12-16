// Command artex-mcp-server exposes a running ARTEX instance over the Model
// Context Protocol (MCP) JSON-RPC 2.0 stdio transport so external MCP clients
// and IDEs can inspect tasks, coverage, findings, and reports or launch tasks
// and finding retests through ARTEX's authenticated HTTP API.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/config"
)

// serverVersion is reported in initialize; release images set it with
// -ldflags "-X main.serverVersion=<tag>".
var serverVersion = "0.4.0"

const (
	protocolVersion  = "2024-11-05"
	serverName       = "artex-mcp-server"
	maxRPCRequest    = 1 << 20 // 1 MiB
	maxHTTPBodyBytes = 512 << 10
	defaultTimeout   = 30 * time.Second
)

type apiClient struct {
	baseURL string
	token   string
	http    *http.Client
}

func newAPIClient(rawURL, token string) (*apiClient, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, errors.New("ARTEX_URL is required (for example http://127.0.0.1:8787)")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid ARTEX_URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("ARTEX_URL must be an http:// or https:// URL with a host")
	}
	if u.User != nil {
		return nil, errors.New("ARTEX_URL must not embed credentials; pass ARTEX_TOKEN instead")
	}
	base := strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/")
	return &apiClient{
		baseURL: base,
		token:   strings.TrimSpace(token),
		http: &http.Client{
			Timeout: defaultTimeout,
			// Never follow redirects so the Bearer token cannot leak to another origin.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (c *apiClient) do(ctx context.Context, method, path string, body any) (string, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return "", fmt.Errorf("marshal request: %w", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, r)
	if err != nil {
		return "", errors.New(config.Redact(err.Error()))
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("request failed: %s", c.sanitizeErr(err.Error()))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBodyBytes+1))
	if err != nil {
		return "", fmt.Errorf("read response: %s", c.sanitizeErr(err.Error()))
	}
	truncated := false
	if len(raw) > maxHTTPBodyBytes {
		raw = raw[:maxHTTPBodyBytes]
		truncated = true
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return "", fmt.Errorf("ARTEX server returned redirect HTTP %d (redirects are refused to protect credentials)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(c.sanitizeErr(string(raw)))
		if len(snippet) > 512 {
			snippet = snippet[:512] + "..."
		}
		return "", fmt.Errorf("ARTEX API HTTP %d: %s", resp.StatusCode, snippet)
	}
	out := string(raw)
	if truncated {
		out += "\n[response truncated at 512 KiB]"
	}
	return out, nil
}

func (c *apiClient) sanitizeErr(s string) string {
	s = config.Redact(s)
	if c.token != "" {
		s = strings.ReplaceAll(s, c.token, "[REDACTED]")
	}
	return s
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type toolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
}

type mcpTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema map[string]any  `json:"inputSchema"`
	Annotations toolAnnotations `json:"annotations"`
}

type mcpServer struct {
	client *apiClient
	tools  []mcpTool
}

func newMCPServer(client *apiClient) *mcpServer {
	obj := func(props map[string]any, required ...string) map[string]any {
		m := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			m["required"] = required
		}
		return m
	}
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	ro := toolAnnotations{ReadOnlyHint: true, DestructiveHint: false}
	wr := toolAnnotations{ReadOnlyHint: false, DestructiveHint: false}

	return &mcpServer{
		client: client,
		tools: []mcpTool{
			{
				Name:        "artex_health",
				Description: "Check ARTEX server health, version, and build commit.",
				InputSchema: obj(map[string]any{}),
				Annotations: ro,
			},
			{
				Name:        "artex_list_tasks",
				Description: "List ARTEX penetration testing tasks and the active task ID.",
				InputSchema: obj(map[string]any{}),
				Annotations: ro,
			},
			{
				Name: "artex_get_task",
				Description: "Get detailed metadata and status for a single ARTEX task. Includes a " +
					"`coverage_gaps` summary (untested risk classes and open gaps from the coverage " +
					"ledger): a task with 0 findings but unexamined risk classes is an incomplete run, " +
					"not a clean pass.",
				InputSchema: obj(map[string]any{"task_id": str("numeric task ID")}, "task_id"),
				Annotations: ro,
			},
			{
				Name: "artex_create_task",
				Description: "Create AND IMMEDIATELY START a new ARTEX task (ARTEX has no draft state). " +
					"Either pass description and goal, or a template_id whose description, goal, category and task-level " +
					"intercept rules are copied (explicit arguments override the template). Optional: test-account " +
					"credentials, timeout, per-task token/turn budgets, LLM profile chain, source tasks, target gate, and " +
					"Turbo. Turbo defaults to OFF here (the server default is on): pass turbo=true only to auto-accept " +
					"approval requests. Per-task budgets are set only at creation; 0/omitted uses the ARTEX_*_BUDGET_* env default.",
				InputSchema: obj(map[string]any{
					"name":                 str("optional display name for the task"),
					"template_id":          str("optional numeric task template ID to copy description, goal, category and intercept rules from"),
					"description":          str("target scope, context, and instructions (required unless template_id is given)"),
					"goal":                 str("primary security testing objective (required unless template_id is given)"),
					"task_mode":            map[string]any{"type": "string", "enum": []string{"goal", "coverage"}, "description": "optional execution mode (default goal)"},
					"coverage_profile":     map[string]any{"type": "string", "enum": []string{"web_api", "auth_access", "recon_surface"}, "description": "optional coverage profile when task_mode is coverage"},
					"category_id":          map[string]any{"type": "integer", "minimum": 1, "description": "optional task category ID (overrides the template's)"},
					"credentials":          credentialsSchema,
					"intercept_rules":      interceptRulesSchema,
					"timeout_minutes":      map[string]any{"type": "integer", "minimum": 0, "description": "optional task timeout in minutes; 0 or omitted = no limit"},
					"llm_profile_ids":      map[string]any{"type": "array", "items": map[string]any{"type": "integer", "minimum": 1}, "description": "optional ordered LLM profile chain; the first entry is used initially"},
					"llm_rotate":           map[string]any{"type": "boolean", "description": "optional: rotate worker intents across llm_profile_ids"},
					"source_task_ids":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "optional numeric IDs of earlier tasks whose results this task inherits read-only"},
					"target_gate":          map[string]any{"type": "boolean", "description": "optional approval gate for new targets; omitted = server default (on when intercept rules are set)"},
					"turbo":                map[string]any{"type": "boolean", "description": "optional: auto-accept approval requests; default false"},
					"task_budget_tokens":   budgetField("task token budget for the whole task"),
					"task_budget_turns":    budgetField("task turn budget for the whole task"),
					"intent_budget_tokens": budgetField("per-worker-run token budget"),
					"intent_budget_turns":  budgetField("per-worker-run turn budget"),
				}),
				Annotations: wr,
			},
			{
				Name:        "artex_list_findings",
				Description: "List vulnerability findings, optionally filtered to a single task_id.",
				InputSchema: obj(map[string]any{"task_id": str("optional numeric task ID filter")}),
				Annotations: ro,
			},
			{
				Name:        "artex_get_task_coverage",
				Description: "Get asset test coverage and coverage gaps for a task.",
				InputSchema: obj(map[string]any{"task_id": str("numeric task ID")}, "task_id"),
				Annotations: ro,
			},
			{
				Name:        "artex_get_task_frontier",
				Description: "Get the Active-SLAM coverage frontier report for a coverage-mode task.",
				InputSchema: obj(map[string]any{
					"task_id": str("numeric task ID"),
					"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "description": "optional max uncovered cells (default 50)"},
				}, "task_id"),
				Annotations: ro,
			},
			{
				Name:        "artex_get_task_egress",
				Description: "Get the applied sandbox egress allowlist and recent proxy decisions for a task.",
				InputSchema: obj(map[string]any{"task_id": str("numeric task ID")}, "task_id"),
				Annotations: ro,
			},
			{
				Name:        "artex_get_task_report",
				Description: "Get the structured vulnerability report for a task.",
				InputSchema: obj(map[string]any{"task_id": str("numeric task ID")}, "task_id"),
				Annotations: ro,
			},
			{
				Name:        "artex_start_finding_retest",
				Description: "Start an independent vulnerability retest session for a finding.",
				InputSchema: obj(map[string]any{
					"finding_id": str("numeric standalone finding ID"),
					"notes":      str("optional supplementary operator notes for the retest"),
				}, "finding_id"),
				Annotations: wr,
			},
			{
				Name:        "artex_list_task_templates",
				Description: "List saved task templates (name, description, goal, category and task-level intercept rules).",
				InputSchema: obj(map[string]any{}),
				Annotations: ro,
			},
			{
				Name:        "artex_create_task_template",
				Description: "Save a reusable task template. A template never starts a task; use it with artex_create_task template_id or the New task form.",
				InputSchema: obj(map[string]any{
					"name":            str("unique template name"),
					"description":     str("target scope, context, and instructions"),
					"goal":            str("primary security testing objective"),
					"category_id":     map[string]any{"type": "integer", "minimum": 1, "description": "optional task category ID"},
					"intercept_rules": interceptRulesSchema,
				}, "name", "description", "goal"),
				Annotations: wr,
			},
			{
				Name:        "artex_update_task_template",
				Description: "Update fields of a saved task template. Only the fields passed are changed; intercept_rules, when passed, replaces the whole rule list.",
				InputSchema: obj(map[string]any{
					"template_id":     str("numeric task template ID"),
					"name":            str("optional new name"),
					"description":     str("optional new description"),
					"goal":            str("optional new goal"),
					"category_id":     map[string]any{"type": "integer", "minimum": 1, "description": "optional new task category ID"},
					"intercept_rules": interceptRulesSchema,
				}, "template_id"),
				Annotations: wr,
			},
			{
				Name:        "artex_list_task_goals",
				Description: "List a task's goals with their state (open, met, abandoned).",
				InputSchema: obj(map[string]any{"task_id": str("numeric task ID")}, "task_id"),
				Annotations: ro,
			},
			{
				Name:        "artex_edit_goal",
				Description: "Edit the text (and optionally vulnclass) of an OPEN goal. This wakes the planner and revives a finished task (done/failed/timeout) back to running, starting a fresh timeout window.",
				InputSchema: obj(map[string]any{
					"task_id":   str("numeric task ID"),
					"goal_id":   str("numeric goal ID"),
					"text":      str("new goal text"),
					"vulnclass": str("optional vulnerability class label"),
				}, "task_id", "goal_id", "text"),
				Annotations: wr,
			},
			{
				Name:        "artex_list_task_intents",
				Description: "List a task's intents (units of worker work) with their state (open, running, paused, done, blocked, deleted).",
				InputSchema: obj(map[string]any{"task_id": str("numeric task ID")}, "task_id"),
				Annotations: ro,
			},
			{
				Name:        "artex_control_intent",
				Description: "Pause a running intent or resume a paused one. Deleting intents is not exposed.",
				InputSchema: obj(map[string]any{
					"task_id":   str("numeric task ID"),
					"intent_id": str("numeric intent ID"),
					"action":    map[string]any{"type": "string", "enum": []string{"pause", "resume"}},
				}, "task_id", "intent_id", "action"),
				Annotations: wr,
			},
			{
				Name:        "artex_control_task",
				Description: "Pause a running task or resume a paused one. A finished task cannot be resumed here; edit an open goal with artex_edit_goal to revive it.",
				InputSchema: obj(map[string]any{
					"task_id": str("numeric task ID"),
					"action":  map[string]any{"type": "string", "enum": []string{"pause", "resume"}},
				}, "task_id", "action"),
				Annotations: wr,
			},
			{
				Name:        "artex_list_pending_approvals",
				Description: "List approval requests waiting for an operator (target gate and command interception), optionally for one task. Read-only: approving or denying stays human-only in the ARTEX web UI.",
				InputSchema: obj(map[string]any{"task_id": str("optional numeric task ID filter")}),
				Annotations: ro,
			},
			{
				Name:        "artex_list_task_credentials",
				Description: "List a task's test-account credentials. Passwords are masked by the server.",
				InputSchema: obj(map[string]any{"task_id": str("numeric task ID")}, "task_id"),
				Annotations: ro,
			},
			{
				Name:        "artex_add_task_credential",
				Description: "Add or update one test-account credential on a task (upserted by domain + username). An empty password asks the agent to register the account and record the password itself.",
				InputSchema: obj(map[string]any{
					"task_id":  str("numeric task ID"),
					"domain":   str("host the account belongs to"),
					"username": str("login username or email"),
					"password": str("password; empty = agent generates"),
					"note":     str("optional note for the agent (role, how to sign in)"),
				}, "task_id", "domain", "username"),
				Annotations: wr,
			},
			{
				Name:        "artex_extend_task_timeout",
				Description: "Extend a task's wall-clock timeout by adding seconds to its remaining timeout budget. The task must be non-terminal and already have a timeout configured.",
				InputSchema: obj(map[string]any{
					"task_id": str("numeric task ID"),
					"seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 3600, "description": "seconds to add to the task timeout budget (1-3600)"},
				}, "task_id", "seconds"),
				Annotations: wr,
			},
		},
	}
}

// maxTaskBudgetValue mirrors the server's per-task budget bound (server.go);
// a value above it is rejected by the create API, so reject it here too.
const maxTaskBudgetValue = int64(1) << 42

// budgetField describes one optional per-task budget component (0 = env default).
func budgetField(desc string) map[string]any {
	return map[string]any{
		"type": "integer", "minimum": 0, "maximum": maxTaskBudgetValue,
		"description": "optional " + desc + "; 0/omitted = ARTEX_*_BUDGET_* env default",
	}
}

// credentialsSchema describes test accounts passed at task creation.
var credentialsSchema = map[string]any{
	"type":        "array",
	"description": "optional test accounts; an empty password asks the agent to register the account",
	"items": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"domain":   map[string]any{"type": "string"},
			"username": map[string]any{"type": "string"},
			"password": map[string]any{"type": "string"},
			"note":     map[string]any{"type": "string"},
		},
		"required":             []string{"domain", "username"},
		"additionalProperties": false,
	},
}

// interceptRulesSchema describes task-level allow/block rules.
var interceptRulesSchema = map[string]any{
	"type":        "array",
	"description": "optional task-level asset rules; allow rules also enter the sandbox egress scope",
	"items": map[string]any{
		"type": "object",
		"properties": map[string]any{
			"enabled": map[string]any{"type": "boolean"},
			"action":  map[string]any{"type": "string", "enum": []string{"allow", "block"}},
			"kind":    map[string]any{"type": "string", "enum": []string{"exact_domain", "domain_suffix", "fuzzy_domain", "exact_ip", "fuzzy_ip", "cidr", "exact_url", "fuzzy_url"}},
			"pattern": map[string]any{"type": "string"},
			"note":    map[string]any{"type": "string"},
		},
		"required":             []string{"action", "kind", "pattern"},
		"additionalProperties": false,
	},
}

type credentialArg struct {
	Domain   string `json:"domain"`
	Username string `json:"username"`
	Password string `json:"password"`
	Note     string `json:"note"`
}

type interceptRuleArg struct {
	Enabled *bool  `json:"enabled"`
	Action  string `json:"action"`
	Kind    string `json:"kind"`
	Pattern string `json:"pattern"`
	Note    string `json:"note"`
}

// ruleList normalizes rule arguments; omitted enabled means enabled.
func ruleList(in []interceptRuleArg) []map[string]any {
	out := make([]map[string]any, 0, len(in))
	for _, r := range in {
		enabled := r.Enabled == nil || *r.Enabled
		out = append(out, map[string]any{
			"enabled": enabled, "action": strings.TrimSpace(r.Action), "kind": strings.TrimSpace(r.Kind),
			"pattern": strings.TrimSpace(r.Pattern), "note": strings.TrimSpace(r.Note),
		})
	}
	return out
}

type taskTemplate struct {
	ID             json.Number       `json:"id"`
	Description    string            `json:"description"`
	Goal           string            `json:"goal"`
	CategoryID     *int64            `json:"category_id"`
	InterceptRules []json.RawMessage `json:"intercept_rules"`
}

// fetchTemplate finds one template by ID in the template list (the API has no
// single-template GET route).
func (s *mcpServer) fetchTemplate(ctx context.Context, id string) (*taskTemplate, error) {
	raw, err := s.client.do(ctx, http.MethodGet, "/api/task-templates", nil)
	if err != nil {
		return nil, err
	}
	var list struct {
		Templates []taskTemplate `json:"templates"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("decode task templates: %w", err)
	}
	for i := range list.Templates {
		if list.Templates[i].ID.String() == id {
			return &list.Templates[i], nil
		}
	}
	return nil, fmt.Errorf("task template %s not found", id)
}

// taskArg decodes rawArgs and validates its task_id.
func taskArg(rawArgs json.RawMessage) (string, error) {
	var a struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(rawArgs, &a); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	return validateNumericID(a.TaskID, "task_id")
}

// coverageSummary fetches a task's coverage ledger and returns a compact gap
// summary, so an operator reading a task sees untested risk classes next to the
// findings count — "0 findings" is not a clean pass while classes are unexamined
// (the ARTEX coverage ledger, not the finding count, is the completeness signal).
// It never fails the caller: any error, or a task without coverage tracking,
// yields a {"tracked": false} note.
func (s *mcpServer) coverageSummary(ctx context.Context, id string) map[string]any {
	// A short, dedicated deadline: a slow coverage read must not hold up the
	// already-fetched task or the serial stdio loop.
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// The compact, read-only summary endpoint: no coverage entries, no frontier
	// refresh (so this read never writes), small enough not to hit the body cap.
	body, err := s.client.do(cctx, http.MethodGet, "/api/tasks/"+id+"/coverage/summary", nil)
	if err != nil {
		return map[string]any{"tracked": false, "note": "coverage ledger not available for this task"}
	}
	var c struct {
		Enabled      bool     `json:"enabled"`
		Unexamined   []string `json:"unexamined"`
		OpenGapCount int      `json:"open_gap_count"`
		Completeness *struct {
			Complete bool   `json:"complete"`
			State    string `json:"state"`
			Caveat   string `json:"caveat"`
		} `json:"completeness"`
	}
	if err := json.Unmarshal([]byte(body), &c); err != nil {
		return map[string]any{"tracked": false, "note": "coverage ledger not parseable"}
	}
	if !c.Enabled {
		return map[string]any{"tracked": false, "note": "asset coverage is disabled for this task"}
	}
	untested := c.Unexamined
	if untested == nil {
		untested = []string{}
	}
	out := map[string]any{
		"tracked":                   true,
		"untested_risk_classes":     untested,
		"untested_risk_class_count": len(untested),
		"open_gap_count":            c.OpenGapCount,
	}
	if c.Completeness != nil {
		out["completeness_state"] = c.Completeness.State
		out["complete"] = c.Completeness.Complete
	}
	switch {
	case len(untested) > 0:
		out["warning"] = fmt.Sprintf("%d risk class(es) were never tested; a 0-finding result is NOT a clean pass until these are covered. Read artex_get_task_report for detail.", len(untested))
	case c.OpenGapCount > 0:
		out["warning"] = fmt.Sprintf("%d coverage gap(s) unresolved; a 0-finding result is not a clean pass until they are closed. Read artex_get_task_report for detail.", c.OpenGapCount)
	case c.Completeness != nil && !c.Completeness.Complete && c.Completeness.Caveat != "":
		out["warning"] = c.Completeness.Caveat
	}
	return out
}

// withCoverageGaps splices the coverage summary into a task JSON object under
// "coverage_gaps". On any parse/marshal error it returns the task JSON unchanged,
// so enrichment never breaks the tool.
func withCoverageGaps(taskJSON string, summary map[string]any) string {
	dec := json.NewDecoder(strings.NewReader(taskJSON))
	dec.UseNumber()
	var m map[string]any
	// A non-object body (including JSON null, which decodes to a nil map) or any
	// trailing data after the object: leave the response untouched rather than
	// panic on a nil-map write or silently drop trailing bytes.
	if err := dec.Decode(&m); err != nil || m == nil {
		return taskJSON
	}
	if dec.More() {
		return taskJSON
	}
	m["coverage_gaps"] = summary
	b, err := json.Marshal(m)
	if err != nil {
		return taskJSON
	}
	return string(b)
}

func validateNumericID(raw, label string) (string, error) {
	s := strings.TrimSpace(raw)
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return "", fmt.Errorf("invalid %s: must be a positive integer", label)
	}
	return strconv.FormatInt(n, 10), nil
}

func (s *mcpServer) callTool(ctx context.Context, name string, rawArgs json.RawMessage) (string, error) {
	if len(bytes.TrimSpace(rawArgs)) == 0 {
		rawArgs = json.RawMessage(`{}`)
	}
	switch name {
	case "artex_health":
		return s.client.do(ctx, http.MethodGet, "/api/health", nil)
	case "artex_list_tasks":
		return s.client.do(ctx, http.MethodGet, "/api/tasks", nil)
	case "artex_get_task":
		var a struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		id, err := validateNumericID(a.TaskID, "task_id")
		if err != nil {
			return "", err
		}
		raw, err := s.client.do(ctx, http.MethodGet, "/api/tasks/"+id, nil)
		if err != nil {
			return "", err
		}
		// Enrich with a coverage-gap summary so untested risk classes appear next
		// to the findings count. A task with 0 findings but unexamined risk
		// classes is an incomplete run, not a clean pass.
		return withCoverageGaps(raw, s.coverageSummary(ctx, id)), nil
	case "artex_create_task":
		var a struct {
			Name            string             `json:"name"`
			TemplateID      string             `json:"template_id"`
			Description     string             `json:"description"`
			Goal            string             `json:"goal"`
			TaskMode        string             `json:"task_mode"`
			CoverageProfile string             `json:"coverage_profile"`
			CategoryID      *int64             `json:"category_id"`
			Credentials     []credentialArg    `json:"credentials"`
			InterceptRules  []interceptRuleArg `json:"intercept_rules"`
			TimeoutMinutes  int                `json:"timeout_minutes"`
			LLMProfileIDs   []int64            `json:"llm_profile_ids"`
			LLMRotate       *bool              `json:"llm_rotate"`
			SourceTaskIDs   []string           `json:"source_task_ids"`
			TargetGate      *bool              `json:"target_gate"`
			Turbo           *bool              `json:"turbo"`
			// Per-task run budgets, set only at creation; 0/omitted = env default.
			TaskBudgetTokens   int64 `json:"task_budget_tokens"`
			TaskBudgetTurns    int64 `json:"task_budget_turns"`
			IntentBudgetTokens int64 `json:"intent_budget_tokens"`
			IntentBudgetTurns  int64 `json:"intent_budget_turns"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		for _, b := range []struct {
			name string
			v    int64
		}{
			{"task_budget_tokens", a.TaskBudgetTokens}, {"task_budget_turns", a.TaskBudgetTurns},
			{"intent_budget_tokens", a.IntentBudgetTokens}, {"intent_budget_turns", a.IntentBudgetTurns},
		} {
			if b.v < 0 || b.v > maxTaskBudgetValue {
				return "", fmt.Errorf("%s must be between 0 and %d (0 = env default)", b.name, maxTaskBudgetValue)
			}
		}
		description, goal := strings.TrimSpace(a.Description), strings.TrimSpace(a.Goal)
		categoryID := a.CategoryID
		var rules any
		if strings.TrimSpace(a.TemplateID) != "" {
			tid, err := validateNumericID(a.TemplateID, "template_id")
			if err != nil {
				return "", err
			}
			tpl, err := s.fetchTemplate(ctx, tid)
			if err != nil {
				return "", err
			}
			if description == "" {
				description = tpl.Description
			}
			if goal == "" {
				goal = tpl.Goal
			}
			if categoryID == nil {
				categoryID = tpl.CategoryID
			}
			if len(tpl.InterceptRules) > 0 {
				rules = tpl.InterceptRules
			}
		}
		if a.InterceptRules != nil {
			rules = ruleList(a.InterceptRules)
		}
		if description == "" || goal == "" {
			return "", errors.New("description and goal are required (directly or through template_id)")
		}
		if a.TimeoutMinutes < 0 {
			return "", errors.New("timeout_minutes must not be negative")
		}
		sources := make([]string, 0, len(a.SourceTaskIDs))
		for _, raw := range a.SourceTaskIDs {
			id, err := validateNumericID(raw, "source_task_ids entry")
			if err != nil {
				return "", err
			}
			sources = append(sources, id)
		}
		for _, c := range a.Credentials {
			if strings.TrimSpace(c.Domain) == "" || strings.TrimSpace(c.Username) == "" {
				return "", errors.New("each credential needs a domain and a username")
			}
		}
		payload := map[string]any{
			"name":        strings.TrimSpace(a.Name),
			"description": description,
			"goal":        goal,
			// Turbo auto-accepts approvals; through this tool it must be asked for explicitly.
			"turbo": a.Turbo != nil && *a.Turbo,
		}
		if m := strings.TrimSpace(a.TaskMode); m != "" {
			payload["task_mode"] = m
		}
		if p := strings.TrimSpace(a.CoverageProfile); p != "" {
			payload["coverage_profile"] = p
		}
		if categoryID != nil {
			payload["category_id"] = *categoryID
		}
		if rules != nil {
			payload["intercept_rules"] = rules
		}
		if len(a.Credentials) > 0 {
			payload["credentials"] = a.Credentials
		}
		if a.TimeoutMinutes > 0 {
			payload["timeout_seconds"] = a.TimeoutMinutes * 60
		}
		if len(a.LLMProfileIDs) > 0 {
			payload["llm_profile_ids"] = a.LLMProfileIDs
		}
		if a.LLMRotate != nil {
			payload["llm_rotate"] = *a.LLMRotate
		}
		if len(sources) > 0 {
			payload["source_task_ids"] = sources
		}
		if a.TargetGate != nil {
			payload["target_gate"] = *a.TargetGate
		}
		if a.TaskBudgetTokens > 0 {
			payload["task_budget_tokens"] = a.TaskBudgetTokens
		}
		if a.TaskBudgetTurns > 0 {
			payload["task_budget_turns"] = a.TaskBudgetTurns
		}
		if a.IntentBudgetTokens > 0 {
			payload["intent_budget_tokens"] = a.IntentBudgetTokens
		}
		if a.IntentBudgetTurns > 0 {
			payload["intent_budget_turns"] = a.IntentBudgetTurns
		}
		return s.client.do(ctx, http.MethodPost, "/api/tasks", payload)
	case "artex_list_findings":
		var a struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		path := "/api/exploration/findings"
		if strings.TrimSpace(a.TaskID) != "" {
			id, err := validateNumericID(a.TaskID, "task_id")
			if err != nil {
				return "", err
			}
			path += "?task=" + url.QueryEscape(id)
		}
		return s.client.do(ctx, http.MethodGet, path, nil)
	case "artex_get_task_coverage":
		var a struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		id, err := validateNumericID(a.TaskID, "task_id")
		if err != nil {
			return "", err
		}
		return s.client.do(ctx, http.MethodGet, "/api/tasks/"+id+"/coverage", nil)
	case "artex_get_task_frontier":
		var a struct {
			TaskID string `json:"task_id"`
			Limit  int    `json:"limit"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		id, err := validateNumericID(a.TaskID, "task_id")
		if err != nil {
			return "", err
		}
		path := "/api/tasks/" + id + "/coverage/frontier"
		if a.Limit > 0 {
			if a.Limit > 200 {
				a.Limit = 200
			}
			path += "?limit=" + strconv.Itoa(a.Limit)
		}
		return s.client.do(ctx, http.MethodGet, path, nil)
	case "artex_get_task_egress":
		var a struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		id, err := validateNumericID(a.TaskID, "task_id")
		if err != nil {
			return "", err
		}
		return s.client.do(ctx, http.MethodGet, "/api/tasks/"+id+"/egress", nil)
	case "artex_get_task_report":
		var a struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		id, err := validateNumericID(a.TaskID, "task_id")
		if err != nil {
			return "", err
		}
		return s.client.do(ctx, http.MethodGet, "/api/report?task="+url.QueryEscape(id), nil)
	case "artex_start_finding_retest":
		var a struct {
			FindingID string `json:"finding_id"`
			Notes     string `json:"notes"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		id, err := validateNumericID(a.FindingID, "finding_id")
		if err != nil {
			return "", err
		}
		body := map[string]any{}
		if notes := strings.TrimSpace(a.Notes); notes != "" {
			body["notes"] = notes
		}
		return s.client.do(ctx, http.MethodPost, "/api/exploration/findings/"+id+"/retests", body)
	case "artex_list_task_templates":
		return s.client.do(ctx, http.MethodGet, "/api/task-templates", nil)
	case "artex_create_task_template":
		var a struct {
			Name           string             `json:"name"`
			Description    string             `json:"description"`
			Goal           string             `json:"goal"`
			CategoryID     *int64             `json:"category_id"`
			InterceptRules []interceptRuleArg `json:"intercept_rules"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		if strings.TrimSpace(a.Name) == "" || strings.TrimSpace(a.Description) == "" || strings.TrimSpace(a.Goal) == "" {
			return "", errors.New("name, description and goal are required")
		}
		payload := map[string]any{
			"name":            strings.TrimSpace(a.Name),
			"description":     strings.TrimSpace(a.Description),
			"goal":            strings.TrimSpace(a.Goal),
			"intercept_rules": ruleList(a.InterceptRules),
		}
		if a.CategoryID != nil {
			payload["category_id"] = *a.CategoryID
		}
		return s.client.do(ctx, http.MethodPost, "/api/task-templates", payload)
	case "artex_update_task_template":
		var a struct {
			TemplateID     string             `json:"template_id"`
			Name           *string            `json:"name"`
			Description    *string            `json:"description"`
			Goal           *string            `json:"goal"`
			CategoryID     *int64             `json:"category_id"`
			InterceptRules []interceptRuleArg `json:"intercept_rules"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		id, err := validateNumericID(a.TemplateID, "template_id")
		if err != nil {
			return "", err
		}
		// PATCH is presence-based: send only the fields the caller passed.
		payload := map[string]any{}
		if a.Name != nil {
			payload["name"] = strings.TrimSpace(*a.Name)
		}
		if a.Description != nil {
			payload["description"] = strings.TrimSpace(*a.Description)
		}
		if a.Goal != nil {
			payload["goal"] = strings.TrimSpace(*a.Goal)
		}
		if a.CategoryID != nil {
			payload["category_id"] = *a.CategoryID
		}
		if a.InterceptRules != nil {
			payload["intercept_rules"] = ruleList(a.InterceptRules)
		}
		if len(payload) == 0 {
			return "", errors.New("pass at least one field to change")
		}
		return s.client.do(ctx, http.MethodPatch, "/api/task-templates/"+id, payload)
	case "artex_list_task_goals":
		id, err := taskArg(rawArgs)
		if err != nil {
			return "", err
		}
		return s.client.do(ctx, http.MethodGet, "/api/tasks/"+id+"/goals", nil)
	case "artex_edit_goal":
		var a struct {
			TaskID    string `json:"task_id"`
			GoalID    string `json:"goal_id"`
			Text      string `json:"text"`
			VulnClass string `json:"vulnclass"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		tid, err := validateNumericID(a.TaskID, "task_id")
		if err != nil {
			return "", err
		}
		gid, err := validateNumericID(a.GoalID, "goal_id")
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(a.Text) == "" {
			return "", errors.New("text is required")
		}
		body := map[string]any{"text": strings.TrimSpace(a.Text)}
		if v := strings.TrimSpace(a.VulnClass); v != "" {
			body["vulnclass"] = v
		}
		return s.client.do(ctx, http.MethodPatch, "/api/tasks/"+tid+"/goals/"+gid, body)
	case "artex_list_task_intents":
		id, err := taskArg(rawArgs)
		if err != nil {
			return "", err
		}
		return s.client.do(ctx, http.MethodGet, "/api/exploration/intents?task="+url.QueryEscape(id), nil)
	case "artex_control_intent":
		var a struct {
			TaskID   string `json:"task_id"`
			IntentID string `json:"intent_id"`
			Action   string `json:"action"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		tid, err := validateNumericID(a.TaskID, "task_id")
		if err != nil {
			return "", err
		}
		iid, err := validateNumericID(a.IntentID, "intent_id")
		if err != nil {
			return "", err
		}
		if a.Action != "pause" && a.Action != "resume" {
			return "", errors.New("action must be pause or resume")
		}
		return s.client.do(ctx, http.MethodPost, "/api/tasks/"+tid+"/intents/"+iid+"/control", map[string]any{"action": a.Action})
	case "artex_control_task":
		var a struct {
			TaskID string `json:"task_id"`
			Action string `json:"action"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		tid, err := validateNumericID(a.TaskID, "task_id")
		if err != nil {
			return "", err
		}
		if a.Action != "pause" && a.Action != "resume" {
			return "", errors.New("action must be pause or resume")
		}
		return s.client.do(ctx, http.MethodPost, "/api/tasks/"+tid+"/control", map[string]any{"action": a.Action})
	case "artex_list_pending_approvals":
		var a struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		if strings.TrimSpace(a.TaskID) == "" {
			return s.client.do(ctx, http.MethodGet, "/api/intercept/pending", nil)
		}
		id, err := validateNumericID(a.TaskID, "task_id")
		if err != nil {
			return "", err
		}
		return s.client.do(ctx, http.MethodGet, "/api/intercept/task/"+id+"?status=pending&page=1&size=100", nil)
	case "artex_list_task_credentials":
		id, err := taskArg(rawArgs)
		if err != nil {
			return "", err
		}
		return s.client.do(ctx, http.MethodGet, "/api/tasks/"+id+"/credentials", nil)
	case "artex_add_task_credential":
		var a struct {
			TaskID string `json:"task_id"`
			credentialArg
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		id, err := validateNumericID(a.TaskID, "task_id")
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(a.Domain) == "" || strings.TrimSpace(a.Username) == "" {
			return "", errors.New("domain and username are required")
		}
		return s.client.do(ctx, http.MethodPost, "/api/tasks/"+id+"/credentials", a.credentialArg)
	case "artex_extend_task_timeout":
		var a struct {
			TaskID  string `json:"task_id"`
			Seconds int    `json:"seconds"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
		id, err := validateNumericID(a.TaskID, "task_id")
		if err != nil {
			return "", err
		}
		if a.Seconds < 1 || a.Seconds > 3600 {
			return "", errors.New("seconds must be between 1 and 3600")
		}
		return s.client.do(ctx, http.MethodPost, "/api/tasks/"+id+"/extend", map[string]any{"seconds": a.Seconds})
	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}
}

func (s *mcpServer) handleRequest(ctx context.Context, req rpcRequest) *rpcResponse {
	// Notifications have no id and receive no response.
	isNotification := len(bytes.TrimSpace(req.ID)) == 0
	reply := func(result any, rpcErr *rpcError) *rpcResponse {
		if isNotification {
			return nil
		}
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcErr}
	}

	switch req.Method {
	case "initialize":
		return reply(map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    serverName,
				"version": serverVersion,
			},
		}, nil)
	case "notifications/initialized", "notifications/cancelled":
		return nil
	case "ping":
		return reply(map[string]any{}, nil)
	case "tools/list":
		return reply(map[string]any{"tools": s.tools}, nil)
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || strings.TrimSpace(p.Name) == "" {
			return reply(nil, &rpcError{Code: -32602, Message: "invalid tools/call params"})
		}
		text, err := s.callTool(ctx, p.Name, p.Arguments)
		if err != nil {
			return reply(map[string]any{
				"content": []map[string]any{{"type": "text", "text": err.Error()}},
				"isError": true,
			}, nil)
		}
		return reply(map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
		}, nil)
	default:
		return reply(nil, &rpcError{Code: -32601, Message: "method not found: " + req.Method})
	}
}

func (s *mcpServer) serve(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), maxRPCRequest)
	enc := json.NewEncoder(out)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			if writeErr := enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "parse error"},
			}); writeErr != nil {
				return writeErr
			}
			continue
		}
		if resp := s.handleRequest(ctx, req); resp != nil {
			if writeErr := enc.Encode(resp); writeErr != nil {
				return writeErr
			}
		}
	}
	return scanner.Err()
}

func main() {
	client, err := newAPIClient(os.Getenv("ARTEX_URL"), os.Getenv("ARTEX_TOKEN"))
	if err != nil {
		fmt.Fprintln(os.Stderr, serverName+":", err)
		os.Exit(1)
	}
	srv := newMCPServer(client)
	if err := srv.serve(context.Background(), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, serverName+":", client.sanitizeErr(err.Error()))
		os.Exit(1)
	}
}
