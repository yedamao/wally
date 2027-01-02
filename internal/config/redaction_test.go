package config

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestRedactionDefaultsAndValidation(t *testing.T) {
	cfg := Default()
	if cfg.Redaction.Enabled {
		t.Fatal("redaction should default to disabled")
	}
	if !cfg.Redaction.Secrets || !cfg.Redaction.PII || !cfg.Redaction.RedactToolOutputs || !cfg.Redaction.RedactConfigSecrets {
		t.Fatalf("unexpected redaction defaults: %+v", cfg.Redaction)
	}
	if !slices.Equal(cfg.Redaction.PIITypes, DefaultPIITypes) {
		t.Fatalf("default PIITypes = %v, want %v", cfg.Redaction.PIITypes, DefaultPIITypes)
	}

	tests := []struct {
		name string
		rc   RedactionConfig
		want string
	}{
		{"valid default", defaultRedaction(), ""},
		{"valid with ip and custom rules", RedactionConfig{
			Enabled:  true,
			Secrets:  true,
			PII:      true,
			PIITypes: []string{PIITypeEmail, PIITypeIP},
			Rules: []RedactionRuleConfig{
				{Name: "emp_id", Pattern: `EMP-\d{6}`, Action: RedactionActionVault},
				{Name: "tok", Pattern: `TOK-[A-Z]+`},
			},
		}, ""},
		{"unknown pii type", RedactionConfig{PIITypes: []string{"ssn"}}, "redaction.piiTypes[0]"},
		{"bad rule name", RedactionConfig{Rules: []RedactionRuleConfig{{Name: "123 bad", Pattern: "x"}}}, "redaction.rules[0].name"},
		{"empty pattern", RedactionConfig{Rules: []RedactionRuleConfig{{Name: "r1", Pattern: ""}}}, "redaction.rules[0].pattern"},
		{"invalid regex", RedactionConfig{Rules: []RedactionRuleConfig{{Name: "r1", Pattern: "[unclosed"}}}, "redaction.rules[0].pattern"},
		{"invalid action", RedactionConfig{Rules: []RedactionRuleConfig{{Name: "r1", Pattern: "x", Action: "drop"}}}, "redaction.rules[0].action"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := Default()
			c.Redaction = tt.rc
			err := c.Validate()
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("Validate() = %v, want nil", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("Validate() = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestCollectSecrets(t *testing.T) {
	cfg := Default()
	cfg.Providers.OpenRouter.APIKey = "sk-or-v1-secretkey123456"
	cfg.Langfuse.SecretKey = "sk-lf-secretkey123456"
	cfg.Tools.MCPServers = map[string]MCPServerConfig{
		"srv": {
			URL:     "https://user:urlpass999@mcp.example.com/mcp?apikey=querysecret123",
			Headers: map[string]string{"Authorization": "Bearer header-token-abcdef123"},
			Env:     map[string]string{"SHORT": "1234", "UNSET": "${MISSING_VAR}"},
		},
	}
	cfg.Channels = map[string]json.RawMessage{
		"feishu": json.RawMessage(`{"enabled":true,"appId":"cli_123","appSecret":"feishu-secret-999999"}`),
	}

	got := cfg.CollectSecrets(nil)
	for _, want := range []string{
		"sk-or-v1-secretkey123456",
		"sk-lf-secretkey123456",
		"urlpass999",
		"Bearer header-token-abcdef123",
		"header-token-abcdef123",
		"feishu-secret-999999",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("CollectSecrets missing %q; got %v", want, got)
		}
	}
	for _, skip := range []string{"1234", "${MISSING_VAR}", "cli_123"} {
		if slices.Contains(got, skip) {
			t.Errorf("CollectSecrets should skip %q; got %v", skip, got)
		}
	}
}
