package session

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/yedamao/wally/internal/providers"
)

const (
	// DefaultSearchLimit is the default number of hits returned by Search.
	DefaultSearchLimit = 10
	// MaxSearchLimit caps a single Search call.
	MaxSearchLimit = 50
	// DefaultContextWindow is the number of neighbouring user/assistant
	// messages returned before and after each matched message.
	DefaultContextWindow = 1
	// maxContextWindow bounds ContextWindow.
	maxContextWindow = 5
)

// SearchOptions configures a full-text search across stored sessions.
type SearchOptions struct {
	Query string
	// SessionKey, when non-empty, restricts results to that session.
	SessionKey string
	// ExcludeSession, when non-empty, omits hits from that session.
	ExcludeSession string
	// Since, when non-zero, restricts results to sessions updated at or
	// after Since.
	Since time.Time
	// Limit caps the number of hits (<= 0 uses DefaultSearchLimit).
	Limit int
	// ContextWindow is the number of surrounding user/assistant messages
	// to include before and after each hit. Zero uses DefaultContextWindow;
	// a negative value disables context messages.
	ContextWindow int
}

// ContextMessage is a neighbouring message returned alongside a SearchHit.
type ContextMessage struct {
	Position int            `json:"position"`
	Role     providers.Role `json:"role"`
	Content  string         `json:"content"`
}

// SearchHit is one matched message from a stored session.
type SearchHit struct {
	SessionKey string           `json:"session_key"`
	Title      string           `json:"title,omitempty"`
	UpdatedAt  time.Time        `json:"updated_at"`
	Position   int              `json:"position"`
	Role       providers.Role   `json:"role"`
	Content    string           `json:"content"`
	Before     []ContextMessage `json:"before,omitempty"`
	After      []ContextMessage `json:"after,omitempty"`
	Score      float64          `json:"score"`
}

// Searcher is optionally implemented by Stores that support full-text
// message search (such as SQLiteStore via FTS5).
type Searcher interface {
	Search(ctx context.Context, opts SearchOptions) ([]SearchHit, error)
}

func (o SearchOptions) normalized() (limit, ctxWindow int) {
	limit = o.Limit
	if limit <= 0 {
		limit = DefaultSearchLimit
	}
	if limit > MaxSearchLimit {
		limit = MaxSearchLimit
	}
	switch {
	case o.ContextWindow < 0:
		ctxWindow = 0
	case o.ContextWindow == 0:
		ctxWindow = DefaultContextWindow
	case o.ContextWindow > maxContextWindow:
		ctxWindow = maxContextWindow
	default:
		ctxWindow = o.ContextWindow
	}
	return limit, ctxWindow
}

// indexableMessage reports whether m is indexed for conversation recall.
// Only user and assistant text is indexed so large tool outputs do not
// drown out real conversation turns.
func indexableMessage(m providers.Message) bool {
	if m.Role != providers.RoleUser && m.Role != providers.RoleAssistant {
		return false
	}
	return strings.TrimSpace(m.Content) != ""
}

// isCJK reports whether r is a CJK ideograph or kana/hangul syllable that
// lacks whitespace word boundaries and should be segmented rune-by-rune
// for SQLite's unicode61 FTS5 tokenizer.
func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

