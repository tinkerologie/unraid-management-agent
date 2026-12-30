package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/fsnotify/fsnotify"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

type sseFrame struct {
	Event string
	Data  string
}

type sseClientReader struct {
	events chan sseFrame
	errs   chan error
}

func startSSEReader(r io.Reader) *sseClientReader {
	sr := &sseClientReader{
		events: make(chan sseFrame, 256),
		errs:   make(chan error, 1),
	}
	go func() {
		defer close(sr.events)
		reader := bufio.NewReaderSize(r, 128*1024)
		var cur sseFrame
		hasData := false
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				if err != io.EOF {
					sr.errs <- err
				}
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if cur.Event != "" || hasData {
					sr.events <- cur
					cur = sseFrame{}
					hasData = false
				}
				continue
			}
			if val, ok := strings.CutPrefix(line, "event:"); ok {
				cur.Event = strings.TrimSpace(val)
			} else if val, ok := strings.CutPrefix(line, "data:"); ok {
				val = strings.TrimPrefix(val, " ")
				if hasData {
					cur.Data += "\n" + val
				} else {
					cur.Data = val
					hasData = true
				}
			}
		}
	}()
	return sr
}

func (sr *sseClientReader) nextEvent(t *testing.T, timeout time.Duration) sseFrame {
	t.Helper()
	select {
	case ev, ok := <-sr.events:
		if !ok {
			select {
			case err := <-sr.errs:
				t.Fatalf("SSE stream ended with error: %v", err)
			default:
				t.Fatal("SSE stream closed before expected event")
			}
		}
		return ev
	case <-time.After(timeout):
		t.Fatalf("timed out after %v waiting for SSE event", timeout)
		return sseFrame{}
	}
}

func (sr *sseClientReader) nextNonHeartbeatEvent(t *testing.T, timeout time.Duration) sseFrame {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			t.Fatalf("timed out after %v waiting for non-heartbeat SSE event", timeout)
		}
		ev := sr.nextEvent(t, rem)
		if ev.Event == "heartbeat" {
			continue
		}
		return ev
	}
}

func newTestHTTPServer(t *testing.T, s *Server, writeTimeout time.Duration) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(s.router)
	if writeTimeout > 0 {
		ts.Config.WriteTimeout = writeTimeout
	}
	ts.Start()
	t.Cleanup(func() {
		s.cancelFunc()
		ts.Close()
	})
	return ts
}

func appendToFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open %s for append: %v", path, err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("append to %s: %v", path, err)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func TestLogStream_ValidationAndAllowlist(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	dirEntry := filepath.Join(dir, "plugins")
	if err := os.Mkdir(dirEntry, 0o700); err != nil {
		t.Fatalf("mkdir plugins: %v", err)
	}
	setTestAllowedLogPaths(t, logFile, dirEntry)

	server, _ := setupTestServer()
	ts := newTestHTTPServer(t, server, 0)

	tests := []struct {
		name       string
		path       string
		wantStatus int
	}{
		{
			name:       "traversal filename rejected",
			path:       "/api/v1/logs/foo..bar/stream",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "backslash filename rejected",
			path:       "/api/v1/logs/foo%5Cbar/stream",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unknown log file returns 404",
			path:       "/api/v1/logs/unknown.log/stream",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "non-regular directory entry rejected",
			path:       "/api/v1/logs/plugins/stream",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "negative lines rejected",
			path:       "/api/v1/logs/syslog/stream?lines=-1",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "plus-prefixed lines rejected",
			path:       "/api/v1/logs/syslog/stream?lines=%2B5",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "lines above 500 rejected",
			path:       "/api/v1/logs/syslog/stream?lines=501",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "non-integer lines rejected",
			path:       "/api/v1/logs/syslog/stream?lines=abc",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "whitespace padded lines rejected",
			path:       "/api/v1/logs/syslog/stream?lines=%2010%20",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "empty lines value rejected",
			path:       "/api/v1/logs/syslog/stream?lines=",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "duplicate lines param rejected",
			path:       "/api/v1/logs/syslog/stream?lines=1&lines=2",
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := ts.Client().Get(ts.URL + tt.path)
			if err != nil {
				t.Fatalf("GET %s failed: %v", tt.path, err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tt.wantStatus {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want %d (body=%s)", resp.StatusCode, tt.wantStatus, string(body))
			}
			if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			var apiResp dto.Response
			if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
				t.Fatalf("decode JSON error response: %v", err)
			}
			if apiResp.Success {
				t.Error("expected Success=false for error response")
			}
			if apiResp.Message == "" {
				t.Error("expected non-empty error message")
			}
		})
	}

	// Pre-SSE validation failures must never leak stream slots.
	if active := server.getSSELimiter().Active(); active != 0 {
		t.Errorf("active SSE slots = %d, want 0", active)
	}
}

func TestLogStream_InitialTailAndHeaders(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("line 1\nline 2\nline 3\nline 4\n"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	ts := newTestHTTPServer(t, server, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=2", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", got)
	}
	if got := resp.Header.Get("Connection"); got != "keep-alive" {
		t.Errorf("Connection = %q, want keep-alive", got)
	}
	if got := resp.Header.Get("X-Accel-Buffering"); got != "no" {
		t.Errorf("X-Accel-Buffering = %q, want no", got)
	}

	reader := startSSEReader(resp.Body)
	for _, wantLine := range []string{"line 3", "line 4"} {
		ev := reader.nextEvent(t, 2*time.Second)
		if ev.Event != "log" {
			t.Fatalf("event = %q, want log", ev.Event)
		}
		var payload dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			t.Fatalf("unmarshal log event %q: %v", ev.Data, err)
		}
		if payload.Line != wantLine {
			t.Errorf("line = %q, want %q", payload.Line, wantLine)
		}
		if payload.Truncated {
			t.Errorf("expected Truncated=false for %q", wantLine)
		}
	}
	cancel()
}

func TestLogStream_DefaultLines50AndMultiChunkTail(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")

	// Write >64 KiB across 80 lines so backward chunk scanning spans multiple 32 KiB chunks.
	var sb strings.Builder
	padding := strings.Repeat("x", 1024)
	for i := 1; i <= 80; i++ {
		fmt.Fprintf(&sb, "entry-%03d-%s\n", i, padding)
	}
	if err := os.WriteFile(logFile, []byte(sb.String()), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	ts := newTestHTTPServer(t, server, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	reader := startSSEReader(resp.Body)
	for i := 31; i <= 80; i++ {
		ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev.Event != "log" {
			t.Fatalf("event = %q, want log", ev.Event)
		}
		var payload dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			t.Fatalf("unmarshal log event: %v", err)
		}
		wantPrefix := fmt.Sprintf("entry-%03d-", i)
		if !strings.HasPrefix(payload.Line, wantPrefix) {
			t.Fatalf("line[%d] prefix = %q, want %q", i-31, payload.Line[:min(16, len(payload.Line))], wantPrefix)
		}
	}
	cancel()
}

func TestLogStream_LiveAppendsAndLinesZero(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("old 1\nold 2\n"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	server.sseRotationPollInterval = 50 * time.Millisecond
	ts := newTestHTTPServer(t, server, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=0", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	reader := startSSEReader(resp.Body)

	// Append full LF, CRLF, and split partial lines.
	appendToFile(t, logFile, "live 1\nlive 2\r\npart-")
	appendToFile(t, logFile, "complete\n")

	for _, want := range []string{"live 1", "live 2", "part-complete"} {
		ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev.Event != "log" {
			t.Fatalf("event = %q, want log", ev.Event)
		}
		var payload dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			t.Fatalf("unmarshal log event: %v", err)
		}
		if payload.Line != want {
			t.Errorf("line = %q, want %q", payload.Line, want)
		}
	}
	cancel()
}

func TestLogStream_SurvivesShortWriteTimeoutAndEmitsHeartbeats(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("boot\n"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	server.sseHeartbeatInterval = 50 * time.Millisecond
	server.sseWriteTimeout = 200 * time.Millisecond
	server.sseRotationPollInterval = 40 * time.Millisecond

	// Short server WriteTimeout (80ms) must be cleared via http.ResponseController.
	ts := newTestHTTPServer(t, server, 80*time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=1", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	reader := startSSEReader(resp.Body)

	// Consume initial line.
	first := reader.nextEvent(t, 2*time.Second)
	if first.Event != "log" {
		t.Fatalf("first event = %q, want log", first.Event)
	}

	// Wait for 3 heartbeats (~150ms), well beyond the 80ms server WriteTimeout.
	for i := range 3 {
		hb := reader.nextEvent(t, 2*time.Second)
		if hb.Event != "heartbeat" {
			t.Fatalf("heartbeat[%d] event = %q, want heartbeat", i, hb.Event)
		}
		var payload dto.LogStreamHeartbeat
		if err := json.Unmarshal([]byte(hb.Data), &payload); err != nil {
			t.Fatalf("unmarshal heartbeat %q: %v", hb.Data, err)
		}
		if payload.Timestamp.IsZero() {
			t.Errorf("heartbeat[%d] timestamp is zero", i)
		}
	}

	// Stream must still deliver newly appended lines after outliving WriteTimeout.
	appendToFile(t, logFile, "still-alive\n")
	after := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if after.Event != "log" {
		t.Fatalf("event = %q, want log", after.Event)
	}
	var logEv dto.LogStreamEvent
	if err := json.Unmarshal([]byte(after.Data), &logEv); err != nil {
		t.Fatalf("unmarshal log event: %v", err)
	}
	if logEv.Line != "still-alive" {
		t.Errorf("line = %q, want still-alive", logEv.Line)
	}
	cancel()
}

func TestLogStream_OversizedLineTruncationUTF8Safe(t *testing.T) {
	t.Run("default 64 KiB cap", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		giant := strings.Repeat("A", 100*1024)
		if err := os.WriteFile(logFile, []byte(giant+"\nnormal-after\n"), 0o600); err != nil {
			t.Fatalf("write temp log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		server, _ := setupTestServer()
		ts := newTestHTTPServer(t, server, 0)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=2", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)

		ev1 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		var p1 dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev1.Data), &p1); err != nil {
			t.Fatalf("unmarshal first event: %v", err)
		}
		if !p1.Truncated {
			t.Error("expected Truncated=true for 100 KiB line")
		}
		if len(p1.Line) != defaultSSEMaxLineBytes {
			t.Errorf("truncated line length = %d, want %d", len(p1.Line), defaultSSEMaxLineBytes)
		}
		if !utf8.ValidString(p1.Line) {
			t.Error("truncated line is not valid UTF-8")
		}

		ev2 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		var p2 dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev2.Data), &p2); err != nil {
			t.Fatalf("unmarshal second event: %v", err)
		}
		if p2.Truncated {
			t.Error("expected Truncated=false for normal line")
		}
		if p2.Line != "normal-after" {
			t.Errorf("line = %q, want normal-after", p2.Line)
		}
		cancel()
	})

	t.Run("multi-byte UTF-8 boundary and exact CRLF cap", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		// 7 ASCII bytes + 4-byte emoji (straddles 10-byte cap at byte 7..11) + trailing bytes.
		// Followed by an exact 10-byte CRLF line that must NOT be marked truncated.
		content := "abcdefg😀xyz\n1234567890\r\n"
		if err := os.WriteFile(logFile, []byte(content), 0o600); err != nil {
			t.Fatalf("write temp log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		server, _ := setupTestServer()
		server.sseMaxLineBytes = 10
		ts := newTestHTTPServer(t, server, 0)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=2", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)

		ev1 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		var p1 dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev1.Data), &p1); err != nil {
			t.Fatalf("unmarshal event 1: %v", err)
		}
		if !p1.Truncated {
			t.Error("expected Truncated=true for multi-byte oversized line")
		}
		if !utf8.ValidString(p1.Line) {
			t.Errorf("truncated line %q is not valid UTF-8", p1.Line)
		}
		if p1.Line != "abcdefg" {
			t.Errorf("line = %q, want %q", p1.Line, "abcdefg")
		}

		ev2 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		var p2 dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev2.Data), &p2); err != nil {
			t.Fatalf("unmarshal event 2: %v", err)
		}
		if p2.Truncated {
			t.Error("expected Truncated=false for exact 10-byte CRLF line")
		}
		if p2.Line != "1234567890" {
			t.Errorf("line = %q, want %q", p2.Line, "1234567890")
		}
		cancel()
	})
}

