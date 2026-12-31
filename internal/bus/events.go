// Package bus decouples chat channels from the agent loop.
//
// Channels publish InboundMessage values and consume OutboundMessage values;
// the agent loop does the reverse. It mirrors nanobot/bus.
package bus

import (
	"strings"
	"time"
)

// InboundMessage is a message received from a chat channel.
type InboundMessage struct {
	Channel   string    // telegram, discord, slack, cli, ...
	SenderID  string    // user identifier
	ChatID    string    // chat/channel identifier
	Content   string    // message text
	Timestamp time.Time // when the message was received
	Media     []string  // media paths or URLs
	Metadata  map[string]any

	// SessionKeyOverride, when set, replaces the default channel:chat_id
	// session key (for example for thread-scoped sessions).
	SessionKeyOverride string
}

// SessionKey identifies the conversation this message belongs to.
func (m InboundMessage) SessionKey() string {
	if m.SessionKeyOverride != "" {
		return m.SessionKeyOverride
	}
	return m.Channel + ":" + m.ChatID
}

// OutboundMessage is a message to send to a chat channel.
type OutboundMessage struct {
	Channel string
	ChatID  string
	Content string
	ReplyTo string
	Media   []string
	// Buttons are rows of choice labels (the message tool's buttons).
	// Telegram can show them as an inline keyboard; other channels show
	// ButtonsText under the content.
	Buttons  [][]string
	Metadata map[string]any // channel routing context (message ids, threads, ...)
}

// ButtonsText renders button rows as text, one row per line ("[Yes]
// [No]"), skipping empty rows, like nanobot's _buttons_as_text: the
// choices stay visible where no keyboard can be shown.
func ButtonsText(rows [][]string) string {
	var lines []string
	for _, row := range rows {
		if len(row) == 0 {
			continue
		}
		labels := make([]string, len(row))
		for i, l := range row {
			labels[i] = "[" + l + "]"
		}
		lines = append(lines, strings.Join(labels, " "))
	}
	return strings.Join(lines, "\n")
}

// WithButtonsText returns content with ButtonsText(rows) appended after
// a blank line, or content unchanged without buttons.
func WithButtonsText(content string, rows [][]string) string {
	t := ButtonsText(rows)
	switch {
	case t == "":
		return content
	case content == "":
		return t
	}
	return content + "\n\n" + t
}

// MetaModel and MetaProvider are optional InboundMessage.Metadata keys
// carrying a per-chat model override (e.g. from the WebUI composer).
// When MetaModel is present and empty (""), it clears any saved override
// on the session so the chat returns to agents.defaults.model.
const (
	MetaModel    = "_model"
	MetaProvider = "_provider"
)

// MetaProgress is the Metadata key that marks an OutboundMessage as a
// progress update (a short status such as the tool being run) rather than
// a chat message. Channels that cannot show a transient status must
// ignore such messages; see IsProgress.
const MetaProgress = "_progress"

// IsProgress reports whether msg is a progress update rather than a
// reply. Channels without a status display drop these.
func IsProgress(msg OutboundMessage) bool {
	v, _ := msg.Metadata[MetaProgress].(bool)
	return v
}

// MetaToolEnd is the Metadata key that marks an OutboundMessage as the
// completion of a tool call (see MetaToolEvent). Channels that only show
// whole replies drop these; see IsToolEnd and IsStreamed.
const MetaToolEnd = "_tool_end"

// IsToolEnd reports whether msg marks a completed tool call.
func IsToolEnd(msg OutboundMessage) bool {
	v, _ := msg.Metadata[MetaToolEnd].(bool)
	return v
}

// MetaToolEvent is the Metadata key carrying a ToolEvent snapshot on
// progress (start) and tool-end outbound messages.
const MetaToolEvent = "_tool_event"

// ToolEvent describes a tool call's lifecycle for rich UIs (such as the
// WebUI collapsible tool trace).
type ToolEvent struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Hint       string `json:"hint"`
	Status     string `json:"status"` // "running", "done", "error"
	DurationMS int64  `json:"duration_ms,omitempty"`
	Input      string `json:"input,omitempty"`
	Output     string `json:"output,omitempty"`
	Error      string `json:"error,omitempty"`
}

