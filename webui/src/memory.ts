import type { MemoryFileInfo, MemorySource, RecallHit } from "./api.ts";
import { enT, type Translator } from "./i18n/translate.ts";

export const MEMORY_SOURCES: MemorySource[] = ["all", "sessions", "history", "files"];

/** sourceLabel returns the localized label for a memory search source filter. */
export function sourceLabel(src: MemorySource, t: Translator = enT): string {
  switch (src) {
    case "sessions":
      return t("memory.sources.sessions");
    case "history":
      return t("memory.sources.history");
    case "files":
      return t("memory.sources.files");
    default:
      return t("memory.sources.all");
  }
}

/** hitBadge returns the short localized badge label for a RecallHit's source. */
export function hitBadge(hit: RecallHit, t: Translator = enT): string {
  switch (hit.source) {
    case "sessions":
      return t("memory.badges.sessions");
    case "history":
      return t("memory.badges.history");
    case "files":
      return t("memory.badges.files");
  }
}

/** hitHeading formats the human-readable source location of a RecallHit. */
export function hitHeading(hit: RecallHit): string {
  switch (hit.source) {
    case "sessions": {
      const base = hit.title ? `${hit.title} (${hit.session_key ?? ""})` : (hit.session_key ?? "");
      const pos = hit.position !== undefined ? ` · #${hit.position}` : "";
      const role = hit.role ? ` (${hit.role})` : "";
      return `${base}${pos}${role}`.trim();
    }
    case "history": {
      const parts = [hit.cursor ? `cursor #${hit.cursor}` : "history"];
      if (hit.session_key) parts.push(hit.session_key);
      return parts.join(" · ");
    }
    case "files": {
      const range =
        hit.start_line && hit.end_line
          ? hit.start_line === hit.end_line
            ? `:${hit.start_line}`
            : `:${hit.start_line}-${hit.end_line}`
          : "";
      const loc = `${hit.path ?? ""}${range}`;
      return hit.heading ? `${loc} · ${hit.heading}` : loc;
    }
  }
}

/** fileDirty reports whether draft differs from the loaded MemoryFileInfo. */
export function fileDirty(file: MemoryFileInfo | undefined, draft: string): boolean {
  if (!file) return false;
  return draft !== file.content;
}
