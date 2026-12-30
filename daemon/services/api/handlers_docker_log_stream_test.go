package api

import (
	"bytes"
	"context"
	"encoding/binary"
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
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/moby/moby/api/types/container"

	"github.com/tinkerologie/unraid-management-agent/daemon/docs"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

func encodeDockerFrame(streamType byte, payload []byte) []byte {
	hdr := make([]byte, 8)
	hdr[0] = streamType
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload)))
	out := make([]byte, 0, 8+len(payload))
	out = append(out, hdr...)
	out = append(out, payload...)
	return out
}

type trackingReadCloser struct {
	io.ReadCloser
	closed atomic.Bool
}

func (t *trackingReadCloser) Close() error {
	t.closed.Store(true)
	return t.ReadCloser.Close()
}

func TestDockerLogStream_ValidationAndPreSSEErrors(t *testing.T) {
	server, _ := setupTestServer()
	called := 0
	server.dockerLogStreamFn = func(_ context.Context, containerRef string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
		called++
		if containerRef == "missing-container" {
			return nil, fmt.Errorf("%w: %s", controllers.ErrContainerNotFound, containerRef)
		}
		if containerRef == "broken-daemon" {
			return nil, errors.New("docker socket unavailable")
		}
		return &controllers.ContainerLogStream{
			ContainerID:   "abcdef012345",
			ContainerName: containerRef,
			Reader:        io.NopCloser(bytes.NewReader(nil)),
		}, nil
	}
	ts := newTestHTTPServer(t, server, 0)

	tests := []struct {
		name       string
		path       string
		wantStatus int
		wantCalled bool
	}{
		{
			name:       "invalid container ref with dot-dot",
			path:       "/api/v1/docker/bad..name/logs/stream",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid container ref leading hyphen",
			path:       "/api/v1/docker/-bad/logs/stream",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "negative lines rejected",
			path:       "/api/v1/docker/plex/logs/stream?lines=-1",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "lines above 500 rejected",
			path:       "/api/v1/docker/plex/logs/stream?lines=501",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "non-integer lines rejected",
			path:       "/api/v1/docker/plex/logs/stream?lines=abc",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "plus-prefixed lines rejected",
			path:       "/api/v1/docker/plex/logs/stream?lines=%2B5",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid timestamps value rejected",
			path:       "/api/v1/docker/plex/logs/stream?timestamps=1",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "whitespace padded timestamps rejected",
			path:       "/api/v1/docker/plex/logs/stream?timestamps=%20true%20",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "duplicate timestamps rejected",
			path:       "/api/v1/docker/plex/logs/stream?timestamps=true&timestamps=false",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid since value rejected",
			path:       "/api/v1/docker/plex/logs/stream?since=not-a-timestamp",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "negative unix since rejected",
			path:       "/api/v1/docker/plex/logs/stream?since=-10",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "plus-prefixed unix since rejected",
			path:       "/api/v1/docker/plex/logs/stream?since=%2B10",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "whitespace padded since rejected",
			path:       "/api/v1/docker/plex/logs/stream?since=%201700000000%20",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "duplicate since rejected",
			path:       "/api/v1/docker/plex/logs/stream?since=0&since=10",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "unknown container returns 404 JSON before SSE headers",
			path:       "/api/v1/docker/missing-container/logs/stream",
			wantStatus: http.StatusNotFound,
			wantCalled: true,
		},
		{
			name:       "docker failure returns 500 JSON before SSE headers",
			path:       "/api/v1/docker/broken-daemon/logs/stream",
			wantStatus: http.StatusInternalServerError,
			wantCalled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calledBefore := called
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
				t.Fatalf("decode error JSON: %v", err)
			}
			if apiResp.Success || apiResp.Message == "" {
				t.Errorf("unexpected error response: %+v", apiResp)
			}
			if tt.wantCalled && called != calledBefore+1 {
				t.Errorf("expected dockerLogStreamFn to be called once, delta=%d", called-calledBefore)
			}
			if !tt.wantCalled && called != calledBefore {
				t.Errorf("expected dockerLogStreamFn NOT to be called, delta=%d", called-calledBefore)
			}
		})
	}

	if active := server.getSSELimiter().Active(); active != 0 {
		t.Fatalf("expected 0 active SSE slots after error responses, got %d", active)
	}
}

