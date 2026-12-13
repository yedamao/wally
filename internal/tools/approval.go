package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Approval mode values for tools.approval.mode.
const (
	ApprovalOff    = "off"
	ApprovalExec   = "exec"
	ApprovalWrites = "writes"
	ApprovalCustom = "custom"
)

// DefaultApprovalTimeout is how long ApprovalGate waits for a human response
// before automatically denying the tool call.
const DefaultApprovalTimeout = 120 * time.Second

// ApprovalDecision is the user's response to a pending approval request.
type ApprovalDecision string

const (
	DecisionAllow        ApprovalDecision = "allow"
	DecisionAllowSession ApprovalDecision = "allow_session"
	DecisionDeny         ApprovalDecision = "deny"
)

// Sentinel errors returned by ApprovalGate.
var (
	ErrApprovalDenied      = errors.New("tool call denied by user")
	ErrApprovalTimeout     = errors.New("tool approval timed out")
	ErrApprovalUnavailable = errors.New("tool approval unavailable in non-interactive session")
	ErrApprovalNotFound    = errors.New("approval request not found or already resolved")
)

// ApprovalPolicy decides which tool calls require confirmation before running.
type ApprovalPolicy struct {
	Mode    string
	Tools   []string
	Timeout time.Duration
}

// Enabled reports whether the approval gate is active.
func (p ApprovalPolicy) Enabled() bool {
	m := strings.ToLower(strings.TrimSpace(p.Mode))
	return m != "" && m != ApprovalOff
}

// RequiresApproval reports whether a call to toolName (with readOnly flag)
// must be confirmed by a human under policy p.
func (p ApprovalPolicy) RequiresApproval(toolName string, readOnly bool) bool {
	m := strings.ToLower(strings.TrimSpace(p.Mode))
	if m == "" || m == ApprovalOff {
		return false
	}
	if matchesToolPatterns(toolName, p.Tools) {
		return true
	}
	switch m {
	case ApprovalExec:
		return toolName == "exec"
	case ApprovalWrites:
		if readOnly {
			return false
		}
		// spawn delegates to a subagent whose own calls are gated; message
		// only delivers chat output rather than mutating local state.
		if toolName == "spawn" || toolName == "message" {
			return false
		}
		return true
	case ApprovalCustom:
		return false
	default:
		return false
	}
}

func matchesToolPatterns(name string, patterns []string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, raw := range patterns {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if strings.HasSuffix(pat, "*") {
			if strings.HasPrefix(lower, strings.TrimSuffix(pat, "*")) {
				return true
			}
			continue
		}
		if lower == pat {
			return true
		}
	}
	return false
}

// ApprovalRequest describes one tool call waiting for human confirmation.
type ApprovalRequest struct {
	ID         string         `json:"id"`
	Tool       string         `json:"tool"`
	Summary    string         `json:"summary"`
	Args       string         `json:"args"`
	SessionKey string         `json:"session_key"`
	Channel    string         `json:"channel,omitempty"`
	ChatID     string         `json:"chat_id,omitempty"`
	Metadata   map[string]any `json:"-"`
	CreatedAt  time.Time      `json:"created_at"`
	ExpiresAt  time.Time      `json:"expires_at"`
}

// ApprovalPromptFunc delivers an approval request to the user's channel (e.g.
// via the gateway bus). Returning an error aborts the approval wait and denies
// the tool call.
type ApprovalPromptFunc func(ctx context.Context, req ApprovalRequest) error

type pendingApproval struct {
	req ApprovalRequest
	ch  chan ApprovalDecision
}

// ApprovalGate pauses matching tool calls until a user approves or denies them
// via chat (/approve, /allow-session, /deny, or quick reply) or the WebUI.
// It is safe for concurrent use.
type ApprovalGate struct {
	prompt ApprovalPromptFunc
	now    func() time.Time

	mu           sync.Mutex
	policy       ApprovalPolicy
	seq          int
	pending      map[string]*pendingApproval
	sessionAllow map[string]map[string]bool // sessionKey -> toolName -> true
}

// NewApprovalGate constructs an ApprovalGate with policy and prompt callback.
func NewApprovalGate(policy ApprovalPolicy, prompt ApprovalPromptFunc) *ApprovalGate {
	if policy.Timeout <= 0 {
		policy.Timeout = DefaultApprovalTimeout
	}
	return &ApprovalGate{
		prompt:       prompt,
		now:          time.Now,
		policy:       policy,
		pending:      map[string]*pendingApproval{},
		sessionAllow: map[string]map[string]bool{},
	}
}

// Policy returns the current approval policy.
func (g *ApprovalGate) Policy() ApprovalPolicy {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.policy
	p.Tools = slices.Clone(p.Tools)
	return p
}

// SetPolicy replaces the active approval policy.
func (g *ApprovalGate) SetPolicy(policy ApprovalPolicy) {
	if policy.Timeout <= 0 {
		policy.Timeout = DefaultApprovalTimeout
	}
	g.mu.Lock()
	g.policy = ApprovalPolicy{
		Mode:    policy.Mode,
		Tools:   slices.Clone(policy.Tools),
		Timeout: policy.Timeout,
	}
	g.mu.Unlock()
}

