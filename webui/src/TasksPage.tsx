import { useCallback, useEffect, useState } from "react";
import {
  cancelSubagent,
  clearFinishedSubagents,
  listSubagents,
  type SubagentList,
  type SubagentStatus,
  type SubagentTask,
} from "./api";
import { Icon } from "./Icon";
import { useT } from "./i18n";
import { Markdown } from "./Markdown";
import { duration } from "./settings";
import {
  filterSubagents,
  hasRunningSubagents,
  SUBAGENT_FILTERS,
  subagentCounts,
  subagentElapsedSeconds,
  subagentStatusTone,
  type SubagentFilter,
} from "./subagents";

const POLL_MS = 2500;

type Note = { kind: "" | "ok" | "error"; text: string };

export function TasksPage() {
  const t = useT();
  const [data, setData] = useState<SubagentList | null>(null);
  const [loadError, setLoadError] = useState("");
  const [filter, setFilter] = useState<SubagentFilter>("all");
  const [expanded, setExpanded] = useState<Record<string, boolean>>({});
  const [busyId, setBusyId] = useState<string | null>(null);
  const [clearing, setClearing] = useState(false);
  const [note, setNote] = useState<Note>({ kind: "", text: "" });
  const [nowMs, setNowMs] = useState(() => Date.now());

  const load = useCallback(async (quiet = false) => {
    if (!quiet) setLoadError("");
    try {
      const next = await listSubagents();
      setData(next);
      setLoadError("");
      setNowMs(Date.now());
    } catch (err) {
      if (!quiet) {
        setData(null);
        setLoadError((err as Error).message);
      }
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const tasks = data?.tasks ?? [];
  const runningActive = hasRunningSubagents(tasks);

  useEffect(() => {
    if (!runningActive) return;
    const poll = setInterval(() => void load(true), POLL_MS);
    const tick = setInterval(() => setNowMs(Date.now()), 1000);
    return () => {
      clearInterval(poll);
      clearInterval(tick);
    };
  }, [runningActive, load]);

  const toggle = (id: string) => setExpanded((prev) => ({ ...prev, [id]: !prev[id] }));

  const onCancel = async (task: SubagentTask) => {
    setBusyId(task.id);
    setNote({ kind: "", text: "" });
    try {
      await cancelSubagent(task.id);
      setNote({ kind: "ok", text: t("tasks.canceledNote", { id: task.id }) });
      await load(true);
    } catch (err) {
      setNote({ kind: "error", text: t("tasks.cancelFailed", { message: (err as Error).message }) });
    } finally {
      setBusyId(null);
    }
  };

  const onClearFinished = async () => {
    setClearing(true);
    setNote({ kind: "", text: "" });
    try {
      const res = await clearFinishedSubagents();
      setNote({ kind: "ok", text: t("tasks.clearedNote", { count: res.cleared }) });
      await load(true);
    } catch (err) {
      setNote({ kind: "error", text: t("tasks.clearFailed", { message: (err as Error).message }) });
    } finally {
      setClearing(false);
    }
  };

  const counts = subagentCounts(tasks);
  const finishedCount = counts.completed + counts.failed + counts.canceled;
  const visible = filterSubagents(tasks, filter);

  const statusLabel = (s: SubagentStatus) => t(`tasks.status.${s}`);

  return (
    <section className="page" aria-labelledby="tasks-title">
      <header className="page-header">
        <div className="page-title">
          <h2 id="tasks-title">{t("tasks.title")}</h2>
          <p>{t("tasks.blurb")}</p>
        </div>
        <div className="actions">
          <button
            type="button"
            className="btn ghost"
            disabled={clearing || finishedCount === 0}
            onClick={() => void onClearFinished()}
          >
            <Icon name="trash" />
            {t("tasks.clearFinished")}
          </button>
          <button type="button" className="btn ghost" onClick={() => void load()}>
            <Icon name="refresh" />
            {t("common.refresh")}
          </button>
        </div>
      </header>

      {loadError && <p className="page-error">{t("tasks.loadError", { error: loadError })}</p>}
      {!loadError && !data && <p className="page-empty">{t("common.loading")}</p>}

      {data && (
        <>
          <div className="tasks-toolbar">
            <div className="memory-tabs" role="tablist" aria-label={t("tasks.filterLabel")}>
              {SUBAGENT_FILTERS.map((f) => (
                <button
                  key={f}
                  type="button"
                  role="tab"
                  aria-selected={filter === f}
                  className={"memory-tab" + (filter === f ? " active" : "")}
                  onClick={() => setFilter(f)}
                >
                  <span>{t(`tasks.filters.${f}`)}</span>
                  <span className="count">{counts[f]}</span>
                </button>
              ))}
            </div>
            <div className="tasks-meta-summary">
              <span className={"dot " + (runningActive ? "ok" : "")} aria-hidden="true" />
              <span>
                {t("tasks.concurrency", { running: data.running, max: data.max_concurrent })}
                {runningActive ? " · " + t("tasks.liveUpdating") : ""}
              </span>
            </div>
          </div>

          {note.text && (
            <p className="status-note" role="status" data-kind={note.kind || undefined}>
              {note.text}
            </p>
          )}

          {visible.length === 0 ? (
            <p className="page-empty">
              {tasks.length === 0 ? t("tasks.empty") : t("tasks.emptyFiltered")}
            </p>
          ) : (
            <ul className="tasks-list">
              {visible.map((task) => {
                const isOpen = !!expanded[task.id];
                const tone = subagentStatusTone(task.status);
                const elapsed = duration(subagentElapsedSeconds(task, nowMs));
                const source = task.session_key || [task.channel, task.chat_id].filter(Boolean).join(":");
                return (
                  <li key={task.id} className="task-card" data-status={task.status}>
                    <div className="task-head">
                      <button
                        type="button"
                        className="task-toggle"
                        aria-expanded={isOpen}
                        onClick={() => toggle(task.id)}
                      >
                        <Icon name="chevron" className={"task-chevron" + (isOpen ? " open" : "")} />
                        <span className="task-badge" data-tone={tone}>
                          {statusLabel(task.status)}
                        </span>
                        <span className="task-label">{task.label}</span>
                        <code className="task-id">{task.id}</code>
                      </button>
                      <div className="task-actions">
                        {task.status === "running" && (
                          <button
                            type="button"
                            className="btn ghost danger"
                            disabled={busyId === task.id}
                            onClick={() => void onCancel(task)}
                          >
                            <Icon name="stop" />
                            {t("common.cancel")}
                          </button>
                        )}
                      </div>
                    </div>

                    <div className="task-meta">
                      <span>{t("tasks.elapsed", { duration: elapsed })}</span>
                      {typeof task.iterations === "number" && task.iterations > 0 && (
                        <span>{t("tasks.iterations", { count: task.iterations })}</span>
                      )}
                      {source && <span className="mono">{source}</span>}
                      {task.created_at && <span>{new Date(task.created_at).toLocaleString()}</span>}
                    </div>

                    {task.status === "running" && task.last_step && (
                      <div className="task-step">
                        <span className="dot ok" aria-hidden="true" />
                        <span>{task.last_step}</span>
                      </div>
                    )}

                    {!isOpen && task.status === "failed" && task.error && (
                      <p className="task-preview err">{task.error}</p>
                    )}

                    {isOpen && (
                      <div className="task-detail">
                        <div className="task-section">
                          <h4>{t("tasks.prompt")}</h4>
                          <pre className="task-prompt">{task.prompt}</pre>
                        </div>
                        {task.result && (
                          <div className="task-section">
                            <h4>{t("tasks.result")}</h4>
                            <div className="task-result">
                              <Markdown text={task.result} />
                            </div>
                          </div>
                        )}
                        {task.error && (
                          <div className="task-section">
                            <h4>{t("tasks.error")}</h4>
                            <pre className="task-error">{task.error}</pre>
                          </div>
                        )}
                      </div>
                    )}
                  </li>
                );
              })}
            </ul>
          )}
        </>
      )}
    </section>
  );
}
