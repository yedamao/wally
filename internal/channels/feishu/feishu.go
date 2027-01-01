// Package feishu is the Feishu / Lark chat channel. It connects via
// Feishu's official WebSocket long-connection mode (no public webhook URL
// required), ACKs incoming im.message.receive_v1 events, enforces
// allowFrom / pairing and group mention policy, downloads inbound images,
// files, audio (with optional transcription) and video into the workspace,
// resolves quoted parent messages, shows a "Typing" reaction while a turn
// runs, and delivers replies as schema-2.0 interactive Markdown cards
// alongside uploaded image/file attachments.
package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"github.com/yedamao/wally/internal/bus"
	"github.com/yedamao/wally/internal/channels"
	"github.com/yedamao/wally/internal/pairing"
	"github.com/yedamao/wally/internal/security"
)

const (
	minBackoff       = time.Second
	maxBackoff       = time.Minute
	defaultPingEvery = 120 * time.Second
	maxSeenEvents    = 512
	typingEmoji      = "Typing"
	typingMax        = 10 * time.Minute
	reactionTimeout  = 5 * time.Second
)

// Options are the channel's dependencies besides its config section.
type Options struct {
	Getenv      func(string) string
	Pairing     *pairing.Store
	HTTPClient  *http.Client
	Workspace   string
	SSRF        *security.Policy
	Transcriber Transcriber
}

// Factory returns the channels.Factory for Feishu.
func Factory(opts Options) channels.Factory {
	return func(raw json.RawMessage, deps channels.Deps) (channels.Channel, error) {
		cfg, err := ParseConfig(raw, opts.Getenv)
		if err != nil {
			return nil, err
		}
		return New(cfg, deps, opts)
	}
}

// Channel is a Feishu / Lark bot connection.
type Channel struct {
	cfg         Config
	api         *client
	bus         *bus.MessageBus
	log         *slog.Logger
	pairing     *pairing.Store
	workspace   string
	ssrf        *security.Policy
	transcriber Transcriber

	allow    map[string]bool
	allowAll bool

	seenMu    sync.Mutex
	seen      map[string]struct{}
	seenOrder []string

	combiner *frameCombiner

	mu             sync.Mutex
	started        bool
	cancel         context.CancelFunc
	reactions      map[string]*typingReaction // chat_id -> active Typing reaction
	streams        map[string]*streamState    // chat_id -> live streaming card
	cardTexts      map[string]string          // message_id -> markdown body of button card
	cardOrder      []string
	streamInterval time.Duration
	wg             sync.WaitGroup
}

type typingReaction struct {
	messageID  string
	reactionID string
	done       bool
	timer      *time.Timer
}

// New constructs a Feishu channel from validated Config.
func New(cfg Config, deps channels.Deps, opts Options) (*Channel, error) {
	if deps.Bus == nil {
		return nil, errors.New("feishu: bus is required")
	}
	log := deps.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c := &Channel{
		cfg:            cfg,
		api:            newClient(cfg, opts.HTTPClient),
		bus:            deps.Bus,
		log:            log,
		pairing:        opts.Pairing,
		workspace:      opts.Workspace,
		ssrf:           opts.SSRF,
		transcriber:    opts.Transcriber,
		allow:          map[string]bool{},
		seen:           map[string]struct{}{},
		combiner:       newFrameCombiner(),
		reactions:      map[string]*typingReaction{},
		streams:        map[string]*streamState{},
		cardTexts:      map[string]string{},
		streamInterval: defaultStreamInterval,
	}
	for _, a := range cfg.AllowFrom {
		a = strings.TrimSpace(a)
		if a == "*" {
			c.allowAll = true
		}
		if a != "" {
			c.allow[a] = true
		}
	}
	return c, nil
}

// Name implements channels.Channel.
func (c *Channel) Name() string { return Name }

// Start verifies credentials via tenant_access_token and starts the
// background WebSocket long-connection loop.
func (c *Channel) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started {
		return errors.New("feishu: already started")
	}
	cctx, cancel := context.WithTimeout(ctx, apiTimeout)
	_, err := c.api.tenantToken(cctx, true)
	cancel()
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.authRejected() {
			return fmt.Errorf("feishu: credentials rejected: %w", err)
		}
		if ctx.Err() != nil {
			return fmt.Errorf("feishu: connect: %w", ctx.Err())
		}
		c.log.Warn("feishu: cannot reach Open Platform API; retrying in background", "error", err)
	}
	c.started = true
	runCtx, cancelRun := context.WithCancel(context.Background())
	c.cancel = cancelRun
	c.wg.Go(func() {
		c.runLoop(runCtx)
	})
	return nil
}

