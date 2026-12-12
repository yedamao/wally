package memory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yedamao/wally/internal/fsutil"
	"github.com/yedamao/wally/internal/session"
)

const (
	// DefaultRecallLimit is the default number of hits returned by Recall.
	DefaultRecallLimit = 8
	// MaxRecallLimit caps one Recall call.
	MaxRecallLimit = 20
	// maxSnippetRunes bounds each returned snippet.
	maxSnippetRunes = 450
	// maxContextSnippetRunes bounds neighbouring context messages in a hit.
	maxContextSnippetRunes = 240
	// maxRecallFileBytes caps how much of a workspace markdown file is read
	// during recall or WebUI inspection.
	maxRecallFileBytes = 256 << 10
	// maxEditableFileBytes caps saves through the WebUI memory editor.
	maxEditableFileBytes = 128 << 10
)

// RecallSource selects which memory stores Recall searches.
type RecallSource string

const (
	SourceAll      RecallSource = "all"
	SourceSessions RecallSource = "sessions"
	SourceHistory  RecallSource = "history"
	SourceFiles    RecallSource = "files"
)

// SessionSearcher searches stored sessions. Both *session.Manager and
// *session.SQLiteStore implement it.
type SessionSearcher interface {
	Search(ctx context.Context, opts session.SearchOptions) ([]session.SearchHit, error)
}

// RecallOptions configures one Recall search.
type RecallOptions struct {
	Query      string
	Source     RecallSource
	SessionKey string
	Since      time.Time
	Limit      int
}

// RecallHit is one unified recall result across sessions, archived history
// summaries, and workspace memory files.
type RecallHit struct {
	Source     RecallSource             `json:"source"`
	Score      float64                  `json:"score"`
	SessionKey string                   `json:"session_key,omitempty"`
	Title      string                   `json:"title,omitempty"`
	Position   int                      `json:"position,omitempty"`
	Role       string                   `json:"role,omitempty"`
	Before     []session.ContextMessage `json:"before,omitempty"`
	After      []session.ContextMessage `json:"after,omitempty"`
	Cursor     int                      `json:"cursor,omitempty"`
	Path       string                   `json:"path,omitempty"`
	Heading    string                   `json:"heading,omitempty"`
	StartLine  int                      `json:"start_line,omitempty"`
	EndLine    int                      `json:"end_line,omitempty"`
	Timestamp  time.Time                `json:"timestamp,omitzero"`
	Snippet    string                   `json:"snippet"`

	fullMatch bool
}

// Recaller searches across past conversations, history.jsonl, and
// workspace memory files, and provides safe inspection/editing of the
// core memory files for the WebUI.
type Recaller struct {
	workspace string
	store     *Store
	sessions  SessionSearcher
	gitBin    string
}

// NewRecaller creates a Recaller rooted at workspace. store defaults to
// NewStore(workspace) when nil; sessions may be nil (session search is
// then skipped).
func NewRecaller(workspace string, store *Store, sessions SessionSearcher) *Recaller {
	if store == nil && workspace != "" {
		store = NewStore(workspace)
	}
	return &Recaller{
		workspace: workspace,
		store:     store,
		sessions:  sessions,
	}
}

// ParseRecallSource validates a source string ("" maps to SourceAll).
func ParseRecallSource(s string) (RecallSource, error) {
	switch RecallSource(strings.ToLower(strings.TrimSpace(s))) {
	case "", SourceAll:
		return SourceAll, nil
	case SourceSessions:
		return SourceSessions, nil
	case SourceHistory:
		return SourceHistory, nil
	case SourceFiles:
		return SourceFiles, nil
	default:
		return "", fmt.Errorf("unknown source %q (want all, sessions, history or files)", s)
	}
}

