package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yedamao/wally/internal/bus"
)

const (
	// defaultStreamInterval throttles live card PATCH updates to stay well
	// within Feishu's per-message edit rate limits.
	defaultStreamInterval = 700 * time.Millisecond
	// streamPatchTimeout bounds one live streaming create/patch API call.
	streamPatchTimeout = 10 * time.Second
	// maxCardTexts caps how many sent button-card bodies are cached so
	// button clicks can replace the buttons with the chosen label.
	maxCardTexts = 256
)

// buildCardJSON builds a Feishu Card Schema 2.0 payload with update_multi
// enabled so the message can be patched live while streaming or after a
// button click.
func buildCardJSON(markdown string, buttons [][]string, statusNote string) string {
	body := strings.TrimSpace(markdown)
	note := strings.TrimSpace(statusNote)
	if note != "" {
		if body == "" {
			body = "⏳ " + note
		} else {
			body = body + "\n\n---\n⏳ " + note
		}
	}
	var elements []map[string]any
	if body != "" {
		elements = append(elements, map[string]any{
			"tag":     "markdown",
			"content": body,
		})
	}
	for _, row := range buttons {
		var cols []map[string]any
		for _, rawLabel := range row {
			label := strings.TrimSpace(rawLabel)
			if label == "" {
				continue
			}
			cols = append(cols, map[string]any{
				"tag":            "column",
				"width":          "auto",
				"vertical_align": "top",
				"elements": []map[string]any{{
					"tag":  "button",
					"type": buttonStyle(label),
					"text": map[string]any{
						"tag":     "plain_text",
						"content": label,
					},
					"behaviors": []map[string]any{{
						"type":  "callback",
						"value": map[string]any{"label": label},
					}},
				}},
			})
		}
		if len(cols) > 0 {
			elements = append(elements, map[string]any{
				"tag":                "column_set",
				"flex_mode":          "none",
				"background_style":   "default",
				"horizontal_spacing": "small",
				"columns":            cols,
			})
		}
	}
	card, _ := json.Marshal(map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"wide_screen_mode": true,
			"update_multi":     true,
		},
		"body": map[string]any{
			"elements": elements,
		},
	})
	return string(card)
}

func buttonStyle(label string) string {
	low := strings.ToLower(strings.TrimSpace(label))
	switch {
	case strings.HasPrefix(low, "approve"), strings.HasPrefix(low, "/approve"),
		strings.HasPrefix(low, "allow"), strings.HasPrefix(low, "yes"),
		strings.HasPrefix(low, "confirm"):
		return "primary"
	case strings.HasPrefix(low, "deny"), strings.HasPrefix(low, "/deny"),
		strings.HasPrefix(low, "reject"), strings.HasPrefix(low, "cancel"),
		strings.HasPrefix(low, "no"):
		return "danger"
	default:
		return "default"
	}
}

// streamState holds the in-flight streaming card state for one Feishu chat.
type streamState struct {
	mu        sync.Mutex
	chatID    string
	replyTo   string
	messageID string
	text      strings.Builder
	status    string
	lastSent  string
	lastFlush time.Time
	timer     *time.Timer
	finalized bool
}

func (c *Channel) getOrCreateStream(chatID, replyTo string) *streamState {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.streams[chatID]
	if st == nil {
		st = &streamState{chatID: chatID, replyTo: replyTo}
		c.streams[chatID] = st
	} else if st.replyTo == "" && replyTo != "" {
		st.replyTo = replyTo
	}
	return st
}

func (c *Channel) takeStream(chatID string) *streamState {
	c.mu.Lock()
	st := c.streams[chatID]
	delete(c.streams, chatID)
	c.mu.Unlock()
	if st != nil {
		st.mu.Lock()
		st.finalized = true
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		st.mu.Unlock()
	}
	return st
}