func TestLogStream_TruncationRotation(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("initial long line one\ninitial long line two\nstale-partial"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	server.sseRotationPollInterval = 40 * time.Millisecond
	ts := newTestHTTPServer(t, server, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=3", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	reader := startSSEReader(resp.Body)
	_ = reader.nextNonHeartbeatEvent(t, 2*time.Second)
	_ = reader.nextNonHeartbeatEvent(t, 2*time.Second)

	// Truncate in-place while an unterminated partial line is buffered, then write a fresh line.
	if err := os.Truncate(logFile, 0); err != nil {
		t.Fatalf("truncate log: %v", err)
	}
	appendToFile(t, logFile, "after-trunc\n")

	partialEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if partialEv.Event != "log" || !strings.Contains(partialEv.Data, `"line":"stale-partial"`) {
		t.Fatalf("event = %q (data=%s), want the buffered partial line before rotated", partialEv.Event, partialEv.Data)
	}

	rotEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if rotEv.Event != "rotated" {
		t.Fatalf("event = %q, want rotated (data=%s)", rotEv.Event, rotEv.Data)
	}
	var rotated dto.LogStreamRotated
	if err := json.Unmarshal([]byte(rotEv.Data), &rotated); err != nil {
		t.Fatalf("unmarshal rotated event: %v", err)
	}
	if rotated.Filename != "syslog" {
		t.Errorf("filename = %q, want syslog", rotated.Filename)
	}
	if rotated.Reason != "truncated" {
		t.Errorf("reason = %q, want truncated", rotated.Reason)
	}
	if rotated.Timestamp.IsZero() {
		t.Error("expected non-zero rotated timestamp")
	}

	logEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if logEv.Event != "log" {
		t.Fatalf("event = %q, want log", logEv.Event)
	}
	var payload dto.LogStreamEvent
	if err := json.Unmarshal([]byte(logEv.Data), &payload); err != nil {
		t.Fatalf("unmarshal log event: %v", err)
	}
	if payload.Line != "after-trunc" {
		t.Errorf("line = %q, want after-trunc", payload.Line)
	}
	cancel()
}

func TestLogStream_RenameRotation(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("before-rotate\n"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	server.sseRotationPollInterval = 40 * time.Millisecond
	ts := newTestHTTPServer(t, server, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=1", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	reader := startSSEReader(resp.Body)
	first := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if first.Event != "log" {
		t.Fatalf("first event = %q, want log", first.Event)
	}

	// Append final line to old file, rename it away, and create a fresh file at the original path.
	appendToFile(t, logFile, "final-old\n")
	if err := os.Rename(logFile, logFile+".1"); err != nil {
		t.Fatalf("rename log: %v", err)
	}
	if err := os.WriteFile(logFile, []byte("after-rotate-1\nafter-rotate-2\n"), 0o600); err != nil {
		t.Fatalf("recreate rotated log: %v", err)
	}

	// Expect final-old drained before rotated notification, then new lines.
	evFinal := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if evFinal.Event != "log" {
		t.Fatalf("event = %q, want log for final-old (data=%s)", evFinal.Event, evFinal.Data)
	}
	var finalPayload dto.LogStreamEvent
	if err := json.Unmarshal([]byte(evFinal.Data), &finalPayload); err != nil {
		t.Fatalf("unmarshal final-old: %v", err)
	}
	if finalPayload.Line != "final-old" {
		t.Errorf("line = %q, want final-old", finalPayload.Line)
	}

	rotEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if rotEv.Event != "rotated" {
		t.Fatalf("event = %q, want rotated (data=%s)", rotEv.Event, rotEv.Data)
	}
	var rotated dto.LogStreamRotated
	if err := json.Unmarshal([]byte(rotEv.Data), &rotated); err != nil {
		t.Fatalf("unmarshal rotated event: %v", err)
	}
	if rotated.Filename != "syslog" {
		t.Errorf("filename = %q, want syslog", rotated.Filename)
	}
	if rotated.Reason != "rotated" {
		t.Errorf("reason = %q, want rotated", rotated.Reason)
	}
	if rotated.Timestamp.IsZero() {
		t.Error("expected non-zero rotated timestamp")
	}

	for _, want := range []string{"after-rotate-1", "after-rotate-2"} {
		ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev.Event != "log" {
			t.Fatalf("event = %q, want log", ev.Event)
		}
		var payload dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			t.Fatalf("unmarshal log event: %v", err)
		}
		if payload.Line != want {
			t.Errorf("line = %q, want %q", payload.Line, want)
		}
	}
	cancel()
}

func TestLogStream_ConcurrencyLimitAndDisconnectRelease(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	server.sseLimiter = newSSEStreamLimiter(2)
	ts := newTestHTTPServer(t, server, 0)

	openStream := func() (*http.Response, context.CancelFunc) {
		ctx, cancel := context.WithCancel(t.Context())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=1", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			cancel()
			t.Fatalf("GET stream: %v", err)
		}
		return resp, cancel
	}

	resp1, cancel1 := openStream()
	defer resp1.Body.Close()
	r1 := startSSEReader(resp1.Body)
	_ = r1.nextEvent(t, 2*time.Second)

	resp2, cancel2 := openStream()
	defer resp2.Body.Close()
	r2 := startSSEReader(resp2.Body)
	_ = r2.nextEvent(t, 2*time.Second)

	if active := server.getSSELimiter().Active(); active != 2 {
		t.Fatalf("active streams = %d, want 2", active)
	}

	// Third concurrent stream must be rejected with 429 JSON before SSE headers.
	resp3, err := ts.Client().Get(ts.URL + "/api/v1/logs/syslog/stream?lines=1")
	if err != nil {
		t.Fatalf("3rd GET stream: %v", err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("3rd stream status = %d, want 429", resp3.StatusCode)
	}
	if ct := resp3.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("429 Content-Type = %q, want application/json", ct)
	}
	var errResp dto.Response
	if err := json.NewDecoder(resp3.Body).Decode(&errResp); err != nil {
		t.Fatalf("decode 429 response: %v", err)
	}
	if errResp.Success {
		t.Error("expected Success=false for 429 response")
	}

	// Disconnect client 1 and verify slot is released promptly so a new stream succeeds.
	cancel1()
	_ = resp1.Body.Close()
	waitForCondition(t, 2*time.Second, "slot release after disconnect", func() bool {
		return server.getSSELimiter().Active() == 1
	})

	resp4, cancel4 := openStream()
	defer resp4.Body.Close()
	if resp4.StatusCode != http.StatusOK {
		t.Fatalf("4th stream status = %d, want 200", resp4.StatusCode)
	}
	r4 := startSSEReader(resp4.Body)
	_ = r4.nextEvent(t, 2*time.Second)

	// Disconnect all remaining clients and assert zero leaked slots.
	cancel2()
	_ = resp2.Body.Close()
	cancel4()
	_ = resp4.Body.Close()
	waitForCondition(t, 2*time.Second, "all SSE slots released", func() bool {
		return server.getSSELimiter().Active() == 0
	})
}

func TestLogStream_DaemonShutdownClosesActiveStreams(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	ts := newTestHTTPServer(t, server, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=1", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	reader := startSSEReader(resp.Body)
	_ = reader.nextEvent(t, 2*time.Second)

	if active := server.getSSELimiter().Active(); active != 1 {
		t.Fatalf("active streams = %d, want 1", active)
	}

	// Simulate daemon shutdown via server.cancelFunc().
	server.cancelFunc()

	// Stream reader must close cleanly without error and release the SSE slot.
	select {
	case _, ok := <-reader.events:
		if ok {
			t.Fatal("expected stream channel to close on daemon shutdown")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE stream to close on daemon shutdown")
	}

	waitForCondition(t, 2*time.Second, "slot release on daemon shutdown", func() bool {
		return server.getSSELimiter().Active() == 0
	})
}

func TestLogStream_BearerAuth(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("authed-line\n"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server := NewServer(&domain.Context{
		Port:     8080,
		APIToken: "test-sse-token",
	})
	ts := newTestHTTPServer(t, server, 0)

	// Missing Authorization header must return 401.
	unauthResp, err := ts.Client().Get(ts.URL + "/api/v1/logs/syslog/stream?lines=1")
	if err != nil {
		t.Fatalf("unauthenticated GET: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", unauthResp.StatusCode)
	}

	// Valid Bearer token succeeds and streams SSE events.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=1", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer test-sse-token")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("authenticated GET: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated status = %d, want 200", resp.StatusCode)
	}
	reader := startSSEReader(resp.Body)
	ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var payload dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
		t.Fatalf("unmarshal log event: %v", err)
	}
	if payload.Line != "authed-line" {
		t.Errorf("line = %q, want authed-line", payload.Line)
	}
	cancel()
}

type recordingDeadlineWriter struct {
	mu        sync.Mutex
	header    http.Header
	status    int
	deadlines []time.Time
	flushes   int
	writeErr  error
	written   strings.Builder
}

func newRecordingDeadlineWriter() *recordingDeadlineWriter {
	return &recordingDeadlineWriter{header: make(http.Header)}
}

func (rw *recordingDeadlineWriter) Header() http.Header { return rw.header }
func (rw *recordingDeadlineWriter) WriteHeader(code int) {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	rw.status = code
}
func (rw *recordingDeadlineWriter) Write(p []byte) (int, error) {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	if rw.writeErr != nil {
		return 0, rw.writeErr
	}
	return rw.written.Write(p)
}
func (rw *recordingDeadlineWriter) Flush() {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	rw.flushes++
}
func (rw *recordingDeadlineWriter) SetWriteDeadline(d time.Time) error {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	rw.deadlines = append(rw.deadlines, d)
	return nil
}

func TestSSEWriter_BoundedPerWriteDeadlineLifecycle(t *testing.T) {
	rw := newRecordingDeadlineWriter()
	sw, err := newSSEWriter(rw, 5*time.Second)
	if err != nil {
		t.Fatalf("newSSEWriter: %v", err)
	}

	// Init must clear deadline, set bounded deadline for initial flush, then clear back to zero.
	if len(rw.deadlines) != 3 {
		t.Fatalf("init deadlines = %v, want 3 entries [zero, future, zero]", rw.deadlines)
	}
	if !rw.deadlines[0].IsZero() || rw.deadlines[1].IsZero() || !rw.deadlines[2].IsZero() {
		t.Fatalf("init deadline pattern = %v, want [zero, non-zero, zero]", rw.deadlines)
	}

	// Sending an event must bound the write+flush and immediately clear back to zero.
	if err := sw.SendLog(dto.LogStreamEvent{Line: "hello"}); err != nil {
		t.Fatalf("SendLog: %v", err)
	}
	if len(rw.deadlines) != 5 {
		t.Fatalf("post-write deadlines = %v, want 5 entries", rw.deadlines)
	}
	if rw.deadlines[3].IsZero() || !rw.deadlines[4].IsZero() {
		t.Fatalf("send deadline pattern = %v, want [..., non-zero, zero]", rw.deadlines[3:])
	}

	// Even when a write fails (e.g. stalled client timeout), the deadline must still be cleared.
	rw.writeErr = errors.New("i/o timeout")
	if err := sw.SendHeartbeat(time.Now().UTC()); err == nil {
		t.Fatal("expected write error to propagate")
	}
	if len(rw.deadlines) != 7 || rw.deadlines[5].IsZero() || !rw.deadlines[6].IsZero() {
		t.Fatalf("error-path deadline pattern = %v, want [..., non-zero, zero]", rw.deadlines[5:])
	}
}

func TestLogStream_EmptyFileAndLiveAppend(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		t.Fatalf("write empty log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	server.sseRotationPollInterval = 40 * time.Millisecond
	ts := newTestHTTPServer(t, server, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	reader := startSSEReader(resp.Body)
	appendToFile(t, logFile, "first-ever-line\n")

	ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if ev.Event != "log" {
		t.Fatalf("event = %q, want log", ev.Event)
	}
	var payload dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
		t.Fatalf("unmarshal log event: %v", err)
	}
	if payload.Line != "first-ever-line" {
		t.Errorf("line = %q, want first-ever-line", payload.Line)
	}
	cancel()
}

func TestLogStream_RotationToNonRegularFileEmitsError(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("initial\n"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	server.sseRotationPollInterval = 40 * time.Millisecond
	ts := newTestHTTPServer(t, server, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=1", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	reader := startSSEReader(resp.Body)
	_ = reader.nextNonHeartbeatEvent(t, 2*time.Second)

	// Replace log file with a directory.
	if err := os.Rename(logFile, logFile+".old"); err != nil {
		t.Fatalf("rename log: %v", err)
	}
	if err := os.Mkdir(logFile, 0o700); err != nil {
		t.Fatalf("mkdir replacement: %v", err)
	}

	errEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if errEv.Event != "error" {
		t.Fatalf("event = %q, want error (data=%s)", errEv.Event, errEv.Data)
	}
	var payload dto.LogStreamError
	if err := json.Unmarshal([]byte(errEv.Data), &payload); err != nil {
		t.Fatalf("unmarshal error event: %v", err)
	}
	if payload.Error == "" || payload.Timestamp.IsZero() {
		t.Errorf("unexpected error payload: %+v", payload)
	}

	waitForCondition(t, 2*time.Second, "slot release after non-regular rotation error", func() bool {
		return server.getSSELimiter().Active() == 0
	})
}

func TestLogStream_RejectsLeafSymlinkAndFIFO(t *testing.T) {
	dir := t.TempDir()

	secretTarget := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(secretTarget, []byte("sensitive-content\n"), 0o600); err != nil {
		t.Fatalf("write secret target: %v", err)
	}
	symlinkLog := filepath.Join(dir, "symlink.log")
	if err := os.Symlink(secretTarget, symlinkLog); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	fifoLog := filepath.Join(dir, "fifo.log")
	if err := syscall.Mkfifo(fifoLog, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	setTestAllowedLogPaths(t, symlinkLog, fifoLog)

	server, _ := setupTestServer()
	ts := newTestHTTPServer(t, server, 0)
	httpClient := &http.Client{Timeout: 2 * time.Second}

	for _, tt := range []struct {
		name string
		path string
	}{
		{name: "leaf symlink rejected with 400", path: "/api/v1/logs/symlink.log/stream"},
		{name: "FIFO rejected with 400 without blocking", path: "/api/v1/logs/fifo.log/stream"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := httpClient.Get(ts.URL + tt.path)
			if err != nil {
				t.Fatalf("GET %s failed: %v", tt.path, err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusBadRequest {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want 400 (body=%s)", resp.StatusCode, string(body))
			}
			if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			var apiResp dto.Response
			if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
				t.Fatalf("decode JSON error response: %v", err)
			}
			if apiResp.Success {
				t.Error("expected Success=false for 400 response")
			}
		})
	}

	if active := server.getSSELimiter().Active(); active != 0 {
		t.Errorf("active SSE slots = %d, want 0", active)
	}
}

func TestLogStream_RotationToLeafSymlinkEmitsError(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("initial\n"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	secretTarget := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(secretTarget, []byte("do-not-leak\n"), 0o600); err != nil {
		t.Fatalf("write secret target: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	server.sseRotationPollInterval = 40 * time.Millisecond
	ts := newTestHTTPServer(t, server, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=1", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	reader := startSSEReader(resp.Body)
	first := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if first.Event != "log" {
		t.Fatalf("first event = %q, want log", first.Event)
	}

	// Replace log file with a leaf symlink pointing to another regular file.
	if err := os.Rename(logFile, logFile+".old"); err != nil {
		t.Fatalf("rename log: %v", err)
	}
	if err := os.Symlink(secretTarget, logFile); err != nil {
		t.Fatalf("create replacement symlink: %v", err)
	}

	errEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if errEv.Event != "error" {
		t.Fatalf("event = %q, want error (data=%s)", errEv.Event, errEv.Data)
	}
	var payload dto.LogStreamError
	if err := json.Unmarshal([]byte(errEv.Data), &payload); err != nil {
		t.Fatalf("unmarshal error event: %v", err)
	}
	if payload.Error == "" || payload.Timestamp.IsZero() {
		t.Errorf("unexpected error payload: %+v", payload)
	}

	// Stream must close promptly without leaking target content or SSE slots.
	select {
	case extra, ok := <-reader.events:
		if ok {
			t.Fatalf("expected stream to close after error event, got extra event %+v", extra)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSE stream to close after symlink rotation error")
	}

	waitForCondition(t, 2*time.Second, "slot release after symlink rotation error", func() bool {
		return server.getSSELimiter().Active() == 0
	})
}

type pipeSSEResponseWriter struct {
	header http.Header
	pw     *io.PipeWriter
	status int
}

func (p *pipeSSEResponseWriter) Header() http.Header         { return p.header }
func (p *pipeSSEResponseWriter) WriteHeader(code int)        { p.status = code }
func (p *pipeSSEResponseWriter) Write(b []byte) (int, error) { return p.pw.Write(b) }
func (p *pipeSSEResponseWriter) Flush()                      {}

func TestLogStream_MidStreamFileIOErrorEmitsError(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("initial\n"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}

	file, info, err := openRegularLogFile(logFile)
	if err != nil {
		t.Fatalf("openRegularLogFile: %v", err)
	}

	pr, pw := io.Pipe()
	defer pr.Close()

	rw := &pipeSSEResponseWriter{header: make(http.Header), pw: pw}
	sse, err := newSSEWriter(rw, time.Second)
	if err != nil {
		_ = file.Close()
		_ = pw.Close()
		t.Fatalf("newSSEWriter: %v", err)
	}

	server, _ := setupTestServer()
	server.sseRotationPollInterval = 20 * time.Millisecond
	server.sseHeartbeatInterval = time.Hour

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	reader := startSSEReader(pr)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer pw.Close()
		server.tailLogFile(ctx, sse, "syslog", logFile, file, info, 0, fileFingerprint{}, newBoundedLineAccumulator(defaultSSEMaxLineBytes), nil)
	}()

	// Consume the initial line to confirm streaming is active.
	ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if ev.Event != "log" {
		t.Fatalf("event = %q, want log", ev.Event)
	}

	// Trigger a mid-stream filesystem I/O failure on the open log descriptor.
	if err := file.Close(); err != nil {
		t.Fatalf("close file to induce I/O error: %v", err)
	}

	errEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if errEv.Event != "error" {
		t.Fatalf("event = %q, want error (data=%s)", errEv.Event, errEv.Data)
	}
	var payload dto.LogStreamError
	if err := json.Unmarshal([]byte(errEv.Data), &payload); err != nil {
		t.Fatalf("unmarshal error event: %v", err)
	}
	if payload.Error != "Error reading log file" {
		t.Errorf("error = %q, want %q", payload.Error, "Error reading log file")
	}
	if payload.Timestamp.IsZero() {
		t.Error("expected non-zero error timestamp")
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for tailLogFile to exit after file I/O error")
	}

	// Verify initial tail also wraps filesystem errors as *logFileIOError.
	closedFile, _, err := openRegularLogFile(logFile)
	if err != nil {
		t.Fatalf("openRegularLogFile: %v", err)
	}
	_ = closedFile.Close()
	_, tailErr := streamInitialLogTail(ctx, closedFile, info.Size(), 10, newBoundedLineAccumulator(defaultSSEMaxLineBytes), sse)
	var ioErr *logFileIOError
	if !errors.As(tailErr, &ioErr) {
		t.Errorf("expected *logFileIOError from streamInitialLogTail on closed file, got %v", tailErr)
	}
}

func TestFindTailStartOffset_TruncatedFile(t *testing.T) {
	t.Run("endOffset exceeds 0-byte truncated file", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, nil, 0o600); err != nil {
			t.Fatalf("write empty log: %v", err)
		}
		f, err := os.Open(logFile)
		if err != nil {
			t.Fatalf("open log: %v", err)
		}
		defer f.Close()

		offset, err := findTailStartOffset(f, 128*1024*1024, 50)
		if err != nil {
			t.Fatalf("findTailStartOffset returned error: %v", err)
		}
		if offset != 0 {
			t.Errorf("offset = %d, want 0", offset)
		}
	})

	t.Run("endOffset exceeds smaller truncated file", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, []byte("short\n"), 0o600); err != nil {
			t.Fatalf("write short log: %v", err)
		}
		f, err := os.Open(logFile)
		if err != nil {
			t.Fatalf("open log: %v", err)
		}
		defer f.Close()

		offset, err := findTailStartOffset(f, 64*1024*1024, 10)
		if err != nil {
			t.Fatalf("findTailStartOffset returned error: %v", err)
		}
		if offset != 0 {
			t.Errorf("offset = %d, want 0", offset)
		}
	})
}

func TestSSEWriter_BufferReuseAndShrink(t *testing.T) {
	rw := newRecordingDeadlineWriter()
	sw, err := newSSEWriter(rw, time.Second)
	if err != nil {
		t.Fatalf("newSSEWriter: %v", err)
	}

	if err := sw.SendLog(dto.LogStreamEvent{Line: "small-line"}); err != nil {
		t.Fatalf("SendLog small: %v", err)
	}
	if sw.buf.Cap() == 0 || sw.buf.Cap() > maxRetainedSSEBufCap {
		t.Fatalf("small event buffer cap = %d, want in (0, %d]", sw.buf.Cap(), maxRetainedSSEBufCap)
	}

	oversized := strings.Repeat("Z", 16*1024)
	if err := sw.SendLog(dto.LogStreamEvent{Line: oversized}); err != nil {
		t.Fatalf("SendLog oversized: %v", err)
	}
	if sw.buf.Cap() != 0 {
		t.Errorf("buffer cap after oversized event = %d, want 0 (shrunk)", sw.buf.Cap())
	}

	if err := sw.SendLog(dto.LogStreamEvent{Line: "after-shrink"}); err != nil {
		t.Fatalf("SendLog after shrink: %v", err)
	}
	if sw.buf.Cap() == 0 || sw.buf.Cap() > maxRetainedSSEBufCap {
		t.Errorf("buffer cap after recovery event = %d, want in (0, %d]", sw.buf.Cap(), maxRetainedSSEBufCap)
	}

	// Verify all three SSE frames parse cleanly.
	reader := startSSEReader(strings.NewReader(rw.written.String()))
	for _, want := range []string{"small-line", oversized, "after-shrink"} {
		ev := reader.nextEvent(t, time.Second)
		if ev.Event != "log" {
			t.Fatalf("event = %q, want log", ev.Event)
		}
		var payload dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			t.Fatalf("unmarshal event: %v", err)
		}
		if payload.Line != want {
			t.Errorf("line mismatch: got len=%d, want len=%d", len(payload.Line), len(want))
		}
	}
}

func TestLogStream_PluginLogNamesMultiSegmentAndEncoded(t *testing.T) {
	pluginsDir := t.TempDir()
	pluginALogs := filepath.Join(pluginsDir, "plugin-a", "logs")
	pluginBLogs := filepath.Join(pluginsDir, "plugin-b", "logs")
	if err := os.MkdirAll(pluginALogs, 0o700); err != nil {
		t.Fatalf("mkdir plugin-a logs: %v", err)
	}
	if err := os.MkdirAll(pluginBLogs, 0o700); err != nil {
		t.Fatalf("mkdir plugin-b logs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginALogs, "app.log"), []byte("from-plugin-a\n"), 0o600); err != nil {
		t.Fatalf("write plugin-a app.log: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginBLogs, "app.log"), []byte("from-plugin-b\n"), 0o600); err != nil {
		t.Fatalf("write plugin-b app.log: %v", err)
	}
	setTestAllowedLogPaths(t)

	server, _ := setupTestServer()
	server.pluginLogsDir = pluginsDir
	ts := newTestHTTPServer(t, server, 0)

	cases := []struct {
		name     string
		path     string
		wantLine string
	}{
		{
			name:     "unencoded plugin-a/app.log",
			path:     "/api/v1/logs/plugin-a/app.log/stream?lines=1",
			wantLine: "from-plugin-a",
		},
		{
			name:     "unencoded plugin-b/app.log",
			path:     "/api/v1/logs/plugin-b/app.log/stream?lines=1",
			wantLine: "from-plugin-b",
		},
		{
			name:     "URL-encoded plugin-b%2Fapp.log",
			path:     "/api/v1/logs/plugin-b%2Fapp.log/stream?lines=1",
			wantLine: "from-plugin-b",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+tc.path, nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("GET %s failed: %v", tc.path, err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("GET %s status = %d, want 200 (body=%s)", tc.path, resp.StatusCode, string(body))
			}

			reader := startSSEReader(resp.Body)
			ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
			if ev.Event != "log" {
				t.Fatalf("event = %q, want log", ev.Event)
			}
			var payload dto.LogStreamEvent
			if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
				t.Fatalf("unmarshal log event: %v", err)
			}
			if payload.Line != tc.wantLine {
				t.Errorf("line = %q, want %q", payload.Line, tc.wantLine)
			}
			cancel()
		})
	}

	// Unknown plugin with matching basename must NOT fall back to plugin-a/app.log.
	resp404, err := ts.Client().Get(ts.URL + "/api/v1/logs/plugin-c/app.log/stream?lines=1")
	if err != nil {
		t.Fatalf("GET unknown plugin: %v", err)
	}
	defer resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		body, _ := io.ReadAll(resp404.Body)
		t.Fatalf("unknown plugin status = %d, want 404 (body=%s)", resp404.StatusCode, string(body))
	}

	// Single-segment basename fallback still works when no "/" is present.
	if resolved, ok := server.resolveAllowedLogFileByName("app.log"); !ok || filepath.Base(resolved) != "app.log" {
		t.Errorf("expected basename fallback for app.log, got ok=%v path=%q", ok, resolved)
	}
}

type onHeaderAppendResponseWriter struct {
	header   http.Header
	pw       *io.PipeWriter
	status   int
	onHeader func()
	once     sync.Once
}

func (w *onHeaderAppendResponseWriter) Header() http.Header { return w.header }
func (w *onHeaderAppendResponseWriter) WriteHeader(code int) {
	w.status = code
	if w.onHeader != nil {
		w.once.Do(w.onHeader)
	}
}
func (w *onHeaderAppendResponseWriter) Write(b []byte) (int, error) { return w.pw.Write(b) }
func (w *onHeaderAppendResponseWriter) Flush()                      {}

func TestLogStream_LinesZeroCapturesImmediateAppendAfterHeaders(t *testing.T) {
	t.Run("HTTP client appends immediately after 200 OK headers with long poll interval", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, []byte("old-1\nold-2\n"), 0o600); err != nil {
			t.Fatalf("write temp log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		server, _ := setupTestServer()
		// Long poll interval proves fsnotify was attached BEFORE 200 OK headers were flushed.
		server.sseRotationPollInterval = 10 * time.Second
		ts := newTestHTTPServer(t, server, 0)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=0", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}

		// Immediately append without waiting; must never be dropped.
		appendToFile(t, logFile, "immediate-1\nimmediate-2\n")

		reader := startSSEReader(resp.Body)
		for _, want := range []string{"immediate-1", "immediate-2"} {
			ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
			if ev.Event != "log" {
				t.Fatalf("event = %q, want log", ev.Event)
			}
			var payload dto.LogStreamEvent
			if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
				t.Fatalf("unmarshal log event: %v", err)
			}
			if payload.Line != want {
				t.Errorf("line = %q, want %q", payload.Line, want)
			}
		}
		cancel()
	})

	t.Run("offset anchored to initialSize before WriteHeader captures writes during header flush", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, []byte("pre-open\n"), 0o600); err != nil {
			t.Fatalf("write temp log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		server, _ := setupTestServer()
		server.sseRotationPollInterval = 10 * time.Second

		pr, pw := io.Pipe()
		defer pr.Close()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		rw := &onHeaderAppendResponseWriter{
			header: make(http.Header),
			pw:     pw,
			onHeader: func() {
				// Simulate a log line written right as 200 OK headers are flushed,
				// before tailLogFile even starts. A later SeekEnd would drop this line.
				appendToFile(t, logFile, "during-header-flush\n")
			},
		}

		req := httptest.NewRequest(http.MethodGet, "/api/v1/logs/syslog/stream?lines=0", nil).WithContext(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer pw.Close()
			server.router.ServeHTTP(rw, req)
		}()

		reader := startSSEReader(pr)
		ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev.Event != "log" {
			t.Fatalf("event = %q, want log", ev.Event)
		}
		var payload dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			t.Fatalf("unmarshal log event: %v", err)
		}
		if payload.Line != "during-header-flush" {
			t.Errorf("line = %q, want during-header-flush", payload.Line)
		}

		cancel()
		<-done
	})
}

func TestLogStream_FastTruncateAndRewriteSameAndLargerSize(t *testing.T) {
	t.Run("truncate and immediate rewrite to exact same size", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		initial := "old-line-01\nold-line-02\n"   // 24 bytes
		rewritten := "new-line-AA\nnew-line-BB\n" // 24 bytes (exact same size)
		if len(initial) != len(rewritten) {
			t.Fatalf("test setup error: len(initial)=%d != len(rewritten)=%d", len(initial), len(rewritten))
		}
		if err := os.WriteFile(logFile, []byte(initial), 0o600); err != nil {
			t.Fatalf("write temp log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		server, _ := setupTestServer()
		server.sseRotationPollInterval = 40 * time.Millisecond
		ts := newTestHTTPServer(t, server, 0)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=2", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)
		_ = reader.nextNonHeartbeatEvent(t, 2*time.Second)
		_ = reader.nextNonHeartbeatEvent(t, 2*time.Second)

		// Truncate and immediately write exact same size on the same inode in one open+write.
		f, err := os.OpenFile(logFile, os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatalf("open O_TRUNC: %v", err)
		}
		if _, err := f.WriteString(rewritten); err != nil {
			_ = f.Close()
			t.Fatalf("rewrite same size: %v", err)
		}
		_ = f.Close()

		rotEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if rotEv.Event != "rotated" {
			t.Fatalf("event = %q, want rotated (data=%s)", rotEv.Event, rotEv.Data)
		}
		var rotated dto.LogStreamRotated
		if err := json.Unmarshal([]byte(rotEv.Data), &rotated); err != nil {
			t.Fatalf("unmarshal rotated: %v", err)
		}
		if rotated.Reason != "truncated" {
			t.Errorf("reason = %q, want truncated", rotated.Reason)
		}

		for _, want := range []string{"new-line-AA", "new-line-BB"} {
			ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
			if ev.Event != "log" {
				t.Fatalf("event = %q, want log", ev.Event)
			}
			var payload dto.LogStreamEvent
			if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
				t.Fatalf("unmarshal log: %v", err)
			}
			if payload.Line != want {
				t.Errorf("line = %q, want %q", payload.Line, want)
			}
		}
		cancel()
	})

	t.Run("truncate and immediate rewrite to larger size", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, []byte("short-old-1\n"), 0o600); err != nil {
			t.Fatalf("write temp log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		server, _ := setupTestServer()
		server.sseRotationPollInterval = 40 * time.Millisecond
		ts := newTestHTTPServer(t, server, 0)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=1", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)
		_ = reader.nextNonHeartbeatEvent(t, 2*time.Second)

		// Truncate and immediately write strictly LARGER content on the same inode.
		f, err := os.OpenFile(logFile, os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatalf("open O_TRUNC: %v", err)
		}
		if _, err := f.WriteString("rewritten-much-longer-line-1\nrewritten-line-2\n"); err != nil {
			_ = f.Close()
			t.Fatalf("rewrite larger size: %v", err)
		}
		_ = f.Close()

		rotEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if rotEv.Event != "rotated" {
			t.Fatalf("event = %q, want rotated (data=%s)", rotEv.Event, rotEv.Data)
		}
		var rotated dto.LogStreamRotated
		if err := json.Unmarshal([]byte(rotEv.Data), &rotated); err != nil {
			t.Fatalf("unmarshal rotated: %v", err)
		}
		if rotated.Reason != "truncated" {
			t.Errorf("reason = %q, want truncated", rotated.Reason)
		}

		for _, want := range []string{"rewritten-much-longer-line-1", "rewritten-line-2"} {
			ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
			if ev.Event != "log" {
				t.Fatalf("event = %q, want log", ev.Event)
			}
			var payload dto.LogStreamEvent
			if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
				t.Fatalf("unmarshal log: %v", err)
			}
			if payload.Line != want {
				t.Errorf("line = %q, want %q", payload.Line, want)
			}
		}
		cancel()
	})

	t.Run("large file >512 bytes with identical prefix and rewritten tail", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		sharedHeader := strings.Repeat("H", 600) + "\n"
		if err := os.WriteFile(logFile, []byte(sharedHeader+"old-tail-1\n"), 0o600); err != nil {
			t.Fatalf("write temp log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		server, _ := setupTestServer()
		server.sseRotationPollInterval = 40 * time.Millisecond
		ts := newTestHTTPServer(t, server, 0)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=1", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)
		first := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if first.Event != "log" {
			t.Fatalf("first event = %q, want log", first.Event)
		}

		// Rewrite with identical first 600 bytes, different tail, larger total size.
		f, err := os.OpenFile(logFile, os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatalf("open O_TRUNC: %v", err)
		}
		if _, err := f.WriteString(sharedHeader + "new-tail-rewritten\n"); err != nil {
			_ = f.Close()
			t.Fatalf("rewrite: %v", err)
		}
		_ = f.Close()

		rotEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if rotEv.Event != "rotated" {
			t.Fatalf("event = %q, want rotated (data=%s)", rotEv.Event, rotEv.Data)
		}
		var rotated dto.LogStreamRotated
		if err := json.Unmarshal([]byte(rotEv.Data), &rotated); err != nil {
			t.Fatalf("unmarshal rotated: %v", err)
		}
		if rotated.Reason != "truncated" {
			t.Errorf("reason = %q, want truncated", rotated.Reason)
		}

		// Expect the full rewritten file from byte 0 (sharedHeader + new-tail-rewritten).
		_ = reader.nextNonHeartbeatEvent(t, 2*time.Second) // sharedHeader line
		tailEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		var payload dto.LogStreamEvent
		if err := json.Unmarshal([]byte(tailEv.Data), &payload); err != nil {
			t.Fatalf("unmarshal tail log: %v", err)
		}
		if payload.Line != "new-tail-rewritten" {
			t.Errorf("line = %q, want new-tail-rewritten", payload.Line)
		}
		cancel()
	})
}

func TestLogStream_UnfinishedLineCarriesIntoLivePhase(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("line1\npart-"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	server.sseRotationPollInterval = 40 * time.Millisecond
	ts := newTestHTTPServer(t, server, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=5", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	reader := startSSEReader(resp.Body)

	ev1 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var p1 dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev1.Data), &p1); err != nil {
		t.Fatalf("unmarshal ev1: %v", err)
	}
	if p1.Line != "line1" {
		t.Fatalf("ev1.Line = %q, want line1", p1.Line)
	}

	// Unterminated "part-" must NOT be emitted early as a separate event.
	select {
	case extra := <-reader.events:
		if extra.Event != "heartbeat" {
			t.Fatalf("unexpected early event before newline: %+v", extra)
		}
	case <-time.After(100 * time.Millisecond):
	}

	appendToFile(t, logFile, "complete\n")

	ev2 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var p2 dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev2.Data), &p2); err != nil {
		t.Fatalf("unmarshal ev2: %v", err)
	}
	if p2.Line != "part-complete" || p2.Truncated {
		t.Errorf("ev2 = %+v, want Line=part-complete Truncated=false", p2)
	}
	cancel()
}

func TestLogStream_OversizedUnfinishedLineCarriesDiscardState(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("line1\n1234567890overflow-part1"), 0o600); err != nil {
		t.Fatalf("write temp log: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	server.sseMaxLineBytes = 10
	server.sseRotationPollInterval = 40 * time.Millisecond
	ts := newTestHTTPServer(t, server, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=5", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()

	reader := startSSEReader(resp.Body)

	ev1 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var p1 dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev1.Data), &p1); err != nil {
		t.Fatalf("unmarshal ev1: %v", err)
	}
	if p1.Line != "line1" || p1.Truncated {
		t.Fatalf("ev1 = %+v, want Line=line1 Truncated=false", p1)
	}

	// Oversized partial line must remain in discard state until '\n' arrives.
	select {
	case extra := <-reader.events:
		if extra.Event != "heartbeat" {
			t.Fatalf("unexpected early event before newline: %+v", extra)
		}
	case <-time.After(100 * time.Millisecond):
	}

	appendToFile(t, logFile, "overflow-part2\nnext-ok\n")

	ev2 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var p2 dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev2.Data), &p2); err != nil {
		t.Fatalf("unmarshal ev2: %v", err)
	}
	if p2.Line != "1234567890" || !p2.Truncated {
		t.Errorf("ev2 = %+v, want Line=1234567890 Truncated=true", p2)
	}

	ev3 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var p3 dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev3.Data), &p3); err != nil {
		t.Fatalf("unmarshal ev3: %v", err)
	}
	if p3.Line != "next-ok" || p3.Truncated {
		t.Errorf("ev3 = %+v, want Line=next-ok Truncated=false", p3)
	}
	cancel()
}

