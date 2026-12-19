import { Fragment, useCallback, useEffect, useState, type FormEvent, type RefObject } from "react";
import { deleteChat, listChats, renameChat, type ChatEntry } from "./api";
import { avatarColor, avatarLetter } from "./avatar";
import { Icon } from "./Icon";
import { useLocale, useT } from "./i18n";

// useChats holds the last list from GET /ui/chats. A failed fetch keeps
// the last list. Other tabs may change it, so it is refetched when the
// tab becomes visible.
export function useChats() {
  const [chats, setChats] = useState<ChatEntry[]>([]);
  const reload = useCallback(async () => {
    try {
      setChats(await listChats());
    } catch {
      // keep the last list
    }
  }, []);
  useEffect(() => {
    const onVisible = () => {
      if (document.visibilityState === "visible") reload();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, [reload]);
  return { chats, setChats, reload };
}

// when formats a time as a clock time today, a weekday this week, or a
// short date otherwise.
function when(iso: string, locale: string): string {
  const d = new Date(iso);
  if (isNaN(d.getTime())) return "";
  const now = new Date();
  if (d.toDateString() === now.toDateString()) {
    return d.toLocaleTimeString(locale, { hour: "2-digit", minute: "2-digit" });
  }
  if (now.getTime() - d.getTime() < 6 * 86400e3) return d.toLocaleDateString(locale, { weekday: "short" });
  return d.toLocaleDateString(locale, { month: "short", day: "numeric", year: "numeric" });
}

type Group = "today" | "week" | "older";

// groupOf files a chat under Today, Previous 7 days or Older by its last
// update; a chat with nothing stored yet is today's.
function groupOf(iso: string | undefined): Group {
  if (!iso) return "today";
  const d = new Date(iso);
  if (isNaN(d.getTime())) return "older";
  const now = new Date();
  if (d.toDateString() === now.toDateString()) return "today";
  return now.getTime() - d.getTime() < 7 * 86400e3 ? "week" : "older";
}

const groupLabels = { today: "chats.today", week: "chats.week", older: "chats.older" } as const;

interface Props {
  chats: ChatEntry[];
  active: string | null;
  replyRunning: boolean; // the current chat's reply is still running
  searchRef?: RefObject<HTMLInputElement | null>;
  onSelect: (id: string | null) => void;
  onNew: () => void;
  onChanged: () => void; // refetch the list
  onDeleted: (id: string) => void;
}

// ChatList is the sidebar's list. A chat with nothing stored yet is shown
// as "New chat" on top; only stored chats can be renamed or deleted. The
// search box filters by title and preview.
export function ChatList({ chats, active, replyRunning, searchRef, onSelect, onNew, onChanged, onDeleted }: Props) {
  const t = useT();
  const { locale } = useLocale();
  const [query, setQuery] = useState("");
  const [editingId, setEditingId] = useState<string | null>(null);
  const [editTitle, setEditTitle] = useState("");
  const [confirmDeleteId, setConfirmDeleteId] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const all: ChatEntry[] = chats.some((c) => c.chat_id === active)
    ? chats
    : [{ chat_id: active ?? "", title: t("chats.newChat") }, ...chats];
  const q = query.trim().toLocaleLowerCase();
  const rows = q ? all.filter((c) => ((c.title ?? "") + "\n" + (c.preview ?? "")).toLocaleLowerCase().includes(q)) : all;

  // busy reports, and tells the user, when id is the current chat and its
  // reply is still running: renaming or deleting it then would race the
  // turn's save.
  const busy = (id: string) => {
    if (id !== active || !replyRunning) return false;
    setError(t("chats.busy"));
    return true;
  };

  const startRename = (c: ChatEntry) => {
    if (busy(c.chat_id)) return;
    setError("");
    setConfirmDeleteId(null);
    setEditingId(c.chat_id);
    setEditTitle(c.title ?? "");
  };

  const submitRename = async (ev: FormEvent, c: ChatEntry) => {
    ev.preventDefault();
    if (saving || busy(c.chat_id)) return;
    setSaving(true);
    setError("");
    try {
      await renameChat(c.chat_id, editTitle);
      setEditingId(null);
      onChanged();
    } catch (err) {
      setError(t("chats.renameFailed", { message: (err as Error).message }));
    } finally {
      setSaving(false);
    }
  };

  const startDelete = (c: ChatEntry) => {
    if (busy(c.chat_id)) return;
    setError("");
    setEditingId(null);
    setConfirmDeleteId(c.chat_id);
  };

  const confirmRemove = async (c: ChatEntry) => {
    if (saving || busy(c.chat_id)) return;
    setSaving(true);
    setError("");
    try {
      await deleteChat(c.chat_id);
      setConfirmDeleteId(null);
      onDeleted(c.chat_id);
    } catch (err) {
      setError(t("chats.deleteFailed", { message: (err as Error).message }));
    } finally {
      setSaving(false);
    }
  };

  let lastGroup: Group | null = null;
  return (
    <>
      <button id="new-chat" type="button" className="new-chat" title={t("chats.newChatTitle")} onClick={onNew}>
        <Icon name="compose" />
        <span>{t("chats.newChat")}</span>
      </button>
      <label className="search">
        <Icon name="search" />
        <input
          ref={searchRef}
          type="search"
          placeholder={t("chats.search")}
          aria-label={t("chats.search")}
          value={query}
          onChange={(e) => setQuery(e.target.value)}
        />
      </label>
      {error && (
        <div className="chat-list-error" role="alert">
          <span>{error}</span>
          <button
            type="button"
            className="icon-btn"
            aria-label={t("chats.dismissError")}
            onClick={() => setError("")}
          >
            <Icon name="x" />
          </button>
        </div>
      )}
      <ul id="chats" className="chat-list">
        {rows.length === 0 && <li className="list-empty">{t("chats.noMatch")}</li>}
        {rows.map((c) => {
          const group = groupOf(c.updated_at);
          const label = group !== lastGroup ? <li className="list-label">{t(groupLabels[group])}</li> : null;
          lastGroup = group;
          const isEditing = editingId === c.chat_id;
          const isConfirming = confirmDeleteId === c.chat_id;
          return (
            <Fragment key={c.chat_id}>
              {label}
              <li className={"chat-row" + (isConfirming ? " confirming" : "")}>
                {isEditing ? (
                  <form className="chat-rename-form" onSubmit={(ev) => void submitRename(ev, c)}>
                    <input
                      className="input"
                      type="text"
                      autoFocus
                      disabled={saving}
                      placeholder={t("chats.renamePlaceholder")}
                      aria-label={t("chats.rename")}
                      value={editTitle}
                      onChange={(e) => setEditTitle(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === "Escape") {
                          e.preventDefault();
                          setEditingId(null);
                        }
                      }}
                    />
                    <button type="submit" className="icon-btn" disabled={saving} title={t("common.save")} aria-label={t("common.save")}>
                      <Icon name="check" />
                    </button>
                    <button
                      type="button"
                      className="icon-btn"
                      disabled={saving}
                      title={t("common.cancel")}
                      aria-label={t("common.cancel")}
                      onClick={() => setEditingId(null)}
                    >
                      <Icon name="x" />
                    </button>
                  </form>
                ) : (
                  <>
                    <button
                      type="button"
                      className={"chat-item" + (c.chat_id === active ? " active" : "")}
                      aria-current={c.chat_id === active ? "true" : undefined}
                      title={c.preview ?? ""}
                      onClick={() => {
                        setConfirmDeleteId(null);
                        onSelect(c.chat_id || null);
                      }}
                    >
                      {c.updated_at ? (
                        <span className="avatar" aria-hidden="true" style={{ background: avatarColor(c.chat_id) }}>
                          {avatarLetter(c.title || c.preview)}
                        </span>
                      ) : (
                        <span className="avatar avatar-new" aria-hidden="true">
                          <img src={`${import.meta.env.BASE_URL}favicon.svg`} alt="" />
                        </span>
                      )}
                      <span className="meta">
                        <span className="title">{c.title || c.preview || t("chats.untitled")}</span>
                        {c.preview && <span className="sub">{c.preview}</span>}
                      </span>
                      {c.updated_at && <span className="when">{when(c.updated_at, locale)}</span>}
                    </button>
                    {c.updated_at && (
                      <span className={"chat-actions" + (isConfirming ? " visible" : "")}>
                        {isConfirming ? (
                          <>
                            <span className="chat-confirm-label">{t("chats.confirmDelete")}</span>
                            <button
                              type="button"
                              className="icon-btn danger"
                              disabled={saving}
                              title={t("chats.delete")}
                              aria-label={t("chats.delete")}
                              onClick={() => void confirmRemove(c)}
                            >
                              <Icon name="check" />
                            </button>
                            <button
                              type="button"
                              className="icon-btn"
                              disabled={saving}
                              title={t("common.cancel")}
                              aria-label={t("common.cancel")}
                              onClick={() => setConfirmDeleteId(null)}
                            >
                              <Icon name="x" />
                            </button>
                          </>
                        ) : (
                          <>
                            <button type="button" className="icon-btn" title={t("chats.rename")} aria-label={t("chats.rename")} onClick={() => startRename(c)}>
                              <Icon name="pencil" />
                            </button>
                            <button type="button" className="icon-btn" title={t("chats.delete")} aria-label={t("chats.delete")} onClick={() => startDelete(c)}>
                              <Icon name="trash" />
                            </button>
                          </>
                        )}
                      </span>
                    )}
                  </>
                )}
              </li>
            </Fragment>
          );
        })}
      </ul>
    </>
  );
}
