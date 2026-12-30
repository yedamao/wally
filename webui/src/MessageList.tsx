import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { Attachments } from "./Attachments";
import { Icon } from "./Icon";
import { Markdown } from "./Markdown";
import { parseUserAttachments } from "./media";
import { parseQuotedUserMessage } from "./quote";
import type { Message, ToolStep, Transcript } from "./transcript";
import type { ConnState } from "./useChat";
import { useT } from "./i18n";

// Thinking shows a turn's streamed model thinking as plain text in a
// panel that is open while it streams and collapses when it ends; the
// reader can still open it again.
function Thinking({ message }: { message: Message }) {
  const t = useT();
  const live = !!message.streaming;
  return (
    <details className={"thinking" + (live ? " streaming" : "")} open={live}>
      <summary>
        <Icon name="sparkle" />
        {live ? t("messages.thinking") : t("messages.thought")}
      </summary>
      <div className="thinking-text">{message.content}</div>
    </details>
  );
}

function formatToolDuration(ms?: number): string {
  if (ms === undefined || ms <= 0) return "";
  if (ms < 1000) return `${ms}ms`;
  return `${(ms / 1000).toFixed(ms < 10000 ? 1 : 0)}s`;
}

// ToolTrace shows a turn's structured tool calls in a collapsible panel
// that opens while tools are actively running and collapses once finished.
function ToolTrace({ message }: { message: Message }) {
  const t = useT();
  const steps: ToolStep[] = message.tools ?? [];
  const live = !!message.streaming;
  const [open, setOpen] = useState(live);
  useEffect(() => {
    setOpen(live);
  }, [live]);

  if (steps.length === 0) return null;
  const running = steps.filter((s) => s.status === "running");
  const failed = steps.filter((s) => s.status === "error").length;
  const totalMs = steps.reduce((sum, s) => sum + (s.durationMs ?? 0), 0);
  const totalDur = formatToolDuration(totalMs);

  let label: string;
  if (live && running.length > 0) {
    label = t("messages.toolRunning", { hint: running[running.length - 1].hint });
  } else if (failed > 0) {
    label =
      failed === 1
        ? t("messages.toolsFailedOne")
        : t("messages.toolsFailedMany", { count: failed });
  } else {
    label =
      steps.length === 1
        ? t("messages.toolsUsedOne")
        : t("messages.toolsUsedMany", { count: steps.length });
  }

  return (
    <details
      className={"tool-panel" + (live ? " streaming" : "") + (failed > 0 ? " has-error" : "")}
      open={open}
      onToggle={(ev) => setOpen(ev.currentTarget.open)}
    >
      <summary>
        {live ? (
          <span className="spinner" aria-hidden="true" />
        ) : (
          <Icon name={failed > 0 ? "alert" : "check"} className="tool-summary-ico" />
        )}
        <span className="tool-summary-label">{label}</span>
        {!live && totalDur && <span className="tool-summary-dur">{totalDur}</span>}
        <Icon name="chevron" className="tool-chevron" />
      </summary>
      <ul className="tool-list">
        {steps.map((s, idx) => {
          const dur = formatToolDuration(s.durationMs);
          return (
            <li key={s.id || `${s.name}-${idx}`} className={"tool-step " + s.status}>
              <div className="tool-step-row">
                <span className="tool-step-ico" aria-hidden="true">
                  {s.status === "running" ? (
                    <span className="spinner" />
                  ) : (
                    <Icon name={s.status === "error" ? "alert" : "check"} />
                  )}
                </span>
                <code className="tool-step-hint">{s.hint}</code>
                {dur && <span className="tool-step-dur">{dur}</span>}
              </div>
              {s.error && <div className="tool-step-err">{s.error}</div>}
            </li>
          );
        })}
      </ul>
    </details>
  );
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
          {messages.map((m) =>
            m.kind === "thinking" ? (
              <div key={m.id} className="msg assistant thinking-row">
                <div className="body">
                  <Thinking message={m} />
                </div>
              </div>
            ) : m.kind === "tools" ? (
              <div key={m.id} className="msg assistant thinking-row">
                <div className="body">
                  <ToolTrace message={m} />
                </div>
              </div>
            ) : (
              <Bubble key={m.id} message={m} onReply={onReply} />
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
