import type { MediaRef } from "./media";
import type { HistoryMessage } from "./protocol";

export interface ToolStep {
  id: string;
  name: string;
  hint: string;
  status: "running" | "done" | "error";
  durationMs?: number;
  input?: string;
  output?: string;
  error?: string;
}

export interface Message {
  id: number;
  // "thinking" is the model's streamed reasoning for a turn, and "tools"
  // is its structured tool-call trace: both are shown apart from the reply
  // and never stored, so history does not bring them back.
  kind: "user" | "assistant" | "thinking" | "tools" | "error";
  content: string;
  streaming?: boolean; // the live bubble deltas (or thinking/tools) append to
  media?: MediaRef[]; // files shown under the bubble
  tools?: ToolStep[]; // structured tool steps for kind === "tools"
}

// Transcript is what the page shows of the current chat.
export interface Transcript {
  messages: Message[];
  waiting: number; // messages sent and not answered yet
  live: number | null; // id of the streaming bubble, until its message frame
  thinking: number | null; // id of the turn's thinking, until its message frame
  tools: number | null; // id of the turn's tool-trace panel, until its message frame
  progress: string | null; // the running turn's status, such as its tool
  pendingHidden: boolean; // the pending bubble hides while text, thinking, or tools stream
  nextId: number;
}

export type Action =
  | { type: "history"; messages: HistoryMessage[] }
  | { type: "sent"; content: string; media?: MediaRef[] }
  | { type: "progress"; content: string; tool?: ToolStep }
  | { type: "tool_end"; content: string; tool?: ToolStep }
  | { type: "delta"; content: string }
  | { type: "thinking"; content: string }
  | { type: "thinking_end" }
  | { type: "message"; content: string; media?: MediaRef[] }
  | { type: "error"; content: string }
  | { type: "disconnected" };

export const emptyTranscript: Transcript = {
  messages: [],
  waiting: 0,
  live: null,
  thinking: null,
  tools: null,
  progress: null,
  pendingHidden: false,
  nextId: 1,
};

// settle stops every streaming bubble, including thinking and tool panels.
function settle(messages: Message[]): Message[] {
  return messages.map((m) => {
    if (m.kind === "tools" && m.tools) {
      const hasRunning = m.tools.some((s) => s.status === "running");
      if (!m.streaming && !hasRunning) return m;
      return {
        ...m,
        streaming: false,
        tools: hasRunning ? m.tools.map((s) => (s.status === "running" ? { ...s, status: "done" } : s)) : m.tools,
      };
    }
    return m.streaming ? { ...m, streaming: false } : m;
  });
}

function upsertToolStep(steps: ToolStep[], step: ToolStep): ToolStep[] {
  const idx =
    step.id !== ""
      ? steps.findIndex((s) => s.id === step.id)
      : steps.findIndex((s) => s.status === "running" && s.name === step.name && s.hint === step.hint);
  if (idx === -1) return [...steps, step];
  return steps.map((s, i) => {
    if (i !== idx) return s;
    const merged: ToolStep = { ...s, ...step };
    if (merged.input === undefined && s.input !== undefined) merged.input = s.input;
    if (merged.output === undefined && s.output !== undefined) merged.output = s.output;
    return merged;
  });
}

function push(t: Transcript, m: Omit<Message, "id">): Transcript {
  return { ...t, messages: [...t.messages, { ...m, id: t.nextId }], nextId: t.nextId + 1 };
}

// A frame for a turn started from another tab of this chat arrives with
// nothing sent here; it counts as one reply due.
function due(t: Transcript): number {
  return t.waiting === 0 ? 1 : t.waiting;
}

