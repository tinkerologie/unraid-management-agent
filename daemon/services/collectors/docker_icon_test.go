package collectors

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/resourceicon"
)

func TestDockerCollectorPublishesResourceIcons(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.51")
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"Id":"aaaaaaaaaaaa0001","Names":["/plex"],"Image":"plex","State":"exited",
					"Labels":{"net.unraid.docker.icon":"https://example.com/plex.png"}},
				{"Id":"bbbbbbbbbbbb0002","Names":["/radarr"],"Image":"radarr","State":"exited","Labels":{}},
				{"Id":"cccccccccccc0003","Names":["/bare"],"Image":"bare","State":"exited",
					"Labels":{"net.unraid.docker.icon":"/plugins/dynamix.docker.manager/images/question.png"}}
			]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("DOCKER_HOST", server.URL)

	base := t.TempDir()
	roots := resourceicon.Roots{DockerRAM: filepath.Join(base, "ram"), DockerTemplates: filepath.Join(base, "templates")}
	icon := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRplex")
	for path, data := range map[string][]byte{
		filepath.Join(roots.DockerRAM, "plex-icon.png"):       icon,
		filepath.Join(roots.DockerRAM, "bare-icon.png"):       icon,
		filepath.Join(roots.DockerTemplates, "my-radarr.xml"): []byte("<Container><Name>radarr</Name><Icon>https://example.com/radarr.png</Icon></Container>"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	hub := domain.NewEventBus(10)
	updates := hub.Sub(constants.TopicContainerListUpdate.Name)
	defer hub.Unsub(updates)
	c := NewDockerCollector(&domain.Context{Hub: hub})
	c.icons = resourceicon.New(roots)
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.Close()
	containers, ok := (<-updates).([]*dto.ContainerInfo)
	if !ok || len(containers) != 3 {
		t.Fatalf("published %#v", containers)
	}
	got := map[string]dto.ResourceIcon{}
	for _, container := range containers {
		got[container.Name] = container.ResourceIcon
	}
	if plex := got["plex"]; plex.IconURL != "https://example.com/plex.png" || !plex.HasLocalIcon || len(plex.IconHash) != 16 ||
		plex.LocalIconPath != filepath.Join(roots.DockerRAM, "plex-icon.png") {
		t.Errorf("plex icon = %+v", plex)
	}
	if radarr := got["radarr"]; radarr != (dto.ResourceIcon{IconURL: "https://example.com/radarr.png"}) {
		t.Errorf("radarr icon = %+v", radarr)
	}
	if bare := got["bare"]; bare != (dto.ResourceIcon{}) {
		t.Errorf("question fallback icon = %+v", bare)
	}
}
