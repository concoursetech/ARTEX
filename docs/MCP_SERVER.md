# ARTEX MCP Stdio Server (`artex-mcp-server`)

`cmd/artex-mcp-server` exposes a running ARTEX instance over the Model Context Protocol (MCP) JSON-RPC 2.0 stdio transport so external MCP clients and IDEs can inspect tasks, coverage, findings, egress posture, and reports, or start tasks and finding retests via ARTEX's authenticated HTTP API.

## Build

```bash
go build -trimpath -o artex-mcp-server ./cmd/artex-mcp-server
```

## Run from the published image

Each release tag publishes a multi-arch image (`linux/amd64`, `linux/arm64`) to Concourse's shared ECR as `954020871891.dkr.ecr.us-east-1.amazonaws.com/artex/mcp-server:<tag>`, built from `Dockerfile.mcp-server`. Tags are immutable. Pulling needs Docker and a Concourse AWS sign-in: the `ContainerRegistryRead` permission set, which every staff account has. The `artex` server in the `concourse-deploy` plugin logs in and pulls for you. To do it by hand, add this profile to `~/.aws/config` (it reuses the `[sso-session concourse]` that the registry setup script writes), then sign in and log Docker in once:

```ini
[profile concourse-containers]
sso_session    = concourse
sso_account_id = 954020871891
sso_role_name  = ContainerRegistryRead
region         = us-east-1
```

```bash
aws sso login --profile concourse-containers
aws ecr get-login-password --profile concourse-containers --region us-east-1 |
  docker login --username AWS --password-stdin 954020871891.dkr.ecr.us-east-1.amazonaws.com
```

Then pin the tag in `.mcp.json`:

```json
{
  "mcpServers": {
    "artex": {
      "type": "stdio",
      "command": "docker",
      "args": [
        "run", "-i", "--rm",
        "--add-host=host.docker.internal:host-gateway",
        "-e", "ARTEX_URL", "-e", "ARTEX_TOKEN",
        "954020871891.dkr.ecr.us-east-1.amazonaws.com/artex/mcp-server:v1.0.0"
      ],
      "env": {
        "ARTEX_URL": "${ARTEX_URL:-http://host.docker.internal:28787}",
        "ARTEX_TOKEN": "${ARTEX_TOKEN:-}"
      }
    }
  }
}
```

Inside the container `127.0.0.1` is the container itself, so an ARTEX server on your machine is `http://host.docker.internal:<port>`. `--add-host=host.docker.internal:host-gateway` makes that name resolve on Linux as well as Docker Desktop. `-e NAME` without a value passes the variable through from the client's environment, so the token never appears in the arguments.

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
- Operator actions: `artex_create_task`, `artex_start_finding_retest`, `artex_create_task_template`, `artex_update_task_template`, `artex_edit_goal`, `artex_control_intent`, `artex_control_task`, `artex_add_task_credential`

`artex_create_task` creates **and immediately starts** a task; ARTEX has no draft state. Pass `template_id` to copy a saved template's description, goal, category and task-level intercept rules (explicit arguments override them), and optionally `credentials`, `timeout_minutes`, `llm_profile_ids`, `llm_rotate`, `source_task_ids` and `target_gate`. Templates never start anything, so `artex_create_task_template` is the way to stage a task in advance.

`artex_edit_goal` revives a finished (`done`, `failed` or `timeout`) task back to running with a fresh timeout window. `artex_control_task` only pauses and resumes; it cannot resume a finished task.
