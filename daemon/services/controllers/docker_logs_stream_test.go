package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
)

type fakeLogStreamEngine struct {
	tty           bool
	inspectStatus int
	logsStatus    int
	rawPayload    []byte
	lastQuery     url.Values
	inspectCalls  int
	logsCalls     int
}

func (e *fakeLogStreamEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/_ping") || r.URL.Path == "/version" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ApiVersion": "1.48"})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/json") {
		e.inspectCalls++
		w.Header().Set("Content-Type", "application/json")
		if e.inspectStatus != 0 && e.inspectStatus != http.StatusOK {
			w.WriteHeader(e.inspectStatus)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container"})
			return
		}
		_ = json.NewEncoder(w).Encode(container.InspectResponse{
			ID:     "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789", // pragma: allowlist secret
			Name:   "/streamer",
			Config: &container.Config{Tty: e.tty},
		})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/logs") {
		e.logsCalls++
		e.lastQuery = r.URL.Query()
		if e.logsStatus != 0 && e.logsStatus != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(e.logsStatus)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container"})
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(e.rawPayload)
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func TestContainerLogStream_MultiplexedAndOptions(t *testing.T) {
	payload := append(
		encodeDockerLogFrame(1, "hello stdout\n"),
		encodeDockerLogFrame(2, "hello stderr\n")...,
	)
	engine := &fakeLogStreamEngine{rawPayload: payload}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	stream, err := dc.ContainerLogStream(context.Background(), "streamer", ContainerLogStreamOptions{
		Tail:       50,
		Since:      "2026-05-01T10:00:00Z",
		Timestamps: true,
	})
	if err != nil {
		t.Fatalf("ContainerLogStream failed: %v", err)
	}
	defer func() {
		if err := stream.Close(); err != nil {
			t.Errorf("first stream.Close() failed: %v", err)
		}
		// Close must be idempotent.
		if err := stream.Close(); err != nil {
			t.Errorf("second stream.Close() failed: %v", err)
		}
	}()

	if stream.TTY {
		t.Error("expected TTY=false for non-TTY container")
	}
	if stream.ContainerID != "abcdef012345" {
		t.Errorf("ContainerID = %q, want abcdef012345", stream.ContainerID)
	}
	if stream.ContainerName != "streamer" {
		t.Errorf("ContainerName = %q, want streamer", stream.ContainerName)
	}

	got, err := io.ReadAll(stream.Reader)
	if err != nil {
		t.Fatalf("read stream failed: %v", err)
	}
	if string(got) != string(payload) {
		t.Errorf("payload mismatch: got %q, want %q", got, payload)
	}

	q := engine.lastQuery
	if q.Get("follow") != "1" {
		t.Errorf("follow = %q, want 1", q.Get("follow"))
	}
	if q.Get("stdout") != "1" || q.Get("stderr") != "1" {
		t.Errorf("stdout=%q stderr=%q, want 1/1", q.Get("stdout"), q.Get("stderr"))
	}
	if q.Get("tail") != "50" {
		t.Errorf("tail = %q, want 50", q.Get("tail"))
	}
	if q.Get("since") != "1777629600.000000000" {
		t.Errorf("since = %q, want 1777629600.000000000", q.Get("since"))
	}
	if q.Get("timestamps") != "1" {
		t.Errorf("timestamps = %q, want 1", q.Get("timestamps"))
	}
}

func TestContainerLogStream_TTYAndTailZero(t *testing.T) {
	engine := &fakeLogStreamEngine{
		tty:        true,
		rawPayload: []byte("raw tty line\r\n"),
	}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	stream, err := dc.ContainerLogStream(context.Background(), "streamer", ContainerLogStreamOptions{
		Tail: 0,
	})
	if err != nil {
		t.Fatalf("ContainerLogStream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	if !stream.TTY {
		t.Error("expected TTY=true")
	}
	if got := engine.lastQuery.Get("tail"); got != "0" {
		t.Errorf("tail = %q, want 0", got)
	}
	if got := engine.lastQuery.Get("timestamps"); got != "" && got != "0" {
		t.Errorf("timestamps = %q, want empty or 0", got)
	}
	raw, err := io.ReadAll(stream.Reader)
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if string(raw) != "raw tty line\r\n" {
		t.Errorf("raw = %q, want %q", string(raw), "raw tty line\r\n")
	}
}

func TestContainerLogStream_Errors(t *testing.T) {
	t.Run("invalid container ref does not hit Docker", func(t *testing.T) {
		engine := &fakeLogStreamEngine{}
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		dc := NewDockerController()
		_, err := dc.ContainerLogStream(context.Background(), "../bad", ContainerLogStreamOptions{Tail: 10})
		if err == nil {
			t.Fatal("expected error for invalid ref")
		}
		if engine.inspectCalls != 0 {
			t.Errorf("expected 0 inspect calls, got %d", engine.inspectCalls)
		}
	})

	t.Run("container not found on inspect returns ErrContainerNotFound", func(t *testing.T) {
		engine := &fakeLogStreamEngine{inspectStatus: http.StatusNotFound}
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		dc := NewDockerController()
		_, err := dc.ContainerLogStream(context.Background(), "missing", ContainerLogStreamOptions{Tail: 10})
		if err == nil {
			t.Fatal("expected error for missing container")
		}
		if !errors.Is(err, ErrContainerNotFound) {
			t.Errorf("expected ErrContainerNotFound, got %v", err)
		}
		if !errdefs.IsNotFound(err) {
			t.Errorf("expected errdefs.IsNotFound(err)=true, got %v", err)
		}
		if engine.logsCalls != 0 {
			t.Errorf("expected 0 logs calls when inspect 404s, got %d", engine.logsCalls)
		}
	})

	t.Run("container removed before logs returns ErrContainerNotFound", func(t *testing.T) {
		engine := &fakeLogStreamEngine{logsStatus: http.StatusNotFound}
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		dc := NewDockerController()
		_, err := dc.ContainerLogStream(context.Background(), "vanished", ContainerLogStreamOptions{Tail: 10})
		if err == nil {
			t.Fatal("expected error when logs 404s")
		}
		if !errors.Is(err, ErrContainerNotFound) {
			t.Errorf("expected ErrContainerNotFound, got %v", err)
		}
	})

	t.Run("negative tail rejected", func(t *testing.T) {
		dc := NewDockerController()
		_, err := dc.ContainerLogStream(context.Background(), "streamer", ContainerLogStreamOptions{Tail: -1})
		if err == nil {
			t.Fatal("expected error for negative tail")
		}
	})
}