func TestLogStream_WatcherSetupFailureAndDeleteRecreateRotation(t *testing.T) {
	t.Run("watcher creation error falls back to polling and streams appended lines", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, []byte("initial-ignored\n"), 0o600); err != nil {
			t.Fatalf("write temp log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		server, _ := setupTestServer()
		server.sseRotationPollInterval = 20 * time.Millisecond
		server.newLogWatcherFn = func() (*fsnotify.Watcher, error) {
			return nil, errors.New("inotify exhausted")
		}
		ts := newTestHTTPServer(t, server, 0)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=0", nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Errorf("Content-Type = %q, want text/event-stream", ct)
		}

		appendToFile(t, logFile, "polled-after-watcher-err\n")
		reader := startSSEReader(resp.Body)
		ev := reader.nextEvent(t, 2*time.Second)
		if ev.Event != "log" {
			t.Fatalf("event = %q, want log", ev.Event)
		}
		var payload dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev.Data), &payload); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if payload.Line != "polled-after-watcher-err" {
			t.Errorf("line = %q, want polled-after-watcher-err", payload.Line)
		}

		cancel()
		waitForCondition(t, 2*time.Second, "active slots == 0", func() bool {
			return server.getSSELimiter().Active() == 0
		})
	})

	t.Run("watcher Add error falls back to polling and streams initial and appended lines", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, []byte("initial-line\n"), 0o600); err != nil {
			t.Fatalf("write temp log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		server, _ := setupTestServer()
		server.sseRotationPollInterval = 20 * time.Millisecond
		server.newLogWatcherFn = func() (*fsnotify.Watcher, error) {
			w, err := fsnotify.NewWatcher()
			if err != nil {
				return nil, err
			}
			_ = w.Close() // Closed watcher causes watcher.Add() to fail cleanly.
			return w, nil
		}
		ts := newTestHTTPServer(t, server, 0)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=1", nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Errorf("Content-Type = %q, want text/event-stream", ct)
		}

		reader := startSSEReader(resp.Body)
		ev1 := reader.nextEvent(t, 2*time.Second)
		var p1 dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev1.Data), &p1); err != nil {
			t.Fatalf("unmarshal initial payload: %v", err)
		}
		if p1.Line != "initial-line" {
			t.Errorf("initial line = %q, want initial-line", p1.Line)
		}

		appendToFile(t, logFile, "polled-after-add-err\n")
		ev2 := reader.nextEvent(t, 2*time.Second)
		var p2 dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev2.Data), &p2); err != nil {
			t.Fatalf("unmarshal polled payload: %v", err)
		}
		if p2.Line != "polled-after-add-err" {
			t.Errorf("polled line = %q, want polled-after-add-err", p2.Line)
		}

		cancel()
		waitForCondition(t, 2*time.Second, "active slots == 0", func() bool {
			return server.getSSELimiter().Active() == 0
		})
	})

	t.Run("delete then recreate rotation with trailing partial flush", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, []byte("before\n"), 0o600); err != nil {
			t.Fatalf("write temp log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		server, _ := setupTestServer()
		server.sseRotationPollInterval = 30 * time.Millisecond
		ts := newTestHTTPServer(t, server, 0)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/logs/syslog/stream?lines=1", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET stream: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)
		_ = reader.nextNonHeartbeatEvent(t, 2*time.Second)

		// Append unterminated partial line to old file, remove it, let a poll pass while absent, then recreate.
		appendToFile(t, logFile, "final-unterminated")
		if err := os.Remove(logFile); err != nil {
			t.Fatalf("remove log: %v", err)
		}
		time.Sleep(80 * time.Millisecond)

		if err := os.WriteFile(logFile, []byte("recreated-line\n"), 0o600); err != nil {
			t.Fatalf("recreate log: %v", err)
		}

		evPartial := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		var pPartial dto.LogStreamEvent
		if err := json.Unmarshal([]byte(evPartial.Data), &pPartial); err != nil {
			t.Fatalf("unmarshal partial: %v", err)
		}
		if pPartial.Line != "final-unterminated" {
			t.Errorf("partial line = %q, want final-unterminated", pPartial.Line)
		}

		rotEv := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if rotEv.Event != "rotated" {
			t.Fatalf("event = %q, want rotated", rotEv.Event)
		}

		evNew := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		var pNew dto.LogStreamEvent
		if err := json.Unmarshal([]byte(evNew.Data), &pNew); err != nil {
			t.Fatalf("unmarshal recreated: %v", err)
		}
		if pNew.Line != "recreated-line" {
			t.Errorf("recreated line = %q, want recreated-line", pNew.Line)
		}
		cancel()
	})
}

