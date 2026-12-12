package session

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yedamao/wally/internal/providers"
)

func TestSQLiteSearchBasicAndContext(t *testing.T) {
	store := newSQLite(t)
	s1 := New("telegram:100")
	s1.Metadata["title"] = "Health"
	s1.Append(
		user("Where should I go for my dental checkup?"),
		toolCall("c1"),
		toolResult("c1"),
		assistant("Dr. Chen's dental clinic is at 450 Sutter St, phone 415-555-0192."),
		user("Great, please remember that for December."),
	)
	if err := s1.CommitSummary("Discussed Dr. Chen.", 4); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(s1); err != nil {
		t.Fatal(err)
	}

	s2 := New("websocket:chat-2")
	s2.Append(user("Deploy postgres on port 5432"), assistant("Configured postgres on 5432."))
	if err := store.Save(s2); err != nil {
		t.Fatal(err)
	}

	// Searches consolidated messages too, with surrounding user/assistant
	// context skipping intermediate tool calls/results.
	hits, err := store.Search(context.Background(), SearchOptions{Query: "Sutter dental"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("got %d hits, want 1: %+v", len(hits), hits)
	}
	h := hits[0]
	if h.SessionKey != "telegram:100" || h.Title != "Health" || h.Position != 3 || h.Role != providers.RoleAssistant {
		t.Errorf("unexpected hit metadata: %+v", h)
	}
	if len(h.Before) != 1 || !strings.Contains(h.Before[0].Content, "dental checkup") {
		t.Errorf("Before = %+v, want user message skipping tool rows", h.Before)
	}
	if len(h.After) != 1 || !strings.Contains(h.After[0].Content, "December") {
		t.Errorf("After = %+v, want follow-up user message", h.After)
	}

	// Prefix match: "dent" matches "dental".
	hits, err = store.Search(context.Background(), SearchOptions{Query: "dent"})
	if err != nil {
		t.Fatalf("prefix Search: %v", err)
	}
	if len(hits) < 2 {
		t.Errorf("prefix search got %d hits, want >= 2", len(hits))
	}

	// OR fallback when AND finds nothing for multi-term query.
	hits, err = store.Search(context.Background(), SearchOptions{Query: "postgres nonexistentxyz"})
	if err != nil {
		t.Fatalf("OR fallback Search: %v", err)
	}
	if len(hits) == 0 || hits[0].SessionKey != "websocket:chat-2" {
		t.Errorf("OR fallback = %+v, want websocket:chat-2", hits)
	}
}

func TestSQLiteSearchCJKAndMixed(t *testing.T) {
	store := newSQLite(t)
	s := New("weixin:alice")
	s.Append(
		user("下周三去北京出差，航班是 UA851"),
		assistant("已记录：下周三北京出差，航班 UA851。另外记得预约牙医。"),
	)
	if err := store.Save(s); err != nil {
		t.Fatal(err)
	}

	for _, q := range []string{"牙医", "北京", "北京 UA851", "下周三"} {
		hits, err := store.Search(context.Background(), SearchOptions{Query: q})
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		if len(hits) == 0 {
			t.Errorf("Search(%q) returned 0 hits", q)
		}
	}

	// Punctuation / FTS5 operators in user input never fail.
	for _, q := range []string{"", "!!!", `"unclosed`, "foo:bar* (test) -baz", "NOT OR AND"} {
		if _, err := store.Search(context.Background(), SearchOptions{Query: q}); err != nil {
			t.Errorf("Search(%q) errored: %v", q, err)
		}
	}
}

func TestSQLiteSearchFiltersAndSync(t *testing.T) {
	store := newSQLite(t)
	old := New("cli:old")
	old.Append(user("remember Tokyo hotel Shibuya"))
	old.UpdatedAt = time.Now().Add(-48 * time.Hour)
	if err := store.Save(old); err != nil {
		t.Fatal(err)
	}
	recent := New("cli:new")
	recent.Append(user("Tokyo ramen shop"))
	if err := store.Save(recent); err != nil {
		t.Fatal(err)
	}

	// SessionKey filter
	hits, err := store.Search(context.Background(), SearchOptions{Query: "Tokyo", SessionKey: "cli:old"})
	if err != nil || len(hits) != 1 || hits[0].SessionKey != "cli:old" {
		t.Fatalf("SessionKey filter = %+v, %v", hits, err)
	}

	// ExcludeSession filter
	hits, err = store.Search(context.Background(), SearchOptions{Query: "Tokyo", ExcludeSession: "cli:old"})
	if err != nil || len(hits) != 1 || hits[0].SessionKey != "cli:new" {
		t.Fatalf("ExcludeSession filter = %+v, %v", hits, err)
	}

	// Since filter
	hits, err = store.Search(context.Background(), SearchOptions{Query: "Tokyo", Since: time.Now().Add(-24 * time.Hour)})
	if err != nil || len(hits) != 1 || hits[0].SessionKey != "cli:new" {
		t.Fatalf("Since filter = %+v, %v", hits, err)
	}

	// Clearing and saving a session removes old FTS entries.
	old.Clear()
	old.Append(user("completely different topic"))
	if err := store.Save(old); err != nil {
		t.Fatal(err)
	}
	hits, err = store.Search(context.Background(), SearchOptions{Query: "Shibuya"})
	if err != nil || len(hits) != 0 {
		t.Errorf("after Clear, Shibuya hits = %+v, %v", hits, err)
	}

	// Deleting a session removes its FTS entries.
	if err := store.Delete("cli:new"); err != nil {
		t.Fatal(err)
	}
	hits, err = store.Search(context.Background(), SearchOptions{Query: "ramen"})
	if err != nil || len(hits) != 0 {
		t.Errorf("after Delete, ramen hits = %+v, %v", hits, err)
	}
}

func TestSQLiteMigrateV1ToV2BackfillsFTS(t *testing.T) {
	path := filepath.Join(t.TempDir(), SQLiteFileName)
	// Build a schema-v1 database manually without messages_fts.
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`CREATE TABLE schema_version (version INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO schema_version (version) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	if err := migrateSQLiteV1(tx); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO meta (key, value) VALUES (?, 'complete')`, metaJSONLImport); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixNano()
	if _, err := tx.Exec(`INSERT INTO sessions VALUES ('telegram:42', ?, ?, '{}', 0, '', 1)`, now, now); err != nil {
		t.Fatal(err)
	}
	rec, _ := encodeJSON(user("legacy database password rotation notes 密码"))
	if _, err := tx.Exec(`INSERT INTO messages VALUES ('telegram:42', 0, ?)`, rec); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// Reopening via OpenSQLite upgrades to v2 and backfills messages_fts.
	store := openSQLite(t, path, "")
	for _, q := range []string{"rotation", "密码"} {
		hits, err := store.Search(context.Background(), SearchOptions{Query: q})
		if err != nil {
			t.Fatalf("Search(%q) after migration: %v", q, err)
		}
		if len(hits) != 1 || hits[0].SessionKey != "telegram:42" {
			t.Errorf("Search(%q) after migration = %+v", q, hits)
		}
	}
}

func TestManagerSearchFallbackOnJSONL(t *testing.T) {
	store := NewJSONLStore(t.TempDir())
	mgr := NewManager(store)
	s := New("cli:direct")
	s.Append(user("remember my espresso grind setting is 18"), assistant("Got it, grind setting 18."))
	if err := mgr.Save(s); err != nil {
		t.Fatal(err)
	}
	hits, err := mgr.Search(context.Background(), SearchOptions{Query: "espresso grind"})
	if err != nil {
		t.Fatalf("Manager.Search fallback: %v", err)
	}
	if len(hits) != 1 || !strings.Contains(hits[0].Content, "18") {
		t.Errorf("fallback hits = %+v", hits)
	}
}
