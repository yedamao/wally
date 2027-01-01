package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"
)

// DeferredMode controls when MCP tools are withheld from the initial model
// tool list and discovered on demand via search_tools.
type DeferredMode string

const (
	// DeferredOff sends every MCP tool schema upfront on every iteration.
	DeferredOff DeferredMode = "off"
	// DeferredAuto defers MCP tools once their count reaches Threshold.
	DeferredAuto DeferredMode = "auto"
	// DeferredOn always defers MCP tools whenever at least one is registered.
	DeferredOn DeferredMode = "on"

	// DefaultDeferredThreshold is the default minimum MCP tool count before
	// DeferredAuto activates deferred loading.
	DefaultDeferredThreshold = 20

	// SearchToolsName is the name of the built-in discovery tool exposed when
	// deferred MCP loading is active.
	SearchToolsName = "search_tools"

	defaultSearchLimit    = 10
	maxSearchLimit        = 25
	maxBrowseNamesPerSrv  = 30
	maxToolDescRunes      = 160
	maxCatalogToolsPerSrv = 60
)

// DeferredPolicy configures deferred MCP tool loading on a Registry.
type DeferredPolicy struct {
	Mode      DeferredMode
	Threshold int
}

func normalizeDeferredPolicy(p DeferredPolicy) DeferredPolicy {
	mode := DeferredMode(strings.ToLower(strings.TrimSpace(string(p.Mode))))
	switch mode {
	case DeferredAuto, DeferredOn, DeferredOff:
	default:
		mode = DeferredOff
	}
	threshold := p.Threshold
	if threshold <= 0 {
		threshold = DefaultDeferredThreshold
	}
	return DeferredPolicy{Mode: mode, Threshold: threshold}
}

// ActivatedTools tracks deferred MCP tools activated during one agent run,
// preserving insertion order so ActiveDefinitions stays append-only and
// prompt-cache friendly across iterations. It is safe for concurrent use.
type ActivatedTools struct {
	mu    sync.RWMutex
	seen  map[string]bool
	order []string
}

type activatedToolsKey struct{}

// NewActivatedTools returns a new activation set seeded with initial names in
// order.
func NewActivatedTools(initial ...string) *ActivatedTools {
	a := &ActivatedTools{seen: map[string]bool{}}
	a.Activate(initial...)
	return a
}

// WithActivatedTools attaches an ActivatedTools tracker to ctx and returns
// both. Initial tool names (such as those already referenced in session
// history) are seeded in order.
func WithActivatedTools(ctx context.Context, initial ...string) (context.Context, *ActivatedTools) {
	a := NewActivatedTools(initial...)
	return context.WithValue(ctx, activatedToolsKey{}, a), a
}

// ActivateTools marks names as activated in the ActivatedTools attached to ctx
// (if any) and returns how many new names were added.
func ActivateTools(ctx context.Context, names ...string) int {
	a, ok := ctx.Value(activatedToolsKey{}).(*ActivatedTools)
	if !ok || a == nil {
		return 0
	}
	return a.Activate(names...)
}

