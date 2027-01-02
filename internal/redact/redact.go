// Package redact provides outbound model-request redaction with two tiers:
//   - One-way secret scrubbing for credentials (API keys, tokens, private keys,
//     URL passwords, Authorization headers, config secrets, custom redact rules)
//   - Reversible PII vaulting (email, phone, China ID, payment cards, optional
//     IPv4, custom vault rules) that replaces personal data with deterministic
//     <<PII:TYPE_N>> placeholders before sending to a model and restores them
//     in model replies, streaming deltas, and tool-call arguments.
package redact

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Rule actions.
const (
	ActionRedact = "redact"
	ActionVault  = "vault"
)

// Built-in PII categories.
const (
	PIIEmail = "email"
	PIIPhone = "phone"
	PIICNID  = "cn_id"
	PIICard  = "card"
	PIIIP    = "ip"
)

// Placeholder framing for reversible PII tokens.
const (
	tokenPrefix = "<<PII:"
	tokenSuffix = ">>"
	maxTokenLen = 64
)

// PrivacyPromptNote is added to the system prompt when PII vaulting is active
// so the model preserves placeholders verbatim in replies and tool arguments.
const PrivacyPromptNote = "# Privacy & Redacted Tokens\n\n" +
	"Personal data in this conversation may appear as opaque placeholders like `<<PII:PHONE_1>>` or `<<PII:EMAIL_1>>`. " +
	"Preserve these placeholders verbatim in your replies and tool arguments—Wally automatically restores the original values when executing tools and delivering responses. " +
	"Tokens formatted as `[REDACTED:...]` are permanently scrubbed secrets and cannot be restored."

// Rule defines one custom regex redaction or vaulting rule.
type Rule struct {
	Name    string
	Pattern string
	Action  string // ActionRedact (default) or ActionVault
}

// Config configures a Redactor.
type Config struct {
	Secrets       bool
	PII           bool
	PIITypes      []string
	ConfigSecrets []string
	Rules         []Rule
}

type compiledRule struct {
	name    string
	label   string
	re      *regexp.Regexp
	isVault bool
}

// Redactor applies configured secret redaction and reversible PII vaulting.
// It is immutable and safe for concurrent use.
type Redactor struct {
	secrets       bool
	pii           bool
	piiTypes      map[string]bool
	configSecrets []string // sorted longest-first
	redactRules   []compiledRule
	vaultRules    []compiledRule
}

// Built-in regexes (Go RE2-compatible, boundary checks enforced in code where
// needed so Chinese/CJK prose adjacent to digits works cleanly).
var (
	protectedSpanRE = regexp.MustCompile(`\[REDACTED:[A-Za-z0-9_-]+\]|<<PII:[A-Z0-9_]+>>`)

	pemPrivateKeyRE = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	jwtRE           = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)
	apiKeyRE        = regexp.MustCompile(`(?:sk-ant-[A-Za-z0-9_-]{16,}|sk-or-v1-[A-Za-z0-9_-]{16,}|sk-(?:proj-|live-|test-)?[A-Za-z0-9_-]{20,}|(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|(?:AKIA|ASIA)[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{35}|xox[baprs]-[0-9A-Za-z-]{10,}|glpat-[0-9A-Za-z_-]{20,})`)
	authHeaderRE    = regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*["']?(?:bearer|basic|token)\s+)([^\s"',;}{]{6,})`)
	bearerTokenRE   = regexp.MustCompile(`(?i)(bearer\s+)([A-Za-z0-9._~+/=-]{16,})`)
	urlCredsRE      = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s:]+:[^/\s@]+)(@)`)
	kvSecretRE      = regexp.MustCompile(`(?i)((?:api[_-]?key|access[_-]?token|refresh[_-]?token|auth[_-]?token|client[_-]?secret|app[_-]?secret|secret[_-]?key|private[_-]?key|password|passwd)["']?\s*[:=]\s*)(?:"([^"\r\n]{6,})"|'([^'\r\n]{6,})'|([^\s"',;}{]{6,}))`)

	emailRE   = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,24}`)
	cnIDRE    = regexp.MustCompile(`[1-9]\d{5}(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[0-9Xx]`)
	cardRE    = regexp.MustCompile(`[3-6]\d{3}(?:[ -]?\d{4}){2,3}(?:[ -]?\d{1,3})?`)
	cnPhoneRE = regexp.MustCompile(`(?:\+?86[-\s]?)?1[3-9]\d{9}`)
	intlPhone = regexp.MustCompile(`(?:\+[1-9]\d{0,2}[-\s]\(?\d{2,4}\)?[-\s]\d{3,4}[-\s]?\d{3,4}|\(\d{3}\)\s?\d{3}-\d{4})`)
	ipv4RE    = regexp.MustCompile(`(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(?:\.(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}`)
)