// handleStreamUpdate processes progress, tool-end, delta, thinking, and
// superseded outbound messages by updating a live Schema 2.0 card in place.
func (c *Channel) handleStreamUpdate(ctx context.Context, msg bus.OutboundMessage) error {
	if bus.IsThinking(msg) || bus.IsThinkingEnd(msg) {
		return nil
	}
	if bus.IsSuperseded(msg) {
		c.stopTyping(msg.ChatID)
		if st := c.takeStream(msg.ChatID); st != nil {
			st.mu.Lock()
			msgID, body := st.messageID, strings.TrimSpace(st.text.String())
			st.mu.Unlock()
			if msgID != "" && body != "" {
				pctx, cancel := context.WithTimeout(ctx, streamPatchTimeout)
				_ = c.api.patchCardJSON(pctx, msgID, buildCardJSON(truncateRunes(body, maxChunkSize), nil, ""))
				cancel()
			}
		}
		return nil
	}

	replyTo := ""
	if c.cfg.ReplyToMessage {
		if msg.ReplyTo != "" {
			replyTo = msg.ReplyTo
		} else if id, _ := msg.Metadata["message_id"].(string); id != "" {
			replyTo = id
		}
	}
	st := c.getOrCreateStream(msg.ChatID, replyTo)

	var immediate bool
	st.mu.Lock()
	if st.finalized {
		st.mu.Unlock()
		return nil
	}
	switch {
	case bus.IsProgress(msg):
		hint := strings.TrimSpace(msg.Content)
		if ev, ok := bus.ToolEventOf(msg); ok && strings.TrimSpace(ev.Hint) != "" {
			hint = strings.TrimSpace(ev.Hint)
		}
		if hint != "" {
			st.status = hint
		}
	case bus.IsToolEnd(msg):
		st.status = "Thinking…"
	case bus.IsDelta(msg):
		if msg.Content != "" {
			st.text.WriteString(msg.Content)
			st.status = ""
		}
	default:
		st.mu.Unlock()
		return nil
	}

	interval := c.streamInterval
	if interval <= 0 {
		interval = defaultStreamInterval
	}
	elapsed := time.Since(st.lastFlush)
	if st.messageID == "" || elapsed >= interval {
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		immediate = true
	} else if st.timer == nil {
		wait := interval - elapsed
		st.timer = time.AfterFunc(wait, func() {
			c.wg.Go(func() {
				c.flushStream(context.Background(), st)
			})
		})
	}
	st.mu.Unlock()

	if immediate {
		c.flushStream(ctx, st)
	}
	return nil
}

// flushStream sends or patches the live streaming card if its rendered
// content changed since the last flush.
func (c *Channel) flushStream(ctx context.Context, st *streamState) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.finalized {
		return
	}
	if st.timer != nil {
		st.timer.Stop()
		st.timer = nil
	}
	body := strings.TrimSpace(st.text.String())
	status := st.status
	if body == "" && status == "" {
		return
	}
	// While streaming, cap preview to one card chunk; the final reply splits
	// across multiple cards if needed.
	preview := truncateRunes(body, maxChunkSize)
	if preview != "" && status == "" {
		preview += " ▌"
	}
	cardJSON := buildCardJSON(preview, nil, status)
	if cardJSON == st.lastSent {
		return
	}

	pctx, cancel := context.WithTimeout(ctx, streamPatchTimeout)
	defer cancel()
	if st.messageID == "" {
		msgID, err := c.api.sendCardJSON(pctx, st.chatID, st.replyTo, cardJSON)
		if err != nil {
			c.log.Debug("feishu: create streaming card failed", "chat_id", st.chatID, "error", err)
			return
		}
		st.messageID = msgID
	} else {
		if err := c.api.patchCardJSON(pctx, st.messageID, cardJSON); err != nil {
			c.log.Debug("feishu: patch streaming card failed", "chat_id", st.chatID, "message_id", st.messageID, "error", err)
			return
		}
	}
	st.lastSent = cardJSON
	st.lastFlush = time.Now()
}

func truncateRunes(s string, maxLen int) string {
	if utf8.RuneCountInString(s) <= maxLen {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxLen-1]) + "…"
}

