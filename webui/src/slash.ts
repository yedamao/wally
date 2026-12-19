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
