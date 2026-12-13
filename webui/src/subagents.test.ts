import assert from "node:assert/strict";
import { test } from "node:test";
import type { SubagentTask } from "./api.ts";
import {
  filterSubagents,
  hasRunningSubagents,
  subagentCounts,
  subagentElapsedSeconds,
  subagentStatusTone,
} from "./subagents.ts";

const tasks: SubagentTask[] = [
  {
    id: "sub-3",
    label: "Weekly Go news",
    prompt: "Find Go news",
    session_key: "weixin:u1",
    status: "running",
    created_at: "2026-12-12T10:00:00Z",
    iterations: 2,
    last_step: "Running web_search",
  },
  {
    id: "sub-2",
    label: "Audit notes",
    prompt: "Summarize notes",
    session_key: "websocket:c1",
    status: "completed",
    created_at: "2026-12-12T09:00:00Z",
    finished_at: "2026-12-12T09:01:25Z",
    iterations: 3,
    result: "All good.",
  },
  {
    id: "sub-1",
    label: "Broken run",
    prompt: "Fail",
    session_key: "telegram:42",
    status: "failed",
    created_at: "2026-12-12T08:00:00Z",
    finished_at: "2026-12-12T08:00:10Z",
    error: "upstream 503",
  },
];

test("subagentCounts and filterSubagents partition tasks by status", () => {
  assert.deepEqual(subagentCounts(tasks), {
    all: 3,
    running: 1,
    completed: 1,
    failed: 1,
    canceled: 0,
  });
  assert.equal(filterSubagents(tasks, "all").length, 3);
  assert.deepEqual(
    filterSubagents(tasks, "running").map((t) => t.id),
    ["sub-3"],
  );
  assert.deepEqual(
    filterSubagents(tasks, "canceled"),
    [],
  );
  assert.equal(hasRunningSubagents(tasks), true);
  assert.equal(hasRunningSubagents(tasks.slice(1)), false);
});

test("subagentStatusTone maps each status to a badge tone", () => {
  assert.equal(subagentStatusTone("running"), "running");
  assert.equal(subagentStatusTone("completed"), "ok");
  assert.equal(subagentStatusTone("failed"), "err");
  assert.equal(subagentStatusTone("canceled"), "muted");
});

test("subagentElapsedSeconds uses finished_at when present and nowMs while running", () => {
  const now = Date.parse("2026-12-12T10:00:42Z");
  assert.equal(subagentElapsedSeconds(tasks[0], now), 42);
  assert.equal(subagentElapsedSeconds(tasks[1], now), 85);
  assert.equal(subagentElapsedSeconds(tasks[2], now), 10);
  assert.equal(subagentElapsedSeconds({ ...tasks[0], created_at: "invalid" }, now), 0);
});
