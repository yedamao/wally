# WebUI

Wally includes a browser workbench — a lean Vite + React + TypeScript app built
and embedded directly into the Go binary via `//go:embed` (no Node required at
runtime). It is served by the `websocket` channel on the gateway's own port
next to `/healthz`.

## Launching

One command enables `channels.websocket`, attaches to a running gateway or
starts a shared on-demand one (via client lease), and opens the browser:

```sh
wally webui
# Open in your browser: http://127.0.0.1:18790/ui/
```

Useful flags:
- `--yes` / `-y` — confirm setup non-interactively
- `--no-open` — start/attach without launching a browser
- `--port` / `-p` (or `--gateway-port`) — set and save `gateway.port`
- `--host 0.0.0.0` — listen beyond loopback (generates and saves a random
  `tokenIssueSecret` in `config.json` mode `0600` if none is set)
- `--dev` — also run the Vite dev server on `http://127.0.0.1:5173/ui/` with
  hot reload (requires Node and `npm install` in `webui/`)

Ctrl-C releases the lease: an on-demand gateway stops when the last local client
exits; a persistent gateway (`wally gateway --background` or OS service) stays
up. When a saved change requires a restart, a **Restart gateway** button
restarts background/on-demand gateways directly from the page (`POST /ui/gateway/restart`).

On macOS, you can run the same WebUI in a native AppKit + `WKWebView` window
instead of a browser — see [macos/README.md](../macos/README.md).

Or enable it manually in `config.json` and run `wally gateway`:

```json
{
  "channels": {"websocket": {"enabled": true}},
  "gateway": {"host": "127.0.0.1", "port": 18790}
}
```

## Workbench Pages & Features

The WebUI is localized in **English** and **Simplified Chinese (简体中文)**
(stored in `localStorage` under `nanobot.locale`) and supports system/light/dark
themes:

- **Chat (`#/`):** streaming replies (`delta` frames), collapsible reasoning
  panel (`thinking` frames), live tool progress hints, GFM Markdown with syntax
  highlighting & copy buttons, sidebar chat list (rename/delete, last 50
  `websocket:*` chats), full reload history (up to 200 messages / 256 KiB),
  **Stop** button (`/stop`), file/image uploads (`POST /ui/upload`, max 10 MiB,
  saved under `uploads/`), and confined workspace media previews
  (`GET /ui/media/...`, max 25 MiB).
- **Memory (`#/memory`):** full-text recall search across SQLite sessions,
  `history.jsonl`, and workspace markdown files (`GET /ui/memory/search`),
  inline editor for `MEMORY.md`, `USER.md`, `SOUL.md`, and `HEARTBEAT.md`
  (`PUT /ui/memory/files/{name}`), plus archive stats and Dream git commits
- **Background tasks (`#/tasks`):** live dashboard of autonomous background
  subagents (`GET /ui/subagents`), with status filters, concurrency summary,
  live step/progress auto-refresh, expandable prompt/Markdown result/error
  details, one-click cancellation (`POST /ui/subagents/{id}/cancel`), and
  clearing finished history (`DELETE /ui/subagents/finished`).
  (`GET /ui/memory`).
- **Models (`#/models`):** primary model/provider and ordered fallback list
  with live or curated model suggestions (`GET /ui/providers/{name}/models`).
- **Providers (`#/providers`):** set or clear API keys (write-only; never sent
  back except masked hints), edit `apiBase`, and **Test** credentials
  (`POST /ui/providers/{name}/test`).
- **Skills (`#/skills`):** enable/disable workspace skills (applied on next
  turn), install bundled skills (`cron`, `weather`), and delete workspace
  skills.
- **Tools (`#/tools`):** toggle `exec`, `web_fetch`, `browser`, OS sandbox,
  `generate_image`, `web_search` provider/limits/SearXNG URL, `web_fetch`
  backend, and live-applied SSRF whitelist (`GET`/`PATCH /ui/settings`).
- **MCP (`#/mcp`):** list servers with live state/tools, add stdio/HTTP/SSE
  servers, toggle/remove, **Sign in** via OAuth 2.1, and hot-reload connections
  without restarting (`GET`/`PUT`/`PATCH`/`DELETE /ui/mcp`, `POST /ui/mcp/reload`).
- **Channels (`#/channels`):** live channel status, Telegram/WeChat settings
  (with Telegram `getMe` test and WeChat login status/clear), and DM pairing
  Approve / Deny / Revoke (`GET /ui/pairing`).
- **Cron (`#/cron`):** list/create/edit/enable/disable/run/remove jobs and
  inspect last 20 runs per job (system jobs `dream`/`heartbeat` are protected).
