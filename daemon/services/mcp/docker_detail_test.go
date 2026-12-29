package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/communityapps"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/internal/communityappstest"
)

func TestGetContainerInfoUsesLiveDockerIdentityAndNativeTemplate(t *testing.T) {
	const link = "https://example.com/templates/heimdall.xml"
	communityappstest.UseDockerInspectEngine(t, map[string]string{
		"heimdall":   `{"Id":"2222222222220001","Name":"/heimdall","State":{"Status":"running","Health":{"Status":"healthy","FailingStreak":0,"Log":[{"Start":"2026-12-10T14:59:59Z","End":"2026-12-10T15:00:00Z","ExitCode":0}]}},"Config":{"Image":"lscr.io/linuxserver/heimdall","Labels":{"net.unraid.docker.managed":"dockerman"}}}`,
		"plain":      `{"Id":"3333333333330001","Name":"/plain","State":{"Status":"running"},"Config":{"Image":"alpine:latest"}}`,
		"unreadable": `{"Id":`,
	})
	root := t.TempDir()
	const filename = "boot/config/plugins/dockerMan/templates-user/my-heimdall.xml"
	communityappstest.WriteFile(t, root, filename, "<Container><Name>heimdall</Name><TemplateURL>"+link+"</TemplateURL></Container>")
	ctx := &domain.Context{ReadOnly: true}
	apiServer := api.NewServer(ctx)
	apiServer.SetCommunityAppsService(communityapps.NewService(nil, communityapps.ServiceOptions{HostRoot: root}))
	server := NewServer(ctx, apiServer)
	if err := server.Initialize(); err != nil {
		t.Fatal(err)
	}
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, current := callToolJSON(t, cs, "get_container_info", map[string]any{"container_id": "heimdall"})
	var detail dto.ContainerDetail
	if err := json.Unmarshal([]byte(current), &detail); err != nil || detail.ID != "222222222222" || detail.CatalogLink != link {
		t.Fatalf("MCP did not return the current identity and origin: %s", current)
	}
	if detail.Health == nil || detail.Health.Status != "healthy" || detail.Health.LastCheck == nil {
		t.Fatalf("MCP get_container_info did not return structured health: %+v", detail.Health)
	}

	_, plainRaw := callToolJSON(t, cs, "get_container_info", map[string]any{"container_id": "plain"})
	var plainDetail dto.ContainerDetail
	if err := json.Unmarshal([]byte(plainRaw), &plainDetail); err != nil || plainDetail.Health == nil || plainDetail.Health.Status != "none" {
		t.Fatalf("expected explicit health status none on container without healthcheck: %s", plainRaw)
	}

	communityappstest.WriteFile(t, root, filename, "<Container><Name>heimdall</Name></Container>")
	_, unknown := callToolJSON(t, cs, "get_container_info", map[string]any{"container_id": "heimdall"})
	if !strings.Contains(unknown, "222222222222") || strings.Contains(unknown, "catalog_link") {
		t.Fatalf("MCP did not report unknown origin after the template link was removed: %s", unknown)
	}

	_, absent := callToolJSON(t, cs, "get_container_info", map[string]any{"container_id": "111111111111"})
	if !strings.Contains(absent, "not found") {
		t.Fatalf("MCP did not report the former ID as missing: %s", absent)
	}

	_, failed := callToolJSON(t, cs, "get_container_info", map[string]any{"container_id": "unreadable"})
	if failed != "Docker container information unavailable" {
		t.Fatalf("MCP did not report a Docker inspection failure: %s", failed)
	}
}

