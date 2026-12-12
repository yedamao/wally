package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/yedamao/wally/internal/tools"
)

// maxRecallOutputChars caps the formatted result returned to the model.
const maxRecallOutputChars = 12000

// RecallTool exposes Recaller as the read-only `memory_recall` tool so the
// agent can search past conversations, archived history summaries, and
// workspace memory files on demand.
type RecallTool struct {
	recaller *Recaller
}

// NewRecallTool returns the agent's memory_recall tool.
func NewRecallTool(r *Recaller) *RecallTool {
	return &RecallTool{recaller: r}
}

func (t *RecallTool) Name() string { return "memory_recall" }

func (t *RecallTool) Description() string {
	return "Search personal memory across past chat sessions (including earlier archived turns), " +
		"history.jsonl summaries, and workspace memory/profile files (MEMORY.md, USER.md, SOUL.md, skills). " +
		"Use this when the user asks about past conversations, previous decisions, preferences, or saved details " +
		"not already visible in the current context."
}

func (t *RecallTool) Parameters() map[string]any {
	source := tools.String("Which memory source to search: all (default), sessions, history, or files.")
	source["enum"] = []string{"all", "sessions", "history", "files"}

	limit := tools.Integer("Maximum number of matches to return (1-20, default 8).")
	limit["minimum"] = 1
	limit["maximum"] = MaxRecallLimit

	return tools.Object(map[string]any{
		"query":  tools.String("Keywords or phrase to search for (supports English and CJK)."),
		"source": source,
		"limit":  limit,
		"session_key": tools.String("Optional session key to restrict session/history results to " +
			"(use \"current\" for the current chat)."),
		"since": tools.String("Optional lower bound date/time (YYYY-MM-DD or RFC 3339) for session/history matches."),
	}, "query")
}

func (t *RecallTool) ReadOnly() bool { return true }

type recallToolArgs struct {
	Query      string `json:"query"`
	Source     string `json:"source"`
	Limit      int    `json:"limit"`
	SessionKey string `json:"session_key"`
	Since      string `json:"since"`
}

func (t *RecallTool) Execute(ctx context.Context, raw json.RawMessage) tools.Result {
	if t.recaller == nil {
		return tools.Errorf("memory recall is not configured")
	}
	args, err := tools.DecodeArgs[recallToolArgs](raw)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return tools.Errorf("query must not be empty")
	}
	src, err := ParseRecallSource(args.Source)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	sessionKey := strings.TrimSpace(args.SessionKey)
	if strings.EqualFold(sessionKey, "current") {
		turn, ok := tools.TurnFrom(ctx)
		if !ok || turn.SessionKey == "" {
			return tools.Errorf(`session_key="current" requires an active chat turn`)
		}
		sessionKey = turn.SessionKey
	}
	var since time.Time
	if s := strings.TrimSpace(args.Since); s != "" {
		since, err = parseSince(s)
		if err != nil {
			return tools.Errorf("invalid since %q: %v", s, err)
		}
	}

	hits, err := t.recaller.Recall(ctx, RecallOptions{
		Query:      query,
		Source:     src,
		SessionKey: sessionKey,
		Since:      since,
		Limit:      args.Limit,
	})
	if err != nil {
		return tools.Errorf("memory recall failed: %v", err)
	}
	return tools.Text(tools.Truncate(formatRecallHits(query, src, hits), maxRecallOutputChars))
}

func parseSince(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04", s, time.Local); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("use YYYY-MM-DD or RFC 3339")
}

func formatRecallHits(query string, src RecallSource, hits []RecallHit) string {
	if len(hits) == 0 {
		return fmt.Sprintf("No memory matches found for %q (source: %s).", query, src)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Found %d match(es) for %q (source: %s):\n", len(hits), query, src)
	for i, h := range hits {
		fmt.Fprintf(&b, "\n%d. ", i+1)
		switch h.Source {
		case SourceSessions:
			fmt.Fprintf(&b, "[session] %s", h.SessionKey)
			if h.Title != "" {
				fmt.Fprintf(&b, " (%q)", h.Title)
			}
			if !h.Timestamp.IsZero() {
				fmt.Fprintf(&b, " · %s", h.Timestamp.Format(timestampLayout))
			}
			fmt.Fprintf(&b, " · msg #%d (%s)\n", h.Position, h.Role)
			for _, cm := range h.Before {
				fmt.Fprintf(&b, "   before (%s): %s\n", cm.Role, singleLine(cm.Content))
			}
			writeIndentedQuote(&b, h.Snippet)
			for _, cm := range h.After {
				fmt.Fprintf(&b, "   after (%s): %s\n", cm.Role, singleLine(cm.Content))
			}
		case SourceHistory:
			fmt.Fprintf(&b, "[history] cursor #%d", h.Cursor)
			if !h.Timestamp.IsZero() {
				fmt.Fprintf(&b, " · %s", h.Timestamp.Format(timestampLayout))
			}
			if h.SessionKey != "" {
				fmt.Fprintf(&b, " · %s", h.SessionKey)
			}
			b.WriteByte('\n')
			writeIndentedQuote(&b, h.Snippet)
		case SourceFiles:
			fmt.Fprintf(&b, "[file] %s:%d-%d", h.Path, h.StartLine, h.EndLine)
			if h.Heading != "" {
				fmt.Fprintf(&b, " (%s)", h.Heading)
			}
			b.WriteByte('\n')
			writeIndentedQuote(&b, h.Snippet)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func writeIndentedQuote(b *strings.Builder, s string) {
	for line := range strings.SplitSeq(strings.TrimSpace(s), "\n") {
		fmt.Fprintf(b, "   > %s\n", line)
	}
}

func singleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
