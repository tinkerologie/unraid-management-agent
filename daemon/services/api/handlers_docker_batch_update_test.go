package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

type customErrContext struct {
	context.Context
	err error
}

func (c customErrContext) Err() error { return c.err }

func newBatchUpdateFakeDockerEngine(t *testing.T, pullDelay time.Duration) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	pulled := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/app1/json" || path == "/containers/aaaaaaaaaaaa0001/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0001","Name":"/app1","Image":"sha256:old1","Config":{"Image":"nginx:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/containers/currentapp/json" || path == "/containers/aaaaaaaaaaaa0002/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0002","Name":"/currentapp","Image":"sha256:same2","Config":{"Image":"redis:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/containers/app2/json" || path == "/containers/aaaaaaaaaaaa0003/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0003","Name":"/app2","Image":"sha256:old3","Config":{"Image":"alpine:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json"):
			name := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, `{"message":"No such container: %s"}`, name)
		case path == "/images/sha256:old1/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:old1"}`)
		case path == "/images/sha256:same2/json" || path == "/images/redis:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:same2"}`)
		case path == "/images/sha256:old3/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:old3"}`)
		case path == "/images/create":
			if pullDelay > 0 {
				time.Sleep(pullDelay)
			}
			fromImage := r.URL.Query().Get("fromImage")
			mu.Lock()
			switch {
			case strings.Contains(fromImage, "nginx"):
				pulled["nginx"] = true
			case strings.Contains(fromImage, "alpine"):
				pulled["alpine"] = true
			}
			mu.Unlock()
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case path == "/images/nginx:latest/json":
			mu.Lock()
			isPulled := pulled["nginx"]
			mu.Unlock()
			if isPulled {
				_, _ = fmt.Fprint(w, `{"Id":"sha256:new1"}`)
			} else {
				_, _ = fmt.Fprint(w, `{"Id":"sha256:old1"}`)
			}
		case path == "/images/alpine:latest/json":
			mu.Lock()
			isPulled := pulled["alpine"]
			mu.Unlock()
			if isPulled {
				_, _ = fmt.Fprint(w, `{"Id":"sha256:new3"}`)
			} else {
				_, _ = fmt.Fprint(w, `{"Id":"sha256:old3"}`)
			}
		case strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/update"):
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb9999"}`)
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHandleDockerBatchUpdate_Validation(t *testing.T) {
	s, _ := setupTestServer()
	defer s.Stop()

	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("app-%03d", i)
	}
	tooManyBody, _ := json.Marshal(dto.ContainerBatchUpdateRequest{Containers: tooMany})

	cases := []struct {
		name string
		body string
	}{
		{"empty body", ""},
		{"malformed json", "{not json"},
		{"unknown field", `{"containers":["app1"],"unknown":true}`},
		{"trailing data", `{"containers":["app1"]}{}`},
		{"missing containers field", `{"force":true}`},
		{"empty containers list", `{"containers":[]}`},
		{"more than 100 containers", string(tooManyBody)},
		{"invalid container ref path traversal", `{"containers":["app1","../escape"]}`},
		{"invalid container ref slash", `{"containers":["bad/name"]}`},
		{"invalid container ref empty element", `{"containers":["app1",""]}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			s.router.ServeHTTP(rr, req)

			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", rr.Code, rr.Body.String())
			}
			var resp dto.Response
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("failed to decode error response: %v", err)
			}
			if resp.Success {
				t.Fatalf("expected Success=false, got %+v", resp)
			}
		})
	}
}

func TestHandleDockerBatchUpdate_SuccessDedupContinueAndSingleRefresh(t *testing.T) {
	dockerSrv := newBatchUpdateFakeDockerEngine(t, 0)
	t.Setenv("DOCKER_HOST", dockerSrv.URL)

	ctx := &domain.Context{
		Hub:    domain.NewEventBus(16),
		Config: domain.Config{AllowUnauthenticatedWrites: true},
	}
	s := NewServer(ctx)
	defer s.Stop()

	var mu sync.Mutex
	var dockerRefreshes []string
	s.dynamic = &pr2FakeDynamic{onRefresh: func(name string) {
		mu.Lock()
		dockerRefreshes = append(dockerRefreshes, name)
		mu.Unlock()
	}}

	var updateRefreshCalls atomic.Int32
	s.dockerUpdatesRefreshFn = func(context.Context) (*dto.ContainerUpdatesResult, error) {
		updateRefreshCalls.Add(1)
		return &dto.ContainerUpdatesResult{TotalCount: 3, Timestamp: time.Now()}, nil
	}

	body := `{"containers":["app1","missing","app1","currentapp","app2","missing"],"force":false}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	s.router.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}

	var got dto.ContainerBulkUpdateResult
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("failed to decode ContainerBulkUpdateResult: %v", err)
	}
	if got.Succeeded != 2 || got.Failed != 1 || got.Skipped != 1 {
		t.Fatalf("counts = (succeeded=%d, failed=%d, skipped=%d), want (2, 1, 1); results=%+v",
			got.Succeeded, got.Failed, got.Skipped, got.Results)
	}
	if len(got.Results) != 4 {
		t.Fatalf("len(Results) = %d, want 4", len(got.Results))
	}
	gotNames := []string{
		got.Results[0].ContainerName,
		got.Results[1].ContainerName,
		got.Results[2].ContainerName,
		got.Results[3].ContainerName,
	}
	if !slices.Equal(gotNames, []string{"app1", "missing", "currentapp", "app2"}) {
		t.Fatalf("result order = %v, want [app1 missing currentapp app2]", gotNames)
	}

	// Verify ONE coalesced Docker refresh (not 4).
	mu.Lock()
	gotDockerRefreshes := slices.Clone(dockerRefreshes)
	mu.Unlock()
	if !slices.Equal(gotDockerRefreshes, []string{"docker", "docker_networks"}) {
		t.Fatalf("docker refreshes = %v, want [docker docker_networks]", gotDockerRefreshes)
	}

	// Verify ONE coalesced Docker updates refresh.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && updateRefreshCalls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if calls := updateRefreshCalls.Load(); calls != 1 {
		t.Fatalf("dockerUpdatesRefreshCalls = %d, want 1", calls)
	}
}