// New constructs a Redactor from cfg.
func New(cfg Config) (*Redactor, error) {
	r := &Redactor{
		secrets:  cfg.Secrets,
		pii:      cfg.PII,
		piiTypes: map[string]bool{},
	}
	for _, t := range cfg.PIITypes {
		if norm := strings.ToLower(strings.TrimSpace(t)); norm != "" {
			r.piiTypes[norm] = true
		}
	}
	if cfg.PII && len(r.piiTypes) == 0 && cfg.PIITypes == nil {
		for _, t := range []string{PIIEmail, PIIPhone, PIICNID, PIICard} {
			r.piiTypes[t] = true
		}
	}

	seen := map[string]bool{}
	for _, s := range cfg.ConfigSecrets {
		s = strings.TrimSpace(s)
		if len(s) < 8 || seen[s] {
			continue
		}
		seen[s] = true
		r.configSecrets = append(r.configSecrets, s)
	}
	slices.SortFunc(r.configSecrets, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})

	for _, rule := range cfg.Rules {
		re, err := regexp.Compile(rule.Pattern)
		if err != nil {
			return nil, fmt.Errorf("redact rule %q: %w", rule.Name, err)
		}
		action := strings.ToLower(strings.TrimSpace(rule.Action))
		if action == "" {
			action = ActionRedact
		}
		cr := compiledRule{
			name:    strings.TrimSpace(rule.Name),
			label:   sanitizeVaultLabel(rule.Name),
			re:      re,
			isVault: action == ActionVault,
		}
		if cr.isVault {
			r.vaultRules = append(r.vaultRules, cr)
		} else {
			r.redactRules = append(r.redactRules, cr)
		}
	}
	return r, nil
}

// Active reports whether r performs any redaction or vaulting.
func (r *Redactor) Active() bool {
	if r == nil {
		return false
	}
	return r.secrets || len(r.configSecrets) > 0 || len(r.redactRules) > 0 ||
		(r.pii && len(r.piiTypes) > 0) || len(r.vaultRules) > 0
}

// HasVault reports whether reversible PII vaulting is enabled.
func (r *Redactor) HasVault() bool {
	if r == nil {
		return false
	}
	return (r.pii && len(r.piiTypes) > 0) || len(r.vaultRules) > 0
}

// RedactSecrets applies one-way secret redaction only (no PII vaulting).
// Safe to run on tool outputs before storing them in session history.
func (r *Redactor) RedactSecrets(text string) string {
	if r == nil || text == "" {
		return text
	}
	out := text
	// 1. Exact configured secrets first (longest-first).
	for _, secret := range r.configSecrets {
		if strings.Contains(out, secret) {
			out = strings.ReplaceAll(out, secret, "[REDACTED:secret]")
		}
	}
	// 2. Built-in secret detectors.
	if r.secrets {
		out = replaceOutsideProtected(out, redactBuiltinSecrets)
	}
	// 3. Custom one-way redact rules.
	for _, rule := range r.redactRules {
		tag := "[REDACTED:" + rule.name + "]"
		out = replaceOutsideProtected(out, func(seg string) string {
			return rule.re.ReplaceAllString(seg, tag)
		})
	}
	return out
}

