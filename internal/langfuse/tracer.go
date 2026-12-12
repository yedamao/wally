package langfuse

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultHost          = "https://cloud.langfuse.com"
	defaultFlushInterval = 5 * time.Second
	defaultMaxBatchSize  = 64
	defaultMaxQueueSize  = 1024
	defaultHTTPTimeout   = 10 * time.Second
	maxBatchPayloadBytes = 1500 << 10 // 1.5 MiB safety cap per OTLP POST
	maxSendAttempts      = 3
	otlpTracesPath       = "/api/public/otel/v1/traces"
	ingestionVersionHdr  = "x-langfuse-ingestion-version"
	ingestionVersionVal  = "4"
)

// Config configures a Langfuse OTLP Tracer.
type Config struct {
	// Host is the Langfuse base URL (defaults to https://cloud.langfuse.com).
	Host string
	// PublicKey and SecretKey authenticate OTLP requests via HTTP Basic Auth.
	PublicKey string
	SecretKey string
	// Environment sets langfuse.environment on exported resource spans.
	Environment string
	// Release sets langfuse.release and service.version on exported resource spans.
	Release string
	// FlushInterval controls periodic background flushing (default 5s).
	FlushInterval time.Duration
	// MaxBatchSize caps spans per OTLP HTTP request (default 64).
	MaxBatchSize int
	// MaxQueueSize caps buffered spans waiting to be exported (default 1024).
	MaxQueueSize int
	// HTTPClient overrides the HTTP client used to post traces.
	HTTPClient *http.Client
	// Logger receives export warnings/errors; nil discards output.
	Logger *slog.Logger
	// Now overrides time.Now for tests.
	Now func() time.Time
}

type flushReq struct {
	ctx  context.Context
	done chan error
}

// Tracer batches completed spans and exports them asynchronously to Langfuse's
// OTLP/HTTP JSON endpoint. All methods are safe for concurrent use, and calling
// methods on a nil *Tracer is a no-op.
type Tracer struct {
	endpoint    string
	authHeader  string
	environment string
	release     string
	flushEvery  time.Duration
	maxBatch    int
	client      *http.Client
	log         *slog.Logger
	now         func() time.Time

	ch      chan otlpSpan
	flushCh chan flushReq
	done    chan struct{}

	mu      sync.Mutex
	closed  bool
	dropped atomic.Int64
}

// New creates a Tracer and starts its background export worker. Call Close to
// flush remaining spans on shutdown.
func New(cfg Config) (*Tracer, error) {
	host := strings.TrimSpace(cfg.Host)
	if host == "" {
		host = defaultHost
	}
	u, err := url.Parse(host)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("langfuse: host must be an http:// or https:// URL, got %q", cfg.Host)
	}
	pk := strings.TrimSpace(cfg.PublicKey)
	sk := strings.TrimSpace(cfg.SecretKey)
	if pk == "" {
		return nil, errors.New("langfuse: publicKey is required (set langfuse.publicKey or WALLY_LANGFUSE_PUBLIC_KEY / LANGFUSE_PUBLIC_KEY)")
	}
	if sk == "" {
		return nil, errors.New("langfuse: secretKey is required (set langfuse.secretKey or WALLY_LANGFUSE_SECRET_KEY / LANGFUSE_SECRET_KEY)")
	}

	flushEvery := cfg.FlushInterval
	if flushEvery <= 0 {
		flushEvery = defaultFlushInterval
	}
	maxBatch := cfg.MaxBatchSize
	if maxBatch <= 0 {
		maxBatch = defaultMaxBatchSize
	}
	maxQueue := cfg.MaxQueueSize
	if maxQueue <= 0 {
		maxQueue = defaultMaxQueueSize
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte(pk+":"+sk))
	endpoint := strings.TrimRight(host, "/") + otlpTracesPath

	t := &Tracer{
		endpoint:    endpoint,
		authHeader:  auth,
		environment: strings.TrimSpace(cfg.Environment),
		release:     strings.TrimSpace(cfg.Release),
		flushEvery:  flushEvery,
		maxBatch:    maxBatch,
		client:      client,
		log:         logger,
		now:         now,
		ch:          make(chan otlpSpan, maxQueue),
		flushCh:     make(chan flushReq),
		done:        make(chan struct{}),
	}
	go t.run()
	return t, nil
}

// Dropped returns the number of spans dropped due to a full export queue.
func (t *Tracer) Dropped() int64 {
	if t == nil {
		return 0
	}
	return t.dropped.Load()
}

