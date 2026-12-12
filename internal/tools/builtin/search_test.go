package builtin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindFilesPatternsAndFilters(t *testing.T) {
	ws := newWS(t)
	files := []string{
		"README.md",
		"notes/2026/daily.md",
		"notes/2026/deep/ideas.MD",
		"notes/todo.txt",
		"data/health.json",
		".hidden.md",
		".obsidian/config.json",
		".git/HEAD",
		"node_modules/pkg/index.md",
	}
	for _, f := range files {
		writeFile(t, ws, f, "content\n")
	}

	tool := NewFindFiles(ws)

	// Simple filename glob matches at any depth, skipping hidden/.git/node_modules.
	res := run(t, tool, map[string]any{"pattern": "*.md"})
	if res.IsError {
		t.Fatalf("find *.md failed: %s", res.Content)
	}
	wantLines := []string{"README.md", filepath.Join("notes", "2026", "daily.md")}
	if res.Content != strings.Join(wantLines, "\n") {
		t.Errorf("find *.md =\n%s\nwant:\n%s", res.Content, strings.Join(wantLines, "\n"))
	}

	// Case-insensitive glob picks up .MD too.
	res = run(t, tool, map[string]any{"pattern": "*.md", "ignore_case": true})
	if res.IsError || !strings.Contains(res.Content, "ideas.MD") {
		t.Errorf("find *.md ignore_case = %+v", res)
	}

	// Double-star glob scoped to a subdirectory.
	res = run(t, tool, map[string]any{"pattern": "**/*.md", "path": "notes", "ignore_case": true})
	if res.IsError {
		t.Fatalf("find notes/**/*.md failed: %s", res.Content)
	}
	if !strings.Contains(res.Content, filepath.Join("notes", "2026", "daily.md")) ||
		!strings.Contains(res.Content, filepath.Join("notes", "2026", "deep", "ideas.MD")) ||
		strings.Contains(res.Content, "README.md") {
		t.Errorf("scoped find = %q", res.Content)
	}

	// include_hidden reveals dotfiles and .obsidian but still skips .git and node_modules.
	res = run(t, tool, map[string]any{"pattern": "**/*", "include_hidden": true})
	if res.IsError {
		t.Fatalf("include_hidden failed: %s", res.Content)
	}
	if !strings.Contains(res.Content, ".hidden.md") || !strings.Contains(res.Content, filepath.Join(".obsidian", "config.json")) {
		t.Errorf("expected hidden files in %q", res.Content)
	}
	if strings.Contains(res.Content, ".git") || strings.Contains(res.Content, "node_modules") {
		t.Errorf("should still skip .git and node_modules: %q", res.Content)
	}

	// Truncation at max_results.
	res = run(t, tool, map[string]any{"pattern": "*", "max_results": 2})
	if res.IsError || !strings.Contains(res.Content, "truncated at 2 matches") {
		t.Errorf("max_results truncation = %+v", res)
	}

	// Error cases.
	if res := run(t, tool, map[string]any{"pattern": ""}); !res.IsError {
		t.Error("expected error for empty pattern")
	}
	if res := run(t, tool, map[string]any{"pattern": "[bad"}); !res.IsError {
		t.Error("expected error for invalid glob")
	}
	if res := run(t, tool, map[string]any{"pattern": "*.md", "path": "README.md"}); !res.IsError {
		t.Error("expected error when path is a file")
	}
}