func TestHandleDockerBatchUpdate_ForceRecreateAndClearDeadlines(t *testing.T) {
	dockerSrv := newBatchUpdateFakeDockerEngine(t, 200*time.Millisecond)
	t.Setenv("DOCKER_HOST", dockerSrv.URL)

	ctx := &domain.Context{
		Hub:    domain.NewEventBus(16),
		Config: domain.Config{AllowUnauthenticatedWrites: true},
	}
	s := NewServer(ctx)
	defer s.Stop()
	s.dockerUpdatesRefreshFn = func(context.Context) (*dto.ContainerUpdatesResult, error) {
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
	resp, err := client.Post(
		"http://"+ln.Addr().String()+"/api/v1/docker/update",
		"application/json",
		strings.NewReader(`{"containers":["currentapp"],"force":true}`),
	)
	if err != nil {
		t.Fatalf("POST /api/v1/docker/update failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var got dto.ContainerBulkUpdateResult
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if got.Succeeded != 1 || got.Failed != 0 || got.Skipped != 0 {
		t.Fatalf("counts = (succeeded=%d, failed=%d, skipped=%d), want (1, 0, 0)", got.Succeeded, got.Failed, got.Skipped)
	}
	if len(got.Results) != 1 || !got.Results[0].Recreated {
		t.Fatalf("expected Recreated=true, got %+v", got.Results)
	}
}

func TestHandleDockerBatchUpdate_AuthAndWriteLock(t *testing.T) {
	dockerSrv := newBatchUpdateFakeDockerEngine(t, 0)
	t.Setenv("DOCKER_HOST", dockerSrv.URL)

	t.Run("network write lock rejects without API token", func(t *testing.T) {
		ctx := &domain.Context{
			Hub:    domain.NewEventBus(16),
			Config: domain.Config{AllowUnauthenticatedWrites: false},
		}
		s := NewServer(ctx)
		defer s.Stop()

		req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(`{"containers":["currentapp"]}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		s.router.ServeHTTP(rr, req)

		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (body=%s)", rr.Code, rr.Body.String())
		}
	})

	t.Run("requires valid bearer token when API_TOKEN is set", func(t *testing.T) {
		ctx := &domain.Context{
			Hub:    domain.NewEventBus(16),
			Config: domain.Config{APIToken: "test-batch-token-value"},
		}
		s := NewServer(ctx)
		defer s.Stop()
		s.dockerUpdatesRefreshFn = func(context.Context) (*dto.ContainerUpdatesResult, error) {
			return &dto.ContainerUpdatesResult{TotalCount: 1, Timestamp: time.Now()}, nil
		}

		// Missing bearer -> 401
		req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(`{"containers":["currentapp"]}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		s.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("missing token status = %d, want 401", rr.Code)
		}

		// Valid bearer -> 200
		req = httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(`{"containers":["currentapp"]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer test-batch-token-value")
		rr = httptest.NewRecorder()
		s.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("valid token status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
		}
	})
}

func TestHandleDockerBatchUpdate_SlowLorisBodyRespectsReadTimeout(t *testing.T) {
	ctx := &domain.Context{
		Hub:    domain.NewEventBus(16),
		Config: domain.Config{AllowUnauthenticatedWrites: true},
	}
	s := NewServer(ctx)
	defer s.Stop()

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

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	// Send headers claiming 100 bytes of body, then stall after 14 bytes.
	// ReadTimeout must terminate decoding rather than hanging indefinitely.
	_, err = fmt.Fprint(conn, "POST /api/v1/docker/update HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"containers\":")
	if err != nil {
		t.Fatal(err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 512)
	start := time.Now()
	n, readErr := conn.Read(buf)
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("slow-loris body took %v, expected ReadTimeout (~80ms) to abort", elapsed)
	}
	if n > 0 && !strings.Contains(string(buf[:n]), "400 Bad Request") {
		t.Fatalf("unexpected response for timed-out body: %q", string(buf[:n]))
	}
	if n == 0 && readErr == nil {
		t.Fatal("expected HTTP 400 or closed connection after ReadTimeout")
	}
}

func TestHandleDockerBatchUpdate_CanceledContextAndNilBody(t *testing.T) {
	s, _ := setupTestServer()
	defer s.Stop()

	t.Run("nil request body returns 400", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", nil)
		req.Body = nil
		rr := httptest.NewRecorder()
		s.handleDockerBatchUpdate(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("nil body status = %d, want 400 (body=%s)", rr.Code, rr.Body.String())
		}
	})

	t.Run("canceled context returns 408 cleanly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(`{"containers":["app1","app2"]}`)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		s.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusRequestTimeout {
			t.Fatalf("canceled request status = %d, want 408 (body=%s)", rr.Code, rr.Body.String())
		}
	})

	t.Run("deadline exceeded context returns 504 cleanly", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(`{"containers":["app1","app2"]}`)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		s.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusGatewayTimeout {
			t.Fatalf("deadline exceeded status = %d, want 504 (body=%s)", rr.Code, rr.Body.String())
		}
	})

	t.Run("non-context controller error maps to HTTP status cleanly", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(`{"containers":["app1"]}`)).
			WithContext(customErrContext{Context: context.Background(), err: errors.New("unexpected controller error")})
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		s.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusInternalServerError {
			t.Fatalf("unexpected error status = %d, want 500 (body=%s)", rr.Code, rr.Body.String())
		}
	})
}

func TestHandleDockerBatchUpdate_CanceledAfterPartialWorkTriggersRefresh(t *testing.T) {
	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()

	dockerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(r.URL.Path, "/v1.56")
		switch {
		case path == "/_ping":
			w.Header().Set("API-Version", "1.56")
		case path == "/containers/app1/json":
			_, _ = fmt.Fprint(w, `{"Id":"aaaaaaaaaaaa0001","Name":"/app1","Image":"sha256:same","Config":{"Image":"redis:latest"},"State":{"Running":false},"HostConfig":{"RestartPolicy":{"Name":"no"}}}`)
		case path == "/containers/app2/json":
			// Cancel client request after container 1 has already been recreated.
			cancelReq()
			w.WriteHeader(http.StatusRequestTimeout)
		case path == "/images/sha256:same/json" || path == "/images/redis:latest/json":
			_, _ = fmt.Fprint(w, `{"Id":"sha256:same"}`)
		case path == "/images/create":
			_, _ = fmt.Fprintln(w, `{"status":"pulled"}`)
		case strings.HasSuffix(path, "/rename") || strings.HasSuffix(path, "/update"):
			_, _ = fmt.Fprint(w, `{"Warnings":[]}`)
		case path == "/containers/create":
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"Id":"bbbbbbbbbbbb9999"}`)
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/containers/"):
			w.WriteHeader(http.StatusNoContent)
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

	var mu sync.Mutex
	var dockerRefreshes []string
	s.dynamic = &pr2FakeDynamic{onRefresh: func(name string) {
		mu.Lock()
		dockerRefreshes = append(dockerRefreshes, name)
		mu.Unlock()
	}}

	var updateRefreshCalls atomic.Int32
	s.dockerUpdatesRefreshFn = func(context.Context) (*dto.ContainerUpdatesResult, error) {
		updateRefreshCalls.Add(1)
		return &dto.ContainerUpdatesResult{TotalCount: 2, Timestamp: time.Now()}, nil
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(`{"containers":["app1","app2"],"force":true}`)).WithContext(reqCtx)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	s.router.ServeHTTP(rr, req)

	if rr.Code != http.StatusRequestTimeout {
		t.Fatalf("status = %d, want 408 (body=%s)", rr.Code, rr.Body.String())
	}

	mu.Lock()
	gotDockerRefreshes := slices.Clone(dockerRefreshes)
	mu.Unlock()
	if !slices.Equal(gotDockerRefreshes, []string{"docker", "docker_networks"}) {
		t.Fatalf("partial cancel must still trigger docker refreshes, got %v", gotDockerRefreshes)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && updateRefreshCalls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if calls := updateRefreshCalls.Load(); calls != 1 {
		t.Fatalf("dockerUpdatesRefreshCalls = %d, want 1 after partial cancel", calls)
	}
}

func TestDecodeStrictJSON_MaxBytesBoundaryAndTrailingData(t *testing.T) {
	t.Run("valid JSON padded with spaces to 1 MiB plus trailing JSON is rejected with 413", func(t *testing.T) {
		prefix := `{"containers":["app1"]}`
		padLen := int(maxStrictJSONBodyBytes) - len(prefix)
		body := prefix + strings.Repeat(" ", padLen) + `{"trailing":true}`

		req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(body))
		rr := httptest.NewRecorder()
		var dst dto.ContainerBatchUpdateRequest
		if ok := decodeStrictJSON(rr, req, &dst); ok {
			t.Fatal("decodeStrictJSON unexpectedly accepted payload with trailing JSON past 1 MiB boundary")
		}
		if rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413 (body=%s)", rr.Code, rr.Body.String())
		}
	})

	t.Run("oversized single JSON object exceeding 1 MiB is rejected with 413", func(t *testing.T) {
		body := `{"containers":["` + strings.Repeat("a", int(maxStrictJSONBodyBytes)+32) + `"]}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(body))
		rr := httptest.NewRecorder()
		var dst dto.ContainerBatchUpdateRequest
		if ok := decodeStrictJSON(rr, req, &dst); ok {
			t.Fatal("decodeStrictJSON unexpectedly accepted oversized JSON object")
		}
		if rr.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413 (body=%s)", rr.Code, rr.Body.String())
		}
	})

	t.Run("valid JSON padded to exact 1 MiB limit without trailing data succeeds", func(t *testing.T) {
		prefix := `{"containers":["app1"]}`
		padLen := int(maxStrictJSONBodyBytes) - len(prefix)
		body := prefix + strings.Repeat(" ", padLen)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/update", strings.NewReader(body))
		rr := httptest.NewRecorder()
		var dst dto.ContainerBatchUpdateRequest
		if ok := decodeStrictJSON(rr, req, &dst); !ok {
			t.Fatalf("decodeStrictJSON rejected exact 1 MiB body: status=%d body=%s", rr.Code, rr.Body.String())
		}
		if !slices.Equal(dst.Containers, []string{"app1"}) {
			t.Fatalf("decoded containers = %v, want [app1]", dst.Containers)
		}
	})
}
