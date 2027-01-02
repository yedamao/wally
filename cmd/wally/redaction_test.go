package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/yedamao/wally/internal/config"
	"github.com/yedamao/wally/internal/providers"
)

func TestAgentRedactionRoundTripAndStatus(t *testing.T) {
	e := newTestEnv(t)
	fake := &fakeMCP{}
	e.mcpTransport = fake.transport

	cfg, err := config.Load(e.configPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Tools.MCPServers = map[string]config.MCPServerConfig{"demo": {Command: "demo"}}
	cfg.Redaction = config.RedactionConfig{
		Enabled:             true,
		Secrets:             true,
		PII:                 true,
		PIITypes:            []string{config.PIITypeEmail, config.PIITypePhone},
		RedactToolOutputs:   true,
		RedactConfigSecrets: true,
	}
	if err := cfg.Save(e.configPath); err != nil {
		t.Fatal(err)
	}

	// Verify status reports redaction without leaking secrets.
	if code := e.run(t, nil, "status"); code != 0 {
		t.Fatalf("status exit = %d, stderr %s", code, e.stderr)
	}
	if !strings.Contains(e.stdout.String(), "Redaction:") || !strings.Contains(e.stdout.String(), "on (secrets; pii (email, phone); tool outputs; config secrets)") {
		t.Fatalf("unexpected status output:\n%s", e.stdout.String())
	}

	e.stdout.Reset()
	e.stderr.Reset()

	var mu sync.Mutex
	var reqs []providers.ChatRequest
	e.provider.chat = func(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
		mu.Lock()
		defer mu.Unlock()
		reqs = append(reqs, req)
		if len(reqs) == 1 {
			// Model only sees the placeholder, passes it verbatim to MCP tool.
			return &providers.ChatResponse{
				FinishReason: providers.FinishToolCalls,
				ToolCalls: []providers.ToolCall{{
					ID:        "c1",
					Name:      "mcp_demo_echo",
					Arguments: json.RawMessage(`{"text":"echo <<PII:PHONE_1>> with sk-proj-abcdefghijklmnopqrstuvwxyz123456"}`),
				}},
			}, nil
		}
		return &providers.ChatResponse{
			Content:      "Confirmed for <<PII:PHONE_1>>.",
			FinishReason: providers.FinishStop,
		}, nil
	}

	if code := e.run(t, nil, "agent", "-m", "My phone is 13800138000 and key sk-ant-api03-abcdefghijklmnopqrstuv"); code != 0 {
		t.Fatalf("agent exit = %d, stderr %s", code, e.stderr)
	}
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}

	// System prompt includes privacy guidance; user message sent to provider
	// has PII vaulted and API key scrubbed.
	if !strings.Contains(reqs[0].Messages[0].Content, "# Privacy & Redacted Tokens") {
		t.Errorf("system prompt missing privacy note:\n%s", reqs[0].Messages[0].Content)
	}
	userSent := reqs[0].Messages[len(reqs[0].Messages)-1].Content
	if strings.Contains(userSent, "13800138000") || strings.Contains(userSent, "sk-ant-api03") {
		t.Fatalf("provider saw raw PII/secret in user message: %q", userSent)
	}
	if !strings.Contains(userSent, "<<PII:PHONE_1>>") || !strings.Contains(userSent, "[REDACTED:api_key]") {
		t.Fatalf("provider user message missing placeholders: %q", userSent)
	}

	// Second request's tool result proves:
	// 1. MCP tool received the REAL unmasked phone number ("demo says echo 13800138000...")
	// 2. Output secret redaction scrubbed the sk-proj-... key from the tool output
	// 3. PII vaulting re-masked the echoed phone back to <<PII:PHONE_1>> for the provider!
	toolMsg := reqs[1].Messages[len(reqs[1].Messages)-1].Content
	if strings.Contains(toolMsg, "13800138000") || strings.Contains(toolMsg, "sk-proj-") {
		t.Fatalf("provider saw raw PII/secret in tool result: %q", toolMsg)
	}
	if !strings.Contains(toolMsg, "demo says echo <<PII:PHONE_1>> with [REDACTED:api_key]") {
		t.Fatalf("unexpected tool result sent to provider: %q", toolMsg)
	}

	// Final reply to the user has the real phone number restored!
	if !strings.Contains(e.stdout.String(), "Confirmed for 13800138000.") {
		t.Fatalf("final user output did not restore phone: %q", e.stdout.String())
	}
	fake.allClosed(t)
}
