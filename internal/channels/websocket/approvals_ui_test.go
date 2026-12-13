package websocket

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yedamao/wally/internal/bus"
	"github.com/yedamao/wally/internal/channels"
	"github.com/yedamao/wally/internal/tools"
)

type approvalTestTool struct{}

func (approvalTestTool) Name() string        { return "exec" }
func (approvalTestTool) Description() string { return "exec" }
func (approvalTestTool) Parameters() map[string]any {
	return tools.Object(map[string]any{"command": tools.String("cmd")})
}
func (approvalTestTool) ReadOnly() bool { return false }
func (approvalTestTool) Execute(_ context.Context, _ json.RawMessage) tools.Result {
	return tools.Text("ok")
}

func newApprovalsTestMux(t *testing.T, gate *tools.ApprovalGate) *http.ServeMux {
	t.Helper()
	ch, err := New(Config{}, channels.Deps{Bus: bus.NewMessageBus(4)}, Options{
		Host:      "127.0.0.1",
		Approvals: gate,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	ch.Mount(mux)
	return mux
}

func TestApprovalsUIEndpoints(t *testing.T) {
	prompted := make(chan tools.ApprovalRequest, 2)
	gate := tools.NewApprovalGate(tools.ApprovalPolicy{Mode: tools.ApprovalExec, Timeout: 5 * time.Second}, func(_ context.Context, req tools.ApprovalRequest) error {
		prompted <- req
		return nil
	})
	reg := tools.NewRegistry(tools.WithApprover(gate))
	_ = reg.Register(approvalTestTool{})

	mux := newApprovalsTestMux(t, gate)
	do := func(method, target, body string, crossOrigin bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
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
	rec := do(http.MethodGet, ApprovalsPath, "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", ApprovalsPath, rec.Code)
	}
	var list ApprovalListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Approvals) != 0 {
		t.Fatalf("empty approvals = %+v, %v", list, err)
	}

	// Trigger a pending approval in the background.
	turnCtx := tools.WithTurn(context.Background(), tools.Turn{
		Channel:    "websocket",
		ChatID:     "c1",
		SessionKey: "websocket:c1",
	})
	resCh := make(chan tools.Result, 1)
	go func() {
		resCh <- reg.Execute(turnCtx, "exec", json.RawMessage(`{"command":"ls -la"}`))
	}()
	req := <-prompted

	// List returns the pending request.
	rec = do(http.MethodGet, ApprovalsPath, "", false)
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Approvals) != 1 || list.Approvals[0].ID != req.ID {
		t.Fatalf("pending list = %+v, %v", list, err)
	}

	// Cross-origin resolve is refused.
	if rec := do(http.MethodPost, ApprovalsPath+"/"+req.ID, `{"decision":"allow"}`, true); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin resolve = %d, want 403", rec.Code)
	}
	// Bad decision returns 400; unknown id returns 404.
	if rec := do(http.MethodPost, ApprovalsPath+"/"+req.ID, `{"decision":"maybe"}`, false); rec.Code != http.StatusBadRequest {
		t.Errorf("bad decision = %d, want 400", rec.Code)
	}
	if rec := do(http.MethodPost, ApprovalsPath+"/ap-999", `{"decision":"allow"}`, false); rec.Code != http.StatusNotFound {
		t.Errorf("unknown id = %d, want 404", rec.Code)
	}

	// Resolve with allow unblocks the tool execution.
	rec = do(http.MethodPost, ApprovalsPath+"/"+req.ID, `{"decision":"allow"}`, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve allow = %d: %s", rec.Code, rec.Body.String())
	}
	if res := <-resCh; res.IsError || res.Content != "ok" {
		t.Fatalf("tool result after allow = %+v", res)
	}
}

func TestApprovalsUIUnmountedWhenNil(t *testing.T) {
	mux := newApprovalsTestMux(t, nil)
	req := httptest.NewRequest(http.MethodGet, ApprovalsPath, nil)
	req.Host = "127.0.0.1:18790"
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET %s without gate = %d, want 404", ApprovalsPath, rec.Code)
	}
}
