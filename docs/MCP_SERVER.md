# ARTEX MCP Stdio Server (`artex-mcp-server`)

`cmd/artex-mcp-server` exposes a running ARTEX instance over the Model Context Protocol (MCP) JSON-RPC 2.0 stdio transport so external MCP clients and IDEs can inspect tasks, coverage, findings, egress posture, and reports, or start tasks and finding retests via ARTEX's authenticated HTTP API.

## Build

```bash
go build -trimpath -o artex-mcp-server ./cmd/artex-mcp-server
```

## Run the local binary

Configure your MCP client to start the binary built above. Supply the environment
variables below through your client's environment or secret manager.

```json
{
  "mcpServers": {
    "artex": {
      "type": "stdio",
      "command": "/absolute/path/to/artex-mcp-server"
    }
  }
}
```

## Configuration

| Environment variable | Required | Description |
| --- | --- | --- |
| `ARTEX_URL` | Yes | Base `http://` or `https://` URL of the ARTEX server (for example `http://127.0.0.1:8787`). Credentials embedded in the URL are rejected. |
| `ARTEX_TOKEN` | Recommended | Operator Bearer JWT sent in `Authorization: Bearer <token>`. Never logged or echoed in errors. |

## Security Boundaries

- **No approval bypass**: target-gate and command-intercept approvals remain human-only in the ARTEX Web UI and are intentionally not exposed as MCP tools. `artex_list_pending_approvals` only reads what is waiting.
- **Turbo is opt-in**: `artex_create_task` sends `turbo: false` unless the caller passes `turbo: true`, so a task created through MCP waits for operator approvals by default.
- **No destructive controls**: intents and tasks can be paused and resumed, not deleted. Credential listings return passwords masked by the server.
- **No redirect following**: HTTP redirects are refused so Bearer tokens cannot leak to another origin.
- **Strict ID validation**: every ID argument (`task_id`, `finding_id`, `template_id`, `goal_id`, `intent_id`, `source_task_ids`) must be a positive integer before constructing API paths.
- **Bounded payloads**: JSON-RPC input lines are capped at 1 MiB and HTTP responses at 512 KiB.

## Available Tools

- Read-only: `artex_health`, `artex_list_tasks`, `artex_get_task`, `artex_list_findings`, `artex_get_task_coverage`, `artex_get_task_frontier`, `artex_get_task_egress`, `artex_get_task_report`, `artex_list_task_templates`, `artex_list_task_goals`, `artex_list_task_intents`, `artex_list_pending_approvals`, `artex_list_task_credentials`
- Operator actions: `artex_create_task`, `artex_start_finding_retest`, `artex_create_task_template`, `artex_update_task_template`, `artex_edit_goal`, `artex_control_intent`, `artex_control_task`, `artex_add_task_credential`, `artex_extend_task_timeout`
`artex_get_task` enriches the task with a `coverage_gaps` summary (untested risk classes and open gaps from the coverage ledger): a task with 0 findings but unexamined risk classes is an incomplete run, not a clean pass. This requires an ARTEX API that serves `GET /api/tasks/{id}/coverage/summary`. Older APIs may return 404 and cause the server to report `tracked:false`.

`artex_extend_task_timeout` extends a task's wall-clock timeout (`POST /api/tasks/{id}/extend`). It takes `task_id` and `seconds` (1–3600) to add to the remaining timeout budget. The task must be non-terminal and already have a timeout configured.

`artex_create_task` creates **and immediately starts** a task; ARTEX has no draft state. Pass `template_id` to copy a saved template's description, goal, category and task-level intercept rules (explicit arguments override them), and optionally `credentials`, `timeout_minutes`, `llm_profile_ids`, `llm_rotate`, `source_task_ids`, `target_gate`, and the per-task run budgets `task_budget_tokens`/`task_budget_turns`/`intent_budget_tokens`/`intent_budget_turns` (set only at creation; 0/omitted uses the `ARTEX_*_BUDGET_*` env default). Templates never start anything, so `artex_create_task_template` is the way to stage a task in advance.

`artex_edit_goal` revives a finished (`done`, `failed` or `timeout`) task back to running with a fresh timeout window. `artex_control_task` only pauses and resumes; it cannot resume a finished task.