type failingSSEWriter struct {
	header          http.Header
	deadlineFailAt  int
	deadlineCalls   int
	flushErr        error
	writeErr        error
	writeCalls      int
	status          int
	supportsFlusher bool
}

func (w *failingSSEWriter) Header() http.Header  { return w.header }
func (w *failingSSEWriter) WriteHeader(code int) { w.status = code }
func (w *failingSSEWriter) Write(p []byte) (int, error) {
	w.writeCalls++
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	return len(p), nil
}
func (w *failingSSEWriter) SetWriteDeadline(_ time.Time) error {
	w.deadlineCalls++
	if w.deadlineFailAt > 0 && w.deadlineCalls == w.deadlineFailAt {
		return errors.New("deadline error")
	}
	return nil
}
func (w *failingSSEWriter) FlushError() error {
	if !w.supportsFlusher {
		return http.ErrNotSupported
	}
	return w.flushErr
}

type bareResponseWriter struct {
	header http.Header
	buf    strings.Builder
	status int
}

func (b *bareResponseWriter) Header() http.Header         { return b.header }
func (b *bareResponseWriter) WriteHeader(code int)        { b.status = code }
func (b *bareResponseWriter) Write(p []byte) (int, error) { return b.buf.Write(p) }

func TestSSEHelpersAndAccumulatorEdgeCases(t *testing.T) {
	t.Run("logFileIOError Error and Unwrap", func(t *testing.T) {
		base := errors.New("disk read fault")
		ioErr := &logFileIOError{err: base}
		if ioErr.Error() != "disk read fault" {
			t.Errorf("Error() = %q, want disk read fault", ioErr.Error())
		}
		if !errors.Is(ioErr, base) || ioErr.Unwrap() != base {
			t.Errorf("Unwrap() did not return underlying error")
		}
	})

	t.Run("newSSEStreamLimiter non-positive defaults to 16", func(t *testing.T) {
		if got := newSSEStreamLimiter(0).Max(); got != defaultSSEMaxStreams {
			t.Errorf("newSSEStreamLimiter(0).Max() = %d, want %d", got, defaultSSEMaxStreams)
		}
		if got := newSSEStreamLimiter(-3).Max(); got != defaultSSEMaxStreams {
			t.Errorf("newSSEStreamLimiter(-3).Max() = %d, want %d", got, defaultSSEMaxStreams)
		}
	})

	t.Run("newSSEStreamContext handles nil and already-cancelled server context", func(t *testing.T) {
		sNil := &Server{}
		ctx, cancel := sNil.newSSEStreamContext(context.Background())
		if ctx.Err() != nil {
			t.Errorf("expected active context when server cancelCtx is nil")
		}
		cancel()

		canceled, stop := context.WithCancel(context.Background())
		stop()
		sCanceled := &Server{cancelCtx: canceled}
		ctx2, cancel2 := sCanceled.newSSEStreamContext(context.Background())
		defer cancel2()
		if ctx2.Err() == nil {
			t.Errorf("expected cancelled stream context when server cancelCtx is already cancelled")
		}
	})

	t.Run("newSSEWriter and writeFrame error paths and bare non-flusher writer", func(t *testing.T) {
		// Bare ResponseWriter without Flusher or SetWriteDeadline succeeds (ErrNotSupported ignored).
		bare := &bareResponseWriter{header: make(http.Header)}
		swBare, err := newSSEWriter(bare, time.Second)
		if err != nil {
			t.Fatalf("newSSEWriter on bare writer failed: %v", err)
		}
		if err := swBare.SendLog(dto.LogStreamEvent{Line: "ok"}); err != nil {
			t.Fatalf("SendLog on bare writer failed: %v", err)
		}
		// Unmarshalable payload returns marshal error.
		if err := swBare.SendEvent("log", make(chan int)); err == nil {
			t.Error("expected marshal error for channel payload")
		}

		// Clear deadline failure in newSSEWriter.
		fw1 := &failingSSEWriter{header: make(http.Header), deadlineFailAt: 1}
		if _, err := newSSEWriter(fw1, time.Second); err == nil {
			t.Error("expected error when initial SetWriteDeadline(zero) fails")
		}

		// Bounded flush deadline failure in newSSEWriter.
		fw2 := &failingSSEWriter{header: make(http.Header), deadlineFailAt: 2}
		if _, err := newSSEWriter(fw2, time.Second); err == nil {
			t.Error("expected error when flush SetWriteDeadline fails")
		}

		// Initial FlushError failure in newSSEWriter.
		fw3 := &failingSSEWriter{header: make(http.Header), supportsFlusher: true, flushErr: errors.New("flush broken")}
		if _, err := newSSEWriter(fw3, time.Second); err == nil {
			t.Error("expected error when initial Flush fails")
		}

		// writeFrame SetWriteDeadline error.
		fw4 := &failingSSEWriter{header: make(http.Header), deadlineFailAt: 4}
		sw4, err := newSSEWriter(fw4, time.Second)
		if err != nil {
			t.Fatalf("newSSEWriter fw4: %v", err)
		}
		if err := sw4.SendLog(dto.LogStreamEvent{Line: "x"}); err == nil {
			t.Error("expected error when writeFrame SetWriteDeadline fails")
		}

		// writeFrame FlushError failure.
		fw5 := &failingSSEWriter{header: make(http.Header), supportsFlusher: true}
		sw5, err := newSSEWriter(fw5, time.Second)
		if err != nil {
			t.Fatalf("newSSEWriter fw5: %v", err)
		}
		fw5.flushErr = errors.New("post-write flush failed")
		if err := sw5.SendLog(dto.LogStreamEvent{Line: "x"}); err == nil {
			t.Error("expected error when writeFrame Flush fails")
		}
	})

	t.Run("boundedLineAccumulator CRLF splits, discard spans, flush, and UTF-8 trimming", func(t *testing.T) {
		if acc := newBoundedLineAccumulator(0); acc.maxBytes != defaultSSEMaxLineBytes {
			t.Errorf("default maxBytes = %d, want %d", acc.maxBytes, defaultSSEMaxLineBytes)
		}

		// Split CRLF across chunks, lone CR before text, and trailing CR at Flush.
		acc := newBoundedLineAccumulator(16)
		var got []string
		var truncs []bool
		emit := func(line string, truncated bool) error {
			got = append(got, line)
			truncs = append(truncs, truncated)
			return nil
		}

		if err := acc.Feed([]byte("one\r"), emit); err != nil {
			t.Fatalf("Feed 1: %v", err)
		}
		if err := acc.Feed([]byte("\ntwo\r"), emit); err != nil {
			t.Fatalf("Feed 2: %v", err)
		}
		if err := acc.Feed([]byte("three\nend\r"), emit); err != nil {
			t.Fatalf("Feed 3: %v", err)
		}
		if err := acc.Flush(emit); err != nil {
			t.Fatalf("Flush: %v", err)
		}
		wantLines := []string{"one", "two\rthree", "end\r"}
		if len(got) != len(wantLines) {
			t.Fatalf("got %q, want %q", got, wantLines)
		}
		for i := range wantLines {
			if got[i] != wantLines[i] || truncs[i] {
				t.Errorf("line[%d] = (%q, trunc=%v), want (%q, false)", i, got[i], truncs[i], wantLines[i])
			}
		}

		// Exact cap reached in chunk 1, then overflow in chunk 2 (exercises rem <= 0),
		// then discarding chunk without '\n', then Flush with truncated=true.
		acc2 := newBoundedLineAccumulator(5)
		got = nil
		truncs = nil
		_ = acc2.Feed([]byte("12345"), emit)
		_ = acc2.Feed([]byte("more-no-nl"), emit)
		_ = acc2.Feed([]byte("still-discarding"), emit)
		if err := acc2.Flush(emit); err != nil {
			t.Fatalf("Flush truncated: %v", err)
		}
		if len(got) != 1 || got[0] != "12345" || !truncs[0] {
			t.Fatalf("truncated flush = (%q, %v), want ([\"12345\"], [true])", got, truncs)
		}

		// Emit error propagation on both discarding newline and normal newline.
		errBoom := errors.New("emit boom")
		failEmit := func(string, bool) error { return errBoom }
		acc3 := newBoundedLineAccumulator(4)
		_ = acc3.Feed([]byte("123456"), failEmit)
		if err := acc3.Feed([]byte("rest\n"), failEmit); !errors.Is(err, errBoom) {
			t.Errorf("discard emit err = %v, want %v", err, errBoom)
		}
		if err := acc3.Feed([]byte("ok\n"), failEmit); !errors.Is(err, errBoom) {
			t.Errorf("normal emit err = %v, want %v", err, errBoom)
		}

		// UTF-8 trimming across empty, 2-byte, 3-byte, 4-byte splits, and all-continuation bytes.
		if res := trimIncompleteUTF8Tail(nil); len(res) != 0 {
			t.Errorf("empty trim = %v, want empty", res)
		}
		twoByte := []byte("aé") // 'a' + 0xC3 0xA9
		if res := trimIncompleteUTF8Tail(twoByte[:2]); string(res) != "a" {
			t.Errorf("2-byte split = %q, want a", res)
		}
		threeByte := []byte("a€") // 'a' + 0xE2 0x82 0xAC
		if res := trimIncompleteUTF8Tail(threeByte[:3]); string(res) != "a" {
			t.Errorf("3-byte split = %q, want a", res)
		}
		fourByte := []byte("a😀") // 'a' + 4 bytes
		if res := trimIncompleteUTF8Tail(fourByte[:3]); string(res) != "a" {
			t.Errorf("4-byte split = %q, want a", res)
		}
		if res := trimIncompleteUTF8Tail(fourByte); string(res) != "a😀" {
			t.Errorf("complete 4-byte = %q, want a😀", res)
		}
		contOnly := []byte{0x80, 0x80, 0x80, 0x80}
		if res := trimIncompleteUTF8Tail(contOnly); len(res) != 4 {
			t.Errorf("continuation-only bytes trimmed unexpectedly: %v", res)
		}
	})

	t.Run("findTailStartOffset, openRegularLogFile, and fingerprint edge cases", func(t *testing.T) {
		dir := t.TempDir()
		if _, _, err := openRegularLogFile(filepath.Join(dir, "does-not-exist.log")); !os.IsNotExist(err) {
			t.Errorf("expected IsNotExist error, got %v", err)
		}

		singleNL := filepath.Join(dir, "nl.log")
		if err := os.WriteFile(singleNL, []byte("\n"), 0o600); err != nil {
			t.Fatalf("write nl.log: %v", err)
		}
		f, err := os.Open(singleNL)
		if err != nil {
			t.Fatalf("open nl.log: %v", err)
		}
		if off, err := findTailStartOffset(f, 0, 10); err != nil || off != 0 {
			t.Errorf("endOffset=0: got (%d, %v), want (0, nil)", off, err)
		}
		if off, err := findTailStartOffset(f, 1, 10); err != nil || off != 0 {
			t.Errorf("single newline: got (%d, %v), want (0, nil)", off, err)
		}
		// Fingerprint on empty offset and short file.
		fp0, err := captureFileFingerprint(f, 0)
		if err != nil || fp0.offset != 0 {
			t.Errorf("fp0 = (%+v, %v), want zero", fp0, err)
		}
		if ok, err := matchesFileFingerprint(f, fp0); err != nil || !ok {
			t.Errorf("matches fp0 = (%v, %v), want (true, nil)", ok, err)
		}
		fpShort, err := captureFileFingerprint(f, 50) // file is only 1 byte
		if err != nil || fpShort.offset != 50 || len(fpShort.prefix) != 1 {
			t.Errorf("captureFileFingerprint short = (%+v, %v), want offset=50 len(prefix)=1", fpShort, err)
		}
		if ok, err := matchesFileFingerprint(f, fileFingerprint{offset: 50, prefix: make([]byte, 50)}); err != nil || ok {
			t.Errorf("matches oversized prefix = (%v, %v), want (false, nil)", ok, err)
		}
		_ = f.Close()

		if _, err := findTailStartOffset(f, 10, 5); err == nil {
			t.Error("expected error from findTailStartOffset on closed file")
		}
		if _, err := captureFileFingerprint(f, 10); err == nil {
			t.Error("expected error from captureFileFingerprint on closed file")
		}
		if _, err := matchesFileFingerprint(f, fileFingerprint{offset: 10, prefix: []byte("0123456789")}); err == nil {
			t.Error("expected error from matchesFileFingerprint on closed file")
		}

		// streamInitialLogTail cancelled context and zero endOffset.
		f2, _, err := openRegularLogFile(singleNL)
		if err != nil {
			t.Fatalf("reopen nl.log: %v", err)
		}
		defer f2.Close()
		bare := &bareResponseWriter{header: make(http.Header)}
		sw, _ := newSSEWriter(bare, time.Second)
		if off, err := streamInitialLogTail(context.Background(), f2, 0, 5, newBoundedLineAccumulator(64), sw); err != nil || off != 0 {
			t.Errorf("streamInitialLogTail endOffset=0: got (%d, %v), want (0, nil)", off, err)
		}
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := streamInitialLogTail(canceledCtx, f2, 1, 5, newBoundedLineAccumulator(64), sw); !errors.Is(err, context.Canceled) {
			t.Errorf("streamInitialLogTail cancelled ctx: got %v, want context.Canceled", err)
		}
	})

	t.Run("handleLogStream early cancelled context and SSE init failure", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, []byte("hello\n"), 0o600); err != nil {
			t.Fatalf("write log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		server, _ := setupTestServer()
		// Pre-cancelled request context returns immediately without writing SSE headers.
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/logs/syslog/stream?lines=1", nil).WithContext(canceledCtx)
		rr := httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)
		if server.getSSELimiter().Active() != 0 {
			t.Errorf("slot leaked on pre-cancelled request")
		}

		// Failing SSE writer returns cleanly and releases slot.
		fw := &failingSSEWriter{header: make(http.Header), deadlineFailAt: 1}
		req2 := httptest.NewRequest(http.MethodGet, "/api/v1/logs/syslog/stream?lines=1", nil)
		server.router.ServeHTTP(fw, req2)
		if server.getSSELimiter().Active() != 0 {
			t.Errorf("slot leaked on SSE init failure")
		}
	})

	t.Run("tailLogFile handles closed watcher channels and heartbeat write failure", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, []byte("line\n"), 0o600); err != nil {
			t.Fatalf("write log: %v", err)
		}
		file, info, err := openRegularLogFile(logFile)
		if err != nil {
			t.Fatalf("openRegularLogFile: %v", err)
		}
		watcher, err := fsnotify.NewWatcher()
		if err != nil {
			_ = file.Close()
			t.Fatalf("NewWatcher: %v", err)
		}
		// Close watcher immediately so both watcher.Events and watcher.Errors report !ok.
		_ = watcher.Close()

		fw := &failingSSEWriter{header: make(http.Header)}
		sse, err := newSSEWriter(fw, time.Second)
		if err != nil {
			_ = file.Close()
			t.Fatalf("newSSEWriter: %v", err)
		}
		// Make the next write (heartbeat) fail so tailLogFile exits promptly.
		fw.writeErr = errors.New("client disconnected")

		server, _ := setupTestServer()
		server.sseHeartbeatInterval = 20 * time.Millisecond
		server.sseRotationPollInterval = time.Hour

		done := make(chan struct{})
		go func() {
			defer close(done)
			server.tailLogFile(context.Background(), sse, "syslog", logFile, file, info, info.Size(), fileFingerprint{}, nil, watcher)
		}()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("tailLogFile did not exit on heartbeat write failure")
		}
	})
}

