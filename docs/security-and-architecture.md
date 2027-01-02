# Security & Architecture

## Architecture

```text
   cmd/wally (onboard | agent | gateway | serve | webui | cron | pairing | channels | dream | status | completion | version)
                 |                       |
           internal/config         stdin / stdout (agent)
                 |                internal/cron Service (gateway): due job ->
                 |                Loop.ProcessMessage in the job's chat -> bus
     (JSON, env, provider factory)       |
                 |                       v                 internal/channels
                 |      +--------------------------------+  Manager: start, route
                 |      |  agent.Loop                    |<-> outbound by name,
                 |      |                                |   retry, stop
                 |      |  - one worker per session key  |  (over internal/bus):
                 |      |  - ContextBuilder: system      |   telegram, weixin,
                 +----->|    prompt + history + message  |   websocket (WebUI)
                        |  - saves session only after    |
                        |    a successful run            |
                        |  - memory.Consolidator:        |
                        |    old turns -> history.jsonl  |
                        +---------------+----------------+
                                        |            \
                                        v             v
                        +---------------------+   internal/session
                        |  agent.Runner       |   (SQLite + FTS5,
                        |  model <-> tools    |    generations, history)
                        |  loop, iteration cap|
                        +----+-----------+----+
                             |           |
                             v           v
                internal/providers   internal/tools (+ builtin)  <-- internal/mcp
                Anthropic, OpenAI-   registry, validation,        Manager (owned by
                compatible, retry,   fs / exec / web / browser /  cmd/wally): MCP
                FallbackProvider     memory_recall / spawn        sessions, mcp_* tools
                                          |
                                          v
                                  internal/security
                                  workspace containment,
                                  shell guard, SSRF, OS sandbox
```

- **Loop vs. Runner:** following nanobot, `agent.Loop` owns the channel-facing
  turn (sessions, context building, history consolidation, delivery) and
  `agent.Runner` owns the model/tool loop (iteration caps, concurrent read-only
  tools, truncated/empty response recovery).
- **Subagents:** `internal/agent/subagent` reuses `agent.Runner` with a
  restricted tool snapshot (`Registry.CloneExcept("spawn", "cron", "message")`),
  a clean context, and an announcement callback that records and delivers back
  to the originating chat.
- **Shared runtime:** `wally agent` and `wally gateway` share `buildRuntime`.
  The gateway adds the message bus, channels, cron/Dream/heartbeat services,
  health endpoint, and optional OpenAI-compatible HTTP API (`internal/api`).
- **Turn context:** tools inspect `tools.TurnFrom(ctx)` to learn the
  originating channel, chat, session key, and routing metadata (used by `cron`,
  `message`, `memory_recall`, and `spawn`).

---

## Security & Safety Notes

Wally runs commands and edits files on your machine on the model's behalf.
Treat it like giving someone a shell.

### Workspace Containment & File Tools

- `restrictToWorkspace` (default `true`) confines file tools to the workspace
  (including through symlinks and `..`) and makes the shell guard reject paths
  outside it.
- `tools.allowedPaths` grants scoped access to specific extra absolute
  directories (supports `~`) while keeping `restrictToWorkspace: true` for the
  rest of the filesystem. Each entry has a `path` and a `mode` (`"ro"` default
  for read-only, or `"rw"` for read-write); the most specific matching path
  wins when directories overlap.
  - File tools open each allowed path through its own `os.Root` (preserving
    TOCTOU symlink containment), blocking `write_file` and `edit_file` on
    `"ro"` entries.
  - For `exec`, `"rw"` entries are allowed through the shell guard (and bound
    read-write when an OS sandbox is active); `"ro"` entries are only exposed
    to `exec` when an OS sandbox (`seatbelt` / `bwrap`) enforces read-only
    access at the kernel level, preventing unsandboxed shell commands from
    mutating read-only folders.
  - Configured allowed paths are also listed in the agent and background
    subagent system prompts and editable from the WebUI **Tools** page.
