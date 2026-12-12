# Memory, Subagents & Automation

## History Consolidation

Sessions keep their full transcript, but only part of it is replayed to the
model. Before each turn, if more than `maxHistoryMessages` unsummarized
messages would be replayed, or the estimated prompt (about four bytes per
token) plus `maxTokens` would not fit in `contextWindowTokens`, the oldest
complete turns are summarized by the model. The newest turns that fit in half
of each limit stay verbatim.

The summary merges the previous one, is appended to
`<workspace>/memory/history.jsonl` as one
`{"cursor", "timestamp", "content", "session_key"}` line, and then replaces the
archived turns at the end of the system prompt. The session records the
boundary (`last_consolidated`) and the summary.

If summarization fails, the error is logged and that turn simply replays the
last `maxHistoryMessages` messages (as with `"consolidation": {"enable": false}`);
nothing is lost and the next turn tries again. The shell guard refuses commands
that write to `memory/history.jsonl` or `memory/.dream_cursor`.

## Long-Term Memory (Dream)

`wally dream` turns archived summaries into durable memory, like nanobot's
Dream job. Each run reads up to `dream.batchEntries` entries of
`memory/history.jsonl` newer than `memory/.dream_cursor` and gives them to one
agent turn (not saved as a session) whose only tools are `read_file` and
`list_dir` inside the workspace and `write_file`/`edit_file` limited to
`SOUL.md`, `USER.md`, `memory/MEMORY.md`, and files under `skills/`. Replace
its instructions by writing `<workspace>/prompts/dream.md`.

- The cursor moves only if the turn finishes normally; a failed or interrupted
  run exits with status 1 and retries the same entries next time.
- Changed memory files are committed with `git` as `dream: <timestamp>`
  (author `nanobot`), listing changed files in the body. A workspace not in a
  repository gets one with a `.gitignore` versioning only long-term memory; a
  workspace inside another repository is not committed to; without `git` on
  `PATH` the step is skipped. Only memory paths are committed, never anything
  else you staged. Use `git log`/`git revert` in the workspace to audit or undo
  Dream's edits.
- Finally `history.jsonl` is trimmed to the newest `dream.maxHistoryEntries`
  entries (0 disables trimming). Entries Dream has not processed yet are always
  kept.

