package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/yedamao/wally/internal/bus"
	"github.com/yedamao/wally/internal/channels"
	"github.com/yedamao/wally/internal/pairing"
)

func TestParseConfig(t *testing.T) {
	env := map[string]string{
		EnvAppID:     "cli_env_id",
		EnvAppSecret: "sec_env_secret",
	}
	cfg, err := ParseConfig(json.RawMessage(`{"enabled":true}`), func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("ParseConfig with env = %v", err)
	}
	if cfg.AppID != "cli_env_id" || cfg.AppSecret != "sec_env_secret" || cfg.APIBase != DefaultAPIBase || cfg.GroupPolicy != GroupPolicyMention {
		t.Errorf("cfg = %+v", cfg)
	}

	// Missing fields fail cleanly without leaking secret.
	_, err = ParseConfig(json.RawMessage(`{"enabled":true,"appSecret":"super-secret","groupPolicy":"bad"}`), nil)
	if err == nil || strings.Contains(err.Error(), "super-secret") {
		t.Fatalf("expected validation error without secret, got %v", err)
	}
	if !strings.Contains(err.Error(), "appId") || !strings.Contains(err.Error(), "groupPolicy") {
		t.Errorf("err = %v", err)
	}
}

func TestFrameRoundTripAndCombiner(t *testing.T) {
	in := wsFrame{
		SeqID:           42,
		LogID:           99,
		Service:         7,
		Method:          frameMethodData,
		Headers:         []frameHeader{{Key: headerType, Value: msgTypeEvent}, {Key: headerMessageID, Value: "m1"}},
		PayloadEncoding: "utf-8",
		PayloadType:     "json",
		Payload:         []byte(`{"hello":"feishu"}`),
		LogIDNew:        "log-new-1",
	}
	got, err := decodeFrame(encodeFrame(in))
	if err != nil {
		t.Fatalf("decodeFrame: %v", err)
	}
	if got.SeqID != 42 || got.LogID != 99 || got.Service != 7 || got.Method != frameMethodData ||
		got.header(headerType) != msgTypeEvent || got.header(headerMessageID) != "m1" ||
		string(got.Payload) != `{"hello":"feishu"}` || got.LogIDNew != "log-new-1" {
		t.Errorf("decoded frame = %+v", got)
	}

	comb := newFrameCombiner()
	if _, ok := comb.add("m1", 2, 1, []byte("world")); ok {
		t.Fatal("expected combiner to wait for part 0")
	}
	full, ok := comb.add("m1", 2, 0, []byte("hello "))
	if !ok || string(full) != "hello world" {
		t.Errorf("combined = %q, %v", string(full), ok)
	}
}

func TestExtractMessageContent(t *testing.T) {
	if got := extractMessageContent("text", `{"text":"hello wally"}`); got != "hello wally" {
		t.Errorf("text = %q", got)
	}
	post := `{"title":"Daily","content":[[{"tag":"text","text":"See "},{"tag":"a","text":"docs","href":"https://example.com"}]]}`
	if got := extractMessageContent("post", post); got != "Daily\nSee [docs](https://example.com)" {
		t.Errorf("post = %q", got)
	}
	if got := extractMessageContent("file", `{"file_name":"report.xlsx"}`); got != "[file: report.xlsx]" {
		t.Errorf("file = %q", got)
	}
}

