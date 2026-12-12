package langfuse

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yedamao/wally/internal/providers"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type capturedRequest struct {
	URL     string
	Headers http.Header
	Payload exportTraceRequest
}

type fakeCollector struct {
	mu       sync.Mutex
	requests []capturedRequest
	spans    []otlpSpan
	status   func(attempt int) int
	attempts atomic.Int32
}

func (c *fakeCollector) client() *http.Client {
	return &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			n := int(c.attempts.Add(1))
			code := http.StatusOK
			if c.status != nil {
				code = c.status(n)
			}
			body, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			if code >= 200 && code < 300 {
				var parsed exportTraceRequest
				if err := json.Unmarshal(body, &parsed); err != nil {
					return nil, err
				}
				c.mu.Lock()
				c.requests = append(c.requests, capturedRequest{
					URL:     req.URL.String(),
					Headers: req.Header.Clone(),
					Payload: parsed,
				})
				for _, rs := range parsed.ResourceSpans {
					for _, ss := range rs.ScopeSpans {
						c.spans = append(c.spans, ss.Spans...)
					}
				}
				c.mu.Unlock()
			}
			return &http.Response{
				StatusCode: code,
				Body:       io.NopCloser(strings.NewReader(`{}`)),
				Header:     http.Header{"Content-Type": []string{"application/json"}},
			}, nil
		}),
	}
}

func (c *fakeCollector) allSpans() []otlpSpan {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]otlpSpan, len(c.spans))
	copy(out, c.spans)
	return out
}

func attrMap(attrs []otlpKeyValue) map[string]otlpAnyValue {
	m := make(map[string]otlpAnyValue, len(attrs))
	for _, kv := range attrs {
		m[kv.Key] = kv.Value
	}
	return m
}

func strVal(m map[string]otlpAnyValue, key string) string {
	v, ok := m[key]
	if !ok || v.StringValue == nil {
		return ""
	}
	return *v.StringValue
}

func TestNewValidation(t *testing.T) {
	if _, err := New(Config{PublicKey: "pk", SecretKey: "sk", Host: "ftp://bad"}); err == nil {
		t.Error("expected error for non-http host")
	}
	if _, err := New(Config{SecretKey: "sk"}); err == nil {
		t.Error("expected error for missing publicKey")
	}
	if _, err := New(Config{PublicKey: "pk"}); err == nil {
		t.Error("expected error for missing secretKey")
	}
}

func TestNilTracerAndSpanAreNoOps(t *testing.T) {
	var tr *Tracer
	ctx := context.Background()
	ctx2, sp := tr.StartTrace(ctx, TraceOptions{Name: "test"})
	if ctx2 != ctx || sp != nil {
		t.Fatalf("nil tracer StartTrace = (%v, %v)", ctx2, sp)
	}
	sp.SetInput("in")
	sp.SetOutput("out")
	sp.SetModel("m")
	sp.SetUsage(1, 2)
	sp.RecordError(errors.New("boom"))
	sp.End()
	if err := tr.Flush(ctx); err != nil {
		t.Errorf("nil Flush = %v", err)
	}
	if err := tr.Close(ctx); err != nil {
		t.Errorf("nil Close = %v", err)
	}
}