// Recall searches the requested memory sources and returns ranked hits.
func (r *Recaller) Recall(ctx context.Context, opts RecallOptions) ([]RecallHit, error) {
	src, err := ParseRecallSource(string(opts.Source))
	if err != nil {
		return nil, err
	}
	terms := extractRecallTerms(opts.Query)
	if len(terms) == 0 {
		return nil, nil
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultRecallLimit
	}
	if limit > MaxRecallLimit {
		limit = MaxRecallLimit
	}

	var hits []RecallHit
	if (src == SourceAll || src == SourceSessions) && r.sessions != nil {
		sh, err := r.searchSessions(ctx, opts, terms, limit)
		if err != nil {
			return nil, err
		}
		hits = append(hits, sh...)
	}
	if (src == SourceAll || src == SourceHistory) && r.store != nil {
		hh, err := r.searchHistory(opts, terms, limit)
		if err != nil {
			return nil, err
		}
		hits = append(hits, hh...)
	}
	if (src == SourceAll || src == SourceFiles) && r.workspace != "" && opts.SessionKey == "" {
		fh, err := r.searchFiles(terms, limit)
		if err != nil {
			return nil, err
		}
		hits = append(hits, fh...)
	}

	// If any source produced full-term matches, rank them ahead of
	// partial matches.
	slices.SortFunc(hits, func(a, b RecallHit) int {
		if a.fullMatch != b.fullMatch {
			if a.fullMatch {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if c := b.Timestamp.Compare(a.Timestamp); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Source, b.Source); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}

func (r *Recaller) searchSessions(ctx context.Context, opts RecallOptions, terms []string, limit int) ([]RecallHit, error) {
	found, err := r.sessions.Search(ctx, session.SearchOptions{
		Query:         opts.Query,
		SessionKey:    opts.SessionKey,
		Since:         opts.Since,
		Limit:         limit,
		ContextWindow: 1,
	})
	if err != nil {
		return nil, err
	}
	out := make([]RecallHit, 0, len(found))
	for _, h := range found {
		matched, _ := matchTerms(h.Content, terms)
		before := trimContextMessages(h.Before)
		after := trimContextMessages(h.After)
		// Normalize BM25 score into a stable positive range comparable
		// with file/history scores.
		score := 1.0 + math.Log1p(math.Max(0, h.Score))
		if matched == len(terms) {
			score += 1.0
		}
		out = append(out, RecallHit{
			Source:     SourceSessions,
			Score:      score,
			SessionKey: h.SessionKey,
			Title:      h.Title,
			Position:   h.Position,
			Role:       string(h.Role),
			Before:     before,
			After:      after,
			Timestamp:  h.UpdatedAt,
			Snippet:    excerptAround(h.Content, terms, maxSnippetRunes),
			fullMatch:  matched == len(terms),
		})
	}
	return out, nil
}

func trimContextMessages(in []session.ContextMessage) []session.ContextMessage {
	if len(in) == 0 {
		return nil
	}
	out := make([]session.ContextMessage, len(in))
	for i, m := range in {
		out[i] = session.ContextMessage{
			Position: m.Position,
			Role:     m.Role,
			Content:  trimRunes(strings.TrimSpace(m.Content), maxContextSnippetRunes),
		}
	}
	return out
}

func (r *Recaller) searchHistory(opts RecallOptions, terms []string, limit int) ([]RecallHit, error) {
	entries, err := r.store.Entries()
	if err != nil {
		return nil, err
	}
	var all, full []RecallHit
	for _, e := range entries {
		if opts.SessionKey != "" && e.SessionKey != opts.SessionKey {
			continue
		}
		ts, _ := time.ParseInLocation(timestampLayout, e.Timestamp, time.Local)
		if !opts.Since.IsZero() && !ts.IsZero() && ts.Before(opts.Since) {
			continue
		}
		matched, rawScore := matchTerms(e.Content, terms)
		if matched == 0 {
			continue
		}
		hit := RecallHit{
			Source:     SourceHistory,
			Score:      1.0 + rawScore,
			SessionKey: e.SessionKey,
			Cursor:     e.Cursor,
			Timestamp:  ts,
			Snippet:    excerptAround(e.Content, terms, maxSnippetRunes),
			fullMatch:  matched == len(terms),
		}
		if hit.fullMatch {
			hit.Score += 1.0
			full = append(full, hit)
		}
		all = append(all, hit)
	}
	if len(full) > 0 {
		all = full
	}
	slices.SortFunc(all, func(a, b RecallHit) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		return cmp.Compare(b.Cursor, a.Cursor)
	})
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

func (r *Recaller) searchFiles(terms []string, limit int) ([]RecallHit, error) {
	root, err := os.OpenRoot(r.workspace)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open workspace for recall: %w", err)
	}
	defer root.Close()

	paths := recallCandidateFiles(root)
	var all, full []RecallHit
	for _, rel := range paths {
		data, modTime, ok := readRootRegularFile(root, rel, maxRecallFileBytes)
		if !ok {
			continue
		}
		sections := splitMarkdownSections(string(data))
		for _, sec := range sections {
			haystack := sec.body
			if sec.heading != "" {
				haystack = sec.heading + "\n" + sec.body
			}
			matched, rawScore := matchTerms(haystack, terms)
			if matched == 0 {
				continue
			}
			// Small boost for curated memory/MEMORY.md and USER.md hits,
			// and for heading matches.
			score := 1.0 + rawScore
			if rel == Dir+"/"+LongTermFile || rel == "USER.md" {
				score += 0.35
			}
			if sec.heading != "" {
				if hm, _ := matchTerms(sec.heading, terms); hm > 0 {
					score += 0.25
				}
			}
			hit := RecallHit{
				Source:    SourceFiles,
				Score:     score,
				Path:      rel,
				Heading:   sec.heading,
				StartLine: sec.startLine,
				EndLine:   sec.endLine,
				Timestamp: modTime,
				Snippet:   excerptAround(sec.body, terms, maxSnippetRunes),
				fullMatch: matched == len(terms),
			}
			if hit.fullMatch {
				hit.Score += 1.0
				full = append(full, hit)
			}
			all = append(all, hit)
		}
	}
	if len(full) > 0 {
		all = full
	}
	slices.SortFunc(all, func(a, b RecallHit) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if c := b.Timestamp.Compare(a.Timestamp); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(a.StartLine, b.StartLine)
	})
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// recallCandidateFiles returns workspace-relative slash paths to search:
// the core memory/profile files, any additional memory/*.md files, and
// workspace skills/*/SKILL.md files.
func recallCandidateFiles(root *os.Root) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range []string{Dir + "/" + LongTermFile, "USER.md", "SOUL.md", "AGENTS.md", "HEARTBEAT.md"} {
		add(p)
	}
	if entries, err := fs.ReadDir(root.FS(), Dir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				add(path.Join(Dir, e.Name()))
			}
		}
	}
	if entries, err := fs.ReadDir(root.FS(), "skills"); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				add(path.Join("skills", e.Name(), "SKILL.md"))
			}
		}
	}
	return out
}

