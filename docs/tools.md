# Tools & MCP

Wally includes built-in tools for files (`read_file`, `write_file`,
`edit_file`, `list_dir`, `find_files`, `search_files`), shell commands (`exec`), web access (`web_fetch`,
`web_search`), memory recall (`memory_recall`), background subagents (`spawn`),
scheduled jobs (`cron`), outbound messaging (`message`), opt-in browser
automation (`browser`), opt-in image generation (`generate_image`), and any
tools exposed by configured [MCP](https://modelcontextprotocol.io) servers.

For `memory_recall`, `spawn`, and `cron`, see [Memory, Subagents & Automation](memory-and-automation.md).
For OS sandboxing, `allowedPaths`, and SSRF rules, see [Security & Architecture](security-and-architecture.md).

## File Search (`find_files` & `search_files`)

Both tools are read-only, run through `os.Root` containment (respecting
`restrictToWorkspace` and `tools.allowedPaths`, including `"ro"` mounts), skip
binary files, symlinks, `.git`, `node_modules`, and hidden files by default,
and work even when `exec` is disabled:

- **`find_files`** — recursive glob search (`*`, `?`, `**`, `[abc]`), with
  optional `path`, `ignore_case`, `include_hidden`, and `max_results` (default
  100, max 500).
- **`search_files`** — regex or `literal: true` text search returning
  `file:line: content` matches, with optional `path` (file or directory),
  `glob` filter, `ignore_case`, `context_lines` (0–5), `include_hidden`, and
  `max_results` (default 50, max 200).

## Document Reading (`.pdf` & `.docx`)

`read_file` natively extracts text from PDF (`.pdf`) and Word (`.docx`)
documents in pure Go — no external binaries required — while keeping the same
`os.Root` containment (including read-only `tools.allowedPaths`) and
`offset`/`limit` line pagination:

- **PDF:** extracts positioned text per page (`--- Page N / M ---` for
  multi-page PDFs), supports `ToUnicode` font maps, and reports scanned
  image-only PDFs clearly (50 MiB file cap, 500-page cap).
- **DOCX:** extracts headings (`#`–`######`), paragraphs, tables (`col1 | col2`),
  and footnotes while skipping deleted tracked changes and field codes.

## Web Search & Fetch

`web_search` is enabled by default whenever `tools.web.enable` is true, using
**DuckDuckGo** (`"provider": "duckduckgo"`) with zero configuration and no API
key. Set `"provider": ""` to disable `web_search` while keeping `web_fetch`, or
choose another backend:

| Provider | Key / URL configuration |
| --- | --- |
| `duckduckgo` (default) | None — zero-config HTML search (`https://html.duckduckgo.com/html/`). |
| `tavily` | `tools.web.search.apiKey`, else `TAVILY_API_KEY`, else `WEB_SEARCH_API_KEY`. |
| `brave` | `tools.web.search.apiKey`, else `BRAVE_API_KEY`, else `WEB_SEARCH_API_KEY`. |
| `searxng` | `tools.web.search.baseUrl` or `SEARXNG_URL` (instance must allow `format=json`; optional `apiKey`). |
| `deepseek` | `tools.web.search.apiKey`, else `providers.deepseek.apiKey` (`WALLY_DEEPSEEK_API_KEY`), else `DEEPSEEK_API_KEY` / `WEB_SEARCH_API_KEY`. |

```json
{
  "tools": {"web": {"search": {"provider": "duckduckgo", "maxResults": 5, "timeout": 30}}}
}
```

Resolved keys are never written to `config.json`. `maxResults` (1–50, default
5) is the default count; `timeout` is in seconds (1–300, default 30).
Transient failures (408, 429, 5xx) are retried once after a second.

`"fetch": {"provider": "deepseek"}` routes `web_fetch` through DeepSeek's Fetch
API (`POST /v1/tools/fetch`, billed per successful request) instead of fetching
directly, returning Markdown. Empty (default) fetches directly under the SSRF
policy.

The WebUI's **Tools** page edits the search provider, SearXNG URL, result
count, timeout, and fetch backend. Restart the gateway after saving.

## Sending Files (`message` Tool)

Normal replies need no tool: the turn's final answer goes to the chat. To
deliver a file (such as a generated chart), the agent calls `message` with
`content` and `media` — up to 10 workspace paths (files outside the workspace
are refused regardless of `restrictToWorkspace`) or `http://`/`https://` URLs:

- **Telegram:** uploads files (`sendPhoto`, `sendAnimation` for GIFs,
  `sendVideo`, `sendVideoNote` for filenames containing `video_note`,
  `sendVoice` for `.ogg`, `sendAudio`, or `sendDocument`; neighbouring
  photos/videos, documents, or audio files go as one album with
  `sendMediaGroup`). Remote URLs are SSRF-checked and passed to the Bot API.
- **WeChat:** downloads remote URLs (every redirect SSRF-checked, 50 MB cap),
  encrypts and uploads to the WeChat CDN.
- **WebUI:** displays workspace files inline or as download chips; remote URLs
  render as links (CSP blocks remote image loading).

`channel` and `chat_id` default to the current chat (preserving thread/reply
context). When `message` has already answered the current chat, chat apps and
cron jobs suppress the duplicate final reply. Heartbeat runs acknowledge
`message` calls without delivering them. The tool only delivers under
`wally gateway`.

`buttons` offers rows of choices such as `[["Yes", "No"], ["Cancel"]]`. On
Telegram with `inlineKeyboards: true` they become an inline keyboard (tapping
sends the label back as a message; labels > 64 bytes are trimmed). Elsewhere
they render under the text as `[Yes] [No]`.

## Image Generation (Opt-In)

`generate_image` is off by default. Enable it on the WebUI's **Tools** page or
set `tools.imageGeneration.enabled` with a key for `openrouter` (default) or
`openai`:

```json
{
  "providers": {"openrouter": {"apiKey": "sk-or-..."}},
  "tools": {"imageGeneration": {"enabled": true}}
}
```

Images are saved under `<workspace>/media/generated/<date>/` and sent via the
`message` tool's `media` field. See [image-generation.md](image-generation.md)
for all options.

## Browser Tool (Opt-In)

The `browser` tool automates Chromium through Playwright using numbered DOM
element refs (not pixel automation). It is off by default:

```json
{
  "tools": {
    "browser": {
      "enable": false,
      "headless": true,
      "startUrl": "about:blank",
      "width": 1280,
      "height": 800,
      "allowedDomains": [],
      "includeScreenshot": false,
      "maxElements": 200,
      "maxSessions": 8
    }
  }
}
```

Install the matching Chromium runtime before enabling it:

```sh
go run github.com/mxschmitt/playwright-go/cmd/playwright@v0.6201.1 install --with-deps chromium
# Or when OS dependencies are already installed:
go run github.com/mxschmitt/playwright-go/cmd/playwright@v0.6201.1 install chromium
```

`allowedDomains` restricts top-level navigation (subdomains included; empty
permits any public HTTP(S) host). Requests, redirects, and WebSockets are
checked against the shared SSRF policy, service workers are blocked, and
non-HTTP(S) navigation is rejected except `about:blank`. With
`includeScreenshot`, PNGs save to `<workspace>/media/browser/`. The browser
process exits with the gateway.

## MCP Servers

`tools.mcpServers` connects Wally to
[Model Context Protocol](https://modelcontextprotocol.io) servers:

```json
{
  "tools": {
    "mcpServers": {
      "filesystem": {
        "command": "npx",
        "args": ["-y", "@modelcontextprotocol/server-filesystem", "/home/me/notes"]
      },
      "github": {
        "url": "https://api.githubcopilot.com/mcp/",
        "headers": {"Authorization": "Bearer ${GITHUB_TOKEN}"},
        "enabledTools": ["search_repositories", "get_file_contents"],
        "toolTimeout": 60
      },
      "local": {
        "type": "stdio",
        "command": "/usr/local/bin/my-mcp-server",
        "env": {"API_KEY": "${MY_SERVER_KEY}"},
        "cwd": "~/my-server",
        "enabled": false
      }
    }
  }
}
```

| Key | Meaning |
| --- | --- |
| `type` | `stdio`, `streamableHttp` or `sse`. Optional: `command` implies `stdio`, a URL ending in `/sse` implies `sse`, any other URL implies `streamableHttp`. |
| `command`, `args`, `env`, `cwd` | Start a stdio server (set exactly one of `command` or `url`). |
| `url`, `headers` | Reach an HTTP/SSE server; headers go with every request. |
| `auth` | `"oauth"` signs an HTTP/SSE server in via browser OAuth 2.1 instead of a static header token. |
| `toolTimeout` | Per-call timeout in seconds (default 30). |
| `enabledTools` | Server tool names or `mcp_<server>_<tool>` names to expose (default `["*"]`; `[]` exposes none). |
| `enabled` | `false` keeps the entry without connecting (default `true`). |

`${VAR}` in `args`, `env`, `url`, and `headers` is expanded from the
environment at connect time. Each tool is exposed as `mcp_<server>_<tool>`
(with `[MCP <server>]` description prefix); read-only tools (`readOnlyHint`)
run concurrently. Dead sessions reconnect once and retry. `wally status` lists
servers without connecting; `wally status --mcp` probes connections and tool
counts. `wally dream` never uses MCP tools.

HTTP/SSE servers follow the SSRF policy: add local/LAN server addresses to
`tools.ssrfWhitelist` (e.g. `"127.0.0.1/32"`). Stdio servers are unaffected.

### Deferred / Searchable MCP Tool Loading

When many MCP tools are connected, sending every JSON schema on every model
request slows down turns and consumes context window. `tools.mcpToolSearch`
defers MCP tool schemas and replaces them with a compact server summary in the
system prompt plus a built-in `search_tools` tool:

```json
{
  "tools": {
    "mcpToolSearch": {"mode": "auto", "threshold": 20}
  }
}
```

| Mode | Behavior |
| --- | --- |
| `"auto"` (default) | Defers MCP tools automatically once total registered MCP tools reaches `threshold` (default `20`). Smaller setups send every MCP schema upfront with zero overhead. |
| `"on"` | Always defers MCP tools whenever at least one MCP tool is registered. |
| `"off"` | Never defers; sends every MCP tool schema on every turn. |

When deferred loading is active, the model calls `search_tools` with `query`
keywords, an optional `server` filter, or exact `names` to load matching MCP
tool schemas on demand for the rest of the turn. Activated tools are appended
in order to keep the prompt prefix cache-friendly, and tools already used in
recent conversation history stay active on follow-up turns.

### OAuth 2.1 MCP Servers

Hosted MCP servers using OAuth 2.1 (e.g. Linear, Notion, GitHub) take
`"auth": "oauth"`:

```json
{"tools": {"mcpServers": {"linear": {"url": "https://mcp.linear.app/mcp", "auth": "oauth"}}}}
```

Click **Sign in** on the WebUI's **MCP** page (`#/mcp`): Wally performs
authorization server discovery, dynamic client registration, and PKCE, then
handles the redirect at `/auth/mcp/callback` (over plain HTTP from another
machine, it redirects to `127.0.0.1` and prompts you to paste the landing URL).
Tokens are stored in `auth/mcp.json` (mode `0600`) next to `config.json`,
never in `config.json`, and refreshed automatically. After sign-in, the running
gateway connects the server immediately via hot reload.

Background connects (gateway start, `wally agent`, `status --mcp`) never open
a browser: unauthenticated servers report `authorization_required` and wait for
sign-in. Changes saved on the WebUI **MCP** page hot-reload into the running
gateway without a restart.