`wally gateway` runs Dream on a schedule as the protected cron job `dream`:
every `dream.intervalH` hours (default 2), or on `dream.cron` (a 5-field cron
expression in the host's local time zone). `"intervalH": 0` with no `cron`
turns the schedule off. A pass with no new history entries does not call the
model. Without the gateway, run `wally dream` from system cron or a timer.

Overlapping runs are refused, and history appends from a running agent are safe
while Dream trims the file.

## Memory Recall

The read-only `memory_recall` tool searches across three sources in one call
(supporting both English and CJK queries):

- **Past sessions (`sessions`):** full-text SQLite FTS5 search over all stored
  user and assistant messages (including older turns consolidated past
  `last_consolidated`), returning surrounding context messages. Existing
  session databases are automatically upgraded and backfilled on open.
- **History archive (`history`):** searches consolidated summaries in
  `memory/history.jsonl`.
- **Workspace memory files (`files`):** searches markdown sections in
  `memory/MEMORY.md`, `USER.md`, `SOUL.md`, `AGENTS.md`, `HEARTBEAT.md`,
  `memory/*.md`, and `skills/*/SKILL.md`.

Results can be filtered by `source` (`all`, `sessions`, `history`, `files`),
`session_key` (or `"current"` for the active chat), `since` (`YYYY-MM-DD` or
RFC 3339), and `limit`. The WebUI's **Memory** page (`#/memory`) exposes the
same search alongside an editor for curated memory files (`MEMORY.md`,
`USER.md`, `SOUL.md`, `HEARTBEAT.md`) and recent Dream history.

## Background Subagents

The `spawn` tool delegates long or independent tasks (research, code audits,
multi-step analysis) to an isolated background subagent without blocking the
active chat or cluttering its context window. Ask Wally naturally—e.g.
*"in the background, compare 5 keyboards and summarize the top 3"*—or manage
tasks with *"what background tasks are running?"* and *"cancel sub-1"*.

- Each subagent runs in its own goroutine with a clean context, up to 15 tool
  iterations, a 10-minute timeout (with automatic no-tool wrap-up of partial
  findings if time runs out), and a restricted toolset (file, shell, web,
  `memory_recall`, and MCP tools; `spawn`, `cron`, and `message` are excluded
  so subagents cannot recurse or spam channels).
- At most 4 background subagents run concurrently.
- Tasks are scoped to the chat session that created them (other chats cannot
  inspect or cancel them). When finished, the final report is recorded in the
  originating session and delivered back to that chat.

## Scheduled Jobs (Cron)

The agent has a `cron` tool, so you can ask naturally: *"remind me to stretch
every 90 minutes"*, *"every weekday at 9:00 Berlin time, summarize my calendar
file"*, *"at 18:30 tell me to leave"*.

| Argument | Meaning |
| --- | --- |
| `action` | `add`, `list` or `remove`. |
| `message` | What to do when the job fires (required for `add`). |
| `every_seconds` | Run every N seconds, counted from the previous run. |
| `cron_expr`, `tz` | Run on a 5-field cron expression (`minute hour day month weekday`, with ranges, lists, steps, `jan`–`dec`, `sun`–`sat` and `@daily`-style macros) in IANA zone `tz` (default: host local zone). |
| `at` | Run once at an ISO date-time (`2026-02-12T10:30:00`, optional offset; naive values use local time). Deleted after it runs. |
| `name` | Optional label (default: start of `message`). |
| `job_id` | Job ID to `remove`. |

`add` requires exactly one of `every_seconds`, `cron_expr`, and `at`.

A job belongs to the chat it was created in. When it fires, the gateway runs
`message` as a turn in that chat's session (the model sees it is a scheduled
job and cannot schedule new jobs from it) and sends the reply to that chat,
thread included. Jobs are stored in `<workspace>/cron/jobs.json` (checked at
least every 5 minutes so externally added jobs are picked up). Jobs that came
due while the gateway was down are skipped, except one-time (`at`) jobs, which
run once at startup. Each job keeps its last 20 runs in `jobs.json` (visible
under **History** on the WebUI Cron page).

`wally agent` offers the tool too, though only the gateway runs jobs. Manage
jobs from the shell:

```sh
wally cron list [--all]        # --all includes disabled jobs
wally cron remove <id>
wally cron run <id> [--force]
```

`list` and `remove` only touch `jobs.json` and need no API key. `run` runs the
job right away in the current process and prints the reply (without sending to
the chat). The `dream` and `heartbeat` system jobs cannot be removed; configure
`dream.intervalH`/`dream.cron` or `gateway.heartbeat` instead.

## Heartbeat

The heartbeat is for periodic background checks that stay quiet unless there is
something worth reporting (*"tell me if the nightly build failed"*, *"check
`todo.md` for overdue items"*).

Write checks under `## Active Tasks` in `<workspace>/HEARTBEAT.md` (headings,
blank lines, `<!-- -->` comments, and other sections are ignored):

```markdown
## Active Tasks

- If build/status.txt says FAILED, tell me which step failed.
```

While `gateway.heartbeat.enabled` is true (default), `wally gateway` runs the
protected `heartbeat` job every `gateway.heartbeat.intervalS` seconds (default
1800) and prints `Heartbeat: every 30m` at startup. Each run:

1. Reads `HEARTBEAT.md`; if missing or empty, ends without calling the model.
2. Picks the most recently active chat of a running channel (not CLI).
3. Runs the tasks as an agent turn in the separate `heartbeat` session.
4. Asks the model in one short extra request whether the reply is worth
   notifying you about or routine (*"All clear."*). Any failure answers no.
5. Only if yes, delivers the reply to that chat and records it in its history.

Override the evaluator prompt via `<workspace>/prompts/evaluator.md`, or run
one pass manually with `wally cron run heartbeat`.
