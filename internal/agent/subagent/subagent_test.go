package subagent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yedamao/wally/internal/bus"
	"github.com/yedamao/wally/internal/providers"
	"github.com/yedamao/wally/internal/tools"
)

type fakeProvider struct {
	fn func(ctx context.Context, req providers.ChatRequest) (*providers.ChatResponse, error)
}

func (fakeProvider) Name() string { return "fake" }

func (f fakeProvider) Chat(ctx context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	return f.fn(ctx, req)
}

type stubTool struct {
	name string
	ro   bool
	fn   func(ctx context.Context, args json.RawMessage) tools.Result
}

func (s stubTool) Name() string               { return s.name }
func (s stubTool) Description() string        { return s.name }
func (s stubTool) Parameters() map[string]any { return tools.Object(map[string]any{}) }
func (s stubTool) ReadOnly() bool             { return s.ro }
func (s stubTool) Execute(ctx context.Context, args json.RawMessage) tools.Result {
	if s.fn != nil {
		return s.fn(ctx, args)
	}
	return tools.Text("ok:" + s.name)
}

func TestManagerSpawnRestrictedToolsAndAnnounce(t *testing.T) {
	reg := tools.NewRegistry()
	for _, name := range []string{"read_file", "web_search", "spawn", "cron", "message"} {
		if err := reg.Register(stubTool{name: name, ro: name != "spawn"}); err != nil {
			t.Fatal(err)
		}
	}

	var (
		mu          sync.Mutex
		offered     []string
		callNum     int
		announcedCh = make(chan Announcement, 1)
	)
	prov := fakeProvider{fn: func(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
		mu.Lock()
		callNum++
		n := callNum
		if n == 1 {
			for _, d := range req.Tools {
				offered = append(offered, d.Name)
			}
		}
		mu.Unlock()
		if n == 1 {
			return &providers.ChatResponse{
				FinishReason: providers.FinishToolCalls,
				ToolCalls:    []providers.ToolCall{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{}`)}},
			}, nil
		}
		return &providers.ChatResponse{
			FinishReason: providers.FinishStop,
			Content:      "Top 3 hotels: A, B, C.",
		}, nil
	}}

	mgr, err := NewManager(Config{
		Provider:  prov,
		Tools:     reg,
		Workspace: "/tmp/ws",
		Announce: func(_ context.Context, ann Announcement) error {
			announcedCh <- ann
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	tk, err := mgr.Spawn(SpawnRequest{
		Task:       "Compare hotels near Shibuya",
		Label:      "Shibuya hotels",
		SessionKey: "telegram:42:topic:7",
		Channel:    "telegram",
		ChatID:     "42",
		Metadata: map[string]any{
			"message_thread_id": 7,
			bus.MetaProgress:    true,
			bus.MetaDelta:       true,
		},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if tk.ID != "sub-1" || tk.Status != StatusRunning || tk.Label != "Shibuya hotels" {
		t.Fatalf("initial task = %+v", tk)
	}

	select {
	case ann := <-announcedCh:
		if ann.Channel != "telegram" || ann.ChatID != "42" {
			t.Errorf("announce target = %s:%s", ann.Channel, ann.ChatID)
		}
		if ann.Metadata["message_thread_id"] != 7 {
			t.Errorf("routing metadata lost: %v", ann.Metadata)
		}
		if _, bad := ann.Metadata[bus.MetaProgress]; bad {
			t.Errorf("transient _progress leaked: %v", ann.Metadata)
		}
		if !strings.Contains(ann.Text, "Shibuya hotels") || !strings.Contains(ann.Text, "Top 3 hotels: A, B, C.") {
			t.Errorf("announcement text = %q", ann.Text)
		}
		if ann.Task.Status != StatusCompleted || ann.Task.Iterations != 2 {
			t.Errorf("task = %+v", ann.Task)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for announcement")
	}

	// Verify restricted tools excluded spawn, cron, and message.
	mu.Lock()
	gotOffered := slices.Clone(offered)
	mu.Unlock()
	if !slices.Equal(gotOffered, []string{"read_file", "web_search"}) {
		t.Errorf("subagent offered tools = %v, want [read_file web_search]", gotOffered)
	}
}

func TestManagerConcurrencyLimitCancelAndClose(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	announced := make(chan Announcement, 2)

	prov := fakeProvider{fn: func(ctx context.Context, _ providers.ChatRequest) (*providers.ChatResponse, error) {
		started <- struct{}{}
		select {
		case <-release:
			return &providers.ChatResponse{FinishReason: providers.FinishStop, Content: "done"}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}

	mgr, err := NewManager(Config{
		Provider:      prov,
		MaxConcurrent: 1,
		Announce: func(_ context.Context, ann Announcement) error {
			announced <- ann
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	tk1, err := mgr.Spawn(SpawnRequest{Task: "first task", SessionKey: "cli:1"})
	if err != nil {
		t.Fatalf("first spawn: %v", err)
	}
	<-started

	// Second spawn hits concurrency limit.
	if _, err := mgr.Spawn(SpawnRequest{Task: "second task", SessionKey: "cli:1"}); !errors.Is(err, ErrTooMany) {
		t.Fatalf("second spawn err = %v, want ErrTooMany", err)
	}

	// Cancel first task; should not announce.
	canceled, err := mgr.Cancel(tk1.ID, "cli:1")
	if err != nil || canceled.Status != StatusCanceled {
		t.Fatalf("Cancel = %+v, %v", canceled, err)
	}
	// Canceling again returns ErrNotRunning.
	if _, err := mgr.Cancel(tk1.ID, "cli:1"); !errors.Is(err, ErrNotRunning) {
		t.Errorf("second cancel err = %v, want ErrNotRunning", err)
	}

	// Slot is now free; spawn another and Close() while running.
	if _, err := mgr.Spawn(SpawnRequest{Task: "third task", SessionKey: "cli:1"}); err != nil {
		t.Fatalf("third spawn: %v", err)
	}
	<-started
	mgr.Close()
	close(release)

	// New spawns after Close return ErrClosed.
	if _, err := mgr.Spawn(SpawnRequest{Task: "after close", SessionKey: "cli:1"}); !errors.Is(err, ErrClosed) {
		t.Errorf("spawn after Close = %v, want ErrClosed", err)
	}
	select {
	case ann := <-announced:
		t.Errorf("unexpected announcement for canceled tasks: %+v", ann)
	default:
	}
}

func TestManagerFailureAnnouncesError(t *testing.T) {
	announced := make(chan Announcement, 1)
	prov := fakeProvider{fn: func(_ context.Context, _ providers.ChatRequest) (*providers.ChatResponse, error) {
		return nil, errors.New("upstream 503")
	}}
	mgr, err := NewManager(Config{
		Provider: prov,
		Announce: func(_ context.Context, ann Announcement) error {
			announced <- ann
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	if _, err := mgr.Spawn(SpawnRequest{Task: "failing work", SessionKey: "websocket:c1", Channel: "websocket", ChatID: "c1"}); err != nil {
		t.Fatal(err)
	}
	select {
	case ann := <-announced:
		if ann.Task.Status != StatusFailed || !strings.Contains(ann.Text, "upstream 503") {
			t.Errorf("failure announcement = %+v", ann)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for failure announcement")
	}
}

func TestSpawnToolActionsAndSessionIsolation(t *testing.T) {
	doneCh := make(chan Announcement, 1)
	prov := fakeProvider{fn: func(_ context.Context, _ providers.ChatRequest) (*providers.ChatResponse, error) {
		return &providers.ChatResponse{FinishReason: providers.FinishStop, Content: "summary from subagent"}, nil
	}}
	mgr, err := NewManager(Config{
		Provider: prov,
		Announce: func(_ context.Context, ann Announcement) error {
			doneCh <- ann
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	tool := NewTool(mgr)
	if tool.Name() != "spawn" || tool.ReadOnly() {
		t.Fatalf("unexpected tool metadata: name=%q ro=%v", tool.Name(), tool.ReadOnly())
	}

	// Without Turn context, start fails.
	if res := tool.Execute(context.Background(), json.RawMessage(`{"task":"do work"}`)); !res.IsError {
		t.Error("expected error starting spawn without Turn")
	}

	ctxA := tools.WithTurn(context.Background(), tools.Turn{Channel: "telegram", ChatID: "1", SessionKey: "telegram:1"})
	ctxB := tools.WithTurn(context.Background(), tools.Turn{Channel: "telegram", ChatID: "2", SessionKey: "telegram:2"})

	// Default action is "start".
	res := tool.Execute(ctxA, json.RawMessage(`{"task":"audit logs","label":"Audit logs"}`))
	if res.IsError || !strings.Contains(res.Content, "sub-1") {
		t.Fatalf("start result = %+v", res)
	}
	<-doneCh

	// Session A sees it in list & status.
	listA := tool.Execute(ctxA, json.RawMessage(`{"action":"list"}`))
	if listA.IsError || !strings.Contains(listA.Content, "sub-1") || !strings.Contains(listA.Content, "completed") {
		t.Errorf("listA = %+v", listA)
	}
	statA := tool.Execute(ctxA, json.RawMessage(`{"action":"status","task_id":"sub-1"}`))
	if statA.IsError || !strings.Contains(statA.Content, "summary from subagent") {
		t.Errorf("statA = %+v", statA)
	}

	// Session B must NOT see or access Session A's task.
	listB := tool.Execute(ctxB, json.RawMessage(`{"action":"list"}`))
	if listB.IsError || !strings.Contains(listB.Content, "No background tasks") {
		t.Errorf("listB leaked session A's task: %+v", listB)
	}
	statB := tool.Execute(ctxB, json.RawMessage(`{"action":"status","task_id":"sub-1"}`))
	if !statB.IsError || !strings.Contains(statB.Content, "not found") {
		t.Errorf("statB leaked session A's task: %+v", statB)
	}
	cancelB := tool.Execute(ctxB, json.RawMessage(`{"action":"cancel","task_id":"sub-1"}`))
	if !cancelB.IsError || !strings.Contains(cancelB.Content, "not found") {
		t.Errorf("cancelB leaked session A's task: %+v", cancelB)
	}
}

func TestManagerTimeoutWrapsUpPartialFindings(t *testing.T) {
	reg := tools.NewRegistry()
	if err := reg.Register(stubTool{name: "web_search", ro: true, fn: func(context.Context, json.RawMessage) tools.Result {
		return tools.Text("1. Go 1.26 released")
	}}); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		calls    int
		doneCh   = make(chan Announcement, 1)
		wrapSeen bool
	)
	prov := fakeProvider{fn: func(ctx context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		switch n {
		case 1:
			return &providers.ChatResponse{
				FinishReason: providers.FinishToolCalls,
				ToolCalls:    []providers.ToolCall{{ID: "c1", Name: "web_search", Arguments: json.RawMessage(`{"query":"Go news"}`)}},
			}, nil
		case 2:
			// Simulate slow second iteration hitting TaskTimeout.
			<-ctx.Done()
			return nil, ctx.Err()
		default:
			if req.ToolChoice == providers.ToolChoiceNone {
				wrapSeen = true
			}
			return &providers.ChatResponse{
				FinishReason: providers.FinishStop,
				Content:      "Partial summary: Go 1.26 released.",
			}, nil
		}
	}}

	mgr, err := NewManager(Config{
		Provider:    prov,
		Tools:       reg,
		TaskTimeout: 80 * time.Millisecond,
		Announce: func(_ context.Context, ann Announcement) error {
			doneCh <- ann
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	if _, err := mgr.Spawn(SpawnRequest{Task: "Go news", SessionKey: "weixin:u1", Channel: "weixin", ChatID: "u1"}); err != nil {
		t.Fatal(err)
	}
	select {
	case ann := <-doneCh:
		if ann.Task.Status != StatusCompleted || !strings.Contains(ann.Text, "Partial summary: Go 1.26 released.") {
			t.Errorf("timeout wrap-up announcement = %+v", ann)
		}
		if !wrapSeen {
			t.Error("expected ToolChoiceNone wrap-up call")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for wrap-up announcement")
	}
}