func TestDockerLogStream_MultiplexedStdoutStderrAndEOF(t *testing.T) {
	server, _ := setupTestServer()
	var gotRef string
	var gotOpts controllers.ContainerLogStreamOptions

	var wire bytes.Buffer
	wire.Write(encodeDockerFrame(1, []byte("out-part-1 ")))
	wire.Write(encodeDockerFrame(2, []byte("err-line-1\n")))
	wire.Write(encodeDockerFrame(0, []byte("stdin-ignored\n")))
	wire.Write(encodeDockerFrame(1, []byte("out-part-2\r\n")))
	wire.Write(encodeDockerFrame(2, []byte("err-trailing-no-nl")))
	wire.Write(encodeDockerFrame(1, []byte("out-trailing-no-nl")))

	server.dockerLogStreamFn = func(_ context.Context, containerRef string, opts controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
		gotRef = containerRef
		gotOpts = opts
		return &controllers.ContainerLogStream{
			ContainerID:   "abcdef012345",
			ContainerName: containerRef,
			TTY:           false,
			Reader:        io.NopCloser(bytes.NewReader(wire.Bytes())),
		}, nil
	}
	ts := newTestHTTPServer(t, server, 0)

	resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream?since=1700000000&timestamps=false")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, string(body))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", cc)
	}
	if conn := resp.Header.Get("Connection"); conn != "keep-alive" {
		t.Errorf("Connection = %q, want keep-alive", conn)
	}
	if xab := resp.Header.Get("X-Accel-Buffering"); xab != "no" {
		t.Errorf("X-Accel-Buffering = %q, want no", xab)
	}

	if gotRef != "plex" || gotOpts.Tail != 50 || gotOpts.Since != "1700000000" || gotOpts.Timestamps {
		t.Fatalf("unexpected forwarded args: ref=%q opts=%+v", gotRef, gotOpts)
	}

	reader := startSSEReader(resp.Body)

	var logs []dto.LogStreamEvent
	var eofEv *dto.LogStreamEOF
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ev := reader.nextNonHeartbeatEvent(t, time.Until(deadline))
		if ev.Event == "log" {
			var le dto.LogStreamEvent
			if err := json.Unmarshal([]byte(ev.Data), &le); err != nil {
				t.Fatalf("unmarshal log event: %v (data=%s)", err, ev.Data)
			}
			logs = append(logs, le)
			continue
		}
		if ev.Event == "eof" {
			var ee dto.LogStreamEOF
			if err := json.Unmarshal([]byte(ev.Data), &ee); err != nil {
				t.Fatalf("unmarshal eof event: %v", err)
			}
			eofEv = &ee
			break
		}
		t.Fatalf("unexpected event %q: %s", ev.Event, ev.Data)
	}

	wantLogs := []dto.LogStreamEvent{
		{Stream: "stderr", Line: "err-line-1"},
		{Stream: "stdout", Line: "out-part-1 out-part-2"},
		{Stream: "stdout", Line: "out-trailing-no-nl"},
		{Stream: "stderr", Line: "err-trailing-no-nl"},
	}
	if len(logs) != len(wantLogs) {
		t.Fatalf("got %d log events (%+v), want %d (%+v)", len(logs), logs, len(wantLogs), wantLogs)
	}
	for i := range wantLogs {
		if logs[i] != wantLogs[i] {
			t.Errorf("log[%d] = %+v, want %+v", i, logs[i], wantLogs[i])
		}
	}
	if eofEv == nil || eofEv.Reason != "stream_ended" || eofEv.Timestamp.IsZero() {
		t.Fatalf("unexpected eof event: %+v", eofEv)
	}

	waitForCondition(t, 2*time.Second, "SSE slot release", func() bool {
		return server.getSSELimiter().Active() == 0
	})
}

func TestDockerLogStream_TTYAndTimestamps(t *testing.T) {
	server, _ := setupTestServer()
	var gotOpts controllers.ContainerLogStreamOptions

	ttyRaw := "2026-05-01T10:00:01.123456789Z first tty line\r\n" +
		"2026-05-01T10:00:02Z\n" +
		"continuation without ts\n" +
		"2026-05-01T10:00:03.500Z trailing-partial"

	server.dockerLogStreamFn = func(_ context.Context, containerRef string, opts controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
		gotOpts = opts
		return &controllers.ContainerLogStream{
			ContainerID:   "1234567890ab", // pragma: allowlist secret
			ContainerName: containerRef,
			TTY:           true,
			Reader:        io.NopCloser(strings.NewReader(ttyRaw)),
		}, nil
	}
	ts := newTestHTTPServer(t, server, 0)

	resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/tty-app/logs/stream?lines=0&since=2026-05-01T10:00:00Z&timestamps=true")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotOpts.Tail != 0 || gotOpts.Since != "2026-05-01T10:00:00Z" || !gotOpts.Timestamps {
		t.Fatalf("unexpected opts: %+v", gotOpts)
	}

	reader := startSSEReader(resp.Body)
	var logs []dto.LogStreamEvent
	for {
		ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev.Event == "eof" {
			break
		}
		if ev.Event != "log" {
			t.Fatalf("unexpected event %q: %s", ev.Event, ev.Data)
		}
		var le dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev.Data), &le); err != nil {
			t.Fatalf("unmarshal log: %v", err)
		}
		logs = append(logs, le)
	}

	want := []dto.LogStreamEvent{
		{Stream: "tty", Timestamp: "2026-05-01T10:00:01.123456789Z", Line: "first tty line"},
		{Stream: "tty", Timestamp: "2026-05-01T10:00:02Z", Line: ""},
		{Stream: "tty", Timestamp: "", Line: "continuation without ts"},
		{Stream: "tty", Timestamp: "2026-05-01T10:00:03.500Z", Line: "trailing-partial"},
	}
	if len(logs) != len(want) {
		t.Fatalf("got %d logs (%+v), want %d (%+v)", len(logs), logs, len(want), want)
	}
	for i := range want {
		if logs[i] != want[i] {
			t.Errorf("log[%d] = %+v, want %+v", i, logs[i], want[i])
		}
	}
}

func TestDockerLogStream_OversizedLineTruncationUTF8Safe(t *testing.T) {
	server, _ := setupTestServer()
	const maxBytes = 64
	server.sseMaxLineBytes = maxBytes

	// 4-byte UTF-8 rune repeated past the 64-byte boundary so byte-slicing would split a rune.
	tsPrefix := "2026-05-01T10:00:01.000000000Z " // 31 bytes
	oversizedStdout := tsPrefix + strings.Repeat("🔥", 30) + "\n"
	normalStderr := "2026-05-01T10:00:02.000000000Z ok\n"

	var wire bytes.Buffer
	wire.Write(encodeDockerFrame(1, []byte(oversizedStdout)))
	wire.Write(encodeDockerFrame(2, []byte(normalStderr)))

	server.dockerLogStreamFn = func(_ context.Context, containerRef string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
		return &controllers.ContainerLogStream{
			ContainerID:   "abcdef012345",
			ContainerName: containerRef,
			Reader:        io.NopCloser(bytes.NewReader(wire.Bytes())),
		}, nil
	}
	ts := newTestHTTPServer(t, server, 0)

	resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream?timestamps=true")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	reader := startSSEReader(resp.Body)

	ev1 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var le1 dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev1.Data), &le1); err != nil {
		t.Fatalf("unmarshal ev1: %v", err)
	}
	if le1.Stream != "stdout" || !le1.Truncated {
		t.Fatalf("expected truncated stdout event, got %+v", le1)
	}
	if le1.Timestamp != "2026-05-01T10:00:01.000000000Z" {
		t.Errorf("Timestamp = %q, want 2026-05-01T10:00:01.000000000Z", le1.Timestamp)
	}
	if !utf8.ValidString(le1.Line) {
		t.Errorf("truncated line is not valid UTF-8: %q", le1.Line)
	}
	if len(le1.Timestamp)+1+len(le1.Line) > maxBytes {
		t.Errorf("truncated raw length exceeded %d: ts=%d line=%d", maxBytes, len(le1.Timestamp), len(le1.Line))
	}

	ev2 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var le2 dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev2.Data), &le2); err != nil {
		t.Fatalf("unmarshal ev2: %v", err)
	}
	if le2.Stream != "stderr" || le2.Truncated || le2.Line != "ok" || le2.Timestamp != "2026-05-01T10:00:02.000000000Z" {
		t.Errorf("unexpected second event: %+v", le2)
	}

	ev3 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if ev3.Event != "eof" {
		t.Errorf("expected eof, got %q", ev3.Event)
	}
}

