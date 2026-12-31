// Run with `npm test` (Node's built-in runner; Node strips the types).
import assert from "node:assert/strict";
import { test } from "node:test";
import { emptyTranscript, reduce, type Action, type Transcript } from "./transcript.ts";

function run(...actions: Action[]): Transcript {
  return actions.reduce(reduce, emptyTranscript);
}

const shown = (t: Transcript) => t.messages.map((m) => [m.kind, m.content, !!m.streaming]);

test("history keeps user and assistant texts only", () => {
  const t = run({
    type: "history",
    messages: [
      { role: "user", content: "hi" },
      { role: "tool", content: "x" },
      { role: "assistant", content: "hello" },
    ],
  });
  assert.deepEqual(shown(t), [
    ["user", "hi", false],
    ["assistant", "hello", false],
  ]);
  assert.equal(t.waiting, 0);
});

test("a message's media is kept on its bubble", () => {
  const media = [{ url: "/ui/media/c.png", name: "c.png", kind: "image" as const }];
  let t = run({ type: "sent", content: "q" }, { type: "message", content: "a", media });
  assert.deepEqual(t.messages[1].media, media);
  t = run({ type: "delta", content: "p" }, { type: "message", content: "a", media });
  assert.deepEqual(t.messages[0].media, media);
  t = run({ type: "message", content: "a", media: [] });
  assert.equal(t.messages[0].media, undefined);
});

test("deltas stream into one bubble that the message replaces", () => {
  let t = run({ type: "sent", content: "q" }, { type: "progress", content: "exec" });
  assert.equal(t.waiting, 1);
  assert.equal(t.progress, "exec");
  t = reduce(t, { type: "delta", content: "Hel" });
  t = reduce(t, { type: "delta", content: "lo" });
  assert.deepEqual(shown(t), [
    ["user", "q", false],
    ["assistant", "Hello", true],
  ]);
  assert.ok(t.pendingHidden);
  t = reduce(t, { type: "progress", content: "web_fetch" });
  assert.ok(!t.pendingHidden, "progress shows below streamed text");
  t = reduce(t, { type: "message", content: "Hello!" });
  assert.deepEqual(shown(t), [
    ["user", "q", false],
    ["assistant", "Hello!", false],
  ]);
  assert.equal(t.waiting, 0);
  assert.equal(t.live, null);
  assert.equal(t.progress, null);
});

test("a message without deltas appends a bubble", () => {
  const t = run({ type: "sent", content: "a" }, { type: "sent", content: "b" }, { type: "message", content: "A" });
  assert.equal(t.waiting, 1);
  assert.deepEqual(shown(t).at(-1), ["assistant", "A", false]);
});

test("frames from another tab count as a reply due", () => {
  const t = run({ type: "delta", content: "x" });
  assert.equal(t.waiting, 1);
  assert.equal(reduce(t, { type: "message", content: "xy" }).waiting, 0);
});

test("disconnect settles the turn; history replaces the list", () => {
  let t = run({ type: "sent", content: "q" }, { type: "delta", content: "part" }, { type: "disconnected" });
  assert.equal(t.waiting, 0);
  assert.equal(t.live, null);
  assert.ok(!t.messages.some((m) => m.streaming));
  t = reduce(t, { type: "history", messages: [{ role: "user", content: "q" }] });
  assert.deepEqual(shown(t), [["user", "q", false]]);
  // ids stay unique across replacements
  assert.ok(t.messages[0].id > 2);
});

test("errors are shown", () => {
  assert.deepEqual(shown(run({ type: "error", content: "boom" })), [["error", "boom", false]]);
});

test("thinking streams into a panel apart from the reply", () => {
  let t = run({ type: "sent", content: "q" }, { type: "thinking", content: "Hm" }, { type: "thinking", content: "m." });
  assert.deepEqual(shown(t), [
    ["user", "q", false],
    ["thinking", "Hmm.", true],
  ]);
  assert.ok(t.pendingHidden, "the pending bubble hides while thinking streams");
  t = reduce(t, { type: "thinking_end" });
  assert.deepEqual(shown(t).at(-1), ["thinking", "Hmm.", false]);
  assert.ok(!t.pendingHidden);
  t = reduce(t, { type: "delta", content: "Hi" });
  t = reduce(t, { type: "message", content: "Hi!" });
  // The thinking stays above the reply, collapsed; it is not in the reply.
  assert.deepEqual(shown(t), [
    ["user", "q", false],
    ["thinking", "Hmm.", false],
    ["assistant", "Hi!", false],
  ]);
  assert.equal(t.thinking, null);
  // History does not bring it back.
  t = reduce(t, {
    type: "history",
    messages: [
      { role: "user", content: "q" },
      { role: "assistant", content: "Hi!" },
    ],
  });
  assert.ok(!t.messages.some((m) => m.kind === "thinking"));
});

