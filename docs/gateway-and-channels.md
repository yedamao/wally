# Gateway, Channels & API

## Gateway

`wally gateway` is the always-on daemon mode: it builds the agent (same config,
workspace, sessions, and MCP servers as `wally agent`), starts every enabled
channel under `channels`, runs scheduled cron/Dream/heartbeat jobs, and serves
the health endpoint until stopped. Each chat is its own session
(`<channel>:<chat id>`); different chats run in parallel while messages within
one chat run in order.

```json
{
  "channels": {
    "telegram": {"enabled": true, "...": "channel-specific settings"}
  },
  "gateway": {"host": "127.0.0.1", "port": 18790, "shutdownTimeout": 30}
}
```

Supported channels: [Feishu](#feishu), [Telegram](#telegram), [WeChat](#wechat), and `websocket`
([WebUI](webui.md)).

- **Health endpoint:** `GET http://<host>:<port>/healthz` (and `/health`)
  returns `{"status":"ok"}`. Listens on loopback by default; `--host` and
  `--port` override config (port 0 picks a free port).
- **Delivery:** failed sends retry after 1, 2, and 4 seconds unless the channel
  reports a permanent error. A channel that fails to start is logged and
  skipped while others keep running.
- **Graceful shutdown:** on SIGINT/SIGTERM, the gateway stops accepting new
  work, gives in-flight turns up to `shutdownTimeout` seconds to finish (0
  cancels immediately), delivers their replies, then stops subagents, channels,
  health server, MCP servers, and SQLite in order. A second signal exits
  immediately with status 1.
- **Background management:** `wally gateway --background` detaches a persistent
  gateway managed by `wally gateway status|stop|restart|logs --tail N`. State
  lives in `<config-dir>/run/gateway.json` and logs in
  `<config-dir>/logs/gateway.log`.

### Running as an OS Service

`wally gateway --background` stops on logout or reboot. Install an OS user
service to keep Wally running across restarts:

```sh
wally gateway service install --dry-run   # inspect plist/unit and commands
wally gateway service install             # write, load, enable and start
wally gateway service status
wally gateway service stop
wally gateway service start
wally gateway service uninstall
```

(`gateway install-service` and `gateway uninstall-service` are accepted as
aliases.) Install from a compiled binary (`go build` or `go install`), not
`go run`.

- **What it runs:** a foreground `wally gateway --config <abs path> --port <n>`
  supervised by launchd or systemd. A fixed port is required (0 is refused).
- **macOS:** `~/Library/LaunchAgents/ai.wally.gateway.plist` (`gui/<uid>`,
  `RunAtLoad`, `KeepAlive {SuccessfulExit: false}`). Logs go to
  `logs/wally-gateway.launchd.log` and `.launchd.err.log`.
- **Linux:** `~/.config/systemd/user/wally-gateway.service` (`Restart=always`,
  `RestartSec=10`). Run `loginctl enable-linger $USER` to start at boot without
  a login.
- **Names & coexistence:** `--name` defaults to `wally-gateway`
  (`ai.wally.gateway` / `wally-gateway.service`), separate from Python
  nanobot's `ai.nanobot.gateway` / `nanobot-gateway.service`.
- **Existing gateways:** stop any existing gateway for the same config first
  (`wally gateway stop`). The service gateway records itself as a foreground
  gateway, so `wally gateway status` sees it and `wally webui` attaches to it.
- **Environment:** only `PATH` is captured at install time; store API keys and
  tokens in `config.json` rather than shell-profile env vars.

---

## Feishu (Lark)

Wally connects to Feishu / Lark via **WebSocket Long Connection** mode — no
public webhook URL or reverse proxy is needed.

1. In the [Feishu Open Platform](https://open.feishu.cn/app) (or Lark Open
   Platform), create a Custom App and enable the **Bot** capability.
2. Under **Permissions**, grant:
   - `im:message` (send/receive messages)
   - `im:message.p2p_msg:readonly` (direct messages)
   - `im:message.group_at_msg:readonly` (group @-mentions; or `im:message.group_msg` for `groupPolicy: "open"`)
   - `im:message:send_as_bot` (send replies, images, and files)
   - `im:resource` (download inbound images/files/audio and upload outbound attachments)
   - `im:message.reactions:write_only` *(optional)* — enables the `Typing` reaction while Wally is working on a reply
3. Under **Events & Callbacks → Event Configuration**, choose **Receive events
   through persistent connection (WebSocket)** and subscribe to
   `im.message.receive_v1`.
   - *(Optional, for clickable card buttons)* Under **Events & Callbacks →
     Callbacks**, also choose **Receive callbacks through persistent
     connection** and subscribe to `card.action.trigger`.
4. Add `channels.feishu` to `~/.wally/config.json` and start `wally gateway`:

```json
{
  "channels": {
    "feishu": {
      "enabled": true,
      "appId": "cli_your_app_id",
      "appSecret": "your_app_secret",
      "allowFrom": ["ou_your_open_id"],
      "groupPolicy": "mention",
      "replyToMessage": true
    }
  }
}
```

Only `enabled`, `appId` (or `WALLY_FEISHU_APP_ID`), and `appSecret` (or
`WALLY_FEISHU_APP_SECRET`) are required. Set `"apiBase": "https://open.larksuite.com"`
for international Lark. With an empty `allowFrom`, DM strangers receive a
10-minute pairing code (`wally pairing approve <code>`). Replies are delivered
as Feishu schema-2.0 interactive Markdown cards.

- **Streaming cards & interactive buttons:** while a turn runs, Wally streams
  tool progress (`⏳ ...`) and partial reply text into a single live-updating
  card via `PATCH /open-apis/im/v1/messages/{id}` (throttled ~700 ms) and
  replaces it in place with the final Markdown reply. Outbound button rows
  (such as Tool Approval prompts and `message` tool buttons) render as
  clickable Schema 2.0 callback buttons; clicks arrive over the same WebSocket
  as `card.action.trigger`, show a toast confirmation, replace the card's
  buttons with the chosen label, and dispatch the selection back to Wally.

- **Media, files, voice & replies:** inbound images (including images embedded
  in rich-text `post` messages), files (PDF, DOCX, etc.), audio, and videos are
  downloaded to `<workspace>/media/feishu/`. Images are attached directly for
  vision models; audio is transcribed via Whisper when `providers.openai.apiKey`
  is configured. Replies to earlier messages (`parent_id`) fetch and include the
  quoted message context. Outbound files from `generate_image` or the `message`
  tool upload via `/open-apis/im/v1/images` (images ≤ 10 MB) or
  `/open-apis/im/v1/files` (other files ≤ 30 MB, SSRF-checked for remote URLs).
- **Typing feedback:** Wally adds a `Typing` emoji reaction to the triggering
  message while processing and removes it once the reply is sent.

---

## Telegram

Create a bot with [@BotFather](https://t.me/BotFather), enable the channel, and
run `wally gateway`:

```json
{
  "channels": {
    "telegram": {
      "enabled": true,
      "token": "123456:ABC-your-bot-token",
      "allowFrom": ["123456789", "your_username"],
      "groupPolicy": "mention",
      "replyToMessage": false,
      "inlineKeyboards": false,
      "pollTimeout": 30,
      "proxy": ""
    }
  }
}
```

Only `enabled` and `token` (or `WALLY_TELEGRAM_TOKEN`) are required. Optional
fields: `apiBase` (default `https://api.telegram.org`) and `proxy`
(`http://`, `https://`, or `socks5://`; otherwise `HTTPS_PROXY` applies).

- **Access control & pairing:** `allowFrom` lists numeric user IDs and/or
  usernames (`"*"` allows everyone). With an empty list, strangers messaging in
  a DM receive a 10-minute pairing code (also logged by the gateway):

  ```sh
  wally pairing list
  wally pairing approve ABCD-EFGH
  wally pairing deny ABCD-EFGH
  wally pairing revoke telegram 123456789
  ```

  Approvals live in `pairing.json` next to `config.json` and apply immediately
  without restarting. Strangers in groups get no code and are dropped.
- **Groups & topics:** `groupPolicy: "mention"` (default) answers only
  @-mentions, replies to the bot, and `/commands`; `"open"` answers every
  allowed sender (disable BotFather privacy mode with `/setprivacy`). Forum
  topics get their own sessions (`telegram:<chat id>:topic:<thread id>`).
- **Media & voice:** inbound photos, videos, video notes, documents, and voice
  notes (up to Telegram's 20 MB `getFile` limit) are saved to
  `<workspace>/media/telegram/`. Voice notes are transcribed via OpenAI's
  Whisper API when `providers.openai.apiKey` is configured. Outbound files from
  the `message` tool upload as photos/GIFs/videos/video notes/voice/audio/docs
  and group adjacent media into albums.

---

## WeChat

The `weixin` channel connects a personal WeChat account via Tencent's iLink bot
API (`https://ilinkai.weixin.qq.com`) using HTTP long polling and QR login.
(WeCom enterprise is not supported.)

```json
{
  "channels": {
    "weixin": {
      "enabled": true,
      "allowFrom": []
    }
  }
}
```

```sh
wally channels login weixin    # prints a QR code link; scan it with WeChat
wally gateway
```

- **Multiple accounts:** add named keys like `channels.weixin.work` and log in
  with `wally channels login weixin.work` (saved separately in
  `state/weixin.work/account.json`; default is `state/weixin/account.json`).
- **QR login:** Wally prints the QR link; render it with e.g.
  `qrencode -t ansiutf8 '<link>'` and scan on your phone. Re-running login is a
  no-op while a login is saved; pass `--force` to re-authenticate.
- **Optional settings:** `token` (or `WALLY_WEIXIN_TOKEN`), `allowFrom`,
  `baseUrl`, `routeTag` (`SKRouteTag` header), `stateDir`, `pollTimeout`
  (default 35s).
- **Access control:** same `allowFrom` and pairing flow as Telegram
  (`wally pairing approve <code>`, `wally pairing revoke weixin <user id>`).
  Group chats (`...@chatroom`) get no pairing code.
- **Messages & media:** supports text, quoted messages (`[引用: ...]`), WeChat
  voice transcripts, and encrypted CDN media downloads/uploads (up to 50 MB,
  saved under `media/weixin/`). Replies clean up Markdown WeChat renders badly
  and chunk at 1800 characters.
- **Reply window (`context_token`):** iLink requires a recent user message's
  `context_token` (max 8 replies per token). Replies that cannot be sent
  immediately (e.g. cron jobs before a user writes) are queued (up to 3 per
  user) and delivered when the user writes next. If a login expires, re-run
  `wally channels login weixin --force` and polling resumes automatically.

---

## OpenAI-Compatible HTTP API

Wally can expose the agent over a minimal OpenAI-compatible API so any OpenAI
SDK or client can drive full agent turns (with tools, MCP, and memory):

```sh
wally serve                          # 127.0.0.1:8900
wally serve --port 9000 --timeout 300
```

`wally serve` runs only the API. To run it inside the gateway alongside chat
channels and cron jobs, set `"api": {"enabled": true}`:

```json
{
  "api": {"enabled": true, "host": "127.0.0.1", "port": 8900, "timeout": 120, "apiKey": ""}
}
```

| Key | Meaning |
| --- | --- |
| `enabled` | Run the API inside `wally gateway` (default `false`). Ignored by `wally serve`. |
| `host`, `port` | Bind address (default `127.0.0.1:8900`; overridden by `--host`/`--port`). |
| `timeout` | Per-request turn timeout in seconds (default 120). |
| `apiKey` | Optional Bearer token (`WALLY_API_KEY` overrides). Required for non-loopback hosts. |

### Endpoints

- `GET /health` — `{"status":"ok"}` (unauthenticated)
- `GET /v1/models` — lists `agents.defaults.model`
- `POST /v1/chat/completions` — runs the single user message as one agent turn
  in session `api:<session_id>` (default `api:default`).

```sh
curl http://127.0.0.1:8900/v1/chat/completions \
  -H "Authorization: Bearer $WALLY_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"messages": [{"role": "user", "content": "hi"}], "session_id": "my-session"}'
```

```python
from openai import OpenAI

client = OpenAI(base_url="http://127.0.0.1:8900/v1", api_key="local-no-key", max_retries=0)
model = client.models.list().data[0].id
resp = client.chat.completions.create(
    model=model,
    messages=[{"role": "user", "content": "hi"}],
    extra_body={"session_id": "my-session"},
)
print(resp.choices[0].message.content)
```

Notes:
- Each request must contain exactly one `role: "user"` text message; sessions
  are kept server-side (`/new`, `/compact`, `/help` work).
- `"stream": true` returns SSE (`chat.completion.chunk` + `data: [DONE]`, with
  `: keep-alive` comments every 15s while tools run).
- Disable client auto-retries (`max_retries=0`): requests are not idempotent.
- Text-only: image parts and multipart uploads are rejected (400).
