package mcp

import (
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
)

func mcpLogFrame(stream byte, payload string) []byte {
	hdr := make([]byte, 8)
	hdr[0] = stream
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload)))
	return append(hdr, []byte(payload)...)
}

type mcpDockerPR2Engine struct {
	apiVersion string
	attached   bool
}

func (e *mcpDockerPR2Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/_ping"):
		_ = json.NewEncoder(w).Encode("OK")
	case strings.HasSuffix(r.URL.Path, "/version"):
		_ = json.NewEncoder(w).Encode(map[string]any{"ApiVersion": e.apiVersion})
	case strings.HasSuffix(r.URL.Path, "/containers/plex/logs"), strings.HasSuffix(r.URL.Path, "/containers/1111111111111111111111111111111111111111111111111111111111111111/logs"):
		_, _ = w.Write(mcpLogFrame(1, "2026-05-01T10:00:01Z hit one\n"))
		_, _ = w.Write(mcpLogFrame(1, "2026-05-01T10:00:02Z hit two\n"))
	case strings.HasSuffix(r.URL.Path, "/containers/plex/json"), strings.HasSuffix(r.URL.Path, "/containers/1111111111111111111111111111111111111111111111111111111111111111/json"):
		nets := map[string]any{
			"br0": map[string]any{"NetworkID": "net-br0", "IPAddress": "192.168.1.50"},
		}
		if e.attached {
			nets["proxynet"] = map[string]any{"NetworkID": "net-proxy", "IPAddress": "172.18.0.2", "GwPriority": -1}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":    "1111111111111111111111111111111111111111111111111111111111111111",
			"Name":  "/plex",
			"State": map[string]any{"Status": "running", "Running": true, "StartedAt": "2026-05-01T00:00:00Z"},
			"Config": map[string]any{
				"Image":      "plexinc/pms-docker:latest",
				"Env":        []string{"TZ=UTC", "API_TOKEN=secret-abc", "EMPTY=", "UNSET"}, // pragma: allowlist secret
				"Labels":     map[string]string{"com.docker.compose.project": "media", "com.docker.compose.service": "plex"},
				"WorkingDir": "/config",
			},
			"NetworkSettings": map[string]any{"Networks": nets},
		})
	case strings.HasSuffix(r.URL.Path, "/networks/proxynet/connect"), strings.HasSuffix(r.URL.Path, "/networks/net-proxy/connect"):
		e.attached = true
		w.WriteHeader(http.StatusOK)
	case strings.HasSuffix(r.URL.Path, "/networks/proxynet"), strings.HasSuffix(r.URL.Path, "/networks/net-proxy"):
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": "net-proxy", "Name": "proxynet"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestMCPListContainersComposeFilteringAndGrouping(t *testing.T) {
	mockCache := &MockCacheProvider{}
	mockCache.containers = []dto.ContainerInfo{
		{ID: "1", Name: "media-plex", State: "running", ComposeProject: "media", ComposeService: "plex"},
		{ID: "2", Name: "media-unmanaged", State: "stopped"},
	}
	server := NewServer(&domain.Context{}, mockCache)
	if err := server.Initialize(); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	// Exact project filter
	_, filteredText := callToolJSON(t, cs, "list_containers", map[string]any{"compose_project": "media"})
	var filtered []dto.ContainerInfo
	if err := json.Unmarshal([]byte(filteredText), &filtered); err != nil {
		t.Fatalf("unmarshal filtered: %v (%s)", err, filteredText)
	}
	if len(filtered) != 1 || filtered[0].Name != "media-plex" {
		t.Fatalf("unexpected compose_project filter output: %+v", filtered)
	}

	// Group by Compose
	_, groupedText := callToolJSON(t, cs, "list_containers", map[string]any{"group_by_compose": true})
	var grouped dto.ComposeProjectListResponse
	if err := json.Unmarshal([]byte(groupedText), &grouped); err != nil {
		t.Fatalf("unmarshal grouped: %v (%s)", err, groupedText)
	}
	if len(grouped.Projects) != 1 || grouped.Projects[0].Project != "media" || len(grouped.Standalone) != 1 || grouped.Standalone[0].Name != "media-unmanaged" {
		t.Fatalf("unexpected group_by_compose output: %+v", grouped)
	}

	// Dedicated list_compose_projects tool
	_, projectsText := callToolJSON(t, cs, "list_compose_projects", nil)
	var projectsResp dto.ComposeProjectsResponse
	if err := json.Unmarshal([]byte(projectsText), &projectsResp); err != nil {
		t.Fatalf("unmarshal list_compose_projects: %v (%s)", err, projectsText)
	}
	if projectsResp.ProjectCount != 1 || projectsResp.StandaloneCount != 1 {
		t.Fatalf("unexpected list_compose_projects counts: %+v", projectsResp)
	}
}