func TestDockerLogStream_SystemErrCorruptAndUntrustedFrameSize(t *testing.T) {
	t.Run("Systemerr stream type 3 emits event error", func(t *testing.T) {
		server, _ := setupTestServer()
		var wire bytes.Buffer
		wire.Write(encodeDockerFrame(1, []byte("before error\n")))
		wire.Write(encodeDockerFrame(3, []byte("daemon log driver failed\n")))

		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			return &controllers.ContainerLogStream{
				Reader: io.NopCloser(bytes.NewReader(wire.Bytes())),
			}, nil
		}
		ts := newTestHTTPServer(t, server, 0)

		resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream")
		if err != nil {
			t.Fatalf("GET failed: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)
		ev1 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev1.Event != "log" {
			t.Fatalf("expected log first, got %q", ev1.Event)
		}
		ev2 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev2.Event != "error" {
			t.Fatalf("expected error event, got %q (%s)", ev2.Event, ev2.Data)
		}
		var errEv dto.LogStreamError
		if err := json.Unmarshal([]byte(ev2.Data), &errEv); err != nil {
			t.Fatalf("unmarshal error event: %v", err)
		}
		if errEv.Error != "daemon log driver failed" {
			t.Errorf("error message = %q, want %q", errEv.Error, "daemon log driver failed")
		}
	})

	t.Run("corrupt frame header emits event error", func(t *testing.T) {
		server, _ := setupTestServer()
		bad := []byte{9, 0, 0, 0, 0, 0, 0, 5, 'h', 'e', 'l', 'l', 'o'}
		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			return &controllers.ContainerLogStream{
				Reader: io.NopCloser(bytes.NewReader(bad)),
			}, nil
		}
		ts := newTestHTTPServer(t, server, 0)

		resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream")
		if err != nil {
			t.Fatalf("GET failed: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)
		ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev.Event != "error" {
			t.Fatalf("expected error event on corrupt header, got %q (%s)", ev.Event, ev.Data)
		}
	})

	t.Run("untrusted huge frameSize does not allocate full size and emits error on EOF", func(t *testing.T) {
		server, _ := setupTestServer()
		// Claim 4 GiB payload (0xFFFFFFFF) with only a few bytes actually present.
		hdr := []byte{1, 0, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF}
		wire := append(hdr, []byte("partial line before EOF\n")...)
		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			return &controllers.ContainerLogStream{
				Reader: io.NopCloser(bytes.NewReader(wire)),
			}, nil
		}
		ts := newTestHTTPServer(t, server, 0)

		resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream")
		if err != nil {
			t.Fatalf("GET failed: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)
		ev1 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev1.Event != "log" {
			t.Fatalf("expected incremental log line before EOF, got %q", ev1.Event)
		}
		ev2 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev2.Event != "error" {
			t.Fatalf("expected error on truncated 4GiB frame, got %q (%s)", ev2.Event, ev2.Data)
		}
		waitForCondition(t, 2*time.Second, "SSE slot release", func() bool {
			return server.getSSELimiter().Active() == 0
		})
	})

	t.Run("zero-length frame handled cleanly", func(t *testing.T) {
		server, _ := setupTestServer()
		var wire bytes.Buffer
		wire.Write(encodeDockerFrame(1, nil))
		wire.Write(encodeDockerFrame(1, []byte("after empty frame\n")))
		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			return &controllers.ContainerLogStream{
				Reader: io.NopCloser(bytes.NewReader(wire.Bytes())),
			}, nil
		}
		ts := newTestHTTPServer(t, server, 0)

		resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream")
		if err != nil {
			t.Fatalf("GET failed: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)
		ev1 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		var le dto.LogStreamEvent
		if err := json.Unmarshal([]byte(ev1.Data), &le); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if le.Line != "after empty frame" {
			t.Errorf("Line = %q, want %q", le.Line, "after empty frame")
		}
		if ev2 := reader.nextNonHeartbeatEvent(t, 2*time.Second); ev2.Event != "eof" {
			t.Errorf("expected eof, got %q", ev2.Event)
		}
	})
}

func TestDockerLogStream_LiveFollowHeartbeatsAndWriteTimeoutSurvival(t *testing.T) {
	server, _ := setupTestServer()
	server.sseHeartbeatInterval = 35 * time.Millisecond

	pr, pw := io.Pipe()
	server.dockerLogStreamFn = func(_ context.Context, containerRef string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
		return &controllers.ContainerLogStream{
			ContainerID:   "abcdef012345",
			ContainerName: containerRef,
			Reader:        pr,
		}, nil
	}

	// Short WriteTimeout (80ms) proves ResponseController clears write deadline for idle SSE streams.
	ts := newTestHTTPServer(t, server, 80*time.Millisecond)

	resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream?lines=0")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer resp.Body.Close()

	reader := startSSEReader(resp.Body)

	// Wait past the 80ms WriteTimeout and verify at least 3 heartbeats arrive while container is quiet.
	heartbeats := 0
	deadline := time.Now().Add(2 * time.Second)
	for heartbeats < 3 && time.Now().Before(deadline) {
		ev := reader.nextEvent(t, time.Until(deadline))
		if ev.Event == "heartbeat" {
			var hb dto.LogStreamHeartbeat
			if err := json.Unmarshal([]byte(ev.Data), &hb); err != nil || hb.Timestamp.IsZero() {
				t.Fatalf("invalid heartbeat payload: %s (err=%v)", ev.Data, err)
			}
			heartbeats++
		}
	}
	if heartbeats < 3 {
		t.Fatalf("expected >= 3 heartbeats past WriteTimeout, got %d", heartbeats)
	}

	// Now write live log frames and close pipe to verify live follow + EOF.
	if _, err := pw.Write(encodeDockerFrame(1, []byte("live-stdout\n"))); err != nil {
		t.Fatalf("pipe write stdout: %v", err)
	}
	if _, err := pw.Write(encodeDockerFrame(2, []byte("live-stderr\n"))); err != nil {
		t.Fatalf("pipe write stderr: %v", err)
	}
	_ = pw.Close()

	evOut := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var leOut dto.LogStreamEvent
	if err := json.Unmarshal([]byte(evOut.Data), &leOut); err != nil {
		t.Fatalf("unmarshal live stdout: %v", err)
	}
	if leOut.Stream != "stdout" || leOut.Line != "live-stdout" {
		t.Errorf("got %+v, want stdout/live-stdout", leOut)
	}

	evErr := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var leErr dto.LogStreamEvent
	if err := json.Unmarshal([]byte(evErr.Data), &leErr); err != nil {
		t.Fatalf("unmarshal live stderr: %v", err)
	}
	if leErr.Stream != "stderr" || leErr.Line != "live-stderr" {
		t.Errorf("got %+v, want stderr/live-stderr", leErr)
	}

	evEOF := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if evEOF.Event != "eof" {
		t.Fatalf("expected eof, got %q", evEOF.Event)
	}

	waitForCondition(t, 2*time.Second, "SSE slot release", func() bool {
		return server.getSSELimiter().Active() == 0
	})
}

func TestDockerLogStream_ClientDisconnectAndDaemonShutdownRelease(t *testing.T) {
	t.Run("client disconnect closes Docker reader and releases slot", func(t *testing.T) {
		server, _ := setupTestServer()
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()
		tracked := &trackingReadCloser{ReadCloser: pr}

		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			return &controllers.ContainerLogStream{Reader: tracked}, nil
		}
		ts := newTestHTTPServer(t, server, 0)

		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/docker/plex/logs/stream", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET failed: %v", err)
		}

		waitForCondition(t, 2*time.Second, "slot acquired", func() bool {
			return server.getSSELimiter().Active() == 1
		})

		cancel()
		_ = resp.Body.Close()

		waitForCondition(t, 2*time.Second, "Docker reader closed and slot released", func() bool {
			return tracked.closed.Load() && server.getSSELimiter().Active() == 0
		})
	})

	t.Run("daemon shutdown closes active Docker stream and releases slot", func(t *testing.T) {
		server, _ := setupTestServer()
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()
		tracked := &trackingReadCloser{ReadCloser: pr}

		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			return &controllers.ContainerLogStream{Reader: tracked}, nil
		}
		ts := newTestHTTPServer(t, server, 0)

		resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream")
		if err != nil {
			t.Fatalf("GET failed: %v", err)
		}
		defer resp.Body.Close()

		waitForCondition(t, 2*time.Second, "slot acquired", func() bool {
			return server.getSSELimiter().Active() == 1
		})

		server.cancelFunc()

		// Stream body should hit EOF promptly once server shuts down.
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, resp.Body)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Docker SSE response body did not close after daemon shutdown")
		}

		waitForCondition(t, 2*time.Second, "Docker reader closed and slot released", func() bool {
			return tracked.closed.Load() && server.getSSELimiter().Active() == 0
		})
	})
}

