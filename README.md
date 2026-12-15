# Wally

Wally is a Go rewrite of [nanobot](https://github.com/HKUDS/nanobot) — a small,
always-on personal AI agent shipped as a **single static binary** with an
embedded React WebUI and an optional native macOS shell.

It talks to Anthropic or any OpenAI-compatible API, keeps persistent SQLite
conversations with full-text recall, runs tools safely inside a workspace,
connects to [MCP](https://modelcontextprotocol.io) servers (including OAuth
2.1), and reaches you via CLI, WebUI, macOS app, Telegram, WeChat, or an
OpenAI-compatible HTTP API.

Its only direct dependencies outside the Go standard library are
`modernc.org/sqlite`, the official MCP Go SDK, `coder/websocket`,
`playwright-go` (for the opt-in browser tool), and `golang.org/x/{oauth2,sys}`.

## Quickstart

Requires **Go 1.26+**.

```sh
go build -o bin/wally ./cmd/wally
ln -sfn wally bin/nanobot            # optional compatibility symlink

bin/wally onboard                    # creates ~/.wally/config.json and workspace
$EDITOR ~/.wally/config.json         # add a provider API key (or set WALLY_*_API_KEY)
bin/wally status                     # verify config (keys are never printed)

bin/wally agent -m "What files are in my workspace?"   # one-shot
bin/wally agent                                        # interactive REPL
```

### Launch the WebUI or macOS App

```sh
# Browser workbench (enables WebUI, starts/attaches to gateway, opens browser)
bin/wally webui

# Native macOS AppKit + WKWebView app (macOS 14+, Xcode/CLT)
./macos/scripts/build-app.sh
open macos/dist/Wally.app
```

### Shell Completion

```sh
# Bash (Homebrew on macOS)
wally completion bash > "$(brew --prefix)/etc/bash_completion.d/wally"
# Zsh
wally completion zsh > "${fpath[1]}/_wally"
# Fish
wally completion fish > ~/.config/fish/completions/wally.fish
# PowerShell
wally completion powershell | Out-File -Append $PROFILE
```

## Features

- **Providers & Fallbacks:** Anthropic Messages API and OpenAI-compatible chat
  completions (OpenAI, DeepSeek, Gemini, OpenRouter presets) with streaming,
  thinking display, retry/backoff, and circuit-breaker fallback chains.
- **Persistent Memory & Recall:** SQLite sessions with FTS5 full-text search
  (English & CJK), automatic history consolidation (`memory/history.jsonl`),
  scheduled **Dream** curation into `SOUL.md` / `USER.md` / `memory/MEMORY.md`
  / `skills/` with git history, and the `memory_recall` tool.
- **Background Subagents (`spawn`):** Delegate long research or multi-step
  tasks to isolated background subagents that run without blocking your chat
  and deliver their report back when finished.
- **Tools & MCP:** File tools, shell `exec` (with optional macOS Seatbelt /
  Linux bubblewrap sandbox), zero-config `web_search` (DuckDuckGo default, plus
  Tavily, Brave, SearXNG, DeepSeek), `web_fetch`, `message` (files & buttons),
  opt-in Playwright `browser`, opt-in `generate_image`, and stdio/HTTP/SSE MCP
  servers with OAuth 2.1 and hot reload.
- **Always-On Gateway & Channels:** Background daemon or OS service
  (`launchd` / `systemd`), **WebUI**, **Telegram**, personal **WeChat**
  (iLink QR login), **Cron** jobs, **Heartbeat** checks, **OpenAI-compatible
  API**, and optional **Langfuse** tracing.

## CLI Commands

| Command | Description |
| --- | --- |
| `wally onboard` | Create default `~/.wally/config.json` and workspace templates |
| `wally agent [-m msg] [-s key]` | Interactive REPL or one-shot turn (`/new`, `/compact`, `/help`) |
| `wally webui [--host] [--port] [--dev]` | Enable WebUI, start/attach to a gateway, and open the browser |
| `wally gateway [--background]` | Always-on daemon (`status`, `stop`, `restart`, `logs`, `service install\|...`) |
| `wally serve [--port]` | Standalone OpenAI-compatible `/v1/chat/completions` server |
| `wally dream` | Fold archived history summaries into long-term memory files |
| `wally cron <list\|remove\|run>` | Inspect, delete, or run scheduled jobs |
| `wally pairing <list\|approve\|deny\|revoke>` | Manage DM pairing approvals for Telegram and WeChat |
| `wally channels login weixin[.<name>]` | Log in to personal WeChat via QR code |
| `wally status [--mcp]` | Print active config and optionally probe MCP servers |
| `wally completion <shell>` | Generate bash, zsh, fish, or PowerShell completions |
| `wally version` | Print version |

## Documentation

| Guide | Contents |
| --- | --- |
| [Configuration](docs/configuration.md) | `config.json` schema, `WALLY_*` env vars, provider auto-selection, workspace layout, SQLite sessions, Langfuse tracing |
| [Memory, Subagents & Automation](docs/memory-and-automation.md) | History consolidation, Dream, `memory_recall` (FTS5), `spawn` background subagents, `cron` jobs, `HEARTBEAT.md` |
| [Tools & MCP](docs/tools.md) | Zero-config `web_search`, `web_fetch`, `message` media/buttons, Playwright `browser`, MCP servers & OAuth 2.1 |
| [Image Generation](docs/image-generation.md) | Opt-in `generate_image` tool (OpenRouter & OpenAI) |
| [Gateway, Channels & API](docs/gateway-and-channels.md) | Daemon & OS services (`launchd`/`systemd`), Telegram, WeChat (iLink), OpenAI-compatible HTTP API |
| [WebUI](docs/webui.md) | Workbench pages, `/ui/*` API, WebSocket wire protocol, LAN auth, building & developing `webui/` |
| [macOS App](macos/README.md) | Native AppKit + `WKWebView` wrapper build and usage |
| [Security & Architecture](docs/security-and-architecture.md) | Architecture diagram, workspace containment, OS sandboxing (Seatbelt/bwrap), SSRF protection, safety notes |
| [Porting Notes](docs/PORTING.md) | Package mapping and roadmap from Python `nanobot` |

## Development

```sh
gofmt -l .
go build ./...
go vet ./...
go test -race ./...
```

Go tests use fakes, `httptest`, and in-memory MCP servers and require no
network access, API keys, or Node (the WebUI production build is committed in
`internal/webui/static/`; see [docs/webui.md](docs/webui.md#building--developing-the-frontend)).
