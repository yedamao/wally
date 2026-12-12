package config

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yedamao/wally/internal/providers"
)

func TestLangfuseDefaultsAndLoad(t *testing.T) {
	def := Default()
	if def.Langfuse.Enabled {
		t.Error("Langfuse should be disabled by default")
	}
	if def.Langfuse.Host != DefaultLangfuseHost {
		t.Errorf("default host = %q, want %q", def.Langfuse.Host, DefaultLangfuseHost)
	}
	if def.Langfuse.FlushInterval() != DefaultLangfuseFlushIntervalS*time.Second {
		t.Errorf("default flush interval = %v", def.Langfuse.FlushInterval())
	}

	path := filepath.Join(t.TempDir(), "config.json")
	data := `{"langfuse": {"enabled": true, "publicKey": "pk-lf-1", "secretKey": "sk-lf-1", "environment": "production"}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Langfuse.Enabled || cfg.Langfuse.Host != DefaultLangfuseHost ||
		cfg.Langfuse.PublicKey != "pk-lf-1" || cfg.Langfuse.SecretKey != "sk-lf-1" ||
		cfg.Langfuse.Environment != "production" {
		t.Errorf("loaded langfuse = %#v", cfg.Langfuse)
	}
}

func TestLangfuseApplyEnv(t *testing.T) {
	t.Run("standard LANGFUSE vars", func(t *testing.T) {
		cfg := Default()
		env := map[string]string{
			"LANGFUSE_ENABLED":             "true",
			"LANGFUSE_BASE_URL":            "https://us.cloud.langfuse.com",
			"LANGFUSE_PUBLIC_KEY":          "pk-std",
			"LANGFUSE_SECRET_KEY":          "sk-std",
			"LANGFUSE_TRACING_ENVIRONMENT": "staging",
			"LANGFUSE_RELEASE":             "1.2.3",
		}
		cfg.ApplyEnv(func(k string) string { return env[k] })
		if !cfg.Langfuse.Enabled || cfg.Langfuse.Host != "https://us.cloud.langfuse.com" ||
			cfg.Langfuse.PublicKey != "pk-std" || cfg.Langfuse.SecretKey != "sk-std" ||
			cfg.Langfuse.Environment != "staging" || cfg.Langfuse.Release != "1.2.3" {
			t.Errorf("got %#v", cfg.Langfuse)
		}
	})

	t.Run("WALLY_LANGFUSE takes precedence over LANGFUSE", func(t *testing.T) {
		cfg := Default()
		env := map[string]string{
			"LANGFUSE_ENABLED":           "false",
			"WALLY_LANGFUSE_ENABLED":     "1",
			"LANGFUSE_HOST":              "https://old.example.com",
			"WALLY_LANGFUSE_HOST":        "https://wally.example.com",
			"LANGFUSE_PUBLIC_KEY":        "pk-std",
			"WALLY_LANGFUSE_PUBLIC_KEY":  "pk-wally",
			"LANGFUSE_SECRET_KEY":        "sk-std",
			"WALLY_LANGFUSE_SECRET_KEY":  "sk-wally",
			"LANGFUSE_ENVIRONMENT":       "dev",
			"WALLY_LANGFUSE_ENVIRONMENT": "prod",
		}
		cfg.ApplyEnv(func(k string) string { return env[k] })
		if !cfg.Langfuse.Enabled || cfg.Langfuse.Host != "https://wally.example.com" ||
			cfg.Langfuse.PublicKey != "pk-wally" || cfg.Langfuse.SecretKey != "sk-wally" ||
			cfg.Langfuse.Environment != "prod" {
			t.Errorf("got %#v", cfg.Langfuse)
		}
	})
}

func TestLangfuseValidate(t *testing.T) {
	bad := []struct {
		name string
		mod  func(*LangfuseConfig)
		want string
	}{
		{"empty host", func(l *LangfuseConfig) { l.Host = "" }, "langfuse.host"},
		{"non-http host", func(l *LangfuseConfig) { l.Host = "ftp://langfuse.local" }, "langfuse.host"},
		{"negative flush", func(l *LangfuseConfig) { l.FlushIntervalS = -1 }, "langfuse.flushIntervalS"},
		{"env with space", func(l *LangfuseConfig) { l.Environment = "my env" }, "langfuse.environment"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			tc.mod(&cfg.Langfuse)
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Validate() = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestLangfuseRedactsSecrets(t *testing.T) {
	l := LangfuseConfig{
		Enabled:   true,
		Host:      "https://cloud.langfuse.com",
		PublicKey: "pk-lf-super-secret-public",
		SecretKey: "sk-lf-super-secret-private",
	}
	if s := l.String(); strings.Contains(s, l.PublicKey) || strings.Contains(s, l.SecretKey) {
		t.Errorf("String() leaked keys: %s", s)
	}
	if lv := l.LogValue().String(); strings.Contains(lv, l.PublicKey) || strings.Contains(lv, l.SecretKey) {
		t.Errorf("LogValue() leaked keys: %s", lv)
	}
	var _ slog.LogValuer = l
}

func TestBuildProviderWrapReceivesPrimaryAndFallbacks(t *testing.T) {
	cfg := Default()
	cfg.Agents.Defaults.Provider = "anthropic"
	cfg.Agents.Defaults.Model = "claude-opus-4-5"
	cfg.Agents.Defaults.FallbackModels = []FallbackModel{
		{Provider: "openai", Model: "gpt-4o"},
	}
	cfg.Providers.Anthropic.APIKey = "sk-ant"
	cfg.Providers.OpenAI.APIKey = "sk-oai"

	var wrapped []string
	p, _, err := cfg.BuildProvider(ProviderOptions{
		Wrap: func(inner providers.Provider, tgt Target) providers.Provider {
			wrapped = append(wrapped, tgt.Preset.Name+":"+tgt.Model)
			return inner
		},
	})
	if err != nil {
		t.Fatalf("BuildProvider: %v", err)
	}
	if p == nil {
		t.Fatal("nil provider")
	}
	if got := strings.Join(wrapped, ","); got != "anthropic:claude-opus-4-5,openai:gpt-4o" {
		t.Errorf("wrapped = %q, want anthropic:claude-opus-4-5,openai:gpt-4o", got)
	}
	_ = context.Background()
}
