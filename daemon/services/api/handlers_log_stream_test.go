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
	if err := os.WriteFile(logFile, []byte("initial long line one\ninitial long line two\n"), 0o600); err != nil {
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

	// Write an unterminated partial line, then truncate in-place and write a fresh line.
	appendToFile(t, logFile, "stale-partial")
	time.Sleep(60 * time.Millisecond)

	if err := os.Truncate(logFile, 0); err != nil {
		t.Fatalf("truncate log: %v", err)
	}
	appendToFile(t, logFile, "after-trunc\n")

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
		server.tailLogFile(ctx, sse, "syslog", logFile, file, info, 0, defaultSSEMaxLineBytes)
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
	_, tailErr := streamInitialLogTail(ctx, closedFile, info.Size(), 10, defaultSSEMaxLineBytes, sse)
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