// Stop closes the WebSocket connection and waits for background goroutines.
func (c *Channel) Stop(ctx context.Context) error {
	c.mu.Lock()
	if !c.started {
		c.mu.Unlock()
		return nil
	}
	c.started = false
	cancel := c.cancel
	active := c.reactions
	c.reactions = map[string]*typingReaction{}
	for _, tr := range active {
		tr.done = true
		if tr.timer != nil {
			tr.timer.Stop()
		}
	}
	streams := c.streams
	c.streams = map[string]*streamState{}
	c.mu.Unlock()
	for _, st := range streams {
		st.mu.Lock()
		st.finalized = true
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		st.mu.Unlock()
	}
	if cancel != nil {
		cancel()
	}
	for _, tr := range active {
		if tr.reactionID != "" {
			c.deleteReactionBestEffort(tr.messageID, tr.reactionID)
		}
	}
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Send delivers msg to a Feishu chat: streamed updates patch a live Schema 2.0
// card in place, media/file attachments upload ahead of text, and buttons
// render as clickable Schema 2.0 callback buttons.
func (c *Channel) Send(ctx context.Context, msg bus.OutboundMessage) error {
	if bus.IsStreamed(msg) {
		return c.handleStreamUpdate(ctx, msg)
	}

	// Mid-turn interactive button prompts (such as Tool Approval Gate prompts)
	// carry Buttons without a final ContextUsage snapshot; deliver them as
	// their own card without tearing down the chat's active streaming card or
	// typing reaction.
	_, hasUsage := bus.ContextUsageOf(msg)
	midTurnButtons := len(msg.Buttons) > 0 && !hasUsage && len(msg.Media) == 0

	if !midTurnButtons {
		defer c.stopTyping(msg.ChatID)
	}

	text := strings.TrimSpace(msg.Content)
	if text == "" && len(msg.Media) == 0 && len(msg.Buttons) == 0 {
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

	var streamMsgID string
	if !midTurnButtons {
		if st := c.takeStream(msg.ChatID); st != nil {
			st.mu.Lock()
			streamMsgID = st.messageID
			st.mu.Unlock()
		}
	}

	replied := false
	var firstMediaErr error
	for _, ref := range msg.Media {
		rt := ""
		if !replied {
			rt = replyTo
		}
		if err := c.sendMedia(ctx, msg.ChatID, rt, ref); err != nil {
			var ae *apiError
			if errors.As(err, &ae) {
				if ae.authRejected() || ae.Code == 230001 || ae.Code == 230002 {
					return channels.Permanent(err)
				}
				return err
			}
			c.log.Warn("feishu: send media failed", "chat_id", msg.ChatID, "media", ref, "error", err)
			if firstMediaErr == nil {
				firstMediaErr = err
			}
			continue
		}
		replied = true
	}

	if text == "" && len(msg.Buttons) == 0 {
		if !replied && firstMediaErr != nil {
			return channels.Permanent(firstMediaErr)
		}
		return nil
	}

	chunks := chunkRunes(text, maxChunkSize)
	if len(chunks) == 0 {
		chunks = []string{""}
	}
	for i, ch := range chunks {
		var rowButtons [][]string
		if i == len(chunks)-1 {
			rowButtons = msg.Buttons
		}
		cardJSON := buildCardJSON(ch, rowButtons, "")

		// Reuse the live streaming card for chunk 0 when no media was sent first.
		if i == 0 && streamMsgID != "" && !replied {
			if err := c.api.patchCardJSON(ctx, streamMsgID, cardJSON); err == nil {
				if len(rowButtons) > 0 {
					c.rememberCardText(streamMsgID, ch)
				}
				replied = true
				continue
			} else {
				c.log.Debug("feishu: final card patch failed; sending new card", "message_id", streamMsgID, "error", err)
			}
		}

		rt := ""
		if i == 0 && !replied {
			rt = replyTo
		}
		sentID, err := c.api.sendCardJSON(ctx, msg.ChatID, rt, cardJSON)
		if err != nil {
			var ae *apiError
			if errors.As(err, &ae) && (ae.authRejected() || ae.Code == 230001 || ae.Code == 230002) {
				return channels.Permanent(err)
			}
			return err
		}
		if len(rowButtons) > 0 && sentID != "" {
			c.rememberCardText(sentID, ch)
		}
		replied = true
	}
	return nil
}

func (c *Channel) startTyping(ctx context.Context, chatID, messageID string) {
	if chatID == "" || messageID == "" {
		return
	}
	tr := &typingReaction{messageID: messageID}
	c.mu.Lock()
	old := c.reactions[chatID]
	if old != nil {
		old.done = true
		if old.timer != nil {
			old.timer.Stop()
		}
	}
	c.reactions[chatID] = tr
	c.mu.Unlock()

	if old != nil && old.reactionID != "" {
		c.deleteReactionBestEffort(old.messageID, old.reactionID)
	}

	c.wg.Go(func() {
		rctx, cancel := context.WithTimeout(ctx, reactionTimeout)
		rid, err := c.api.addReaction(rctx, messageID, typingEmoji)
		cancel()
		if err != nil || rid == "" {
			if err != nil {
				c.log.Debug("feishu: add typing reaction failed", "message_id", messageID, "error", err)
			}
			c.mu.Lock()
			if c.reactions[chatID] == tr {
				delete(c.reactions, chatID)
			}
			c.mu.Unlock()
			return
		}
		c.mu.Lock()
		if tr.done || c.reactions[chatID] != tr {
			c.mu.Unlock()
			c.deleteReactionBestEffort(messageID, rid)
			return
		}
		tr.reactionID = rid
		tr.timer = time.AfterFunc(typingMax, func() { c.clearReaction(chatID, tr) })
		c.mu.Unlock()
	})
}

func (c *Channel) stopTyping(chatID string) {
	if chatID == "" {
		return
	}
	c.mu.Lock()
	tr := c.reactions[chatID]
	if tr == nil {
		c.mu.Unlock()
		return
	}
	tr.done = true
	delete(c.reactions, chatID)
	if tr.timer != nil {
		tr.timer.Stop()
	}
	msgID, rid := tr.messageID, tr.reactionID
	c.mu.Unlock()
	if rid != "" {
		c.deleteReactionBestEffort(msgID, rid)
	}
}

func (c *Channel) clearReaction(chatID string, tr *typingReaction) {
	c.mu.Lock()
	if c.reactions[chatID] != tr {
		c.mu.Unlock()
		return
	}
	tr.done = true
	delete(c.reactions, chatID)
	msgID, rid := tr.messageID, tr.reactionID
	c.mu.Unlock()
	if rid != "" {
		c.deleteReactionBestEffort(msgID, rid)
	}
}

func (c *Channel) deleteReactionBestEffort(messageID, reactionID string) {
	dctx, cancel := context.WithTimeout(context.Background(), reactionTimeout)
	defer cancel()
	if err := c.api.deleteReaction(dctx, messageID, reactionID); err != nil {
		c.log.Debug("feishu: delete typing reaction failed", "message_id", messageID, "reaction_id", reactionID, "error", err)
	}
}

func (c *Channel) runLoop(ctx context.Context) {
	backoff := minBackoff
	for ctx.Err() == nil {
		started := time.Now()
		err := c.connectAndServe(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > 30*time.Second {
			backoff = minBackoff
		}
		c.log.Warn("feishu: websocket disconnected; reconnecting", "error", err, "backoff", backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (c *Channel) connectAndServe(ctx context.Context) error {
	ep, err := c.api.getWSEndpoint(ctx)
	if err != nil {
		return fmt.Errorf("get ws endpoint: %w", err)
	}
	var serviceID int32
	if u, err := url.Parse(ep.URL); err == nil {
		if n, err := strconv.Atoi(u.Query().Get("service_id")); err == nil {
			serviceID = int32(n)
		}
	}
	pingEvery := defaultPingEvery
	if ep.ClientConfig.PingInterval > 0 {
		pingEvery = time.Duration(ep.ClientConfig.PingInterval) * time.Second
	}

	dialCtx, cancelDial := context.WithTimeout(ctx, apiTimeout)
	conn, _, err := websocket.Dial(dialCtx, ep.URL, &websocket.DialOptions{HTTPClient: c.api.http})
	cancelDial()
	if err != nil {
		return fmt.Errorf("dial ws: %w", err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)
	c.log.Info("feishu: websocket connected")

	var writeMu sync.Mutex
	writeFrame := func(wctx context.Context, f wsFrame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.Write(wctx, websocket.MessageBinary, encodeFrame(f))
	}

	// Periodic ping loop.
	pingDone := make(chan struct{})
	defer close(pingDone)
	go func() {
		ticker := time.NewTicker(pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				err := writeFrame(pctx, wsFrame{
					Service: serviceID,
					Method:  frameMethodControl,
					Headers: []frameHeader{{Key: headerType, Value: msgTypePing}},
				})
				cancel()
				if err != nil {
					return
				}
			case <-pingDone:
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		f, err := decodeFrame(data)
		if err != nil {
			c.log.Warn("feishu: decode ws frame", "error", err)
			continue
		}
		if f.Method == frameMethodControl {
			continue
		}
		frameType := f.header(headerType)
		if f.Method != frameMethodData || (frameType != msgTypeEvent && frameType != msgTypeCard) {
			continue
		}
		sum, _ := strconv.Atoi(f.header(headerSum))
		seq, _ := strconv.Atoi(f.header(headerSeq))
		payload, ready := c.combiner.add(f.header(headerMessageID), sum, seq, f.Payload)
		if !ready {
			continue
		}

		// ACK immediately so slow media downloads or audio transcription never
		// breach Feishu's 3-second WebSocket ACK timeout.
		t0 := time.Now()
		payloadCopy := append([]byte(nil), payload...)
		ackPayload := []byte(`{"code":200}`)
		if frameType == msgTypeCard {
			ackPayload = c.handleCardAction(ctx, payloadCopy)
		} else {
			c.wg.Go(func() {
				c.handleEvent(ctx, payloadCopy)
			})
		}

		ack := f
		ack.setHeader(headerBizRT, strconv.FormatInt(time.Since(t0).Milliseconds(), 10))
		ack.Payload = ackPayload
		ackCtx, cancelAck := context.WithTimeout(ctx, 10*time.Second)
		if err := writeFrame(ackCtx, ack); err != nil {
			cancelAck()
			return fmt.Errorf("write ack: %w", err)
		}
		cancelAck()
	}
}

type eventEnvelope struct {
	Header struct {
		EventID   string `json:"event_id"`
		EventType string `json:"event_type"`
	} `json:"header"`
	Event struct {
		Sender struct {
			SenderID struct {
				OpenID  string `json:"open_id"`
				UserID  string `json:"user_id"`
				UnionID string `json:"union_id"`
			} `json:"sender_id"`
			SenderType string `json:"sender_type"`
		} `json:"sender"`
		Message struct {
			MessageID   string `json:"message_id"`
			ParentID    string `json:"parent_id"`
			RootID      string `json:"root_id"`
			ChatID      string `json:"chat_id"`
			ChatType    string `json:"chat_type"`
			MessageType string `json:"message_type"`
			Content     string `json:"content"`
			Mentions    []struct {
				Key  string `json:"key"`
				Name string `json:"name"`
			} `json:"mentions"`
		} `json:"message"`
	} `json:"event"`
}

func (c *Channel) markSeen(eventID string) bool {
	if eventID == "" {
		return false
	}
	c.seenMu.Lock()
	defer c.seenMu.Unlock()
	if _, dup := c.seen[eventID]; dup {
		return true
	}
	c.seen[eventID] = struct{}{}
	c.seenOrder = append(c.seenOrder, eventID)
	if len(c.seenOrder) > maxSeenEvents {
		old := c.seenOrder[0]
		c.seenOrder = c.seenOrder[1:]
		delete(c.seen, old)
	}
	return false
}

func (c *Channel) handleEvent(ctx context.Context, raw []byte) {
	var env eventEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		c.log.Warn("feishu: decode event json", "error", err)
		return
	}
	if env.Header.EventType != "im.message.receive_v1" {
		return
	}
	if c.markSeen(env.Header.EventID) {
		return
	}
	if env.Event.Sender.SenderType != "" && env.Event.Sender.SenderType != "user" {
		return
	}
	msg := env.Event.Message
	sender := env.Event.Sender.SenderID
	senderID := sender.OpenID
	if senderID == "" {
		senderID = sender.UserID
	}
	if senderID == "" || msg.ChatID == "" {
		return
	}

	isGroup := msg.ChatType == "group"
	if isGroup && c.cfg.GroupPolicy == GroupPolicyMention && len(msg.Mentions) == 0 {
		return
	}

	if !c.isAllowed(sender.OpenID, sender.UserID) {
		if !isGroup && c.pairing != nil {
			code, err := c.pairing.Code(Name, senderID)
			if err != nil {
				c.log.Warn("feishu: pairing request", "sender", senderID, "error", err)
				return
			}
			c.log.Info("feishu: sent a pairing code; approve it with 'wally pairing approve <code>'", "code", code, "sender", senderID)
			if _, err := c.api.sendCard(ctx, msg.ChatID, msg.MessageID, pairing.Reply(code)); err != nil {
				c.log.Warn("feishu: send pairing card failed", "chat_id", msg.ChatID, "sender", senderID, "error", err)
			}
		}
		return
	}

	text, media := c.resolveInboundMessage(ctx, msg.MessageID, msg.MessageType, msg.Content)
	for _, m := range msg.Mentions {
		if m.Key != "" {
			text = strings.ReplaceAll(text, m.Key, "")
		}
	}
	text = strings.TrimSpace(text)
	if text == "" && len(media) == 0 {
		return
	}
	if msg.ParentID != "" {
		if quoted := c.fetchReplyContext(ctx, msg.ParentID); quoted != "" {
			if text == "" {
				text = quoted
			} else {
				text = quoted + "\n\n" + text
			}
		}
	}

	c.startTyping(ctx, msg.ChatID, msg.MessageID)

	in := bus.InboundMessage{
		Channel:   Name,
		SenderID:  senderID,
		ChatID:    msg.ChatID,
		Content:   text,
		Media:     media,
		Timestamp: time.Now(),
		Metadata: map[string]any{
			"message_id": msg.MessageID,
			"chat_type":  msg.ChatType,
		},
	}
	if err := c.bus.PublishInbound(ctx, in); err != nil {
		c.stopTyping(msg.ChatID)
		c.log.Warn("feishu: publish inbound", "error", err)
	}
}

func (c *Channel) isAllowed(openID, userID string) bool {
	if c.allowAll {
		return true
	}
	if openID != "" && c.allow[openID] {
		return true
	}
	if userID != "" && c.allow[userID] {
		return true
	}
	if c.pairing != nil {
		if openID != "" {
			if ok, _ := c.pairing.IsApproved(Name, openID); ok {
				return true
			}
		}
		if userID != "" {
			if ok, _ := c.pairing.IsApproved(Name, userID); ok {
				return true
			}
		}
	}
	return false
}

// extractMessageContent turns a Feishu message_type + JSON content string
// into plain text suitable for the agent.
func extractMessageContent(msgType, raw string) string {
	switch msgType {
	case "text":
		var body struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(raw), &body) == nil {
			return strings.TrimSpace(body.Text)
		}
	case "post":
		text, _ := extractPostContent(raw)
		return text
	case "image":
		return "[image]"
	case "file":
		var body struct {
			FileName string `json:"file_name"`
		}
		if json.Unmarshal([]byte(raw), &body) == nil && body.FileName != "" {
			return "[file: " + body.FileName + "]"
		}
		return "[file]"
	case "audio":
		return "[audio]"
	case "media":
		var body struct {
			FileName string `json:"file_name"`
		}
		if json.Unmarshal([]byte(raw), &body) == nil && body.FileName != "" {
			return "[video: " + body.FileName + "]"
		}
		return "[video]"
	}
	return ""
}

func chunkRunes(s string, maxLen int) []string {
	if utf8.RuneCountInString(s) <= maxLen {
		return []string{s}
	}
	var out []string
	runes := []rune(s)
	for len(runes) > 0 {
		n := min(len(runes), maxLen)
		if n < len(runes) {
			// Prefer splitting at a newline near the end of the chunk.
			for i := n - 1; i > n/2; i-- {
				if runes[i] == '\n' {
					n = i + 1
					break
				}
			}
		}
		out = append(out, strings.TrimSpace(string(runes[:n])))
		runes = runes[n:]
	}
	return out
}
