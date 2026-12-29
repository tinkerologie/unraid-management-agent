package collectors

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestDockerCollectorEnrichesTemplateMetadataAndManagementOrigin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.51")
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{
					"Id":"aaaaaaaaaaaa0001","Names":["/plex"],"Image":"plexinc/pms-docker:latest","State":"running",
					"HostConfig":{"NetworkMode":"bridge"},
					"Ports":[{"PrivatePort":32400,"PublicPort":32400,"Type":"tcp"}],
					"Labels":{"net.unraid.docker.managed":"dockerman"}
				},
				{
					"Id":"bbbbbbbbbbbb0002","Names":["/hostapp"],"Image":"example/hostapp:1.0","State":"running",
					"HostConfig":{"NetworkMode":"host"},
					"Ports":[],
					"Labels":{"net.unraid.docker.managed":"dockerman"}
				},
				{
					"Id":"cccccccccccc0003","Names":["/composeapp"],"Image":"nginx:latest","State":"running",
					"HostConfig":{"NetworkMode":"media_default"},
					"Ports":[{"PrivatePort":8080,"PublicPort":18080,"Type":"tcp"}],
					"Labels":{"com.docker.compose.project":"media","com.docker.compose.service":"web","net.unraid.docker.webui":"http://[IP]:[PORT:8080]/"}
				},
				{
					"Id":"dddddddddddd0004","Names":["/orphan"],"Image":"alpine:latest","State":"exited",
					"HostConfig":{"NetworkMode":"bridge"},
					"Ports":[],
					"Labels":{}
				},
				{
					"Id":"eeeeeeeeeeee0005","Names":["/deletedtpl"],"Image":"lscr.io/linuxserver/radarr:latest","State":"exited",
					"HostConfig":{"NetworkMode":"bridge"},
					"Ports":[],
					"Labels":{"net.unraid.docker.managed":"dockerman"}
				},
				{
					"Id":"ffffffffffff0006","Names":["/ambiguous"],"Image":"example/ambiguous:latest","State":"exited",
					"HostConfig":{"NetworkMode":"bridge"},
					"Ports":[],
					"Labels":{"net.unraid.docker.managed":"dockerman"}
				},
				{
					"Id":"1111111111110007","Names":["/unmapped"],"Image":"example/unmapped:latest","State":"exited",
					"HostConfig":{"NetworkMode":"bridge"},
					"Ports":[{"PrivatePort":9999,"PublicPort":0,"Type":"tcp"}],
					"Labels":{"net.unraid.docker.managed":"dockerman"}
				}
			]`))
		case strings.Contains(r.URL.Path, "/containers/aaaaaaaaaaaa0001/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"aaaaaaaaaaaa0001","Name":"/plex","State":{"Status":"running"},"Config":{"Image":"plexinc/pms-docker:latest","Labels":{"net.unraid.docker.managed":"dockerman"}},"HostConfig":{"NetworkMode":"bridge"}}`))
		case strings.Contains(r.URL.Path, "/containers/bbbbbbbbbbbb0002/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"bbbbbbbbbbbb0002","Name":"/hostapp","State":{"Status":"running"},"Config":{"Image":"example/hostapp:1.0","Labels":{"net.unraid.docker.managed":"dockerman"}},"HostConfig":{"NetworkMode":"host"}}`))
		case strings.Contains(r.URL.Path, "/containers/cccccccccccc0003/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"cccccccccccc0003","Name":"/composeapp","State":{"Status":"running"},"Config":{"Image":"nginx:latest","Labels":{"com.docker.compose.project":"media","com.docker.compose.service":"web","net.unraid.docker.webui":"http://[IP]:[PORT:8080]/"}},"HostConfig":{"NetworkMode":"media_default"}}`))
		case strings.HasSuffix(r.URL.Path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"stopped","Name":"/stopped","State":{"Status":"exited"},"Config":{"Image":"alpine"},"HostConfig":{"NetworkMode":"bridge"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("DOCKER_HOST", server.URL)

	tplDir := t.TempDir()
	writeTpl := func(filename, body string) string {
		t.Helper()
		p := filepath.Join(tplDir, filename)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	plexTpl := writeTpl("my-plex.xml", `<Container version="2">
		<Name>plex</Name>
		<WebUI>http://[IP]:[PORT:32400]/web</WebUI>
		<Support>https://forums.unraid.net/topic/12345-plex/</Support>
		<Project>https://www.plex.tv/</Project>
		<Registry>https://hub.docker.com/r/plexinc/pms-docker</Registry>
		<Shell>bash</Shell>
	</Container>`)
	hostTpl := writeTpl("my-hostapp.xml", `<Container version="2">
		<Name>hostapp</Name>
		<WebUI>https://[IP]:[PORT:8443]/ui</WebUI>
		<Shell>/bin/sh</Shell>
	</Container>`)
	writeTpl("my-ambiguous-1.xml", `<Container><Name>ambiguous</Name><Project>https://example.com/1</Project></Container>`)
	writeTpl("my-ambiguous-2.xml", `<Container><Name>ambiguous</Name><Project>https://example.com/2</Project></Container>`)
	unmappedTpl := writeTpl("my-unmapped.xml", `<Container>
		<Name>unmapped</Name>
		<WebUI>http://[IP]:[PORT:9999]/</WebUI>
		<Support>https://example.com/support</Support>
	</Container>`)

	var lanCalls atomic.Int32
	hub := domain.NewEventBus(10)
	updates := hub.Sub(constants.TopicContainerListUpdate.Name)
	defer hub.Unsub(updates)

	c := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	c.templatesDir = tplDir
	c.lanIPFn = func() string {
		lanCalls.Add(1)
		return "192.168.1.50"
	}

	if err := c.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	c.Close()

	containers, ok := (<-updates).([]*dto.ContainerInfo)
	if !ok || len(containers) != 7 {
		t.Fatalf("published %#v", containers)
	}
	if got := lanCalls.Load(); got != 1 {
		t.Errorf("lanIPFn called %d times in single collect cycle, want 1", got)
	}

	byName := make(map[string]*dto.ContainerInfo, len(containers))
	for _, ci := range containers {
		byName[ci.Name] = ci
	}

	plex := byName["plex"]
	if plex.ManagedBy != dto.ContainerManagedByDockerMan || plex.IsOrphaned {
		t.Errorf("plex origin = (%q, orphaned=%v), want (%q, false)", plex.ManagedBy, plex.IsOrphaned, dto.ContainerManagedByDockerMan)
	}
	if plex.TemplatePath != plexTpl ||
		plex.WebUIURL != "http://192.168.1.50:32400/web" ||
		plex.SupportURL != "https://forums.unraid.net/topic/12345-plex/" ||
		plex.ProjectURL != "https://www.plex.tv/" ||
		plex.RegistryURL != "https://hub.docker.com/r/plexinc/pms-docker" ||
		plex.Shell != "bash" {
		t.Errorf("plex template metadata = %+v", plex)
	}

	hostApp := byName["hostapp"]
	if hostApp.ManagedBy != dto.ContainerManagedByDockerMan || hostApp.IsOrphaned ||
		hostApp.TemplatePath != hostTpl ||
		hostApp.WebUIURL != "https://192.168.1.50:8443/ui" ||
		hostApp.Shell != "/bin/sh" {
		t.Errorf("hostapp metadata = %+v", hostApp)
	}

	composeApp := byName["composeapp"]
	if composeApp.ManagedBy != dto.ContainerManagedByCompose || composeApp.IsOrphaned {
		t.Errorf("composeapp origin = (%q, orphaned=%v), want (%q, false)", composeApp.ManagedBy, composeApp.IsOrphaned, dto.ContainerManagedByCompose)
	}
	if composeApp.TemplatePath != "" || composeApp.WebUIURL != "http://192.168.1.50:18080/" {
		t.Errorf("composeapp metadata = %+v", composeApp)
	}

	for _, name := range []string{"orphan", "deletedtpl", "ambiguous"} {
		ci := byName[name]
		if ci.ManagedBy != dto.ContainerManagedByOther || !ci.IsOrphaned || ci.TemplatePath != "" {
			t.Errorf("%s origin = (%q, orphaned=%v, path=%q), want (%q, true, empty)",
				name, ci.ManagedBy, ci.IsOrphaned, ci.TemplatePath, dto.ContainerManagedByOther)
		}
	}

	unmapped := byName["unmapped"]
	if unmapped.ManagedBy != dto.ContainerManagedByDockerMan || unmapped.IsOrphaned ||
		unmapped.TemplatePath != unmappedTpl || unmapped.WebUIURL != "" || unmapped.SupportURL != "https://example.com/support" {
		t.Errorf("unmapped metadata = %+v", unmapped)
	}
}

func TestTemplateURLSecurityAndPlaceholderResolution(t *testing.T) {
	tests := []struct {
		name         string
		xml          string
		labels       map[string]string
		networkMode  string
		ports        []dto.PortMapping
		portMappings []string
		lanIP        string
		wantWebUI    string
		wantSupport  string
		wantProject  string
		wantRegistry string
		wantShell    string
	}{
		{
			name:        "prefers tcp over udp for same private port",
			xml:         `<Container><Name>app</Name><WebUI>http://[IP]:[PORT:8080]/</WebUI></Container>`,
			networkMode: "bridge",
			ports: []dto.PortMapping{
				{PrivatePort: 8080, PublicPort: 18080, Type: "udp"},
				{PrivatePort: 8080, PublicPort: 28080, Type: "tcp"},
			},
			lanIP:     "192.168.1.10",
			wantWebUI: "http://192.168.1.10:28080/",
		},
		{
			name:         "resolves port from PortMappings fallback",
			xml:          `<Container><Name>app</Name><WebUI>http://[IP]:[PORT:80]/admin</WebUI></Container>`,
			networkMode:  "bridge",
			portMappings: []string{"18081:80/tcp"},
			lanIP:        "192.168.1.10",
			wantWebUI:    "http://192.168.1.10:18081/admin",
		},
		{
			name:        "brackets ipv6 LAN IP",
			xml:         `<Container><Name>app</Name><WebUI>http://[IP]:[PORT:8080]/ui</WebUI></Container>`,
			networkMode: "host",
			lanIP:       "fd00::10",
			wantWebUI:   "http://[fd00::10]:8080/ui",
		},
		{
			name:        "omits web_ui_url when LAN IP is unavailable",
			xml:         `<Container><Name>app</Name><WebUI>http://[IP]:8080/</WebUI></Container>`,
			networkMode: "bridge",
			lanIP:       "",
			wantWebUI:   "",
		},
		{
			name: "rejects javascript, file, ftp, credentialed, and control-char URLs",
			xml: `<Container>
				<Name>app</Name>
				<WebUI>javascript:alert(1)</WebUI>
				<Support>https://user:secret@forums.unraid.net/topic/1</Support><!-- pragma: allowlist secret -->
				<Project>file:///etc/passwd</Project>
				<Registry>ftp://registry.example.com/app</Registry>
				<Shell>bash; id</Shell>
			</Container>`,
			lanIP: "192.168.1.10",
		},
		{
			name: "rejects userinfo without password, empty host, relative URL, invalid port, and shell traversal",
			xml: `<Container>
				<Name>app</Name>
				<WebUI>https://token@example.com/ui</WebUI>
				<Support>http:///only-path</Support>
				<Project>/relative/path</Project>
				<Registry>http://example.com:99999/repo</Registry>
				<Shell>../bin/sh</Shell>
			</Container>`,
			lanIP: "192.168.1.10",
		},
		{
			name: "rejects invalid template WebUI without falling back to label",
			xml:  `<Container><Name>app</Name><WebUI>https://user:secret@example.com/</WebUI></Container>`, // pragma: allowlist secret
			labels: map[string]string{
				"net.unraid.docker.webui": "https://safe.example.com/",
			},
			lanIP:     "192.168.1.10",
			wantWebUI: "",
		},
		{
			name: "accepts valid http/https URLs and safe shell",
			xml: `<Container>
				<Name>app</Name>
				<WebUI>  https://app.example.com/dash  </WebUI>
				<Support> https://forums.unraid.net/support </Support>
				<Project> https://github.com/example/app </Project>
				<Registry> https://ghcr.io/example/app </Registry>
				<Shell> /usr/bin/zsh </Shell>
			</Container>`,
			lanIP:        "192.168.1.10",
			wantWebUI:    "https://app.example.com/dash",
			wantSupport:  "https://forums.unraid.net/support",
			wantProject:  "https://github.com/example/app",
			wantRegistry: "https://ghcr.io/example/app",
			wantShell:    "/usr/bin/zsh",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tplDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(tplDir, "my-app.xml"), []byte(tt.xml), 0o600); err != nil {
				t.Fatal(err)
			}
			info := dto.ContainerInfo{
				Name:         "app",
				NetworkMode:  tt.networkMode,
				Ports:        tt.ports,
				PortMappings: tt.portMappings,
			}
			EnrichContainerFromTemplates(context.Background(), &info, tt.labels, tplDir, func() string { return tt.lanIP })
			if info.WebUIURL != tt.wantWebUI {
				t.Errorf("WebUIURL = %q, want %q", info.WebUIURL, tt.wantWebUI)
			}
			if info.SupportURL != tt.wantSupport {
				t.Errorf("SupportURL = %q, want %q", info.SupportURL, tt.wantSupport)
			}
			if info.ProjectURL != tt.wantProject {
				t.Errorf("ProjectURL = %q, want %q", info.ProjectURL, tt.wantProject)
			}
			if info.RegistryURL != tt.wantRegistry {
				t.Errorf("RegistryURL = %q, want %q", info.RegistryURL, tt.wantRegistry)
			}
			if info.Shell != tt.wantShell {
				t.Errorf("Shell = %q, want %q", info.Shell, tt.wantShell)
			}
		})
	}
}

func TestDockerContainerInfoFromInspectDefaultManagementOrigin(t *testing.T) {
	compose := DockerContainerInfoFromInspect(container.InspectResponse{
		ID:     "aaaaaaaaaaaa0001",
		Name:   "/web",
		Config: &container.Config{Image: "nginx", Labels: map[string]string{"com.docker.compose.project": "stack"}},
		State:  &container.State{Status: "running"},
	})
	if compose.ManagedBy != dto.ContainerManagedByCompose || compose.IsOrphaned {
		t.Errorf("compose inspect = (%q, orphaned=%v), want (%q, false)", compose.ManagedBy, compose.IsOrphaned, dto.ContainerManagedByCompose)
	}

	standalone := DockerContainerInfoFromInspect(container.InspectResponse{
		ID:     "bbbbbbbbbbbb0002",
		Name:   "/standalone",
		Config: &container.Config{Image: "alpine"},
		State:  &container.State{Status: "exited"},
	})
	if standalone.ManagedBy != dto.ContainerManagedByOther || !standalone.IsOrphaned {
		t.Errorf("standalone inspect = (%q, orphaned=%v), want (%q, true)", standalone.ManagedBy, standalone.IsOrphaned, dto.ContainerManagedByOther)
	}
}

func TestDockerCollectorTemplateCacheInvalidatesOnPermissionChange(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.51")
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"Id":"aaaaaaaaaaaa0001","Names":["/plex"],"Image":"plex:latest","State":"exited","Labels":{}}]`))
		case strings.HasSuffix(r.URL.Path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"aaaaaaaaaaaa0001","Name":"/plex","State":{"Status":"exited"},"Config":{"Image":"plex:latest"},"HostConfig":{"NetworkMode":"bridge"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("DOCKER_HOST", server.URL)

	tplDir := t.TempDir()
	tplPath := filepath.Join(tplDir, "my-plex.xml")
	if err := os.WriteFile(tplPath, []byte(`<Container><Name>plex</Name><Support>https://forums.unraid.net/plex</Support></Container>`), 0o600); err != nil {
		t.Fatal(err)
	}

	hub := domain.NewEventBus(10)
	updates := hub.Sub(constants.TopicContainerListUpdate.Name)
	defer hub.Unsub(updates)

	c := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	c.templatesDir = tplDir
	c.lanIPFn = func() string { return "192.168.1.50" }
	defer c.Close()

	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := (<-updates).([]*dto.ContainerInfo)
	if len(first) != 1 || first[0].ManagedBy != dto.ContainerManagedByDockerMan || first[0].SupportURL != "https://forums.unraid.net/plex" {
		t.Fatalf("first refresh = %+v", first)
	}

	// Making the template group-writable must invalidate the cache and reject it.
	if err := os.Chmod(tplPath, 0o620); err != nil {
		t.Fatal(err)
	}
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	second := (<-updates).([]*dto.ContainerInfo)
	if len(second) != 1 || second[0].ManagedBy != dto.ContainerManagedByOther || !second[0].IsOrphaned || second[0].SupportURL != "" || second[0].TemplatePath != "" {
		t.Fatalf("second refresh after chmod 0620 = %+v", second)
	}
}