func TestChannelWebSocketRoundTripAndSend(t *testing.T) {
	var mu sync.Mutex
	var sentBodies []map[string]any
	var sentPaths []string
	reactionAdded := make(chan string, 1)
	reactionDeleted := make(chan string, 1)
	ackCh := make(chan wsFrame, 1)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "tenant_access_token": "t-token-1", "expire": 7200,
			})
		case r.URL.Path == "/callback/ws/endpoint":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?service_id=3"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"URL":          wsURL,
					"ClientConfig": map[string]any{"PingInterval": 60},
				},
			})
		case r.URL.Path == "/ws":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			eventJSON := `{"header":{"event_id":"ev-1","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou_alice"},"sender_type":"user"},"message":{"message_id":"om_1","chat_id":"oc_chat1","chat_type":"p2p","message_type":"text","content":"{\"text\":\"hi wally\"}"}}}`
			evFrame := wsFrame{
				SeqID:   1,
				Service: 3,
				Method:  frameMethodData,
				Headers: []frameHeader{
					{Key: headerType, Value: msgTypeEvent},
					{Key: headerMessageID, Value: "m-1"},
					{Key: headerSum, Value: "1"},
					{Key: headerSeq, Value: "0"},
				},
				Payload: []byte(eventJSON),
			}
			if err := conn.Write(r.Context(), websocket.MessageBinary, encodeFrame(evFrame)); err != nil {
				return
			}
			_, rawAck, err := conn.Read(r.Context())
			if err == nil {
				if ack, decErr := decodeFrame(rawAck); decErr == nil {
					ackCh <- ack
				}
			}
			<-r.Context().Done()
		case r.URL.Path == "/open-apis/im/v1/messages/om_1/reactions" && r.Method == http.MethodPost:
			var body struct {
				ReactionType struct {
					EmojiType string `json:"emoji_type"`
				} `json:"reaction_type"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			select {
			case reactionAdded <- body.ReactionType.EmojiType:
			default:
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"reaction_id": "rx_1"}})
		case r.URL.Path == "/open-apis/im/v1/messages/om_1/reactions/rx_1" && r.Method == http.MethodDelete:
			select {
			case reactionDeleted <- "rx_1":
			default:
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
		case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sentPaths = append(sentPaths, r.URL.Path)
			sentBodies = append(sentBodies, body)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	b := bus.NewMessageBus(8)
	cfg := Config{
		Enabled:        true,
		AppID:          "cli_test",
		AppSecret:      "sec_test",
		AllowFrom:      []string{"ou_alice"},
		APIBase:        srv.URL,
		GroupPolicy:    GroupPolicyMention,
		ReplyToMessage: true,
	}
	ch, err := New(cfg, channels.Deps{Name: Name, Bus: b}, Options{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ch.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = ch.Stop(context.Background()) }()

	// Verify inbound message arrived on bus.
	in, err := b.ConsumeInbound(ctx)
	if err != nil {
		t.Fatalf("ConsumeInbound: %v", err)
	}
	if in.Channel != Name || in.SenderID != "ou_alice" || in.ChatID != "oc_chat1" || in.Content != "hi wally" {
		t.Errorf("inbound = %+v", in)
	}
	// Verify ACK was sent back over WebSocket.
	select {
	case ack := <-ackCh:
		if string(ack.Payload) != `{"code":200}` {
			t.Errorf("ack payload = %q", string(ack.Payload))
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for ws ACK")
	}
	// Verify Typing reaction was attached while the turn is running.
	select {
	case emoji := <-reactionAdded:
		if emoji != typingEmoji {
			t.Errorf("reaction emoji = %q, want %q", emoji, typingEmoji)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for typing reaction")
	}

	// Thinking updates are never shown in chat apps.
	if err := ch.Send(ctx, bus.OutboundMessage{
		Channel:  Name,
		ChatID:   "oc_chat1",
		Content:  "internal thought",
		Metadata: map[string]any{bus.MetaThinking: true},
	}); err != nil {
		t.Fatalf("Send(thinking): %v", err)
	}
	// Verify Send delivers interactive markdown card via reply endpoint and removes reaction.
	if err := ch.Send(ctx, bus.OutboundMessage{
		Channel:  Name,
		ChatID:   "oc_chat1",
		Content:  "**Hello** from Wally",
		Metadata: map[string]any{"message_id": "om_1"},
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case rid := <-reactionDeleted:
		if rid != "rx_1" {
			t.Errorf("deleted reaction = %q", rid)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for typing reaction deletion")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sentPaths) != 1 || sentPaths[0] != "/open-apis/im/v1/messages/om_1/reply" {
		t.Fatalf("sentPaths = %v", sentPaths)
	}
	if sentBodies[0]["msg_type"] != "interactive" || !strings.Contains(sentBodies[0]["content"].(string), "**Hello** from Wally") {
		t.Errorf("sentBodies[0] = %+v", sentBodies[0])
	}
}

func TestPairingAndGroupMentionPolicy(t *testing.T) {
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok", "expire": 3600})
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if c, ok := body["content"].(string); ok {
			sent = append(sent, c)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
	}))
	defer srv.Close()

	store := pairing.NewStore(filepath.Join(t.TempDir(), "pairing.json"))
	b := bus.NewMessageBus(8)
	ch, err := New(Config{
		Enabled:     true,
		AppID:       "cli_1",
		AppSecret:   "sec_1",
		APIBase:     srv.URL,
		GroupPolicy: GroupPolicyMention,
	}, channels.Deps{Name: Name, Bus: b}, Options{Pairing: store, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}

	// Unapproved DM sender gets a pairing code.
	dmEvent := `{"header":{"event_id":"e1","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou_bob"},"sender_type":"user"},"message":{"message_id":"om_2","chat_id":"oc_dm","chat_type":"p2p","message_type":"text","content":"{\"text\":\"hello\"}"}}}`
	ch.handleEvent(context.Background(), []byte(dmEvent))
	if len(sent) != 1 || !strings.Contains(sent[0], "pairing approve") {
		t.Fatalf("expected pairing reply, got %v", sent)
	}

	// Group message without mention is ignored even for allowed sender.
	ch.allow["ou_bob"] = true
	groupNoMention := `{"header":{"event_id":"e2","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou_bob"},"sender_type":"user"},"message":{"message_id":"om_3","chat_id":"oc_grp","chat_type":"group","message_type":"text","content":"{\"text\":\"casual chat\"}"}}}`
	ch.handleEvent(context.Background(), []byte(groupNoMention))
	if b.InboundLen() != 0 {
		t.Fatalf("expected unmentioned group message to be dropped")
	}

	// Group message with mention strips @_user_1 and publishes.
	groupMention := `{"header":{"event_id":"e3","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou_bob"},"sender_type":"user"},"message":{"message_id":"om_4","chat_id":"oc_grp","chat_type":"group","message_type":"text","content":"{\"text\":\"@_user_1 summarize this\"}","mentions":[{"key":"@_user_1","name":"Wally"}]}}}`
	ch.handleEvent(context.Background(), []byte(groupMention))
	if b.InboundLen() != 1 {
		t.Fatalf("expected mentioned group message to be published")
	}
	in, _ := b.ConsumeInbound(context.Background())
	if in.Content != "summarize this" {
		t.Errorf("in.Content = %q, want %q", in.Content, "summarize this")
	}
}

type fakeTranscriber struct {
	text string
}

func (f fakeTranscriber) Transcribe(context.Context, string, []byte) (string, error) {
	return f.text, nil
}

func makeTinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestInboundMediaFilesAudioAndReplyContext(t *testing.T) {
	pngBytes := makeTinyPNG(t)
	pdfBytes := []byte("%PDF-1.4\nhello")
	audBytes := []byte("OggS\x00audio")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok", "expire": 3600})
		case strings.HasSuffix(r.URL.Path, "/reactions"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"reaction_id": "rx_t"}})
		case strings.Contains(r.URL.Path, "/reactions/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
		case r.URL.Path == "/open-apis/im/v1/messages/om_img/resources/img_key_1" && r.URL.Query().Get("type") == "image":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case r.URL.Path == "/open-apis/im/v1/messages/om_post/resources/img_post_1" && r.URL.Query().Get("type") == "image":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case r.URL.Path == "/open-apis/im/v1/messages/om_file/resources/file_key_1" && r.URL.Query().Get("type") == "file":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(pdfBytes)
		case r.URL.Path == "/open-apis/im/v1/messages/om_aud/resources/aud_key_1" && r.URL.Query().Get("type") == "file":
			w.Header().Set("Content-Type", "audio/ogg")
			_, _ = w.Write(audBytes)
		case r.URL.Path == "/open-apis/im/v1/messages/om_parent":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"items": []map[string]any{{
						"msg_type": "text",
						"body":     map[string]any{"content": `{"text":"Original question"}`},
					}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ws := t.TempDir()
	b := bus.NewMessageBus(8)
	ch, err := New(Config{
		Enabled:     true,
		AppID:       "cli_1",
		AppSecret:   "sec_1",
		AllowFrom:   []string{"ou_alice"},
		APIBase:     srv.URL,
		GroupPolicy: GroupPolicyOpen,
	}, channels.Deps{Name: Name, Bus: b}, Options{
		HTTPClient:  srv.Client(),
		Workspace:   ws,
		Transcriber: fakeTranscriber{text: "hello from voice"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ch.Stop(context.Background()) }()

	ctx := context.Background()

	// 1. Standalone image -> downloaded to media/feishu/img_key_1.png and attached on Media.
	ch.handleEvent(ctx, []byte(`{"header":{"event_id":"m1","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou_alice"},"sender_type":"user"},"message":{"message_id":"om_img","chat_id":"oc_1","chat_type":"p2p","message_type":"image","content":"{\"image_key\":\"img_key_1\"}"}}}`))
	in, err := b.ConsumeInbound(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Media) != 1 || in.Media[0] != "media/feishu/img_key_1.png" {
		t.Fatalf("image media = %v", in.Media)
	}
	if got, err := os.ReadFile(filepath.Join(ws, in.Media[0])); err != nil || !bytes.Equal(got, pngBytes) {
		t.Fatalf("saved image mismatch: err=%v", err)
	}

	// 2. Rich-text post with embedded image -> text + Media.
	ch.handleEvent(ctx, []byte(`{"header":{"event_id":"m2","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou_alice"},"sender_type":"user"},"message":{"message_id":"om_post","chat_id":"oc_1","chat_type":"p2p","message_type":"post","content":"{\"title\":\"Check\",\"content\":[[{\"tag\":\"text\",\"text\":\"See photo\"},{\"tag\":\"img\",\"image_key\":\"img_post_1\"}]]}"}}}`))
	in, _ = b.ConsumeInbound(ctx)
	if in.Content != "Check\nSee photo" || len(in.Media) != 1 || in.Media[0] != "media/feishu/img_post_1.png" {
		t.Fatalf("post inbound = content:%q media:%v", in.Content, in.Media)
	}

	// 3. File attachment -> saved with sanitized extension and referenced as [file: ...].
	ch.handleEvent(ctx, []byte(`{"header":{"event_id":"m3","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou_alice"},"sender_type":"user"},"message":{"message_id":"om_file","chat_id":"oc_1","chat_type":"p2p","message_type":"file","content":"{\"file_key\":\"file_key_1\",\"file_name\":\"report.pdf\"}"}}}`))
	in, _ = b.ConsumeInbound(ctx)
	if in.Content != "[file: media/feishu/file_key_1.pdf]" {
		t.Fatalf("file content = %q", in.Content)
	}
	if got, err := os.ReadFile(filepath.Join(ws, "media/feishu/file_key_1.pdf")); err != nil || !bytes.Equal(got, pdfBytes) {
		t.Fatalf("saved pdf mismatch: err=%v", err)
	}

	// 4. Audio attachment -> saved and transcribed.
	ch.handleEvent(ctx, []byte(`{"header":{"event_id":"m4","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou_alice"},"sender_type":"user"},"message":{"message_id":"om_aud","chat_id":"oc_1","chat_type":"p2p","message_type":"audio","content":"{\"file_key\":\"aud_key_1\"}"}}}`))
	in, _ = b.ConsumeInbound(ctx)
	if !strings.Contains(in.Content, "[voice transcript] hello from voice") || !strings.Contains(in.Content, "[audio: media/feishu/aud_key_1.ogg]") {
		t.Fatalf("audio content = %q", in.Content)
	}

	// 5. Quoted reply (parent_id) -> prepends [Replying to: ...].
	ch.handleEvent(ctx, []byte(`{"header":{"event_id":"m5","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_id":{"open_id":"ou_alice"},"sender_type":"user"},"message":{"message_id":"om_rep","parent_id":"om_parent","chat_id":"oc_1","chat_type":"p2p","message_type":"text","content":"{\"text\":\"Follow up\"}"}}}`))
	in, _ = b.ConsumeInbound(ctx)
	if in.Content != "[Replying to: Original question]\n\nFollow up" {
		t.Fatalf("quoted content = %q", in.Content)
	}
}

func TestOutboundMediaUploadAndSSRF(t *testing.T) {
	var mu sync.Mutex
	var uploadedImages []string
	var uploadedFiles []struct{ fileType, fileName string }
	var sentMsgs []map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok", "expire": 3600})
		case "/open-apis/im/v1/images":
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				t.Errorf("ParseMultipartForm image: %v", err)
			}
			_, hdr, err := r.FormFile("image")
			if err != nil {
				t.Errorf("FormFile image: %v", err)
			} else {
				mu.Lock()
				uploadedImages = append(uploadedImages, hdr.Filename)
				mu.Unlock()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"image_key": "img_up_1"}})
		case "/open-apis/im/v1/files":
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				t.Errorf("ParseMultipartForm file: %v", err)
			}
			mu.Lock()
			uploadedFiles = append(uploadedFiles, struct{ fileType, fileName string }{
				fileType: r.FormValue("file_type"),
				fileName: r.FormValue("file_name"),
			})
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"file_key": "file_up_1"}})
		default:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sentMsgs = append(sentMsgs, body)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
		}
	}))
	defer srv.Close()

	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "chart.png"), makeTinyPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "summary.pdf"), []byte("%PDF-1.4"), 0o600); err != nil {
		t.Fatal(err)
	}

	b := bus.NewMessageBus(4)
	ch, err := New(Config{
		Enabled:     true,
		AppID:       "cli_1",
		AppSecret:   "sec_1",
		APIBase:     srv.URL,
		GroupPolicy: GroupPolicyMention,
	}, channels.Deps{Name: Name, Bus: b}, Options{
		HTTPClient: srv.Client(),
		Workspace:  ws,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Send both an image and a PDF alongside Markdown text.
	if err := ch.Send(context.Background(), bus.OutboundMessage{
		Channel: Name,
		ChatID:  "oc_chat",
		Content: "Here are the files.",
		Media:   []string{"chart.png", "summary.pdf"},
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(uploadedImages) != 1 || uploadedImages[0] != "chart.png" {
		t.Errorf("uploadedImages = %v", uploadedImages)
	}
	if len(uploadedFiles) != 1 || uploadedFiles[0].fileType != "pdf" || uploadedFiles[0].fileName != "summary.pdf" {
		t.Errorf("uploadedFiles = %+v", uploadedFiles)
	}
	if len(sentMsgs) != 3 {
		t.Fatalf("sentMsgs = %d, want 3 (image, file, card): %+v", len(sentMsgs), sentMsgs)
	}
	if sentMsgs[0]["msg_type"] != "image" || sentMsgs[1]["msg_type"] != "file" || sentMsgs[2]["msg_type"] != "interactive" {
		t.Errorf("msg_types = %v, %v, %v", sentMsgs[0]["msg_type"], sentMsgs[1]["msg_type"], sentMsgs[2]["msg_type"])
	}

	// Loopback HTTP URL is blocked by the default SSRF policy and fails permanently when sent alone.
	err = ch.Send(context.Background(), bus.OutboundMessage{
		Channel: Name,
		ChatID:  "oc_chat",
		Media:   []string{"http://127.0.0.1:9999/secret.png"},
	})
	if err == nil || !channels.IsPermanent(err) {
		t.Errorf("expected permanent SSRF error, got %v", err)
	}
}

func TestStreamingCardsLifecycle(t *testing.T) {
	var mu sync.Mutex
	type reqLog struct {
		method  string
		path    string
		content string
	}
	var reqs []reqLog
	failPatch := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok", "expire": 3600})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages"):
			var body struct {
				Content string `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			reqs = append(reqs, reqLog{method: r.Method, path: r.URL.Path, content: body.Content})
			n := len(reqs)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"message_id": "om_stream_" + string(rune('0'+n))}})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/"):
			var body struct {
				Content string `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			fail := failPatch
			if !fail {
				reqs = append(reqs, reqLog{method: r.Method, path: r.URL.Path, content: body.Content})
			}
			mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 500, "msg": "patch failed"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	b := bus.NewMessageBus(8)
	ch, err := New(Config{
		Enabled:        true,
		AppID:          "cli_1",
		AppSecret:      "sec_1",
		APIBase:        srv.URL,
		GroupPolicy:    GroupPolicyMention,
		ReplyToMessage: true,
	}, channels.Deps{Name: Name, Bus: b}, Options{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ch.streamInterval = 15 * time.Millisecond
	ctx := context.Background()

	// 1. Tool progress creates the initial streaming card via /reply.
	if err := ch.Send(ctx, bus.OutboundMessage{
		Channel: Name,
		ChatID:  "oc_1",
		Content: "$ go test ./...",
		Metadata: map[string]any{
			"message_id":      "om_user_1",
			bus.MetaProgress:  true,
			bus.MetaToolEvent: bus.ToolEvent{Hint: "$ go test ./..."},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Deltas stream in and patch the same message after the throttle interval.
	time.Sleep(20 * time.Millisecond)
	if err := ch.Send(ctx, bus.OutboundMessage{
		Channel:  Name,
		ChatID:   "oc_1",
		Content:  "All tests ",
		Metadata: map[string]any{bus.MetaDelta: true},
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := ch.Send(ctx, bus.OutboundMessage{
		Channel:  Name,
		ChatID:   "oc_1",
		Content:  "passed!",
		Metadata: map[string]any{bus.MetaDelta: true},
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Final reply patches the streaming card cleanly with no cursor or status line.
	if err := ch.Send(ctx, bus.OutboundMessage{
		Channel: Name,
		ChatID:  "oc_1",
		Content: "All tests passed!",
		Metadata: map[string]any{
			"message_id":         "om_user_1",
			bus.MetaContextUsage: bus.ContextUsage{ContextTokens: 100, ContextWindow: 1000},
		},
	}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	if len(reqs) != 4 {
		t.Fatalf("reqs = %d, want 4 (1 POST + 3 PATCH): %+v", len(reqs), reqs)
	}
	if reqs[0].method != http.MethodPost || reqs[0].path != "/open-apis/im/v1/messages/om_user_1/reply" || !strings.Contains(reqs[0].content, "⏳ $ go test ./...") || !strings.Contains(reqs[0].content, `"update_multi":true`) {
		t.Errorf("req[0] = %+v", reqs[0])
	}
	if reqs[1].method != http.MethodPatch || reqs[1].path != "/open-apis/im/v1/messages/om_stream_1" || !strings.Contains(reqs[1].content, "All tests ▌") {
		t.Errorf("req[1] = %+v", reqs[1])
	}
	if reqs[3].method != http.MethodPatch || reqs[3].path != "/open-apis/im/v1/messages/om_stream_1" || !strings.Contains(reqs[3].content, "All tests passed!") || strings.Contains(reqs[3].content, "▌") || strings.Contains(reqs[3].content, "⏳") {
		t.Errorf("req[3] (final) = %+v", reqs[3])
	}

	// 4. Fallback: if final PATCH fails, Send posts a fresh card so the reply is never lost.
	reqs = nil
	failPatch = true
	mu.Unlock()

	if err := ch.Send(ctx, bus.OutboundMessage{
		Channel:  Name,
		ChatID:   "oc_2",
		Content:  "Working...",
		Metadata: map[string]any{bus.MetaDelta: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ch.Send(ctx, bus.OutboundMessage{
		Channel: Name,
		ChatID:  "oc_2",
		Content: "Final fallback reply",
	}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 2 || reqs[1].method != http.MethodPost || !strings.Contains(reqs[1].content, "Final fallback reply") {
		t.Fatalf("fallback reqs = %+v", reqs)
	}
}

func TestInteractiveButtonsAndCardActionCallback(t *testing.T) {
	var mu sync.Mutex
	var postedCards []string
	patchedCh := make(chan string, 2)
	ackCh := make(chan wsFrame, 2)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "tok", "expire": 3600})
		case r.URL.Path == "/callback/ws/endpoint":
			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?service_id=3"
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"URL": wsURL, "ClientConfig": map[string]any{"PingInterval": 60}}})
		case r.URL.Path == "/ws":
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			// Push an authorized card.action.trigger click, then an unauthorized one.
			frames := []wsFrame{
				{
					SeqID: 1, Service: 3, Method: frameMethodData,
					Headers: []frameHeader{
						{Key: headerType, Value: msgTypeCard},
						{Key: headerMessageID, Value: "cb-1"},
						{Key: headerSum, Value: "1"},
						{Key: headerSeq, Value: "0"},
					},
					Payload: []byte(`{"header":{"event_id":"ce-1","event_type":"card.action.trigger"},"event":{"operator":{"open_id":"ou_alice"},"action":{"tag":"button","value":{"label":"Approve"}},"context":{"open_message_id":"om_btn_1","open_chat_id":"oc_chat1"}}}`),
				},
				{
					SeqID: 2, Service: 3, Method: frameMethodData,
					Headers: []frameHeader{
						{Key: headerType, Value: msgTypeCard},
						{Key: headerMessageID, Value: "cb-2"},
						{Key: headerSum, Value: "1"},
						{Key: headerSeq, Value: "0"},
					},
					Payload: []byte(`{"header":{"event_id":"ce-2","event_type":"card.action.trigger"},"event":{"operator":{"open_id":"ou_stranger"},"action":{"tag":"button","value":{"label":"Approve"}},"context":{"open_message_id":"om_btn_1","open_chat_id":"oc_chat1"}}}`),
				},
			}
			for _, f := range frames {
				if err := conn.Write(r.Context(), websocket.MessageBinary, encodeFrame(f)); err != nil {
					return
				}
				_, rawAck, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				if ack, decErr := decodeFrame(rawAck); decErr == nil {
					ackCh <- ack
				}
			}
			<-r.Context().Done()
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages"):
			var body struct {
				Content string `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			postedCards = append(postedCards, body.Content)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"message_id": "om_btn_1"}})
		case r.Method == http.MethodPatch && r.URL.Path == "/open-apis/im/v1/messages/om_btn_1":
			var body struct {
				Content string `json:"content"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			patchedCh <- body.Content
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	b := bus.NewMessageBus(8)
	ch, err := New(Config{
		Enabled:     true,
		AppID:       "cli_1",
		AppSecret:   "sec_1",
		AllowFrom:   []string{"ou_alice"},
		APIBase:     srv.URL,
		GroupPolicy: GroupPolicyMention,
	}, channels.Deps{Name: Name, Bus: b}, Options{HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Send an approval button card first so its body is cached under om_btn_1.
	if err := ch.Send(ctx, bus.OutboundMessage{
		Channel: Name,
		ChatID:  "oc_chat1",
		Content: "Approve `exec` command `rm -rf /tmp/foo`?",
		Buttons: [][]string{{"Approve", "Always (session)", "Deny"}},
	}); err != nil {
		t.Fatalf("Send buttons: %v", err)
	}
	mu.Lock()
	if len(postedCards) != 1 {
		t.Fatalf("postedCards = %d, want 1", len(postedCards))
	}
	cardJSON := postedCards[0]
	mu.Unlock()
	for _, want := range []string{`"schema":"2.0"`, `"tag":"column_set"`, `"type":"primary"`, `"type":"danger"`, `"type":"callback"`, `"label":"Approve"`} {
		if !strings.Contains(cardJSON, want) {
			t.Errorf("button card missing %q:\n%s", want, cardJSON)
		}
	}

	// Start WebSocket to receive card.action.trigger callbacks.
	if err := ch.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = ch.Stop(context.Background()) }()

	// Authorized click -> inbound message with button label + info toast ACK + card PATCHed.
	in, err := b.ConsumeInbound(ctx)
	if err != nil {
		t.Fatalf("ConsumeInbound: %v", err)
	}
	if in.SenderID != "ou_alice" || in.ChatID != "oc_chat1" || in.Content != "Approve" || in.Metadata["is_callback"] != true {
		t.Errorf("inbound callback = %+v", in)
	}

	ack1 := <-ackCh
	var resp1 wsCardAckResponse
	if err := json.Unmarshal(ack1.Payload, &resp1); err != nil || resp1.Code != 200 || !strings.Contains(string(resp1.Data), `"Selected: Approve"`) {
		t.Errorf("ack1 = %s, parsed = %+v (data=%q)", ack1.Payload, resp1, string(resp1.Data))
	}

	select {
	case patched := <-patchedCh:
		if !strings.Contains(patched, "✓ **Approve**") || strings.Contains(patched, `"tag":"button"`) {
			t.Errorf("patched clicked card = %s", patched)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for clicked card patch")
	}

	// Unauthorized click -> warning toast ACK and no inbound message.
	ack2 := <-ackCh
	var resp2 wsCardAckResponse
	if err := json.Unmarshal(ack2.Payload, &resp2); err != nil || resp2.Code != 200 || !strings.Contains(string(resp2.Data), `"Not authorized"`) {
		t.Errorf("ack2 = %s, parsed = %+v (data=%q)", ack2.Payload, resp2, string(resp2.Data))
	}
	if b.InboundLen() != 0 {
		t.Errorf("unauthorized click published inbound message")
	}
}
