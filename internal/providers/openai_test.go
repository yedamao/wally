package providers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestOpenAIToolCallRoundTrip(t *testing.T) {
	var c capture
	srv := newServer(t, &c, 200, `{
		"choices": [{
			"message": {
				"role": "assistant",
				"content": null,
				"tool_calls": [
					{"id": "call_1", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"a.txt\"}"}},
					{"id": "call_2", "type": "function", "function": {"name": "exec", "arguments": "{\"cmd\": \"ls"}}
				]
			},
			"finish_reason": "tool_calls"
		}],
		"usage": {"prompt_tokens": 20, "completion_tokens": 5}
	}`)
	p := NewOpenAI(OpenAIConfig{APIKey: "sk-oa", BaseURL: srv.URL + "/v1", Model: "gpt-x", Retry: noRetry})

	req := ChatRequest{
		Messages: []Message{
			{Role: RoleSystem, Content: "be brief"},
			{Role: RoleUser, Content: "read a.txt"},
		},
		Tools:     []ToolDef{{Name: "read_file", Description: "Read"}},
		MaxTokens: 64,
	}
	resp, err := p.Chat(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if c.path != "/v1/chat/completions" {
		t.Errorf("path = %q", c.path)
	}
	if got := c.header.Get("Authorization"); got != "Bearer sk-oa" {
		t.Errorf("Authorization = %q", got)
	}
	assertJSONEqual(t, c.body, `{
		"model": "gpt-x", "max_tokens": 64,
		"messages": [
			{"role": "system", "content": "be brief"},
			{"role": "user", "content": "read a.txt"}
		],
		"tools": [{"type": "function", "function": {"name": "read_file", "description": "Read",
			"parameters": {"type": "object", "properties": {}}}}]
	}`)

	if resp.FinishReason != FinishToolCalls || resp.Content != "" || len(resp.ToolCalls) != 2 {
		t.Fatalf("resp = %+v", resp)
	}
	assertJSONEqual(t, resp.ToolCalls[0].Arguments, `{"path": "a.txt"}`)
	// Malformed arguments are preserved as a JSON string.
	var raw string
	if err := json.Unmarshal(resp.ToolCalls[1].Arguments, &raw); err != nil || raw != `{"cmd": "ls` {
		t.Errorf("malformed args = %s", resp.ToolCalls[1].Arguments)
	}
	if resp.Usage != (Usage{InputTokens: 20, OutputTokens: 5}) {
		t.Errorf("usage = %+v", resp.Usage)
	}

	req.Messages = append(req.Messages,
		Message{Role: RoleAssistant, ToolCalls: resp.ToolCalls},
		Message{Role: RoleTool, ToolCallID: "call_1", Name: "read_file", Content: "hello"},
		Message{Role: RoleTool, ToolCallID: "call_2", Name: "exec", Content: "Error: bad args", IsError: true},
	)
	if _, err := p.Chat(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, c.body["messages"], `[
		{"role": "system", "content": "be brief"},
		{"role": "user", "content": "read a.txt"},
		{"role": "assistant", "content": null, "tool_calls": [
			{"id": "call_1", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"a.txt\"}"}},
			{"id": "call_2", "type": "function", "function": {"name": "exec", "arguments": "{\"cmd\": \"ls"}}
		]},
		{"role": "tool", "tool_call_id": "call_1", "name": "read_file", "content": "hello"},
		{"role": "tool", "tool_call_id": "call_2", "name": "exec", "content": "Error: bad args"}
	]`)
}

func TestOpenAIToolChoice(t *testing.T) {
	tools := []ToolDef{{Name: "echo"}}
	tests := []struct {
		name   string
		tools  []ToolDef
		choice ToolChoice
		want   string // "" when absent
	}{
		{"auto omitted", tools, ToolChoiceAuto, ""},
		{"none", tools, ToolChoiceNone, "none"},
		{"none without tools omitted", nil, ToolChoiceNone, ""},
	}
	p := NewOpenAI(OpenAIConfig{Model: "m"})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := roundTrip(t, p.buildRequest(ChatRequest{
				Messages:   []Message{{Role: RoleUser, Content: "x"}},
				Tools:      tt.tools,
				ToolChoice: tt.choice,
			})).(map[string]any)
			got, ok := body["tool_choice"]
			if tt.want == "" && ok || tt.want != "" && got != tt.want {
				t.Errorf("tool_choice = %v (present %v), want %q", got, ok, tt.want)
			}
		})
	}
}

