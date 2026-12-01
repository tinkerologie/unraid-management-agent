package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestHandleDockerUpdateStageStatusesAndDeadlines(t *testing.T) {
	t.Run("not found returns 404 with controlled message", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			path := strings.TrimPrefix(r.URL.Path, "/v1.56")
			switch {
			case path == "/_ping":
				w.Header().Set("API-Version", "1.56")
			case strings.HasPrefix(path, "/containers/"):
				w.WriteHeader(http.StatusNotFound)
				_, _ = fmt.Fprint(w, `{"message":"No such container: missing"}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		s, _ := setupTestServer()
		defer s.Stop()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/missing/update", nil)
		rr := httptest.NewRecorder()
		s.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (body=%s)", rr.Code, rr.Body.String())
		}
		var resp dto.Response
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if resp.Success || !strings.Contains(resp.Message, "not found") {
			t.Fatalf("unexpected response: %+v", resp)
		}
	})

	t.Run("concurrent in-flight update returns 409 conflict", func(t *testing.T) {
		pullStarted := make(chan struct{})
		releasePull := make(chan struct{})
		var once sync.Once

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			path := strings.TrimPrefix(r.URL.Path, "/v1.56")
			switch {
			case path == "/_ping":
				w.Header().Set("API-Version", "1.56")
			case path == "/containers/busyapp/json" || path == "/containers/aaaaaaaaaaaa0001/json":
				_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0001","Name":"/busyapp","Image":"sha256:old","Config":{"Image":"fixture:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
			case path == "/images/sha256:old/json" || path == "/images/fixture:latest/json":
				_, _ = fmt.Fprint(w, `{"Id":"sha256:old"}`)
			case path == "/images/create":
				once.Do(func() { close(pullStarted) })
				<-releasePull
				_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		s, _ := setupTestServer()
		defer s.Stop()

		firstDone := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/busyapp/update", nil)
			rr := httptest.NewRecorder()
			s.router.ServeHTTP(rr, req)
			firstDone <- rr.Code
		}()

		<-pullStarted
		req2 := httptest.NewRequest(http.MethodPost, "/api/v1/docker/busyapp/update", nil)
		rr2 := httptest.NewRecorder()
		s.router.ServeHTTP(rr2, req2)
		close(releasePull)

		if rr2.Code != http.StatusConflict {
			t.Fatalf("second request status = %d, want 409 (body=%s)", rr2.Code, rr2.Body.String())
		}
		if code := <-firstDone; code != http.StatusOK {
			t.Fatalf("first request status = %d, want 200", code)
		}
	})

	t.Run("registry auth error returns 502 without leaking secrets or returning 401", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("DOCKER_CONFIG", dir)
		secret := "registry-secret-do-not-leak" // pragma: allowlist secret
		cfg, _ := json.Marshal(map[string]any{
			"auths": map[string]any{
				"ghcr.io": map[string]any{
					"auth": base64.StdEncoding.EncodeToString([]byte("u:" + secret)),
				},
			},
		})
		if err := os.WriteFile(filepath.Join(dir, "config.json"), cfg, 0o600); err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			path := strings.TrimPrefix(r.URL.Path, "/v1.56")
			switch {
			case path == "/_ping":
				w.Header().Set("API-Version", "1.56")
			case path == "/containers/privapp/json":
				_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0002","Name":"/privapp","Image":"sha256:old","Config":{"Image":"ghcr.io/org/privapp:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
			case path == "/images/sha256:old/json":
				_, _ = fmt.Fprint(w, `{"Id":"sha256:old"}`)
			case path == "/images/create":
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprintf(w, `{"message":"unauthorized: no basic auth credentials (%s)"}`, secret)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		t.Setenv("DOCKER_HOST", srv.URL)

		s, _ := setupTestServer()
		defer s.Stop()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/privapp/update", nil)
		rr := httptest.NewRecorder()
		s.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502 (body=%s)", rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), secret) {
			t.Fatalf("secret leaked in response body: %s", rr.Body.String())
		}
	})
}

func TestTriggerDockerUpdatesRefreshCoalesces(t *testing.T) {
	ctx := &domain.Context{
		Hub:    domain.NewEventBus(16),
		Config: domain.Config{AllowUnauthenticatedWrites: true},
	}
	s := NewServer(ctx)
	defer s.Stop()
	s.StartSubscriptions()
	select {
	case <-s.Ready():
	case <-time.After(2 * time.Second):
		t.Fatal("server subscriptions did not become ready")
	}

	var calls atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var startOnce sync.Once

	s.dockerUpdatesRefreshFn = func(context.Context) (*dto.ContainerUpdatesResult, error) {
		n := calls.Add(1)
		if n == 1 {
			startOnce.Do(func() { close(firstStarted) })
			<-releaseFirst
		}
		return &dto.ContainerUpdatesResult{
			TotalCount:       1,
			UpdatesAvailable: 0,
			Timestamp:        time.Now(),
		}, nil
	}

	s.TriggerDockerUpdatesRefresh()
	<-firstStarted
	// Burst concurrent triggers while first refresh is in flight; should coalesce to 1 trailing run (total 2).
	s.TriggerDockerUpdatesRefresh()
	s.TriggerDockerUpdatesRefresh()
	s.TriggerDockerUpdatesRefresh()
	close(releaseFirst)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if calls.Load() >= 2 && s.dockerUpdatesCache.Load() != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("coalesced refresh calls = %d, want 2", got)
	}
	if cached := s.dockerUpdatesCache.Load(); cached == nil || cached.TotalCount != 1 {
		t.Fatalf("expected refreshed cache entry, got %+v", cached)
	}

	// Nil and cancelled server calls are safe no-ops.
	var nilServer *Server
	nilServer.TriggerDockerUpdatesRefresh()
	s.Stop()
	s.TriggerDockerUpdatesRefresh()
}

func TestHandleDockerUpdateAllSuccessTriggersRefresh(t *testing.T) {
	const oldDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	const newDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	var mu sync.Mutex
	pulled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/json":
			_, _ = fmt.Fprint(w, `[{"Id":"aaaaaaaaaaaa0001","Names":["/bulkapp"],"Image":"nginx:latest"}]`)
		case path == "/containers/aaaaaaaaaaaa0001/json" || path == "/containers/aaaaaaaaaaaa/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0001","Name":"/bulkapp","Image":"sha256:old","Config":{"Image":"nginx:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/images/sha256:old/json":
			_, _ = fmt.Fprintf(w, `{"Id":"sha256:old","RepoDigests":["nginx@%s"]}`, oldDigest)
		case strings.HasPrefix(path, "/distribution/") && strings.HasSuffix(path, "/json"):
			_, _ = fmt.Fprintf(w, `{"Descriptor":{"digest":%q}}`, newDigest)
		case path == "/images/create":
			pulled = true
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case path == "/images/nginx:latest/json":
			imgID := "sha256:old"
			if pulled {
				imgID = "sha256:new"
			}
			_, _ = fmt.Fprintf(w, `{"Id":%q,"RepoDigests":["nginx@%s"]}`, imgID, newDigest)
		case path == "/containers/aaaaaaaaaaaa0001/rename" || path == "/containers/aaaaaaaaaaaa0001/update":
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb0002"}`)
		case r.Method == http.MethodDelete && path == "/containers/aaaaaaaaaaaa0001":
			// removed
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	ctx := &domain.Context{
		Hub:    domain.NewEventBus(16),
		Config: domain.Config{AllowUnauthenticatedWrites: true},
	}
	s := NewServer(ctx)
	defer s.Stop()

	var refreshed atomic.Int32
	s.dockerUpdatesRefreshFn = func(context.Context) (*dto.ContainerUpdatesResult, error) {
		refreshed.Add(1)
		return &dto.ContainerUpdatesResult{TotalCount: 1, Timestamp: time.Now()}, nil
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update-all", nil)
	rr := httptest.NewRecorder()
	s.router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	var got dto.ContainerBulkUpdateResult
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Succeeded != 1 {
		t.Fatalf("Succeeded = %d, want 1 (%+v)", got.Succeeded, got)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && refreshed.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if refreshed.Load() == 0 {
		t.Fatal("expected background refresh trigger after bulk update")
	}
}

func TestHandleDockerUpdateSuccessTriggersRefresh(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/okapp/json" || path == "/containers/aaaaaaaaaaaa0001/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0001","Name":"/okapp","Image":"sha256:old","Config":{"Image":"nginx:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/images/sha256:old/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:old"}`)
		case path == "/images/create":
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case path == "/images/nginx:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:new"}`)
		case path == "/containers/aaaaaaaaaaaa0001/rename" || path == "/containers/aaaaaaaaaaaa0001/update":
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb0002"}`)
		case r.Method == http.MethodDelete && path == "/containers/aaaaaaaaaaaa0001":
			// ok
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	ctx := &domain.Context{
		Hub:    domain.NewEventBus(16),
		Config: domain.Config{AllowUnauthenticatedWrites: true},
	}
	s := NewServer(ctx)
	defer s.Stop()

	var refreshed atomic.Int32
	s.dockerUpdatesRefreshFn = func(context.Context) (*dto.ContainerUpdatesResult, error) {
		refreshed.Add(1)
		return &dto.ContainerUpdatesResult{TotalCount: 1, Timestamp: time.Now()}, nil
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/okapp/update", nil)
	rr := httptest.NewRecorder()
	s.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && refreshed.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if refreshed.Load() == 0 {
		t.Fatal("expected background refresh trigger after single update")
	}
}

func TestHandleDockerUpdateClearsWriteDeadline(t *testing.T) {
	const oldDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	const newDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	var mu sync.Mutex
	pulled := false
	dockerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/json":
			_, _ = fmt.Fprint(w, `[{"Id":"aaaaaaaaaaaa0001","Names":["/slowapp"],"Image":"nginx:latest"}]`)
		case path == "/containers/slowapp/json" || path == "/containers/aaaaaaaaaaaa0001/json" || path == "/containers/aaaaaaaaaaaa/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0001","Name":"/slowapp","Image":"sha256:old","Config":{"Image":"nginx:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/images/sha256:old/json":
			_, _ = fmt.Fprintf(w, `{"Id":"sha256:old","RepoDigests":["nginx@%s"]}`, oldDigest)
		case strings.HasPrefix(path, "/distribution/") && strings.HasSuffix(path, "/json"):
			_, _ = fmt.Fprintf(w, `{"Descriptor":{"digest":%q}}`, newDigest)
		case path == "/images/create":
			// Deliberately exceed the HTTP server's 80ms WriteTimeout before responding.
			time.Sleep(200 * time.Millisecond)
			mu.Lock()
			pulled = true
			mu.Unlock()
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case path == "/images/nginx:latest/json":
			mu.Lock()
			imgID := "sha256:old"
			if pulled {
				imgID = "sha256:new"
			}
			mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"Id":%q,"RepoDigests":["nginx@%s"]}`, imgID, newDigest)
		case path == "/containers/aaaaaaaaaaaa0001/rename" || path == "/containers/aaaaaaaaaaaa0001/update":
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb0002"}`)
		case r.Method == http.MethodDelete && path == "/containers/aaaaaaaaaaaa0001":
			// ok
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer dockerSrv.Close()
	t.Setenv("DOCKER_HOST", dockerSrv.URL)

	ctx := &domain.Context{
		Hub:    domain.NewEventBus(16),
		Config: domain.Config{AllowUnauthenticatedWrites: true},
	}
	s := NewServer(ctx)
	defer s.Stop()
	var refreshed atomic.Int32
	s.dockerUpdatesRefreshFn = func(context.Context) (*dto.ContainerUpdatesResult, error) {
		refreshed.Add(1)
		return &dto.ContainerUpdatesResult{TotalCount: 1, Timestamp: time.Now()}, nil
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := &http.Server{
		Handler:      s.router,
		ReadTimeout:  80 * time.Millisecond,
		WriteTimeout: 80 * time.Millisecond,
	}
	go func() { _ = httpSrv.Serve(ln) }()
	defer func() { _ = httpSrv.Close() }()

	client := &http.Client{Timeout: 5 * time.Second}
	baseURL := "http://" + ln.Addr().String()

	// Single update exceeding 80ms WriteTimeout must still return HTTP 200
	resp1, err := client.Post(baseURL+"/api/v1/docker/slowapp/update", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /docker/slowapp/update failed: %v", err)
	}
	defer func() { _ = resp1.Body.Close() }()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("single update status = %d, want 200", resp1.StatusCode)
	}
	var singleRes dto.ContainerUpdateResult
	if err := json.NewDecoder(resp1.Body).Decode(&singleRes); err != nil {
		t.Fatalf("failed to decode single update response: %v", err)
	}
	if !singleRes.Recreated {
		t.Fatalf("expected Recreated=true, got %+v", singleRes)
	}

	// Bulk update exceeding 80ms WriteTimeout must still return HTTP 200
	resp2, err := client.Post(baseURL+"/api/v1/docker/update-all", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /docker/update-all failed: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("bulk update status = %d, want 200", resp2.StatusCode)
	}
	var bulkRes dto.ContainerBulkUpdateResult
	if err := json.NewDecoder(resp2.Body).Decode(&bulkRes); err != nil {
		t.Fatalf("failed to decode bulk update response: %v", err)
	}
	if bulkRes.Succeeded != 1 {
		t.Fatalf("expected Succeeded=1, got %+v", bulkRes)
	}
}