// Activate adds names to a in order, ignoring empty or already-present names,
// and returns the count of newly added names.
func (a *ActivatedTools) Activate(names ...string) int {
	if a == nil || len(names) == 0 {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.seen == nil {
		a.seen = map[string]bool{}
	}
	added := 0
	for _, n := range names {
		if n == "" || a.seen[n] {
			continue
		}
		a.seen[n] = true
		a.order = append(a.order, n)
		added++
	}
	return added
}

// Has reports whether name is activated.
func (a *ActivatedTools) Has(name string) bool {
	if a == nil {
		return false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.seen[name]
}

// Order returns a copy of the activated tool names in activation order.
func (a *ActivatedTools) Order() []string {
	if a == nil {
		return nil
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return slices.Clone(a.order)
}

// Len returns the number of activated tool names.
func (a *ActivatedTools) Len() int {
	if a == nil {
		return 0
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	return len(a.order)
}

// DeferredActive reports whether deferred MCP tool loading is currently active
// for r given its policy and registered MCP tools.
func (r *Registry) DeferredActive() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.deferredActiveLocked()
}

// DeferredCount returns the number of MCP tools currently registered in r.
func (r *Registry) DeferredCount() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.mcpCountLocked()
}

func (r *Registry) deferredActiveLocked() bool {
	if r.excludeSearchTools {
		return false
	}
	switch r.deferred.Mode {
	case DeferredOn:
		return r.mcpCountLocked() > 0
	case DeferredAuto:
		threshold := r.deferred.Threshold
		if threshold <= 0 {
			threshold = DefaultDeferredThreshold
		}
		return r.mcpCountLocked() >= threshold
	default:
		return false
	}
}

func (r *Registry) mcpCountLocked() int {
	n := 0
	for _, t := range r.tools {
		if isMCPTool(t) {
			n++
		}
	}
	return n
}

// ActiveDefinitions returns the tool definitions to send to the model.
// When deferred MCP loading is inactive, it behaves identically to Definitions.
// When active, it returns all non-MCP tools plus search_tools (sorted by name
// for a cache-stable prefix), followed by only the MCP tools present in
// activated (in activation order, keeping the prefix append-only across
// iterations).
func (r *Registry) ActiveDefinitions(activated *ActivatedTools) []Definition {
	if !r.DeferredActive() {
		return r.Definitions()
	}
	order := activated.Order()

	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.deferredActiveLocked() {
		// Policy or tool set changed between checks; fall back cleanly.
		defs := make([]Definition, 0, len(r.tools))
		for _, t := range r.tools {
			defs = append(defs, definitionOf(t))
		}
		sortDefinitions(defs)
		return defs
	}

	builtins := make([]Definition, 0, len(r.tools))
	hasCustomSearch := false
	for _, t := range r.tools {
		if isMCPTool(t) {
			continue
		}
		if t.Name() == SearchToolsName {
			hasCustomSearch = true
		}
		builtins = append(builtins, definitionOf(t))
	}
	if !hasCustomSearch && !r.excludeSearchTools {
		st := &searchTool{reg: r}
		builtins = append(builtins, definitionOf(st))
	}
	slices.SortFunc(builtins, func(a, b Definition) int {
		return strings.Compare(a.Name, b.Name)
	})

	out := make([]Definition, 0, len(builtins)+len(order))
	out = append(out, builtins...)
	for _, name := range order {
		t, ok := r.tools[name]
		if !ok || !isMCPTool(t) {
			continue
		}
		out = append(out, definitionOf(t))
	}
	return out
}

// DeferredSummary returns a compact markdown section listing deferred MCP
// servers and tool counts for the system prompt, or "" when deferred MCP
// loading is not active.
func (r *Registry) DeferredSummary() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.deferredActiveLocked() {
		return ""
	}
	counts := map[string]int{}
	total := 0
	for _, t := range r.tools {
		if !isMCPTool(t) {
			continue
		}
		counts[mcpServerName(t)]++
		total++
	}
	if total == 0 {
		return ""
	}
	servers := slices.Sorted(maps.Keys(counts))
	var b strings.Builder
	fmt.Fprintf(&b, "# Deferred MCP Tools\n\n%d MCP tools across %d %s are loaded on demand to keep context lean:\n",
		total, len(servers), plural(len(servers), "server", "servers"))
	for _, srv := range servers {
		fmt.Fprintf(&b, "- %s (%d %s)\n", srv, counts[srv], plural(counts[srv], "tool", "tools"))
	}
	fmt.Fprintf(&b, "\nCall `%s` with keywords, a `server` name, or exact `names` to discover and load the MCP tools you need before calling them.", SearchToolsName)
	return b.String()
}

func (r *Registry) availableSummary() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.deferredActiveLocked() {
		names := make([]string, 0, len(r.tools))
		for n := range r.tools {
			names = append(names, n)
		}
		slices.Sort(names)
		return strings.Join(names, ", ")
	}
	var names []string
	hasCustomSearch := false
	mcpCount := 0
	for n, t := range r.tools {
		if isMCPTool(t) {
			mcpCount++
			continue
		}
		if n == SearchToolsName {
			hasCustomSearch = true
		}
		names = append(names, n)
	}
	if !hasCustomSearch && !r.excludeSearchTools {
		names = append(names, SearchToolsName)
	}
	slices.Sort(names)
	return fmt.Sprintf("%s (+%d deferred MCP tools; use %s to discover them)", strings.Join(names, ", "), mcpCount, SearchToolsName)
}