func TestOpenAIFinishReasons(t *testing.T) {
	tests := []struct {
		name, finish, toolCalls, want string
	}{
		{"stop", "stop", `null`, FinishStop},
		{"length", "length", `null`, FinishLength},
		{"length with tools", "length", `[{"id":"c","type":"function","function":{"name":"x","arguments":"{\"a"}}]`, FinishLength},
		{"stop with tools", "stop", `[{"id":"c","type":"function","function":{"name":"x","arguments":"{}"}}]`, FinishToolCalls},
		{"content_filter", "content_filter", `null`, FinishStop},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c capture
			srv := newServer(t, &c, 200, `{"choices":[{"message":{"content":"hi","tool_calls":`+tt.toolCalls+`},"finish_reason":"`+tt.finish+`"}]}`)
			p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Retry: noRetry})
			resp, err := p.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: RoleUser, Content: "x"}}})
			if err != nil {
				t.Fatal(err)
			}
			if resp.FinishReason != tt.want || resp.Content != "hi" {
				t.Errorf("resp = %+v, want finish %q", resp, tt.want)
			}
			if _, ok := c.body["max_tokens"]; ok {
				t.Error("max_tokens sent although unset")
			}
			if c.header.Get("Authorization") != "" {
				t.Error("Authorization sent without an API key")
			}
		})
	}
}

func TestOpenAIErrors(t *testing.T) {
	t.Run("error body", func(t *testing.T) {
		var c capture
		srv := newServer(t, &c, 401, `{"error":{"message":"Incorrect API key","type":"invalid_request_error"}}`)
		p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Retry: noRetry})
		_, err := p.Chat(context.Background(), ChatRequest{})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Kind != KindAuth || apiErr.Message != "invalid_request_error: Incorrect API key" {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("empty choices", func(t *testing.T) {
		var c capture
		srv := newServer(t, &c, 200, `{"choices":[]}`)
		p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Retry: noRetry})
		_, err := p.Chat(context.Background(), ChatRequest{})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Kind != KindServerError {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("invalid JSON", func(t *testing.T) {
		var c capture
		srv := newServer(t, &c, 200, `not json`)
		p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL, Retry: noRetry})
		_, err := p.Chat(context.Background(), ChatRequest{})
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Kind != KindServerError {
			t.Errorf("err = %v", err)
		}
	})
}

