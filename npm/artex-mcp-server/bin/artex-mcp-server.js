#!/usr/bin/env node
'use strict';
// Runs the artex-mcp-server binary built for this platform (dist/<os>-<arch>/).
//
// ARTEX_URL and ARTEX_TOKEN come from the environment when set. MCP clients such as
// Codex start servers with only a few variables, and desktop apps never read shell
// rc files, so the same names are also read from ~/.config/artex/mcp.env (KEY=value
// lines; the environment wins; keep it mode 600). ARTEX_URL defaults to
// http://127.0.0.1:8787, ARTEX's stock port.
//
// Stdout is the MCP channel: this file never writes to it.
const { spawn } = require('node:child_process');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const goos = { darwin: 'darwin', linux: 'linux', win32: 'windows' }[process.platform];
const goarch = { x64: 'amd64', arm64: 'arm64' }[process.arch];
const binary = path.join(__dirname, '..', 'dist', `${goos}-${goarch}`,
  goos === 'windows' ? 'artex-mcp-server.exe' : 'artex-mcp-server');

if (!goos || !goarch || !fs.existsSync(binary)) {
  console.error(`artex-mcp-server: no build for ${process.platform}/${process.arch}; ` +
    'builds exist for darwin/arm64, darwin/x64, linux/x64, linux/arm64 and win32/x64.');
  process.exit(1);
}

const env = { ...process.env };
const configHome = process.env.XDG_CONFIG_HOME || path.join(os.homedir(), '.config');
try {
  // Only the two known keys; the file is never evaluated.
  for (const line of fs.readFileSync(path.join(configHome, 'artex', 'mcp.env'), 'utf8').split(/\r?\n/)) {
    const match = /^(ARTEX_URL|ARTEX_TOKEN)=(.*)$/.exec(line);
    if (match && !env[match[1]]) env[match[1]] = match[2];
  }
} catch (error) {
  if (error.code !== 'ENOENT') console.error(`artex-mcp-server: could not read mcp.env: ${error.message}`);
}
env.ARTEX_URL = env.ARTEX_URL || 'http://127.0.0.1:8787';

// Some extractors drop the executable bit; restore it rather than fail.
if (goos !== 'windows') {
  try { fs.accessSync(binary, fs.constants.X_OK); } catch { try { fs.chmodSync(binary, 0o755); } catch {} }
}

const child = spawn(binary, process.argv.slice(2), { stdio: 'inherit', env });
for (const signal of ['SIGINT', 'SIGTERM', 'SIGHUP']) {
  process.on(signal, () => child.kill(signal));
}
child.on('error', (error) => {
  console.error(`artex-mcp-server: could not start ${binary}: ${error.message}`);
  process.exit(1);
});
child.on('exit', (code, signal) => {
  if (signal) process.kill(process.pid, signal);
  else process.exit(code ?? 1);
});