// Authorize checks whether t may execute with rawArgs in ctx. If confirmation
// is required, it delivers a prompt to the user's chat and waits for a
// decision, timeout, or context cancellation.
func (g *ApprovalGate) Authorize(ctx context.Context, t Tool, rawArgs json.RawMessage) error {
	if g == nil || t == nil {
		return nil
	}
	g.mu.Lock()
	policy := g.policy
	g.mu.Unlock()

	if !policy.RequiresApproval(t.Name(), t.ReadOnly()) {
		return nil
	}

	turn, hasTurn := TurnFrom(ctx)
	if !hasTurn || !isInteractiveChannel(turn.Channel) || turn.ChatID == "" || g.prompt == nil {
		return fmt.Errorf("%w: tool %q requires confirmation", ErrApprovalUnavailable, t.Name())
	}

	// Check session-scoped allowlist.
	g.mu.Lock()
	if allowed := g.sessionAllow[turn.SessionKey]; allowed[t.Name()] {
		g.mu.Unlock()
		return nil
	}
	g.seq++
	id := fmt.Sprintf("ap-%d", g.seq)
	now := g.now()
	req := ApprovalRequest{
		ID:         id,
		Tool:       t.Name(),
		Summary:    SummarizeToolCall(t.Name(), rawArgs),
		Args:       formatApprovalArgs(rawArgs),
		SessionKey: turn.SessionKey,
		Channel:    turn.Channel,
		ChatID:     turn.ChatID,
		Metadata:   maps.Clone(turn.Metadata),
		CreatedAt:  now,
		ExpiresAt:  now.Add(policy.Timeout),
	}
	pa := &pendingApproval{req: req, ch: make(chan ApprovalDecision, 1)}
	g.pending[id] = pa
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.pending, id)
		g.mu.Unlock()
	}()

	if err := g.prompt(ctx, req); err != nil {
		return fmt.Errorf("%w: %v", ErrApprovalUnavailable, err)
	}

	timer := time.NewTimer(policy.Timeout)
	defer timer.Stop()

	select {
	case decision := <-pa.ch:
		switch decision {
		case DecisionAllow:
			return nil
		case DecisionAllowSession:
			if turn.SessionKey != "" {
				g.mu.Lock()
				if g.sessionAllow[turn.SessionKey] == nil {
					g.sessionAllow[turn.SessionKey] = map[string]bool{}
				}
				g.sessionAllow[turn.SessionKey][t.Name()] = true
				g.mu.Unlock()
			}
			return nil
		default:
			return fmt.Errorf("%w (%s)", ErrApprovalDenied, t.Name())
		}
	case <-timer.C:
		return fmt.Errorf("%w after %s (%s)", ErrApprovalTimeout, policy.Timeout.Round(time.Second), t.Name())
	case <-ctx.Done():
		return ctx.Err()
	}
}

