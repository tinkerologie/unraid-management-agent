package api

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/communityapps"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/internal/usertemplate"
)

// dockerDetailLANIPFn resolves the server's primary LAN IP for WebUI placeholder
// expansion during live container detail fallback; tests may swap it.
var dockerDetailLANIPFn = collectors.GetPrimaryLANIP

// GetDockerContainer resolves the live identity before using collected data.
// Docker can replace a container under the same name between collections.
func (s *Server) GetDockerContainer(ctx context.Context, ref string) (*dto.ContainerDetail, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	live, err := s.liveDockerContainer(ctx, ref)
	if live == nil || err != nil {
		return nil, err
	}
	info, inspected := live.info, live.inspected
	name := strings.TrimPrefix(inspected.Name, "/")
	lib.ApplyComposeMetadata(&info, inspected.Config.Labels)

	// Walk the native DockerMan templates directory at most once on cache-miss
	// and reuse the matched template for both metadata enrichment and CatalogLink.
	needTemplateEnrich := live.fromInspect || info.ManagedBy == ""
	var (
		tplEntry    usertemplate.Entry
		hasTemplate bool
		tplLookedUp bool
	)
	if live.local && needTemplateEnrich && info.ComposeProject == "" && info.Name != "" {
		if templatesDir := s.dockerUserTemplatesDir(); templatesDir != "" {
			tplEntry, hasTemplate = usertemplate.FindWithPath(ctx, templatesDir, info.Name, nil)
			tplLookedUp = true
		}
	}
	if needTemplateEnrich {
		collectors.EnrichContainerFromTemplateEntry(&info, inspected.Config.Labels, tplEntry, hasTemplate, dockerDetailLANIPFn)
	}

	health := controllers.ExtractContainerHealth(inspected.State)
	detail := &dto.ContainerDetail{
		ContainerInfo: info,
		Health:        &health,
	}
	// Native user templates describe containers on this host.
	if live.local {
		if tplLookedUp {
			detail.CatalogLink = communityapps.CatalogLinkFromTemplate(tplEntry.Template, hasTemplate, inspected.Config.Labels)
		} else if s.communityAppsService != nil {
			detail.CatalogLink = s.communityAppsService.InstalledCatalogLink(ctx, name, inspected.Config.Labels)
		}
	}
	return detail, nil
}

func (s *Server) dockerUserTemplatesDir() string {
	if s.communityAppsService != nil {
		if dir := s.communityAppsService.UserTemplatesDir(); dir != "" {
			return dir
		}
	}
	return constants.DockerUserTemplatesDir
}

// liveContainer is a live Docker container with its collected or freshly
// derived info.
type liveContainer struct {
	info        dto.ContainerInfo
	inspected   container.InspectResponse
	local       bool // the Engine runs on this host
	fromInspect bool // true when info was built from live inspect rather than collector cache
}

// liveDockerContainer inspects ref, which Docker resolves as a name, ID or
// unique ID prefix, and reuses the collected info when it still describes the
// same container. It returns nil when no container matches.
func (s *Server) liveDockerContainer(ctx context.Context, ref string) (*liveContainer, error) {
	if lib.ValidateContainerRef(ref) != nil {
		return nil, nil
	}
	engine, err := client.New(client.FromEnv)
	if err != nil {
		return nil, fmt.Errorf("open Docker client: %w", err)
	}
	defer func() { _ = engine.Close() }()
	result, err := engine.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect Docker container: %w", err)
	}
	inspected := result.Container
	name := strings.TrimPrefix(inspected.Name, "/")
	if inspected.ID == "" || name == "" || inspected.Config == nil || inspected.State == nil {
		return nil, fmt.Errorf("incomplete container information from Docker")
	}

	live := &liveContainer{inspected: inspected, local: lib.IsLocalDockerHost(engine.DaemonHost())}
	for _, cached := range s.GetDockerCache() {
		if cached.FullID == inspected.ID && cached.Name == name && cached.State == string(inspected.State.Status) {
			live.info = cached
			break
		}
	}
	if live.info.ID == "" {
		live.info = collectors.DockerContainerInfoFromInspect(inspected)
		live.info.ResourceIcon = s.resourceIcons.Docker(name, inspected.Config.Labels)
		if live.local {
			collectors.ApplyDockerAutostartInfo(&live.info)
		}
		live.fromInspect = true
	}
	return live, nil
}