func TestLogStream_ErrorAndRotationEdgeBranches(t *testing.T) {
	t.Run("handleLogStream open failures and lines=0/lines>0 pre-read errors", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, []byte("line-1\nline-2\n"), 0o600); err != nil {
			t.Fatalf("write log: %v", err)
		}
		setTestAllowedLogPaths(t, logFile)

		// 1. openLogFile returns os.ErrNotExist -> 404 JSON.
		server1, _ := setupTestServer()
		server1.openLogFileFn = func(string) (*os.File, os.FileInfo, error) {
			return nil, nil, os.ErrNotExist
		}
		ts1 := newTestHTTPServer(t, server1, 0)
		resp1, err := ts1.Client().Get(ts1.URL + "/api/v1/logs/syslog/stream")
		if err != nil {
			t.Fatalf("GET 404: %v", err)
		}
		_ = resp1.Body.Close()
		if resp1.StatusCode != http.StatusNotFound {
			t.Errorf("status = %d, want 404", resp1.StatusCode)
		}

		// 2. openLogFile returns generic error -> 500 JSON.
		server2, _ := setupTestServer()
		server2.openLogFileFn = func(string) (*os.File, os.FileInfo, error) {
			return nil, nil, errors.New("permission denied")
		}
		ts2 := newTestHTTPServer(t, server2, 0)
		resp2, err := ts2.Client().Get(ts2.URL + "/api/v1/logs/syslog/stream")
		if err != nil {
			t.Fatalf("GET 500: %v", err)
		}
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusInternalServerError {
			t.Errorf("status = %d, want 500", resp2.StatusCode)
		}

		// 3. lines=0 with closed file fails prepareLinesZeroStream -> 500 JSON before SSE headers.
		server3, _ := setupTestServer()
		server3.openLogFileFn = func(p string) (*os.File, os.FileInfo, error) {
			f, info, err := openRegularLogFile(p)
			if err != nil {
				return nil, nil, err
			}
			_ = f.Close()
			return f, info, nil
		}
		ts3 := newTestHTTPServer(t, server3, 0)
		resp3, err := ts3.Client().Get(ts3.URL + "/api/v1/logs/syslog/stream?lines=0")
		if err != nil {
			t.Fatalf("GET lines=0 closed: %v", err)
		}
		_ = resp3.Body.Close()
		if resp3.StatusCode != http.StatusInternalServerError {
			t.Errorf("lines=0 closed status = %d, want 500", resp3.StatusCode)
		}

		// 4. lines=5 with closed file emits SSE error event from streamInitialLogTail.
		resp4, err := ts3.Client().Get(ts3.URL + "/api/v1/logs/syslog/stream?lines=5")
		if err != nil {
			t.Fatalf("GET lines=5 closed: %v", err)
		}
		defer resp4.Body.Close()
		if resp4.StatusCode != http.StatusOK {
			t.Fatalf("lines=5 closed status = %d, want 200", resp4.StatusCode)
		}
		reader4 := startSSEReader(resp4.Body)
		ev4 := reader4.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev4.Event != "error" {
			t.Errorf("event = %q, want error", ev4.Event)
		}
	})

	t.Run("matchesFileFingerprint tail mismatch and streamInitialLogTail EOF and write error", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "big.log")
		content := strings.Repeat("A", 600) + "tail-content\n"
		if err := os.WriteFile(logFile, []byte(content), 0o600); err != nil {
			t.Fatalf("write big.log: %v", err)
		}
		f, info, err := openRegularLogFile(logFile)
		if err != nil {
			t.Fatalf("open big.log: %v", err)
		}
		fp, err := captureFileFingerprint(f, info.Size())
		if err != nil {
			_ = f.Close()
			t.Fatalf("captureFileFingerprint: %v", err)
		}
		// Truncate to 520 bytes so prefix [0..512) still matches, but tail [tailStart..offset) fails !ok.
		if err := os.Truncate(logFile, 520); err != nil {
			_ = f.Close()
			t.Fatalf("truncate big.log: %v", err)
		}
		if matched, err := matchesFileFingerprint(f, fp); err != nil || matched {
			t.Errorf("matchesFileFingerprint after tail shrink = (%v, %v), want (false, nil)", matched, err)
		}
		_ = f.Close()

		// streamInitialLogTail hits io.EOF when endOffset exceeds actual file size.
		smallFile := filepath.Join(dir, "small.log")
		if err := os.WriteFile(smallFile, []byte("short\n"), 0o600); err != nil {
			t.Fatalf("write small.log: %v", err)
		}
		sf, _, err := openRegularLogFile(smallFile)
		if err != nil {
			t.Fatalf("open small.log: %v", err)
		}
		defer sf.Close()
		bare := &bareResponseWriter{header: make(http.Header)}
		sw, _ := newSSEWriter(bare, time.Second)
		off, err := streamInitialLogTail(context.Background(), sf, 1024, 5, newBoundedLineAccumulator(64), sw)
		if err != nil || off != 6 {
			t.Errorf("streamInitialLogTail EOF = (%d, %v), want (6, nil)", off, err)
		}

		// streamInitialLogTail propagates SSE write errors during acc.Feed.
		fw := &failingSSEWriter{header: make(http.Header)}
		swFail, _ := newSSEWriter(fw, time.Second)
		fw.writeErr = errors.New("write broken")
		if _, err := streamInitialLogTail(context.Background(), sf, 6, 5, newBoundedLineAccumulator(64), swFail); err == nil {
			t.Error("expected SSE write error from streamInitialLogTail")
		}
	})

	t.Run("tailLogFile Lstat non-NotExist error, rotation open retry/failure, and writer failures", func(t *testing.T) {
		dir := t.TempDir()
		logFile := filepath.Join(dir, "syslog")
		if err := os.WriteFile(logFile, []byte("init\n"), 0o600); err != nil {
			t.Fatalf("write log: %v", err)
		}

		// 1. Lstat non-NotExist error (ENOTDIR via file/child path) emits error event.
		f1, info1, err := openRegularLogFile(logFile)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		pr1, pw1 := io.Pipe()
		defer pr1.Close()
		sse1, _ := newSSEWriter(&pipeSSEResponseWriter{header: make(http.Header), pw: pw1}, time.Second)
		srv1, _ := setupTestServer()
		srv1.sseHeartbeatInterval = time.Hour
		srv1.sseRotationPollInterval = 20 * time.Millisecond
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			defer pw1.Close()
			// Passing filepath.Join(logFile, "child") causes os.Lstat to return ENOTDIR.
			srv1.tailLogFile(context.Background(), sse1, "syslog", filepath.Join(logFile, "child"), f1, info1, 0, fileFingerprint{}, nil, nil)
		}()
		r1 := startSSEReader(pr1)
		ev1 := r1.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev1.Event != "error" {
			t.Errorf("ENOTDIR event = %q, want error", ev1.Event)
		}
		<-done1

		// 2. Rename rotation where openLogFile transiently returns os.ErrNotExist, then succeeds on retry.
		logFile2 := filepath.Join(dir, "retry.log")
		if err := os.WriteFile(logFile2, []byte("v1\n"), 0o600); err != nil {
			t.Fatalf("write retry.log: %v", err)
		}
		f2, info2, err := openRegularLogFile(logFile2)
		if err != nil {
			t.Fatalf("open retry.log: %v", err)
		}
		_, _ = f2.Seek(info2.Size(), io.SeekStart)
		if err := os.Rename(logFile2, logFile2+".old"); err != nil {
			_ = f2.Close()
			t.Fatalf("rename retry.log: %v", err)
		}
		if err := os.WriteFile(logFile2, []byte("v2\n"), 0o600); err != nil {
			_ = f2.Close()
			t.Fatalf("recreate retry.log: %v", err)
		}
		srv2, _ := setupTestServer()
		srv2.sseHeartbeatInterval = time.Hour
		srv2.sseRotationPollInterval = 20 * time.Millisecond
		var openCalls int
		srv2.openLogFileFn = func(p string) (*os.File, os.FileInfo, error) {
			openCalls++
			if openCalls == 1 {
				return nil, nil, os.ErrNotExist
			}
			return openRegularLogFile(p)
		}
		pr2, pw2 := io.Pipe()
		defer pr2.Close()
		sse2, _ := newSSEWriter(&pipeSSEResponseWriter{header: make(http.Header), pw: pw2}, time.Second)
		ctx2, cancel2 := context.WithCancel(context.Background())
		done2 := make(chan struct{})
		go func() {
			defer close(done2)
			defer pw2.Close()
			srv2.tailLogFile(ctx2, sse2, "retry.log", logFile2, f2, info2, info2.Size(), fileFingerprint{}, nil, nil)
		}()
		r2 := startSSEReader(pr2)
		if ev := r2.nextNonHeartbeatEvent(t, 2*time.Second); ev.Event != "rotated" {
			t.Errorf("expected rotated after retry, got %q", ev.Event)
		}
		if ev := r2.nextNonHeartbeatEvent(t, 2*time.Second); ev.Event != "log" {
			t.Errorf("expected v2 log after retry, got %q", ev.Event)
		}
		cancel2()
		<-done2

		// 3. Rename rotation where openLogFile returns a generic error -> emits error event and exits.
		f3, info3, err := openRegularLogFile(logFile2 + ".old")
		if err != nil {
			t.Fatalf("open old: %v", err)
		}
		srv3, _ := setupTestServer()
		srv3.sseHeartbeatInterval = time.Hour
		srv3.sseRotationPollInterval = 20 * time.Millisecond
		srv3.openLogFileFn = func(string) (*os.File, os.FileInfo, error) {
			return nil, nil, errors.New("EACCES")
		}
		pr3, pw3 := io.Pipe()
		defer pr3.Close()
		sse3, _ := newSSEWriter(&pipeSSEResponseWriter{header: make(http.Header), pw: pw3}, time.Second)
		done3 := make(chan struct{})
		go func() {
			defer close(done3)
			defer pw3.Close()
			srv3.tailLogFile(context.Background(), sse3, "retry.log", logFile2, f3, info3, info3.Size(), fileFingerprint{}, nil, nil)
		}()
		r3 := startSSEReader(pr3)
		if ev := r3.nextNonHeartbeatEvent(t, 2*time.Second); ev.Event != "error" {
			t.Errorf("expected error on EACCES rotation open, got %q", ev.Event)
		}
		<-done3

		// 4. Rename rotation where writer fails during acc.Flush, SendRotated, and truncation SendRotated.
		for _, tc := range []struct {
			name        string
			partial     string
			truncate    bool
			failOnWrite int
		}{
			{name: "rename flush write error", partial: "unterminated", failOnWrite: 1},
			{name: "rename SendRotated write error", partial: "", failOnWrite: 1},
			{name: "truncate SendRotated write error", truncate: true, failOnWrite: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".log")
				if err := os.WriteFile(p, []byte("initial-data\n"), 0o600); err != nil {
					t.Fatalf("write: %v", err)
				}
				f, info, err := openRegularLogFile(p)
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				_, _ = f.Seek(info.Size(), io.SeekStart)
				acc := newBoundedLineAccumulator(64)
				if tc.partial != "" {
					_ = acc.Feed([]byte(tc.partial), func(string, bool) error { return nil })
				}
				if tc.truncate {
					_ = os.Truncate(p, 0)
				} else {
					_ = os.Rename(p, p+".1")
					_ = os.WriteFile(p, []byte("new\n"), 0o600)
				}

				fw := &failingSSEWriter{header: make(http.Header)}
				sw, _ := newSSEWriter(fw, time.Second)
				fw.writeErr = errors.New("client closed")
				srv, _ := setupTestServer()
				srv.sseHeartbeatInterval = time.Hour
				srv.sseRotationPollInterval = 20 * time.Millisecond
				srv.tailLogFile(context.Background(), sw, "x.log", p, f, info, info.Size(), fileFingerprint{}, acc, nil)
			})
		}

		// 5. Closed watcher channel loop (!ok on both watcherEvents and watcherErrors) + watcher write error exit.
		watchLog := filepath.Join(dir, "watch.log")
		if err := os.WriteFile(watchLog, []byte("a\n"), 0o600); err != nil {
			t.Fatalf("write watch.log: %v", err)
		}
		fwFile, fwInfo, err := openRegularLogFile(watchLog)
		if err != nil {
			t.Fatalf("open watch.log: %v", err)
		}
		_, _ = fwFile.Seek(fwInfo.Size(), io.SeekStart)
		watcher, err := fsnotify.NewWatcher()
		if err != nil {
			_ = fwFile.Close()
			t.Fatalf("NewWatcher: %v", err)
		}
		_ = watcher.Close()
		ctxW, cancelW := context.WithCancel(context.Background())
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancelW()
		}()
		srvW, _ := setupTestServer()
		srvW.sseHeartbeatInterval = time.Hour
		srvW.sseRotationPollInterval = time.Hour
		swW, _ := newSSEWriter(&bareResponseWriter{header: make(http.Header)}, time.Second)
		srvW.tailLogFile(ctxW, swW, "watch.log", watchLog, fwFile, fwInfo, fwInfo.Size(), fileFingerprint{}, nil, watcher)

		// 6. Active fsnotify event triggers write error and exits via watcherEvents branch.
		fwFile2, fwInfo2, err := openRegularLogFile(watchLog)
		if err != nil {
			t.Fatalf("open watch.log 2: %v", err)
		}
		_, _ = fwFile2.Seek(fwInfo2.Size(), io.SeekStart)
		watcher2, err := fsnotify.NewWatcher()
		if err != nil {
			_ = fwFile2.Close()
			t.Fatalf("NewWatcher 2: %v", err)
		}
		defer watcher2.Close()
		if err := watcher2.Add(dir); err != nil {
			_ = fwFile2.Close()
			t.Fatalf("watcher2.Add: %v", err)
		}
		fwFail := &failingSSEWriter{header: make(http.Header)}
		swW2, _ := newSSEWriter(fwFail, time.Second)
		fwFail.writeErr = errors.New("broken pipe")
		doneW2 := make(chan struct{})
		go func() {
			defer close(doneW2)
			srvW.tailLogFile(context.Background(), swW2, "watch.log", watchLog, fwFile2, fwInfo2, fwInfo2.Size(), fileFingerprint{}, nil, watcher2)
		}()
		time.Sleep(20 * time.Millisecond)
		appendToFile(t, watchLog, "triggers-fsnotify-write-err\n")
		select {
		case <-doneW2:
		case <-time.After(2 * time.Second):
			t.Fatal("tailLogFile did not exit on fsnotify write error")
		}
	})
}
