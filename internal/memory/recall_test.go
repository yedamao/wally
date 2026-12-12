package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yedamao/wally/internal/providers"
	"github.com/yedamao/wally/internal/session"
	"github.com/yedamao/wally/internal/tools"
)

func setupRecallFixture(t *testing.T) (ws string, recaller *Recaller) {
	t.Helper()
	ws = t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "skills", "travel"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "memory", "MEMORY.md"), []byte(
		"# Memory\n\n## Health\n- Dentist: Dr. Chen at 450 Sutter St.\n\n## Tech\n- Prefers Go over Python.\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "USER.md"), []byte("# User\n- Lives in Shanghai (上海).\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "skills", "travel", "SKILL.md"), []byte("# Travel\nCheck flight status before departure.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	memStore := NewStore(ws)
	if _, err := memStore.Append("Booked dental cleaning with Dr. Chen for Dec 15.", "telegram:1"); err != nil {
		t.Fatal(err)
	}
	if _, err := memStore.Append("上海出差订了虹桥机场附近的酒店。", "weixin:1"); err != nil {
		t.Fatal(err)
	}

	sqlStore, err := session.OpenSQLite(filepath.Join(t.TempDir(), session.SQLiteFileName), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlStore.Close() })
	mgr := session.NewManager(sqlStore)

	s1 := session.New("telegram:1")
	s1.Metadata["title"] = "Appointments"
	s1.Append(
		providers.Message{Role: providers.RoleUser, Content: "My dentist Dr. Chen moved to 450 Sutter St."},
		providers.Message{Role: providers.RoleAssistant, Content: "Noted Dr. Chen's new address."},
	)
	if err := mgr.Save(s1); err != nil {
		t.Fatal(err)
	}

	s2 := session.New("weixin:1")
	s2.Append(
		providers.Message{Role: providers.RoleUser, Content: "下次去上海住虹桥附近"},
		providers.Message{Role: providers.RoleAssistant, Content: "好的，已记住上海虹桥偏好。"},
	)
	if err := mgr.Save(s2); err != nil {
		t.Fatal(err)
	}

	return ws, NewRecaller(ws, memStore, mgr)
}

func TestRecallerUnifiedSources(t *testing.T) {
	_, r := setupRecallFixture(t)
	ctx := context.Background()

	// All sources should find Dr. Chen in sessions, history, and MEMORY.md.
	hits, err := r.Recall(ctx, RecallOptions{Query: "Dr. Chen"})
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	seen := map[RecallSource]bool{}
	for _, h := range hits {
		seen[h.Source] = true
	}
	for _, src := range []RecallSource{SourceSessions, SourceHistory, SourceFiles} {
		if !seen[src] {
			t.Errorf("missing source %q in hits: %+v", src, hits)
		}
	}

	// CJK search across sessions, history, and USER.md.
	cjkHits, err := r.Recall(ctx, RecallOptions{Query: "上海"})
	if err != nil {
		t.Fatalf("Recall CJK: %v", err)
	}
	cjkSeen := map[RecallSource]bool{}
	for _, h := range cjkHits {
		cjkSeen[h.Source] = true
	}
	if !cjkSeen[SourceSessions] || !cjkSeen[SourceHistory] || !cjkSeen[SourceFiles] {
		t.Errorf("CJK recall missing sources: %+v", cjkHits)
	}

	// File-only search finds markdown heading and line range.
	fileHits, err := r.Recall(ctx, RecallOptions{Query: "flight status", Source: SourceFiles})
	if err != nil {
		t.Fatalf("Recall files: %v", err)
	}
	if len(fileHits) != 1 || fileHits[0].Path != "skills/travel/SKILL.md" || fileHits[0].Heading != "# Travel" {
		t.Errorf("fileHits = %+v", fileHits)
	}
}