func TestDockerLogStream_SharedLimiterAcrossSystemAndDockerEndpoints(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "syslog")
	if err := os.WriteFile(logFile, []byte("initial\n"), 0o600); err != nil {
		t.Fatalf("write syslog: %v", err)
	}
	setTestAllowedLogPaths(t, logFile)

	server, _ := setupTestServer()
	// Verify default shared pool is 16 across both endpoints.
	if got := server.getSSELimiter().Max(); got != 16 {
		t.Fatalf("default SSE max streams = %d, want 16", got)
	}

	var pipeMu sync.Mutex
	var pipeWriters []*io.PipeWriter
	server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
		pr, pw := io.Pipe()
		pipeMu.Lock()
		pipeWriters = append(pipeWriters, pw)
		pipeMu.Unlock()
		return &controllers.ContainerLogStream{Reader: pr}, nil
	}
	t.Cleanup(func() {
		pipeMu.Lock()
		defer pipeMu.Unlock()
		for _, pw := range pipeWriters {
			_ = pw.Close()
		}
	})

	ts := newTestHTTPServer(t, server, 0)
	// Use a client with ample max idle/per-host connections for 16+ concurrent streams.
	httpClient := &http.Client{
		Transport: &http.Transport{
			MaxIdleConnsPerHost: 32,
			MaxConnsPerHost:     32,
		},
	}
	t.Cleanup(httpClient.CloseIdleConnections)

	type openStream struct {
		cancel context.CancelFunc
		resp   *http.Response
	}
	var open []openStream
	defer func() {
		for _, s := range open {
			s.cancel()
			_ = s.resp.Body.Close()
		}
	}()

	openURL := func(path string) openStream {
		ctx, cancel := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatalf("new request %s: %v", path, err)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			cancel()
			t.Fatalf("GET %s failed: %v", path, err)
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			cancel()
			t.Fatalf("GET %s status = %d, want 200 (body=%s)", path, resp.StatusCode, string(body))
		}
		return openStream{cancel: cancel, resp: resp}
	}

	// Open 8 system log streams + 8 Docker log streams = 16 total.
	for range 8 {
		open = append(open, openURL("/api/v1/logs/syslog/stream?lines=0"))
		open = append(open, openURL("/api/v1/docker/plex/logs/stream?lines=0"))
	}

	waitForCondition(t, 2*time.Second, "16 shared active SSE streams", func() bool {
		return server.getSSELimiter().Active() == 16
	})

	// 17th stream on EITHER endpoint must fail with 429 Too Many Requests JSON.
	for _, path := range []string{
		"/api/v1/docker/plex/logs/stream?lines=0",
		"/api/v1/logs/syslog/stream?lines=0",
	} {
		resp429, err := httpClient.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET 17th %s failed: %v", path, err)
		}
		if resp429.StatusCode != http.StatusTooManyRequests {
			body, _ := io.ReadAll(resp429.Body)
			_ = resp429.Body.Close()
			t.Fatalf("17th %s status = %d, want 429 (body=%s)", path, resp429.StatusCode, string(body))
		}
		if ct := resp429.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("17th %s Content-Type = %q, want application/json", path, ct)
		}
		var apiResp dto.Response
		if err := json.NewDecoder(resp429.Body).Decode(&apiResp); err != nil {
			_ = resp429.Body.Close()
			t.Fatalf("decode 429 JSON: %v", err)
		}
		_ = resp429.Body.Close()
		if apiResp.Success {
			t.Errorf("expected Success=false on 429 response for %s", path)
		}
	}

	// Closing 1 system log stream must allow a new Docker log stream to take the freed slot.
	open[0].cancel()
	_ = open[0].resp.Body.Close()
	open = open[1:]

	waitForCondition(t, 2*time.Second, "slot count drops to 15", func() bool {
		return server.getSSELimiter().Active() == 15
	})

	open = append(open, openURL("/api/v1/docker/plex/logs/stream?lines=0"))
	waitForCondition(t, 2*time.Second, "slot count returns to 16", func() bool {
		return server.getSSELimiter().Active() == 16
	})

	// Close all streams and confirm clean release to 0.
	for _, s := range open {
		s.cancel()
		_ = s.resp.Body.Close()
	}
	open = nil

	waitForCondition(t, 2*time.Second, "all 16 slots released", func() bool {
		return server.getSSELimiter().Active() == 0
	})
}