// normalizeForFTS inserts spaces around CJK characters so SQLite FTS5's
// unicode61 tokenizer indexes each character individually while keeping
// Latin/numeric words intact. Original content is always read from the
// messages table, never from messages_fts.
func normalizeForFTS(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	for _, r := range s {
		if isCJK(r) {
			b.WriteByte(' ')
			b.WriteRune(r)
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// queryTerm is one extracted search token: either a CJK phrase (run of
// contiguous CJK runes) or a Latin/numeric word.
type queryTerm struct {
	raw   string
	isCJK bool
}

// extractQueryTerms splits q into safe search terms: contiguous runs of
// CJK runes stay grouped (so "牙医" matches adjacent characters), and
// contiguous runs of letters/digits stay as words.
func extractQueryTerms(q string) []queryTerm {
	var (
		terms []queryTerm
		cur   strings.Builder
		kind  int // 0=none, 1=word, 2=cjk
	)
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		terms = append(terms, queryTerm{raw: cur.String(), isCJK: kind == 2})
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

// ftsClause formats t as a safe FTS5 expression that cannot trigger
// syntax errors.
func (t queryTerm) ftsClause() string {
	if t.isCJK {
		var parts []string
		for _, r := range t.raw {
			parts = append(parts, string(r))
		}
		return `"` + strings.Join(parts, " ") + `"`
	}
	// Prefix match on words of 3+ runes so "dentist" matches "dentists"
	// and "appoint" matches "appointment".
	if len([]rune(t.raw)) >= 3 {
		return `"` + t.raw + `"*`
	}
	return `"` + t.raw + `"`
}

func buildFTSQueries(q string) (andQuery, orQuery string) {
	terms := extractQueryTerms(q)
	if len(terms) == 0 {
		return "", ""
	}
	clauses := make([]string, len(terms))
	for i, t := range terms {
		clauses[i] = t.ftsClause()
	}
	andQuery = strings.Join(clauses, " ")
	if len(clauses) > 1 {
		orQuery = strings.Join(clauses, " OR ")
	}
	return andQuery, orQuery
}

// Search performs a full-text FTS5 search over stored session messages.
// It tries an AND match of all query terms first and falls back to an OR
// match ranked by BM25 when an AND match finds nothing for a multi-term query.
func (s *SQLiteStore) Search(ctx context.Context, opts SearchOptions) ([]SearchHit, error) {
	andQ, orQ := buildFTSQueries(opts.Query)
	if andQ == "" {
		return nil, nil
	}
	limit, ctxWindow := opts.normalized()
	hits, err := s.searchFTS(ctx, andQ, opts, limit, ctxWindow)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 && orQ != "" {
		return s.searchFTS(ctx, orQ, opts, limit, ctxWindow)
	}
	return hits, nil
}

func (s *SQLiteStore) searchFTS(ctx context.Context, matchExpr string, opts SearchOptions, limit, ctxWindow int) ([]SearchHit, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("search sessions: %w", err)
	}
	defer tx.Rollback()

	var (
		where []string
		args  []any
	)
	where = append(where, "messages_fts MATCH ?")
	args = append(args, matchExpr)
	if opts.SessionKey != "" {
		where = append(where, "f.session_key = ?")
		args = append(args, opts.SessionKey)
	}
	if opts.ExcludeSession != "" {
		where = append(where, "f.session_key != ?")
		args = append(args, opts.ExcludeSession)
	}
	if !opts.Since.IsZero() {
		where = append(where, "s.updated_at >= ?")
		args = append(args, unixNano(opts.Since))
	}
	args = append(args, limit)

	query := `SELECT f.session_key, s.updated_at, s.metadata, f.position, m.record, bm25(messages_fts) AS rank
		FROM messages_fts f
		JOIN sessions s ON s.key = f.session_key
		JOIN messages m ON m.session_key = f.session_key AND m.position = f.position
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY rank ASC, s.updated_at DESC, f.position DESC
		LIMIT ?`

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("search sessions: %w", err)
	}
	var hits []SearchHit
	for rows.Next() {
		var (
			key, metaRaw, record string
			updated              int64
			pos                  int
			rank                 float64
		)
		if err := rows.Scan(&key, &updated, &metaRaw, &pos, &record, &rank); err != nil {
			rows.Close()
			return nil, fmt.Errorf("search sessions: %w", err)
		}
		var m providers.Message
		if json.Unmarshal([]byte(record), &m) != nil || !indexableMessage(m) {
			continue
		}
		hits = append(hits, SearchHit{
			SessionKey: key,
			Title:      extractTitle(metaRaw),
			UpdatedAt:  fromUnixNano(updated),
			Position:   pos,
			Role:       m.Role,
			Content:    m.Content,
			Score:      -rank,
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search sessions: %w", err)
	}

	if ctxWindow > 0 {
		for i := range hits {
			before, after, err := loadContextMessages(ctx, tx, hits[i].SessionKey, hits[i].Position, ctxWindow)
			if err != nil {
				return nil, fmt.Errorf("search sessions context: %w", err)
			}
			hits[i].Before = before
			hits[i].After = after
		}
	}
	return hits, nil
}

// loadContextMessages loads up to window user/assistant messages before
// and after pos in sessionKey. It scans a bounded window of positions
// around pos so tool messages between user/assistant turns are skipped.
func loadContextMessages(ctx context.Context, tx *sql.Tx, sessionKey string, pos, window int) (before, after []ContextMessage, err error) {
	span := window * 6
	if span < 6 {
		span = 6
	}
	lo := pos - span
	if lo < 0 {
		lo = 0
	}
	hi := pos + span
	rows, err := tx.QueryContext(ctx,
		`SELECT position, record FROM messages
		 WHERE session_key = ? AND position >= ? AND position <= ? AND position != ?
		 ORDER BY position`,
		sessionKey, lo, hi, pos)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			p      int
			record string
		)
		if err := rows.Scan(&p, &record); err != nil {
			return nil, nil, err
		}
		var m providers.Message
		if json.Unmarshal([]byte(record), &m) != nil || !indexableMessage(m) {
			continue
		}
		cm := ContextMessage{Position: p, Role: m.Role, Content: m.Content}
		if p < pos {
			before = append(before, cm)
		} else {
			after = append(after, cm)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if len(before) > window {
		before = before[len(before)-window:]
	}
	if len(after) > window {
		after = after[:window]
	}
	return before, after, nil
}

func extractTitle(metaRaw string) string {
	var meta map[string]any
	if json.Unmarshal([]byte(metaRaw), &meta) != nil {
		return ""
	}
	title, _ := meta["title"].(string)
	return strings.TrimSpace(title)
}

// searchStoreFallback scans sessions in Go when the underlying Store does
// not implement Searcher (for example JSONLStore or in-memory test fakes).
func searchStoreFallback(ctx context.Context, store Store, opts SearchOptions) ([]SearchHit, error) {
	terms := extractQueryTerms(opts.Query)
	if len(terms) == 0 {
		return nil, nil
	}
	limit, ctxWindow := opts.normalized()
	infos, err := store.List()
	if err != nil {
		return nil, err
	}
	var allHits []SearchHit
	for _, info := range infos {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if opts.SessionKey != "" && info.Key != opts.SessionKey {
			continue
		}
		if opts.ExcludeSession != "" && info.Key == opts.ExcludeSession {
			continue
		}
		if !opts.Since.IsZero() && info.UpdatedAt.Before(opts.Since) {
			continue
		}
		sess, err := store.Load(info.Key)
		if err != nil {
			continue
		}
		title, _ := sess.Metadata["title"].(string)
		for i, m := range sess.Messages {
			if !indexableMessage(m) {
				continue
			}
			matched, score := scoreText(m.Content, terms)
			if matched == 0 {
				continue
			}
			hit := SearchHit{
				SessionKey: sess.Key,
				Title:      strings.TrimSpace(title),
				UpdatedAt:  sess.UpdatedAt,
				Position:   i,
				Role:       m.Role,
				Content:    m.Content,
				Score:      score,
			}
			if ctxWindow > 0 {
				hit.Before, hit.After = sliceContextMessages(sess.Messages, i, ctxWindow)
			}
			allHits = append(allHits, hit)
		}
	}
	// Prefer hits matching all terms; fall back to partial matches if none do.
	var full []SearchHit
	for _, h := range allHits {
		if matched, _ := scoreText(h.Content, terms); matched == len(terms) {
			full = append(full, h)
		}
	}
	if len(full) > 0 {
		allHits = full
	}
	slices.SortFunc(allHits, func(a, b SearchHit) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.Position, a.Position)
	})
	if len(allHits) > limit {
		allHits = allHits[:limit]
	}
	return allHits, nil
}

func scoreText(content string, terms []queryTerm) (matchedTerms int, score float64) {
	lower := strings.ToLower(content)
	for _, t := range terms {
		cnt := strings.Count(lower, t.raw)
		if cnt > 0 {
			matchedTerms++
			score += 1.0 + 0.1*float64(min(cnt-1, 5))
		}
	}
	return matchedTerms, score
}

func sliceContextMessages(msgs []providers.Message, pos, window int) (before, after []ContextMessage) {
	for i := pos - 1; i >= 0 && len(before) < window; i-- {
		if indexableMessage(msgs[i]) {
			before = append(before, ContextMessage{Position: i, Role: msgs[i].Role, Content: msgs[i].Content})
		}
	}
	slices.Reverse(before)
	for i := pos + 1; i < len(msgs) && len(after) < window; i++ {
		if indexableMessage(msgs[i]) {
			after = append(after, ContextMessage{Position: i, Role: msgs[i].Role, Content: msgs[i].Content})
		}
	}
	return before, after
}
