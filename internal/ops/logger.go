package ops

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"

	"github.com/EdenExperiments/agentic-software-factory/pkg/secretclassifier"
)

type traceIDContextKey struct{}

// WithTraceID returns a child context carrying traceID when non-blank.
func WithTraceID(ctx context.Context, traceID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(traceID)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, traceIDContextKey{}, trimmed)
}

// TraceIDFromContext extracts the trace_id stored in ctx, or "" if absent.
func TraceIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	traceID, _ := ctx.Value(traceIDContextKey{}).(string)
	return traceID
}

// EnsureTraceID returns the existing trace_id from ctx or generates and attaches a new one.
func EnsureTraceID(ctx context.Context) (context.Context, string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if existing := TraceIDFromContext(ctx); existing != "" {
		return ctx, existing
	}
	traceID := newRandomID("tr")
	return WithTraceID(ctx, traceID), traceID
}

type redactingSink struct {
	mu sync.Mutex
	rw *secretclassifier.RedactingWriter
}

// RedactingSlogHandler wraps slog.JSONHandler so every JSON log line passes through
// secretclassifier.NewRedactingWriter and automatically includes trace_id from context.
type RedactingSlogHandler struct {
	sink         *redactingSink
	inner        slog.Handler
	hasTraceAttr bool
}

// NewRedactingSlogHandler creates a JSON slog.Handler writing through
// secretclassifier.NewRedactingWriter(dst, classifier).
func NewRedactingSlogHandler(
	dst io.Writer,
	classifier *secretclassifier.Classifier,
	opts *slog.HandlerOptions,
) (*RedactingSlogHandler, error) {
	if dst == nil {
		return nil, errors.New("log destination writer must not be nil")
	}
	rw := secretclassifier.NewRedactingWriter(dst, classifier)
	inner := slog.NewJSONHandler(rw, opts)
	return &RedactingSlogHandler{
		sink:  &redactingSink{rw: rw},
		inner: inner,
	}, nil
}

// NewLogger constructs a *slog.Logger backed by NewRedactingSlogHandler.
func NewLogger(
	dst io.Writer,
	classifier *secretclassifier.Classifier,
	opts *slog.HandlerOptions,
) (*slog.Logger, *RedactingSlogHandler, error) {
	handler, err := NewRedactingSlogHandler(dst, classifier, opts)
	if err != nil {
		return nil, nil, err
	}
	return slog.New(handler), handler, nil
}

// Enabled reports whether the underlying handler handles records at level.
func (h *RedactingSlogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

// Handle injects trace_id from ctx (if present and not already set), serializes the
// JSON record through RedactingWriter, and flushes the sliding-window buffer.
func (h *RedactingSlogHandler) Handle(ctx context.Context, r slog.Record) error {
	rec := r
	if !h.hasTraceAttr {
		if traceID := TraceIDFromContext(ctx); traceID != "" && !recordHasAttr(r, "trace_id") {
			rec = r.Clone()
			rec.AddAttrs(slog.String("trace_id", traceID))
		}
	}

	h.sink.mu.Lock()
	defer h.sink.mu.Unlock()
	if err := h.inner.Handle(ctx, rec); err != nil {
		return err
	}
	return h.sink.rw.Flush()
}

// WithAttrs returns a new handler sharing the same synchronized RedactingWriter.
func (h *RedactingSlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	hasTrace := h.hasTraceAttr || sliceHasAttr(attrs, "trace_id")
	return &RedactingSlogHandler{
		sink:         h.sink,
		inner:        h.inner.WithAttrs(attrs),
		hasTraceAttr: hasTrace,
	}
}

// WithGroup returns a new handler sharing the same synchronized RedactingWriter.
func (h *RedactingSlogHandler) WithGroup(name string) slog.Handler {
	return &RedactingSlogHandler{
		sink:         h.sink,
		inner:        h.inner.WithGroup(name),
		hasTraceAttr: h.hasTraceAttr,
	}
}

// Flush flushes any buffered bytes in the underlying RedactingWriter.
func (h *RedactingSlogHandler) Flush() error {
	h.sink.mu.Lock()
	defer h.sink.mu.Unlock()
	return h.sink.rw.Flush()
}

// Close flushes and closes the underlying RedactingWriter without closing dst.
func (h *RedactingSlogHandler) Close() error {
	h.sink.mu.Lock()
	defer h.sink.mu.Unlock()
	return h.sink.rw.Close()
}

func recordHasAttr(r slog.Record, key string) bool {
	found := false
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			found = true
			return false
		}
		return true
	})
	return found
}

func sliceHasAttr(attrs []slog.Attr, key string) bool {
	for _, a := range attrs {
		if a.Key == key {
			return true
		}
	}
	return false
}
