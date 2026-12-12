package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
	"unicode"
)

// Langfuse defaults.
const (
	DefaultLangfuseHost           = "https://cloud.langfuse.com"
	DefaultLangfuseFlushIntervalS = 5
)

// Langfuse environment overrides. WALLY_LANGFUSE_* take precedence over
// legacy NANOBOT_GO_LANGFUSE_* and standard LANGFUSE_* variables.
const (
	EnvLangfuseEnabled           = envPrefix + "LANGFUSE_ENABLED"
	LegacyEnvLangfuseEnabled     = legacyEnvPrefix + "LANGFUSE_ENABLED"
	EnvLangfuseHost              = envPrefix + "LANGFUSE_HOST"
	LegacyEnvLangfuseHost        = legacyEnvPrefix + "LANGFUSE_HOST"
	EnvLangfuseBaseURL           = envPrefix + "LANGFUSE_BASE_URL"
	EnvLangfusePublicKey         = envPrefix + "LANGFUSE_PUBLIC_KEY"
	LegacyEnvLangfusePublicKey   = legacyEnvPrefix + "LANGFUSE_PUBLIC_KEY"
	EnvLangfuseSecretKey         = envPrefix + "LANGFUSE_SECRET_KEY"
	LegacyEnvLangfuseSecretKey   = legacyEnvPrefix + "LANGFUSE_SECRET_KEY"
	EnvLangfuseEnvironment       = envPrefix + "LANGFUSE_ENVIRONMENT"
	LegacyEnvLangfuseEnvironment = legacyEnvPrefix + "LANGFUSE_ENVIRONMENT"
	EnvLangfuseRelease           = envPrefix + "LANGFUSE_RELEASE"
	LegacyEnvLangfuseRelease     = legacyEnvPrefix + "LANGFUSE_RELEASE"
)

// LangfuseConfig configures optional LLM observability tracing to Langfuse
// over its native OTLP/HTTP endpoint (/api/public/otel/v1/traces).
type LangfuseConfig struct {
	// Enabled turns Langfuse tracing on.
	Enabled bool `json:"enabled"`
	// Host is the Langfuse base URL (for example https://cloud.langfuse.com,
	// https://us.cloud.langfuse.com, or a self-hosted server).
	Host string `json:"host"`
	// PublicKey is the Langfuse project public key (pk-lf-...).
	PublicKey string `json:"publicKey"`
	// SecretKey is the Langfuse project secret key (sk-lf-...).
	SecretKey string `json:"secretKey"`
	// Environment tags exported traces with a Langfuse environment name
	// (such as "production" or "development").
	Environment string `json:"environment,omitempty"`
	// Release tags exported traces with an application release string;
	// empty defaults to Wally's version.
	Release string `json:"release,omitempty"`
	// FlushIntervalS is how often buffered spans are flushed in seconds.
	// Zero uses DefaultLangfuseFlushIntervalS.
	FlushIntervalS int `json:"flushIntervalS"`
}

// FlushInterval returns FlushIntervalS as a duration, falling back to
// DefaultLangfuseFlushIntervalS when zero or negative.
func (l LangfuseConfig) FlushInterval() time.Duration {
	if l.FlushIntervalS <= 0 {
		return DefaultLangfuseFlushIntervalS * time.Second
	}
	return time.Duration(l.FlushIntervalS) * time.Second
}

// String redacts credentials so accidental formatting never leaks keys.
func (l LangfuseConfig) String() string {
	pk := ""
	if strings.TrimSpace(l.PublicKey) != "" {
		pk = "[set]"
	}
	sk := ""
	if strings.TrimSpace(l.SecretKey) != "" {
		sk = "[redacted]"
	}
	return fmt.Sprintf("LangfuseConfig{Enabled:%t, Host:%q, PublicKey:%s, SecretKey:%s, Environment:%q}",
		l.Enabled, l.Host, pk, sk, l.Environment)
}

