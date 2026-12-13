import type { SubagentStatus, SubagentTask } from "./api";

export type SubagentFilter = "all" | SubagentStatus;

export const SUBAGENT_FILTERS: readonly SubagentFilter[] = ["all", "running", "completed", "failed", "canceled"];

export function filterSubagents(tasks: SubagentTask[], filter: SubagentFilter): SubagentTask[] {
  if (filter === "all") return tasks;
  return tasks.filter((t) => t.status === filter);
}

export function subagentCounts(tasks: SubagentTask[]): Record<SubagentFilter, number> {
  const counts: Record<SubagentFilter, number> = {
    all: tasks.length,
    running: 0,
    completed: 0,
    failed: 0,
    canceled: 0,
  };
  for (const t of tasks) {
    if (t.status in counts) counts[t.status]++;
  }
  return counts;
}

export function hasRunningSubagents(tasks: SubagentTask[]): boolean {
  return tasks.some((t) => t.status === "running");
}

export function subagentStatusTone(status: SubagentStatus): "running" | "ok" | "err" | "muted" {
  switch (status) {
    case "running":
      return "running";
    case "completed":
      return "ok";
    case "failed":
      return "err";
    case "canceled":
      return "muted";
  }
}

export function subagentElapsedSeconds(task: SubagentTask, nowMs: number = Date.now()): number {
  const start = Date.parse(task.created_at);
  if (Number.isNaN(start)) return 0;
  const end = task.finished_at ? Date.parse(task.finished_at) : nowMs;
  if (Number.isNaN(end) || end < start) return 0;
  return Math.floor((end - start) / 1000);
}
