package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

const (
	defaultSSEMaxStreams           = 16
	defaultSSEMaxLineBytes         = 64 * 1024
	defaultSSEHeartbeatInterval    = 20 * time.Second
	defaultSSEWriteTimeout         = 15 * time.Second
	defaultSSERotationPollInterval = 250 * time.Millisecond

	defaultLogStreamLines = 50
	maxLogStreamLines     = 500
	maxRetainedSSEBufCap  = 8192

	sseEventLog       = "log"
	sseEventHeartbeat = "heartbeat"
	sseEventRotated   = "rotated"
	sseEventEOF       = "eof"
	sseEventError     = "error"
)

// sseStreamLimiter caps the total number of concurrent SSE log streams across
// all streaming endpoints.
type sseStreamLimiter struct {
	mu     sync.Mutex
	active int
	max    int
}

func newSSEStreamLimiter(maxStreams int) *sseStreamLimiter {
	if maxStreams <= 0 {
		maxStreams = defaultSSEMaxStreams
	}
	return &sseStreamLimiter{max: maxStreams}
}

// Acquire reserves a streaming slot and returns an idempotent release function.
// Returns (nil, false) when the concurrency limit has been reached.
func (l *sseStreamLimiter) Acquire() (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active >= l.max {
		return nil, false
	}
	l.active++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			if l.active > 0 {
				l.active--
			}
			l.mu.Unlock()
		})
	}, true
}

// Active reports the current number of active SSE streams.
func (l *sseStreamLimiter) Active() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active
}

// Max reports the configured maximum concurrent SSE streams.
func (l *sseStreamLimiter) Max() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.max
}

func (s *Server) getSSELimiter() *sseStreamLimiter {
	s.sseLimiterMu.Lock()
	defer s.sseLimiterMu.Unlock()
	if s.sseLimiter == nil {
		s.sseLimiter = newSSEStreamLimiter(defaultSSEMaxStreams)
	}
	return s.sseLimiter
}

func (s *Server) getSSEMaxLineBytes() int {
	if s.sseMaxLineBytes > 0 {
		return s.sseMaxLineBytes
	}
	return defaultSSEMaxLineBytes
}

func (s *Server) getSSEHeartbeatInterval() time.Duration {
	if s.sseHeartbeatInterval > 0 {
		return s.sseHeartbeatInterval
	}
	return defaultSSEHeartbeatInterval
}

func (s *Server) getSSEWriteTimeout() time.Duration {
	if s.sseWriteTimeout > 0 {
		return s.sseWriteTimeout
	}
	return defaultSSEWriteTimeout
}

func (s *Server) getSSERotationPollInterval() time.Duration {
	if s.sseRotationPollInterval > 0 {
		return s.sseRotationPollInterval
	}
	return defaultSSERotationPollInterval
}

// newSSEStreamContext creates a stream context cancelled when either the client
// disconnects (reqCtx) or the API server shuts down (s.cancelCtx).
func (s *Server) newSSEStreamContext(reqCtx context.Context) (context.Context, context.CancelFunc) {
	streamCtx, cancel := context.WithCancel(reqCtx)
	if s.cancelCtx == nil {
		return streamCtx, cancel
	}
	if s.cancelCtx.Err() != nil {
		cancel()
		return streamCtx, cancel
	}
	stopAfter := context.AfterFunc(s.cancelCtx, cancel)
	return streamCtx, func() {
		stopAfter()
		cancel()
	}
}

