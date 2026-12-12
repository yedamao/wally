package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/yedamao/wally/internal/security"
	"github.com/yedamao/wally/internal/tools"
)

const (
	defaultFindMaxResults   = 100
	maxFindMaxResults       = 500
	defaultSearchMaxResults = 50
	maxSearchMaxResults     = 200
	maxSearchContextLines   = 5
	maxSearchFileBytes      = 4 << 20 // 4 MiB per text file
	maxSearchLineChars      = 300
	maxWalkEntries          = 20000
)

// defaultSkipDirs are noisy/generated directories skipped by default during
// recursive walks unless explicitly named as the starting path.
var defaultSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	".next":        true,
	".nuxt":        true,
	"dist":         true,
	"target":       true,
	".idea":        true,
	".vscode":      true,
}

var errWalkLimit = errors.New("walk limit reached")

// FindFiles implements find_files (glob-based recursive file discovery).
type FindFiles struct{ ws *security.Workspace }

// NewFindFiles returns the find_files tool.
func NewFindFiles(ws *security.Workspace) *FindFiles { return &FindFiles{ws: ws} }

func (*FindFiles) Name() string { return "find_files" }
func (*FindFiles) Description() string {
	return "Find files by glob pattern (supports *, ?, **, [abc]). Skips .git, node_modules, and hidden files by default. Faster and safer than running find via exec, and works on read-only allowed paths."
}
func (*FindFiles) ReadOnly() bool { return true }
func (*FindFiles) Parameters() map[string]any {
	return tools.Object(map[string]any{
		"pattern":        tools.String("Glob pattern (e.g. \"*.md\", \"**/*.go\", \"2026/*health*.json\"). Patterns without \"/\" match filenames at any depth."),
		"path":           tools.String("Starting directory, relative to the workspace or absolute (default: workspace root)."),
		"max_results":    tools.Integer(fmt.Sprintf("Maximum files to return (default %d, max %d).", defaultFindMaxResults, maxFindMaxResults)),
		"ignore_case":    tools.Boolean("Case-insensitive pattern matching (default false)."),
		"include_hidden": tools.Boolean("Include hidden files and directories starting with '.' (default false)."),
	}, "pattern")
}