func TestRecallToolExecution(t *testing.T) {
	_, r := setupRecallFixture(t)
	tool := NewRecallTool(r)
	if !tool.ReadOnly() || tool.Name() != "memory_recall" {
		t.Fatalf("unexpected tool metadata: name=%q readonly=%v", tool.Name(), tool.ReadOnly())
	}

	// Basic query
	res := tool.Execute(context.Background(), json.RawMessage(`{"query":"Dr. Chen"}`))
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content)
	}
	for _, want := range []string{"[session]", "[history]", "[file]", "memory/MEMORY.md", "Dr. Chen"} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("output missing %q:\n%s", want, res.Content)
		}
	}

	// session_key="current" resolves from Turn context
	turnCtx := tools.WithTurn(context.Background(), tools.Turn{SessionKey: "telegram:1"})
	res = tool.Execute(turnCtx, json.RawMessage(`{"query":"Dr. Chen","session_key":"current"}`))
	if res.IsError || !strings.Contains(res.Content, "telegram:1") || strings.Contains(res.Content, "[file]") {
		t.Errorf("current session_key result = %+v", res)
	}

	// Validation errors
	if r := tool.Execute(context.Background(), json.RawMessage(`{"query":"   "}`)); !r.IsError {
		t.Error("expected error for blank query")
	}
	if r := tool.Execute(context.Background(), json.RawMessage(`{"query":"x","source":"bogus"}`)); !r.IsError {
		t.Error("expected error for bad source")
	}
	if r := tool.Execute(context.Background(), json.RawMessage(`{"query":"x","since":"not-a-date"}`)); !r.IsError {
		t.Error("expected error for bad since")
	}
	if r := tool.Execute(context.Background(), json.RawMessage(`{"query":"x","session_key":"current"}`)); !r.IsError {
		t.Error("expected error for session_key=current without Turn")
	}
	// Future since returns clean "No memory matches" message.
	future := time.Now().Add(48 * time.Hour).Format("2006-01-02")
	res = tool.Execute(context.Background(), json.RawMessage(`{"query":"Dr. Chen","source":"sessions","since":"`+future+`"}`))
	if res.IsError || !strings.Contains(res.Content, "No memory matches") {
		t.Errorf("future since result = %+v", res)
	}
}

func TestRecallerOverviewAndWriteMemoryFile(t *testing.T) {
	ws, r := setupRecallFixture(t)
	ov, err := r.Overview(context.Background())
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	if len(ov.Files) != len(editableMemoryFiles) {
		t.Fatalf("Files count = %d, want %d", len(ov.Files), len(editableMemoryFiles))
	}
	if ov.HistoryCount != 2 || ov.PendingEntries != 2 || len(ov.RecentHistory) != 2 {
		t.Errorf("unexpected history stats: %+v", ov)
	}
	if ov.RecentHistory[0].Cursor != 2 {
		t.Errorf("RecentHistory not newest-first: %+v", ov.RecentHistory)
	}

	// Write allowed file
	saved, err := r.WriteMemoryFile("MEMORY.md", "# Memory\n- Updated fact.\n")
	if err != nil {
		t.Fatalf("WriteMemoryFile: %v", err)
	}
	if !saved.Exists || saved.Path != "memory/MEMORY.md" {
		t.Errorf("saved = %+v", saved)
	}
	raw, err := os.ReadFile(filepath.Join(ws, "memory", "MEMORY.md"))
	if err != nil || string(raw) != "# Memory\n- Updated fact.\n" {
		t.Errorf("disk content = %q, %v", string(raw), err)
	}

	// Reject disallowed file names and traversal
	for _, bad := range []string{"../secret.txt", "history.jsonl", "AGENTS.md", ""} {
		if _, err := r.WriteMemoryFile(bad, "x"); !errors.Is(err, ErrInvalidMemoryFile) {
			t.Errorf("WriteMemoryFile(%q) = %v, want ErrInvalidMemoryFile", bad, err)
		}
	}
	// Reject oversized content
	if _, err := r.WriteMemoryFile("MEMORY.md", strings.Repeat("a", maxEditableFileBytes+1)); !errors.Is(err, ErrMemoryFileTooLarge) {
		t.Errorf("oversized WriteMemoryFile = %v, want ErrMemoryFileTooLarge", err)
	}
}
