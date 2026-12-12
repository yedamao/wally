package langfuse

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Langfuse observation types mapped via langfuse.observation.type.
const (
	TypeAgent      = "agent"
	TypeGeneration = "generation"
	TypeTool       = "tool"
	TypeSpan       = "span"
	TypeChain      = "chain"
	TypeEvaluator  = "evaluator"
)

// Langfuse observation levels mapped via langfuse.observation.level.
const (
	LevelDebug   = "DEBUG"
	LevelDefault = "DEFAULT"
	LevelWarning = "WARNING"
	LevelError   = "ERROR"
)

// maxPayloadBytes bounds any single serialized input/output attribute so
// oversized tool results or prompts never blow past Langfuse's batch limit.
const maxPayloadBytes = 256 << 10

type ctxKey struct{}

// traceState propagates the active trace and parent span through context.
type traceState struct {
	traceID      string
	parentSpanID string
	sessionID    string
	userID       string
}

// TraceOptions describes a trace root (or a nested agent/chain span when ctx
// already carries an active trace).
type TraceOptions struct {
	// Name names both the trace (when starting a new root) and the span.
	Name string
	// ObservationType is the Langfuse observation type; defaults to TypeAgent.
	ObservationType string
	// SessionID groups related traces into one Langfuse session.
	SessionID string
	// UserID attributes the trace to an end user.
	UserID string
	// Input is recorded on the span (and on the trace when root).
	Input any
	// Tags categorizes the trace in Langfuse.
	Tags []string
	// Metadata attaches queryable key-value pairs to the span (and trace
	// when root).
	Metadata map[string]any
}

// Span is an active Langfuse observation. Every method is nil-safe so callers
// can instrument code unconditionally without nil checks.
type Span struct {
	tracer       *Tracer
	traceID      string
	spanID       string
	parentSpanID string
	name         string
	kind         int
	startTime    time.Time
	isRoot       bool

	mu         sync.Mutex
	ended      bool
	attrs      map[string]otlpKeyValue
	attrOrder  []string
	statusCode int
	statusMsg  string
}

// StartTrace starts a new Langfuse trace root span, or a child span if ctx
// already belongs to an active trace (so nested flows like heartbeat -> turn
// stay connected under one trace). Returns (ctx, nil) when t is nil.
func (t *Tracer) StartTrace(ctx context.Context, opts TraceOptions) (context.Context, *Span) {
	if t == nil {
		return ctx, nil
	}
	obsType := opts.ObservationType
	if obsType == "" {
		obsType = TypeAgent
	}
	name := opts.Name
	if name == "" {
		name = "wally"
	}

	parent, hasParent := ctx.Value(ctxKey{}).(traceState)
	s := &Span{
		tracer:     t,
		spanID:     newHexID(8),
		name:       name,
		kind:       spanKindInternal,
		startTime:  t.now().UTC(),
		attrs:      make(map[string]otlpKeyValue, 12),
		statusCode: statusCodeOK,
	}

	sessionID := opts.SessionID
	userID := opts.UserID
	if hasParent {
		s.traceID = parent.traceID
		s.parentSpanID = parent.parentSpanID
		if sessionID == "" {
			sessionID = parent.sessionID
		}
		if userID == "" {
			userID = parent.userID
		}
	} else {
		s.traceID = newHexID(16)
		s.isRoot = true
		s.setAttrLocked(stringAttr("langfuse.trace.name", name))
	}

	s.setAttrLocked(stringAttr("langfuse.observation.type", obsType))
	if sessionID != "" {
		s.setAttrLocked(stringAttr("langfuse.session.id", sessionID))
	}
	if userID != "" {
		s.setAttrLocked(stringAttr("langfuse.user.id", userID))
	}
	if s.isRoot {
		if tags := cleanTags(opts.Tags); len(tags) > 0 {
			s.setAttrLocked(stringSliceAttr("langfuse.trace.tags", tags))
		}
	}
	if opts.Input != nil {
		encoded := encodePayload(opts.Input)
		s.setAttrLocked(stringAttr("langfuse.observation.input", encoded))
		if s.isRoot {
			s.setAttrLocked(stringAttr("langfuse.trace.input", encoded))
		}
	}
	for k, v := range opts.Metadata {
		if kv, ok := anyAttr("langfuse.observation.metadata."+k, v); ok {
			s.setAttrLocked(kv)
		}
		if s.isRoot {
			if kv, ok := anyAttr("langfuse.trace.metadata."+k, v); ok {
				s.setAttrLocked(kv)
			}
		}
	}

	next := traceState{
		traceID:      s.traceID,
		parentSpanID: s.spanID,
		sessionID:    sessionID,
		userID:       userID,
	}
	return context.WithValue(ctx, ctxKey{}, next), s
}