func TestDockerLogStream_EndToEndMockDockerHTTPEngine(t *testing.T) {
	payload := append(
		encodeDockerFrame(1, []byte("e2e stdout line\n")),
		encodeDockerFrame(2, []byte("e2e stderr line\n"))...,
	)

	dockerEngine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_ping") || r.URL.Path == "/version" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ApiVersion": "1.48"})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/json") {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "does-not-exist") {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container"})
				return
			}
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:     "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789", // pragma: allowlist secret
				Name:   "/plex",
				Config: &container.Config{Tty: false},
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/logs") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(dockerEngine.Close)
	t.Setenv("DOCKER_HOST", dockerEngine.URL)

	// Intentionally leave server.dockerLogStreamFn nil to exercise production controller path.
	server, _ := setupTestServer()
	ts := newTestHTTPServer(t, server, 0)

	// 1. Unknown container returns 404 JSON before SSE headers.
	resp404, err := ts.Client().Get(ts.URL + "/api/v1/docker/does-not-exist/logs/stream")
	if err != nil {
		t.Fatalf("GET 404 failed: %v", err)
	}
	defer resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp404.StatusCode)
	}
	if ct := resp404.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("404 Content-Type = %q, want application/json", ct)
	}

	// 2. Existing container streams stdout, stderr, and EOF over SSE.
	resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream?lines=10")
	if err != nil {
		t.Fatalf("GET stream failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, string(body))
	}

	reader := startSSEReader(resp.Body)
	ev1 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var le1 dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev1.Data), &le1); err != nil {
		t.Fatalf("unmarshal ev1: %v", err)
	}
	if le1.Stream != "stdout" || le1.Line != "e2e stdout line" {
		t.Errorf("ev1 = %+v, want stdout/e2e stdout line", le1)
	}

	ev2 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var le2 dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev2.Data), &le2); err != nil {
		t.Fatalf("unmarshal ev2: %v", err)
	}
	if le2.Stream != "stderr" || le2.Line != "e2e stderr line" {
		t.Errorf("ev2 = %+v, want stderr/e2e stderr line", le2)
	}

	ev3 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	if ev3.Event != "eof" {
		t.Fatalf("expected eof, got %q", ev3.Event)
	}

	waitForCondition(t, 2*time.Second, "SSE slot release", func() bool {
		return server.getSSELimiter().Active() == 0
	})
}

func TestDockerLogStream_HeaderAndAuthContracts(t *testing.T) {
	ctx := &domain.Context{
		Hub:      domain.NewEventBus(10),
		APIToken: "stream-secret-token", // pragma: allowlist secret
	}
	server := NewServer(ctx)
	server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
		return &controllers.ContainerLogStream{
			Reader: io.NopCloser(bytes.NewReader(encodeDockerFrame(1, []byte("authorized\n")))),
		}, nil
	}
	ts := newTestHTTPServer(t, server, 0)

	// Unauthenticated request -> 401 JSON, never SSE.
	respNoAuth, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream")
	if err != nil {
		t.Fatalf("unauthenticated GET failed: %v", err)
	}
	defer respNoAuth.Body.Close()
	if respNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", respNoAuth.StatusCode)
	}
	if ct := respNoAuth.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("401 Content-Type = %q, want application/json", ct)
	}

	// Wrong bearer token -> 401 JSON.
	badReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/docker/plex/logs/stream", nil)
	badReq.Header.Set("Authorization", "Bearer wrong-token")
	respBadAuth, err := ts.Client().Do(badReq)
	if err != nil {
		t.Fatalf("wrong-token GET failed: %v", err)
	}
	defer respBadAuth.Body.Close()
	if respBadAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong-token status = %d, want 401", respBadAuth.StatusCode)
	}

	// Valid bearer token -> 200 OK with exact SSE header contract and no cache headers.
	okReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/docker/plex/logs/stream", nil)
	okReq.Header.Set("Authorization", "Bearer stream-secret-token")
	respOK, err := ts.Client().Do(okReq)
	if err != nil {
		t.Fatalf("authorized GET failed: %v", err)
	}
	defer respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("authorized status = %d, want 200", respOK.StatusCode)
	}
	if ct := respOK.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if cc := respOK.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", cc)
	}
	if conn := respOK.Header.Get("Connection"); conn != "keep-alive" {
		t.Errorf("Connection = %q, want keep-alive", conn)
	}
	if xab := respOK.Header.Get("X-Accel-Buffering"); xab != "no" {
		t.Errorf("X-Accel-Buffering = %q, want no", xab)
	}
	if respOK.Header.Get("X-Cache-Updated-At") != "" || respOK.Header.Get("X-Cache-Stale") != "" {
		t.Errorf("unexpected freshness headers on SSE response: %v", respOK.Header)
	}

	reader := startSSEReader(respOK.Body)
	ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
	var le dto.LogStreamEvent
	if err := json.Unmarshal([]byte(ev.Data), &le); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if le.Line != "authorized" {
		t.Errorf("Line = %q, want authorized", le.Line)
	}
}