func TestTraceHierarchyAndOTLPHeaders(t *testing.T) {
	col := &fakeCollector{}
	tr, err := New(Config{
		Host:          "https://langfuse.example.com/",
		PublicKey:     "pk-lf-test",
		SecretKey:     "sk-lf-test",
		Environment:   "production",
		Release:       "0.2.0",
		FlushInterval: time.Hour,
		HTTPClient:    col.client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rootCtx, root := tr.StartTrace(context.Background(), TraceOptions{
		Name:            "wally.turn",
		ObservationType: TypeAgent,
		SessionID:       "telegram:42",
		UserID:          "user-7",
		Input:           "hello world",
		Tags:            []string{"telegram", "telegram", "  "},
		Metadata:        map[string]any{"channel": "telegram"},
	})
	childCtx, child := tr.StartSpan(rootCtx, "read_file", TypeTool)
	child.SetInput(json.RawMessage(`{"path":"notes.md"}`))
	child.SetOutput("file body")
	child.End()

	// Nested StartTrace keeps the same traceId and nests under childCtx.
	_, nested := tr.StartTrace(childCtx, TraceOptions{Name: "nested.agent"})
	nested.End()

	root.SetOutput("done")
	root.End()

	if err := tr.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Idempotent Close.
	if err := tr.Close(context.Background()); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	if len(col.requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(col.requests))
	}
	req := col.requests[0]
	if req.URL != "https://langfuse.example.com/api/public/otel/v1/traces" {
		t.Errorf("URL = %q", req.URL)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk-lf-test:sk-lf-test"))
	if got := req.Headers.Get("Authorization"); got != wantAuth {
		t.Errorf("Authorization = %q, want %q", got, wantAuth)
	}
	if got := req.Headers.Get(ingestionVersionHdr); got != "4" {
		t.Errorf("%s = %q, want 4", ingestionVersionHdr, got)
	}
	if got := req.Headers.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}

	resAttrs := attrMap(req.Payload.ResourceSpans[0].Resource.Attributes)
	if strVal(resAttrs, "service.name") != "wally" ||
		strVal(resAttrs, "langfuse.environment") != "production" ||
		strVal(resAttrs, "langfuse.release") != "0.2.0" {
		t.Errorf("resource attrs = %#v", resAttrs)
	}

	spans := col.allSpans()
	if len(spans) != 3 {
		t.Fatalf("spans = %d, want 3", len(spans))
	}
	byName := map[string]otlpSpan{}
	for _, sp := range spans {
		byName[sp.Name] = sp
	}
	rootSpan := byName["wally.turn"]
	toolSpan := byName["read_file"]
	nestedSpan := byName["nested.agent"]

	if len(rootSpan.TraceID) != 32 || len(rootSpan.SpanID) != 16 || rootSpan.ParentSpanID != "" {
		t.Errorf("bad root IDs: trace=%q span=%q parent=%q", rootSpan.TraceID, rootSpan.SpanID, rootSpan.ParentSpanID)
	}
	if toolSpan.TraceID != rootSpan.TraceID || toolSpan.ParentSpanID != rootSpan.SpanID {
		t.Errorf("tool span not parented to root: %+v", toolSpan)
	}
	if nestedSpan.TraceID != rootSpan.TraceID || nestedSpan.ParentSpanID != toolSpan.SpanID {
		t.Errorf("nested span not parented to tool: %+v", nestedSpan)
	}

	ra := attrMap(rootSpan.Attributes)
	if strVal(ra, "langfuse.trace.name") != "wally.turn" ||
		strVal(ra, "langfuse.session.id") != "telegram:42" ||
		strVal(ra, "langfuse.user.id") != "user-7" ||
		strVal(ra, "langfuse.trace.input") != "hello world" ||
		strVal(ra, "langfuse.trace.output") != "done" ||
		strVal(ra, "langfuse.observation.type") != TypeAgent {
		t.Errorf("unexpected root attrs: %#v", ra)
	}
	if tags := ra["langfuse.trace.tags"].ArrayValue; tags == nil || len(tags.Values) != 1 || *tags.Values[0].StringValue != "telegram" {
		t.Errorf("tags = %#v, want [telegram]", tags)
	}

	ta := attrMap(toolSpan.Attributes)
	if strVal(ta, "langfuse.observation.type") != TypeTool ||
		strVal(ta, "langfuse.session.id") != "telegram:42" ||
		strVal(ta, "langfuse.observation.input") != `{"path":"notes.md"}` ||
		strVal(ta, "langfuse.observation.output") != "file body" {
		t.Errorf("unexpected tool attrs: %#v", ta)
	}
}

type stubProvider struct {
	name string
	chat func(context.Context, providers.ChatRequest) (*providers.ChatResponse, error)
}

func (s *stubProvider) Name() string { return s.name }
func (s *stubProvider) Chat(ctx context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	return s.chat(ctx, req)
}

func TestWrapProviderStreamingAndUsage(t *testing.T) {
	col := &fakeCollector{}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var tick atomic.Int64
	tr, err := New(Config{
		Host:          "https://langfuse.example.com",
		PublicKey:     "pk",
		SecretKey:     "sk",
		FlushInterval: time.Hour,
		HTTPClient:    col.client(),
		Now: func() time.Time {
			return now.Add(time.Duration(tick.Add(1)) * 100 * time.Millisecond)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	p := WrapProvider(tr, &stubProvider{
		name: "anthropic",
		chat: func(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
			if req.OnThinking != nil {
				req.OnThinking("hmm")
			}
			if req.OnDelta != nil {
				req.OnDelta("hi ")
				req.OnDelta("there")
			}
			return &providers.ChatResponse{
				Content:      "hi there",
				FinishReason: providers.FinishStop,
				Usage:        providers.Usage{InputTokens: 120, OutputTokens: 30},
			}, nil
		},
	}, "claude-opus-4-5", 4096)

	var gotDeltas, gotThinking strings.Builder
	temp := 0.2
	resp, err := p.Chat(context.Background(), providers.ChatRequest{
		Messages: []providers.Message{
			{
				Role:    providers.RoleUser,
				Content: "describe image",
				Media:   []string{"photo.png"},
				Parts:   []providers.Part{{Image: &providers.Image{MediaType: "image/png", Data: "HUGE_BASE64_DATA"}}},
			},
		},
		Temperature: &temp,
		OnDelta:     func(d string) { gotDeltas.WriteString(d) },
		OnThinking:  func(d string) { gotThinking.WriteString(d) },
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "hi there" || gotDeltas.String() != "hi there" || gotThinking.String() != "hmm" {
		t.Fatalf("stream callbacks broken: resp=%q deltas=%q thinking=%q", resp.Content, gotDeltas.String(), gotThinking.String())
	}
	if err := tr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	spans := col.allSpans()
	if len(spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(spans))
	}
	a := attrMap(spans[0].Attributes)
	if strVal(a, "langfuse.observation.type") != TypeGeneration {
		t.Errorf("type = %q", strVal(a, "langfuse.observation.type"))
	}
	if strVal(a, "langfuse.observation.model.name") != "claude-opus-4-5" {
		t.Errorf("model = %q", strVal(a, "langfuse.observation.model.name"))
	}
	if strVal(a, "gen_ai.system") != "anthropic" || strVal(a, "gen_ai.operation.name") != "chat" {
		t.Errorf("gen_ai attrs = %#v", a)
	}
	if strVal(a, "langfuse.observation.completion_start_time") == "" {
		t.Error("expected completion_start_time for streamed response")
	}
	if strings.Contains(strVal(a, "langfuse.observation.input"), "HUGE_BASE64_DATA") {
		t.Error("input should not include raw base64 image Parts")
	}
	if !strings.Contains(strVal(a, "langfuse.observation.input"), "photo.png") {
		t.Error("input should retain media path reference")
	}
	var usage map[string]int
	if err := json.Unmarshal([]byte(strVal(a, "langfuse.observation.usage_details")), &usage); err != nil {
		t.Fatalf("usage_details JSON: %v", err)
	}
	if usage["input"] != 120 || usage["output"] != 30 || usage["total"] != 150 {
		t.Errorf("usage = %#v", usage)
	}
	if a["gen_ai.usage.input_tokens"].IntValue == nil || *a["gen_ai.usage.input_tokens"].IntValue != "120" {
		t.Errorf("gen_ai.usage.input_tokens = %#v", a["gen_ai.usage.input_tokens"])
	}
}

func TestWrapProviderRecordsErrors(t *testing.T) {
	col := &fakeCollector{}
	tr, err := New(Config{
		Host:          "https://langfuse.example.com",
		PublicKey:     "pk",
		SecretKey:     "sk",
		FlushInterval: time.Hour,
		HTTPClient:    col.client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p := WrapProvider(tr, &stubProvider{
		name: "openai",
		chat: func(context.Context, providers.ChatRequest) (*providers.ChatResponse, error) {
			return nil, errors.New("rate limit exceeded")
		},
	}, "gpt-4o", 0)

	if _, err := p.Chat(context.Background(), providers.ChatRequest{}); err == nil {
		t.Fatal("expected error")
	}
	if err := tr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	spans := col.allSpans()
	if len(spans) != 1 {
		t.Fatalf("spans = %d", len(spans))
	}
	a := attrMap(spans[0].Attributes)
	if strVal(a, "langfuse.observation.level") != LevelError ||
		!strings.Contains(strVal(a, "langfuse.observation.status_message"), "rate limit exceeded") ||
		spans[0].Status == nil || spans[0].Status.Code != statusCodeError {
		t.Errorf("error span not marked failed: attrs=%#v status=%+v", a, spans[0].Status)
	}
}

func TestRetryTransientAndDoNotRetryClientErrors(t *testing.T) {
	t.Run("retries 503 then succeeds", func(t *testing.T) {
		col := &fakeCollector{
			status: func(attempt int) int {
				if attempt == 1 {
					return http.StatusServiceUnavailable
				}
				return http.StatusOK
			},
		}
		tr, err := New(Config{
			Host:          "https://langfuse.example.com",
			PublicKey:     "pk",
			SecretKey:     "sk",
			FlushInterval: time.Hour,
			HTTPClient:    col.client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sp := tr.StartTrace(context.Background(), TraceOptions{Name: "retry-test"})
		sp.End()
		if err := tr.Flush(context.Background()); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		_ = tr.Close(context.Background())
		if got := col.attempts.Load(); got != 2 {
			t.Errorf("attempts = %d, want 2", got)
		}
		if len(col.allSpans()) != 1 {
			t.Errorf("spans = %d, want 1", len(col.allSpans()))
		}
	})

	t.Run("does not retry 401", func(t *testing.T) {
		col := &fakeCollector{
			status: func(int) int { return http.StatusUnauthorized },
		}
		tr, err := New(Config{
			Host:          "https://langfuse.example.com",
			PublicKey:     "pk",
			SecretKey:     "sk",
			FlushInterval: time.Hour,
			HTTPClient:    col.client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, sp := tr.StartTrace(context.Background(), TraceOptions{Name: "auth-fail"})
		sp.End()
		if err := tr.Flush(context.Background()); err == nil {
			t.Error("expected Flush error on 401")
		}
		_ = tr.Close(context.Background())
		if got := col.attempts.Load(); got != 1 {
			t.Errorf("attempts = %d, want 1 (no retries on 401)", got)
		}
	})
}

func TestTruncateStringUTF8Safe(t *testing.T) {
	// Multi-byte UTF-8 characters ("你好世界").
	s := strings.Repeat("你", 10)
	got := truncateString(s, 20)
	if len(got) > 20 {
		t.Errorf("len = %d > 20", len(got))
	}
	if !strings.HasSuffix(got, "...(truncated)") {
		t.Errorf("got = %q", got)
	}
}