func readRootRegularFile(root *os.Root, rel string, maxBytes int64) ([]byte, time.Time, bool) {
	info, err := root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return nil, time.Time{}, false
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, time.Time{}, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, time.Time{}, false
	}
	return data, info.ModTime(), true
}

type mdSection struct {
	heading   string
	startLine int
	endLine   int
	body      string
}

func splitMarkdownSections(text string) []mdSection {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var (
		sections []mdSection
		curHead  string
		curStart = 1
		buf      []string
	)
	flush := func(endLine int) {
		body := strings.TrimSpace(strings.Join(buf, "\n"))
		if body != "" || curHead != "" {
			sections = append(sections, mdSection{
				heading:   curHead,
				startLine: curStart,
				endLine:   endLine,
				body:      body,
			})
		}
		buf = nil
	}
	for i, line := range lines {
		lineNo := i + 1
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") && len(trimmed) > 1 {
			// Verify valid ATX heading (# followed by space).
			hashes := 0
			for hashes < len(trimmed) && trimmed[hashes] == '#' {
				hashes++
			}
			if hashes <= 6 && hashes < len(trimmed) && trimmed[hashes] == ' ' {
				if len(buf) > 0 || curHead != "" {
					flush(lineNo - 1)
				}
				curHead = trimmed
				curStart = lineNo
				continue
			}
		}
		buf = append(buf, line)
	}
	flush(len(lines))
	return sections
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