// ToolEventOf returns the ToolEvent attached to msg, if any.
func ToolEventOf(msg OutboundMessage) (ToolEvent, bool) {
	ev, ok := msg.Metadata[MetaToolEvent].(ToolEvent)
	return ev, ok
}

// MetaContextUsage is the Metadata key carrying a ContextUsage snapshot on
// a turn's final reply so the WebUI can update its context window meter.
const MetaContextUsage = "_context_usage"

// ContextUsage reports a chat session's estimated context fullness and
// cumulative token totals.
type ContextUsage struct {
	ContextTokens int   `json:"context_tokens"`
	ContextWindow int   `json:"context_window"`
	InputTokens   int64 `json:"input_tokens,omitempty"`
	OutputTokens  int64 `json:"output_tokens,omitempty"`
	Turns         int64 `json:"turns,omitempty"`
}

// ContextUsageOf returns the ContextUsage attached to msg, if any.
func ContextUsageOf(msg OutboundMessage) (ContextUsage, bool) {
	u, ok := msg.Metadata[MetaContextUsage].(ContextUsage)
	return u, ok
}

// MetaDelta is the Metadata key that marks an OutboundMessage as a piece
// of a reply being streamed: Content is the new text only, to append to
// what came before. The turn's final OutboundMessage still carries the
// whole reply and supersedes the deltas. Channels that cannot show a
// growing reply must ignore such messages; see IsDelta.
const MetaDelta = "_delta"

// IsDelta reports whether msg is a streamed piece of a reply. Channels
// that only send whole messages drop these.
func IsDelta(msg OutboundMessage) bool {
	v, _ := msg.Metadata[MetaDelta].(bool)
	return v
}

// MetaThinking is the Metadata key that marks an OutboundMessage as a
// piece of the model's thinking being streamed: Content is the new text
// only, to append to what came before. Thinking is never part of the
// reply and is not stored in the session. Chat apps must not show it;
// see IsThinking.
const MetaThinking = "_thinking"

// IsThinking reports whether msg is a streamed piece of thinking.
// Channels without a place to show it apart from the reply drop these.
func IsThinking(msg OutboundMessage) bool {
	v, _ := msg.Metadata[MetaThinking].(bool)
	return v
}

// MetaThinkingEnd is the Metadata key that marks an OutboundMessage as the
// end of a run of thinking pieces (see MetaThinking), sent when the answer
// starts or the response ends. Content is empty. See IsThinkingEnd.
const MetaThinkingEnd = "_thinking_end"

// IsThinkingEnd reports whether msg ends a run of thinking pieces.
func IsThinkingEnd(msg OutboundMessage) bool {
	v, _ := msg.Metadata[MetaThinkingEnd].(bool)
	return v
}

// MetaSuperseded is the Metadata key that marks a turn's final reply to
// a chat the message tool already sent to during the turn, like
// nanobot's suppressed response. Chat apps drop it, so the chat does not
// get a second message; a channel that showed the reply's deltas (the
// WebUI) delivers it as usual to settle the streamed text. See
// IsSuperseded.
const MetaSuperseded = "_superseded"

// IsSuperseded reports whether msg is a final reply superseded by the
// message tool's own send.
func IsSuperseded(msg OutboundMessage) bool {
	v, _ := msg.Metadata[MetaSuperseded].(bool)
	return v
}

// IsStreamed reports whether msg is a transient streamed update rather
// than a reply: a progress update, a tool completion, a delta, thinking
// or its end, or a superseded reply that only closes the stream. Channels
// that only send whole messages drop these.
func IsStreamed(msg OutboundMessage) bool {
	return IsProgress(msg) || IsToolEnd(msg) || IsDelta(msg) || IsThinking(msg) || IsThinkingEnd(msg) || IsSuperseded(msg)
}