- File tools open files through an `os.Root` rooted at the workspace (defeating
  TOCTOU symlink swaps) and only read regular files (never FIFOs or devices).
- WebUI `/ui/media/` and `/ui/upload` enforce the same `os.Root` containment
  and reject hidden path segments (`.git`, `.env`, ...), even when
  `restrictToWorkspace` is `false`.

### Human-in-the-Loop Tool Approval Gate

Set `tools.approval` (in `config.json` or live on the WebUI **Tools** page —
changes apply immediately without restarting the gateway) to pause sensitive
tool calls until a human confirms them:

```json
{
  "tools": {
    "approval": {
      "mode": "writes",
      "tools": ["mcp_*"],
      "timeoutS": 120
    }
  }
}
```

- **Modes:** `"off"` (default), `"exec"` (shell commands only), `"writes"`
  (all non-read-only tools including `exec`, `write_file`, `edit_file`, `cron`,
  `browser`, and write MCP tools), or `"custom"` (only tools matching `tools`).
- **Tool patterns:** exact names or prefix wildcards ending in `*` (e.g. `mcp_*`).
- **How to respond:** tap Telegram inline buttons, reply `y` / `n` / `always`
  (or `/approve <id>`, `/allow-session <id>`, `/deny <id>`) in Telegram, WeChat,
  or chat, or click **Approve / Allow this session / Deny** in the live WebUI
  banner (`GET /ui/approvals`, `POST /ui/approvals/{id}`). Session-scoped
  grants reset on `/new`.
- **Fail closed:** unanswered prompts auto-deny after `timeoutS` (10–600s,
  default 120s), and non-interactive sessions (cron, heartbeat, HTTP API, CLI)
  automatically deny tools that require approval.

### Shell Execution & OS Sandbox

- Commands run with a minimal environment (`HOME`, `PATH`, `LANG`, `TERM`,
  `TMPDIR`, `USER`, ...), hiding provider API keys and secrets. Pass specific
  variables through via `tools.exec.allowedEnvKeys`.
- `tools.exec.denyPatterns` extends the built-in pattern guard (which blocks
  common destructive commands like `rm -rf /`, `mkfs`, fork bombs, `shutdown`);
  `allowPatterns`, when non-empty, switches to an allowlist. **Pattern matching
  is best-effort, not a sandbox.**
- Enable an OS process sandbox via `tools.exec.sandbox`:
  - `"seatbelt"` on macOS (`/usr/bin/sandbox-exec`, built-in)
  - `"bwrap"` on Linux (install `bubblewrap`, e.g. `apt install bubblewrap`)

  ```json
  {
    "tools": {
      "exec": {
        "sandbox": "seatbelt",
        "sandboxRoBinds": ["~/.local/bin", "/opt/homebrew"],
        "sandboxRwBinds": []
      }
    }
  }
  ```

  Inside the sandbox, the workspace is read-write, system roots (`/usr`,
  `/bin`, certs, ...) are read-only, and the workspace's parent directory
  (`~/.wally`, holding config, keys, and sessions) is hidden. `HOME` points to
  the workspace (on macOS `TMPDIR` too; on Linux `/tmp` is a private tmpfs).
  Network access is not restricted. Enabling a sandbox also forces
  `restrictToWorkspace` for file tools and **fails closed** if the backend is
  missing or unusable (`wally status` reports sandbox availability).

### Network Access (SSRF Protection)

`web_fetch`, `browser`, MCP HTTP/SSE clients, and remote media URLs refuse
loopback, private (RFC 1918, `fc00::/7`), link-local, cloud-metadata
(`169.254.169.254`), CGNAT (`100.64.0.0/10`), and NAT64 addresses unless
whitelisted in `tools.ssrfWhitelist`. Hostnames are resolved once per request,
every resolved IP must be allowed, and the dialer connects only to the
validated IPs (blocking DNS rebinding); every redirect hop is re-checked.
Only `http` and `https` are allowed. The benchmarking range `198.18.0.0/15` is
permitted for Clash/Surge fake-IP DNS.