func (t *FindFiles) Execute(ctx context.Context, raw json.RawMessage) tools.Result {
	args, err := tools.DecodeArgs[struct {
		Pattern       string `json:"pattern"`
		Path          string `json:"path"`
		MaxResults    int    `json:"max_results"`
		IgnoreCase    bool   `json:"ignore_case"`
		IncludeHidden bool   `json:"include_hidden"`
	}](raw)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	pattern := strings.TrimSpace(args.Pattern)
	if pattern == "" {
		return tools.Errorf("pattern must not be empty")
	}
	matcher, err := compileGlob(pattern, args.IgnoreCase)
	if err != nil {
		return tools.Errorf("invalid pattern %q: %v", pattern, err)
	}
	maxRes := args.MaxResults
	if maxRes <= 0 {
		maxRes = defaultFindMaxResults
	}
	if maxRes > maxFindMaxResults {
		maxRes = maxFindMaxResults
	}
	target := args.Path
	if strings.TrimSpace(target) == "" {
		target = "."
	}

	root, rel, err := openTarget(t.ws, target, false)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	defer root.Close()

	info, err := root.Stat(rel)
	if err != nil {
		return tools.Errorf("find %s: %v", target, err)
	}
	if !info.IsDir() {
		return tools.Errorf("%s is not a directory", target)
	}

	walkStart := filepath.ToSlash(rel)
	if walkStart == "" {
		walkStart = "."
	}
	var (
		matches   []string
		truncated bool
		visited   int
	)
	walkErr := fs.WalkDir(root.FS(), walkStart, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if p == walkStart {
				return err
			}
			return nil // skip unreadable subdirectories/entries
		}
		visited++
		if visited > maxWalkEntries {
			truncated = true
			return errWalkLimit
		}
		if p == walkStart {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if shouldSkipDir(name, args.IncludeHidden) {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		if !args.IncludeHidden && strings.HasPrefix(name, ".") {
			return nil
		}
		relToBase := relativeWalkPath(p, walkStart)
		if !matcher.match(relToBase) {
			return nil
		}
		full := filepath.Join(root.Name(), filepath.FromSlash(p))
		matches = append(matches, t.ws.Rel(full))
		if len(matches) >= maxRes {
			truncated = true
			return errWalkLimit
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errWalkLimit) {
		return tools.Errorf("find %s: %v", target, walkErr)
	}
	if len(matches) == 0 {
		return tools.Text("No files found.")
	}
	slices.Sort(matches)
	out := strings.Join(matches, "\n")
	if truncated {
		out += fmt.Sprintf("\n\n(truncated at %d matches; narrow path or pattern to see more)", len(matches))
	}
	return tools.Text(out)
}

// SearchFiles implements search_files (ripgrep-style text content search).
type SearchFiles struct{ ws *security.Workspace }

// NewSearchFiles returns the search_files tool.
func NewSearchFiles(ws *security.Workspace) *SearchFiles { return &SearchFiles{ws: ws} }

func (*SearchFiles) Name() string { return "search_files" }
func (*SearchFiles) Description() string {
	return "Search text files for a regex or literal string and return file:line: content matches. Skips binary files, .git, node_modules, and hidden files by default. Faster and safer than grep via exec, and works on read-only allowed paths."
}
func (*SearchFiles) ReadOnly() bool { return true }
func (*SearchFiles) Parameters() map[string]any {
	return tools.Object(map[string]any{
		"query":          tools.String("Search pattern (RE2 regular expression by default, or plain text when literal=true)."),
		"path":           tools.String("File or directory to search, relative to the workspace or absolute (default: workspace root)."),
		"glob":           tools.String("Optional glob filter for file names/paths (e.g. \"*.md\", \"**/*.go\")."),
		"literal":        tools.Boolean("Treat query as a literal string instead of a regex (default false)."),
		"ignore_case":    tools.Boolean("Case-insensitive search (default false)."),
		"context_lines":  tools.Integer(fmt.Sprintf("Lines of context before and after each match (default 0, max %d).", maxSearchContextLines)),
		"max_results":    tools.Integer(fmt.Sprintf("Maximum matching lines to return (default %d, max %d).", defaultSearchMaxResults, maxSearchMaxResults)),
		"include_hidden": tools.Boolean("Include hidden files and directories starting with '.' (default false)."),
	}, "query")
}

func (t *SearchFiles) Execute(ctx context.Context, raw json.RawMessage) tools.Result {
	args, err := tools.DecodeArgs[struct {
		Query         string `json:"query"`
		Path          string `json:"path"`
		Glob          string `json:"glob"`
		Literal       bool   `json:"literal"`
		IgnoreCase    bool   `json:"ignore_case"`
		ContextLines  int    `json:"context_lines"`
		MaxResults    int    `json:"max_results"`
		IncludeHidden bool   `json:"include_hidden"`
	}](raw)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	if args.Query == "" {
		return tools.Errorf("query must not be empty")
	}
	expr := args.Query
	if args.Literal {
		expr = regexp.QuoteMeta(expr)
	}
	if args.IgnoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return tools.Errorf("invalid regex %q: %v (set literal=true for plain text search)", args.Query, err)
	}

	var fileFilter *globMatcher
	if g := strings.TrimSpace(args.Glob); g != "" {
		fileFilter, err = compileGlob(g, false)
		if err != nil {
			return tools.Errorf("invalid glob %q: %v", g, err)
		}
	}

	ctxLines := args.ContextLines
	if ctxLines < 0 {
		ctxLines = 0
	}
	if ctxLines > maxSearchContextLines {
		ctxLines = maxSearchContextLines
	}
	maxRes := args.MaxResults
	if maxRes <= 0 {
		maxRes = defaultSearchMaxResults
	}
	if maxRes > maxSearchMaxResults {
		maxRes = maxSearchMaxResults
	}

	target := args.Path
	if strings.TrimSpace(target) == "" {
		target = "."
	}

	root, rel, err := openTarget(t.ws, target, false)
	if err != nil {
		return tools.Errorf("%v", err)
	}
	defer root.Close()

	info, err := root.Stat(rel)
	if err != nil {
		return tools.Errorf("search %s: %v", target, err)
	}

	state := &searchCollector{
		re:           re,
		contextLines: ctxLines,
		maxMatches:   maxRes,
	}

	if !info.IsDir() {
		display := t.ws.Rel(filepath.Join(root.Name(), rel))
		if err := state.searchOneFile(ctx, root, rel, display); err != nil {
			return tools.Errorf("search %s: %v", target, err)
		}
	} else {
		walkStart := filepath.ToSlash(rel)
		if walkStart == "" {
			walkStart = "."
		}
		visited := 0
		walkErr := fs.WalkDir(root.FS(), walkStart, func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				if p == walkStart {
					return err
				}
				return nil
			}
			visited++
			if visited > maxWalkEntries {
				state.truncated = true
				return errWalkLimit
			}
			if p == walkStart {
				return nil
			}
			name := d.Name()
			if d.IsDir() {
				if shouldSkipDir(name, args.IncludeHidden) {
					return fs.SkipDir
				}
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
				return nil
			}
			if !args.IncludeHidden && strings.HasPrefix(name, ".") {
				return nil
			}
			if fileFilter != nil && !fileFilter.match(relativeWalkPath(p, walkStart)) {
				return nil
			}
			fileRel := filepath.FromSlash(p)
			display := t.ws.Rel(filepath.Join(root.Name(), fileRel))
			if err := state.searchOneFile(ctx, root, fileRel, display); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return err
				}
				return nil // skip unreadable or non-regular files during walk
			}
			if state.matches >= state.maxMatches {
				state.truncated = true
				return errWalkLimit
			}
			return nil
		})
		if walkErr != nil && !errors.Is(walkErr, errWalkLimit) {
			return tools.Errorf("search %s: %v", target, walkErr)
		}
	}

	if state.matches == 0 {
		return tools.Text("No matches found.")
	}
	out := strings.TrimRight(state.out.String(), "\n")
	if state.truncated {
		out += fmt.Sprintf("\n\n(truncated at %d matches across %d file(s); narrow path, glob, or query)", state.matches, state.filesMatched)
	}
	return tools.Text(out)
}

