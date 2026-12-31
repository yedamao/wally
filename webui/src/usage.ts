// Helpers for formatting token counts and context window fullness.

export function formatTokens(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return "0";
  if (n < 1000) return String(Math.round(n));
  if (n < 10000) return `${(n / 1000).toFixed(1)}k`;
  if (n < 1000000) return `${Math.round(n / 1000)}k`;
  return `${(n / 1000000).toFixed(1)}M`;
}

export function contextPercent(tokens: number, window: number): number {
  if (!Number.isFinite(tokens) || !Number.isFinite(window) || tokens <= 0 || window <= 0) return 0;
  return Math.min(100, Math.round((tokens / window) * 100));
}

export function contextTone(pct: number): "normal" | "warn" | "high" {
  if (pct >= 85) return "high";
  if (pct >= 65) return "warn";
  return "normal";
}
