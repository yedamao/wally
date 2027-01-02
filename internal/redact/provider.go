package redact

import (
	"context"
	"maps"

	"github.com/yedamao/wally/internal/providers"
)

// WrapProvider wraps p so every Chat request is scrubbed of secrets (one-way)
// and PII (reversibly vaulted) before reaching p, and every response (content,
// tool-call arguments, and streaming deltas/thinking) has vaulted PII restored
// before returning to the caller.
//
// WrapProvider should wrap *outside* observability wrappers (such as Langfuse)
// so neither the LLM provider nor exported traces see raw secrets or PII.
// Returns p unchanged when p is nil or r is inactive.
func WrapProvider(p providers.Provider, r *Redactor) providers.Provider {
	if p == nil || !r.Active() {
		return p
	}
	return &providerWrapper{inner: p, redactor: r}
}

type providerWrapper struct {
	inner    providers.Provider
	redactor *Redactor
}

func (w *providerWrapper) Name() string { return w.inner.Name() }

func (w *providerWrapper) Chat(ctx context.Context, req providers.ChatRequest) (*providers.ChatResponse, error) {
	vault := w.redactor.NewVault()

	redactedReq := req
	redactedReq.Messages = redactMessages(req.Messages, vault)

	var deltaUnmasker, thinkingUnmasker *StreamUnmasker
	if orig := req.OnDelta; orig != nil && vault.Len() > 0 {
		deltaUnmasker = NewStreamUnmasker(vault)
		redactedReq.OnDelta = func(d string) {
			if out := deltaUnmasker.Write(d); out != "" {
				orig(out)
			}
		}
	}
	if orig := req.OnThinking; orig != nil && vault.Len() > 0 {
		thinkingUnmasker = NewStreamUnmasker(vault)
		redactedReq.OnThinking = func(d string) {
			if out := thinkingUnmasker.Write(d); out != "" {
				orig(out)
			}
		}
	}

	resp, err := w.inner.Chat(ctx, redactedReq)
	if deltaUnmasker != nil {
		if tail := deltaUnmasker.Flush(); tail != "" {
			req.OnDelta(tail)
		}
	}
	if thinkingUnmasker != nil {
		if tail := thinkingUnmasker.Flush(); tail != "" {
			req.OnThinking(tail)
		}
	}
	if err != nil {
		return nil, err
	}
	if resp == nil || vault.Len() == 0 {
		return resp, nil
	}
	return unmaskResponse(resp, vault), nil
}

func redactMessages(msgs []providers.Message, vault *Vault) []providers.Message {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]providers.Message, len(msgs))
	for i, m := range msgs {
		nm := m
		if nm.Content != "" {
			nm.Content = vault.Redact(nm.Content)
		}
		if len(m.Parts) > 0 {
			nm.Parts = make([]providers.Part, len(m.Parts))
			for j, part := range m.Parts {
				if part.Image == nil && part.Text != "" {
					part.Text = vault.Redact(part.Text)
				}
				nm.Parts[j] = part
			}
		}
		if len(m.ToolCalls) > 0 {
			nm.ToolCalls = make([]providers.ToolCall, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				ntc := tc
				if len(tc.Arguments) > 0 {
					ntc.Arguments = TransformJSON(tc.Arguments, vault.Redact)
				}
				// Preserve ProviderData untouched (signatures/thinking blocks).
				ntc.ProviderData = maps.Clone(tc.ProviderData)
				nm.ToolCalls[j] = ntc
			}
		}
		// Preserve ProviderData untouched.
		nm.ProviderData = maps.Clone(m.ProviderData)
		out[i] = nm
	}
	return out
}

func unmaskResponse(resp *providers.ChatResponse, vault *Vault) *providers.ChatResponse {
	out := *resp
	if out.Content != "" {
		out.Content = vault.Unmask(out.Content)
	}
	if len(resp.ToolCalls) > 0 {
		out.ToolCalls = make([]providers.ToolCall, len(resp.ToolCalls))
		for i, tc := range resp.ToolCalls {
			ntc := tc
			if len(tc.Arguments) > 0 {
				ntc.Arguments = TransformJSON(tc.Arguments, vault.Unmask)
			}
			ntc.ProviderData = maps.Clone(tc.ProviderData)
			out.ToolCalls[i] = ntc
		}
	}
	out.ProviderData = maps.Clone(resp.ProviderData)
	return &out
}
