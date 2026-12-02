package langfuse

import (
	"cmp"
	"context"
	"encoding/json"
	"sync"

	"github.com/yedamao/wally/internal/providers"
)

// WrapProvider wraps p so every Chat call is recorded as a Langfuse
// "generation" observation with model name, parameters, messages, response,
// token usage, errors, and time-to-first-token (when streaming).
// Returns p unchanged when tracer or p is nil.
func WrapProvider(tracer *Tracer, p providers.Provider, defaultModel string, defaultMaxTokens int) providers.Provider {
	if tracer == nil || p == nil {
		return p
	}
	return &tracedProvider{
		tracer:           tracer,
		inner:            p,
		defaultModel:     defaultModel,
		defaultMaxTokens: defaultMaxTokens,
	}
}

type tracedProvider struct {
	tracer           *Tracer
	inner            providers.Provider
	defaultModel     string
	defaultMaxTokens int
}

func (p *tracedProvider) Name() string { return p.inner.Name() }

func (p *tracedProvider) Chat(ctx context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	providerName := p.inner.Name()
	spanCtx, span := p.tracer.StartSpan(ctx, providerName+".chat", TypeGeneration)
	span.SetKind(spanKindClient)

	model := cmp.Or(req.Model, p.defaultModel)
	maxTokens := cmp.Or(req.MaxTokens, p.defaultMaxTokens)

	span.SetAttribute("gen_ai.operation.name", "chat")
	span.SetAttribute("gen_ai.system", providerName)
	span.SetModel(model)
	span.SetMetadata("provider", providerName)

	params := map[string]any{
		"stream": req.OnDelta != nil,
	}
	if maxTokens > 0 {
		params["max_tokens"] = maxTokens
	}
	if req.Temperature != nil {
		params["temperature"] = *req.Temperature
	}
	if req.ToolChoice != "" {
		params["tool_choice"] = string(req.ToolChoice)
	}
	span.SetModelParameters(params)

	if len(req.Tools) > 0 {
		span.SetMetadata("tool_count", len(req.Tools))
	}
	span.SetInput(traceMessages(req.Messages))

	// Intercept streaming callbacks to capture TTFT without altering delivery.
	wrappedReq := req
	var firstTokenOnce sync.Once
	markFirstToken := func() {
		firstTokenOnce.Do(func() {
			span.SetCompletionStartTime(p.tracer.now().UTC())
		})
	}
	if orig := req.OnDelta; orig != nil {
		wrappedReq.OnDelta = func(d string) {
			if d != "" {
				markFirstToken()
			}
			orig(d)
		}
	}
	if orig := req.OnThinking; orig != nil {
		wrappedReq.OnThinking = func(d string) {
			if d != "" {
				markFirstToken()
			}
			orig(d)
		}
	}

	resp, err := p.inner.Chat(spanCtx, wrappedReq)
	if err != nil {
		span.RecordError(err)
		span.End()
		return nil, err
	}

	span.SetOutput(traceResponse(resp))
	span.SetUsage(resp.Usage.InputTokens, resp.Usage.OutputTokens)
	if resp.FinishReason != "" {
		span.SetMetadata("finish_reason", resp.FinishReason)
	}
	if resp.FinishReason == providers.FinishError {
		span.SetLevel(LevelError, resp.Content)
	}
	span.End()
	return resp, nil
}

// traceMessage is a Langfuse-friendly projection of providers.Message that
// omits raw base64 image payloads (Parts) while retaining media references.
type traceMessage struct {
	Role       providers.Role       `json:"role"`
	Content    string               `json:"content,omitempty"`
	ToolCalls  []providers.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string               `json:"tool_call_id,omitempty"`
	Name       string               `json:"name,omitempty"`
	IsError    bool                 `json:"is_error,omitempty"`
	Media      []string             `json:"media,omitempty"`
}

func traceMessages(msgs []providers.Message) []traceMessage {
	out := make([]traceMessage, len(msgs))
	for i, m := range msgs {
		out[i] = traceMessage{
			Role:       m.Role,
			Content:    m.Content,
			ToolCalls:  m.ToolCalls,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
			IsError:    m.IsError,
			Media:      m.Media,
		}
	}
	return out
}

type traceAssistantOutput struct {
	Role      providers.Role       `json:"role"`
	Content   string               `json:"content,omitempty"`
	ToolCalls []providers.ToolCall `json:"tool_calls,omitempty"`
}

func traceResponse(resp *providers.ChatResponse) traceAssistantOutput {
	out := traceAssistantOutput{
		Role:    providers.RoleAssistant,
		Content: resp.Content,
	}
	if len(resp.ToolCalls) > 0 {
		out.ToolCalls = make([]providers.ToolCall, len(resp.ToolCalls))
		for i, tc := range resp.ToolCalls {
			args := tc.Arguments
			if len(args) == 0 || !json.Valid(args) {
				b, _ := json.Marshal(string(args))
				args = b
			}
			out.ToolCalls[i] = providers.ToolCall{ID: tc.ID, Name: tc.Name, Arguments: args}
		}
	}
	return out
}
