export interface SlashCommand {
  name: string;
  descKey: "composer.commands.new" | "composer.commands.compact" | "composer.commands.stop" | "composer.commands.help";
}

export const SLASH_COMMANDS: readonly SlashCommand[] = [
  { name: "/new", descKey: "composer.commands.new" },
  { name: "/compact", descKey: "composer.commands.compact" },
  { name: "/stop", descKey: "composer.commands.stop" },
  { name: "/help", descKey: "composer.commands.help" },
];

// matchSlashCommands returns built-in commands matching input while the user
// is typing a single-token leading "/" command (no whitespace yet).
export function matchSlashCommands(input: string): SlashCommand[] {
  if (!input.startsWith("/") || /\s/.test(input)) return [];
  const q = input.toLowerCase();
  return SLASH_COMMANDS.filter((c) => c.name.startsWith(q));
}

// exactSlashCommand returns the command whose name equals input, ignoring
// case and surrounding space. A partial prefix such as "/" is not a match,
// so Enter must not run the highlighted menu item.
export function exactSlashCommand(input: string): SlashCommand | undefined {
  const q = input.trim().toLowerCase();
  return SLASH_COMMANDS.find((c) => c.name === q);
}
