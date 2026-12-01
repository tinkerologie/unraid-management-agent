package api

import (
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/communityapps"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/internal/communityappstest"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/scheduler"
)

type pr2FakeDynamic struct {
	onRefresh func(string)
}

func (f *pr2FakeDynamic) Dynamic() bool             { return true }
func (f *pr2FakeDynamic) Demand() *scheduler.Demand { return nil }
func (f *pr2FakeDynamic) RequestRefresh(name string) (<-chan error, bool) {
	if f.onRefresh != nil {
		f.onRefresh(name)
	}
	ch := make(chan error, 1)
	close(ch)
	return ch, true
}

func encodeFrame(stream byte, line string) []byte {
	hdr := make([]byte, 8)
	hdr[0] = stream
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(line)))
	return append(hdr, []byte(line)...)
}

type pr2DockerEngine struct {
	apiVersion      string
	attachConnected bool
}

func (e *pr2DockerEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/_ping"):
		_ = json.NewEncoder(w).Encode("OK")
	case strings.HasSuffix(r.URL.Path, "/version"):
		_ = json.NewEncoder(w).Encode(map[string]any{"ApiVersion": e.apiVersion})
	case strings.HasSuffix(r.URL.Path, "/containers/app/logs"), strings.HasSuffix(r.URL.Path, "/containers/1111111111111111111111111111111111111111111111111111111111111111/logs"):
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(encodeFrame(1, "2026-05-01T10:00:01Z alpha one\n"))
		_, _ = w.Write(encodeFrame(1, "2026-05-01T10:00:02Z alpha two\n"))
		_, _ = w.Write(encodeFrame(1, "2026-05-01T10:00:03Z beta three\n"))
	case strings.HasSuffix(r.URL.Path, "/containers/app/json"), strings.Contains(r.URL.Path, "/containers/1111111111111111111111111111111111111111111111111111111111111111/json"):
		nets := map[string]any{
			"br0": map[string]any{"NetworkID": "net-br0", "IPAddress": "192.168.1.10"},
		}
		if e.attachConnected {
			nets["proxynet"] = map[string]any{"NetworkID": "net-proxy", "IPAddress": "172.18.0.5", "GwPriority": -1}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":   "1111111111111111111111111111111111111111111111111111111111111111",
			"Name": "/app",
			"State": map[string]any{
				"Status":    "running",
				"Running":   true,
				"StartedAt": "2026-05-01T00:00:00Z",
			},
			"Config": map[string]any{
				"Image": "example/app:latest",
				"Labels": map[string]string{
					"com.docker.compose.project":              "media",
					"com.docker.compose.service":              "app",
					"com.docker.compose.project.working_dir":  "/stacks/media",
					"com.docker.compose.project.config_files": "/stacks/media/compose.yaml",
				},
			},
			"NetworkSettings": map[string]any{"Networks": nets},
		})
	case strings.HasSuffix(r.URL.Path, "/networks/proxynet/connect"), strings.HasSuffix(r.URL.Path, "/networks/net-proxy/connect"):
		e.attachConnected = true
		w.WriteHeader(http.StatusOK)
	case strings.HasSuffix(r.URL.Path, "/networks/proxynet"), strings.HasSuffix(r.URL.Path, "/networks/net-proxy"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "net-proxy", "Name": "proxynet"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestHandleDockerLogsWindowAndErrors(t *testing.T) {
	server, _ := setupTestServer()
	engine := &pr2DockerEngine{apiVersion: "1.48"}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	// Invalid container ref
	req := httptest.NewRequest(http.MethodGet, "/api/v1/docker/..bad/logs?limit=2", nil)
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}

	// Invalid limit query param
	req = httptest.NewRequest(http.MethodGet, "/api/v1/docker/app/logs?limit=notint", nil)
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid limit, got %d: %s", rr.Code, rr.Body.String())
	}

	// Windowed query with contains and limit
	req = httptest.NewRequest(http.MethodGet, "/api/v1/docker/app/logs?contains=alpha&limit=1", nil)
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var out dto.ContainerLogs
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Truncated || out.NextCursor == "" || out.LineCount != 1 || out.Logs != "alpha one\n" {
		t.Fatalf("unexpected windowed logs response: %+v", out)
	}

	// Page 2 using next_cursor
	req = httptest.NewRequest(http.MethodGet, "/api/v1/docker/app/logs?contains=alpha&limit=1&cursor="+out.NextCursor, nil)
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 on cursor page, got %d: %s", rr.Code, rr.Body.String())
	}
	var page2 dto.ContainerLogs
	if err := json.Unmarshal(rr.Body.Bytes(), &page2); err != nil {
		t.Fatal(err)
	}
	if page2.Truncated || page2.NextCursor != "" || page2.Logs != "alpha two\n" {
		t.Fatalf("unexpected page2 response: %+v", page2)
	}

	// Bad timestamp -> 400
	req = httptest.NewRequest(http.MethodGet, "/api/v1/docker/app/logs?until=badts", nil)
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid until, got %d", rr.Code)
	}
}

