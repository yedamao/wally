package websocket

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yedamao/wally/internal/bus"
	"github.com/yedamao/wally/internal/channels"
	"github.com/yedamao/wally/internal/memory"
	"github.com/yedamao/wally/internal/providers"
	"github.com/yedamao/wally/internal/session"
)

func newMemoryTestMux(t *testing.T) *http.ServeMux {
	t.Helper()
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "memory"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "memory", "MEMORY.md"), []byte("# Memory\n- Favorite coffee: cortado\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	memStore := memory.NewStore(ws)
	if _, err := memStore.Append("Talked about cortado recipes.", "websocket:c1"); err != nil {
		t.Fatal(err)
	}
	sqlStore, err := session.OpenSQLite(filepath.Join(t.TempDir(), session.SQLiteFileName), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlStore.Close() })
	mgr := session.NewManager(sqlStore)
	s := session.New("websocket:c1")
	s.Append(providers.Message{Role: providers.RoleUser, Content: "I love a morning cortado."})
	if err := mgr.Save(s); err != nil {
		t.Fatal(err)
	}

	ch, err := New(Config{}, channels.Deps{Bus: bus.NewMessageBus(4)}, Options{
		Host:   "127.0.0.1",
		Memory: memory.NewRecaller(ws, memStore, mgr),
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	ch.Mount(mux)
	return mux
}

func TestMemoryUIEndpoints(t *testing.T) {
	mux := newMemoryTestMux(t)

	// GET /ui/memory
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18790"+MemoryPath, nil)
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /ui/memory = %d: %s", rec.Code, rec.Body.String())
	}
	var ov memory.MemoryOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if ov.HistoryCount != 1 || len(ov.Files) != 4 || !strings.Contains(ov.Files[0].Content, "cortado") {
		t.Errorf("unexpected overview: %+v", ov)
	}

	// GET /ui/memory/search
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18790"+MemorySearchPath+"?q=cortado&source=all", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /ui/memory/search = %d: %s", rec.Code, rec.Body.String())
	}
	var sr MemorySearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sr); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if len(sr.Hits) != 3 {
		t.Errorf("got %d hits, want 3 (session, history, file): %+v", len(sr.Hits), sr.Hits)
	}

	// Bad source -> 400
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18790"+MemorySearchPath+"?q=cortado&source=invalid", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad source status = %d, want 400", rec.Code)
	}

	// PUT /ui/memory/files/USER.md
	req = httptest.NewRequest(http.MethodPut, "http://127.0.0.1:18790/ui/memory/files/USER.md", strings.NewReader(`{"content":"# User\n- Tea too\n"}`))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT USER.md = %d: %s", rec.Code, rec.Body.String())
	}

	// PUT disallowed file -> 400
	req = httptest.NewRequest(http.MethodPut, "http://127.0.0.1:18790/ui/memory/files/config.json", strings.NewReader(`{"content":"nope"}`))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("disallowed file status = %d, want 400", rec.Code)
	}
}