func TestDockerLogStream_TruncatedHeaderAndTTYErrorAndEmptyOptionalParams(t *testing.T) {
	t.Run("truncated 8-byte header emits error event", func(t *testing.T) {
		server, _ := setupTestServer()
		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			return &controllers.ContainerLogStream{
				Reader: io.NopCloser(bytes.NewReader([]byte{1, 0, 0})),
			}, nil
		}
		ts := newTestHTTPServer(t, server, 0)

		resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream?since=&timestamps=")
		if err != nil {
			t.Fatalf("GET failed: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}

		reader := startSSEReader(resp.Body)
		ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev.Event != "error" {
			t.Fatalf("expected error event for truncated header, got %q (%s)", ev.Event, ev.Data)
		}
	})

	t.Run("TTY reader mid-stream error flushes partial line and emits error", func(t *testing.T) {
		server, _ := setupTestServer()
		pr, pw := io.Pipe()
		go func() {
			_, _ = pw.Write([]byte("partial-before-err"))
			_ = pw.CloseWithError(errors.New("simulated read failure"))
		}()
		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			return &controllers.ContainerLogStream{
				TTY:    true,
				Reader: pr,
			}, nil
		}
		ts := newTestHTTPServer(t, server, 0)

		resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/tty-err/logs/stream")
		if err != nil {
			t.Fatalf("GET failed: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)
		ev1 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev1.Event != "log" {
			t.Fatalf("expected flushed partial log first, got %q (%s)", ev1.Event, ev1.Data)
		}
		ev2 := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev2.Event != "error" {
			t.Fatalf("expected error event, got %q (%s)", ev2.Event, ev2.Data)
		}
	})
}

func TestSSELogStream_SwaggerSpecContract(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]struct {
			Produces   []string `json:"produces"`
			Parameters []struct {
				Name string `json:"name"`
				In   string `json:"in"`
			} `json:"parameters"`
			Responses map[string]any `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal([]byte(docs.SwaggerInfo.ReadDoc()), &spec); err != nil {
		t.Fatalf("unmarshal Swagger spec: %v", err)
	}

	checks := []struct {
		path       string
		wantParams []string
	}{
		{
			path:       "/logs/{filename}/stream",
			wantParams: []string{"filename", "lines"},
		},
		{
			path:       "/docker/{id}/logs/stream",
			wantParams: []string{"id", "lines", "since", "timestamps"},
		},
	}

	for _, tc := range checks {
		t.Run(tc.path, func(t *testing.T) {
			methods, ok := spec.Paths[tc.path]
			if !ok {
				t.Fatalf("Swagger spec missing path %s", tc.path)
			}
			getOp, ok := methods["get"]
			if !ok {
				t.Fatalf("Swagger spec missing GET for %s", tc.path)
			}
			hasSSE := false
			for _, p := range getOp.Produces {
				if p == "text/event-stream" {
					hasSSE = true
					break
				}
			}
			if !hasSSE {
				t.Errorf("%s produces = %v, want text/event-stream", tc.path, getOp.Produces)
			}
			gotParams := make(map[string]bool, len(getOp.Parameters))
			for _, p := range getOp.Parameters {
				gotParams[p.Name] = true
			}
			for _, want := range tc.wantParams {
				if !gotParams[want] {
					t.Errorf("%s missing Swagger parameter %q", tc.path, want)
				}
			}
			for _, code := range []string{"200", "400", "401", "404", "429", "500"} {
				if _, ok := getOp.Responses[code]; !ok {
					t.Errorf("%s missing Swagger response %s", tc.path, code)
				}
			}
		})
	}
}

type eofWithDataReader struct {
	data []byte
	done bool
}

func (r *eofWithDataReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	n := copy(p, r.data)
	return n, io.EOF
}

type errReader struct {
	err error
}

func (r *errReader) Read(_ []byte) (int, error) { return 0, r.err }

func TestDockerLogStream_HelperAndStreamEdgeCases(t *testing.T) {
	t.Run("isASCIIUint and splitDockerLogTimestamp edge cases", func(t *testing.T) {
		if isASCIIUint("") {
			t.Error("isASCIIUint(\"\") = true, want false")
		}
		if isASCIIUint("12a") {
			t.Error("isASCIIUint(\"12a\") = true, want false")
		}
		if !isASCIIUint("0123456789") {
			t.Error("isASCIIUint(\"0123456789\") = false, want true")
		}
		ts, msg := splitDockerLogTimestamp("not-a-timestamp")
		if ts != "" || msg != "not-a-timestamp" {
			t.Errorf("splitDockerLogTimestamp(not-a-timestamp) = (%q, %q), want (\"\", \"not-a-timestamp\")", ts, msg)
		}
	})

	t.Run("pre-cancelled ctx, cancel during open, and SSE init failure release slots", func(t *testing.T) {
		server, _ := setupTestServer()
		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			return &controllers.ContainerLogStream{Reader: io.NopCloser(bytes.NewReader(nil))}, nil
		}

		// 1. Pre-cancelled request context before openDockerLogStream.
		ctx1, cancel1 := context.WithCancel(context.Background())
		cancel1()
		req1 := httptest.NewRequest(http.MethodGet, "/api/v1/docker/plex/logs/stream", nil).WithContext(ctx1)
		rr1 := httptest.NewRecorder()
		server.router.ServeHTTP(rr1, req1)
		if server.getSSELimiter().Active() != 0 {
			t.Errorf("slot leaked on pre-cancelled Docker request")
		}

		// 2. Context cancelled inside openDockerLogStream before SSE writer init.
		ctx2, cancel2 := context.WithCancel(context.Background())
		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			cancel2()
			return &controllers.ContainerLogStream{Reader: io.NopCloser(bytes.NewReader(nil))}, nil
		}
		req2 := httptest.NewRequest(http.MethodGet, "/api/v1/docker/plex/logs/stream", nil).WithContext(ctx2)
		rr2 := httptest.NewRecorder()
		server.router.ServeHTTP(rr2, req2)
		if server.getSSELimiter().Active() != 0 {
			t.Errorf("slot leaked when cancelled during open")
		}

		// 3. Failing SSE writer init releases slot.
		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			return &controllers.ContainerLogStream{Reader: io.NopCloser(bytes.NewReader(nil))}, nil
		}
		fw := &failingSSEWriter{header: make(http.Header), deadlineFailAt: 1}
		req3 := httptest.NewRequest(http.MethodGet, "/api/v1/docker/plex/logs/stream", nil)
		server.router.ServeHTTP(fw, req3)
		if server.getSSELimiter().Active() != 0 {
			t.Errorf("slot leaked on Docker SSE init failure")
		}
	})

	t.Run("empty SystemErr frame uses fallback message and Read returning (n, io.EOF) succeeds", func(t *testing.T) {
		server, _ := setupTestServer()
		server.dockerLogStreamFn = func(_ context.Context, _ string, _ controllers.ContainerLogStreamOptions) (*controllers.ContainerLogStream, error) {
			return &controllers.ContainerLogStream{
				Reader: io.NopCloser(bytes.NewReader(encodeDockerFrame(3, []byte("   \n")))),
			}, nil
		}
		ts := newTestHTTPServer(t, server, 0)

		resp, err := ts.Client().Get(ts.URL + "/api/v1/docker/plex/logs/stream")
		if err != nil {
			t.Fatalf("GET failed: %v", err)
		}
		defer resp.Body.Close()

		reader := startSSEReader(resp.Body)
		ev := reader.nextNonHeartbeatEvent(t, 2*time.Second)
		if ev.Event != "error" {
			t.Fatalf("event = %q, want error", ev.Event)
		}
		var errEv dto.LogStreamError
		if err := json.Unmarshal([]byte(ev.Data), &errEv); err != nil {
			t.Fatalf("unmarshal error event: %v", err)
		}
		if errEv.Error != "Docker daemon reported a stream error" {
			t.Errorf("fallback error = %q, want %q", errEv.Error, "Docker daemon reported a stream error")
		}

		// Multiplexed reader returning (n, io.EOF) at exact frame boundary.
		hdr := encodeDockerFrame(1, []byte("exact-eof\n"))
		out := make(chan dockerStreamItem, 4)
		// Feed header via bytes.Reader then body via eofWithDataReader.
		combined := io.MultiReader(bytes.NewReader(hdr[:8]), &eofWithDataReader{data: hdr[8:]})
		readDockerMultiplexedStream(context.Background(), combined, false, defaultSSEMaxLineBytes, out)
		close(out)
		var gotLog, gotEOF bool
		for item := range out {
			if item.logEvent != nil && item.logEvent.Line == "exact-eof" {
				gotLog = true
			}
			if item.eof {
				gotEOF = true
			}
		}
		if !gotLog || !gotEOF {
			t.Errorf("expected exact-eof log and eof, got log=%v eof=%v", gotLog, gotEOF)
		}
	})

	t.Run("streamDockerLogs exits cleanly on heartbeat and log write errors", func(t *testing.T) {
		server, _ := setupTestServer()
		server.sseHeartbeatInterval = 15 * time.Millisecond

		// Heartbeat write failure.
		pr1, pw1 := io.Pipe()
		defer pw1.Close()
		fw1 := &failingSSEWriter{header: make(http.Header)}
		sse1, err := newSSEWriter(fw1, time.Second)
		if err != nil {
			t.Fatalf("newSSEWriter: %v", err)
		}
		fw1.writeErr = errors.New("broken pipe")
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		server.streamDockerLogs(ctx1, cancel1, sse1, &controllers.ContainerLogStream{Reader: pr1}, false, defaultSSEMaxLineBytes)

		// Log write failure.
		fw2 := &failingSSEWriter{header: make(http.Header)}
		sse2, err := newSSEWriter(fw2, time.Second)
		if err != nil {
			t.Fatalf("newSSEWriter: %v", err)
		}
		fw2.writeErr = errors.New("broken pipe")
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		server.streamDockerLogs(
			ctx2,
			cancel2,
			sse2,
			&controllers.ContainerLogStream{TTY: true, Reader: io.NopCloser(strings.NewReader("hello\n"))},
			false,
			defaultSSEMaxLineBytes,
		)
	})

	t.Run("TTY and multiplexed readers exit promptly when context is cancelled", func(t *testing.T) {
		// Pre-cancelled context on both readers.
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()

		out0 := make(chan dockerStreamItem)
		if sendDockerStreamItem(canceledCtx, out0, dockerStreamItem{eof: true}) {
			t.Error("expected sendDockerStreamItem to return false on cancelled context")
		}
		readDockerTTYStream(canceledCtx, strings.NewReader("x\n"), false, 64, out0)
		readDockerMultiplexedStream(canceledCtx, bytes.NewReader(encodeDockerFrame(1, []byte("x\n"))), false, 64, out0)

		// Cancel while TTY emit blocks on full unbuffered channel (both Feed and Flush).
		ctxTTY1, cancelTTY1 := context.WithCancel(context.Background())
		go func() {
			time.Sleep(15 * time.Millisecond)
			cancelTTY1()
		}()
		readDockerTTYStream(ctxTTY1, strings.NewReader("line1\n"), false, 64, make(chan dockerStreamItem))

		ctxTTY2, cancelTTY2 := context.WithCancel(context.Background())
		go func() {
			time.Sleep(15 * time.Millisecond)
			cancelTTY2()
		}()
		readDockerTTYStream(ctxTTY2, strings.NewReader("partial-no-nl"), false, 64, make(chan dockerStreamItem))

		// TTY read error when ctx is already cancelled does not send errMsg.
		ctxTTY3, cancelTTY3 := context.WithCancel(context.Background())
		outTTY3 := make(chan dockerStreamItem, 2)
		readDockerTTYStream(ctxTTY3, &errReader{err: func() error {
			cancelTTY3()
			return errors.New("closed")
		}()}, false, 64, outTTY3)
		if len(outTTY3) != 0 {
			t.Errorf("expected no items when TTY read fails on cancelled ctx, got %d", len(outTTY3))
		}

		// Cancel while multiplexed stdout/stderr Feed and Flush block on unbuffered channel.
		for _, payload := range [][]byte{
			encodeDockerFrame(1, []byte("stdout-line\n")),
			encodeDockerFrame(2, []byte("stderr-line\n")),
			encodeDockerFrame(1, []byte("stdout-partial")),
			encodeDockerFrame(2, []byte("stderr-partial")),
		} {
			ctxM, cancelM := context.WithCancel(context.Background())
			go func() {
				time.Sleep(15 * time.Millisecond)
				cancelM()
			}()
			readDockerMultiplexedStream(ctxM, bytes.NewReader(payload), false, 64, make(chan dockerStreamItem))
		}

		// Multiplexed read error when ctx is cancelled while reading frame body.
		ctxMBody, cancelMBody := context.WithCancel(context.Background())
		hdrOnly := encodeDockerFrame(1, []byte("abc"))[:8]
		outMBody := make(chan dockerStreamItem, 2)
		bodyErrReader := io.MultiReader(bytes.NewReader(hdrOnly), &errReader{err: func() error {
			cancelMBody()
			return errors.New("cancelled body read")
		}()})
		readDockerMultiplexedStream(ctxMBody, bodyErrReader, false, 64, outMBody)
		if len(outMBody) != 0 {
			t.Errorf("expected no items when multiplexed body read fails on cancelled ctx, got %d", len(outMBody))
		}
	})
}

func TestDockerLogStream_StripsRepeatedPartialTimestamps(t *testing.T) {
	const (
		ts1 = "2026-05-01T10:00:01.123456789Z"
		ts2 = "2026-05-01T10:00:02.000000001Z"
	)
	chunk := strings.Repeat("x", 16*1024)
	frames := func(payloads ...string) []byte {
		var b bytes.Buffer
		for _, p := range payloads {
			b.Write(encodeDockerFrame(1, []byte(p)))
		}
		return b.Bytes()
	}

	tests := []struct {
		name       string
		tty        bool
		wire       []byte
		timestamps bool
		want       []dto.LogStreamEvent
	}{
		{"multiplexed partials", false, frames(ts1+" "+chunk, ts1+" "+chunk, ts1+" tail\n", ts2+" next\n"), true, []dto.LogStreamEvent{
			{Stream: "stdout", Timestamp: ts1, Line: chunk + chunk + "tail"},
			{Stream: "stdout", Timestamp: ts2, Line: "next"},
		}},
		{"multiplexed partials with differing timestamps", false, frames(ts1+" part-1 ", "2026-05-01T10:00:02+02:00 part-2\n"), true, []dto.LogStreamEvent{
			{Stream: "stdout", Timestamp: ts1, Line: "part-1 part-2"},
		}},
		{"multiplexed empty final chunk", false, frames(ts1+" "+chunk, ts1+" \n"), true, []dto.LogStreamEvent{
			{Stream: "stdout", Timestamp: ts1, Line: chunk},
		}},
		{"multiplexed log text keeps its own timestamps", false, frames(ts1+" "+ts1+" app "+ts2+" msg\n", ts1+" "+chunk, ts1+" "+ts1+" tail\n"), true, []dto.LogStreamEvent{
			{Stream: "stdout", Timestamp: ts1, Line: ts1 + " app " + ts2 + " msg"},
			{Stream: "stdout", Timestamp: ts1, Line: chunk + ts1 + " tail"},
		}},
		{"multiplexed without timestamps is untouched", false, frames("part ", ts1+" tail\n"), false, []dto.LogStreamEvent{
			{Stream: "stdout", Line: "part " + ts1 + " tail"},
		}},
		{"tty partials", true, []byte(ts1 + " " + chunk + ts1 + " " + chunk + ts1 + " tail\r\n"), true, []dto.LogStreamEvent{
			{Stream: "tty", Timestamp: ts1, Line: chunk + chunk + "tail"},
		}},
		{"tty log text keeps its own timestamps", true, []byte(ts1 + " " + ts1 + " app " + chunk[:16*1024-len(ts1)-5] + ts1 + " at " + ts2 + " tail\r\n"), true, []dto.LogStreamEvent{
			{Stream: "tty", Timestamp: ts1, Line: ts1 + " app " + chunk[:16*1024-len(ts1)-5] + "at " + ts2 + " tail"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := make(chan dockerStreamItem, 8)
			if tt.tty {
				readDockerTTYStream(t.Context(), bytes.NewReader(tt.wire), tt.timestamps, defaultSSEMaxLineBytes, out)
			} else {
				readDockerMultiplexedStream(t.Context(), bytes.NewReader(tt.wire), tt.timestamps, defaultSSEMaxLineBytes, out)
			}
			close(out)

			var got []dto.LogStreamEvent
			eof := false
			for item := range out {
				if item.logEvent != nil {
					got = append(got, *item.logEvent)
				}
				eof = eof || item.eof
			}
			if !eof || len(got) != len(tt.want) {
				t.Fatalf("got %d events (eof=%v), want %d and eof", len(got), eof, len(tt.want))
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("event[%d]: ts=%q len=%d tail=%q, want ts=%q len=%d", i, got[i].Timestamp, len(got[i].Line),
						got[i].Line[max(0, len(got[i].Line)-80):], tt.want[i].Timestamp, len(tt.want[i].Line))
				}
			}
		})
	}
}
