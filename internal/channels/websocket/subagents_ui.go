package websocket

import (
	"errors"
	"net/http"
	"strings"

	"github.com/yedamao/wally/internal/agent/subagent"
)

const (
	// SubagentsPath serves the background subagent task list (GET /ui/subagents).
	SubagentsPath = "/ui/subagents"
	// SubagentsFinishedPath removes finished tasks from memory
	// (DELETE /ui/subagents/finished).
	SubagentsFinishedPath = "/ui/subagents/finished"
)

// SubagentListResponse is the body of GET /ui/subagents.
type SubagentListResponse struct {
	Tasks         []subagent.Task `json:"tasks"`
	Running       int             `json:"running"`
	MaxConcurrent int             `json:"max_concurrent"`
}

// serveSubagents answers GET /ui/subagents.
func (c *Channel) serveSubagents(w http.ResponseWriter, r *http.Request) {
	sessionKey := strings.TrimSpace(r.URL.Query().Get("session_key"))
	tasks := c.subagents.List(sessionKey)
	if tasks == nil {
		tasks = []subagent.Task{}
	}
	running := 0
	for _, tk := range tasks {
		if tk.Status == subagent.StatusRunning {
			running++
		}
	}
	writeJSON(w, SubagentListResponse{
		Tasks:         tasks,
		Running:       running,
		MaxConcurrent: c.subagents.MaxConcurrent(),
	})
}

// cancelSubagent answers POST /ui/subagents/{id}/cancel.
func (c *Channel) cancelSubagent(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.Error(w, "task id is required", http.StatusBadRequest)
		return
	}
	tk, err := c.subagents.Cancel(id, "")
	if err != nil {
		switch {
		case errors.Is(err, subagent.ErrNotFound):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, subagent.ErrNotRunning):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			c.log.Warn("websocket: cancel subagent", "id", id, "error", err)
			http.Error(w, "cannot cancel background task", http.StatusInternalServerError)
		}
		return
	}
	writeJSON(w, tk)
}

// clearFinishedSubagents answers DELETE /ui/subagents/finished.
func (c *Channel) clearFinishedSubagents(w http.ResponseWriter, _ *http.Request) {
	cleared := c.subagents.ClearFinished()
	writeJSON(w, map[string]int{"cleared": cleared})
}