func definitionOf(t Tool) Definition {
	return Definition{Name: t.Name(), Description: t.Description(), Parameters: t.Parameters()}
}

func sortDefinitions(defs []Definition) {
	slices.SortFunc(defs, func(a, b Definition) int {
		am, bm := strings.HasPrefix(a.Name, mcpPrefix), strings.HasPrefix(b.Name, mcpPrefix)
		if am != bm {
			if am {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Name, b.Name)
	})
}

func isMCPTool(t Tool) bool {
	if t == nil {
		return false
	}
	if _, ok := t.(MCPTool); ok {
		return true
	}
	return strings.HasPrefix(t.Name(), mcpPrefix)
}

func mcpServerName(t Tool) string {
	if mt, ok := t.(MCPTool); ok {
		if s := strings.TrimSpace(mt.MCPServer()); s != "" {
			return s
		}
	}
	if desc := t.Description(); strings.HasPrefix(desc, "[MCP ") {
		if end := strings.IndexByte(desc, ']'); end > len("[MCP ") {
			return strings.TrimSpace(desc[len("[MCP "):end])
		}
	}
	if rest, ok := strings.CutPrefix(t.Name(), mcpPrefix); ok {
		if srv, _, ok := strings.Cut(rest, "_"); ok && srv != "" {
			return srv
		}
	}
	return "mcp"
}

func mcpRemoteName(t Tool) string {
	if mt, ok := t.(MCPTool); ok {
		if s := strings.TrimSpace(mt.MCPRemoteName()); s != "" {
			return s
		}
	}
	if rest, ok := strings.CutPrefix(t.Name(), mcpPrefix); ok {
		if _, remote, ok := strings.Cut(rest, "_"); ok && remote != "" {
			return remote
		}
	}
	return t.Name()
}

func cleanMCPDescription(t Tool) string {
	desc := strings.TrimSpace(t.Description())
	if strings.HasPrefix(desc, "[MCP ") {
		if end := strings.IndexByte(desc, ']'); end > 0 {
			desc = strings.TrimSpace(desc[end+1:])
		}
	}
	return strings.Join(strings.Fields(desc), " ")
}

type mcpEntry struct {
	tool       Tool
	name       string
	remote     string
	server     string
	desc       string
	required   []string
	paramNames []string
	paramText  string
	nameTokens map[string]bool
}

func (r *Registry) mcpCatalog() []mcpEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entries := make([]mcpEntry, 0, len(r.tools))
	for _, t := range r.tools {
		if !isMCPTool(t) {
			continue
		}
		schema := t.Parameters()
		props := properties(schema)
		pNames := slices.Sorted(maps.Keys(props))
		var pText strings.Builder
		for _, pn := range pNames {
			pText.WriteString(pn)
			pText.WriteByte(' ')
			if pm, ok := props[pn].(map[string]any); ok {
				if d, _ := pm["description"].(string); d != "" {
					pText.WriteString(d)
					pText.WriteByte(' ')
				}
			}
		}
		remote := mcpRemoteName(t)
		toks := map[string]bool{}
		for _, tok := range splitIdentifierTokens(t.Name()) {
			toks[tok] = true
		}
		for _, tok := range splitIdentifierTokens(remote) {
			toks[tok] = true
		}
		entries = append(entries, mcpEntry{
			tool:       t,
			name:       t.Name(),
			remote:     remote,
			server:     mcpServerName(t),
			desc:       cleanMCPDescription(t),
			required:   requiredNames(schema),
			paramNames: pNames,
			paramText:  strings.ToLower(pText.String()),
			nameTokens: toks,
		})
	}
	slices.SortFunc(entries, func(a, b mcpEntry) int {
		return strings.Compare(a.name, b.name)
	})
	return entries
}

