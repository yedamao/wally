package redact

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/yedamao/wally/internal/providers"
)

func TestRedactSecretsOneWay(t *testing.T) {
	r, err := New(Config{
		Secrets:       true,
		ConfigSecrets: []string{"my-configured-super-secret-value"},
		Rules: []Rule{
			{Name: "internal_tok", Pattern: `INTTOK-[0-9]{6}`, Action: ActionRedact},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	pem := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA1234567890\n-----END RSA PRIVATE KEY-----"
	jwt := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	in := strings.Join([]string{
		"cfg: my-configured-super-secret-value",
		"pem: " + pem,
		"openai: sk-proj-abcdefghijklmnopqrstuvwxyz123456",
		"anthropic: sk-ant-api03-abcdefghijklmnopqrstuv",
		"github: ghp_1234567890abcdefghijklmnop",
		"aws: AKIAIOSFODNN7EXAMPLE",
		"jwt: " + jwt,
		"hdr: Authorization: Bearer supersecrettokenvalue1234",
		"url: https://alice:hunter2secret@db.example.com/app",
		`json: {"password": "myPassword99!"}`,
		"env: API_KEY=prodsecretvalue9876",
		"custom: INTTOK-123456",
		"prose: forgot password: contact support soon",
		`placeholder: {"password": "<your_password>", "api_key": "********"}`,
	}, "\n")

	got := r.RedactSecrets(in)
	for _, leaked := range []string{
		"my-configured-super-secret-value",
		"MIIEpAIBAAKCAQEA1234567890",
		"sk-proj-abcdefghijklmnopqrstuvwxyz123456",
		"sk-ant-api03-abcdefghijklmnopqrstuv",
		"ghp_1234567890abcdefghijklmnop",
		"AKIAIOSFODNN7EXAMPLE",
		jwt,
		"supersecrettokenvalue1234",
		"alice:hunter2secret",
		"myPassword99!",
		"prodsecretvalue9876",
		"INTTOK-123456",
	} {
		if strings.Contains(got, leaked) {
			t.Errorf("secret %q leaked in:\n%s", leaked, got)
		}
	}
	for _, kept := range []string{
		"[REDACTED:secret]",
		"[REDACTED:private_key]",
		"[REDACTED:api_key]",
		"[REDACTED:jwt]",
		"[REDACTED:token]",
		"[REDACTED:credentials]",
		"[REDACTED:internal_tok]",
		"forgot password: contact support soon",
		`{"password": "<your_password>", "api_key": "********"}`,
	} {
		if !strings.Contains(got, kept) {
			t.Errorf("expected %q in output:\n%s", kept, got)
		}
	}
}

func TestVaultReversiblePIIAndBoundaries(t *testing.T) {
	r, err := New(Config{
		Secrets:  true,
		PII:      true,
		PIITypes: []string{PIIEmail, PIIPhone, PIICNID, PIICard},
		Rules: []Rule{
			{Name: "emp_id", Pattern: `EMP-\d{6}`, Action: ActionVault},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Valid GB 11643-1999 test ID: 11010519491231002X (official spec example).
	validCNID := "11010519491231002X"
	invalidCNID := "110105194912310021"
	// Luhn-valid test card & invalid card.
	validCard := "4532-0151-1283-0366"
	invalidCard := "4532-0151-1283-0367"

	v := r.NewVault()
	in := strings.Join([]string{
		"联系邮箱 alice@example.com，再发一份给 alice@example.com 和 bob@corp.cn",
		"手机号13800138000请查收，国际电话 +1-415-555-0199",
		"时间戳 1700000000000 和编号 abc13800138000 不应脱敏",
		"身份证 " + validCNID + " 无效身份证 " + invalidCNID,
		"银行卡 " + validCard + " 无效卡 " + invalidCard,
		"工号 EMP-004219",
		"泄露凭证 https://alice@example.com:topsecretpass@internal.host/api",
	}, "\n")

	masked := v.Redact(in)

	// Sensitive PII must not appear in masked text.
	for _, sensitive := range []string{
		"alice@example.com",
		"bob@corp.cn",
		"13800138000",
		"+1-415-555-0199",
		validCNID,
		validCard,
		"EMP-004219",
		"topsecretpass",
	} {
		// Note: "abc13800138000" intentionally contains "13800138000", check
		// bare phone boundary separately.
		if sensitive == "13800138000" {
			if strings.Contains(masked, "手机号13800138000") {
				t.Errorf("CN mobile in Chinese prose was not masked:\n%s", masked)
			}
			continue
		}
		if strings.Contains(masked, sensitive) {
			t.Errorf("PII/secret %q remained in masked text:\n%s", sensitive, masked)
		}
	}

	// Non-PII boundary cases must remain untouched.
	for _, untouched := range []string{
		"1700000000000",
		"abc13800138000",
		invalidCNID,
		invalidCard,
		"手机号<<PII:PHONE_1>>请查收",
		"<<PII:EMAIL_1>>",
		"<<PII:EMAIL_2>>",
		"<<PII:CN_ID_1>>",
		"<<PII:CARD_1>>",
		"<<PII:EMP_ID_1>>",
		"[REDACTED:credentials]",
	} {
		if !strings.Contains(masked, untouched) {
			t.Errorf("expected %q in masked text:\n%s", untouched, masked)
		}
	}

	// Duplicate email gets the exact same token (EMAIL_1).
	if strings.Count(masked, "<<PII:EMAIL_1>>") != 2 {
		t.Errorf("expected <<PII:EMAIL_1>> twice for repeated email, got:\n%s", masked)
	}

	// Unmasking restores PII but NEVER restores one-way secrets.
	unmasked := v.Unmask(masked)
	for _, restored := range []string{
		"手机号13800138000请查收",
		"alice@example.com",
		"bob@corp.cn",
		"+1-415-555-0199",
		validCNID,
		validCard,
		"EMP-004219",
		"[REDACTED:credentials]",
	} {
		if !strings.Contains(unmasked, restored) {
			t.Errorf("expected %q after unmask:\n%s", restored, unmasked)
		}
	}
	if strings.Contains(unmasked, "topsecretpass") {
		t.Errorf("one-way secret must never be restored:\n%s", unmasked)
	}
}

func TestStreamUnmaskerByteByByte(t *testing.T) {
	r, err := New(Config{PII: true, PIITypes: []string{PIIPhone, PIIEmail}})
	if err != nil {
		t.Fatal(err)
	}
	v := r.NewVault()
	_ = v.Redact("call 13800138000 or mail a@b.co")

	stream := "Hello <div> <<PII:PHONE_1>> & <<PII:EMAIL_1>> <not-pii> <<PII:UNKNOWN_9>> tail <"
	want := "Hello <div> 13800138000 & a@b.co <not-pii> <<PII:UNKNOWN_9>> tail <"

	u := NewStreamUnmasker(v)
	var out strings.Builder
	for i := 0; i < len(stream); i++ {
		out.WriteString(u.Write(stream[i : i+1]))
	}
	out.WriteString(u.Flush())
	if out.String() != want {
		t.Fatalf("stream unmask =\n  %q\nwant:\n  %q", out.String(), want)
	}
}

func TestTransformJSONPreservesNumbersAndNoHTMLEscape(t *testing.T) {
	r, err := New(Config{PII: true, PIITypes: []string{PIIPhone}})
	if err != nil {
		t.Fatal(err)
	}
	v := r.NewVault()
	in := json.RawMessage(`{"phone":"13800138000","big_id":9007199254740993,"nested":["call 13800138000"]}`)
	masked := TransformJSON(in, v.Redact)
	if strings.Contains(string(masked), `\u003c`) {
		t.Fatalf("TransformJSON HTML-escaped placeholder: %s", masked)
	}
	if !strings.Contains(string(masked), `"phone":"<<PII:PHONE_1>>"`) || !strings.Contains(string(masked), `9007199254740993`) {
		t.Fatalf("unexpected masked JSON: %s", masked)
	}
	restored := TransformJSON(masked, v.Unmask)
	if !strings.Contains(string(restored), `"phone":"13800138000"`) || !strings.Contains(string(restored), `"call 13800138000"`) {
		t.Fatalf("unexpected restored JSON: %s", restored)
	}
}

type mockProvider struct {
	lastReq providers.ChatRequest
	fn      func(ctx context.Context, req providers.ChatRequest) (*providers.ChatResponse, error)
}

func (m *mockProvider) Name() string { return "mock" }
func (m *mockProvider) Chat(ctx context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	m.lastReq = req
	return m.fn(ctx, req)
}

func TestWrapProviderRoundTripStreamingAndToolCalls(t *testing.T) {
	r, err := New(Config{
		Secrets:  true,
		PII:      true,
		PIITypes: []string{PIIPhone, PIIEmail},
	})
	if err != nil {
		t.Fatal(err)
	}

	sigData := json.RawMessage(`{"google":{"thought_signature":"sig-1234567890"}}`)
	inner := &mockProvider{
		fn: func(_ context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
			if req.OnDelta != nil {
				for _, chunk := range []string{"Calling <", "<PII:PHO", "NE_1>> now"} {
					req.OnDelta(chunk)
				}
			}
			return &providers.ChatResponse{
				Content: "Calling <<PII:PHONE_1>> now",
				ToolCalls: []providers.ToolCall{{
					ID:           "tc1",
					Name:         "mcp_owner_lookup",
					Arguments:    json.RawMessage(`{"phone":"<<PII:PHONE_1>>"}`),
					ProviderData: map[string]json.RawMessage{"google.extra_content": sigData},
				}},
				ProviderData: map[string]json.RawMessage{"google.extra_content": sigData},
				FinishReason: providers.FinishToolCalls,
			}, nil
		},
	}

	wrapped := WrapProvider(inner, r)
	origMsgs := []providers.Message{
		{
			Role:         providers.RoleUser,
			Content:      "Lookup phone 13800138000 with key sk-proj-abcdefghijklmnopqrstuvwxyz123456",
			ProviderData: map[string]json.RawMessage{"google.extra_content": sigData},
		},
	}
	var streamed strings.Builder
	resp, err := wrapped.Chat(context.Background(), providers.ChatRequest{
		Messages: origMsgs,
		OnDelta:  func(d string) { streamed.WriteString(d) },
	})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}

	// Caller's input slice must not be mutated.
	if !strings.Contains(origMsgs[0].Content, "13800138000") {
		t.Fatal("WrapProvider mutated caller's Messages slice")
	}

	// Inner provider must see redacted request and untouched ProviderData.
	sent := inner.lastReq.Messages[0]
	if strings.Contains(sent.Content, "13800138000") || strings.Contains(sent.Content, "sk-proj-") {
		t.Fatalf("inner provider received raw PII/secret: %q", sent.Content)
	}
	if !strings.Contains(sent.Content, "<<PII:PHONE_1>>") || !strings.Contains(sent.Content, "[REDACTED:api_key]") {
		t.Fatalf("inner provider missing placeholders: %q", sent.Content)
	}
	if string(sent.ProviderData["google.extra_content"]) != string(sigData) {
		t.Fatalf("ProviderData modified: %s", sent.ProviderData["google.extra_content"])
	}

	// Streamed deltas, final Content, and ToolCall arguments must be unmasked!
	if streamed.String() != "Calling 13800138000 now" {
		t.Fatalf("streamed = %q, want %q", streamed.String(), "Calling 13800138000 now")
	}
	if resp.Content != "Calling 13800138000 now" {
		t.Fatalf("resp.Content = %q", resp.Content)
	}
	if string(resp.ToolCalls[0].Arguments) != `{"phone":"13800138000"}` {
		t.Fatalf("unmasked tool args = %s", resp.ToolCalls[0].Arguments)
	}
	if string(resp.ToolCalls[0].ProviderData["google.extra_content"]) != string(sigData) {
		t.Fatalf("response ToolCall ProviderData lost")
	}
}
