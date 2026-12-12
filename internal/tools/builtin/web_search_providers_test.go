package builtin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWebSearchDuckDuckGo(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		gotQuery = r.URL.Query().Get("q")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><body>
			<div class="result result--ad">
				<a class="result__a" href="https://duckduckgo.com/y.js?ad_domain=ads.example">Sponsored Ad</a>
				<a class="result__snippet">Buy stuff</a>
			</div>
			<div class="result results_links">
				<a rel="nofollow" class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2F&amp;rut=abc">The <b>Go</b> Programming Language</a>
				<a class="result__snippet" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fgo.dev%2F">Build simple, &amp; secure software.</a>
			</div>
			<div class="result results_links">
				<a href="https://pkg.go.dev/std" class="result__a">Standard Library</a>
				<div class="result__snippet">Go standard library docs.</div>
			</div>
		</body></html>`)
	}))
	defer srv.Close()

	s := NewWebSearch(WebSearchConfig{Provider: "duckduckgo", URL: srv.URL, MaxResults: 5, Timeout: 5 * time.Second})
	s.retryDelay = time.Millisecond
	res := runSearch(t, s, `{"query":"golang stdlib"}`)
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Content)
	}
	if gotQuery != "golang stdlib" {
		t.Errorf("q = %q", gotQuery)
	}
	want := "Results for: golang stdlib\n\n" +
		"1. The Go Programming Language\n   https://go.dev/\n   Build simple, & secure software.\n" +
		"2. Standard Library\n   https://pkg.go.dev/std\n   Go standard library docs."
	if res.Content != want {
		t.Errorf("content =\n%s\nwant\n%s", res.Content, want)
	}
}

func TestWebSearchDuckDuckGoChallenge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `<div class="anomaly-modal">Unfortunately, bots use DuckDuckGo too.</div>`)
	}))
	defer srv.Close()
	s := NewWebSearch(WebSearchConfig{Provider: "duckduckgo", URL: srv.URL, Timeout: 5 * time.Second})
	res := runSearch(t, s, `{"query":"test"}`)
	if !res.IsError || !strings.Contains(res.Content, "bot challenge") {
		t.Errorf("challenge result = %+v", res)
	}
}

func TestWebSearchTavily(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer tvly-secret" {
			t.Errorf("unexpected req: %s auth=%q", r.Method, r.Header.Get("Authorization"))
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode: %v", err)
		}
		if req["query"] != "rust async" || req["max_results"] != float64(3) {
			t.Errorf("body = %v", req)
		}
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"results":[{"title":"Tokio","url":"https://tokio.rs","content":"Async runtime for Rust."}]}`)
	}))
	defer srv.Close()

	// Missing key fails cleanly.
	noKey := NewWebSearch(WebSearchConfig{Provider: "tavily", URL: srv.URL})
	if res := runSearch(t, noKey, `{"query":"q"}`); !res.IsError || !strings.Contains(res.Content, "TAVILY_API_KEY") {
		t.Errorf("missing key = %+v", res)
	}

	s := NewWebSearch(WebSearchConfig{Provider: "tavily", APIKey: "tvly-secret", URL: srv.URL, Timeout: 5 * time.Second})
	s.retryDelay = time.Millisecond
	res := runSearch(t, s, `{"query":"rust async","count":3}`)
	if res.IsError || !strings.Contains(res.Content, "1. Tokio\n   https://tokio.rs\n   Async runtime for Rust.") {
		t.Fatalf("tavily result = %+v", res)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want 2 (1 retry)", calls.Load())
	}
}

func TestWebSearchBrave(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Subscription-Token") != "brv-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("q") != "sqlite fts5" || r.URL.Query().Get("count") != "4" {
			t.Errorf("query = %v", r.URL.Query())
		}
		fmt.Fprint(w, `{"web":{"results":[{"title":"FTS5","url":"https://sqlite.org/fts5.html","description":"Full-text search extension.","age":"2 days ago"}]}}`)
	}))
	defer srv.Close()

	s := NewWebSearch(WebSearchConfig{Provider: "brave", APIKey: "brv-key", URL: srv.URL, Timeout: 5 * time.Second})
	res := runSearch(t, s, `{"query":"sqlite fts5","count":4}`)
	if res.IsError || !strings.Contains(res.Content, "1. FTS5\n   https://sqlite.org/fts5.html\n   2 days ago\nFull-text search extension.") {
		t.Fatalf("brave result = %+v", res)
	}

	badKey := NewWebSearch(WebSearchConfig{Provider: "brave", APIKey: "wrong", URL: srv.URL})
	if res := runSearch(t, badKey, `{"query":"q"}`); !res.IsError || !strings.Contains(res.Content, "HTTP 401") {
		t.Errorf("bad brave key = %+v", res)
	}
}

func TestWebSearchSearXNG(t *testing.T) {
	var gotPath, gotFormat, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotFormat = r.URL.Query().Get("format")
		gotAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, `{"results":[{"title":"Local Wiki","url":"https://wiki.example","content":"Self-hosted docs.","publishedDate":"2026-11-01"}]}`)
	}))
	defer srv.Close()

	noURL := NewWebSearch(WebSearchConfig{Provider: "searxng"})
	if res := runSearch(t, noURL, `{"query":"q"}`); !res.IsError || !strings.Contains(res.Content, "SEARXNG_URL") {
		t.Errorf("missing URL = %+v", res)
	}

	s := NewWebSearch(WebSearchConfig{Provider: "searxng", URL: srv.URL, APIKey: "opt-key", Timeout: 5 * time.Second})
	res := runSearch(t, s, `{"query":"wiki"}`)
	if res.IsError {
		t.Fatalf("searxng error: %s", res.Content)
	}
	if gotPath != "/search" || gotFormat != "json" || gotAuth != "Bearer opt-key" {
		t.Errorf("req path=%q format=%q auth=%q", gotPath, gotFormat, gotAuth)
	}
	if !strings.Contains(res.Content, "1. Local Wiki\n   https://wiki.example\n   2026-11-01\nSelf-hosted docs.") {
		t.Errorf("searxng content = %s", res.Content)
	}
}