func redactBuiltinSecrets(s string) string {
	if s == "" {
		return s
	}
	s = pemPrivateKeyRE.ReplaceAllString(s, "[REDACTED:private_key]")
	s = jwtRE.ReplaceAllString(s, "[REDACTED:jwt]")
	s = replaceWithASCIIBoundaries(s, apiKeyRE, func(m string) (string, bool) {
		return "[REDACTED:api_key]", true
	})
	s = authHeaderRE.ReplaceAllString(s, "${1}[REDACTED:token]")
	s = replaceOutsideProtected(s, func(seg string) string {
		return bearerTokenRE.ReplaceAllStringFunc(seg, func(m string) string {
			sub := bearerTokenRE.FindStringSubmatch(m)
			if len(sub) < 3 || looksLikePlaceholder(sub[2]) {
				return m
			}
			return sub[1] + "[REDACTED:token]"
		})
	})
	s = urlCredsRE.ReplaceAllString(s, "${1}[REDACTED:credentials]${3}")
	s = replaceOutsideProtected(s, redactKVSecrets)
	return s
}

func redactKVSecrets(s string) string {
	locs := kvSecretRE.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	prev := 0
	for _, loc := range locs {
		// Group 1: key + delimiter, Group 2/3/4: quoted or unquoted value.
		prefixStart, prefixEnd := loc[2], loc[3]
		valStart, valEnd := -1, -1
		quote := byte(0)
		switch {
		case loc[4] >= 0:
			valStart, valEnd, quote = loc[4], loc[5], '"'
		case loc[6] >= 0:
			valStart, valEnd, quote = loc[6], loc[7], '\''
		case loc[8] >= 0:
			valStart, valEnd = loc[8], loc[9]
		}
		if valStart < 0 {
			continue
		}
		val := s[valStart:valEnd]
		if looksLikePlaceholder(val) {
			continue
		}
		prefix := s[prefixStart:prefixEnd]
		if quote == 0 && strings.Contains(prefix, ":") && !strings.ContainsAny(prefix, `"'`) {
			// Avoid false positives in prose such as "password: contact support"
			// while still redacting YAML lines ("password: supersecret\n") and
			// values containing digits/symbols.
			if isAllLowerASCII(val) && loc[1] < len(s) && s[loc[1]] == ' ' {
				continue
			}
		}
		b.WriteString(s[prev:prefixStart])
		b.WriteString(prefix)
		if quote != 0 {
			b.WriteByte(quote)
		}
		b.WriteString("[REDACTED:secret]")
		if quote != 0 {
			b.WriteByte(quote)
		}
		prev = loc[1]
	}
	if prev == 0 {
		return s
	}
	b.WriteString(s[prev:])
	return b.String()
}

func looksLikePlaceholder(v string) bool {
	vl := strings.ToLower(strings.TrimSpace(v))
	if vl == "" {
		return true
	}
	if strings.HasPrefix(vl, "[redacted:") || strings.HasPrefix(vl, "<<pii:") ||
		strings.HasPrefix(vl, "${") || (strings.HasPrefix(vl, "<") && strings.HasSuffix(vl, ">")) {
		return true
	}
	switch vl {
	case "true", "false", "null", "none", "nil", "empty", "unset", "changeme", "example", "placeholder", "redacted", "your_api_key", "your-api-key":
		return true
	}
	// All asterisks / x's / dots.
	trimmed := strings.Trim(vl, "*xX._-")
	return trimmed == ""
}

// Vault maps reversible PII values to deterministic <<PII:TYPE_N>> placeholders
// within a single Chat call and restores them on the model's response.
// Not safe for concurrent mutation; create one Vault per Chat call.
type Vault struct {
	r         *Redactor
	toToken   map[string]string // original -> <<PII:TYPE_N>>
	fromToken map[string]string // <<PII:TYPE_N>> -> original
	counts    map[string]int    // label -> next counter
}