// parseLogStreamLines validates the optional ?lines=0..500 query parameter.
func parseLogStreamLines(r *http.Request) (int, error) {
	vals, present := r.URL.Query()["lines"]
	if !present {
		return defaultLogStreamLines, nil
	}
	if len(vals) != 1 {
		return 0, fmt.Errorf("invalid lines parameter: must be specified at most once")
	}
	raw := vals[0]
	if raw == "" || strings.TrimSpace(raw) != raw || strings.HasPrefix(raw, "+") {
		return 0, fmt.Errorf("invalid lines parameter: must be an integer between 0 and %d", maxLogStreamLines)
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > maxLogStreamLines {
		return 0, fmt.Errorf("invalid lines parameter: must be an integer between 0 and %d", maxLogStreamLines)
	}
	return n, nil
}

// errStreamCredentialInactive ends a stream whose managed token was revoked or expired.
var errStreamCredentialInactive = errors.New("API token is no longer active")

// sseWriter manages Server-Sent Events headers, framing, flushing, and
// per-write bounded deadlines over an HTTP response.
type sseWriter struct {
	w            http.ResponseWriter
	rc           *http.ResponseController
	writeTimeout time.Duration
	authorized   func() bool // nil = no managed token to re-check
	mu           sync.Mutex
	buf          bytes.Buffer
}

// newSSEWriter clears the per-request HTTP write deadline, writes the standard
// SSE response headers with status 200 OK, and flushes immediately so clients
// receive headers without waiting for the first event.
func newSSEWriter(w http.ResponseWriter, writeTimeout time.Duration) (*sseWriter, error) {
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, err
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	if writeTimeout > 0 {
		if err := rc.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return nil, err
		}
	}
	flushErr := rc.Flush()
	_ = rc.SetWriteDeadline(time.Time{})
	if flushErr != nil && !errors.Is(flushErr, http.ErrNotSupported) {
		return nil, flushErr
	}

	return &sseWriter{
		w:            w,
		rc:           rc,
		writeTimeout: writeTimeout,
	}, nil
}

// SendEvent marshals payload as single-line JSON and flushes an SSE frame.
func (sw *sseWriter) SendEvent(eventType string, payload any) error {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	defer func() {
		if sw.buf.Cap() > maxRetainedSSEBufCap {
			sw.buf = bytes.Buffer{}
		}
	}()

	sw.buf.Reset()
	sw.buf.WriteString("event: ")
	sw.buf.WriteString(eventType)
	sw.buf.WriteString("\ndata: ")
	if err := json.NewEncoder(&sw.buf).Encode(payload); err != nil {
		return fmt.Errorf("marshal SSE %s payload: %w", eventType, err)
	}
	sw.buf.WriteByte('\n')

	return sw.writeFrame(sw.buf.Bytes())
}