func TestHandleDockerAttachNetworkAndTriggerRefresh(t *testing.T) {
	server, _ := setupTestServer()
	server.TriggerDockerRefresh() // nil-dynamic safe

	var refreshed []string
	server.dynamic = &pr2FakeDynamic{onRefresh: func(name string) {
		refreshed = append(refreshed, name)
	}}
	server.TriggerDockerRefresh()
	if !slices.Equal(refreshed, []string{"docker", "docker_networks"}) {
		t.Fatalf("TriggerDockerRefresh requested %v, want [docker docker_networks]", refreshed)
	}
	server.dynamic = nil

	engine := &pr2DockerEngine{apiVersion: "1.48"}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", srv.URL)

	// Missing confirm -> 400
	req := httptest.NewRequest(http.MethodPost, "/api/v1/docker/app/networks/attach", strings.NewReader(`{"network":"proxynet","gw_priority":-1,"confirm":false}`))
	rr := httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when confirm=false, got %d: %s", rr.Code, rr.Body.String())
	}

	// Unknown JSON field -> 400 fail-closed
	req = httptest.NewRequest(http.MethodPost, "/api/v1/docker/app/networks/attach", strings.NewReader(`{"network":"proxynet","confirm":true,"extra":1}`))
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown JSON field, got %d", rr.Code)
	}

	// Trailing JSON tokens -> 400
	req = httptest.NewRequest(http.MethodPost, "/api/v1/docker/app/networks/attach", strings.NewReader(`{"network":"proxynet","confirm":true}{}`))
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on trailing JSON, got %d", rr.Code)
	}

	// Unsupported API version for nonzero gw_priority -> 400
	engine.apiVersion = "1.47"
	req = httptest.NewRequest(http.MethodPost, "/api/v1/docker/app/networks/attach", strings.NewReader(`{"network":"proxynet","gw_priority":-1,"confirm":true}`))
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unsupported engine API 1.47, got %d: %s", rr.Code, rr.Body.String())
	}

	// Supported API 1.48 -> 200
	engine.apiVersion = "1.48"
	req = httptest.NewRequest(http.MethodPost, "/api/v1/docker/app/networks/attach", strings.NewReader(`{"network":"proxynet","gw_priority":-1,"confirm":true}`))
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var respEnvelope struct {
		Success bool                             `json:"success"`
		Message string                           `json:"message"`
		Data    dto.ContainerNetworkAttachResult `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &respEnvelope); err != nil {
		t.Fatal(err)
	}
	if !respEnvelope.Success || respEnvelope.Data.NetworkName != "proxynet" || respEnvelope.Data.GwPriority != -1 || !slices.Equal(respEnvelope.Data.PreservedNetworks, []string{"br0"}) {
		t.Fatalf("unexpected attach response: %+v", respEnvelope)
	}

	// Repeat attach -> 409 Conflict
	req = httptest.NewRequest(http.MethodPost, "/api/v1/docker/app/networks/attach", strings.NewReader(`{"network":"proxynet","confirm":true}`))
	rr = httptest.NewRecorder()
	server.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 when already attached, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestDockerDetailOverlaysComposeMetadata(t *testing.T) {
	server, _ := setupTestServer()
	server.SetCommunityAppsService(communityapps.NewService(nil, communityapps.ServiceOptions{HostRoot: t.TempDir()}))
	communityappstest.UseDockerInspectEngine(t, map[string]string{
		"plex": `{
			"Id":"1111111111111111111111111111111111111111111111111111111111111111",
			"Name":"/plex",
			"State":{"Status":"running","Running":true,"StartedAt":"2026-11-18T00:00:00Z"},
			"Config":{"Image":"plexinc/pms-docker:latest","Labels":{"com.docker.compose.project":"media","com.docker.compose.service":"plex"}},
			"HostConfig":{}
		}`,
	})
	cache := []dto.ContainerInfo{{ID: "111111111111", FullID: "1111111111111111111111111111111111111111111111111111111111111111", Name: "plex", State: "running"}}
	server.dockerCache.Store(&cache)

	rr := dockerDetailRequest(server, "plex")
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	var out dto.ContainerDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.ComposeProject != "media" || out.ComposeService != "plex" {
		t.Fatalf("expected overlaid Compose fields on cached ContainerDetail, got %+v", out)
	}
}
