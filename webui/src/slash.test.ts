import assert from "node:assert/strict";
import { test } from "node:test";
import { matchSlashCommands, SLASH_COMMANDS } from "./slash.ts";

test("matchSlashCommands returns all commands on leading slash", () => {
  assert.equal(matchSlashCommands("/").length, SLASH_COMMANDS.length);
  assert.deepEqual(
    matchSlashCommands("/c").map((c) => c.name),
    ["/compact"],
  );
  assert.deepEqual(
    matchSlashCommands("/ST").map((c) => c.name),
    ["/stop"],
  );
});

test("matchSlashCommands ignores normal text, unknown commands, and multi-token input", () => {
  assert.deepEqual(matchSlashCommands(""), []);
  assert.deepEqual(matchSlashCommands("hello /new"), []);
  assert.deepEqual(matchSlashCommands("/new extra"), []);
  assert.deepEqual(matchSlashCommands("/unknown"), []);
  assert.deepEqual(matchSlashCommands("/approve ap-1"), []);
});
