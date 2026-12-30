import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { Attachments } from "./Attachments";
import { Icon, type IconName } from "./Icon";
import { Markdown } from "./Markdown";
import { parseUserAttachments } from "./media";
import { parseQuotedUserMessage } from "./quote";
import type { Message, ToolStep, Transcript } from "./transcript";
import type { ConnState } from "./useChat";
import { useT } from "./i18n";

function formatToolDuration(ms?: number): string {
  if (ms === undefined || ms <= 0) return "";
  if (ms < 1000) return `${ms}ms`;
  return `${(ms / 1000).toFixed(ms < 10000 ? 1 : 0)}s`;
}

function toolIconName(name: string): IconName {
  if (name === "exec") return "terminal";
  if (name === "read_file" || name === "write_file" || name === "edit_file" || name === "list_dir") return "file";
  if (name === "search_files" || name === "find_files" || name === "web_search" || name === "memory_recall") return "search";
  if (name === "web_fetch" || name === "browser") return "link";
  if (name.startsWith("mcp_")) return "plug";
  return "sparkle";
}

function thinkingSummary(text: string): string {
  const first = text
    .split("\n")
    .map((l) => l.trim())
    .find(Boolean);
  return first ?? "";
}

function ActivityCodeBlock({ lang, code, error }: { lang: string; code: string; error?: boolean }) {
  const t = useT();
  const [copied, setCopied] = useState(false);
  const copy = () => {
    navigator.clipboard?.writeText(code).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    });
  };
  return (
    <div className={"activity-code" + (error ? " is-error" : "")}>
      <div className="activity-code-head">
        <span>{lang}</span>
        <button type="button" className="activity-copy" onClick={copy}>
          <Icon name={copied ? "check" : "copy"} />
          <span>{t(copied ? "messages.copied" : "messages.copy")}</span>
        </button>
      </div>
      <pre>
        <code>{code}</code>
      </pre>
    </div>
  );
}

function ToolActivityStep({ step }: { step: ToolStep }) {
  const t = useT();
  const [open, setOpen] = useState(step.status === "error");
  const isExec = step.name === "exec";
  const displayTitle = isExec && step.input ? step.input : step.hint;
  const hasDetails = Boolean(step.input || step.output || step.error);
  const dur = formatToolDuration(step.durationMs);

  return (
    <li className={"activity-step " + step.status + (open ? " open" : "")}>
      <span className="activity-rail" aria-hidden="true">
        <span className="activity-node">
          {step.status === "running" ? (
            <span className="spinner" />
          ) : (
            <Icon name={step.status === "error" ? "alert" : toolIconName(step.name)} />
          )}
        </span>
      </span>
      <div className="activity-body">
        <button
          type="button"
          className="activity-head"
          disabled={!hasDetails}
          aria-expanded={hasDetails ? open : undefined}
          onClick={() => hasDetails && setOpen((o) => !o)}
        >
          <span className="activity-title">{displayTitle}</span>
          <span className="activity-meta">
            {dur && <span className="activity-dur">{dur}</span>}
            {hasDetails && <Icon name="chevron" className="activity-caret" />}
          </span>
        </button>
        {open && hasDetails && (
          <div className="activity-detail">
            {step.input && (
              <ActivityCodeBlock
                lang={isExec ? "sh" : t("messages.toolArgs")}
                code={isExec ? `$ ${step.input}` : step.input}
              />
            )}
            {step.output && (
              <ActivityCodeBlock
                lang={t("messages.toolOutput")}
                code={step.output}
                error={step.status === "error"}
              />
            )}
            {!step.output && step.error && (
              <ActivityCodeBlock lang={t("messages.toolOutput")} code={step.error} error />
            )}
          </div>
        )}
      </div>
    </li>
  );
}

function ThinkingActivityStep({ message }: { message: Message }) {
  const t = useT();
  const live = !!message.streaming;
  const [open, setOpen] = useState(live);
  useEffect(() => {
    setOpen(live);
  }, [live]);

  const summary = thinkingSummary(message.content) || t(live ? "messages.thinking" : "messages.thought");

  return (
    <li className={"activity-step thinking-step" + (live ? " running" : " done") + (open ? " open" : "")}>
      <span className="activity-rail" aria-hidden="true">
        <span className="activity-node">
          <span className={"activity-dot" + (live ? " pulsing" : "")} />
        </span>
      </span>
      <div className="activity-body">
        <button type="button" className="activity-head" aria-expanded={open} onClick={() => setOpen((o) => !o)}>
          <span className="activity-title">{summary}</span>
          <span className="activity-meta">
            <Icon name="chevron" className="activity-caret" />
          </span>
        </button>
        {open && <div className={"activity-thought" + (live ? " streaming" : "")}>{message.content}</div>}
      </div>
    </li>
  );
}

