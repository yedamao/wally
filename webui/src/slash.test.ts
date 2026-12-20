import assert from "node:assert/strict";
import { test } from "node:test";
import { exactSlashCommand, matchSlashCommands, SLASH_COMMANDS } from "./slash.ts";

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

test("exactSlashCommand matches only a full command name", () => {
  assert.equal(exactSlashCommand("/"), undefined);
  assert.equal(exactSlashCommand("/n"), undefined);
  assert.equal(exactSlashCommand("/new extra"), undefined);
  assert.equal(exactSlashCommand("/new")?.name, "/new");
  assert.equal(exactSlashCommand("  /NEW ")?.name, "/new");
});

test("matchSlashCommands ignores normal text, unknown commands, and multi-token input", () => {
  assert.deepEqual(matchSlashCommands(""), []);
  assert.deepEqual(matchSlashCommands("hello /new"), []);
  assert.deepEqual(matchSlashCommands("/new extra"), []);
  assert.deepEqual(matchSlashCommands("/unknown"), []);
  assert.deepEqual(matchSlashCommands("/approve ap-1"), []);
});
