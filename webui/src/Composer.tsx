import { forwardRef, useCallback, useEffect, useImperativeHandle, useLayoutEffect, useMemo, useRef, useState, type ChangeEvent, type ClipboardEvent, type FormEvent, type KeyboardEvent } from "react";
import { getProviderModels, uploadFile, type FallbackModel, type Upload } from "./api";
import { fileExt, fileKindClass } from "./Attachments";
import { clipboardFiles } from "./clipboard";
import { Icon } from "./Icon";
import { useT } from "./i18n";
import { attachmentText, type MediaRef } from "./media";
import { composerModelOptions, type ComposerModelOption } from "./models";
import type { ContextUsage, ModelSelection } from "./protocol";
import { formatQuotedUserMessage, quoteSnippet } from "./quote";
import { exactSlashCommand, matchSlashCommands, type SlashItem, type SlashSkill } from "./slash";
import { contextPercent, contextTone, formatTokens } from "./usage";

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
  provider?: string; // the default provider
  fallbackModels?: FallbackModel[];
  selectedModel?: ModelSelection | null; // per-chat override, or null for default
  onSelectModel?: (next: ModelSelection | null) => void;
  contextUsage?: ContextUsage | null;
  skills?: readonly SlashSkill[];
}

// Composer is the message box: Enter sends, Shift+Enter starts a new line.
// Attach uploads files to the workspace's uploads/ directory; the message
// names them by workspace path, which the agent's file tools open.
// Replying quotes a message ahead of the text, as nanobot's webui does.
export const Composer = forwardRef<ComposerHandle, Props>(function Composer(
  { canSend, busy, onSend, onStop, reply, onCancelReply, model, provider, fallbackModels, selectedModel, onSelectModel, contextUsage, skills },
  ref,
) {
  const [text, setText] = useState("");
  const [attached, setAttached] = useState<Upload[]>([]);
  const [uploading, setUploading] = useState(0);
  const [uploadError, setUploadError] = useState("");
  const [slashIndex, setSlashIndex] = useState(0);
  const [slashDismissed, setSlashDismissed] = useState(false);
  const [modelOpen, setModelOpen] = useState(false);
  const [modelFilter, setModelFilter] = useState("");
  const [catalog, setCatalog] = useState<{ id: string; label?: string }[]>([]);
  const catalogLoadedFor = useRef<string | null>(null);
  const modelWrapRef = useRef<HTMLDivElement>(null);
  const modelFilterRef = useRef<HTMLInputElement>(null);
  const input = useRef<HTMLTextAreaElement>(null);
  const picker = useRef<HTMLInputElement>(null);
  const t = useT();

  const modelOptions = useMemo(
    () => composerModelOptions({ model: model ?? "", provider, fallbacks: fallbackModels }, catalog),
    [model, provider, fallbackModels, catalog],
  );
  const filteredModels = useMemo(() => {
    const q = modelFilter.trim().toLowerCase();
    if (!q) return modelOptions;
    return modelOptions.filter(
      (o) =>
        o.model.toLowerCase().includes(q) ||
        o.provider.toLowerCase().includes(q) ||
        (o.label ?? "").toLowerCase().includes(q),
    );
  }, [modelOptions, modelFilter]);

  useEffect(() => {
    if (!modelOpen) return;
    const prov = provider || "auto";
    if (catalogLoadedFor.current !== prov) {
      catalogLoadedFor.current = prov;
      getProviderModels(prov)
        .then((res) => setCatalog(res.models ?? []))
        .catch(() => {});
    }
    requestAnimationFrame(() => modelFilterRef.current?.focus());
    const onDown = (ev: MouseEvent) => {
      if (modelWrapRef.current && !modelWrapRef.current.contains(ev.target as Node)) setModelOpen(false);
    };
    const onKey = (ev: globalThis.KeyboardEvent) => {
      if (ev.key === "Escape") setModelOpen(false);
    };
    document.addEventListener("mousedown", onDown);
    document.addEventListener("keydown", onKey);
    return () => {
      document.removeEventListener("mousedown", onDown);
      document.removeEventListener("keydown", onKey);
    };
  }, [modelOpen, provider]);

  const chooseModel = (opt: ComposerModelOption) => {
    if (opt.group === "default") {
      onSelectModel?.(null);
    } else {
      onSelectModel?.({ model: opt.model, provider: opt.provider === "auto" ? undefined : opt.provider });
    }
    setModelOpen(false);
    setModelFilter("");
    input.current?.focus();
  };

  const activeModel = selectedModel?.model || model || "";
  const isOverridden = !!selectedModel?.model && selectedModel.model !== model;
  const ctxPct =
    contextUsage && contextUsage.context_window > 0 && contextUsage.context_tokens > 0
      ? contextPercent(contextUsage.context_tokens, contextUsage.context_window)
      : null;
  const ctxTone = ctxPct !== null ? contextTone(ctxPct) : "normal";
  const ctxTitle =
    ctxPct !== null && contextUsage
      ? t("composer.contextTooltip", {
          used: formatTokens(contextUsage.context_tokens),
          window: formatTokens(contextUsage.context_window),
          pct: ctxPct,
          input: formatTokens(contextUsage.input_tokens ?? 0),
          output: formatTokens(contextUsage.output_tokens ?? 0),
        })
      : "";

  const slashMatches = useMemo(
    () => (slashDismissed ? [] : matchSlashCommands(text, skills)),
    [slashDismissed, text, skills],
  );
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

  const pickSlash = (item: SlashItem) => {
    if (item.kind === "command" && canSend && attached.length === 0 && uploading === 0) {
      sendText(item.name);
    } else {
      setText(item.kind === "skill" ? item.name + " " : item.name);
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
        const picked = slashMatches[activeSlashIndex];
        setText(picked.kind === "skill" ? picked.name + " " : picked.name);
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
        if (exact) pickSlash({ kind: "command", ...exact });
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
          {slashMatches.map((item, idx) => (
            <button
              key={item.name}
              type="button"
              role="option"
              aria-selected={idx === activeSlashIndex}
              className={"slash-item" + (idx === activeSlashIndex ? " active" : "")}
              onMouseDown={(ev) => {
                ev.preventDefault();
                pickSlash(item);
              }}
            >
              <code>{item.name}</code>
              <span className="slash-desc">{item.kind === "command" ? t(item.descKey) : item.description}</span>
              {item.kind === "skill" && <span className="slash-badge">{t("composer.skillBadge")}</span>}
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
          {activeModel && (
            <div className="model-wrap" ref={modelWrapRef}>
              <button
                type="button"
                className={"model-pick" + (isOverridden ? " overridden" : "")}
                title={t("composer.modelSwitchTitle")}
                aria-haspopup="listbox"
                aria-expanded={modelOpen}
                onClick={() => setModelOpen((o) => !o)}
              >
                <Icon name="sparkle" />
                <span>{activeModel}</span>
                <Icon name="chevron" className="model-caret" />
              </button>
              {modelOpen && (
                <div className="model-menu" role="listbox" aria-label={t("composer.modelSwitchTitle")}>
                  {modelOptions.length > 6 && (
                    <div className="model-filter">
                      <Icon name="search" />
                      <input
                        ref={modelFilterRef}
                        type="search"
                        value={modelFilter}
                        placeholder={t("composer.modelFilter")}
                        onChange={(ev) => setModelFilter(ev.target.value)}
                      />
                    </div>
                  )}
                  <div className="model-list">
                    {filteredModels.map((opt) => {
                      const active =
                        opt.group === "default"
                          ? !selectedModel
                          : selectedModel?.model === opt.model &&
                            (!selectedModel.provider || selectedModel.provider === opt.provider);
                      return (
                        <button
                          key={`${opt.provider}:${opt.model}`}
                          type="button"
                          role="option"
                          aria-selected={active}
                          className={"model-opt" + (active ? " active" : "")}
                          onClick={() => chooseModel(opt)}
                        >
                          <span className="model-opt-main">
                            <code>{opt.model}</code>
                            {opt.provider && opt.provider !== "auto" && (
                              <small className="model-opt-prov">{opt.provider}</small>
                            )}
                          </span>
                          {opt.group === "default" && <span className="model-badge">{t("composer.modelDefault")}</span>}
                          {opt.group === "fallback" && <span className="model-badge">{t("composer.modelFallback")}</span>}
                          {active && <Icon name="check" className="model-check" />}
                        </button>
                      );
                    })}
                  </div>
                  <div className="model-foot">
                    <a href="#/models" onClick={() => setModelOpen(false)}>
                      <Icon name="settings" />
                      <span>{t("composer.modelManage")}</span>
                    </a>
                  </div>
                </div>
              )}
            </div>
          )}
          {ctxPct !== null && (
            <button
              type="button"
              className={"ctx-meter " + ctxTone}
              title={ctxTitle}
              aria-label={ctxTitle}
              onClick={() => {
                setText("/compact");
                setSlashDismissed(true);
                input.current?.focus();
              }}
            >
              <progress className="ctx-bar" value={ctxPct} max={100} />
              <span>{ctxPct}%</span>
            </button>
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