// TurnActivity renders a turn's thinking + tool calls as a unified,
// Antigravity-style vertical timeline where each step can expand its
// command/arguments and output preview.
function TurnActivity({ items }: { items: Message[] }) {
  const t = useT();
  const live = items.some((m) => m.streaming);
  const [open, setOpen] = useState(live);
  useEffect(() => {
    setOpen(live);
  }, [live]);

  const toolSteps = items.flatMap((m) => (m.kind === "tools" ? m.tools ?? [] : []));
  const runningTools = toolSteps.filter((s) => s.status === "running");
  const failed = toolSteps.filter((s) => s.status === "error").length;
  const totalMs = toolSteps.reduce((sum, s) => sum + (s.durationMs ?? 0), 0);
  const totalDur = formatToolDuration(totalMs);

  let label: string;
  if (live && runningTools.length > 0) {
    label = t("messages.toolRunning", { hint: runningTools[runningTools.length - 1].hint });
  } else if (live) {
    label = t("messages.thinking");
  } else if (failed > 0) {
    label = failed === 1 ? t("messages.toolsFailedOne") : t("messages.toolsFailedMany", { count: failed });
  } else if (toolSteps.length > 0) {
    label =
      toolSteps.length === 1
        ? t("messages.toolsUsedOne")
        : t("messages.toolsUsedMany", { count: toolSteps.length });
  } else {
    label = t("messages.thought");
  }

  return (
    <details
      className={"activity-panel" + (live ? " streaming" : "") + (failed > 0 ? " has-error" : "")}
      open={open}
      onToggle={(ev) => setOpen(ev.currentTarget.open)}
    >
      <summary>
        {live ? (
          <span className="spinner" aria-hidden="true" />
        ) : (
          <Icon name={failed > 0 ? "alert" : toolSteps.length > 0 ? "terminal" : "sparkle"} className="activity-summary-ico" />
        )}
        <span className="activity-summary-label">{label}</span>
        {!live && totalDur && <span className="activity-summary-dur">{totalDur}</span>}
        <Icon name="chevron" className="tool-chevron" />
      </summary>
      <ol className="activity-timeline">
        {items.map((m) =>
          m.kind === "thinking" ? (
            <ThinkingActivityStep key={`t-${m.id}`} message={m} />
          ) : (
            (m.tools ?? []).map((step, idx) => <ToolActivityStep key={step.id || `${m.id}-${idx}`} step={step} />)
          ),
        )}
      </ol>
    </details>
  );
}

type RenderEntry =
  | { kind: "activity"; key: string; items: Message[] }
  | { kind: "bubble"; key: number; message: Message };

function groupMessages(messages: Message[]): RenderEntry[] {
  const out: RenderEntry[] = [];
  for (const m of messages) {
    if (m.kind === "thinking" || m.kind === "tools") {
      const prev = out[out.length - 1];
      if (prev && prev.kind === "activity") {
        prev.items.push(m);
      } else {
        out.push({ kind: "activity", key: `act-${m.id}`, items: [m] });
      }
    } else {
      out.push({ kind: "bubble", key: m.id, message: m });
    }
  }
  return out;
}

// MessageActions are a message's hover actions: reply quoting it, copy.
function MessageActions({ content, onReply }: { content: string; onReply: (text: string) => void }) {
  const t = useT();
  const [copied, setCopied] = useState(false);
  const copy = () => {
    navigator.clipboard?.writeText(content).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    });
  };
  return (
    <div className="msg-actions">
      <button type="button" className="icon-btn msg-reply" title={t("messages.replyTitle")} aria-label={t("messages.reply")} onClick={() => onReply(content)}>
        <Icon name="reply" />
      </button>
      <button type="button" className="icon-btn" title={t(copied ? "messages.copied" : "messages.copy")} aria-label={t("messages.copy")} onClick={copy}>
        <Icon name={copied ? "check" : "copy"} />
      </button>
    </div>
  );
}

const botMark = `${import.meta.env.BASE_URL}favicon.svg`;

