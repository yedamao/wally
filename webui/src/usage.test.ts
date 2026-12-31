import assert from "node:assert/strict";
import { test } from "node:test";
import { contextPercent, contextTone, formatTokens } from "./usage.ts";

test("formatTokens formats counts compactly", () => {
  assert.equal(formatTokens(0), "0");
  assert.equal(formatTokens(-5), "0");
  assert.equal(formatTokens(842), "842");
  assert.equal(formatTokens(1250), "1.3k");
  assert.equal(formatTokens(14200), "14k");
  assert.equal(formatTokens(128000), "128k");
  assert.equal(formatTokens(1500000), "1.5M");
});

test("contextPercent and contextTone clamp and bucket fullness", () => {
  assert.equal(contextPercent(0, 128000), 0);
  assert.equal(contextPercent(12800, 128000), 10);
  assert.equal(contextPercent(200000, 128000), 100);
  assert.equal(contextPercent(1000, 0), 0);
  assert.equal(contextTone(10), "normal");
  assert.equal(contextTone(65), "warn");
  assert.equal(contextTone(85), "high");
});