test("a turn's thinking runs share one panel; the next turn gets its own", () => {
  let t = run(
    { type: "sent", content: "q" },
    { type: "thinking", content: "Need a tool." },
    { type: "thinking_end" },
    { type: "progress", content: "exec" },
    { type: "thinking", content: "\n\nGot it." },
  );
  assert.deepEqual(shown(t).at(-1), ["thinking", "Need a tool.\n\nGot it.", true]);
  t = reduce(t, { type: "message", content: "Done" });
  assert.ok(!t.messages.some((m) => m.streaming), "the reply settles thinking without thinking_end");
  t = reduce(reduce(t, { type: "sent", content: "q2" }), { type: "thinking", content: "\n\nAgain." });
  assert.deepEqual(shown(t).at(-1), ["thinking", "Again.", true]);
  assert.equal(t.messages.filter((m) => m.kind === "thinking").length, 2);
});

test("disconnect settles thinking", () => {
  const t = run({ type: "thinking", content: "x" }, { type: "disconnected" });
  assert.equal(t.thinking, null);
  assert.ok(!t.messages.some((m) => m.streaming));
});

test("structured tool calls collect into one collapsible trace per turn", () => {
  let t = run(
    { type: "sent", content: "check repo" },
    {
      type: "progress",
      content: "read README.md",
      tool: { id: "c1", name: "read_file", hint: "read README.md", status: "running" },
    },
    {
      type: "progress",
      content: "grep \"TODO\"",
      tool: { id: "c2", name: "search_files", hint: "grep \"TODO\"", status: "running" },
    },
  );
  assert.equal(t.pendingHidden, true);
  assert.equal(t.messages.length, 2);
  assert.equal(t.messages[1].kind, "tools");
  assert.equal(t.messages[1].streaming, true);
  assert.equal(t.messages[1].tools?.length, 2);

  // Finishing one tool keeps the panel streaming while the second still runs.
  t = reduce(t, {
    type: "tool_end",
    content: "read README.md",
    tool: { id: "c1", name: "read_file", hint: "read README.md", status: "done", durationMs: 35 },
  });
  assert.equal(t.messages[1].streaming, true);
  assert.equal(t.pendingHidden, true);

  // Finishing the second tool (with error) collapses the panel and restores pending dots.
  t = reduce(t, {
    type: "tool_end",
    content: "grep \"TODO\"",
    tool: { id: "c2", name: "search_files", hint: "grep \"TODO\"", status: "error", durationMs: 120, error: "Error: no access" },
  });
  assert.equal(t.messages[1].streaming, false);
  assert.equal(t.pendingHidden, false);
  assert.deepEqual(t.messages[1].tools, [
    { id: "c1", name: "read_file", hint: "read README.md", status: "done", durationMs: 35 },
    { id: "c2", name: "search_files", hint: "grep \"TODO\"", status: "error", durationMs: 120, error: "Error: no access" },
  ]);

  // Final reply leaves the trace panel above it and resets t.tools for the next turn.
  t = reduce(t, { type: "message", content: "All checked." });
  assert.equal(t.tools, null);
  assert.deepEqual(shown(t), [
    ["user", "check repo", false],
    ["tools", "", false],
    ["assistant", "All checked.", false],
  ]);

  // Disconnect settles any still-running tool step.
  const d = run(
    {
      type: "progress",
      content: "$ go test",
      tool: { id: "c3", name: "exec", hint: "$ go test", status: "running" },
    },
    { type: "disconnected" },
  );
  assert.equal(d.tools, null);
  assert.equal(d.messages[0].streaming, false);
  assert.equal(d.messages[0].tools?.[0].status, "done");
});

test("history hydrates persisted tool calls before the assistant reply", () => {
  const t = run({
    type: "history",
    messages: [
      { role: "user", content: "check tests" },
      {
        role: "assistant",
        content: "All tests pass.",
        tools: [
          {
            id: "c1",
            name: "exec",
            hint: "$ go test ./...",
            status: "done",
            input: "go test ./...",
            output: "ok ./...",
          },
        ],
      },
    ],
  });
  assert.deepEqual(shown(t), [
    ["user", "check tests", false],
    ["tools", "", false],
    ["assistant", "All tests pass.", false],
  ]);
  assert.deepEqual(t.messages[1].tools, [
    {
      id: "c1",
      name: "exec",
      hint: "$ go test ./...",
      status: "done",
      input: "go test ./...",
      output: "ok ./...",
    },
  ]);
});
