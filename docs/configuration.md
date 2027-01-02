# Configuration

Wally reads `~/.wally/config.json` (override with `--config` or `WALLY_CONFIG`).
Missing fields keep their defaults; unknown keys are an error.

Legacy `NANOBOT_GO_*` environment variables and a pre-existing
`~/.nanobot-go` data directory are still accepted for one release.

## Full `config.json` Reference

```json
{
  "agents": {
    "defaults": {
      "workspace": "~/.wally/workspace",
      "model": "claude-opus-4-5",
      "provider": "auto",
      "maxTokens": 8192,
      "temperature": 0.1,
      "maxToolIterations": 200,
      "maxHistoryMessages": 100,
      "contextWindowTokens": 200000,
      "consolidation": {"enable": true, "summaryMaxTokens": 2048},
      "dream": {"batchEntries": 20, "maxHistoryEntries": 1000, "intervalH": 2, "cron": ""},
      "fallbackModels": [
        {"provider": "openrouter", "model": "anthropic/claude-sonnet-4-5"}
      ],
      "disabledSkills": []
    }
  },
  "providers": {
    "anthropic":  {"apiKey": "sk-ant-...", "apiBase": ""},
    "openai":     {"apiKey": "", "apiBase": ""},
    "deepseek":   {"apiKey": "", "apiBase": ""},
    "gemini":     {"apiKey": "", "apiBase": ""},
    "openrouter": {"apiKey": "", "apiBase": ""}
  },
  "tools": {
    "restrictToWorkspace": true,
    "allowedPaths": [
      {"path": "~/Documents/health", "mode": "ro"},
      {"path": "~/Documents/obsidian", "mode": "rw"}
    ],
    "approval": {"mode": "off", "tools": [], "timeoutS": 120},
    "exec": {"enable": true, "timeout": 60, "denyPatterns": [], "allowPatterns": [], "allowedEnvKeys": [],
             "sandbox": "", "sandboxRoBinds": [], "sandboxRwBinds": []},
    "web": {"enable": true, "fetchMaxBytes": 2097152,
            "search": {"provider": "duckduckgo", "apiKey": "", "maxResults": 5, "timeout": 30},
            "fetch": {"provider": ""}},
    "ssrfWhitelist": [],
    "mcpServers": {},
    "mcpToolSearch": {"mode": "auto", "threshold": 20}
  },
  "channels": {},
  "gateway": {"host": "127.0.0.1", "port": 18790, "shutdownTimeout": 30,
              "heartbeat": {"enabled": true, "intervalS": 1800}},
  "api": {"enabled": false, "host": "127.0.0.1", "port": 8900, "timeout": 120, "apiKey": ""},
  "redaction": {
    "enabled": false,
    "secrets": true,
    "pii": true,
    "piiTypes": ["email", "phone", "cn_id", "card"],
    "redactToolOutputs": true,
    "redactConfigSecrets": true,
    "rules": []
  }
}
```

## Environment Variables

API keys and settings can come from the environment, which overrides the config file:

```sh
export WALLY_ANTHROPIC_API_KEY=sk-ant-...
# also WALLY_{OPENAI,DEEPSEEK,GEMINI,OPENROUTER}_API_KEY, WALLY_<P>_API_BASE,
# WALLY_MODEL, WALLY_PROVIDER, WALLY_WORKSPACE, WALLY_CONFIG,
# WALLY_API_KEY (the bearer token of the OpenAI-compatible API),
# WALLY_TELEGRAM_TOKEN (the Telegram bot token),
# WALLY_WEIXIN_TOKEN (a WeChat bot token, instead of the QR login)
```

Wally deliberately does not read `ANTHROPIC_API_KEY` or `OPENAI_API_KEY`, so it
never picks up credentials meant for other tools.

## Providers & Auto-Selection

With `"provider": "auto"`, the provider is chosen from the model name:
1. A `<provider>/` prefix (`deepseek/deepseek-chat`),
2. A known model family (`claude*` → `anthropic`, `gpt-*`/`o1`/`o3`/`o4` → `openai`, `deepseek*` → `deepseek`, `gemini*` → `gemini`),
3. A gateway (`openrouter`),