// LogValue implements slog.LogValuer without exposing credentials.
func (l LangfuseConfig) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("enabled", l.Enabled),
		slog.String("host", l.Host),
		slog.Bool("has_public_key", strings.TrimSpace(l.PublicKey) != ""),
		slog.Bool("has_secret_key", strings.TrimSpace(l.SecretKey) != ""),
		slog.String("environment", l.Environment),
	)
}

func defaultLangfuse() LangfuseConfig {
	return LangfuseConfig{
		Host:           DefaultLangfuseHost,
		FlushIntervalS: DefaultLangfuseFlushIntervalS,
	}
}

func (c *Config) applyLangfuseEnv(getenv func(string) string) {
	first := func(names ...string) string {
		for _, n := range names {
			if v := strings.TrimSpace(getenv(n)); v != "" {
				return v
			}
		}
		return ""
	}
	if v := first(EnvLangfuseEnabled, LegacyEnvLangfuseEnabled, "LANGFUSE_ENABLED"); v != "" {
		if b, ok := parseBoolEnv(v); ok {
			c.Langfuse.Enabled = b
		}
	}
	if v := first(EnvLangfuseHost, EnvLangfuseBaseURL, LegacyEnvLangfuseHost, "LANGFUSE_BASE_URL", "LANGFUSE_HOST"); v != "" {
		c.Langfuse.Host = v
	}
	if v := LangfusePublicKeyFromEnv(getenv); v != "" {
		c.Langfuse.PublicKey = v
	}
	if v := LangfuseSecretKeyFromEnv(getenv); v != "" {
		c.Langfuse.SecretKey = v
	}
	if v := first(EnvLangfuseEnvironment, LegacyEnvLangfuseEnvironment, "LANGFUSE_TRACING_ENVIRONMENT", "LANGFUSE_ENVIRONMENT"); v != "" {
		c.Langfuse.Environment = v
	}
	if v := first(EnvLangfuseRelease, LegacyEnvLangfuseRelease, "LANGFUSE_RELEASE"); v != "" {
		c.Langfuse.Release = v
	}
}

// LangfusePublicKeyFromEnv returns the Langfuse public key set in the
// environment, checking WALLY_LANGFUSE_PUBLIC_KEY, legacy
// NANOBOT_GO_LANGFUSE_PUBLIC_KEY, and standard LANGFUSE_PUBLIC_KEY.
func LangfusePublicKeyFromEnv(getenv func(string) string) string {
	if getenv == nil {
		return ""
	}
	for _, n := range []string{EnvLangfusePublicKey, LegacyEnvLangfusePublicKey, "LANGFUSE_PUBLIC_KEY"} {
		if v := strings.TrimSpace(getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

// LangfuseSecretKeyFromEnv returns the Langfuse secret key set in the
// environment, checking WALLY_LANGFUSE_SECRET_KEY, legacy
// NANOBOT_GO_LANGFUSE_SECRET_KEY, and standard LANGFUSE_SECRET_KEY.
func LangfuseSecretKeyFromEnv(getenv func(string) string) string {
	if getenv == nil {
		return ""
	}
	for _, n := range []string{EnvLangfuseSecretKey, LegacyEnvLangfuseSecretKey, "LANGFUSE_SECRET_KEY"} {
		if v := strings.TrimSpace(getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

func parseBoolEnv(v string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	}
	return false, false
}

func validateLangfuse(l LangfuseConfig, bad func(string, ...any)) {
	host := strings.TrimSpace(l.Host)
	if host == "" {
		bad("langfuse.host must not be empty")
	} else {
		u, err := url.Parse(host)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			bad("langfuse.host must be an http:// or https:// URL, got %q", l.Host)
		}
	}
	if l.FlushIntervalS < 0 {
		bad("langfuse.flushIntervalS must not be negative, got %d", l.FlushIntervalS)
	}
	if env := strings.TrimSpace(l.Environment); env != "" {
		if strings.ContainsFunc(env, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			bad("langfuse.environment must not contain spaces or control characters")
		}
	}
}