Prefer single-host CIDRs (`/32`, `/128`) when whitelisting internal services:

```json
{
  "tools": {
    "ssrfWhitelist": ["127.0.0.1/32", "100.101.102.103/32"]
  }
}
```

Changes saved to `tools.ssrfWhitelist` on the WebUI **Tools** page apply to
the running gateway immediately (and retry previously blocked MCP servers).
Fetched content is marked as untrusted data for the model.

### Model Request Redaction & PII Vault

Enable `redaction` in `config.json` to keep secrets and personal data out of
outbound LLM requests (and Langfuse traces):

```json
{
  "redaction": {
    "enabled": true,
    "secrets": true,
    "pii": true,
    "piiTypes": ["email", "phone", "cn_id", "card"],
    "redactToolOutputs": true,
    "redactConfigSecrets": true,
    "rules": [
      {"name": "employee_id", "pattern": "\\bEMP-\\d{6}\\b", "action": "vault"}
    ]
  }
}
```

- **One-way secret scrubbing (`secrets`, `redactConfigSecrets`, `redactToolOutputs`):**
  replaces PEM private keys, API keys (`sk-`, `ghp_`, `AKIA`, `AIza`, `xox*`,
  `glpat-`), JWTs, `Authorization` / `Bearer` tokens, URL credentials, secret
  `key=value` assignments, configured secrets from `config.json`, and custom
  `"redact"` regex rules with `[REDACTED:<kind>]`. When `redactToolOutputs` is
  true, tool results are scrubbed before entering SQLite session history.
- **Reversible PII vault (`pii`, `piiTypes`, custom `"vault"` rules):**
  replaces emails, phone numbers (China mobile + international), checksum-verified
  18-digit China Resident IDs (`cn_id`), Luhn-verified payment cards (`card`),
  optional IPv4 addresses (`ip`), and custom `"vault"` regex matches with
  deterministic placeholders (`<<PII:PHONE_1>>`, `<<PII:EMAIL_1>>`, …) on every
  outbound request (keeping prompt prefixes cache-friendly). Wally automatically
  restores the real values in model replies, streaming deltas, and tool-call
  arguments so tools execute with real values while the LLM (and Langfuse) never
  see raw PII. `ProviderData` signatures (`thought_signature`, signed `thinking`)
  are preserved untouched.

### Credentials, Channels & Durability

- **File permissions:** `config.json`, SQLite session databases, `pairing.json`,
  `jobs.json`, `auth/mcp.json`, and `state/weixin/account.json` are written
  with mode `0600` (directories `0700`). `wally status` and WebUI APIs report
  whether keys are set, never their raw values.
- **MCP servers:** run with your user privileges (not sandboxed). Stdio servers
  receive a minimal environment plus their configured `env` — never Wally's
  provider API keys. Connection errors redact configured secrets.
- **Telegram & WeChat:** bot tokens are never logged and are replaced with
  `<redacted>` in errors. Keep `allowFrom` narrow and approve only expected
  pairing codes — anyone allowed to message the bot gets the agent's tools.
  Like nanobot, the WeChat iLink client ignores proxy env vars.
- **WebUI & HTTP API:** local-only by default; listening beyond loopback
  requires a secret (`channels.websocket.tokenIssueSecret` / `api.apiKey`) and
  same-origin checks protect all mutating `/ui/*` routes. Use TLS in front when
  crossing untrusted networks.
- **Atomic writes & Dream safety:** failed or canceled turns are never saved.
  History summaries are fsynced before advancing the consolidation marker.
  Dream writes check symlink targets, run without `exec`/`web_fetch`, and run
  git with timeouts, no hooks, no signing, and sanitized `GIT_*` env vars.