func extractRecallTerms(q string) []string {
	var (
		terms []string
		seen  = map[string]bool{}
		cur   strings.Builder
		kind  int // 0=none, 1=word, 2=cjk
	)
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		t := cur.String()
		if !seen[t] {
			seen[t] = true
			terms = append(terms, t)
		}
		cur.Reset()
		kind = 0
	}
	for _, r := range q {
		switch {
		case isCJK(r):
			if kind == 1 {
				flush()
			}
			kind = 2
			cur.WriteRune(r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if kind == 2 {
				flush()
			}
			kind = 1
			cur.WriteRune(unicode.ToLower(r))
		default:
			flush()
		}
	}
	flush()
	return terms
}

func matchTerms(text string, terms []string) (matched int, score float64) {
	lower := strings.ToLower(text)
	for _, t := range terms {
		cnt := strings.Count(lower, t)
		if cnt > 0 {
			matched++
			score += 1.0 + 0.15*float64(min(cnt-1, 5))
		}
	}
	return matched, score
}

// excerptAround returns a bounded window of text centered around the first
// matching term so snippets stay focused and token-efficient.
func excerptAround(text string, terms []string, maxRunes int) string {
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	lower := strings.ToLower(text)
	bytePos := -1
	for _, t := range terms {
		if idx := strings.Index(lower, t); idx >= 0 && (bytePos < 0 || idx < bytePos) {
			bytePos = idx
		}
	}
	runes := []rune(text)
	if bytePos < 0 {
		return strings.TrimRight(string(runes[:maxRunes-1]), " \t\n") + "…"
	}
	// Map byte offset in lowercased text to an approximate rune index in text.
	runePos := utf8.RuneCountInString(lower[:bytePos])
	if runePos > len(runes) {
		runePos = len(runes)
	}
	lead := maxRunes / 4
	start := max(0, runePos-lead)
	end := min(len(runes), start+maxRunes)
	if end-start < maxRunes {
		start = max(0, end-maxRunes)
	}
	out := strings.TrimSpace(string(runes[start:end]))
	if start > 0 {
		out = "…" + out
	}
	if end < len(runes) {
		out = out + "…"
	}
	return out
}

func trimRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return strings.TrimRight(string(r[:maxRunes-1]), " \t\n") + "…"
}

