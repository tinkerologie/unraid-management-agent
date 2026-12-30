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
	"sync"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
)

type fakeLogStreamEngine struct {
	mu            sync.Mutex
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
		e.mu.Lock()
		e.inspectCalls++
		inspectStatus := e.inspectStatus
		tty := e.tty
		e.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if inspectStatus != 0 && inspectStatus != http.StatusOK {
			w.WriteHeader(inspectStatus)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container"})
			return
		}
		_ = json.NewEncoder(w).Encode(container.InspectResponse{
			ID:     "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789", // pragma: allowlist secret
			Name:   "/streamer",
			Config: &container.Config{Tty: tty},
		})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/logs") {
		e.mu.Lock()
		e.logsCalls++
		e.lastQuery = r.URL.Query()
		logsStatus := e.logsStatus
		payload := e.rawPayload
		e.mu.Unlock()

		if logsStatus != 0 && logsStatus != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(logsStatus)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container"})
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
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

	t.Run("nil stream Close is safe", func(t *testing.T) {
		var nilStream *ContainerLogStream
		if err := nilStream.Close(); err != nil {
			t.Fatalf("nil stream Close() returned error: %v", err)
		}
	})

	t.Run("invalid DOCKER_HOST fails client creation", func(t *testing.T) {
		t.Setenv("DOCKER_HOST", "://invalid-docker-host")
		dc := NewDockerController()
		_, err := dc.ContainerLogStream(context.Background(), "streamer", ContainerLogStreamOptions{Tail: 10})
		if err == nil {
			t.Fatal("expected error for invalid DOCKER_HOST")
		}
	})

	t.Run("non-404 inspect error returns wrapped error", func(t *testing.T) {
		engine := &fakeLogStreamEngine{inspectStatus: http.StatusInternalServerError}
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		dc := NewDockerController()
		_, err := dc.ContainerLogStream(context.Background(), "streamer", ContainerLogStreamOptions{Tail: 10})
		if err == nil {
			t.Fatal("expected error on 500 inspect")
		}
		if errors.Is(err, ErrContainerNotFound) {
			t.Errorf("expected generic inspect error, not ErrContainerNotFound: %v", err)
		}
	})

	t.Run("non-404 logs error returns wrapped error", func(t *testing.T) {
		engine := &fakeLogStreamEngine{logsStatus: http.StatusInternalServerError}
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		dc := NewDockerController()
		_, err := dc.ContainerLogStream(context.Background(), "streamer", ContainerLogStreamOptions{Tail: 10})
		if err == nil {
			t.Fatal("expected error on 500 logs")
		}
		if errors.Is(err, ErrContainerNotFound) {
			t.Errorf("expected generic logs error, not ErrContainerNotFound: %v", err)
		}
	})

	t.Run("nil context falls back to background", func(t *testing.T) {
		engine := &fakeLogStreamEngine{rawPayload: encodeDockerLogFrame(1, "nil-ctx\n")}
		srv := httptest.NewServer(engine)
		t.Cleanup(srv.Close)
		t.Setenv("DOCKER_HOST", srv.URL)

		dc := NewDockerController()
		var nilCtx context.Context
		stream, err := dc.ContainerLogStream(nilCtx, "streamer", ContainerLogStreamOptions{Tail: 1})
		if err != nil {
			t.Fatalf("ContainerLogStream(nil) failed: %v", err)
		}
		defer func() { _ = stream.Close() }()
		if _, err := io.ReadAll(stream.Reader); err != nil {
			t.Fatalf("read failed: %v", err)
		}
	})
}

func TestContainerLogStream_PreInitializedClientNotClosed(t *testing.T) {
	payload := encodeDockerLogFrame(1, "shared-client-line\n")
	engine := &fakeLogStreamEngine{rawPayload: payload}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	if err := dc.initClient(); err != nil {
		t.Fatalf("initClient failed: %v", err)
	}
	defer func() { _ = dc.Close() }()

	origClient := dc.client
	if origClient == nil {
		t.Fatal("expected non-nil pre-initialized client")
	}

	// Open and close multiple concurrent streams sharing the pre-initialized client
	// to verify zero data races and that stream.Close() never closes or nils dc.client.
	const workers = 4
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for range workers {
		wg.Go(func() {
			stream, err := dc.ContainerLogStream(context.Background(), "streamer", ContainerLogStreamOptions{Tail: 10})
			if err != nil {
				errCh <- err
				return
			}
			got, readErr := io.ReadAll(stream.Reader)
			closeErr := stream.Close()
			if readErr != nil {
				errCh <- readErr
				return
			}
			if closeErr != nil {
				errCh <- closeErr
				return
			}
			if string(got) != string(payload) {
				errCh <- errors.New("unexpected stream payload")
				return
			}
		})
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent stream error: %v", err)
	}

	if dc.client != origClient {
		t.Fatalf("dc.client was modified or nil'd: got %p, want %p", dc.client, origClient)
	}

	// Confirm the shared client remains usable after streams are closed.
	logs, err := dc.ContainerLogs("streamer", 10, "", false)
	if err != nil {
		t.Fatalf("ContainerLogs with shared client after stream.Close() failed: %v", err)
	}
	if logs.Logs != "shared-client-line\n" {
		t.Errorf("logs = %q, want %q", logs.Logs, "shared-client-line\n")
	}
}

func TestContainerLogStream_NilClientNotMutated(t *testing.T) {
	payload := encodeDockerLogFrame(1, "owned-client-line\n")
	engine := &fakeLogStreamEngine{rawPayload: payload}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	dc := NewDockerController()
	stream, err := dc.ContainerLogStream(context.Background(), "streamer", ContainerLogStreamOptions{Tail: 10})
	if err != nil {
		t.Fatalf("ContainerLogStream failed: %v", err)
	}
	if dc.client != nil {
		t.Fatalf("expected dc.client to remain nil for stream-owned client, got %p", dc.client)
	}
	if _, err := io.ReadAll(stream.Reader); err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("stream.Close() failed: %v", err)
	}
	if dc.client != nil {
		t.Fatalf("expected dc.client to remain nil after stream.Close(), got %p", dc.client)
	}
}