// StartSpan starts a child observation of the active span in ctx. If ctx has
// no active trace, it creates a standalone root trace so isolated calls (such
// as background consolidation or evaluation) are still recorded.
func (t *Tracer) StartSpan(ctx context.Context, name, obsType string) (context.Context, *Span) {
	if t == nil {
		return ctx, nil
	}
	if obsType == "" {
		obsType = TypeSpan
	}
	if name == "" {
		name = obsType
	}
	parent, hasParent := ctx.Value(ctxKey{}).(traceState)
	s := &Span{
		tracer:     t,
		spanID:     newHexID(8),
		name:       name,
		kind:       spanKindInternal,
		startTime:  t.now().UTC(),
		attrs:      make(map[string]otlpKeyValue, 12),
		statusCode: statusCodeOK,
	}
	if hasParent {
		s.traceID = parent.traceID
		s.parentSpanID = parent.parentSpanID
		if parent.sessionID != "" {
			s.setAttrLocked(stringAttr("langfuse.session.id", parent.sessionID))
		}
		if parent.userID != "" {
			s.setAttrLocked(stringAttr("langfuse.user.id", parent.userID))
		}
	} else {
		s.traceID = newHexID(16)
		s.isRoot = true
		s.setAttrLocked(stringAttr("langfuse.trace.name", name))
	}
	s.setAttrLocked(stringAttr("langfuse.observation.type", obsType))

	next := traceState{
		traceID:      s.traceID,
		parentSpanID: s.spanID,
		sessionID:    parent.sessionID,
		userID:       parent.userID,
	}
	return context.WithValue(ctx, ctxKey{}, next), s
}

// TraceID returns the 32-character hex trace ID, or "" for a nil span.
func (s *Span) TraceID() string {
	if s == nil {
		return ""
	}
	return s.traceID
}

// SpanID returns the 16-character hex span ID, or "" for a nil span.
func (s *Span) SpanID() string {
	if s == nil {
		return ""
	}
	return s.spanID
}

// SetKind sets the OTLP span kind (internal vs client).
func (s *Span) SetKind(kind int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.kind = kind
}

// SetInput sets langfuse.observation.input (and langfuse.trace.input on a root
// span).
func (s *Span) SetInput(v any) {
	if s == nil || v == nil {
		return
	}
	encoded := encodePayload(v)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.setAttrLocked(stringAttr("langfuse.observation.input", encoded))
	if s.isRoot {
		s.setAttrLocked(stringAttr("langfuse.trace.input", encoded))
	}
}

// SetOutput sets langfuse.observation.output (and langfuse.trace.output on a
// root span).
func (s *Span) SetOutput(v any) {
	if s == nil || v == nil {
		return
	}
	encoded := encodePayload(v)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.setAttrLocked(stringAttr("langfuse.observation.output", encoded))
	if s.isRoot {
		s.setAttrLocked(stringAttr("langfuse.trace.output", encoded))
	}
}

// SetModel sets both langfuse.observation.model.name and gen_ai.request.model.
func (s *Span) SetModel(model string) {
	if s == nil || model == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.setAttrLocked(stringAttr("langfuse.observation.model.name", model))
	s.setAttrLocked(stringAttr("gen_ai.request.model", model))
}

// SetModelParameters sets langfuse.observation.model.parameters as a JSON object.
func (s *Span) SetModelParameters(params map[string]any) {
	if s == nil || len(params) == 0 {
		return
	}
	b, err := json.Marshal(params)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.setAttrLocked(stringAttr("langfuse.observation.model.parameters", string(b)))
}