// MemoryFileInfo describes one curated workspace memory/profile file for
// inspection and editing in the WebUI.
type MemoryFileInfo struct {
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Content   string    `json:"content"`
	Exists    bool      `json:"exists"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// DreamCommit is one recent commit from the workspace's memory git log.
type DreamCommit struct {
	Hash      string `json:"hash"`
	Timestamp string `json:"timestamp"`
	Subject   string `json:"subject"`
}

// MemoryOverview is returned by Recaller.Overview for the WebUI Memory page.
type MemoryOverview struct {
	Files          []MemoryFileInfo `json:"files"`
	HistoryCount   int              `json:"history_count"`
	DreamCursor    int              `json:"dream_cursor"`
	PendingEntries int              `json:"pending_entries"`
	RecentHistory  []Entry          `json:"recent_history"`
	Commits        []DreamCommit    `json:"commits"`
}

// editableFileSpec maps a short safe API name to its workspace-relative path.
type editableFileSpec struct {
	name string
	rel  string
}

var editableMemoryFiles = []editableFileSpec{
	{name: "MEMORY.md", rel: Dir + "/" + LongTermFile},
	{name: "USER.md", rel: "USER.md"},
	{name: "SOUL.md", rel: "SOUL.md"},
	{name: "HEARTBEAT.md", rel: "HEARTBEAT.md"},
}

// ErrInvalidMemoryFile is returned when a caller asks to edit a file not in
// the curated memory whitelist.
var ErrInvalidMemoryFile = errors.New("unsupported memory file")

// ErrMemoryFileTooLarge is returned when an edited file exceeds maxEditableFileBytes.
var ErrMemoryFileTooLarge = errors.New("memory file too large")

func resolveEditableFile(name string) (editableFileSpec, bool) {
	for _, f := range editableMemoryFiles {
		if f.name == name {
			return f, true
		}
	}
	return editableFileSpec{}, false
}

// Overview returns the curated memory files, history archive stats, recent
// entries (newest first, up to 20), and recent Dream git commits (up to 15).
func (r *Recaller) Overview(ctx context.Context) (MemoryOverview, error) {
	var ov MemoryOverview
	root, err := os.OpenRoot(r.workspace)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return ov, fmt.Errorf("open workspace: %w", err)
	}
	if root != nil {
		defer root.Close()
	}

	ov.Files = make([]MemoryFileInfo, 0, len(editableMemoryFiles))
	for _, spec := range editableMemoryFiles {
		info := MemoryFileInfo{Name: spec.name, Path: spec.rel}
		if root != nil {
			if data, modTime, ok := readRootRegularFile(root, spec.rel, maxRecallFileBytes); ok {
				info.Content = string(data)
				info.Exists = true
				info.UpdatedAt = modTime
			}
		}
		ov.Files = append(ov.Files, info)
	}

	if r.store != nil {
		entries, err := r.store.Entries()
		if err != nil {
			return ov, err
		}
		cursor, err := r.store.DreamCursor()
		if err != nil {
			return ov, err
		}
		ov.HistoryCount = len(entries)
		ov.DreamCursor = cursor
		for _, e := range entries {
			if e.Cursor > cursor {
				ov.PendingEntries++
			}
		}
		const maxRecent = 20
		start := max(0, len(entries)-maxRecent)
		recent := slices.Clone(entries[start:])
		slices.Reverse(recent)
		ov.RecentHistory = recent
	}
	if ov.RecentHistory == nil {
		ov.RecentHistory = []Entry{}
	}

	if r.workspace != "" {
		g := &gitStore{bin: r.gitBin, workspace: r.workspace}
		ov.Commits = g.recentCommits(ctx, 15)
	}
	if ov.Commits == nil {
		ov.Commits = []DreamCommit{}
	}
	return ov, nil
}

// WriteMemoryFile saves content to one of the whitelisted curated memory
// files (MEMORY.md, USER.md, SOUL.md, HEARTBEAT.md) atomically with mode 0600.
func (r *Recaller) WriteMemoryFile(name, content string) (MemoryFileInfo, error) {
	spec, ok := resolveEditableFile(name)
	if !ok {
		return MemoryFileInfo{}, fmt.Errorf("%w: %q", ErrInvalidMemoryFile, name)
	}
	if len(content) > maxEditableFileBytes {
		return MemoryFileInfo{}, fmt.Errorf("%w (max %d bytes)", ErrMemoryFileTooLarge, maxEditableFileBytes)
	}
	dst := filepath.Join(r.workspace, filepath.FromSlash(spec.rel))
	// Refuse overwriting symlinks or non-regular files.
	if st, err := os.Lstat(dst); err == nil {
		if !st.Mode().IsRegular() {
			return MemoryFileInfo{}, fmt.Errorf("%s is not a regular file", spec.rel)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return MemoryFileInfo{}, err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return MemoryFileInfo{}, err
	}
	if err := fsutil.WriteFileAtomic(dst, []byte(content), 0o600); err != nil {
		return MemoryFileInfo{}, err
	}
	st, _ := os.Stat(dst)
	var mod time.Time
	if st != nil {
		mod = st.ModTime()
	}
	return MemoryFileInfo{
		Name:      spec.name,
		Path:      spec.rel,
		Content:   content,
		Exists:    true,
		UpdatedAt: mod,
	}, nil
}