// searchTool is the built-in discovery tool synthesized by Registry when
// deferred MCP loading is active.
type searchTool struct {
	reg *Registry
}

func (s *searchTool) Name() string { return SearchToolsName }
func (s *searchTool) Description() string {
	return "Search and load deferred MCP tools on demand. Matching tools become immediately available to call on the next step. " +
		"Pass keywords in query, filter by server, or pass exact names. Omit query (or pass '*') to list available MCP servers and tool names."
}
func (s *searchTool) Parameters() map[string]any {
	return Object(map[string]any{
		"query":  String("Keywords to match against MCP tool names, server names, descriptions, and parameters. Omit or pass '*' to browse servers and tool names."),
		"server": String("Optional MCP server name filter (exact or substring match)."),
		"names": map[string]any{
			"type":        "array",
			"description": "Optional exact MCP tool names (full mcp_* name or remote tool name) to load directly.",
			"items":       map[string]any{"type": "string"},
		},
		"limit": Integer("Maximum number of matching tools to load (default 10, max 25)."),
	})
}
func (s *searchTool) ReadOnly() bool { return true }

type searchToolsArgs struct {
	Query  string   `json:"query"`
	Server string   `json:"server"`
	Names  []string `json:"names"`
	Limit  int      `json:"limit"`
}