export function reduce(t: Transcript, a: Action): Transcript {
  switch (a.type) {
    case "history": {
      // The server sends history after every (re)connect, so it replaces
      // anything shown before, including a reply that raced it.
      let next: Transcript = { ...emptyTranscript, nextId: t.nextId };
      for (const m of a.messages) {
        if (m.role === "user") {
          next = push(next, { kind: "user", content: m.content });
        } else if (m.role === "assistant") {
          if (m.tools?.length) {
            next = push(next, {
              kind: "tools",
              content: "",
              streaming: false,
              tools: m.tools.map((ev) => ({
                id: ev.id,
                name: ev.name,
                hint: ev.hint,
                status: ev.status,
                ...(ev.duration_ms !== undefined ? { durationMs: ev.duration_ms } : {}),
                ...(ev.input !== undefined ? { input: ev.input } : {}),
                ...(ev.output !== undefined ? { output: ev.output } : {}),
                ...(ev.error !== undefined ? { error: ev.error } : {}),
              })),
            });
          }
          if (m.content) {
            next = push(next, { kind: "assistant", content: m.content });
          }
        }
      }
      return next;
    }
    case "sent":
      return {
        ...push(t, { kind: "user", content: a.content, media: a.media?.length ? a.media : undefined }),
        waiting: t.waiting + 1,
      };
    case "progress": {
      if (!a.tool) {
        // Plain progress without structured tool details keeps the pending chip.
        return { ...t, waiting: due(t), progress: a.content, pendingHidden: false };
      }
      const step: ToolStep = { ...a.tool, status: "running" };
      const base = { ...t, waiting: due(t), progress: a.content, pendingHidden: true };
      if (t.tools === null) {
        const next = push(base, { kind: "tools", content: "", streaming: true, tools: [step] });
        return { ...next, tools: t.nextId };
      }
      return {
        ...base,
        messages: t.messages.map((m) =>
          m.id === t.tools ? { ...m, streaming: true, tools: upsertToolStep(m.tools ?? [], step) } : m,
        ),
      };
    }
    case "tool_end": {
      if (!a.tool) return t;
      const step: ToolStep = { ...a.tool };
      if (t.tools === null) {
        const next = push(
          { ...t, waiting: due(t), progress: null, pendingHidden: false },
          { kind: "tools", content: "", streaming: false, tools: [step] },
        );
        return { ...next, tools: t.nextId };
      }
      let stillRunning = false;
      const messages = t.messages.map((m) => {
        if (m.id !== t.tools) return m;
        const nextSteps = upsertToolStep(m.tools ?? [], step);
        stillRunning = nextSteps.some((s) => s.status === "running");
        return { ...m, streaming: stillRunning, tools: nextSteps };
      });
      return {
        ...t,
        waiting: due(t),
        messages,
        progress: stillRunning ? t.progress : null,
        pendingHidden: stillRunning,
      };
    }
    case "delta": {
      const base = { ...t, waiting: due(t), pendingHidden: true };
      if (t.live === null) {
        const next = push(base, { kind: "assistant", content: a.content, streaming: true });
        return { ...next, live: t.nextId };
      }
      return {
        ...base,
        messages: t.messages.map((m) => (m.id === t.live ? { ...m, content: m.content + a.content } : m)),
      };
    }
    case "thinking": {
      // A turn's thinking, across its model requests, goes into one panel;
      // the server separates later runs of it with a blank line.
      const base = { ...t, waiting: due(t), pendingHidden: true };
      if (t.thinking === null) {
        const next = push(base, { kind: "thinking", content: a.content.trimStart(), streaming: true });
        return { ...next, thinking: t.nextId };
      }
      return {
        ...base,
        messages: t.messages.map((m) =>
          m.id === t.thinking ? { ...m, content: m.content + a.content, streaming: true } : m,
        ),
      };
    }
    case "thinking_end":
      // The panel collapses; the pending bubble shows again until the
      // answer streams or a tool runs.
      return {
        ...t,
        messages: t.messages.map((m) => (m.id === t.thinking ? { ...m, streaming: false } : m)),
        pendingHidden: false,
      };
    case "message": {
      // The whole reply supersedes the streamed text (a stopped turn's
      // partial text becomes "Stopped."). The turn's thinking stays above
      // it, collapsed, until the next history frame.
      const media = a.media?.length ? a.media : undefined;
      const settled = { ...t, messages: settle(t.messages) };
      const next =
        t.live === null
          ? push(settled, { kind: "assistant", content: a.content, media })
          : {
              ...settled,
              messages: settled.messages.map((m) => (m.id === t.live ? { ...m, content: a.content, media } : m)),
            };
      return {
        ...next,
        live: null,
        thinking: null,
        tools: null,
        waiting: Math.max(0, t.waiting - 1),
        progress: null,
        pendingHidden: false,
      };
    }
    case "error":
      return push(t, { kind: "error", content: a.content });
    case "disconnected":
      // The reconnect's history frame replaces any partial text.
      return {
        ...t,
        messages: settle(t.messages),
        waiting: 0,
        live: null,
        thinking: null,
        tools: null,
        progress: null,
        pendingHidden: false,
      };
  }
}