// Bubble shows a message: an assistant reply as a full-width document,
// a user message as a compact bubble on the right with its reply quote
// on top. Reply/copy actions sit at the bottom-right of the message.
function Bubble({ message: m, onReply }: { message: Message; onReply: (text: string) => void }) {
  const t = useT();
  const { quotedContext, content } = m.kind === "user" ? parseQuotedUserMessage(m.content) : { quotedContext: null, content: m.content };
  const canReply = !m.streaming && (m.kind === "user" || m.kind === "assistant") && content.trim() !== "";
  const actions = canReply && <MessageActions content={content} onReply={onReply} />;
  if (m.kind === "user") {
    const { text: visibleText, media } = parseUserAttachments(content, m.media ?? []);
    const mediaOnly = !quotedContext && !visibleText && media.length > 0;
    return (
      <div className="msg user">
        <div className="user-col">
          <div className={"bubble" + (mediaOnly ? " media-only" : "")}>
            {quotedContext && (
              <blockquote className="quote">
                <span>{quotedContext}</span>
              </blockquote>
            )}
            {visibleText && <div className="user-text">{visibleText}</div>}
            <Attachments media={media} />
          </div>
        </div>
        {actions}
      </div>
    );
  }
  if (m.kind === "error") {
    return (
      <div className="msg error" role="alert">
        <Icon name="alert" />
        <div className="body">{content}</div>
      </div>
    );
  }
  return (
    <div className={"msg assistant" + (m.streaming ? " streaming" : "")}>
      <div className="body">
        <div className="who-line">
          <b>{t("messages.bot")}</b>
        </div>
        <div className="prose">
          <Markdown text={content} />
        </div>
        <Attachments media={m.media ?? []} />
      </div>
      {actions}
    </div>
  );
}

// MessageList shows the chat's messages, the turn's thinking panel, the
// live streaming reply and, while a reply is due, the pending row with
// the turn's progress.
export function MessageList({
  transcript,
  conn,
  chatId,
  onReply,
}: {
  transcript: Transcript;
  conn: ConnState;
  chatId?: string | null;
  onReply: (text: string) => void;
}) {
  const t = useT();
  const ref = useRef<HTMLElement>(null);
  const stickyRef = useRef(true);
  const lastUserIdRef = useRef<number>(0);
  const [showJump, setShowJump] = useState(false);
  const { messages, waiting, progress, pendingHidden } = transcript;

  // Switching chats resets to sticky bottom.
  useLayoutEffect(() => {
    stickyRef.current = true;
    setShowJump(false);
    lastUserIdRef.current = 0;
  }, [chatId]);

  // Keep the newest text in view only while the reader is near the bottom
  // (or just sent a new message), so scrolling up during streaming works.
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const last = messages[messages.length - 1];
    if (last?.kind === "user" && last.id !== lastUserIdRef.current) {
      lastUserIdRef.current = last.id;
      stickyRef.current = true;
      setShowJump(false);
    }
    if (stickyRef.current) {
      el.scrollTop = el.scrollHeight;
    }
  }, [transcript, messages, chatId]);

  const onScroll = () => {
    const el = ref.current;
    if (!el) return;
    const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight <= 80;
    stickyRef.current = atBottom;
    setShowJump(!atBottom);
  };

  const jumpToBottom = () => {
    const el = ref.current;
    stickyRef.current = true;
    setShowJump(false);
    if (el) el.scrollTo({ top: el.scrollHeight, behavior: "smooth" });
  };

  const empty = messages.length === 0 && waiting === 0;
  return (
    <div className="thread-wrap">
      <section id="messages" className="thread" ref={ref} onScroll={onScroll} aria-live="polite">
        <div className="thread-inner">
          {empty && conn !== "closed" && (
            <div className="empty">
              <img src={botMark} alt="" />
              <p>{conn === "open" ? t("messages.empty") : t("messages.loading")}</p>
            </div>
          )}
          {groupMessages(messages).map((entry) =>
            entry.kind === "activity" ? (
              <div key={entry.key} className="msg assistant thinking-row">
                <div className="body">
                  <TurnActivity items={entry.items} />
                </div>
              </div>
            ) : (
              <Bubble key={entry.key} message={entry.message} onReply={onReply} />
            ),
          )}
          {waiting > 0 && !pendingHidden && (
            <div className="msg assistant pending">
              <div className="body">
                <div className="who-line">
                  <b>{t("messages.bot")}</b>
                </div>
                {progress === null ? (
                  <span className="typing" aria-label={t("messages.pending")} title={t("messages.pending")}>
                    <i />
                    <i />
                    <i />
                  </span>
                ) : (
                  <div className="tool-trace">
                    <span className="spinner" aria-hidden="true" />
                    {t("messages.working")} <code>{progress}</code>
                  </div>
                )}
              </div>
            </div>
          )}
        </div>
      </section>
      {showJump && messages.length > 0 && (
        <button type="button" className="jump-bottom" onClick={jumpToBottom} aria-label={t("messages.jumpToBottom")}>
          <Icon name="chevron" />
          <span>{t("messages.jumpToBottom")}</span>
        </button>
      )}
    </div>
  );
}