func (s *searchTool) Execute(ctx context.Context, raw json.RawMessage) Result {
	args, err := DecodeArgs[searchToolsArgs](raw)
	if err != nil {
		return Errorf("%v", err)
	}
	limit := args.Limit
	if limit <= 0 {
		limit = defaultSearchLimit
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	query := strings.TrimSpace(args.Query)
	serverFilter := strings.TrimSpace(args.Server)

	all := s.reg.mcpCatalog()
	if len(all) == 0 {
		return Text("No deferred MCP tools are currently registered.")
	}

	candidates := filterByServer(all, serverFilter)
	if len(candidates) == 0 {
		return Text(fmt.Sprintf("No MCP server matches %q.\n\n%s", serverFilter, formatServerOverview(all)))
	}

	// 1. Direct name activation when names are provided.
	var activated []mcpEntry
	activatedSet := map[string]bool{}
	var missing []string
	if len(args.Names) > 0 {
		for _, want := range args.Names {
			want = strings.TrimSpace(want)
			if want == "" {
				continue
			}
			matched := matchByName(candidates, want)
			if len(matched) == 0 {
				missing = append(missing, want)
				continue
			}
			for _, e := range matched {
				if !activatedSet[e.name] {
					activatedSet[e.name] = true
					activated = append(activated, e)
				}
			}
		}
	}

	// 2. Browse mode (no names, and empty or "*" query).
	if len(args.Names) == 0 && (query == "" || query == "*") {
		if serverFilter == "" {
			return Text(formatServerOverview(all))
		}
		if len(candidates) <= limit {
			names := make([]string, len(candidates))
			for i, e := range candidates {
				names[i] = e.name
			}
			ActivateTools(ctx, names...)
			var b strings.Builder
			fmt.Fprintf(&b, "Loaded all %d MCP %s matching server %q (now available to call directly):\n",
				len(candidates), plural(len(candidates), "tool", "tools"), serverFilter)
			for _, e := range candidates {
				writeToolLine(&b, e)
			}
			return Text(b.String())
		}
		return Text(formatServerCatalog(serverFilter, candidates))
	}

	// 3. Keyword search when query is non-empty and not "*".
	totalQueryMatches := 0
	if query != "" && query != "*" {
		scored := scoreEntries(candidates, query)
		totalQueryMatches = len(scored)
		addedFromQuery := 0
		for _, sc := range scored {
			if addedFromQuery >= limit {
				break
			}
			if !activatedSet[sc.entry.name] {
				activatedSet[sc.entry.name] = true
				activated = append(activated, sc.entry)
				addedFromQuery++
			}
		}
	}

	if len(activated) == 0 {
		var b strings.Builder
		if len(missing) > 0 {
			fmt.Fprintf(&b, "No MCP tools found for names: %s.\n", strings.Join(missing, ", "))
		}
		if query != "" && query != "*" {
			fmt.Fprintf(&b, "No MCP tools matched query %q", query)
			if serverFilter != "" {
				fmt.Fprintf(&b, " on server %q", serverFilter)
			}
			b.WriteString(".\n")
		}
		b.WriteByte('\n')
		b.WriteString(formatServerOverview(all))
		return Text(b.String())
	}

	// Sort activated batch alphabetically before recording so activation order
	// within a single search call is deterministic.
	slices.SortFunc(activated, func(a, b mcpEntry) int {
		return strings.Compare(a.name, b.name)
	})
	names := make([]string, len(activated))
	for i, e := range activated {
		names[i] = e.name
	}
	ActivateTools(ctx, names...)

	var b strings.Builder
	if totalQueryMatches > len(activated) && len(args.Names) == 0 {
		fmt.Fprintf(&b, "Loaded %d of %d matching MCP tools (now available to call directly):\n", len(activated), totalQueryMatches)
	} else {
		fmt.Fprintf(&b, "Loaded %d MCP %s (now available to call directly):\n", len(activated), plural(len(activated), "tool", "tools"))
	}
	for _, e := range activated {
		writeToolLine(&b, e)
	}
	if len(missing) > 0 {
		fmt.Fprintf(&b, "\nNot found: %s\n", strings.Join(missing, ", "))
	}
	if totalQueryMatches > len(activated) && len(args.Names) == 0 {
		fmt.Fprintf(&b, "\n(%d more matched; refine `query`, filter by `server`, or increase `limit` up to %d.)",
			totalQueryMatches-len(activated), maxSearchLimit)
	}
	return Text(strings.TrimRight(b.String(), "\n"))
}

func filterByServer(entries []mcpEntry, serverFilter string) []mcpEntry {
	if serverFilter == "" {
		return entries
	}
	want := strings.ToLower(serverFilter)
	var exact, sub []mcpEntry
	for _, e := range entries {
		srv := strings.ToLower(e.server)
		if srv == want {
			exact = append(exact, e)
		} else if strings.Contains(srv, want) {
			sub = append(sub, e)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return sub
}

func matchByName(entries []mcpEntry, want string) []mcpEntry {
	wl := strings.ToLower(want)
	var exact, remote []mcpEntry
	for _, e := range entries {
		if strings.ToLower(e.name) == wl {
			exact = append(exact, e)
		} else if strings.ToLower(e.remote) == wl {
			remote = append(remote, e)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return remote
}

type scoredEntry struct {
	entry mcpEntry
	score int
}

func scoreEntries(entries []mcpEntry, query string) []scoredEntry {
	ql := strings.ToLower(strings.TrimSpace(query))
	if ql == "" {
		return nil
	}
	tokens := splitQueryTokens(ql)
	var scored []scoredEntry
	for _, e := range entries {
		nameL := strings.ToLower(e.name)
		remoteL := strings.ToLower(e.remote)
		srvL := strings.ToLower(e.server)
		descL := strings.ToLower(e.desc)

		score := 0
		if nameL == ql || remoteL == ql {
			score += 100
		}
		if strings.Contains(remoteL, ql) || strings.Contains(nameL, ql) {
			score += 50
		}
		if strings.Contains(descL, ql) {
			score += 30
		}
		if strings.Contains(srvL, ql) {
			score += 15
		}

		matchedTokens := 0
		for _, tok := range tokens {
			tokScore := 0
			if e.nameTokens[tok] {
				tokScore += 20
			} else if strings.Contains(remoteL, tok) || strings.Contains(nameL, tok) {
				tokScore += 12
			}
			if strings.Contains(srvL, tok) {
				tokScore += 10
			}
			if strings.Contains(descL, tok) {
				tokScore += 8
			}
			if strings.Contains(e.paramText, tok) {
				tokScore += 4
			}
			if tokScore > 0 {
				matchedTokens++
				score += tokScore
			}
		}
		if len(tokens) > 1 && matchedTokens == len(tokens) {
			score += 15
		}
		if score > 0 {
			scored = append(scored, scoredEntry{entry: e, score: score})
		}
	}
	slices.SortFunc(scored, func(a, b scoredEntry) int {
		if c := cmp.Compare(b.score, a.score); c != 0 {
			return c
		}
		return strings.Compare(a.entry.name, b.entry.name)
	})
	return scored
}

// splitQueryTokens splits a lowercased search query into unique search terms.
func splitQueryTokens(q string) []string {
	parts := strings.FieldsFunc(q, func(r rune) bool {
		return unicode.IsSpace(r) || r == '_' || r == '-' || r == '/' || r == ':' || r == '.' || r == ',' || r == '，' || r == '、'
	})
	seen := map[string]bool{}
	var out []string
	for _, p := range parts {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// splitIdentifierTokens splits snake_case, kebab-case, and camelCase
// identifiers into lowercased word tokens.
func splitIdentifierTokens(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	runes := []rune(s)
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if i > 0 && unicode.IsUpper(r) && len(cur) > 0 {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

func formatServerOverview(entries []mcpEntry) string {
	byServer := map[string][]mcpEntry{}
	for _, e := range entries {
		byServer[e.server] = append(byServer[e.server], e)
	}
	servers := slices.Sorted(maps.Keys(byServer))
	var b strings.Builder
	fmt.Fprintf(&b, "Available deferred MCP tools (%d total across %d %s):\n",
		len(entries), len(servers), plural(len(servers), "server", "servers"))
	for _, srv := range servers {
		list := byServer[srv]
		shown := list
		more := 0
		if len(shown) > maxBrowseNamesPerSrv {
			more = len(shown) - maxBrowseNamesPerSrv
			shown = shown[:maxBrowseNamesPerSrv]
		}
		names := make([]string, len(shown))
		for i, e := range shown {
			names[i] = e.remote
		}
		fmt.Fprintf(&b, "\n- %s (%d %s): %s", srv, len(list), plural(len(list), "tool", "tools"), strings.Join(names, ", "))
		if more > 0 {
			fmt.Fprintf(&b, " (+%d more)", more)
		}
	}
	b.WriteString("\n\nCall search_tools with `query` keywords, `server`, or exact `names` to load tool schemas before calling them.")
	return b.String()
}

func formatServerCatalog(serverFilter string, entries []mcpEntry) string {
	var b strings.Builder
	fmt.Fprintf(&b, "MCP tools matching server %q (%d total; not yet loaded):\n", serverFilter, len(entries))
	shown := entries
	more := 0
	if len(shown) > maxCatalogToolsPerSrv {
		more = len(shown) - maxCatalogToolsPerSrv
		shown = shown[:maxCatalogToolsPerSrv]
	}
	for _, e := range shown {
		writeToolLine(&b, e)
	}
	if more > 0 {
		fmt.Fprintf(&b, "... (+%d more)\n", more)
	}
	b.WriteString("\nCall search_tools with `names` or a narrower `query` to load specific tools.")
	return b.String()
}

func writeToolLine(b *strings.Builder, e mcpEntry) {
	fmt.Fprintf(b, "- %s (server: %s)", e.name, e.server)
	if e.desc != "" {
		fmt.Fprintf(b, " — %s", trimRunes(e.desc, maxToolDescRunes))
	}
	if len(e.required) > 0 {
		fmt.Fprintf(b, " [required: %s]", strings.Join(e.required, ", "))
	}
	b.WriteByte('\n')
}

func trimRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimRight(string(r[:max-1]), " \t") + "…"
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
