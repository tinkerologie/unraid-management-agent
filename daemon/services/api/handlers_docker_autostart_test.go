package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/communityapps"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/internal/communityappstest"
)

type apiAutostartDockerEngine struct {
	containers map[string]struct {
		id   string
		name string
	}
}

func newAPIAutostartDockerEngine() *apiAutostartDockerEngine {
	e := &apiAutostartDockerEngine{
		containers: make(map[string]struct {
			id   string
			name string
		}),
	}
	add := func(id, name string) {
		entry := struct {
			id   string
			name string
		}{id: id, name: name}
		e.containers[name] = entry
		e.containers[id] = entry
		if len(id) >= 12 {
			e.containers[id[:12]] = entry
		}
	}
	add("1111111111111111111111111111111111111111111111111111111111111111", "plex")
	add("2222222222222222222222222222222222222222222222222222222222222222", "sonarr")
	add("3333333333333333333333333333333333333333333333333333333333333333", "radarr")
	return e
}

func (e *apiAutostartDockerEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/_ping") {
		w.Header().Set("API-Version", "1.48")
		_, _ = w.Write([]byte(`"OK"`))
		return
	}
	if strings.HasSuffix(r.URL.Path, "/json") && strings.Contains(r.URL.Path, "/containers/") {
		idx := strings.Index(r.URL.Path, "/containers/")
		ref := strings.TrimSuffix(r.URL.Path[idx+len("/containers/"):], "/json")
		if c, ok := e.containers[ref]; ok {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":   c.id,
				"Name": "/" + c.name,
				"State": map[string]any{
					"Status":    "running",
					"Running":   true,
					"StartedAt": "2026-05-01T00:00:00Z",
				},
				"Config": map[string]any{
					"Image": "example/" + c.name + ":latest",
				},
				"HostConfig": map[string]any{},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "No such container: " + ref})
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func setupAutostartAPIEnv(t *testing.T) (string, *Server, *[]string) {
	t.Helper()
	dockerSrv := httptest.NewServer(newAPIAutostartDockerEngine())
	t.Cleanup(dockerSrv.Close)
	t.Setenv("DOCKER_HOST", dockerSrv.URL)

	autostartPath := filepath.Join(t.TempDir(), "unraid-autostart")
	t.Cleanup(controllers.SetDockerAutostartFile(autostartPath))
	t.Cleanup(collectors.SetDockerAutostartFile(autostartPath))

	server, _ := setupTestServer()
	var refreshed []string
	server.dynamic = &pr2FakeDynamic{onRefresh: func(name string) {
		refreshed = append(refreshed, name)
	}}
	return autostartPath, server, &refreshed
}

func TestHandleDockerAutostart_SingleWithWaitAndRefresh(t *testing.T) {
	path, server, refreshed := setupAutostartAPIEnv(t)

	// Enable with wait_seconds=30 using container name
	req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/plex/autostart", strings.NewReader(`{"enabled":true,"wait_seconds":30}`))
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("enable with wait status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
	got, _ := os.ReadFile(path)
	if string(got) != "plex 30\n" {
		t.Fatalf("file = %q, want %q", string(got), "plex 30\n")
	}
	if !slices.Equal(*refreshed, []string{"docker", "docker_networks"}) {
		t.Fatalf("refreshed = %v, want [docker docker_networks]", *refreshed)
	}

	// Enable again omitting wait_seconds preserves wait=30
	req = httptest.NewRequest(http.MethodPost, "/api/v1/docker/111111111111/autostart", strings.NewReader(`{"enabled":true}`))
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("preserve wait status = %d: %s", rr.Code, rr.Body.String())
	}
	got, _ = os.ReadFile(path)
	if string(got) != "plex 30\n" {
		t.Fatalf("wait delay was not preserved: %q", string(got))
	}

	// Passing wait_seconds=0 clears wait delay
	req = httptest.NewRequest(http.MethodPost, "/api/v1/docker/plex/autostart", strings.NewReader(`{"enabled":true,"wait_seconds":0}`))
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("clear wait status = %d: %s", rr.Code, rr.Body.String())
	}
	got, _ = os.ReadFile(path)
	if string(got) != "plex\n" {
		t.Fatalf("wait delay was not cleared: %q", string(got))
	}

	// Out-of-range wait_seconds -> 400
	for _, body := range []string{
		`{"enabled":true,"wait_seconds":-1}`,
		`{"enabled":true,"wait_seconds":3601}`,
		`{"enabled":true,"unknown_field":1}`,
		`{"enabled":true}{}`,
	} {
		req = httptest.NewRequest(http.MethodPost, "/api/v1/docker/plex/autostart", strings.NewReader(body))
		rr = httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("body %s: status = %d, want 400: %s", body, rr.Code, rr.Body.String())
		}
	}

	// Unknown container -> 404
	req = httptest.NewRequest(http.MethodPost, "/api/v1/docker/nonexistent/autostart", strings.NewReader(`{"enabled":true}`))
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown container status = %d, want 404: %s", rr.Code, rr.Body.String())
	}

	// Invalid container ref -> 400
	req = httptest.NewRequest(http.MethodPost, "/api/v1/docker/..bad/autostart", strings.NewReader(`{"enabled":true}`))
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid ref status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
}