// SetUsage sets token usage in both Langfuse's usage_details JSON format and
// OpenTelemetry's gen_ai.usage.* attributes.
func (s *Span) SetUsage(inputTokens, outputTokens int) {
	if s == nil || (inputTokens == 0 && outputTokens == 0) {
		return
	}
	total := inputTokens + outputTokens
	b, _ := json.Marshal(map[string]int{
		"input":  inputTokens,
		"output": outputTokens,
		"total":  total,
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.setAttrLocked(stringAttr("langfuse.observation.usage_details", string(b)))
	s.setAttrLocked(intAttr("gen_ai.usage.input_tokens", int64(inputTokens)))
	s.setAttrLocked(intAttr("gen_ai.usage.output_tokens", int64(outputTokens)))
}

// SetCompletionStartTime records when the first completion token arrived
// (time to first token) as an RFC3339Nano UTC timestamp.
func (s *Span) SetCompletionStartTime(t time.Time) {
	if s == nil || t.IsZero() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.setAttrLocked(stringAttr("langfuse.observation.completion_start_time", t.UTC().Format(time.RFC3339Nano)))
}

// SetAttribute sets an arbitrary OTLP attribute on the span.
func (s *Span) SetAttribute(key string, val any) {
	if s == nil || key == "" {
		return
	}
	kv, ok := anyAttr(key, val)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.setAttrLocked(kv)
}

// SetMetadata sets langfuse.observation.metadata.<key> (and
// langfuse.trace.metadata.<key> on a root span).
func (s *Span) SetMetadata(key string, val any) {
	if s == nil || key == "" {
		return
	}
	kv, ok := anyAttr("langfuse.observation.metadata."+key, val)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	s.setAttrLocked(kv)
	if s.isRoot {
		if tkv, ok := anyAttr("langfuse.trace.metadata."+key, val); ok {
			s.setAttrLocked(tkv)
		}
	}
}

// SetLevel sets langfuse.observation.level and optionally
// langfuse.observation.status_message. When level is LevelError, the OTLP span
// status is also set to ERROR.
func (s *Span) SetLevel(level, statusMessage string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return
	}
	if level != "" {
		s.setAttrLocked(stringAttr("langfuse.observation.level", level))
	}
	if statusMessage != "" {
		s.setAttrLocked(stringAttr("langfuse.observation.status_message", truncateString(statusMessage, 4096)))
	}
	if level == LevelError {
		s.statusCode = statusCodeError
		s.statusMsg = truncateString(statusMessage, 4096)
	}
}

// RecordError marks the span as failed with err's message.
func (s *Span) RecordError(err error) {
	if s == nil || err == nil {
		return
	}
	s.SetLevel(LevelError, err.Error())
}

// End completes the span and enqueues it for export. Calling End more than
// once is a no-op.
func (s *Span) End() {
	if s == nil {
		return
	}
	endTime := s.tracer.now().UTC()
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	attrs := make([]otlpKeyValue, 0, len(s.attrOrder))
	for _, k := range s.attrOrder {
		attrs = append(attrs, s.attrs[k])
	}
	status := &otlpStatus{Code: s.statusCode, Message: s.statusMsg}
	s.mu.Unlock()

	if endTime.Before(s.startTime) {
		endTime = s.startTime
	}
	s.tracer.enqueue(otlpSpan{
		TraceID:           s.traceID,
		SpanID:            s.spanID,
		ParentSpanID:      s.parentSpanID,
		Name:              s.name,
		Kind:              s.kind,
		StartTimeUnixNano: strconv.FormatInt(s.startTime.UnixNano(), 10),
		EndTimeUnixNano:   strconv.FormatInt(endTime.UnixNano(), 10),
		Attributes:        attrs,
		Status:            status,
	})
}

func (s *Span) setAttrLocked(kv otlpKeyValue) {
	if _, exists := s.attrs[kv.Key]; !exists {
		s.attrOrder = append(s.attrOrder, kv.Key)
	}
	s.attrs[kv.Key] = kv
}

func newHexID(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func cleanTags(tags []string) []string {
	var out []string
	for _, tag := range tags {
		tag = strings.TrimSpace(tag)
		if tag == "" || slices.Contains(out, tag) {
			continue
		}
		out = append(out, tag)
	}
	return out
}

func encodePayload(v any) string {
	switch x := v.(type) {
	case string:
		return truncateString(x, maxPayloadBytes)
	case json.RawMessage:
		s := strings.TrimSpace(string(x))
		if len(s) <= maxPayloadBytes && json.Valid([]byte(s)) {
			return s
		}
		return truncateString(s, maxPayloadBytes)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return truncateString(err.Error(), maxPayloadBytes)
		}
		if len(b) <= maxPayloadBytes {
			return string(b)
		}
		return truncateString(string(b), maxPayloadBytes)
	}
}

func truncateString(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const suffix = "...(truncated)"
	limit := maxBytes - len(suffix)
	if limit <= 0 {
		return s[:maxBytes]
	}
	// Back up to a UTF-8 rune boundary.
	for limit > 0 && (s[limit]&0xc0) == 0x80 {
		limit--
	}
	return s[:limit] + suffix
}
