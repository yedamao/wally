package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestOpenAITemperatureFallbackStreamingAndMemoized(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqs = append(reqs, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		if _, hasTemp := body["temperature"]; hasTemp {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"error\":{\"type\":\"invalid_request_error\",\"message\":\"`temperature` is deprecated for this model.\"}}\n\n"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hello \"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"opus\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer srv.Close()

	p := NewOpenAI(OpenAIConfig{Name: "deepseek", BaseURL: srv.URL, Model: "claude-opus-5-6", Retry: noRetry})
	temp := 0.1

	// First call: sends temperature -> stream error -> retries without temperature.
	var streamed strings.Builder
	resp, err := p.Chat(context.Background(), ChatRequest{
		Messages:    []Message{{Role: RoleUser, Content: "hi"}},
		Temperature: &temp,
		OnDelta:     func(d string) { streamed.WriteString(d) },
	})
	if err != nil {
		t.Fatalf("first Chat: %v", err)
	}
	if resp.Content != "hello opus" || streamed.String() != "hello opus" {
		t.Fatalf("first Chat content=%q streamed=%q", resp.Content, streamed.String())
	}

	// Second call for the same model: omits temperature immediately (1 request).
	streamed.Reset()
	resp, err = p.Chat(context.Background(), ChatRequest{
		Messages:    []Message{{Role: RoleUser, Content: "again"}},
		Temperature: &temp,
		OnDelta:     func(d string) { streamed.WriteString(d) },
	})
	if err != nil {
		t.Fatalf("second Chat: %v", err)
	}
	if resp.Content != "hello opus" {
		t.Fatalf("second Chat content=%q", resp.Content)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("total requests = %d, want 3 (fail + retry + memoized)", len(reqs))
	}
	if _, ok := reqs[0]["temperature"]; !ok {
		t.Error("req 0 should have included temperature")
	}
	if _, ok := reqs[1]["temperature"]; ok {
		t.Error("req 1 retry should have omitted temperature")
	}
	if _, ok := reqs[2]["temperature"]; ok {
		t.Error("req 2 memoized call should have omitted temperature")
	}
}

func TestAnthropicTemperatureFallbackAndMemoized(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqs = append(reqs, body)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if _, hasTemp := body["temperature"]; hasTemp {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"temperature is deprecated for this model"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":1}}`))
	}))
	defer srv.Close()

	p := NewAnthropic(AnthropicConfig{BaseURL: srv.URL, Model: "claude-opus-5-6", Retry: noRetry})
	temp := 0.1

	for i := 0; i < 2; i++ {
		resp, err := p.Chat(context.Background(), ChatRequest{
			Messages:    []Message{{Role: RoleUser, Content: "hi"}},
			Temperature: &temp,
		})
		if err != nil {
			t.Fatalf("Chat %d: %v", i, err)
		}
		if resp.Content != "ok" {
			t.Fatalf("Chat %d content = %q", i, resp.Content)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("total requests = %d, want 3", len(reqs))
	}
	if _, ok := reqs[1]["temperature"]; ok {
		t.Error("retry should omit temperature")
	}
	if _, ok := reqs[2]["temperature"]; ok {
		t.Error("memoized call should omit temperature")
	}
}

func TestTemperatureFallbackDoesNotRetryUnrelatedErrors(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"temperature must be between 0 and 2"}}`))
	}))
	defer srv.Close()

	p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Model: "gpt-4o", Retry: noRetry})
	temp := 5.0
	if _, err := p.Chat(context.Background(), ChatRequest{
		Messages:    []Message{{Role: RoleUser, Content: "hi"}},
		Temperature: &temp,
	}); err == nil {
		t.Fatal("expected error for out-of-range temperature")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (must not retry range error)", calls)
	}
}
