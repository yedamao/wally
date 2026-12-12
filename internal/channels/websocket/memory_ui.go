package websocket

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/yedamao/wally/internal/memory"
)

const (
	// MemoryPath serves the memory overview (GET /ui/memory).
	MemoryPath = "/ui/memory"
	// MemorySearchPath searches sessions, history.jsonl and memory files
	// (GET /ui/memory/search?q=...&source=...&limit=...).
	MemorySearchPath = "/ui/memory/search"
	// MemoryFilePath updates one curated memory/profile file
	// (PUT /ui/memory/files/{name}).
	MemoryFilePath = "/ui/memory/files/{name}"
	// maxMemoryBody caps PUT /ui/memory/files/{name} JSON payloads.
	maxMemoryBody = 256 << 10
)

// MemorySearchResponse is the body of GET /ui/memory/search.
type MemorySearchResponse struct {
	Query  string              `json:"query"`
	Source memory.RecallSource `json:"source"`
	Hits   []memory.RecallHit  `json:"hits"`
}

// serveMemory answers GET /ui/memory.
func (c *Channel) serveMemory(w http.ResponseWriter, r *http.Request) {
	ov, err := c.memory.Overview(r.Context())
	if err != nil {
		c.log.Warn("websocket: load memory overview", "error", err)
		http.Error(w, "cannot load memory overview", http.StatusInternalServerError)
		return
	}
	writeJSON(w, ov)
}

// searchMemory answers GET /ui/memory/search?q=...&source=...&limit=...
func (c *Channel) searchMemory(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	src, err := memory.ParseRecallSource(r.URL.Query().Get("source"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	limit := memory.DefaultRecallLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > memory.MaxRecallLimit {
			http.Error(w, "limit must be between 1 and 20", http.StatusBadRequest)
			return
		}
		limit = n
	}
	sessionKey := strings.TrimSpace(r.URL.Query().Get("session_key"))
	if q == "" {
		writeJSON(w, MemorySearchResponse{Query: "", Source: src, Hits: []memory.RecallHit{}})
		return
	}
	hits, err := c.memory.Recall(r.Context(), memory.RecallOptions{
		Query:      q,
		Source:     src,
		SessionKey: sessionKey,
		Limit:      limit,
	})
	if err != nil {
		c.log.Warn("websocket: memory search", "error", err)
		http.Error(w, "cannot search memory", http.StatusInternalServerError)
		return
	}
	if hits == nil {
		hits = []memory.RecallHit{}
	}
	writeJSON(w, MemorySearchResponse{Query: q, Source: src, Hits: hits})
}

type memoryFileBody struct {
	Content *string `json:"content"`
}

// putMemoryFile answers PUT /ui/memory/files/{name} {"content":"..."}.
func (c *Channel) putMemoryFile(w http.ResponseWriter, r *http.Request) {
	var body memoryFileBody
	if err := decodeJSONBody(r, &body, maxMemoryBody); err != nil || body.Content == nil {
		http.Error(w, `body must be {"content":"..."}`, http.StatusBadRequest)
		return
	}
	info, err := c.memory.WriteMemoryFile(r.PathValue("name"), *body.Content)
	if err != nil {
		switch {
		case errors.Is(err, memory.ErrInvalidMemoryFile):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, memory.ErrMemoryFileTooLarge):
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		default:
			c.log.Warn("websocket: save memory file", "error", err)
			http.Error(w, "cannot save memory file", http.StatusInternalServerError)
		}
		return
	}
	writeJSON(w, info)
}
