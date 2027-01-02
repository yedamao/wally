package config

import (
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Redaction rule actions.
const (
	RedactionActionRedact = "redact"
	RedactionActionVault  = "vault"
)

// Supported built-in reversible PII categories.
const (
	PIITypeEmail = "email"
	PIITypePhone = "phone"
	PIITypeCNID  = "cn_id"
	PIITypeCard  = "card"
	PIITypeIP    = "ip"
)

// DefaultPIITypes are enabled when redaction.pii is true and piiTypes is not
// customized. IP addresses are opt-in ("ip") so local/dev addresses are not
// masked unexpectedly.
var DefaultPIITypes = []string{PIITypeEmail, PIITypePhone, PIITypeCNID, PIITypeCard}

// SupportedPIITypes lists every recognized value for redaction.piiTypes.
var SupportedPIITypes = []string{PIITypeEmail, PIITypePhone, PIITypeCNID, PIITypeCard, PIITypeIP}

var (
	validRuleName     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)
	secretKeyNameHint = regexp.MustCompile(`(?i)(token|secret|key|password|passwd|auth)`)
)

// RedactionRuleConfig defines one user-supplied regex rule.
type RedactionRuleConfig struct {
	// Name labels matches in placeholders (e.g. "employee_id").
	Name string `json:"name"`
	// Pattern is a Go regular expression.
	Pattern string `json:"pattern"`
	// Action is "redact" (default, one-way) or "vault" (reversible).
	Action string `json:"action,omitempty"`
}

// EffectiveAction returns the normalized rule action ("redact" when empty).
func (r RedactionRuleConfig) EffectiveAction() string {
	a := strings.ToLower(strings.TrimSpace(r.Action))
	if a == "" {
		return RedactionActionRedact
	}
	return a
}

// RedactionConfig configures outbound model request redaction (one-way secret
// scrubbing and reversible PII vaulting) and optional tool-output secret
// scrubbing.
type RedactionConfig struct {
	// Enabled turns model request redaction on.
	Enabled bool `json:"enabled"`
	// Secrets enables one-way redaction of API keys, tokens, PEM keys,
	// Authorization headers, URL credentials, and secret assignments.
	Secrets bool `json:"secrets"`
	// PII enables reversible pseudonymization (vaulting) of personal data
	// on outbound model requests and automatic restoration on model replies,
	// streaming deltas, and tool call arguments.
	PII bool `json:"pii"`
	// PIITypes selects which built-in PII detectors run when PII is true.
	PIITypes []string `json:"piiTypes"`
	// RedactToolOutputs applies one-way secret redaction to tool results
	// before they are stored in session history or sent to the model.
	RedactToolOutputs bool `json:"redactToolOutputs"`
	// RedactConfigSecrets adds literal secret values from config.json
	// (provider keys, channel tokens, MCP headers/env) to the one-way secret
	// redactor.
	RedactConfigSecrets bool `json:"redactConfigSecrets"`
	// Rules adds custom regex rules ("redact" or "vault").
	Rules []RedactionRuleConfig `json:"rules"`
}

func defaultRedaction() RedactionConfig {
	return RedactionConfig{
		Enabled:             false,
		Secrets:             true,
		PII:                 true,
		PIITypes:            slices.Clone(DefaultPIITypes),
		RedactToolOutputs:   true,
		RedactConfigSecrets: true,
		Rules:               []RedactionRuleConfig{},
	}
}

func validateRedaction(r RedactionConfig, bad func(string, ...any)) {
	for i, typ := range r.PIITypes {
		norm := strings.ToLower(strings.TrimSpace(typ))
		if !slices.Contains(SupportedPIITypes, norm) {
			bad("redaction.piiTypes[%d] %q must be one of %s", i, typ, strings.Join(SupportedPIITypes, ", "))
		}
	}
	for i, rule := range r.Rules {
		name := strings.TrimSpace(rule.Name)
		if !validRuleName.MatchString(name) {
			bad("redaction.rules[%d].name %q must match %s", i, rule.Name, validRuleName)
		}
		if strings.TrimSpace(rule.Pattern) == "" {
			bad("redaction.rules[%d].pattern must not be empty", i)
		} else if _, err := regexp.Compile(rule.Pattern); err != nil {
			bad("redaction.rules[%d].pattern: %v", i, err)
		}
		switch a := rule.EffectiveAction(); a {
		case RedactionActionRedact, RedactionActionVault:
		default:
			bad("redaction.rules[%d].action %q must be %q or %q", i, rule.Action, RedactionActionRedact, RedactionActionVault)
		}
	}
}

// minConfigSecretLen prevents short non-secret values (like "true" or "1234")
// from mangling ordinary conversation text.
const minConfigSecretLen = 8

// CollectSecrets returns deduplicated secret literals configured in c
// (provider API keys, API bearer key, Langfuse keys, web search keys, channel
// tokens/secrets, and MCP env/header/URL credentials), sorted longest-first.
// Values shorter than 8 characters or containing unexpanded ${VAR} references
// are skipped.
func (c *Config) CollectSecrets(getenv func(string) string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if len(s) < minConfigSecretLen || strings.Contains(s, "${") || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	addHeaderOrToken := func(s string) {
		add(s)
		if fields := strings.Fields(s); len(fields) > 1 {
			add(fields[len(fields)-1])
		}
	}

	for _, p := range Presets() {
		if pc := c.Providers.Get(p.Name); pc != nil {
			add(pc.APIKey)
		}
	}
	add(c.API.APIKey)
	add(c.Langfuse.PublicKey)
	add(c.Langfuse.SecretKey)
	add(c.Tools.Web.Search.APIKey)
	if getenv != nil {
		add(c.WebSearchAPIKey(getenv))
		add(c.DeepSeekToolsAPIKey(getenv))
	}

	lookup := func(k string) (string, bool) {
		if getenv == nil {
			return "", false
		}
		v := getenv(k)
		return v, v != ""
	}
	for _, srv := range c.Tools.MCPServers {
		expanded, err := srv.Expand(lookup)
		if err != nil {
			expanded = srv
		}
		for _, v := range expanded.Env {
			addHeaderOrToken(v)
		}
		for _, v := range expanded.Headers {
			addHeaderOrToken(v)
		}
		if u, err := url.Parse(expanded.URL); err == nil {
			if pw, ok := u.User.Password(); ok {
				add(pw)
			}
			add(u.RawQuery)
		}
	}

	for _, raw := range c.Channels {
		var obj any
		if json.Unmarshal(raw, &obj) == nil {
			collectChannelSecrets(obj, addHeaderOrToken)
		}
	}

	slices.SortFunc(out, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return out
}

func collectChannelSecrets(v any, add func(string)) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if secretKeyNameHint.MatchString(k) {
				if s, ok := val.(string); ok {
					add(s)
				}
			}
			collectChannelSecrets(val, add)
		}
	case []any:
		for _, elem := range x {
			collectChannelSecrets(elem, add)
		}
	}
}