// NewVault returns a fresh Vault bound to r.
func (r *Redactor) NewVault() *Vault {
	return &Vault{
		r:         r,
		toToken:   map[string]string{},
		fromToken: map[string]string{},
		counts:    map[string]int{},
	}
}

// Len returns how many unique PII values have been vaulted.
func (v *Vault) Len() int {
	if v == nil {
		return 0
	}
	return len(v.fromToken)
}

// Lookup returns the original value for a placeholder token.
func (v *Vault) Lookup(token string) (string, bool) {
	if v == nil {
		return "", false
	}
	orig, ok := v.fromToken[token]
	return orig, ok
}

// tokenFor returns the deterministic placeholder for (label, original).
func (v *Vault) tokenFor(label, original string) string {
	if tok, ok := v.toToken[original]; ok {
		return tok
	}
	v.counts[label]++
	tok := fmt.Sprintf("%s%s_%d%s", tokenPrefix, label, v.counts[label], tokenSuffix)
	v.toToken[original] = tok
	v.fromToken[tok] = original
	return tok
}

// Redact runs one-way secret redaction first, then reversible PII vaulting on
// unprotected spans.
func (v *Vault) Redact(text string) string {
	if v == nil || v.r == nil || text == "" {
		return text
	}
	out := v.r.RedactSecrets(text)
	if !v.r.HasVault() {
		return out
	}

	if v.r.pii {
		if v.r.piiTypes[PIIEmail] {
			out = replaceOutsideProtected(out, func(seg string) string {
				return replaceWithBoundaries(seg, emailRE, isEmailBoundaryBefore, isASCIIAlnum, func(m string) (string, bool) {
					return v.tokenFor("EMAIL", m), true
				})
			})
		}
		if v.r.piiTypes[PIICNID] {
			out = replaceOutsideProtected(out, func(seg string) string {
				return replaceWithASCIIBoundaries(seg, cnIDRE, func(m string) (string, bool) {
					if !validChinaID(m) {
						return "", false
					}
					return v.tokenFor("CN_ID", m), true
				})
			})
		}
		if v.r.piiTypes[PIICard] {
			out = replaceOutsideProtected(out, func(seg string) string {
				return replaceWithBoundaries(seg, cardRE, isCardBoundary, isCardBoundary, func(m string) (string, bool) {
					if !validPaymentCard(m) {
						return "", false
					}
					return v.tokenFor("CARD", m), true
				})
			})
		}
		if v.r.piiTypes[PIIPhone] {
			out = replaceOutsideProtected(out, func(seg string) string {
				seg = replaceWithASCIIBoundaries(seg, cnPhoneRE, func(m string) (string, bool) {
					return v.tokenFor("PHONE", m), true
				})
				seg = replaceOutsideProtected(seg, func(sub string) string {
					return replaceWithASCIIBoundaries(sub, intlPhone, func(m string) (string, bool) {
						digits := countDigits(m)
						if digits < 9 || digits > 15 {
							return "", false
						}
						return v.tokenFor("PHONE", m), true
					})
				})
				return seg
			})
		}
		if v.r.piiTypes[PIIIP] {
			out = replaceOutsideProtected(out, func(seg string) string {
				return replaceWithBoundaries(seg, ipv4RE, isIPBoundary, isIPBoundary, func(m string) (string, bool) {
					return v.tokenFor("IP", m), true
				})
			})
		}
	}

	for _, rule := range v.r.vaultRules {
		out = replaceOutsideProtected(out, func(seg string) string {
			return rule.re.ReplaceAllStringFunc(seg, func(m string) string {
				return v.tokenFor(rule.label, m)
			})
		})
	}
	return out
}

