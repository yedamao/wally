export interface SlashCommand {
  name: string;
  descKey: "composer.commands.new" | "composer.commands.compact" | "composer.commands.stop" | "composer.commands.help";
}

export interface SlashSkill {
  name: string;
  description?: string;
  installed?: boolean;
  enabled?: boolean;
}

export type SlashItem =
  | { kind: "command"; name: string; descKey: SlashCommand["descKey"] }
  | { kind: "skill"; name: string; description: string };

export const SLASH_COMMANDS: readonly SlashCommand[] = [
  { name: "/new", descKey: "composer.commands.new" },
  { name: "/compact", descKey: "composer.commands.compact" },
  { name: "/stop", descKey: "composer.commands.stop" },
  { name: "/help", descKey: "composer.commands.help" },
];

const BUILTIN_NAMES = new Set(SLASH_COMMANDS.map((c) => c.name));

// matchSlashCommands returns built-in commands and enabled installed skills
// matching input while the user is typing a single-token leading "/" command.
export function matchSlashCommands(input: string, skills: readonly SlashSkill[] = []): SlashItem[] {
  if (!input.startsWith("/") || /\s/.test(input)) return [];
  const q = input.toLowerCase();
  const term = q.slice(1);
  const commands: SlashItem[] = SLASH_COMMANDS.filter((c) => c.name.startsWith(q)).map((c) => ({
    kind: "command",
    name: c.name,
    descKey: c.descKey,
  }));
  const seen = new Set(BUILTIN_NAMES);
  const matchedSkills: SlashItem[] = [];
  for (const s of skills) {
    if (s.installed === false || s.enabled === false) continue;
    const raw = s.name.trim();
    if (!raw || /\s/.test(raw)) continue;
    const slashName = "/" + raw;
    const lower = slashName.toLowerCase();
    if (seen.has(lower)) continue;
    seen.add(lower);
    if (lower.startsWith(q) || (term !== "" && raw.toLowerCase().includes(term))) {
      matchedSkills.push({
        kind: "skill",
        name: slashName,
        description: (s.description ?? "").trim(),
      });
    }
  }
  matchedSkills.sort((a, b) => a.name.localeCompare(b.name));
  return [...commands, ...matchedSkills];
}

// exactSlashCommand returns the built-in command whose name equals input,
// ignoring case and surrounding space. A partial prefix such as "/" is not a
// match, so Enter must not run the highlighted menu item.
export function exactSlashCommand(input: string): SlashCommand | undefined {
  const q = input.trim().toLowerCase();
  return SLASH_COMMANDS.find((c) => c.name === q);
}
