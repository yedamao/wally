import { forwardRef, useCallback, useEffect, useImperativeHandle, useLayoutEffect, useRef, useState, type ChangeEvent, type ClipboardEvent, type FormEvent, type KeyboardEvent } from "react";
import { uploadFile, type Upload } from "./api";
import { fileExt, fileKindClass } from "./Attachments";
import { clipboardFiles } from "./clipboard";
import { Icon } from "./Icon";
import { useT } from "./i18n";
import { attachmentText, type MediaRef } from "./media";
import { formatQuotedUserMessage, quoteSnippet } from "./quote";
import { exactSlashCommand, matchSlashCommands, type SlashCommand } from "./slash";

export interface ComposerHandle {
  attachFiles: (files: File[]) => void;
}

interface Props {
  canSend: boolean; // connected and history loaded
  busy: boolean; // a reply is due, so Stop is shown
  onSend: (text: string, media?: MediaRef[]) => boolean;
  onStop: () => void;
  reply: string | null; // the quoted message, if replying
  onCancelReply: () => void;
  model?: string; // the default model, shown in the bar
}

// Composer is the message box: Enter sends, Shift+Enter starts a new line.
// Attach uploads files to the workspace's uploads/ directory; the message
// names them by workspace path, which the agent's file tools open.
// Replying quotes a message ahead of the text, as nanobot's webui does.
export const Composer = forwardRef<ComposerHandle, Props>(function Composer(
  { canSend, busy, onSend, onStop, reply, onCancelReply, model },
  ref,
) {
  const [text, setText] = useState("");
  const [attached, setAttached] = useState<Upload[]>([]);
  const [uploading, setUploading] = useState(0);
  const [uploadError, setUploadError] = useState("");
  const [slashIndex, setSlashIndex] = useState(0);
  const [slashDismissed, setSlashDismissed] = useState(false);
  const input = useRef<HTMLTextAreaElement>(null);
  const picker = useRef<HTMLInputElement>(null);
  const t = useT();

  const slashMatches = slashDismissed ? [] : matchSlashCommands(text);
  const activeSlashIndex = slashMatches.length > 0 ? Math.min(slashIndex, slashMatches.length - 1) : 0;

  // Grow with the text, up to the CSS max-height. (Setting style through
  // the DOM is allowed by the CSP; style attributes in markup are not.)
  useLayoutEffect(() => {
    const el = input.current;
    if (!el) return;
    el.style.height = "auto";
    el.style.height = el.scrollHeight + "px";
  }, [text]);

  useEffect(() => {
    input.current?.focus();
  }, [reply]);

  const sendText = (raw: string) => {
    const trimmed = raw.trim();
    if ((!trimmed && attached.length === 0) || !canSend || uploading > 0) return;
    const body = [trimmed, ...attached.map(attachmentText)].filter(Boolean).join("\n\n");
    const media = attached.map(({ url, name, kind }) => ({ url, name, kind }));
    if (onSend(formatQuotedUserMessage(body, reply), media)) {
      setText("");
      setAttached([]);
      setUploadError("");
      setSlashDismissed(false);
      setSlashIndex(0);
      onCancelReply();
    }
  };

  const send = () => sendText(text);

  const pickSlash = (cmd: SlashCommand) => {
    if (canSend && attached.length === 0 && uploading === 0) {
      sendText(cmd.name);
    } else {
      setText(cmd.name);
      setSlashDismissed(true);
    }
    input.current?.focus();
  };

  const onSubmit = (ev: FormEvent) => {
    ev.preventDefault();
    send();
  };

  const onKeyDown = (ev: KeyboardEvent<HTMLTextAreaElement>) => {
    if (slashMatches.length > 0) {
      if (ev.key === "ArrowDown") {
        ev.preventDefault();
        setSlashIndex((i) => (i + 1) % slashMatches.length);
        return;
      }
      if (ev.key === "ArrowUp") {
        ev.preventDefault();
        setSlashIndex((i) => (i - 1 + slashMatches.length) % slashMatches.length);
        return;
      }
      if (ev.key === "Tab") {
        ev.preventDefault();
        setText(slashMatches[activeSlashIndex].name);
        setSlashDismissed(true);
        return;
      }
      if (ev.key === "Escape") {
        ev.preventDefault();
        setSlashDismissed(true);
        return;
      }
      if (ev.key === "Enter" && !ev.shiftKey && !ev.nativeEvent.isComposing) {
        ev.preventDefault();
        // A bare "/" matches every command and highlights /new. Running the
        // highlight would clear the session, so Enter runs a command only
        // when the text is already that command. Otherwise send what was typed.
        const exact = exactSlashCommand(text);
        if (exact) pickSlash(exact);
        else send();
        return;
      }
    }
    if (ev.key === "Escape" && reply !== null) {
      ev.preventDefault();
      onCancelReply();
      return;
    }
    if (ev.key === "Enter" && !ev.shiftKey && !ev.nativeEvent.isComposing) {
      ev.preventDefault();
      send();
    }
  };

  const attachFiles = useCallback((files: File[]) => {
    setUploadError("");
    for (const file of files) {
      setUploading((n) => n + 1);
      uploadFile(file)
        .then((up) => setAttached((list) => [...list, up]))
        .catch((err: Error) => setUploadError(file.name + ": " + err.message))
        .finally(() => setUploading((n) => n - 1));
    }
  }, []);

  useImperativeHandle(ref, () => ({ attachFiles }), [attachFiles]);

  const onPick = (ev: ChangeEvent<HTMLInputElement>) => {
    const files = Array.from(ev.target.files ?? []);
    ev.target.value = ""; // picking the same file again fires change
    attachFiles(files);
  };

  const onPaste = (ev: ClipboardEvent<HTMLTextAreaElement>) => {
    const files = clipboardFiles(ev.clipboardData);
    if (files.length === 0) return; // preserve the browser's normal text paste
    ev.preventDefault();
    attachFiles(files);
  };

  return (
    <div className="composer-wrap">
      {slashMatches.length > 0 && (
        <div className="slash-menu" role="listbox" aria-label={t("composer.commandsLabel")}>
          {slashMatches.map((cmd, idx) => (
            <button
              key={cmd.name}
              type="button"
              role="option"
              aria-selected={idx === activeSlashIndex}
              className={"slash-item" + (idx === activeSlashIndex ? " active" : "")}
              onMouseDown={(ev) => {
                ev.preventDefault();
                pickSlash(cmd);
              }}
            >
              <code>{cmd.name}</code>
              <span>{t(cmd.descKey)}</span>
            </button>
          ))}
        </div>
      )}
      <form id="composer" className="composer" autoComplete="off" onSubmit={onSubmit}>
        {reply !== null && (
          <div className="reply-preview" aria-label={t("composer.replyingTo")}>
            <Icon name="reply" className="lead" />
            <div className="txt">
              <b>{t("composer.replyingTo")}</b>
              <span className="reply-snippet">{quoteSnippet(reply)}</span>
            </div>
            <button
              type="button"
              className="icon-btn"
              title={t("composer.cancelReply")}
              aria-label={t("composer.cancelReply")}
              onClick={onCancelReply}
            >
              <Icon name="x" />
            </button>
          </div>
        )}
        {(attached.length > 0 || uploading > 0 || uploadError) && (
          <div className="chips">
            {attached.map((a) => (
              <span key={a.path} className="attach">
                <span className={"file-ico " + fileKindClass(a.name, a.kind)}>{fileExt(a.name)}</span>
                <span className="attach-name">
                  <b>{a.name}</b>
                </span>
                <button
                  type="button"
                  className="icon-btn x"
                  title={t("composer.remove", { name: a.name })}
                  aria-label={t("composer.remove", { name: a.name })}
                  onClick={() => setAttached((list) => list.filter((x) => x.path !== a.path))}
                >
                  <Icon name="x" />
                </button>
              </span>
            ))}
            {uploading > 0 && <span className="uploading">{t("composer.uploading")}</span>}
            {uploadError && <span className="upload-error">{uploadError}</span>}
          </div>
        )}
        <input ref={picker} type="file" multiple hidden onChange={onPick} />
        <textarea
          id="input"
          ref={input}
          rows={1}
          placeholder={t("composer.placeholder")}
          aria-label={t("composer.message")}
          value={text}
          onChange={(ev) => {
            setText(ev.target.value);
            setSlashDismissed(false);
            setSlashIndex(0);
          }}
          onKeyDown={onKeyDown}
          onPaste={onPaste}
        />
        <div className="composer-bar">
          <button
            id="attach"
            type="button"
            className="icon-btn"
            title={t("composer.attachTitle")}
            aria-label={t("composer.attach")}
            disabled={!canSend}
            onClick={() => picker.current?.click()}
          >
            <Icon name="paperclip" />
          </button>
          {model && (
            <a className="model-pick" href="#/models" title={t("composer.modelTitle")}>
              <Icon name="sparkle" />
              <span>{model}</span>
            </a>
          )}
          <div className="spacer" />
          <span className="composer-hint">{t("composer.hint")}</span>
          {busy && (
            <button id="stop" type="button" className="send stop" title={t("composer.stopTitle")} aria-label={t("composer.stop")} disabled={!canSend} onClick={onStop}>
              <Icon name="stop" />
            </button>
          )}
          <button id="send" type="submit" className="send" title={t("composer.send")} aria-label={t("composer.send")} disabled={!canSend || uploading > 0}>
            <Icon name="arrow-up" />
          </button>
        </div>
      </form>
    </div>
  );
});
