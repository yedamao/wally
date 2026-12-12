import assert from "node:assert/strict";
import test from "node:test";
import { translate, type Translator } from "./i18n/translate.ts";
import { fileDirty, hitBadge, hitHeading, sourceLabel } from "./memory.ts";

const zhT: Translator = (key, vars) => translate("zh-CN", key, vars);

test("sourceLabel and hitBadge localize in English and zh-CN", () => {
  assert.equal(sourceLabel("all"), "All sources");
  assert.equal(sourceLabel("sessions", zhT), "历史会话");
  assert.equal(hitBadge({ source: "sessions", score: 1, snippet: "hi" }), "session");
  assert.equal(hitBadge({ source: "history", score: 1, snippet: "hi" }, zhT), "摘要");
  assert.equal(hitBadge({ source: "files", score: 1, snippet: "hi" }), "file");
});

test("hitHeading formats session, history, and file hits", () => {
  assert.equal(
    hitHeading({
      source: "sessions",
      score: 1,
      session_key: "telegram:1",
      title: "Health",
      position: 4,
      role: "assistant",
      snippet: "Dr. Chen",
    }),
    "Health (telegram:1) · #4 (assistant)",
  );
  assert.equal(
    hitHeading({
      source: "history",
      score: 1,
      cursor: 7,
      session_key: "weixin:a",
      snippet: "summary",
    }),
    "cursor #7 · weixin:a",
  );
  assert.equal(
    hitHeading({
      source: "files",
      score: 1,
      path: "memory/MEMORY.md",
      heading: "## Health",
      start_line: 3,
      end_line: 8,
      snippet: "Dr. Chen",
    }),
    "memory/MEMORY.md:3-8 · ## Health",
  );
});

test("fileDirty detects unsaved edits", () => {
  const f = { name: "MEMORY.md", path: "memory/MEMORY.md", content: "hello", exists: true };
  assert.equal(fileDirty(f, "hello"), false);
  assert.equal(fileDirty(f, "hello!"), true);
  assert.equal(fileDirty(undefined, "x"), false);
});