// Unmask replaces every vaulted placeholder in text with its original value.
func (v *Vault) Unmask(text string) string {
	if v == nil || len(v.fromToken) == 0 || !strings.Contains(text, tokenPrefix) {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	i := 0
	for i < len(text) {
		idx := strings.Index(text[i:], tokenPrefix)
		if idx < 0 {
			b.WriteString(text[i:])
			break
		}
		b.WriteString(text[i : i+idx])
		start := i + idx
		end := strings.Index(text[start+len(tokenPrefix):], tokenSuffix)
		if end < 0 {
			b.WriteString(text[start:])
			break
		}
		tokEnd := start + len(tokenPrefix) + end + len(tokenSuffix)
		tok := text[start:tokEnd]
		if orig, ok := v.fromToken[tok]; ok {
			b.WriteString(orig)
		} else {
			b.WriteString(tok)
		}
		i = tokEnd
	}
	return b.String()
}

// StreamUnmasker unmasks vaulted <<PII:...>> placeholders across arbitrary
// streaming text chunk boundaries while buffering only potential placeholder
// prefixes.
type StreamUnmasker struct {
	vault *Vault
	buf   string
}

// NewStreamUnmasker returns a StreamUnmasker for vault.
func NewStreamUnmasker(v *Vault) *StreamUnmasker {
	return &StreamUnmasker{vault: v}
}

// Write consumes chunk and returns the portion safe to emit immediately.
func (u *StreamUnmasker) Write(chunk string) string {
	if chunk == "" {
		return ""
	}
	if u.vault == nil || u.vault.Len() == 0 {
		return chunk
	}
	u.buf += chunk
	var out strings.Builder
	for len(u.buf) > 0 {
		lt := strings.IndexByte(u.buf, '<')
		if lt < 0 {
			out.WriteString(u.buf)
			u.buf = ""
			break
		}
		if lt > 0 {
			out.WriteString(u.buf[:lt])
			u.buf = u.buf[lt:]
		}
		// u.buf now starts with '<'.
		if len(u.buf) < len(tokenPrefix) {
			if strings.HasPrefix(tokenPrefix, u.buf) {
				// Could still become "<<PII:".
				break
			}
			out.WriteByte('<')
			u.buf = u.buf[1:]
			continue
		}
		if !strings.HasPrefix(u.buf, tokenPrefix) {
			out.WriteByte('<')
			u.buf = u.buf[1:]
			continue
		}
		// Starts with "<<PII:". Look for closing ">>".
		if end := strings.Index(u.buf[len(tokenPrefix):], tokenSuffix); end >= 0 {
			tokEnd := len(tokenPrefix) + end + len(tokenSuffix)
			tok := u.buf[:tokEnd]
			if orig, ok := u.vault.Lookup(tok); ok {
				out.WriteString(orig)
			} else {
				out.WriteString(tok)
			}
			u.buf = u.buf[tokEnd:]
			continue
		}
		// Still waiting for ">>": check whether the buffered tail can still be
		// a valid placeholder.
		if canStillBePlaceholder(u.buf) {
			break
		}
		out.WriteByte('<')
		u.buf = u.buf[1:]
	}
	return out.String()
}

// Flush emits any remaining buffered bytes at end of stream.
func (u *StreamUnmasker) Flush() string {
	if u.buf == "" {
		return ""
	}
	rem := u.buf
	u.buf = ""
	if u.vault != nil {
		return u.vault.Unmask(rem)
	}
	return rem
}

func canStillBePlaceholder(s string) bool {
	if len(s) > maxTokenLen {
		return false
	}
	body := s[len(tokenPrefix):]
	// Allow optional single trailing '>' when waiting for the second '>'.
	body = strings.TrimSuffix(body, ">")
	for i := 0; i < len(body); i++ {
		c := body[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

// TransformJSON applies fn to every string leaf in raw JSON while preserving
// structure, numbers (via json.Number), booleans, nulls, and valid JSON syntax
// without HTML-escaping "<" or ">".
func TransformJSON(raw json.RawMessage, fn func(string) string) json.RawMessage {
	if len(raw) == 0 || fn == nil {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return raw
	}
	transformed, changed := transformJSONValue(val, fn)
	if !changed {
		return raw
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(transformed); err != nil {
		return raw
	}
	return json.RawMessage(bytes.TrimRight(buf.Bytes(), "\n"))
}

func transformJSONValue(v any, fn func(string) string) (any, bool) {
	switch x := v.(type) {
	case string:
		next := fn(x)
		return next, next != x
	case map[string]any:
		changed := false
		out := make(map[string]any, len(x))
		for k, elem := range x {
			nv, ch := transformJSONValue(elem, fn)
			out[k] = nv
			if ch {
				changed = true
			}
		}
		if !changed {
			return x, false
		}
		return out, true
	case []any:
		changed := false
		out := make([]any, len(x))
		for i, elem := range x {
			nv, ch := transformJSONValue(elem, fn)
			out[i] = nv
			if ch {
				changed = true
			}
		}
		if !changed {
			return x, false
		}
		return out, true
	default:
		return v, false
	}
}

// replaceOutsideProtected runs fn only on substrings of s that are outside
// already-created [REDACTED:...] and <<PII:...>> placeholders.
func replaceOutsideProtected(s string, fn func(string) string) string {
	if s == "" {
		return s
	}
	locs := protectedSpanRE.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return fn(s)
	}
	var b strings.Builder
	prev := 0
	for _, loc := range locs {
		if loc[0] > prev {
			b.WriteString(fn(s[prev:loc[0]]))
		}
		b.WriteString(s[loc[0]:loc[1]])
		prev = loc[1]
	}
	if prev < len(s) {
		b.WriteString(fn(s[prev:]))
	}
	return b.String()
}

func replaceWithASCIIBoundaries(s string, re *regexp.Regexp, repl func(string) (string, bool)) string {
	return replaceWithBoundaries(s, re, isASCIIAlnum, isASCIIAlnum, repl)
}

func replaceWithBoundaries(s string, re *regexp.Regexp, disallowBefore, disallowAfter func(byte) bool, repl func(string) (string, bool)) string {
	locs := re.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	prev := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		if start > 0 && disallowBefore(s[start-1]) {
			continue
		}
		if end < len(s) && disallowAfter(s[end]) {
			continue
		}
		rep, ok := repl(s[start:end])
		if !ok {
			continue
		}
		b.WriteString(s[prev:start])
		b.WriteString(rep)
		prev = end
	}
	if prev == 0 {
		return s
	}
	b.WriteString(s[prev:])
	return b.String()
}

func isASCIIAlnum(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func isAllLowerASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return len(s) > 0
}

func isEmailBoundaryBefore(c byte) bool {
	return isASCIIAlnum(c) || c == '.' || c == '@' || c == '_' || c == '-' || c == '+'
}

func isCardBoundary(c byte) bool {
	return isASCIIAlnum(c) || c == '.'
}

func isIPBoundary(c byte) bool {
	return isASCIIAlnum(c) || c == '.'
}

func countDigits(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			n++
		}
	}
	return n
}

// validChinaID validates an 18-digit China Resident ID number using GB 11643-1999
// (ISO 7064 Mod 11-2) checksum.
func validChinaID(id string) bool {
	if len(id) != 18 {
		return false
	}
	weights := [17]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
	const checkChars = "10X98765432"
	sum := 0
	for i := 0; i < 17; i++ {
		d := id[i] - '0'
		if d > 9 {
			return false
		}
		sum += int(d) * weights[i]
	}
	want := checkChars[sum%11]
	got := id[17]
	if got == 'x' {
		got = 'X'
	}
	return got == want
}

// validPaymentCard checks digit count (13-19), non-uniform digits, and Luhn.
func validPaymentCard(s string) bool {
	var digits [19]int
	n := 0
	allSame := true
	first := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '-' {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
		if n >= len(digits) {
			return false
		}
		d := int(c - '0')
		if first < 0 {
			first = d
		} else if d != first {
			allSame = false
		}
		digits[n] = d
		n++
	}
	if n < 13 || n > 19 || allSame {
		return false
	}
	sum := 0
	double := false
	for i := n - 1; i >= 0; i-- {
		d := digits[i]
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

func sanitizeVaultLabel(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(name)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if r == '_' || r == '-' || unicode.IsSpace(r) {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "CUSTOM"
	}
	return b.String()
}
