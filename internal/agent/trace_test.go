package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yedamao/wally/internal/bus"
	"github.com/yedamao/wally/internal/langfuse"
	"github.com/yedamao/wally/internal/providers"
	"github.com/yedamao/wally/internal/session"
	"github.com/yedamao/wally/internal/tools"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type capturedSpan struct {
	TraceID      string `json:"traceId"`
	SpanID       string `json:"spanId"`
	ParentSpanID string `json:"parentSpanId"`
	Name         string `json:"name"`
	Attributes   []struct {
		Key   string `json:"key"`
		Value struct {
			StringValue *string `json:"stringValue"`
		} `json:"value"`
	} `json:"attributes"`
}

func (s capturedSpan) attr(key string) string {
	for _, a := range s.Attributes {
		if a.Key == key && a.Value.StringValue != nil {
			return *a.Value.StringValue
		}
	}
	return ""
}

type spanCapture struct {
	mu    sync.Mutex
	spans []capturedSpan
}

func (c *spanCapture) newTracer(t *testing.T) *langfuse.Tracer {
	t.Helper()
	tr, err := langfuse.New(langfuse.Config{
		Host:          "https://langfuse.test",
		PublicKey:     "pk-test",
		SecretKey:     "sk-test",
		FlushInterval: time.Hour,
		HTTPClient: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			var req struct {
				ResourceSpans []struct {
					ScopeSpans []struct {
						Spans []capturedSpan `json:"spans"`
					} `json:"scopeSpans"`
				} `json:"resourceSpans"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				return nil, err
			}
			c.mu.Lock()
			for _, rs := range req.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					c.spans = append(c.spans, ss.Spans...)
				}
			}
			c.mu.Unlock()
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})},
	})
	if err != nil {
		t.Fatalf("langfuse.New: %v", err)
	}
	return tr
}

type funcTool struct {
	name     string
	readOnly bool
	exec     func(context.Context, json.RawMessage) tools.Result
}

func (f funcTool) Name() string               { return f.name }
func (f funcTool) Description() string        { return f.name }
func (f funcTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (f funcTool) ReadOnly() bool             { return f.readOnly }
func (f funcTool) Execute(ctx context.Context, args json.RawMessage) tools.Result {
	return f.exec(ctx, args)
}

type seqProvider struct {
	mu      sync.Mutex
	replies []*providers.ChatResponse
}

func (p *seqProvider) Name() string { return "fake" }
func (p *seqProvider) Chat(_ context.Context, _ providers.ChatRequest) (*providers.ChatResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.replies[0]
	p.replies = p.replies[1:]
	return r, nil
}

func TestLoopTurnExportsTraceGenerationsAndToolSpans(t *testing.T) {
	cap := &spanCapture{}
	tr := cap.newTracer(t)

	reg := tools.NewRegistry()
	_ = reg.Register(funcTool{
		name:     "lookup_a",
		readOnly: true,
		exec:     func(context.Context, json.RawMessage) tools.Result { return tools.Result{Content: "value-a"} },
	})
	_ = reg.Register(funcTool{
		name:     "lookup_b",
		readOnly: true,
		exec:     func(context.Context, json.RawMessage) tools.Result { return tools.Errorf("missing key") },
	})

	rawProv := &seqProvider{replies: []*providers.ChatResponse{
		{
			FinishReason: providers.FinishToolCalls,
			ToolCalls: []providers.ToolCall{
				{ID: "call_1", Name: "lookup_a", Arguments: json.RawMessage(`{"k":"a"}`)},
				{ID: "call_2", Name: "lookup_b", Arguments: json.RawMessage(`{"k":"b"}`)},
			},
			Usage: providers.Usage{InputTokens: 50, OutputTokens: 20},
		},
		{
			Content:      "all done",
			FinishReason: providers.FinishStop,
			Usage:        providers.Usage{InputTokens: 80, OutputTokens: 10},
		},
	}}
	prov := langfuse.WrapProvider(tr, rawProv, "test-model", 1024)

	ws := t.TempDir()
	store := session.NewJSONLStore(t.TempDir())
	loop, err := NewLoop(LoopConfig{
		Provider: prov,
		Tools:    reg,
		Sessions: session.NewManager(store),
		Context:  NewContextBuilder(ws),
		Tracer:   tr,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Built-in /help should emit no spans.
	if _, err := loop.Process(context.Background(), bus.InboundMessage{
		Channel: "cli", ChatID: "direct", SenderID: "u1", Content: "/help",
	}); err != nil {
		t.Fatal(err)
	}

	reply, err := loop.Process(context.Background(), bus.InboundMessage{
		Channel: "telegram", ChatID: "123", SenderID: "alice", Content: "check a and b",
	})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if reply.Content != "all done" {
		t.Fatalf("reply = %q", reply.Content)
	}
	if err := tr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Expect 1 turn + 2 generations + 2 tool spans = 5 spans in ONE trace.
	if len(cap.spans) != 5 {
		t.Fatalf("spans = %d, want 5: %+v", len(cap.spans), cap.spans)
	}
	var root capturedSpan
	byName := map[string][]capturedSpan{}
	for _, s := range cap.spans {
		byName[s.Name] = append(byName[s.Name], s)
		if s.ParentSpanID == "" {
			root = s
		}
	}
	if root.Name != "wally.turn" {
		t.Fatalf("root span = %q, want wally.turn", root.Name)
	}
	if root.attr("langfuse.session.id") != "telegram:123" ||
		root.attr("langfuse.user.id") != "alice" ||
		root.attr("langfuse.trace.input") != "check a and b" ||
		root.attr("langfuse.trace.output") != "all done" {
		t.Errorf("unexpected root attributes: %+v", root.Attributes)
	}
	for _, s := range cap.spans {
		if s.TraceID != root.TraceID {
			t.Errorf("span %q has traceId %q, want %q", s.Name, s.TraceID, root.TraceID)
		}
		if s.SpanID != root.SpanID && s.ParentSpanID != root.SpanID {
			t.Errorf("span %q parent = %q, want %q", s.Name, s.ParentSpanID, root.SpanID)
		}
	}
	if len(byName["fake.chat"]) != 2 {
		t.Errorf("generation spans = %d, want 2", len(byName["fake.chat"]))
	}
	if len(byName["lookup_a"]) != 1 || byName["lookup_a"][0].attr("langfuse.observation.output") != "value-a" {
		t.Errorf("lookup_a span = %+v", byName["lookup_a"])
	}
	if len(byName["lookup_b"]) != 1 || byName["lookup_b"][0].attr("langfuse.observation.level") != langfuse.LevelError {
		t.Errorf("lookup_b error span = %+v", byName["lookup_b"])
	}
}

func TestDreamRunExportsTraceAndToolSpan(t *testing.T) {
	cap := &spanCapture{}
	tr := cap.newTracer(t)

	reg := tools.NewRegistry()
	_ = reg.Register(funcTool{
		name: "write_memory",
		exec: func(context.Context, json.RawMessage) tools.Result { return tools.Result{Content: "saved"} },
	})
	rawProv := &seqProvider{replies: []*providers.ChatResponse{
		{
			FinishReason: providers.FinishToolCalls,
			ToolCalls:    []providers.ToolCall{{ID: "d1", Name: "write_memory", Arguments: json.RawMessage(`{"x":1}`)}},
		},
		{
			Content:      "dream complete",
			FinishReason: providers.FinishStop,
		},
	}}
	prov := langfuse.WrapProvider(tr, rawProv, "dream-model", 1024)

	run := DreamRun(NewRunner(prov), NewContextBuilder(t.TempDir()), RunSpec{Tracer: tr})
	out, err := run(context.Background(), "fold summaries", reg)
	if err != nil || !out.Completed {
		t.Fatalf("DreamRun = %+v, %v", out, err)
	}
	if err := tr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 1 dream root + 2 generations + 1 tool = 4 spans.
	if len(cap.spans) != 4 {
		t.Fatalf("spans = %d, want 4", len(cap.spans))
	}
	var foundDream bool
	for _, s := range cap.spans {
		if s.Name == "wally.dream" && s.ParentSpanID == "" && s.attr("langfuse.trace.output") == "dream complete" {
			foundDream = true
		}
	}
	if !foundDream {
		t.Errorf("missing root wally.dream span: %+v", cap.spans)
	}
}
