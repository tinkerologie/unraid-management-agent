package mcp

import (
	"encoding/json"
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
