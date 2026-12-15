# @concoursetech/artex-mcp-server

The ARTEX stdio MCP server (`cmd/artex-mcp-server`), as static binaries for
macOS (arm64, x64), Linux (x64, arm64) and Windows (x64) behind a small Node shim.
Published to Concourse's CodeArtifact registry by ARTEX release tags. See
`docs/MCP_SERVER.md` in the ARTEX repository for the tools and configuration.

```sh
pnpm --silent dlx @concoursetech/artex-mcp-server@<version>
```

`ARTEX_URL` (default `http://127.0.0.1:8787`) and `ARTEX_TOKEN` come from the
environment or from `~/.config/artex/mcp.env`.
