package agent

import (
	"context"
	"sync"

	"github.com/yedamao/wally/internal/langfuse"
	"github.com/yedamao/wally/internal/providers"
	"github.com/yedamao/wally/internal/tools"
)

// traceHooks records each tool call in a run as a Langfuse "tool" observation.
// It is safe for concurrent use when read-only tools execute in parallel.
type traceHooks struct {
	NopHooks
	tracer *langfuse.Tracer

	mu    sync.Mutex
	spans map[string]*langfuse.Span
}

func newTraceHooks(tracer *langfuse.Tracer) *traceHooks {
	return &traceHooks{
		tracer: tracer,
		spans:  make(map[string]*langfuse.Span),
	}
}

func (h *traceHooks) OnToolStart(ctx context.Context, call providers.ToolCall) {
	_, span := h.tracer.StartSpan(ctx, call.Name, langfuse.TypeTool)
	span.SetInput(call.Arguments)
	if call.ID != "" {
		span.SetMetadata("tool_call_id", call.ID)
	}
	h.mu.Lock()
	h.spans[call.ID] = span
	h.mu.Unlock()
}

func (h *traceHooks) OnToolEnd(ctx context.Context, call providers.ToolCall, result tools.Result) {
	h.mu.Lock()
	span := h.spans[call.ID]
	delete(h.spans, call.ID)
	h.mu.Unlock()

	if span == nil {
		// Rejected/truncated tool calls emit OnToolEnd without OnToolStart.
		_, span = h.tracer.StartSpan(ctx, call.Name, langfuse.TypeTool)
		span.SetInput(call.Arguments)
		if call.ID != "" {
			span.SetMetadata("tool_call_id", call.ID)
		}
	}
	span.SetOutput(result.Content)
	if result.IsError {
		span.SetMetadata("is_error", true)
		span.SetLevel(langfuse.LevelError, result.Content)
	}
	span.End()
}
