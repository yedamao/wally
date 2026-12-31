// The gateway's WebSocket protocol: one socket to /ws on this origin,
// with ?chat_id= to continue a stored chat.
// Client → server: {"type":"chat","content":"...",
//                   "media":[{"url":"/ui/media/...","name":"...","kind":"image"|"file"}]},
//                  {"type":"stop"}
//   (media is optional; the gateway resolves each url to a workspace file
//   and sends images to the model as image parts)
// Server → client: {"type":"hello","chat_id":"..."},
//                  {"type":"history","messages":[{"role":"user"|"assistant","content":"..."}]},
//                  {"type":"progress","content":"..."},  (transient status)
//                  {"type":"delta","content":"..."},  (next piece of the streamed reply)
//                  {"type":"thinking","content":"..."},  (next piece of the model's
//                   thinking: shown apart from the reply, never in history)
//                  {"type":"thinking_end"},  (the thinking is done for now)
//                  {"type":"message","role":"assistant","content":"...",
//                   "media":[{"url":"/ui/media/...","name":"...","kind":"image"|"file"}]},  (the whole reply)
//                  {"type":"error","content":"..."}
// Unknown frame types are ignored.

import type { MediaRef } from "./media";

export type Role = "user" | "assistant";

export interface HistoryMessage {
  role: string;
  content: string;
  tools?: ToolEvent[];
}

export interface ToolEvent {
  id: string;
  name: string;
  hint: string;
  status: "running" | "done" | "error";
  duration_ms?: number;
  input?: string;
  output?: string;
  error?: string;
}

export interface ContextUsage {
  context_tokens: number;
  context_window: number;
  input_tokens?: number;
  output_tokens?: number;
  turns?: number;
}

export type ServerFrame =
  | { type: "hello"; chat_id: string }
  | { type: "history"; messages?: HistoryMessage[] | null; model?: string; provider?: string; context?: ContextUsage }
  | { type: "progress"; content?: string; tool?: ToolEvent }
  | { type: "tool_end"; content?: string; tool?: ToolEvent }
  | { type: "delta"; content?: string }
  | { type: "thinking"; content?: string }
  | { type: "thinking_end" }
  | { type: "message"; role?: string; content?: string; media?: unknown; context?: ContextUsage }
  | { type: "error"; content?: string };

export interface ModelSelection {
  model: string;
  provider?: string;
}

export type ClientFrame =
  | { type: "chat"; content: string; media?: MediaRef[]; model?: string; provider?: string }
  | { type: "stop" };

// chatFrame returns the chat frame for text, its attachments, and an optional
// per-chat model override (null explicitly resets the session override to the
// default model; undefined leaves it unchanged).
export function chatFrame(content: string, media?: MediaRef[], modelOverride?: ModelSelection | null): ClientFrame {
  const frame: { type: "chat"; content: string; media?: MediaRef[]; model?: string; provider?: string } = {
    type: "chat",
    content,
  };
  if (media?.length) {
    frame.media = media.map(({ url, name, kind }) => ({ url, name, kind }));
  }
  if (modelOverride === null) {
    frame.model = "";
  } else if (modelOverride && modelOverride.model.trim() !== "") {
    frame.model = modelOverride.model.trim();
    if (modelOverride.provider && modelOverride.provider !== "auto") {
      frame.provider = modelOverride.provider;
    }
  }
  return frame;
}

// parseFrame returns the frame in data, or null when it is not a JSON
// object with a string type.
export function parseFrame(data: unknown): ServerFrame | null {
  if (typeof data !== "string") return null;
  try {
    const v: unknown = JSON.parse(data);
    if (v && typeof v === "object" && typeof (v as { type?: unknown }).type === "string") {
      return v as ServerFrame;
    }
  } catch {
    // not JSON
  }
  return null;
}

// CHAT_KEY is the localStorage key of the current chat id; the plain page
// used the same key, so an open chat survives the upgrade.
export const CHAT_KEY = "wally.chatId";

export function storedChatId(): string | null {
  return localStorage.getItem(CHAT_KEY);
}

export function storeChatId(id: string | null) {
  if (id) localStorage.setItem(CHAT_KEY, id);
  else localStorage.removeItem(CHAT_KEY);
}

export function socketURL(chatId: string | null): string {
  const scheme = location.protocol === "https:" ? "wss:" : "ws:";
  return scheme + "//" + location.host + "/ws" + (chatId ? "?chat_id=" + encodeURIComponent(chatId) : "");
}
