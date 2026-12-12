import { useCallback, useEffect, useState, type FormEvent } from "react";
import {
  getMemoryOverview,
  saveMemoryFile,
  searchMemory,
  type MemoryOverview,
  type MemorySource,
  type RecallHit,
} from "./api";
import { Fill, useT } from "./i18n";
import { Icon } from "./Icon";
import { fileDirty, hitBadge, hitHeading, MEMORY_SOURCES, sourceLabel } from "./memory";

export function MemoryPage() {
  const t = useT();
  const [overview, setOverview] = useState<MemoryOverview | null>(null);
  const [loadError, setLoadError] = useState("");

  // Recall search state
  const [query, setQuery] = useState("");
  const [source, setSource] = useState<MemorySource>("all");
  const [searching, setSearching] = useState(false);
  const [searchError, setSearchError] = useState("");
  const [searchedQuery, setSearchedQuery] = useState("");
  const [hits, setHits] = useState<RecallHit[] | null>(null);

  // Curated file editor state
  const [activeFile, setActiveFile] = useState("MEMORY.md");
  const [drafts, setDrafts] = useState<Record<string, string>>({});
  const [saving, setSaving] = useState(false);
  const [saveNote, setSaveNote] = useState<{ kind: "ok" | "err"; text: string } | null>(null);

  const load = useCallback(async () => {
    setLoadError("");
    try {
      const ov = await getMemoryOverview();
      setOverview(ov);
      setDrafts((prev) => {
        const next: Record<string, string> = { ...prev };
        for (const f of ov.files) {
          if (!(f.name in next)) {
            next[f.name] = f.content;
          }
        }
        return next;
      });
    } catch (err) {
      setOverview(null);
      setLoadError((err as Error).message);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const runSearch = async (ev: FormEvent) => {
    ev.preventDefault();
    const q = query.trim();
    if (!q || searching) return;
    setSearching(true);
    setSearchError("");
    try {
      const res = await searchMemory(q, source);
      setSearchedQuery(res.query);
      setHits(res.hits);
    } catch (err) {
      setHits(null);
      setSearchError((err as Error).message);
    } finally {
      setSearching(false);
    }
  };

  const currentFile = overview?.files.find((f) => f.name === activeFile) ?? overview?.files[0];
  const currentDraft = currentFile ? (drafts[currentFile.name] ?? currentFile.content) : "";
  const dirty = fileDirty(currentFile, currentDraft);

  const handleSave = async () => {
    if (!currentFile || saving) return;
    setSaving(true);
    setSaveNote(null);
    try {
      const saved = await saveMemoryFile(currentFile.name, currentDraft);
      setOverview((prev) =>
        prev
          ? {
              ...prev,
              files: prev.files.map((f) => (f.name === saved.name ? saved : f)),
            }
          : prev,
      );
      setDrafts((prev) => ({ ...prev, [saved.name]: saved.content }));
      setSaveNote({ kind: "ok", text: t("memory.saved", { name: saved.name }) });
    } catch (err) {
      setSaveNote({
        kind: "err",
        text: t("memory.saveFailed", { name: currentFile.name, message: (err as Error).message }),
      });
    } finally {
      setSaving(false);
    }
  };

  const handleReset = () => {
    if (!currentFile) return;
    setDrafts((prev) => ({ ...prev, [currentFile.name]: currentFile.content }));
    setSaveNote(null);
  };

  return (
    <section className="page" aria-labelledby="memory-heading">
      <header className="page-header">
        <div className="page-title">
          <h2 id="memory-heading">{t("memory.heading")}</h2>
          <p>{t("memory.blurb")}</p>
        </div>
        <button type="button" className="btn ghost" onClick={() => void load()} disabled={saving}>
          <Icon name="refresh" />
          {t("common.refresh")}
        </button>
      </header>

      <div className="cron-form">
        <h3>{t("memory.searchTitle")}</h3>
        <form className="memory-search-bar" onSubmit={(ev) => void runSearch(ev)}>
          <input
            type="search"
            value={query}
            placeholder={t("memory.searchPlaceholder")}
            aria-label={t("memory.searchTitle")}
            onChange={(ev) => setQuery(ev.target.value)}
          />
          <select
            value={source}
            aria-label={t("memory.sources.all")}
            onChange={(ev) => setSource(ev.target.value as MemorySource)}
          >
            {MEMORY_SOURCES.map((src) => (
              <option key={src} value={src}>
                {sourceLabel(src, t)}
              </option>
            ))}
          </select>
          <button type="submit" disabled={searching || !query.trim()}>
            <Icon name="search" />
            {t(searching ? "memory.searching" : "memory.searchButton")}
          </button>
        </form>
        <p className="memory-hint">{t("memory.searchHint")}</p>
        {searchError && <p className="page-error">{t("memory.searchError", { error: searchError })}</p>}
        {hits !== null && (
          <>
            <p className="page-note">
              {hits.length === 0
                ? t("memory.searchEmpty", { query: searchedQuery })
                : t("memory.searchCount", { count: hits.length, query: searchedQuery })}
            </p>
            {hits.length > 0 && (
              <ul className="page-list memory-hits">
                {hits.map((h, idx) => (
                  <li key={`${h.source}-${h.session_key ?? h.path ?? h.cursor ?? idx}-${h.position ?? h.start_line ?? idx}`}>
                    <div className="skill-head">
                      <span className="badge">{hitBadge(h, t)}</span>
                      <strong className="memory-hit-title">{hitHeading(h)}</strong>
                      {h.timestamp && (
                        <span className="memory-meta">{new Date(h.timestamp).toLocaleString()}</span>
                      )}
                    </div>
                    {h.before &&
                      h.before.map((cm) => (
                        <p key={`b-${cm.position}`} className="memory-context">
                          <span>{t("memory.contextBefore", { role: cm.role })}:</span> {cm.content}
                        </p>
                      ))}
                    <pre className="memory-snippet">{h.snippet}</pre>
                    {h.after &&
                      h.after.map((cm) => (
                        <p key={`a-${cm.position}`} className="memory-context">
                          <span>{t("memory.contextAfter", { role: cm.role })}:</span> {cm.content}
                        </p>
                      ))}
                  </li>
                ))}
              </ul>
            )}
          </>
        )}
      </div>

      {loadError && <p className="page-error">{t("memory.loadError", { error: loadError })}</p>}
      {!loadError && overview === null && <p className="page-empty">{t("common.loading")}</p>}

      {overview && (
        <>
          <h3>{t("memory.filesTitle")}</h3>
          <div className="cron-form">
            <div className="memory-tabs" role="tablist" aria-label={t("memory.filesTitle")}>
              {overview.files.map((f) => {
                const isActive = currentFile?.name === f.name;
                const isDirty = fileDirty(f, drafts[f.name] ?? f.content);
                return (
                  <button
                    key={f.name}
                    type="button"
                    role="tab"
                    aria-selected={isActive}
                    className={"memory-tab" + (isActive ? " active" : "")}
                    onClick={() => {
                      setActiveFile(f.name);
                      setSaveNote(null);
                    }}
                  >
                    <span>{f.name}</span>
                    {isDirty && <span className="badge">{t("memory.unsaved")}</span>}
                  </button>
                );
              })}
            </div>
            {currentFile && (
              <>
                <div className="memory-file-meta">
                  <code>{currentFile.path}</code>
                  {currentFile.updated_at && (
                    <span className="memory-meta">{new Date(currentFile.updated_at).toLocaleString()}</span>
                  )}
                </div>
                {!currentFile.exists && (
                  <p className="memory-hint">
                    <Fill text={t("memory.fileMissing")} vars={{ path: <code>{currentFile.path}</code> }} />
                  </p>
                )}
                <textarea
                  className="memory-editor"
                  rows={12}
                  spellCheck={false}
                  value={currentDraft}
                  onChange={(ev) => {
                    const val = ev.target.value;
                    setDrafts((prev) => ({ ...prev, [currentFile.name]: val }));
                  }}
                />
                <div className="cron-form-actions">
                  <span className="memory-hint memory-files-help">{t("memory.filesHelp")}</span>
                  <button type="button" disabled={saving || !dirty} onClick={handleReset}>
                    {t("memory.resetFile")}
                  </button>
                  <button type="button" className="btn primary" disabled={saving || !dirty} onClick={() => void handleSave()}>
                    {saving ? t("memory.saving") : t("memory.saveFile", { name: currentFile.name })}
                  </button>
                </div>
                {saveNote && (
                  <p className={saveNote.kind === "err" ? "page-error" : "page-note"} role="status">
                    {saveNote.text}
                  </p>
                )}
              </>
            )}
          </div>

          <h3>{t("memory.archiveTitle")}</h3>
          <p className="page-note">
            {t("memory.stats", {
              total: overview.history_count,
              cursor: overview.dream_cursor,
              pending: overview.pending_entries,
            })}
          </p>

          <div className="memory-archive-grid">
            <div>
              <h4>{t("memory.recentHistory")}</h4>
              {overview.recent_history.length === 0 ? (
                <p className="page-empty">{t("memory.noHistory")}</p>
              ) : (
                <ul className="page-list">
                  {overview.recent_history.map((e) => (
                    <li key={e.cursor}>
                      <div className="skill-head">
                        <span className="badge">#{e.cursor}</span>
                        {e.session_key && <code>{e.session_key}</code>}
                        <span className="memory-meta">{e.timestamp}</span>
                      </div>
                      <pre className="memory-snippet">{e.content}</pre>
                    </li>
                  ))}
                </ul>
              )}
            </div>

            <div>
              <h4>{t("memory.recentCommits")}</h4>
              {overview.commits.length === 0 ? (
                <p className="page-empty">{t("memory.noCommits")}</p>
              ) : (
                <ul className="page-list">
                  {overview.commits.map((c) => (
                    <li key={c.hash}>
                      <div className="skill-head">
                        <code>{c.hash}</code>
                        <strong>{c.subject}</strong>
                        <span className="memory-meta">{new Date(c.timestamp).toLocaleString()}</span>
                      </div>
                    </li>
                  ))}
                </ul>
              )}
            </div>
          </div>
        </>
      )}
    </section>
  );
}
