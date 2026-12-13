package websocket

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yedamao/wally/internal/agent/subagent"
	"github.com/yedamao/wally/internal/bus"
	"github.com/yedamao/wally/internal/channels"
	"github.com/yedamao/wally/internal/providers"
)

type subagentStubProvider struct {
	fn func(ctx context.Context, req providers.ChatRequest) (*providers.ChatResponse, error)
}

func (subagentStubProvider) Name() string { return "fake" }

func (p subagentStubProvider) Chat(ctx context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	return p.fn(ctx, req)
}

func newSubagentsTestMux(t *testing.T, mgr *subagent.Manager) *http.ServeMux {
	t.Helper()
	ch, err := New(Config{}, channels.Deps{Bus: bus.NewMessageBus(4)}, Options{
		Host:      "127.0.0.1",
		Subagents: mgr,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	ch.Mount(mux)
	return mux
}

func TestSubagentsUIEndpoints(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	doneCh := make(chan subagent.Announcement, 2)

	call := 0
	mgr, err := subagent.NewManager(subagent.Config{
		Provider: subagentStubProvider{fn: func(ctx context.Context, _ providers.ChatRequest) (*providers.ChatResponse, error) {
			call++
			if call == 1 {
				return &providers.ChatResponse{FinishReason: providers.FinishStop, Content: "Quick summary."}, nil
			}
			started <- struct{}{}
			select {
			case <-release:
				return &providers.ChatResponse{FinishReason: providers.FinishStop, Content: "done"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}},
		MaxConcurrent: 3,
		Announce: func(_ context.Context, ann subagent.Announcement) error {
			doneCh <- ann
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		close(release)
		mgr.Close()
	}()

	mux := newSubagentsTestMux(t, mgr)
	do := func(method, target string, crossOrigin bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req.Host = "127.0.0.1:18790"
		req.RemoteAddr = "127.0.0.1:54321"
		if crossOrigin {
			req.Header.Set("Origin", "http://evil.example")
			req.Header.Set("Sec-Fetch-Site", "cross-site")
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Empty initially.
	rec := do(http.MethodGet, SubagentsPath, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", SubagentsPath, rec.Code, rec.Body.String())
	}
	var list SubagentListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Tasks) != 0 || list.Running != 0 || list.MaxConcurrent != 3 {
		t.Fatalf("empty list = %+v", list)
	}

	// Spawn a quick task and wait for completion.
	tk1, err := mgr.Spawn(subagent.SpawnRequest{Task: "Quick check", Label: "Quick", SessionKey: "websocket:c1", Channel: "websocket", ChatID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first task")
	}

	// Spawn a second task that stays running.
	tk2, err := mgr.Spawn(subagent.SpawnRequest{Task: "Long research", Label: "Research", SessionKey: "weixin:u1", Channel: "weixin", ChatID: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	<-started

	rec = do(http.MethodGet, SubagentsPath, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", SubagentsPath, rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Tasks) != 2 || list.Running != 1 {
		t.Fatalf("list = %+v, want 2 tasks (1 running)", list)
	}

	// Cross-origin cancel and clear are refused.
	if rec := do(http.MethodPost, SubagentsPath+"/"+tk2.ID+"/cancel", true); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin cancel = %d, want 403", rec.Code)
	}
	if rec := do(http.MethodDelete, SubagentsFinishedPath, true); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin clear = %d, want 403", rec.Code)
	}

	// Cancel unknown returns 404; cancel finished returns 409.
	if rec := do(http.MethodPost, SubagentsPath+"/sub-999/cancel", false); rec.Code != http.StatusNotFound {
		t.Errorf("unknown cancel = %d, want 404", rec.Code)
	}
	if rec := do(http.MethodPost, SubagentsPath+"/"+tk1.ID+"/cancel", false); rec.Code != http.StatusConflict {
		t.Errorf("finished cancel = %d, want 409", rec.Code)
	}

	// Clear finished removes tk1 while keeping running tk2.
	rec = do(http.MethodDelete, SubagentsFinishedPath, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE finished = %d: %s", rec.Code, rec.Body.String())
	}
	var clearRes map[string]int
	if err := json.Unmarshal(rec.Body.Bytes(), &clearRes); err != nil || clearRes["cleared"] != 1 {
		t.Errorf("clearRes = %+v, %v", clearRes, err)
	}

	// Cancel running tk2 succeeds.
	rec = do(http.MethodPost, SubagentsPath+"/"+tk2.ID+"/cancel", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel running = %d: %s", rec.Code, rec.Body.String())
	}
	var canceled subagent.Task
	if err := json.Unmarshal(rec.Body.Bytes(), &canceled); err != nil || canceled.Status != subagent.StatusCanceled {
		t.Errorf("canceled task = %+v, %v", canceled, err)
	}
}

func TestSubagentsUIUnmountedWhenNil(t *testing.T) {
	mux := newSubagentsTestMux(t, nil)
	req := httptest.NewRequest(http.MethodGet, SubagentsPath, nil)
	req.Host = "127.0.0.1:18790"
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET %s without manager = %d, want 404", SubagentsPath, rec.Code)
	}
}