func TestMCPContainerTemplateMetadataAndLogSize(t *testing.T) {
	logDir := t.TempDir()
	primaryLog := filepath.Join(logDir, "heimdall-json.log")
	if err := os.WriteFile(primaryLog, make([]byte, 200), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(primaryLog+".1", make([]byte, 125), 0o600); err != nil {
		t.Fatal(err)
	}

	heimdallJSON, _ := json.Marshal(map[string]any{
		"Id":      "2222222222220001",
		"Name":    "/heimdall",
		"Image":   "sha256:img1",
		"LogPath": primaryLog,
		"SizeRw":  512,
		"State":   map[string]any{"Status": "running"},
		"Config": map[string]any{
			"Image":  "lscr.io/linuxserver/heimdall",
			"Labels": map[string]any{"net.unraid.docker.managed": "dockerman"},
		},
	})
	composeJSON, _ := json.Marshal(map[string]any{
		"Id":      "3333333333330001",
		"Name":    "/composeweb",
		"Image":   "sha256:img2",
		"LogPath": "",
		"State":   map[string]any{"Status": "running"},
		"Config": map[string]any{
			"Image":  "nginx:latest",
			"Labels": map[string]any{"com.docker.compose.project": "web"},
		},
	})

	communityappstest.UseDockerInspectEngine(t, map[string]string{
		"heimdall":   string(heimdallJSON),
		"composeweb": string(composeJSON),
	})

	root := t.TempDir()
	const filename = "boot/config/plugins/dockerMan/templates-user/my-heimdall.xml"
	communityappstest.WriteFile(t, root, filename, `<Container>
		<Name>heimdall</Name>
		<WebUI>https://heimdall.example.com/</WebUI>
		<Support>https://forums.unraid.net/heimdall</Support>
		<Project>https://heimdall.site/</Project>
		<Registry>https://ghcr.io/linuxserver/heimdall</Registry>
		<Shell>bash</Shell>
	</Container>`)

	ctx := &domain.Context{ReadOnly: true}
	apiServer := api.NewServer(ctx)
	apiServer.SetCommunityAppsService(communityapps.NewService(nil, communityapps.ServiceOptions{HostRoot: root}))
	server := NewServer(ctx, apiServer)
	if err := server.Initialize(); err != nil {
		t.Fatal(err)
	}
	cs, cleanup := connectClientToServer(t, server)
	defer cleanup()

	_, infoRaw := callToolJSON(t, cs, "get_container_info", map[string]any{"container_id": "heimdall"})
	var detail dto.ContainerDetail
	if err := json.Unmarshal([]byte(infoRaw), &detail); err != nil {
		t.Fatalf("unmarshal get_container_info: %v (%s)", err, infoRaw)
	}
	if detail.ManagedBy != dto.ContainerManagedByDockerMan || detail.IsOrphaned ||
		detail.WebUIURL != "https://heimdall.example.com/" ||
		detail.SupportURL != "https://forums.unraid.net/heimdall" ||
		detail.ProjectURL != "https://heimdall.site/" ||
		detail.RegistryURL != "https://ghcr.io/linuxserver/heimdall" ||
		detail.Shell != "bash" ||
		!strings.HasSuffix(detail.TemplatePath, "my-heimdall.xml") {
		t.Fatalf("MCP get_container_info missing template metadata: %+v", detail.ContainerInfo)
	}

	_, composeRaw := callToolJSON(t, cs, "get_container_info", map[string]any{"container_id": "composeweb"})
	var composeDetail dto.ContainerDetail
	if err := json.Unmarshal([]byte(composeRaw), &composeDetail); err != nil {
		t.Fatalf("unmarshal compose get_container_info: %v (%s)", err, composeRaw)
	}
	if composeDetail.ManagedBy != dto.ContainerManagedByCompose || composeDetail.IsOrphaned {
		t.Fatalf("MCP compose origin = (%q, orphaned=%v), want (compose, false)", composeDetail.ManagedBy, composeDetail.IsOrphaned)
	}

	_, sizeRaw := callToolJSON(t, cs, "get_container_size", map[string]any{"container_id": "heimdall"})
	var sizeInfo dto.ContainerSizeInfo
	if err := json.Unmarshal([]byte(sizeRaw), &sizeInfo); err != nil {
		t.Fatalf("unmarshal get_container_size: %v (%s)", err, sizeRaw)
	}
	if sizeInfo.SizeLog == nil || *sizeInfo.SizeLog != 325 {
		t.Fatalf("MCP get_container_size size_log_bytes = %v, want 325 (raw: %s)", sizeInfo.SizeLog, sizeRaw)
	}

	_, noLogRaw := callToolJSON(t, cs, "get_container_size", map[string]any{"container_id": "composeweb"})
	if strings.Contains(noLogRaw, "size_log_bytes") {
		t.Fatalf("MCP get_container_size unexpectedly included size_log_bytes: %s", noLogRaw)
	}
}