// List returns pending approval requests sorted oldest-first. When sessionKey
// is non-empty, only requests for that session are returned.
func (g *ApprovalGate) List(sessionKey string) []ApprovalRequest {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]ApprovalRequest, 0, len(g.pending))
	for _, pa := range g.pending {
		if sessionKey != "" && pa.req.SessionKey != sessionKey {
			continue
		}
		out = append(out, pa.req)
	}
	slices.SortFunc(out, func(a, b ApprovalRequest) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// Resolve delivers decision for pending request id.
func (g *ApprovalGate) Resolve(id string, decision ApprovalDecision) (ApprovalRequest, error) {
	if g == nil {
		return ApprovalRequest{}, ErrApprovalNotFound
	}
	id = strings.TrimSpace(id)
	if !isValidDecision(decision) {
		return ApprovalRequest{}, fmt.Errorf("invalid decision %q (must be allow, allow_session, or deny)", decision)
	}
	g.mu.Lock()
	pa, ok := g.pending[id]
	if !ok {
		g.mu.Unlock()
		return ApprovalRequest{}, ErrApprovalNotFound
	}
	delete(g.pending, id)
	req := pa.req
	g.mu.Unlock()

	select {
	case pa.ch <- decision:
	default:
	}
	return req, nil
}

// TryResolveMessage checks whether an inbound chat message in sessionKey
// answers a pending approval request (either via an explicit command like
// "/approve ap-1" / "/allow-session ap-1" / "/deny ap-1", or via a short
// confirmation reply like "y" / "n" / "允许" / "拒绝" while a prompt is
// pending in sessionKey). It returns ok=false if the message should be
// processed as a normal chat message.
func (g *ApprovalGate) TryResolveMessage(sessionKey, content string) (ApprovalRequest, ApprovalDecision, bool) {
	if g == nil {
		return ApprovalRequest{}, "", false
	}
	decision, targetID, explicit := parseApprovalReply(content)
	if decision == "" {
		return ApprovalRequest{}, "", false
	}

	g.mu.Lock()
	var chosen *pendingApproval
	if targetID != "" {
		if pa, ok := g.pending[targetID]; ok && (sessionKey == "" || pa.req.SessionKey == sessionKey) {
			chosen = pa
		}
	} else {
		// Pick oldest pending request for this session.
		for _, pa := range g.pending {
			if sessionKey != "" && pa.req.SessionKey != sessionKey {
				continue
			}
			if chosen == nil || pa.req.CreatedAt.Before(chosen.req.CreatedAt) {
				chosen = pa
			}
		}
	}
	if chosen == nil {
		g.mu.Unlock()
		_ = explicit
		return ApprovalRequest{}, "", false
	}
	delete(g.pending, chosen.req.ID)
	req := chosen.req
	g.mu.Unlock()

	select {
	case chosen.ch <- decision:
	default:
	}
	return req, decision, true
}

// ClearSession forgets all session-scoped "allow_session" grants for
// sessionKey (for example when the user starts a /new session).
func (g *ApprovalGate) ClearSession(sessionKey string) {
	if g == nil || sessionKey == "" {
		return
	}
	g.mu.Lock()
	delete(g.sessionAllow, sessionKey)
	g.mu.Unlock()
}

func isInteractiveChannel(channel string) bool {
	switch strings.ToLower(strings.TrimSpace(channel)) {
	case "", "api", "direct", "cron", "heartbeat", "dream", "cli":
		return false
	default:
		return true
	}
}

func isValidDecision(d ApprovalDecision) bool {
	return d == DecisionAllow || d == DecisionAllowSession || d == DecisionDeny
}

func parseApprovalReply(content string) (decision ApprovalDecision, id string, explicit bool) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return "", "", false
	}
	fields := strings.Fields(trimmed)
	first := strings.ToLower(fields[0])
	switch first {
	case "/approve":
		if len(fields) >= 2 {
			id = fields[1]
		}
		return DecisionAllow, id, true
	case "/allow", "/allow-session", "/approve-always":
		if len(fields) >= 2 {
			id = fields[1]
		}
		return DecisionAllowSession, id, true
	case "/deny", "/reject":
		if len(fields) >= 2 {
			id = fields[1]
		}
		return DecisionDeny, id, true
	}

	// Quick natural replies only match short single-intent messages.
	if len(fields) > 2 {
		return "", "", false
	}
	norm := strings.ToLower(strings.TrimRight(trimmed, ".!。！"))
	switch norm {
	case "y", "yes", "ok", "approve", "allow", "允许", "同意", "确认", "好", "可以":
		return DecisionAllow, "", false
	case "always", "allow all", "allow session", "总是允许", "本次会话允许":
		return DecisionAllowSession, "", false
	case "n", "no", "deny", "reject", "cancel", "拒绝", "取消", "不", "不允许":
		return DecisionDeny, "", false
	}
	return "", "", false
}

// SummarizeToolCall builds a concise one-line description of a tool call for
// approval prompts.
func SummarizeToolCall(name string, rawArgs json.RawMessage) string {
	var m map[string]any
	_ = json.Unmarshal(rawArgs, &m)

	switch name {
	case "exec":
		cmd, _ := m["command"].(string)
		wd, _ := m["working_dir"].(string)
		s := "$ " + strings.TrimSpace(cmd)
		if wd != "" {
			s += " (in " + wd + ")"
		}
		return clipRunes(s, 240)
	case "write_file", "edit_file":
		p, _ := m["path"].(string)
		if p != "" {
			return clipRunes(name+" "+p, 240)
		}
	case "cron":
		action, _ := m["action"].(string)
		label, _ := m["name"].(string)
		if label == "" {
			label, _ = m["message"].(string)
		}
		if action != "" {
			return clipRunes(strings.TrimSpace(action+" "+label), 240)
		}
	case "browser":
		action, _ := m["action"].(string)
		url, _ := m["url"].(string)
		if action != "" {
			return clipRunes(strings.TrimSpace(action+" "+url), 240)
		}
	}
	return clipRunes(formatApprovalArgs(rawArgs), 240)
}

func formatApprovalArgs(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return "{}"
	}
	return clipRunes(s, 800)
}

func clipRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max]) + "…"
}

// FormatApprovalPrompt renders the chat message sent to the user when a tool
// call pauses for confirmation.
func FormatApprovalPrompt(req ApprovalRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Approval needed (%s)\n", req.ID)
	fmt.Fprintf(&b, "Tool: %s\n", req.Tool)
	if req.Summary != "" {
		fmt.Fprintf(&b, "Action: %s\n", req.Summary)
	}
	fmt.Fprintf(&b, "\nReply y / n (or /approve %s, /allow-session %s, /deny %s).", req.ID, req.ID, req.ID)
	return b.String()
}

// ApprovalButtons returns button rows suitable for bus.OutboundMessage.Buttons.
func ApprovalButtons(req ApprovalRequest) [][]string {
	return [][]string{
		{"/approve " + req.ID, "/deny " + req.ID},
		{"/allow-session " + req.ID},
	}
}