// Flush exports all currently queued spans, blocking until they are sent or
// ctx expires.
func (t *Tracer) Flush(ctx context.Context) error {
	if t == nil {
		return nil
	}
	req := flushReq{ctx: ctx, done: make(chan error, 1)}
	select {
	case t.flushCh <- req:
	case <-t.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-req.done:
		return err
	case <-t.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops accepting new spans, flushes all queued spans within ctx, and
// waits for the background worker to exit. Calling Close more than once is
// safe.
func (t *Tracer) Close(ctx context.Context) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		select {
		case <-t.done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t.closed = true
	close(t.ch)
	t.mu.Unlock()

	select {
	case <-t.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t *Tracer) enqueue(span otlpSpan) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	select {
	case t.ch <- span:
		t.mu.Unlock()
	default:
		t.mu.Unlock()
		n := t.dropped.Add(1)
		if n == 1 || n%100 == 0 {
			t.log.Warn("langfuse: export queue full; dropping spans", "dropped", n)
		}
	}
}

func (t *Tracer) run() {
	defer close(t.done)
	ticker := time.NewTicker(t.flushEvery)
	defer ticker.Stop()

	batch := make([]otlpSpan, 0, t.maxBatch)
	flush := func(ctx context.Context) error {
		if len(batch) == 0 {
			return nil
		}
		err := t.exportChunked(ctx, batch)
		batch = batch[:0]
		return err
	}

	for {
		select {
		case sp, ok := <-t.ch:
			if !ok {
				// Drain complete; export remaining spans with a bounded timeout.
				ctx, cancel := context.WithTimeout(context.Background(), defaultHTTPTimeout)
				_ = flush(ctx)
				cancel()
				return
			}
			batch = append(batch, sp)
			if len(batch) >= t.maxBatch {
				ctx, cancel := context.WithTimeout(context.Background(), defaultHTTPTimeout)
				_ = flush(ctx)
				cancel()
			}
		case <-ticker.C:
			if len(batch) > 0 {
				ctx, cancel := context.WithTimeout(context.Background(), defaultHTTPTimeout)
				_ = flush(ctx)
				cancel()
			}
		case req := <-t.flushCh:
			// Drain any spans already sitting in t.ch so Flush covers
			// everything enqueued before Flush was called.
		drain:
			for {
				select {
				case sp, ok := <-t.ch:
					if !ok {
						err := flush(req.ctx)
						req.done <- err
						return
					}
					batch = append(batch, sp)
					if len(batch) >= t.maxBatch {
						if err := flush(req.ctx); err != nil {
							req.done <- err
							break drain
						}
					}
				default:
					req.done <- flush(req.ctx)
					break drain
				}
			}
		}
	}
}

// exportChunked splits spans if needed so no single OTLP JSON POST exceeds
// maxBatchPayloadBytes.
func (t *Tracer) exportChunked(ctx context.Context, spans []otlpSpan) error {
	if len(spans) == 0 {
		return nil
	}
	payload, err := t.marshalBatch(spans)
	if err != nil {
		t.log.Warn("langfuse: encode OTLP batch failed", "error", err)
		return err
	}
	if len(payload) <= maxBatchPayloadBytes || len(spans) == 1 {
		return t.sendPayload(ctx, payload, len(spans))
	}
	mid := len(spans) / 2
	err1 := t.exportChunked(ctx, spans[:mid])
	err2 := t.exportChunked(ctx, spans[mid:])
	return errors.Join(err1, err2)
}

func (t *Tracer) marshalBatch(spans []otlpSpan) ([]byte, error) {
	resAttrs := []otlpKeyValue{
		stringAttr("service.name", "wally"),
	}
	if t.release != "" {
		resAttrs = append(resAttrs,
			stringAttr("service.version", t.release),
			stringAttr("langfuse.release", t.release),
		)
	}
	if t.environment != "" {
		resAttrs = append(resAttrs, stringAttr("langfuse.environment", t.environment))
	}
	req := exportTraceRequest{
		ResourceSpans: []resourceSpans{
			{
				Resource: otlpResource{Attributes: resAttrs},
				ScopeSpans: []scopeSpans{
					{
						Scope: otlpScope{Name: "wally", Version: t.release},
						Spans: spans,
					},
				},
			},
		},
	}
	return json.Marshal(req)
}

func (t *Tracer) sendPayload(ctx context.Context, payload []byte, count int) error {
	var lastErr error
	backoff := 200 * time.Millisecond
	for attempt := range maxSendAttempts {
		if attempt > 0 {
			timer := time.NewTimer(backoff)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			}
			backoff *= 3
		}
		retry, err := t.postOnce(ctx, payload)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retry || ctx.Err() != nil {
			break
		}
	}
	t.log.Warn("langfuse: export failed", "spans", count, "error", lastErr)
	return lastErr
}

func (t *Tracer) postOnce(ctx context.Context, payload []byte) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(payload))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", t.authHeader)
	req.Header.Set(ingestionVersionHdr, ingestionVersionVal)
	ua := "wally"
	if t.release != "" {
		ua += "/" + t.release
	}
	req.Header.Set("User-Agent", ua)

	resp, err := t.client.Do(req)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return false, nil
	}
	msg := strings.TrimSpace(string(body))
	if msg != "" {
		err = fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
	} else {
		err = fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
	return retryable, err
}