each only if it has an API key configured. `apiBase` points any preset at a
proxy or OpenAI-compatible server.

The WebUI's **Providers** page (`#/providers`) sets or clears each known
provider's `apiKey` and edits its `apiBase` (saved keys are never sent back to
the browser; see [WebUI](webui.md)).

## Workspace & Sessions

The workspace (`~/.wally/workspace` by default) may contain:
- `AGENTS.md` — workspace instructions
- `SOUL.md` — Wally's personality
- `USER.md` — details about you
- `memory/MEMORY.md` — curated long-term memory
- `HEARTBEAT.md` — background check list (not part of the system prompt; see [Memory & Automation](memory-and-automation.md#heartbeat))

`AGENTS.md`, `SOUL.md`, `USER.md`, and `memory/MEMORY.md` are added to the
system prompt (`AGENTS.md`, `USER.md`, and `MEMORY.md` are skipped while they
are still the untouched templates `wally onboard` writes).

Sessions are stored outside the workspace in a SQLite database at
`~/.wally/sessions/<workspace id>/sessions.sqlite3` (the ID is a hash of the
workspace path; `wally status` prints the full path). Legacy JSONL session
files (`~/.wally/sessions/*.jsonl`) are imported automatically on first open
and renamed to `*.jsonl.migrated`. Generation checks prevent concurrent
processes from silently overwriting each other's turns.

## Langfuse Observability

Wally can export traces for agent turns, LLM generations, tool calls, history
consolidation, Dream runs, and heartbeats to [Langfuse](https://langfuse.com)
over Langfuse's native OTLP/HTTP endpoint (`/api/public/otel/v1/traces`,
compatible with Langfuse v3 and v4) with no extra binary dependencies:

```json
{
  "langfuse": {
    "enabled": true,
    "host": "https://cloud.langfuse.com",
    "publicKey": "pk-lf-...",
    "secretKey": "sk-lf-...",
    "environment": "production",
    "flushIntervalS": 5
  }
}
```

Or configure via environment variables (`WALLY_LANGFUSE_*` takes precedence
over standard `LANGFUSE_*`):

- `WALLY_LANGFUSE_ENABLED` / `LANGFUSE_ENABLED` (`true`/`false`)
- `WALLY_LANGFUSE_HOST` / `WALLY_LANGFUSE_BASE_URL` / `LANGFUSE_BASE_URL` / `LANGFUSE_HOST` (default `https://cloud.langfuse.com`)
- `WALLY_LANGFUSE_PUBLIC_KEY` / `LANGFUSE_PUBLIC_KEY`
- `WALLY_LANGFUSE_SECRET_KEY` / `LANGFUSE_SECRET_KEY`
- `WALLY_LANGFUSE_ENVIRONMENT` / `LANGFUSE_TRACING_ENVIRONMENT` / `LANGFUSE_ENVIRONMENT`
- `WALLY_LANGFUSE_RELEASE` / `LANGFUSE_RELEASE` (defaults to Wally's version)

What is traced:
- **Agent turns (`wally.turn`):** root `agent` span with `sessionId`, `userId`, channel tag, user input, final reply, iteration count, and stop reason.
- **LLM generations (`<provider>.chat`):** child `generation` spans for primary and fallback calls, resolved model name, parameters, messages (raw base64 image blobs omitted), response/tool calls, token `usageDetails`, errors, and streaming TTFT (`completion_start_time`).
- **Tool executions (`<tool_name>`):** child `tool` spans with arguments, output, and `ERROR` level on failure.
- **Memory & background jobs:** `/compact` (`wally.compact`), auto-consolidation (`consolidate`), Dream (`wally.dream`), heartbeat (`wally.heartbeat` with nested turn and `heartbeat.evaluate` spans), and background subagents (`wally.subagent` with nested LLM/tool spans and the originating `sessionId`).

Spans are batched asynchronously and flushed automatically on exit (`agent`,
`dream`, `cron run`) and graceful shutdown (`gateway`, `serve`). `wally status`
shows whether Langfuse is on and where each key comes from, never printing key
values.
