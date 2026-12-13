package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type approvalStubTool struct {
	name string
	ro   bool
	ran  int
}

func (s *approvalStubTool) Name() string        { return s.name }
func (s *approvalStubTool) Description() string { return s.name }
func (s *approvalStubTool) Parameters() map[string]any {
	return Object(map[string]any{"command": String("cmd")})
}
func (s *approvalStubTool) ReadOnly() bool { return s.ro }
func (s *approvalStubTool) Execute(_ context.Context, _ json.RawMessage) Result {
	s.ran++
	return Text("ran:" + s.name)
}

func TestApprovalPolicyModes(t *testing.T) {
	tests := []struct {
		name   string
		policy ApprovalPolicy
		tool   string
		ro     bool
		want   bool
	}{
		{"off", ApprovalPolicy{Mode: ApprovalOff}, "exec", false, false},
		{"exec allows read", ApprovalPolicy{Mode: ApprovalExec}, "read_file", true, false},
		{"exec allows write_file", ApprovalPolicy{Mode: ApprovalExec}, "write_file", false, false},
		{"exec blocks exec", ApprovalPolicy{Mode: ApprovalExec}, "exec", false, true},
		{"exec plus wildcard", ApprovalPolicy{Mode: ApprovalExec, Tools: []string{"mcp_*"}}, "mcp_github_push", false, true},
		{"writes allows read", ApprovalPolicy{Mode: ApprovalWrites}, "read_file", true, false},
		{"writes blocks write_file", ApprovalPolicy{Mode: ApprovalWrites}, "write_file", false, true},
		{"writes blocks exec", ApprovalPolicy{Mode: ApprovalWrites}, "exec", false, true},
		{"writes skips spawn", ApprovalPolicy{Mode: ApprovalWrites}, "spawn", false, false},
		{"writes skips message", ApprovalPolicy{Mode: ApprovalWrites}, "message", false, false},
		{"custom matches explicit", ApprovalPolicy{Mode: ApprovalCustom, Tools: []string{"write_file", "mcp_gmail_*"}}, "mcp_gmail_send", false, true},
		{"custom skips unlisted", ApprovalPolicy{Mode: ApprovalCustom, Tools: []string{"write_file"}}, "exec", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.policy.RequiresApproval(tt.tool, tt.ro); got != tt.want {
				t.Errorf("RequiresApproval(%q, ro=%v) = %v, want %v", tt.tool, tt.ro, got, tt.want)
			}
		})
	}
}

func TestApprovalGateAllowDenySessionAndTimeout(t *testing.T) {
	prompted := make(chan ApprovalRequest, 4)
	gate := NewApprovalGate(ApprovalPolicy{Mode: ApprovalExec, Timeout: 500 * time.Millisecond}, func(_ context.Context, req ApprovalRequest) error {
		prompted <- req
		return nil
	})
	execTool := &approvalStubTool{name: "exec", ro: false}
	readTool := &approvalStubTool{name: "read_file", ro: true}
	reg := NewRegistry(WithApprover(gate))
	_ = reg.Register(execTool)
	_ = reg.Register(readTool)

	turnCtx := WithTurn(context.Background(), Turn{
		Channel:    "telegram",
		ChatID:     "42",
		SessionKey: "telegram:42",
	})

	// Read-only tool runs without prompting.
	if res := reg.Execute(turnCtx, "read_file", json.RawMessage(`{}`)); res.IsError || readTool.ran != 1 {
		t.Fatalf("read_file = %+v, ran=%d", res, readTool.ran)
	}

	// Non-interactive turn fails closed.
	if res := reg.Execute(context.Background(), "exec", json.RawMessage(`{"command":"ls"}`)); !res.IsError || !strings.Contains(res.Content, "unavailable") {
		t.Fatalf("non-interactive exec = %+v", res)
	}

	// Allow once via natural reply "y".
	resCh := make(chan Result, 1)
	go func() {
		resCh <- reg.Execute(turnCtx, "exec", json.RawMessage(`{"command":"echo hi"}`))
	}()
	req := <-prompted
	if req.Tool != "exec" || !strings.Contains(req.Summary, "$ echo hi") {
		t.Fatalf("prompt req = %+v", req)
	}
	// Wrong session cannot resolve it.
	if _, _, ok := gate.TryResolveMessage("telegram:99", "y"); ok {
		t.Fatal("other session resolved pending approval")
	}
	if _, dec, ok := gate.TryResolveMessage("telegram:42", "y"); !ok || dec != DecisionAllow {
		t.Fatalf("TryResolveMessage(y) = (%v, %v)", dec, ok)
	}
	if res := <-resCh; res.IsError || res.Content != "ran:exec" {
		t.Fatalf("allowed exec = %+v", res)
	}

	// Deny via explicit /deny <id>.
	go func() {
		resCh <- reg.Execute(turnCtx, "exec", json.RawMessage(`{"command":"rm foo"}`))
	}()
	req = <-prompted
	if _, dec, ok := gate.TryResolveMessage("telegram:42", "/deny "+req.ID); !ok || dec != DecisionDeny {
		t.Fatalf("TryResolveMessage(/deny) = (%v, %v)", dec, ok)
	}
	if res := <-resCh; !res.IsError || !strings.Contains(res.Content, ErrApprovalDenied.Error()) {
		t.Fatalf("denied exec = %+v", res)
	}

	// Allow for session via Resolve -> subsequent call runs without prompt; ClearSession resets it.
	go func() {
		resCh <- reg.Execute(turnCtx, "exec", json.RawMessage(`{"command":"git status"}`))
	}()
	req = <-prompted
	if _, err := gate.Resolve(req.ID, DecisionAllowSession); err != nil {
		t.Fatal(err)
	}
	if res := <-resCh; res.IsError {
		t.Fatalf("allow_session exec = %+v", res)
	}
	// Second call skips prompt.
	if res := reg.Execute(turnCtx, "exec", json.RawMessage(`{"command":"git diff"}`)); res.IsError {
		t.Fatalf("cached allow_session exec = %+v", res)
	}
	select {
	case extra := <-prompted:
		t.Fatalf("unexpected second prompt after allow_session: %+v", extra)
	default:
	}

	// ClearSession resets the session grant, so next call times out when unanswered.
	gate.ClearSession("telegram:42")
	gate.SetPolicy(ApprovalPolicy{Mode: ApprovalExec, Timeout: 60 * time.Millisecond})
	res := reg.Execute(turnCtx, "exec", json.RawMessage(`{"command":"whoami"}`))
	<-prompted
	if !res.IsError || !strings.Contains(res.Content, ErrApprovalTimeout.Error()) {
		t.Fatalf("timed-out exec = %+v", res)
	}
	if _, err := gate.Resolve("ap-999", DecisionAllow); !errors.Is(err, ErrApprovalNotFound) {
		t.Errorf("unknown resolve err = %v", err)
	}
}
