// Package langfuse exports Wally's agent runs, LLM generations, and tool
// executions to Langfuse over its native OTLP/HTTP JSON endpoint
// (/api/public/otel/v1/traces) using only the Go standard library.
package langfuse

import (
	"fmt"
	"strconv"
)

// OTLP span kinds (opentelemetry.proto.trace.v1.Span.SpanKind).
const (
	spanKindInternal = 1
	spanKindClient   = 3
)

// OTLP status codes (opentelemetry.proto.trace.v1.Status.StatusCode).
const (
	statusCodeUnset = 0
	statusCodeOK    = 1
	statusCodeError = 2
)

type exportTraceRequest struct {
	ResourceSpans []resourceSpans `json:"resourceSpans"`
}

type resourceSpans struct {
	Resource   otlpResource `json:"resource"`
	ScopeSpans []scopeSpans `json:"scopeSpans"`
}

type otlpResource struct {
	Attributes []otlpKeyValue `json:"attributes,omitempty"`
}

type scopeSpans struct {
	Scope otlpScope  `json:"scope"`
	Spans []otlpSpan `json:"spans"`
}

type otlpScope struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

type otlpSpan struct {
	TraceID           string         `json:"traceId"`
	SpanID            string         `json:"spanId"`
	ParentSpanID      string         `json:"parentSpanId,omitempty"`
	Name              string         `json:"name"`
	Kind              int            `json:"kind"`
	StartTimeUnixNano string         `json:"startTimeUnixNano"`
	EndTimeUnixNano   string         `json:"endTimeUnixNano"`
	Attributes        []otlpKeyValue `json:"attributes,omitempty"`
	Status            *otlpStatus    `json:"status,omitempty"`
}

type otlpStatus struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpAnyValue struct {
	StringValue *string         `json:"stringValue,omitempty"`
	BoolValue   *bool           `json:"boolValue,omitempty"`
	IntValue    *string         `json:"intValue,omitempty"`
	DoubleValue *float64        `json:"doubleValue,omitempty"`
	ArrayValue  *otlpArrayValue `json:"arrayValue,omitempty"`
}

type otlpArrayValue struct {
	Values []otlpAnyValue `json:"values"`
}

func stringAttr(key, val string) otlpKeyValue {
	return otlpKeyValue{Key: key, Value: otlpAnyValue{StringValue: &val}}
}

func boolAttr(key string, val bool) otlpKeyValue {
	return otlpKeyValue{Key: key, Value: otlpAnyValue{BoolValue: &val}}
}

func intAttr(key string, val int64) otlpKeyValue {
	s := strconv.FormatInt(val, 10)
	return otlpKeyValue{Key: key, Value: otlpAnyValue{IntValue: &s}}
}

func floatAttr(key string, val float64) otlpKeyValue {
	return otlpKeyValue{Key: key, Value: otlpAnyValue{DoubleValue: &val}}
}

func stringSliceAttr(key string, vals []string) otlpKeyValue {
	out := make([]otlpAnyValue, len(vals))
	for i := range vals {
		v := vals[i]
		out[i] = otlpAnyValue{StringValue: &v}
	}
	return otlpKeyValue{Key: key, Value: otlpAnyValue{ArrayValue: &otlpArrayValue{Values: out}}}
}

func anyAttr(key string, val any) (otlpKeyValue, bool) {
	switch v := val.(type) {
	case nil:
		return otlpKeyValue{}, false
	case string:
		return stringAttr(key, v), true
	case bool:
		return boolAttr(key, v), true
	case int:
		return intAttr(key, int64(v)), true
	case int64:
		return intAttr(key, v), true
	case int32:
		return intAttr(key, int64(v)), true
	case uint:
		return intAttr(key, int64(v)), true
	case uint64:
		return intAttr(key, int64(v)), true
	case float64:
		return floatAttr(key, v), true
	case float32:
		return floatAttr(key, float64(v)), true
	case []string:
		return stringSliceAttr(key, v), true
	default:
		return stringAttr(key, fmt.Sprint(v)), true
	}
}