- **Status (`#/status`):** read-only runtime snapshot (`GET /ui/status`).

### Editable Settings Reference (`GET` / `PATCH /ui/settings`)

Saved changes take effect after restarting the gateway, except
`tools.ssrf_whitelist` (applied immediately):

| Setting | Config field | Values |
| --- | --- | --- |
| `model` | `agents.defaults.model` | non-empty, no spaces, <= 200 bytes |
| `provider` | `agents.defaults.provider` | `auto` or preset name |
| `fallbackModels` | `agents.defaults.fallbackModels` | up to 16 `{"provider","model"}` entries |
| `tools.exec` | `tools.exec.enable` | `true` / `false` |
| `tools.web_fetch` | `tools.web.enable` | `true` / `false` |
| `tools.browser` | `tools.browser.enable` | `true` / `false` |
| `tools.exec_sandbox` | `tools.exec.sandbox` | `""`, `seatbelt` (macOS), or `bwrap` (Linux) |
| `tools.image_generation.*` | `tools.imageGeneration.*` | `enabled`, `provider` (`openrouter`/`openai`), `model`, aspect ratio, size, max 1–8 |
| `tools.web_search.*` | `tools.web.search.*` | `provider` (`""`/`duckduckgo`/`tavily`/`brave`/`searxng`/`deepseek`), `base_url`, `max_results` 1–50, `timeout` 1–300s (`key_source` read-only) |
| `tools.web_fetch_provider` | `tools.web.fetch.provider` | `""` (direct) or `deepseek` |
| `tools.ssrf_whitelist` | `tools.ssrfWhitelist` | up to 64 IPs/CIDRs; applied immediately |
| `channels.<name>.enabled` | `channels.<name>.enabled` | `true` / `false` for configured sections |

## WebSocket Wire Protocol

Connect to `ws://127.0.0.1:18790/ws?chat_id=<id>` (`id` matches
`[A-Za-z0-9_-]{1,64}`; omitted generates a random id). Frames are JSON text:

| Direction | Frame |
| --- | --- |
| server → client (on connect) | `{"type":"hello","chat_id":"..."}` |
| server → client (after `hello`) | `{"type":"history","messages":[{"role":"user","content":"..."},...]}` |
| client → server | `{"type":"chat","content":"...","media":[{"url":"/ui/media/uploads/...","name":"...","kind":"image"}]}` or plain text |
| client → server | `{"type":"stop"}` |
| server → client | `{"type":"progress","content":"..."}` |
| server → client | `{"type":"delta","content":"..."}` |
| server → client | `{"type":"thinking","content":"..."}` then `{"type":"thinking_end"}` |
| server → client | `{"type":"message","role":"assistant","content":"...","media":[...]}` |
| server → client | `{"type":"error","content":"..."}` |

## Access Beyond This Device (LAN)

Without a sign-in secret, the gateway refuses to listen beyond loopback and
answers only local requests (loopback `Host` header, loopback peer, and no
proxy forwarding headers, preventing DNS rebinding). To access the WebUI from
another device on a trusted LAN, configure a secret (or run
`wally webui --host 0.0.0.0`):

```json
{
  "channels": {
    "websocket": {"enabled": true, "tokenIssueSecret": "<a long random string>"}
  },
  "gateway": {"host": "0.0.0.0", "port": 18790}
}
```

(`token` and `token_issue_secret` are accepted as aliases; set
`"websocketRequiresToken": true` to require sign-in from localhost too.)

- Remote browsers sign in at `POST /ui/login` and receive a 24-hour
  `httpOnly`, `SameSite=Strict` session cookie (`nanobot_go_session`). 10
  failed sign-ins within 5 minutes rate-limit with HTTP 429.
- API clients may pass `Authorization: Bearer <secret>` or
  `X-Nanobot-Auth: <secret>` (and `/ws?token=<secret>`).
- All state-changing `/ui/*` routes enforce same-origin protection.
- Traffic is plain HTTP: use a trusted LAN or put a TLS reverse proxy in front
  (passing `X-Forwarded-For` so proxied requests do not appear local).

## Building & Developing the Frontend

Source lives in `webui/` (Vite + React + TypeScript). The production build is
written to `internal/webui/static/` and committed so Go builds need no Node.
After editing `webui/`, test and rebuild:

```sh
cd webui
npm install
npm test        # Node's built-in test runner
npm run build   # tsc --noEmit && vite build -> internal/webui/static/
```

The build emits no inline scripts or styles and runs under a strict CSP
(`default-src 'self'; img-src 'self'`). For live reload during development, run
`wally webui --dev` (or `npm run dev` in `webui/`, proxying to
`$WALLY_GATEWAY_URL` / `127.0.0.1:18790`).
