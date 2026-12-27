package secretclassifier

import (
	"bytes"
	"errors"
	"io"
	"sync"
)

const (
	// MinOverlapBytes is the minimum sliding-window lookahead retained between
	// Write calls so secrets split across chunk boundaries are never leaked.
	MinOverlapBytes = 256

	maxPEMHoldBytes = 64 * 1024
)

var (
	pemBeginMarker = []byte("-----BEGIN ")
	pemEndMarker   = []byte("-----END ")
	pemKeySuffix   = []byte("PRIVATE KEY-----")
)

// RedactingWriter wraps an io.Writer and scrubs secrets across arbitrary Write
// chunk boundaries using a sliding-window overlap buffer.
type RedactingWriter struct {
	mu         sync.Mutex
	dst        io.Writer
	classifier *Classifier
	overlap    int
	buf        []byte
	closed     bool
}

// NewRedactingWriter returns a RedactingWriter using c (or a default Classifier
// if c is nil) with at least MinOverlapBytes of sliding-window overlap.
func NewRedactingWriter(dst io.Writer, c *Classifier) *RedactingWriter {
	return NewRedactingWriterWithOverlap(dst, c, MinOverlapBytes)
}

// NewRedactingWriterWithOverlap returns a RedactingWriter with a configurable
// sliding-window overlap clamped to at least MinOverlapBytes and the longest
// registered literal in c.
func NewRedactingWriterWithOverlap(dst io.Writer, c *Classifier, overlap int) *RedactingWriter {
	if c == nil {
		c = New()
	}
	if overlap < MinOverlapBytes {
		overlap = MinOverlapBytes
	}
	return &RedactingWriter{
		dst:        dst,
		classifier: c,
		overlap:    overlap,
	}
}

// Write buffers p, redacts any complete or straddling secrets before the
// sliding-window tail, and writes the safe prefix to the underlying writer.
func (w *RedactingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.dst == nil {
		return 0, errors.New("secretclassifier: nil destination writer")
	}
	if w.closed {
		return 0, errors.New("secretclassifier: writer closed")
	}
	if len(p) == 0 {
		return 0, nil
	}

	w.buf = append(w.buf, p...)
	if err := w.drainSafe(); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush redacts and writes all remaining buffered bytes to the underlying writer.
func (w *RedactingWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.dst == nil {
		return errors.New("secretclassifier: nil destination writer")
	}
	if len(w.buf) == 0 {
		return nil
	}
	redacted := w.classifier.RedactBytes(w.buf)
	w.buf = w.buf[:0]
	return writeAll(w.dst, redacted)
}

// Close flushes all remaining buffered bytes and marks the writer closed.
// It does not close the underlying io.Writer.
func (w *RedactingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	w.closed = true
	if w.dst == nil {
		return errors.New("secretclassifier: nil destination writer")
	}
	if len(w.buf) == 0 {
		return nil
	}
	redacted := w.classifier.RedactBytes(w.buf)
	w.buf = w.buf[:0]
	return writeAll(w.dst, redacted)
}

func (w *RedactingWriter) effectiveOverlap() int {
	overlap := w.overlap
	if overlap < MinOverlapBytes {
		overlap = MinOverlapBytes
	}
	if maxLit := w.classifier.MaxLiteralLen(); maxLit > overlap {
		overlap = maxLit
	}
	return overlap
}

func (w *RedactingWriter) drainSafe() error {
	if pemIdx, open := openPEMBlockIndex(w.buf); open {
		if pemIdx > 0 {
			return w.emitUpTo(pemIdx)
		}
		return nil
	}
	safeLimit := len(w.buf) - w.effectiveOverlap()
	if safeLimit <= 0 {
		return nil
	}
	return w.emitUpTo(safeLimit)
}

func (w *RedactingWriter) emitUpTo(safeLimit int) error {
	findings := w.classifier.scanSpans(string(w.buf))
	safeLimit = clampSafeLimit(findings, safeLimit)
	cursor := 0
	for _, f := range findings {
		if f.Start >= safeLimit {
			break
		}
		var err error
		cursor, err = w.emitFinding(f, cursor)
		if err != nil {
			return err
		}
	}
	if cursor < safeLimit {
		if err := writeAll(w.dst, w.buf[cursor:safeLimit]); err != nil {
			return err
		}
		cursor = safeLimit
	}
	remaining := len(w.buf) - cursor
	copy(w.buf, w.buf[cursor:])
	w.buf = w.buf[:remaining]
	return nil
}

func clampSafeLimit(findings []spanFinding, safeLimit int) int {
	for i := len(findings) - 1; i >= 0; i-- {
		if findings[i].End > safeLimit && findings[i].matchStart < safeLimit {
			safeLimit = findings[i].matchStart
		}
	}
	return safeLimit
}

func (w *RedactingWriter) emitFinding(f spanFinding, cursor int) (int, error) {
	if f.Start > cursor {
		if err := writeAll(w.dst, w.buf[cursor:f.Start]); err != nil {
			return cursor, err
		}
	}
	if err := writeAll(w.dst, []byte("[REDACTED:"+f.Rule+"]")); err != nil {
		return cursor, err
	}
	return f.End, nil
}

func openPEMBlockIndex(buf []byte) (int, bool) {
	idx := bytes.LastIndex(buf, pemBeginMarker)
	if idx < 0 {
		return -1, false
	}
	if len(buf)-idx >= maxPEMHoldBytes {
		return -1, false
	}
	tail := buf[idx:]
	endIdx := bytes.Index(tail, pemEndMarker)
	if endIdx < 0 {
		return idx, true
	}
	if !bytes.Contains(tail[endIdx:], pemKeySuffix) {
		return idx, true
	}
	return -1, false
}

func writeAll(dst io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := dst.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