func (c *Channel) rememberCardText(messageID, markdown string) {
	if messageID == "" || markdown == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.cardTexts[messageID]; !exists {
		c.cardOrder = append(c.cardOrder, messageID)
		if len(c.cardOrder) > maxCardTexts {
			old := c.cardOrder[0]
			c.cardOrder = c.cardOrder[1:]
			delete(c.cardTexts, old)
		}
	}
	c.cardTexts[messageID] = markdown
}

func (c *Channel) lookupCardText(messageID string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	txt, ok := c.cardTexts[messageID]
	return txt, ok
}

type cardActionEnvelope struct {
	Header struct {
		EventID   string `json:"event_id"`
		EventType string `json:"event_type"`
	} `json:"header"`
	Event struct {
		Operator struct {
			OpenID  string `json:"open_id"`
			UserID  string `json:"user_id"`
			UnionID string `json:"union_id"`
		} `json:"operator"`
		Action struct {
			Tag   string         `json:"tag"`
			Name  string         `json:"name"`
			Value map[string]any `json:"value"`
		} `json:"action"`
		Context struct {
			OpenMessageID string `json:"open_message_id"`
			OpenChatID    string `json:"open_chat_id"`
		} `json:"context"`
	} `json:"event"`
}

type wsCardAckResponse struct {
	Code int    `json:"code"`
	Data []byte `json:"data,omitempty"`
}

func makeCardAck(toastType, toastContent string) []byte {
	var inner []byte
	if toastContent != "" {
		inner, _ = json.Marshal(map[string]any{
			"toast": map[string]string{
				"type":    toastType,
				"content": toastContent,
			},
		})
	}
	out, _ := json.Marshal(wsCardAckResponse{Code: 200, Data: inner})
	return out
}

// handleCardAction processes a Feishu card.action.trigger WebSocket frame,
// returning the ACK payload (with a toast) immediately and dispatching the
// button label as an inbound message asynchronously.
func (c *Channel) handleCardAction(ctx context.Context, raw []byte) []byte {
	var env cardActionEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		c.log.Warn("feishu: decode card action json", "error", err)
		return makeCardAck("", "")
	}
	if env.Header.EventType != "" && env.Header.EventType != "card.action.trigger" {
		return makeCardAck("", "")
	}
	if c.markSeen(env.Header.EventID) {
		return makeCardAck("", "")
	}
	op := env.Event.Operator
	senderID := op.OpenID
	if senderID == "" {
		senderID = op.UserID
	}
	chatID := env.Event.Context.OpenChatID
	msgID := env.Event.Context.OpenMessageID
	if senderID == "" || chatID == "" {
		return makeCardAck("", "")
	}
	if !c.isAllowed(op.OpenID, op.UserID) {
		c.log.Warn("feishu: denied card button click from unapproved sender", "sender", senderID, "chat_id", chatID)
		return makeCardAck("warning", "Not authorized")
	}

	label, _ := env.Event.Action.Value["label"].(string)
	if label = strings.TrimSpace(label); label == "" {
		label = strings.TrimSpace(env.Event.Action.Name)
	}
	if label == "" {
		return makeCardAck("", "")
	}

	c.wg.Go(func() {
		if orig, ok := c.lookupCardText(msgID); ok && msgID != "" {
			updated := orig + fmt.Sprintf("\n\n---\n✓ **%s**", label)
			pctx, cancel := context.WithTimeout(ctx, streamPatchTimeout)
			if err := c.api.patchCardJSON(pctx, msgID, buildCardJSON(updated, nil, "")); err != nil {
				c.log.Debug("feishu: update clicked button card failed", "message_id", msgID, "error", err)
			}
			cancel()
		}
		in := bus.InboundMessage{
			Channel:   Name,
			SenderID:  senderID,
			ChatID:    chatID,
			Content:   label,
			Timestamp: time.Now(),
			Metadata: map[string]any{
				"message_id":   msgID,
				"button_label": label,
				"is_callback":  true,
			},
		}
		if err := c.bus.PublishInbound(ctx, in); err != nil {
			c.log.Warn("feishu: publish card button click", "chat_id", chatID, "error", err)
		}
	})

	return makeCardAck("info", "Selected: "+label)
}