type searchCollector struct {
	re           *regexp.Regexp
	contextLines int
	maxMatches   int

	out          strings.Builder
	matches      int
	filesMatched int
	truncated    bool
}

type bufferedLine struct {
	num  int
	text string
}

func (c *searchCollector) searchOneFile(ctx context.Context, root *os.Root, rel, display string) error {
	f, err := openRegular(root, rel, display)
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() == 0 || info.Size() > maxSearchFileBytes {
		return nil
	}

	br := bufio.NewReader(f)
	if head, _ := br.Peek(binarySniffBytes); bytes.IndexByte(head, 0) >= 0 {
		return nil
	}

	var (
		before        []bufferedLine
		afterRemain   int
		lastPrinted   int
		matchedInFile bool
		lineNum       int
	)

	for {
		if lineNum%512 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		raw, cut, err := readLine(br, 4*maxLineChars)
		if len(raw) > 0 {
			lineNum++
			line := strings.TrimRight(string(raw), "\r\n")
			if loc := c.re.FindStringIndex(line); loc != nil {
				if !matchedInFile {
					if c.filesMatched > 0 && c.contextLines > 0 {
						c.out.WriteString("--\n")
					}
					matchedInFile = true
					c.filesMatched++
				} else if c.contextLines > 0 && lastPrinted > 0 && lineNum-len(before) > lastPrinted+1 {
					c.out.WriteString("--\n")
				}
				for _, b := range before {
					if b.num > lastPrinted {
						fmt.Fprintf(&c.out, "%s-%d- %s\n", display, b.num, formatSearchLine(b.text, nil, false))
						lastPrinted = b.num
					}
				}
				before = before[:0]
				fmt.Fprintf(&c.out, "%s:%d: %s\n", display, lineNum, formatSearchLine(line, loc, cut))
				lastPrinted = lineNum
				c.matches++
				afterRemain = c.contextLines
				if c.matches >= c.maxMatches {
					c.truncated = true
					return nil
				}
			} else if afterRemain > 0 {
				fmt.Fprintf(&c.out, "%s-%d- %s\n", display, lineNum, formatSearchLine(line, nil, cut))
				lastPrinted = lineNum
				afterRemain--
			} else if c.contextLines > 0 {
				before = append(before, bufferedLine{num: lineNum, text: line})
				if len(before) > c.contextLines {
					before = before[len(before)-c.contextLines:]
				}
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// formatSearchLine trims overlong lines around the match span (when present)
// so minified files cannot flood the model's context.
func formatSearchLine(line string, matchBytes []int, cut bool) string {
	runes := []rune(line)
	if len(runes) <= maxSearchLineChars {
		if cut {
			return line + "..."
		}
		return line
	}
	startRune := 0
	if len(matchBytes) == 2 && matchBytes[0] > 0 {
		matchRune := len([]rune(line[:matchBytes[0]]))
		if matchRune > maxSearchLineChars/2 {
			startRune = matchRune - maxSearchLineChars/3
		}
	}
	endRune := startRune + maxSearchLineChars
	if endRune > len(runes) {
		endRune = len(runes)
		startRune = max(0, endRune-maxSearchLineChars)
	}
	var b strings.Builder
	if startRune > 0 {
		b.WriteString("...")
	}
	b.WriteString(string(runes[startRune:endRune]))
	if endRune < len(runes) || cut {
		b.WriteString("...")
	}
	return b.String()
}

func shouldSkipDir(name string, includeHidden bool) bool {
	if defaultSkipDirs[name] {
		return true
	}
	return !includeHidden && strings.HasPrefix(name, ".")
}

func relativeWalkPath(p, walkStart string) string {
	if walkStart == "." {
		return p
	}
	return strings.TrimPrefix(p, walkStart+"/")
}

// globMatcher supports *, ?, [...], and ** path globs.
type globMatcher struct {
	segments   []string
	baseOnly   bool
	ignoreCase bool
}

func compileGlob(pattern string, ignoreCase bool) (*globMatcher, error) {
	pat := filepath.ToSlash(strings.TrimSpace(pattern))
	pat = strings.TrimPrefix(pat, "./")
	pat = strings.TrimPrefix(pat, "/")
	if pat == "" {
		return nil, errors.New("empty pattern")
	}
	if ignoreCase {
		pat = strings.ToLower(pat)
	}
	segs := strings.Split(pat, "/")
	for _, s := range segs {
		if s == "**" {
			continue
		}
		if _, err := path.Match(s, ""); err != nil {
			return nil, err
		}
	}
	return &globMatcher{
		segments:   segs,
		baseOnly:   len(segs) == 1 && segs[0] != "**",
		ignoreCase: ignoreCase,
	}, nil
}

func (g *globMatcher) match(relPath string) bool {
	target := filepath.ToSlash(relPath)
	if g.ignoreCase {
		target = strings.ToLower(target)
	}
	if g.baseOnly {
		ok, _ := path.Match(g.segments[0], path.Base(target))
		return ok
	}
	return matchSegments(g.segments, strings.Split(target, "/"))
}

func matchSegments(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Collapse consecutive ** segments.
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(name); i++ {
				if matchSegments(pat[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		ok, _ := path.Match(pat[0], name[0])
		if !ok {
			return false
		}
		pat = pat[1:]
		name = name[1:]
	}
	return len(name) == 0
}