func TestHandleDockerAutostartOrder_PUT(t *testing.T) {
	path, server, refreshed := setupAutostartAPIEnv(t)

	// Valid batch PUT writes exact order and triggers refresh
	body := `{"containers":[{"id":"333333333333","auto_start":true,"wait_seconds":25},{"id":"sonarr","auto_start":false},{"id":"plex","auto_start":true}]}`
	req := httptest.NewRequest(http.MethodPut, "/api/v1/docker/autostart", strings.NewReader(body))
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT /docker/autostart status = %d, want 200: %s", rr.Code, rr.Body.String())
	}

	var envelope struct {
		Success bool                           `json:"success"`
		Message string                         `json:"message"`
		Data    dto.DockerAutostartOrderResult `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !envelope.Success || envelope.Data.EnabledCount != 2 || envelope.Data.FileRemoved {
		t.Fatalf("unexpected response envelope: %+v", envelope)
	}
	if len(envelope.Data.Containers) != 3 ||
		envelope.Data.Containers[0].ContainerName != "radarr" || envelope.Data.Containers[0].AutoStartOrder != 1 || envelope.Data.Containers[0].AutoStartWait != 25 ||
		envelope.Data.Containers[2].ContainerName != "plex" || envelope.Data.Containers[2].AutoStartOrder != 2 || envelope.Data.Containers[2].AutoStartWait != 0 {
		t.Fatalf("unexpected applied containers: %+v", envelope.Data.Containers)
	}

	got, _ := os.ReadFile(path)
	if string(got) != "radarr 25\nplex\n" {
		t.Fatalf("file = %q, want %q", string(got), "radarr 25\nplex\n")
	}
	if !slices.Equal(*refreshed, []string{"docker", "docker_networks"}) {
		t.Fatalf("refreshed = %v, want [docker docker_networks]", *refreshed)
	}

	// Validation errors -> 400 and file untouched
	for _, badBody := range []string{
		`{}`,
		`{"containers":[{"id":"","auto_start":true}]}`,
		`{"containers":[{"id":"plex","auto_start":true},{"id":"111111111111","auto_start":true}]}`,
		`{"containers":[{"id":"plex","auto_start":true,"wait_seconds":3601}]}`,
		`{"containers":[{"id":"plex","auto_start":true}],"extra":1}`,
		`{"containers":[]}{}`,
	} {
		req = httptest.NewRequest(http.MethodPut, "/api/v1/docker/autostart", strings.NewReader(badBody))
		rr = httptest.NewRecorder()
		server.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("bad body %s: status = %d, want 400: %s", badBody, rr.Code, rr.Body.String())
		}
	}

	// Unknown container -> 404 and file untouched
	req = httptest.NewRequest(http.MethodPut, "/api/v1/docker/autostart", strings.NewReader(`{"containers":[{"id":"plex","auto_start":true},{"id":"ghost","auto_start":true}]}`))
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown container status = %d, want 404: %s", rr.Code, rr.Body.String())
	}
	got, _ = os.ReadFile(path)
	if string(got) != "radarr 25\nplex\n" {
		t.Fatalf("file modified after errors: %q", string(got))
	}

	// Zero enabled entries removes autostart file cleanly
	req = httptest.NewRequest(http.MethodPut, "/api/v1/docker/autostart", strings.NewReader(`{"containers":[{"id":"plex","auto_start":false}]}`))
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("clear autostart status = %d, want 200: %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected file removed, stat err = %v", err)
	}
}

func TestHandleDockerAutostart_AuthAndWriteLock(t *testing.T) {
	dockerSrv := httptest.NewServer(newAPIAutostartDockerEngine())
	t.Cleanup(dockerSrv.Close)
	t.Setenv("DOCKER_HOST", dockerSrv.URL)

	autostartPath := filepath.Join(t.TempDir(), "unraid-autostart")
	t.Cleanup(controllers.SetDockerAutostartFile(autostartPath))
	t.Cleanup(collectors.SetDockerAutostartFile(autostartPath))

	const token = "test-secret-token-for-autostart" // pragma: allowlist secret

	t.Run("network write lock blocks unauthenticated POST and PUT with 403", func(t *testing.T) {
		srv := NewServer(&domain.Context{Hub: domain.NewEventBus(10)})
		t.Cleanup(srv.Stop)

		for _, tc := range []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/api/v1/docker/plex/autostart", `{"enabled":true}`},
			{http.MethodPut, "/api/v1/docker/autostart", `{"containers":[{"id":"plex","auto_start":true}]}`},
		} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			rr := httptest.NewRecorder()
			srv.router.ServeHTTP(rr, req)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("%s %s: status = %d, want 403: %s", tc.method, tc.path, rr.Code, rr.Body.String())
			}
		}
	})

	t.Run("API token enforces 401 without Bearer and allows valid Bearer", func(t *testing.T) {
		srv := NewServer(&domain.Context{
			Hub:    domain.NewEventBus(10),
			Config: domain.Config{APIToken: token},
		})
		t.Cleanup(srv.Stop)

		// Without token -> 401
		req := httptest.NewRequest(http.MethodPut, "/api/v1/docker/autostart", strings.NewReader(`{"containers":[{"id":"plex","auto_start":true}]}`))
		rr := httptest.NewRecorder()
		srv.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("PUT without token status = %d, want 401", rr.Code)
		}

		// With token -> 200
		req = httptest.NewRequest(http.MethodPut, "/api/v1/docker/autostart", strings.NewReader(`{"containers":[{"id":"plex","auto_start":true,"wait_seconds":10}]}`))
		req.Header.Set("Authorization", "Bearer "+token)
		rr = httptest.NewRecorder()
		srv.router.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("PUT with token status = %d, want 200: %s", rr.Code, rr.Body.String())
		}
	})
}

func TestDockerDetailInspectFallbackPopulatesAutostart(t *testing.T) {
	path, server, _ := setupAutostartAPIEnv(t)
	server.dynamic = nil
	server.SetCommunityAppsService(communityapps.NewService(nil, communityapps.ServiceOptions{HostRoot: t.TempDir()}))
	if err := os.WriteFile(path, []byte("sonarr\nplex 25\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Use a local Unix Docker socket so live.local is true and host autostart metadata is read.
	communityappstest.UseDockerInspectEngine(t, map[string]string{
		"plex": `{"Id":"1111111111111111111111111111111111111111111111111111111111111111","Name":"/plex","State":{"Status":"running","Running":true,"StartedAt":"2026-05-01T00:00:00Z"},"Config":{"Image":"example/plex:latest"},"HostConfig":{}}`,
	})

	// Empty cache forces liveDockerContainer to use DockerContainerInfoFromInspect fallback.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/docker/plex", nil)
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /docker/plex status = %d: %s", rr.Code, rr.Body.String())
	}

	var detail dto.ContainerDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal detail: %v", err)
	}
	if !detail.AutoStart || detail.AutoStartOrder != 2 || detail.AutoStartWait != 25 {
		t.Fatalf("expected autostart metadata on inspect fallback, got %+v", detail.ContainerInfo)
	}
}

func TestDockerAutostartWebSocketBroadcast(t *testing.T) {
	hub := domain.NewEventBus(10)
	server := NewServer(&domain.Context{
		Hub:    hub,
		Config: domain.Config{AllowUnauthenticatedWrites: true},
	})
	t.Cleanup(server.Stop)

	cancel := startSubscribeToEvents(t, server)
	defer cancel()

	wsCtx, wsCancel := context.WithCancel(context.Background())
	wsDone := make(chan struct{})
	go func() {
		server.wsHub.Run(wsCtx)
		close(wsDone)
	}()
	var broadcastReady sync.WaitGroup
	broadcastReady.Add(1)
	go server.broadcastEvents(wsCtx, &broadcastReady)
	broadcastReady.Wait()
	t.Cleanup(func() {
		wsCancel()
		<-wsDone
	})

	ts := httptest.NewServer(server.router)
	t.Cleanup(ts.Close)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Wait briefly for client registration in WSHub.
	eventually(t, func() bool {
		return server.wsHub.ClientCount() > 0
	})

	domain.Publish(hub, constants.TopicContainerListUpdate, []*dto.ContainerInfo{
		{ID: "111111111111", Name: "plex", State: "running", AutoStart: true, AutoStartOrder: 1, AutoStartWait: 30, Timestamp: time.Now()},
	})

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read ws message: %v", err)
	}
	var ev struct {
		Event string           `json:"event"`
		Data  []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(msg, &ev); err != nil {
		t.Fatalf("unmarshal ws event: %v (%s)", err, string(msg))
	}
	if ev.Event != "container_list_update" || len(ev.Data) != 1 {
		t.Fatalf("unexpected ws event: %+v", ev)
	}
	if ev.Data[0]["auto_start"] != true || ev.Data[0]["auto_start_order"] != float64(1) || ev.Data[0]["auto_start_wait"] != float64(30) {
		t.Fatalf("missing autostart fields in ws broadcast: %v", ev.Data[0])
	}
}

func TestTriggerDockerRefresh_ManualModeUsesCollectorManager(t *testing.T) {
	cm := &fakeManualTriggerManager{mockCollectorManager: newMockCollectorManager()}
	srv := NewServerWithCollectorManager(&domain.Context{
		Config: domain.Config{WebSocketDisabled: true},
		Hub:    domain.NewEventBus(10),
	}, cm)
	t.Cleanup(srv.Stop)

	srv.TriggerDockerRefresh()

	cm.mu.Lock()
	defer cm.mu.Unlock()
	if !slices.Equal(cm.triggered, []string{"docker", "docker_networks"}) {
		t.Fatalf("triggered = %v, want [docker docker_networks]", cm.triggered)
	}
}