func TestMCPContainerConfigLogsWindowAndWriteTools(t *testing.T) {
	engine := &mcpDockerPR2Engine{apiVersion: "1.48"}
	dockerSrv := httptest.NewServer(engine)
	t.Cleanup(dockerSrv.Close)
	t.Setenv("DOCKER_HOST", dockerSrv.URL)

	ctx := &domain.Context{}
	apiSrv := api.NewServer(ctx)
	t.Cleanup(func() { apiSrv.Stop() })
	server := NewServer(ctx, apiSrv) // write tools enabled
	if err := server.Initialize(); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	// get_container_config redacted by default vs include_secrets=true // pragma: allowlist secret
	_, redactedText := callToolJSON(t, cs, "get_container_config", map[string]any{"container_id": "plex"})
	var cfg dto.ContainerConfigInfo
	if err := json.Unmarshal([]byte(redactedText), &cfg); err != nil {
		t.Fatalf("unmarshal config: %v (%s)", err, redactedText)
	}
	if !cfg.EnvRedacted || cfg.Env[1].Value == nil || *cfg.Env[1].Value != "[REDACTED]" {
		t.Fatalf("expected API_TOKEN redacted by default: %+v", cfg.Env)
	}
	_, rawText := callToolJSON(t, cs, "get_container_config", map[string]any{"container_id": "plex", "include_secrets": true})
	if err := json.Unmarshal([]byte(rawText), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.EnvRedacted || cfg.Env[1].Value == nil || *cfg.Env[1].Value != "secret-abc" {
		t.Fatalf("expected raw secret when include_secrets=true: %+v", cfg.Env) // pragma: allowlist secret
	}

	// get_container_logs window mode
	_, logText := callToolJSON(t, cs, "get_container_logs", map[string]any{
		"container_id": "plex",
		"limit":        1,
		"contains":     "hit",
	})
	var logs dto.ContainerLogs
	if err := json.Unmarshal([]byte(logText), &logs); err != nil {
		t.Fatalf("unmarshal window logs: %v (%s)", err, logText)
	}
	if !logs.Truncated || logs.NextCursor == "" || logs.LineCount != 1 {
		t.Fatalf("unexpected window logs response: %+v", logs)
	}

	// docker_compose_recreate requires confirm=true and fails cleanly without config_files label
	_, noConfirm := callToolJSON(t, cs, "docker_compose_recreate", map[string]any{"container_id": "plex", "confirm": false})
	if !strings.Contains(noConfirm, "confirm=true") {
		t.Fatalf("expected confirm guardrail message, got %q", noConfirm)
	}
	_, missingFiles := callToolJSON(t, cs, "docker_compose_recreate", map[string]any{"container_id": "plex", "confirm": true})
	if !strings.Contains(missingFiles, "com.docker.compose.project.config_files") {
		t.Fatalf("expected missing config_files error, got %q", missingFiles)
	}

	// attach_container_network requires confirm=true, enforces API version gate, and succeeds on 1.48
	_, netNoConfirm := callToolJSON(t, cs, "attach_container_network", map[string]any{"container_id": "plex", "network": "proxynet", "confirm": false})
	if !strings.Contains(netNoConfirm, "confirm=true") {
		t.Fatalf("expected confirm guardrail message, got %q", netNoConfirm)
	}
	engine.apiVersion = "1.47"
	_, versionFail := callToolJSON(t, cs, "attach_container_network", map[string]any{
		"container_id": "plex",
		"network":      "proxynet",
		"gw_priority":  -1,
		"confirm":      true,
	})
	if !strings.Contains(versionFail, "1.48") {
		t.Fatalf("expected API >= 1.48 error, got %q", versionFail)
	}
	engine.apiVersion = "1.48"
	_, attachOK := callToolJSON(t, cs, "attach_container_network", map[string]any{
		"container_id": "plex",
		"network":      "proxynet",
		"gw_priority":  -1,
		"confirm":      true,
	})
	var attachRes dto.ContainerNetworkAttachResult
	if err := json.Unmarshal([]byte(attachOK), &attachRes); err != nil {
		t.Fatalf("unmarshal attach result: %v (%s)", err, attachOK)
	}
	if attachRes.NetworkName != "proxynet" || attachRes.GwPriority != -1 {
		t.Fatalf("unexpected attach result: %+v", attachRes)
	}
}