func (sw *sseWriter) writeFrame(frame []byte) error {
	if sw.authorized != nil && !sw.authorized() {
		return errStreamCredentialInactive
	}
	if sw.writeTimeout > 0 {
		if err := sw.rc.SetWriteDeadline(time.Now().Add(sw.writeTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		defer func() {
			_ = sw.rc.SetWriteDeadline(time.Time{})
		}()
	}
	if _, err := sw.w.Write(frame); err != nil {
		return err
	}
	if err := sw.rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

func (sw *sseWriter) SendLog(ev dto.LogStreamEvent) error {
	return sw.SendEvent(sseEventLog, ev)
}

func (sw *sseWriter) SendHeartbeat(ts time.Time) error {
	return sw.SendEvent(sseEventHeartbeat, dto.LogStreamHeartbeat{
		Timestamp: ts,
	})
}

func (sw *sseWriter) SendRotated(filename, reason string, ts time.Time) error {
	return sw.SendEvent(sseEventRotated, dto.LogStreamRotated{
		Filename:  filename,
		Reason:    reason,
		Timestamp: ts,
	})
}

func (sw *sseWriter) SendEOF(reason string, ts time.Time) error {
	return sw.SendEvent(sseEventEOF, dto.LogStreamEOF{
		Reason:    reason,
		Timestamp: ts,
	})
}

func (sw *sseWriter) SendError(msg string, ts time.Time) error {
	return sw.SendEvent(sseEventError, dto.LogStreamError{
		Error:     msg,
		Timestamp: ts,
	})
}

// boundedLineAccumulator splits streaming byte chunks into lines while
// capping in-memory line storage at maxBytes. Oversized lines are truncated at
// a valid UTF-8 boundary and trailing bytes through the next '\n' are discarded
// without additional allocations.
type boundedLineAccumulator struct {
	maxBytes   int
	buf        []byte
	pendingCR  bool
	discarding bool
	truncated  bool
}

func newBoundedLineAccumulator(maxBytes int) *boundedLineAccumulator {
	if maxBytes <= 0 {
		maxBytes = defaultSSEMaxLineBytes
	}
	return &boundedLineAccumulator{
		maxBytes: maxBytes,
	}
}

// Reset discards any buffered partial line state.
func (a *boundedLineAccumulator) Reset() {
	a.buf = a.buf[:0]
	a.pendingCR = false
	a.discarding = false
	a.truncated = false
}

// Pending reports whether an unfinished line is buffered.
func (a *boundedLineAccumulator) Pending() bool {
	return len(a.buf) > 0 || a.pendingCR || a.truncated
}

func (a *boundedLineAccumulator) appendContent(p []byte) {
	if a.discarding || len(p) == 0 {
		return
	}
	rem := a.maxBytes - len(a.buf)
	if rem <= 0 {
		a.discarding = true
		a.truncated = true
		return
	}
	if len(p) <= rem {
		a.buf = append(a.buf, p...)
		return
	}
	a.buf = append(a.buf, p[:rem]...)
	a.discarding = true
	a.truncated = true
}

// Feed processes chunk and invokes emit for each newline-terminated line.
func (a *boundedLineAccumulator) Feed(chunk []byte, emit func(line string, truncated bool) error) error {
	for len(chunk) > 0 {
		if a.discarding {
			nl := bytes.IndexByte(chunk, '\n')
			if nl < 0 {
				return nil
			}
			line := string(trimIncompleteUTF8Tail(a.buf))
			a.Reset()
			if err := emit(line, true); err != nil {
				return err
			}
			chunk = chunk[nl+1:]
			continue
		}

		nl := bytes.IndexByte(chunk, '\n')
		hasNewline := nl >= 0
		segment := chunk
		if hasNewline {
			segment = chunk[:nl]
		}

		if a.pendingCR {
			if len(segment) == 0 && hasNewline {
				a.pendingCR = false
			} else if len(segment) > 0 {
				a.pendingCR = false
				a.appendContent([]byte{'\r'})
			}
		}

		if hasNewline {
			if len(segment) > 0 && segment[len(segment)-1] == '\r' {
				segment = segment[:len(segment)-1]
			}
			a.appendContent(segment)
			truncated := a.truncated
			var line string
			if truncated {
				line = string(trimIncompleteUTF8Tail(a.buf))
			} else {
				line = string(a.buf)
			}
			a.Reset()
			if err := emit(line, truncated); err != nil {
				return err
			}
			chunk = chunk[nl+1:]
			continue
		}

		if len(segment) > 0 && segment[len(segment)-1] == '\r' {
			a.appendContent(segment[:len(segment)-1])
			if !a.discarding {
				a.pendingCR = true
			}
		} else {
			a.appendContent(segment)
		}
		chunk = nil
	}
	return nil
}

// Flush emits any remaining non-empty buffered partial line and resets state.
func (a *boundedLineAccumulator) Flush(emit func(line string, truncated bool) error) error {
	if !a.Pending() {
		return nil
	}
	if a.pendingCR {
		a.pendingCR = false
		a.appendContent([]byte{'\r'})
	}
	truncated := a.truncated
	var line string
	if truncated {
		line = string(trimIncompleteUTF8Tail(a.buf))
	} else {
		line = string(a.buf)
	}
	a.Reset()
	return emit(line, truncated)
}

// trimIncompleteUTF8Tail trims an incomplete trailing UTF-8 sequence left by
// byte-level truncation so the resulting slice ends on a valid UTF-8 boundary.
func trimIncompleteUTF8Tail(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	limit := max(len(b)-4, 0)
	for i := len(b) - 1; i >= limit; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			return b
		}
	}
	return b
}
