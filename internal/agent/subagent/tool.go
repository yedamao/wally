package subagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yedamao/wally/internal/tools"
)

// Tool exposes Manager as the agent's `spawn` tool so the model can run
// long tasks asynchronously in the background without blocking the chat.
type Tool struct {
	mgr *Manager
}

// NewTool returns the agent's spawn tool backed by mgr.
func NewTool(mgr *Manager) *Tool {
	return &Tool{mgr: mgr}
}

func (*Tool) Name() string { return "spawn" }

func (*Tool) Description() string {
	return "Run a long or independent task in an isolated background subagent without blocking this chat, " +
		"or inspect/cancel background tasks. Actions: start (default), list, status, cancel. " +
		"When a background task finishes, its final report is automatically delivered back to this chat."
}

func (*Tool) Parameters() map[string]any {
	action := tools.String("Action to perform: start (default), list, status, or cancel.")
	action["enum"] = []string{"start", "list", "status", "cancel"}
	return tools.Object(map[string]any{
		"action":  action,
		"task":    tools.String("REQUIRED for action='start': complete self-contained instructions for the background subagent."),
		"label":   tools.String("Optional short 2-6 word label describing the background task."),
		"task_id": tools.String("REQUIRED for action='status' or action='cancel': background task ID (e.g. 'sub-1')."),
	})
}

func (*Tool) ReadOnly() bool { return false }

type toolArgs struct {
	Action string `json:"action"`
	Task   string `json:"task"`
	Label  string `json:"label"`
	TaskID string `json:"task_id"`
}

func (t *Tool) Execute(ctx context.Context, raw json.RawMessage) tools.Result {
	if t.mgr == nil {
		return tools.Errorf("background subagents are not configured")
	}
	args, err := tools.DecodeArgs[toolArgs](raw)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		action = "start"
	}
	switch action {
	case "start":
		return t.start(ctx, args)
	case "list":
		return t.list(ctx)
	case "status":
		return t.status(ctx, args.TaskID)
	case "cancel":
		return t.cancel(ctx, args.TaskID)
	default:
		return tools.Errorf("unknown action %q (want start, list, status or cancel)", args.Action)
	}
}

func (t *Tool) start(ctx context.Context, a toolArgs) tools.Result {
	turn, ok := tools.TurnFrom(ctx)
	if !ok || turn.SessionKey == "" {
		return tools.Errorf("spawn requires an active chat turn")
	}
	task, err := t.mgr.Spawn(SpawnRequest{
		Task:       a.Task,
		Label:      a.Label,
		SessionKey: turn.SessionKey,
		Channel:    turn.Channel,
		ChatID:     turn.ChatID,
		Metadata:   turn.Metadata,
	})
	if err != nil {
		return tools.Errorf("%v", err)
	}
	return tools.Text(fmt.Sprintf(
		"Started background task %s (%q). Its result will be posted to this chat automatically when finished; you can keep chatting or check/cancel it with spawn.",
		task.ID, task.Label,
	))
}

func (t *Tool) list(ctx context.Context) tools.Result {
	sessionKey := ""
	if turn, ok := tools.TurnFrom(ctx); ok {
		sessionKey = turn.SessionKey
	}
	tasks := t.mgr.List(sessionKey)
	if len(tasks) == 0 {
		return tools.Text("No background tasks for this chat.")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Background tasks (%d):\n", len(tasks))
	now := t.mgr.now()
	for _, tk := range tasks {
		dur := formatTaskDuration(tk, now)
		extra := dur
		if tk.Status == StatusRunning && tk.Iterations > 0 {
			extra += fmt.Sprintf(", iter %d", tk.Iterations)
			if tk.LastStep != "" {
				extra += " · " + tk.LastStep
			}
		}
		fmt.Fprintf(&b, "- %s [%s] %s (%s)\n", tk.ID, tk.Status, tk.Label, extra)
	}
	return tools.Text(strings.TrimRight(b.String(), "\n"))
}

func (t *Tool) status(ctx context.Context, id string) tools.Result {
	id = strings.TrimSpace(id)
	if id == "" {
		return tools.Errorf("task_id is required for action='status'")
	}
	tk, ok := t.mgr.Get(id)
	if turn, hasTurn := tools.TurnFrom(ctx); hasTurn && turn.SessionKey != "" && tk.SessionKey != turn.SessionKey {
		ok = false
	}
	if !ok {
		return tools.Errorf("background task %q not found", id)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Task %s (%s)\nStatus: %s\nDuration: %s", tk.ID, tk.Label, tk.Status, formatTaskDuration(tk, t.mgr.now()))
	if tk.Iterations > 0 {
		fmt.Fprintf(&b, "\nIterations: %d", tk.Iterations)
	}
	if tk.Status == StatusRunning && tk.LastStep != "" {
		fmt.Fprintf(&b, "\nLast step: %s", tk.LastStep)
	}
	if tk.Error != "" {
		fmt.Fprintf(&b, "\nError: %s", tk.Error)
	}
	if tk.Result != "" {
		fmt.Fprintf(&b, "\n\nResult:\n%s", tk.Result)
	}
	return tools.Text(b.String())
}

func (t *Tool) cancel(ctx context.Context, id string) tools.Result {
	id = strings.TrimSpace(id)
	if id == "" {
		return tools.Errorf("task_id is required for action='cancel'")
	}
	sessionKey := ""
	if turn, ok := tools.TurnFrom(ctx); ok {
		sessionKey = turn.SessionKey
	}
	tk, err := t.mgr.Cancel(id, sessionKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return tools.Errorf("background task %q not found", id)
		}
		if errors.Is(err, ErrNotRunning) {
			return tools.Errorf("background task %s is already %s", tk.ID, tk.Status)
		}
		return tools.Errorf("%v", err)
	}
	return tools.Text(fmt.Sprintf("Canceled background task %s (%q).", tk.ID, tk.Label))
}

func formatTaskDuration(tk Task, now time.Time) string {
	end := tk.FinishedAt
	if end.IsZero() {
		end = now
	}
	d := end.Sub(tk.CreatedAt).Round(time.Second)
	if d < 0 {
		d = 0
	}
	return d.String()
}