func TestSearchFilesRegexLiteralContextAndBinary(t *testing.T) {
	ws := newWS(t)
	writeFile(t, ws, "notes/health.md", strings.Join([]string{
		"# Daily Health",
		"Date: 2026-12-12",
		"steps=9123",
		"sleep=7.5h",
		"water=2L",
		"mood=great",
		"note: [TODO] (check weight)",
		"end",
	}, "\n")+"\n")
	writeFile(t, ws, "notes/other.txt", "Steps=4000\n")
	writeFile(t, ws, "notes/bin.dat", "steps=9999\x00binary\x00payload")
	writeFile(t, ws, "notes/minified.json", strings.Repeat("a", 400)+"NEEDLE_TOKEN"+strings.Repeat("b", 400)+"\n")

	tool := NewSearchFiles(ws)

	// Regex search skips binary files and respects case sensitivity by default.
	res := run(t, tool, map[string]any{"query": `steps=[0-9]+`})
	if res.IsError {
		t.Fatalf("regex search failed: %s", res.Content)
	}
	wantLine := filepath.Join("notes", "health.md") + ":3: steps=9123"
	if res.Content != wantLine {
		t.Errorf("regex search =\n%s\nwant:\n%s", res.Content, wantLine)
	}

	// Case-insensitive search matches both files; glob narrows back to *.md.
	res = run(t, tool, map[string]any{"query": "steps=", "ignore_case": true})
	if res.IsError || !strings.Contains(res.Content, "health.md:3:") || !strings.Contains(res.Content, "other.txt:1:") {
		t.Errorf("ignore_case search = %+v", res)
	}
	res = run(t, tool, map[string]any{"query": "steps=", "ignore_case": true, "glob": "*.md"})
	if res.IsError || !strings.Contains(res.Content, "health.md:3:") || strings.Contains(res.Content, "other.txt") {
		t.Errorf("glob-filtered search = %+v", res)
	}

	// Literal search handles regex metacharacters cleanly.
	res = run(t, tool, map[string]any{"query": "[TODO] (check", "literal": true})
	if res.IsError || !strings.Contains(res.Content, "health.md:7: note: [TODO] (check weight)") {
		t.Errorf("literal search = %+v", res)
	}

	// Context lines with hunk separator on a single-file path (line 5 skipped).
	res = run(t, tool, map[string]any{"query": `steps=|\[TODO\]`, "path": "notes/health.md", "context_lines": 1})
	if res.IsError {
		t.Fatalf("context search failed: %s", res.Content)
	}
	for _, want := range []string{
		"health.md-2- Date: 2026-12-12",
		"health.md:3: steps=9123",
		"health.md-4- sleep=7.5h",
		"\n--\n",
		"health.md-6- mood=great",
		"health.md:7: note: [TODO] (check weight)",
		"health.md-8- end",
	} {
		if !strings.Contains(res.Content, want) {
			t.Errorf("context output missing %q:\n%s", want, res.Content)
		}
	}

	// Long line truncation keeps the match visible.
	res = run(t, tool, map[string]any{"query": "NEEDLE_TOKEN"})
	if res.IsError || !strings.Contains(res.Content, "NEEDLE_TOKEN") || !strings.Contains(res.Content, "...") {
		t.Errorf("long line search = %+v", res)
	}

	// Invalid regex returns an error suggesting literal=true.
	if res := run(t, tool, map[string]any{"query": "[unclosed"}); !res.IsError || !strings.Contains(res.Content, "literal=true") {
		t.Errorf("invalid regex = %+v", res)
	}
}

func TestFindAndSearchSecurityAndAllowedPaths(t *testing.T) {
	ws := newWS(t)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.md"), []byte("TOP_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlinks inside workspace pointing outside must never be followed or leaked.
	if err := os.Symlink(outside, filepath.Join(ws.Root, "escape_dir")); err == nil {
		_ = os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(ws.Root, "escape.md"))
	}

	findTool := NewFindFiles(ws)
	searchTool := NewSearchFiles(ws)

	if res := run(t, findTool, map[string]any{"pattern": "*.md", "path": outside}); !res.IsError {
		t.Errorf("find outside workspace should fail: %+v", res)
	}
	if res := run(t, searchTool, map[string]any{"query": "TOP_SECRET", "path": outside}); !res.IsError {
		t.Errorf("search outside workspace should fail: %+v", res)
	}
	if res := run(t, findTool, map[string]any{"pattern": "*.md"}); res.IsError || strings.Contains(res.Content, "escape") || strings.Contains(res.Content, "secret") {
		t.Errorf("find leaked symlink escape: %+v", res)
	}
	if res := run(t, searchTool, map[string]any{"query": "TOP_SECRET"}); res.IsError || res.Content != "No matches found." {
		t.Errorf("search leaked symlink escape: %+v", res)
	}

	// Read-only allowed path works cleanly for both find_files and search_files,
	// returning paths usable directly with read_file.
	vaultDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	notePath := filepath.Join(vaultDir, "journal", "2026-12-12.md")
	if err := os.MkdirAll(filepath.Dir(notePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notePath, []byte("# Journal\nRan 5km today.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ws.AddAllowedPath(vaultDir, true); err != nil {
		t.Fatal(err)
	}

	res := run(t, findTool, map[string]any{"pattern": "*.md", "path": vaultDir})
	if res.IsError || res.Content != notePath {
		t.Fatalf("find in RO allowed path = %+v, want %q", res, notePath)
	}
	res = run(t, searchTool, map[string]any{"query": "5km", "path": vaultDir})
	if res.IsError || res.Content != notePath+":2: Ran 5km today." {
		t.Fatalf("search in RO allowed path = %+v", res)
	}
	// Verify returned path can be passed directly to read_file.
	if r := run(t, NewReadFile(ws), map[string]any{"path": notePath}); r.IsError || !strings.Contains(r.Content, "Ran 5km today.") {
		t.Errorf("read_file on returned path = %+v", r)
	}
}
