package heartbeat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yedamao/wally/internal/bus"
	"github.com/yedamao/wally/internal/langfuse"
	"github.com/yedamao/wally/internal/providers"
	"github.com/yedamao/wally/internal/session"
)

type hbRTFunc func(*http.Request) (*http.Response, error)

func (f hbRTFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type hbProvider struct{}

func (hbProvider) Name() string { return "fake" }
func (hbProvider) Chat(_ context.Context, _ providers.ChatRequest) (*providers.ChatResponse, error) {
	return &providers.ChatResponse{
		FinishReason: providers.FinishToolCalls,
		ToolCalls: []providers.ToolCall{{
			ID:        "ev1",
			Name:      evaluateToolName,
			Arguments: json.RawMessage(`{"should_notify":true,"reason":"important"}`),
		}},
		Usage: providers.Usage{InputTokens: 20, OutputTokens: 10},
	}, nil
}

func TestHeartbeatExportsUnifiedTrace(t *testing.T) {
	var mu sync.Mutex
	type sp struct {
		TraceID      string `json:"traceId"`
		SpanID       string `json:"spanId"`
		ParentSpanID string `json:"parentSpanId"`
		Name         string `json:"name"`
	}
	var spans []sp
	tr, err := langfuse.New(langfuse.Config{
		Host:          "https://langfuse.test",
		PublicKey:     "pk",
		SecretKey:     "sk",
		FlushInterval: time.Hour,
		HTTPClient: &http.Client{Transport: hbRTFunc(func(r *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(r.Body)
			var req struct {
				ResourceSpans []struct {
					ScopeSpans []struct {
						Spans []sp `json:"spans"`
					} `json:"scopeSpans"`
				} `json:"resourceSpans"`
			}
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			for _, rs := range req.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					spans = append(spans, ss.Spans...)
				}
			}
			mu.Unlock()
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, File), []byte("## Active Tasks\n- check server\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runner := New(Config{
		Workspace: ws,
		Provider:  langfuse.WrapProvider(tr, hbProvider{}, "eval-model", 256),
		Sessions:  func() ([]session.Info, error) { return []session.Info{{Key: "telegram:99"}}, nil },
		Turn: func(ctx context.Context, _ bus.InboundMessage) (string, error) {
			_, s := tr.StartTrace(ctx, langfuse.TraceOptions{Name: "wally.turn"})
			s.End()
			return "disk is 95% full", nil
		},
		Deliver: func(context.Context, bus.OutboundMessage) error { return nil },
		Tracer:  tr,
	})
	res, err := runner.Run(context.Background())
	if err != nil || !res.Notified {
		t.Fatalf("Run = %+v, %v", res, err)
	}
	if err := tr.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Expect wally.heartbeat (root), wally.turn (child), heartbeat.evaluate (child), fake.chat (grandchild).
	if len(spans) != 4 {
		t.Fatalf("spans = %d, want 4: %+v", len(spans), spans)
	}
	byName := map[string]sp{}
	for _, s := range spans {
		byName[s.Name] = s
	}
	root := byName["wally.heartbeat"]
	if root.SpanID == "" || root.ParentSpanID != "" {
		t.Fatalf("bad root: %+v", root)
	}
	if byName["wally.turn"].TraceID != root.TraceID || byName["wally.turn"].ParentSpanID != root.SpanID {
		t.Errorf("turn not nested under heartbeat: %+v", byName["wally.turn"])
	}
	eval := byName["heartbeat.evaluate"]
	if eval.TraceID != root.TraceID || eval.ParentSpanID != root.SpanID {
		t.Errorf("evaluate not nested under heartbeat: %+v", eval)
	}
	gen := byName["fake.chat"]
	if gen.TraceID != root.TraceID || gen.ParentSpanID != eval.SpanID {
		t.Errorf("generation not nested under evaluate: %+v", gen)
	}
}