func TestOpenAIProviderDataRoundTrip(t *testing.T) {
	var c capture
	srv := newServer(t, &c, 200, `{
		"choices": [{
			"message": {
				"role": "assistant",
				"content": null,
				"extra_content": {"google": {"thought_signature": "msg-sig"}},
				"reasoning_details": [{"type": "reasoning.encrypted", "data": "enc-blob", "format": "google-gemini-v1", "id": "call_1", "index": 0}],
				"reasoning_content": "Let me run pwd first.",
				"tool_calls": [
					{
						"id": "call_1",
						"type": "function",
						"function": {"name": "exec", "arguments": "{\"cmd\":\"pwd\"}"},
						"extra_content": {"google": {"thought_signature": "sig-1"}}
					},
					{
						"id": "call_2",
						"type": "function",
						"function": {"name": "read_file", "arguments": "{\"path\":\"a.txt\"}"}
					}
				]
			},
			"finish_reason": "tool_calls"
		}]
	}`)
	p := NewOpenAI(OpenAIConfig{BaseURL: srv.URL + "/v1", Model: "gemini-4-hydrogen", Retry: noRetry})

	resp, err := p.Chat(context.Background(), ChatRequest{
		Messages: []Message{{Role: RoleUser, Content: "check"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, resp.ProviderData[providerDataGoogleExtra], `{"google": {"thought_signature": "msg-sig"}}`)
	assertJSONEqual(t, resp.ProviderData[providerDataOpenRouterReasoning], `[{"type": "reasoning.encrypted", "data": "enc-blob", "format": "google-gemini-v1", "id": "call_1", "index": 0}]`)
	assertJSONEqual(t, resp.ProviderData[providerDataDeepSeekReasoning], `"Let me run pwd first."`)
	if len(resp.ToolCalls) != 2 {
		t.Fatalf("tool_calls = %+v", resp.ToolCalls)
	}
	assertJSONEqual(t, resp.ToolCalls[0].ProviderData[providerDataGoogleExtra], `{"google": {"thought_signature": "sig-1"}}`)
	if len(resp.ToolCalls[1].ProviderData) != 0 {
		t.Errorf("parallel second call provider_data = %+v, want empty", resp.ToolCalls[1].ProviderData)
	}

	// Within the same user turn, a generic/proxy endpoint echoes all captured namespaces.
	_, err = p.Chat(context.Background(), ChatRequest{
		Messages: []Message{
			{Role: RoleUser, Content: "check"},
			{Role: RoleAssistant, ToolCalls: resp.ToolCalls, ProviderData: resp.ProviderData},
			{Role: RoleTool, ToolCallID: "call_1", Name: "exec", Content: "/tmp"},
			{Role: RoleTool, ToolCallID: "call_2", Name: "read_file", Content: "ok"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertJSONEqual(t, c.body["messages"], `[
		{"role": "user", "content": "check"},
		{
			"role": "assistant",
			"content": null,
			"extra_content": {"google": {"thought_signature": "msg-sig"}},
			"reasoning_details": [{"type": "reasoning.encrypted", "data": "enc-blob", "format": "google-gemini-v1", "id": "call_1", "index": 0}],
			"reasoning_content": "Let me run pwd first.",
			"tool_calls": [
				{
					"id": "call_1",
					"type": "function",
					"function": {"name": "exec", "arguments": "{\"cmd\":\"pwd\"}"},
					"extra_content": {"google": {"thought_signature": "sig-1"}}
				},
				{
					"id": "call_2",
					"type": "function",
					"function": {"name": "read_file", "arguments": "{\"path\":\"a.txt\"}"}
				}
			]
		},
		{"role": "tool", "tool_call_id": "call_1", "name": "exec", "content": "/tmp"},
		{"role": "tool", "tool_call_id": "call_2", "name": "read_file", "content": "ok"}
	]`)
}

func TestOpenAIEndpointDialectIsolation(t *testing.T) {
	multiProviderHistory := []Message{
		{Role: RoleUser, Content: "turn 1"},
		// Legacy unsigned parallel calls (e.g. from another model or older session).
		{Role: RoleAssistant, ToolCalls: []ToolCall{
			{ID: "old_1", Name: "exec", Arguments: json.RawMessage(`{"cmd":"ls"}`)},
			{ID: "old_2", Name: "read_file", Arguments: json.RawMessage(`{"path":"a"}`)},
		}, ProviderData: map[string]json.RawMessage{
			providerDataDeepSeekReasoning: json.RawMessage(`"old turn thought"`),
		}},
		{Role: RoleTool, ToolCallID: "old_1", Name: "exec", Content: "a"},
		{Role: RoleTool, ToolCallID: "old_2", Name: "read_file", Content: "hi"},
		{Role: RoleAssistant, Content: "done turn 1"},
		{Role: RoleUser, Content: "turn 2"},
		// Current turn carrying metadata from multiple dialects.
		{
			Role: RoleAssistant,
			ToolCalls: []ToolCall{
				{
					ID:        "new_1",
					Name:      "exec",
					Arguments: json.RawMessage(`{"cmd":"pwd"}`),
					ProviderData: map[string]json.RawMessage{
						providerDataGoogleExtra: json.RawMessage(`{"google":{"thought_signature":"real-sig"}}`),
					},
				},
				{ID: "new_2", Name: "read_file", Arguments: json.RawMessage(`{"path":"b"}`)},
			},
			ProviderData: map[string]json.RawMessage{
				providerDataGoogleExtra:         json.RawMessage(`{"google":{"thought_signature":"msg-sig"}}`),
				providerDataOpenRouterReasoning: json.RawMessage(`[{"type":"reasoning.encrypted","data":"or-blob","id":"new_1","index":0}]`),
				providerDataDeepSeekReasoning:   json.RawMessage(`"current turn thought"`),
				providerDataAnthropicThinking:   json.RawMessage(`[{"type":"thinking","thinking":"claude","signature":"csig"}]`),
			},
		},
		{Role: RoleTool, ToolCallID: "new_1", Name: "exec", Content: "/tmp"},
		{Role: RoleTool, ToolCallID: "new_2", Name: "read_file", Content: "ok"},
	}

	t.Run("google endpoint", func(t *testing.T) {
		p := NewOpenAI(OpenAIConfig{BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai/", Model: "gemini-4-hydrogen"})
		body := roundTrip(t, p.buildRequest(ChatRequest{Messages: multiProviderHistory})).(map[string]any)
		assertJSONEqual(t, body["messages"], `[
			{"role": "user", "content": "turn 1"},
			{"role": "assistant", "content": null, "tool_calls": [
				{"id": "old_1", "type": "function", "function": {"name": "exec", "arguments": "{\"cmd\":\"ls\"}"}, "extra_content": {"google": {"thought_signature": "skip_thought_signature_validator"}}},
				{"id": "old_2", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"a\"}"}}
			]},
			{"role": "tool", "tool_call_id": "old_1", "name": "exec", "content": "a"},
			{"role": "tool", "tool_call_id": "old_2", "name": "read_file", "content": "hi"},
			{"role": "assistant", "content": "done turn 1"},
			{"role": "user", "content": "turn 2"},
			{"role": "assistant", "content": null, "extra_content": {"google": {"thought_signature": "msg-sig"}}, "tool_calls": [
				{"id": "new_1", "type": "function", "function": {"name": "exec", "arguments": "{\"cmd\":\"pwd\"}"}, "extra_content": {"google": {"thought_signature": "real-sig"}}},
				{"id": "new_2", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"b\"}"}}
			]},
			{"role": "tool", "tool_call_id": "new_1", "name": "exec", "content": "/tmp"},
			{"role": "tool", "tool_call_id": "new_2", "name": "read_file", "content": "ok"}
		]`)
	})

	t.Run("openrouter endpoint", func(t *testing.T) {
		p := NewOpenAI(OpenAIConfig{BaseURL: "https://openrouter.ai/api/v1", Model: "google/gemini-3-pro"})
		body := roundTrip(t, p.buildRequest(ChatRequest{Messages: multiProviderHistory[5:]})).(map[string]any)
		assertJSONEqual(t, body["messages"], `[
			{"role": "user", "content": "turn 2"},
			{"role": "assistant", "content": null, "reasoning_details": [{"type": "reasoning.encrypted", "data": "or-blob", "id": "new_1", "index": 0}], "tool_calls": [
				{"id": "new_1", "type": "function", "function": {"name": "exec", "arguments": "{\"cmd\":\"pwd\"}"}},
				{"id": "new_2", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"b\"}"}}
			]},
			{"role": "tool", "tool_call_id": "new_1", "name": "exec", "content": "/tmp"},
			{"role": "tool", "tool_call_id": "new_2", "name": "read_file", "content": "ok"}
		]`)
	})

	t.Run("deepseek endpoint keeps only current-turn reasoning_content", func(t *testing.T) {
		p := NewOpenAI(OpenAIConfig{BaseURL: "https://api.deepseek.com", Model: "deepseek-reasoner"})
		body := roundTrip(t, p.buildRequest(ChatRequest{Messages: multiProviderHistory})).(map[string]any)
		assertJSONEqual(t, body["messages"], `[
			{"role": "user", "content": "turn 1"},
			{"role": "assistant", "content": null, "tool_calls": [
				{"id": "old_1", "type": "function", "function": {"name": "exec", "arguments": "{\"cmd\":\"ls\"}"}},
				{"id": "old_2", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"a\"}"}}
			]},
			{"role": "tool", "tool_call_id": "old_1", "name": "exec", "content": "a"},
			{"role": "tool", "tool_call_id": "old_2", "name": "read_file", "content": "hi"},
			{"role": "assistant", "content": "done turn 1"},
			{"role": "user", "content": "turn 2"},
			{"role": "assistant", "content": null, "reasoning_content": "current turn thought", "tool_calls": [
				{"id": "new_1", "type": "function", "function": {"name": "exec", "arguments": "{\"cmd\":\"pwd\"}"}},
				{"id": "new_2", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"b\"}"}}
			]},
			{"role": "tool", "tool_call_id": "new_1", "name": "exec", "content": "/tmp"},
			{"role": "tool", "tool_call_id": "new_2", "name": "read_file", "content": "ok"}
		]`)
	})

	t.Run("openai endpoint strips foreign vendor extensions", func(t *testing.T) {
		p := NewOpenAI(OpenAIConfig{BaseURL: "https://api.openai.com/v1", Model: "gpt-5"})
		body := roundTrip(t, p.buildRequest(ChatRequest{Messages: multiProviderHistory[5:]})).(map[string]any)
		assertJSONEqual(t, body["messages"], `[
			{"role": "user", "content": "turn 2"},
			{"role": "assistant", "content": null, "tool_calls": [
				{"id": "new_1", "type": "function", "function": {"name": "exec", "arguments": "{\"cmd\":\"pwd\"}"}},
				{"id": "new_2", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"b\"}"}}
			]},
			{"role": "tool", "tool_call_id": "new_1", "name": "exec", "content": "/tmp"},
			{"role": "tool", "tool_call_id": "new_2", "name": "read_file", "content": "ok"}
		]`)
	})
}
