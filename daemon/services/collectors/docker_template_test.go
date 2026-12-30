package collectors

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/internal/usertemplate"
)

// startUnixDockerCollectorServer starts a mock Docker Engine HTTP server on a
// local Unix domain socket so lib.IsLocalDockerHost(client.DaemonHost()) is true.
func startUnixDockerCollectorServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	socketDir, err := os.MkdirTemp("", "uma-col-")
	if err != nil {
		t.Fatalf("create socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })

	socket := filepath.Join(socketDir, "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "unix://" + socket
}

func TestDockerCollectorEnrichesTemplateMetadataAndManagementOrigin(t *testing.T) {
	dockerHost := startUnixDockerCollectorServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.51")
		case strings.HasSuffix(r.URL.Path, "/networks"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"Id":"net-bridge","Name":"bridge","Driver":"bridge"},
				{"Id":"net-media","Name":"media_default","Driver":"bridge"},
				{"Id":"net-host","Name":"host","Driver":"host"}
			]`))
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
	t.Setenv("DOCKER_HOST", dockerHost)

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

	if ci := byName["orphan"]; ci.ManagedBy != dto.ContainerManagedByOther || !ci.IsOrphaned || ci.TemplatePath != "" {
		t.Errorf("orphan origin = (%q, orphaned=%v, path=%q), want (%q, true, empty)",
			ci.ManagedBy, ci.IsOrphaned, ci.TemplatePath, dto.ContainerManagedByOther)
	}
	for _, name := range []string{"deletedtpl", "ambiguous"} {
		ci := byName[name]
		if ci.ManagedBy != dto.ContainerManagedByDockerMan || ci.IsOrphaned || ci.TemplatePath != "" || ci.ProjectURL != "" {
			t.Errorf("%s origin = (%q, orphaned=%v, path=%q, project=%q), want (%q, false, empty, empty)",
				name, ci.ManagedBy, ci.IsOrphaned, ci.TemplatePath, ci.ProjectURL, dto.ContainerManagedByDockerMan)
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
	dockerHost := startUnixDockerCollectorServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	t.Setenv("DOCKER_HOST", dockerHost)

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

	// Second refresh without changes exercises the template cache hit path.
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	cached := (<-updates).([]*dto.ContainerInfo)
	if len(cached) != 1 || cached[0].SupportURL != "https://forums.unraid.net/plex" {
		t.Fatalf("cached refresh = %+v", cached)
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

	// Third refresh with unchanged invalid file exercises the cached-invalid hit path.
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	third := (<-updates).([]*dto.ContainerInfo)
	if len(third) != 1 || third[0].ManagedBy != dto.ContainerManagedByOther || !third[0].IsOrphaned {
		t.Fatalf("third refresh cached invalid = %+v", third)
	}
}

func TestTemplateWebUIDirectLANNetworks(t *testing.T) {
	tests := []struct {
		name           string
		rawWebUI       string
		networkMode    string
		ipAddress      string
		networks       []dto.ContainerNetworkAttachment
		ports          []dto.PortMapping
		portMappings   []string
		networkDrivers map[string]string
		lanIP          string
		wantWebUI      string
	}{
		{
			name:        "br0 custom LAN uses container IP and direct port placeholder without host mapping",
			rawWebUI:    "http://[IP]:[PORT:8080]/",
			networkMode: "br0",
			ipAddress:   "192.168.1.200",
			networks:    []dto.ContainerNetworkAttachment{{Network: "br0", IPAddress: "192.168.1.200"}},
			lanIP:       "192.168.1.50",
			wantWebUI:   "http://192.168.1.200:8080/",
		},
		{
			name:        "br0 fixed port uses container IP not server LAN IP",
			rawWebUI:    "http://[IP]:8080/admin",
			networkMode: "br0",
			ipAddress:   "192.168.1.201",
			networks:    []dto.ContainerNetworkAttachment{{Network: "br0", IPAddress: "192.168.1.201"}},
			lanIP:       "192.168.1.50",
			wantWebUI:   "http://192.168.1.201:8080/admin",
		},
		{
			name:        "br0 VLAN subinterface name fallback without driver map",
			rawWebUI:    "https://[IP]:[PORT:8443]/ui",
			networkMode: "br0.20",
			ipAddress:   "10.0.20.15",
			networks:    []dto.ContainerNetworkAttachment{{Network: "br0.20", IPAddress: "10.0.20.15"}},
			lanIP:       "192.168.1.50",
			wantWebUI:   "https://10.0.20.15:8443/ui",
		},
		{
			name:        "eth0 and bond0 custom LAN fallback without driver map",
			rawWebUI:    "http://[IP]:[PORT:9000]/",
			networkMode: "bond0.10",
			ipAddress:   "10.10.0.5",
			lanIP:       "192.168.1.50",
			wantWebUI:   "http://10.10.0.5:9000/",
		},
		{
			name:           "macvlan custom network name resolved via driver map",
			rawWebUI:       "http://[IP]:[PORT:8080]/",
			networkMode:    "lan_vlan20",
			ipAddress:      "10.0.20.42",
			networks:       []dto.ContainerNetworkAttachment{{Network: "lan_vlan20", NetworkID: "net-vlan20", IPAddress: "10.0.20.42"}},
			networkDrivers: map[string]string{"lan_vlan20": "macvlan"},
			lanIP:          "192.168.1.50",
			wantWebUI:      "http://10.0.20.42:8080/",
		},
		{
			name:           "ipvlan IPv6-only container wraps container IPv6 in brackets",
			rawWebUI:       "http://[IP]:[PORT:8080]/",
			networkMode:    "lan_v6",
			networks:       []dto.ContainerNetworkAttachment{{Network: "lan_v6", NetworkID: "net-v6", IPv6Address: "fd00::42"}},
			networkDrivers: map[string]string{"net-v6": "ipvlan"},
			lanIP:          "192.168.1.50",
			wantWebUI:      "http://[fd00::42]:8080/",
		},
		{
			name:           "ipvlan fixed port IPv6-only container",
			rawWebUI:       "https://[IP]:8443/dash",
			networkMode:    "lan_v6",
			networks:       []dto.ContainerNetworkAttachment{{Network: "lan_v6", IPv6Address: "2001:db8::99"}},
			networkDrivers: map[string]string{"lan_v6": "ipvlan"},
			lanIP:          "192.168.1.50",
			wantWebUI:      "https://[2001:db8::99]:8443/dash",
		},
		{
			name:        "stopped br0 container with no IP omits WebUI instead of falling back to host LAN IP",
			rawWebUI:    "http://[IP]:[PORT:8080]/",
			networkMode: "br0",
			lanIP:       "192.168.1.50",
			wantWebUI:   "",
		},
		{
			name:        "host mode uses server LAN IP and direct container port",
			rawWebUI:    "http://[IP]:[PORT:8123]/",
			networkMode: "host",
			lanIP:       "192.168.1.50",
			wantWebUI:   "http://192.168.1.50:8123/",
		},
		{
			name:           "default bridge uses server LAN IP and mapped host port",
			rawWebUI:       "http://[IP]:[PORT:8080]/",
			networkMode:    "bridge",
			ipAddress:      "172.17.0.5",
			networks:       []dto.ContainerNetworkAttachment{{Network: "bridge", IPAddress: "172.17.0.5"}},
			ports:          []dto.PortMapping{{PrivatePort: 8080, PublicPort: 18080, Type: "tcp"}},
			networkDrivers: map[string]string{"bridge": "bridge"},
			lanIP:          "192.168.1.50",
			wantWebUI:      "http://192.168.1.50:18080/",
		},
		{
			name:           "user-defined bridge br-<hex> uses server LAN IP and mapped host port",
			rawWebUI:       "http://[IP]:[PORT:8080]/",
			networkMode:    "br-1234abcd",
			ipAddress:      "172.18.0.5",
			networks:       []dto.ContainerNetworkAttachment{{Network: "br-1234abcd", IPAddress: "172.18.0.5"}},
			ports:          []dto.PortMapping{{PrivatePort: 8080, PublicPort: 28080, Type: "tcp"}},
			networkDrivers: map[string]string{"br-1234abcd": "bridge"},
			lanIP:          "192.168.1.50",
			wantWebUI:      "http://192.168.1.50:28080/",
		},
		{
			name:           "user-defined bridge with unmapped port omits WebUI",
			rawWebUI:       "http://[IP]:[PORT:8080]/",
			networkMode:    "media_bridge",
			ipAddress:      "172.18.0.6",
			networks:       []dto.ContainerNetworkAttachment{{Network: "media_bridge", IPAddress: "172.18.0.6"}},
			networkDrivers: map[string]string{"media_bridge": "bridge"},
			lanIP:          "192.168.1.50",
			wantWebUI:      "",
		},
		{
			name:           "empty networkMode falls back to attached direct LAN network",
			rawWebUI:       "http://[IP]:[PORT:8080]/",
			networkMode:    "",
			networks:       []dto.ContainerNetworkAttachment{{Network: "custom_macvlan", IPAddress: "192.168.1.222"}},
			networkDrivers: map[string]string{"custom_macvlan": "macvlan"},
			lanIP:          "192.168.1.50",
			wantWebUI:      "http://192.168.1.222:8080/",
		},
		{
			name:        "default networkMode alias maps to bridge",
			rawWebUI:    "http://[IP]:[PORT:80]/",
			networkMode: "default",
			networks:    []dto.ContainerNetworkAttachment{{Network: "bridge", IPAddress: "172.17.0.9"}},
			ports:       []dto.PortMapping{{PrivatePort: 80, PublicPort: 8081, Type: "tcp"}},
			lanIP:       "192.168.1.50",
			wantWebUI:   "http://192.168.1.50:8081/",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := dto.ContainerInfo{
				Name:         "app",
				NetworkMode:  tt.networkMode,
				IPAddress:    tt.ipAddress,
				Networks:     tt.networks,
				Ports:        tt.ports,
				PortMappings: tt.portMappings,
			}
			entry := usertemplate.Entry{
				Path:     "/templates/my-app.xml",
				Template: usertemplate.Template{WebUIs: []string{tt.rawWebUI}},
			}
			EnrichContainerFromTemplateEntryWithNetworks(
				&info,
				nil,
				entry,
				true,
				func() string { return tt.lanIP },
				tt.networkDrivers,
				true,
			)
			if info.WebUIURL != tt.wantWebUI {
				t.Errorf("WebUIURL = %q, want %q", info.WebUIURL, tt.wantWebUI)
			}
		})
	}
}

func TestDockerCollectorResolvesDirectLANWebUIFromNetworkList(t *testing.T) {
	dockerHost := startUnixDockerCollectorServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.51")
		case strings.HasSuffix(r.URL.Path, "/networks"):
			_, _ = w.Write([]byte(`[
				{"Id":"net-vlan20","Name":"vlan20","Driver":"macvlan"},
				{"Id":"net-v6","Name":"ipvlan_v6","Driver":"ipvlan"},
				{"Id":"net-br","Name":"custom_br","Driver":"bridge"}
			]`))
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[
				{"Id":"aaaaaaaaaaaa0001","Names":["/pihole"],"Image":"pihole/pihole:latest","State":"running","HostConfig":{"NetworkMode":"vlan20"},"Ports":[]},
				{"Id":"bbbbbbbbbbbb0002","Names":["/v6app"],"Image":"example/v6:latest","State":"running","HostConfig":{"NetworkMode":"ipvlan_v6"},"Ports":[]},
				{"Id":"cccccccccccc0003","Names":["/bridged"],"Image":"nginx:latest","State":"running","HostConfig":{"NetworkMode":"custom_br"},"Ports":[{"PrivatePort":80,"PublicPort":18080,"Type":"tcp"}]}
			]`))
		case strings.Contains(r.URL.Path, "/containers/aaaaaaaaaaaa0001/json"):
			_, _ = w.Write([]byte(`{
				"Id":"aaaaaaaaaaaa0001","Name":"/pihole","State":{"Status":"running"},
				"Config":{"Image":"pihole/pihole:latest"},
				"HostConfig":{"NetworkMode":"vlan20"},
				"NetworkSettings":{"Networks":{"vlan20":{"NetworkID":"net-vlan20","IPAddress":"192.168.20.53"}}}
			}`))
		case strings.Contains(r.URL.Path, "/containers/bbbbbbbbbbbb0002/json"):
			_, _ = w.Write([]byte(`{
				"Id":"bbbbbbbbbbbb0002","Name":"/v6app","State":{"Status":"running"},
				"Config":{"Image":"example/v6:latest"},
				"HostConfig":{"NetworkMode":"ipvlan_v6"},
				"NetworkSettings":{"Networks":{"ipvlan_v6":{"NetworkID":"net-v6","GlobalIPv6Address":"fd00::53"}}}
			}`))
		case strings.Contains(r.URL.Path, "/containers/cccccccccccc0003/json"):
			_, _ = w.Write([]byte(`{
				"Id":"cccccccccccc0003","Name":"/bridged","State":{"Status":"running"},
				"Config":{"Image":"nginx:latest"},
				"HostConfig":{"NetworkMode":"custom_br"},
				"NetworkSettings":{"Networks":{"custom_br":{"NetworkID":"net-br","IPAddress":"172.20.0.5"}}}
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Setenv("DOCKER_HOST", dockerHost)

	tplDir := t.TempDir()
	for name, xml := range map[string]string{
		"my-pihole.xml":  `<Container><Name>pihole</Name><WebUI>http://[IP]:[PORT:80]/admin</WebUI></Container>`,
		"my-v6app.xml":   `<Container><Name>v6app</Name><WebUI>http://[IP]:[PORT:8080]/</WebUI></Container>`,
		"my-bridged.xml": `<Container><Name>bridged</Name><WebUI>http://[IP]:[PORT:80]/</WebUI></Container>`,
	} {
		if err := os.WriteFile(filepath.Join(tplDir, name), []byte(xml), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	hub := domain.NewEventBus(10)
	updates := hub.Sub(constants.TopicContainerListUpdate.Name)
	defer hub.Unsub(updates)

	c := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	c.templatesDir = tplDir
	c.lanIPFn = func() string { return "192.168.1.50" }
	defer c.Close()

	if err := c.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	containers := (<-updates).([]*dto.ContainerInfo)
	byName := make(map[string]*dto.ContainerInfo, len(containers))
	for _, ci := range containers {
		byName[ci.Name] = ci
	}

	if got := byName["pihole"].WebUIURL; got != "http://192.168.20.53:80/admin" {
		t.Errorf("pihole WebUIURL = %q, want http://192.168.20.53:80/admin", got)
	}
	if got := byName["v6app"].WebUIURL; got != "http://[fd00::53]:8080/" {
		t.Errorf("v6app WebUIURL = %q, want http://[fd00::53]:8080/", got)
	}
	if got := byName["bridged"].WebUIURL; got != "http://192.168.1.50:18080/" {
		t.Errorf("bridged WebUIURL = %q, want http://192.168.1.50:18080/", got)
	}
}

func TestDockerCollectorSkipsLocalHostMetadataOnRemoteDaemon(t *testing.T) {
	autostartPath := filepath.Join(t.TempDir(), "unraid-autostart")
	if err := os.WriteFile(autostartPath, []byte("plex 30\ncomposeapp 10\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetDockerAutostartFile(autostartPath))

	tplDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tplDir, "my-plex.xml"), []byte(`<Container>
		<Name>plex</Name>
		<WebUI>http://[IP]:[PORT:32400]/web</WebUI>
		<Support>https://forums.unraid.net/topic/plex</Support>
		<Shell>bash</Shell>
	</Container>`), 0o600); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.51")
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[
				{
					"Id":"aaaaaaaaaaaa0001","Names":["/plex"],"Image":"plex:latest","State":"running",
					"HostConfig":{"NetworkMode":"bridge"},
					"Ports":[{"PrivatePort":32400,"PublicPort":32400,"Type":"tcp"}],
					"Labels":{"net.unraid.docker.webui":"http://[IP]:[PORT:32400]/web"}
				},
				{
					"Id":"bbbbbbbbbbbb0002","Names":["/composeapp"],"Image":"nginx:latest","State":"running",
					"HostConfig":{"NetworkMode":"bridge"},
					"Ports":[],
					"Labels":{"com.docker.compose.project":"remote-stack","net.unraid.docker.webui":"https://remote.example.com/ui"}
				},
				{
					"Id":"cccccccccccc0003","Names":["/remote-direct"],"Image":"app:latest","State":"exited",
					"HostConfig":{"NetworkMode":"bridge"},
					"Ports":[],
					"Labels":{"net.unraid.docker.webui":"https://direct.example.com/"}
				}
			]`))
		case strings.Contains(r.URL.Path, "/containers/aaaaaaaaaaaa0001/json"):
			_, _ = w.Write([]byte(`{"Id":"aaaaaaaaaaaa0001","Name":"/plex","State":{"Status":"running"},"Config":{"Image":"plex:latest","Labels":{"net.unraid.docker.webui":"http://[IP]:[PORT:32400]/web"}},"HostConfig":{"NetworkMode":"bridge"}}`))
		case strings.Contains(r.URL.Path, "/containers/bbbbbbbbbbbb0002/json"):
			_, _ = w.Write([]byte(`{"Id":"bbbbbbbbbbbb0002","Name":"/composeapp","State":{"Status":"running"},"Config":{"Image":"nginx:latest","Labels":{"com.docker.compose.project":"remote-stack","net.unraid.docker.webui":"https://remote.example.com/ui"}},"HostConfig":{"NetworkMode":"bridge"}}`))
		case strings.HasSuffix(r.URL.Path, "/json"):
			_, _ = w.Write([]byte(`{"Id":"cccccccccccc0003","Name":"/remote-direct","State":{"Status":"exited"},"Config":{"Image":"app:latest"},"HostConfig":{"NetworkMode":"bridge"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	for _, scheme := range []string{"http://", "tcp://"} {
		t.Run("remote_"+strings.TrimSuffix(scheme, "://"), func(t *testing.T) {
			t.Setenv("DOCKER_HOST", strings.Replace(server.URL, "http://", scheme, 1))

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
			defer c.Close()

			if err := c.Refresh(t.Context()); err != nil {
				t.Fatalf("Refresh() error = %v", err)
			}
			containers := (<-updates).([]*dto.ContainerInfo)
			byName := make(map[string]*dto.ContainerInfo, len(containers))
			for _, ci := range containers {
				byName[ci.Name] = ci
			}

			if got := lanCalls.Load(); got != 0 {
				t.Errorf("lanIPFn called %d times on remote daemon, want 0", got)
			}

			plex := byName["plex"]
			if plex.AutoStart || plex.AutoStartOrder != 0 || plex.AutoStartWait != 0 {
				t.Errorf("remote plex must not inherit local autostart: %+v", plex)
			}
			if plex.TemplatePath != "" || plex.SupportURL != "" || plex.Shell != "" || plex.WebUIURL != "" {
				t.Errorf("remote plex must not inherit local template or host IP: %+v", plex)
			}
			if plex.ManagedBy != dto.ContainerManagedByOther || !plex.IsOrphaned {
				t.Errorf("remote plex origin = (%q, orphaned=%v), want (other, true)", plex.ManagedBy, plex.IsOrphaned)
			}

			compose := byName["composeapp"]
			if compose.AutoStart || compose.TemplatePath != "" {
				t.Errorf("remote composeapp must not inherit local autostart/template: %+v", compose)
			}
			if compose.ManagedBy != dto.ContainerManagedByCompose || compose.IsOrphaned {
				t.Errorf("remote composeapp origin = (%q, orphaned=%v), want (compose, false)", compose.ManagedBy, compose.IsOrphaned)
			}
			if compose.WebUIURL != "https://remote.example.com/ui" {
				t.Errorf("remote composeapp non-[IP] label WebUIURL = %q, want https://remote.example.com/ui", compose.WebUIURL)
			}

			direct := byName["remote-direct"]
			if direct.WebUIURL != "https://direct.example.com/" {
				t.Errorf("remote-direct non-[IP] label WebUIURL = %q, want https://direct.example.com/", direct.WebUIURL)
			}
		})
	}
}

func TestTemplateEnrichmentEdgeCasesAndCoverage(t *testing.T) {
	// Nil safety across exported and internal helpers.
	EnrichContainerFromTemplates(context.Background(), nil, nil, "", nil)
	EnrichContainerFromTemplateEntry(nil, nil, usertemplate.Entry{}, false, nil)
	EnrichContainerFromTemplateEntryWithNetworks(nil, nil, usertemplate.Entry{}, false, nil, nil, true)
	applyDockerTemplateMetadata(nil, nil, "", usertemplate.Entry{}, false, nil, nil, true)
	if ip, ok := resolveDirectLANAddress(nil, "br0", nil); ip != "" || ok {
		t.Errorf("resolveDirectLANAddress(nil) = (%q, %v), want empty, false", ip, ok)
	}

	// Empty container list short-circuits cleanly.
	c := NewDockerCollector(&domain.Context{}, nil)
	c.enrichDockerTemplates(context.Background(), nil, nil, true)
	if got := c.listNetworkDrivers(context.Background()); got != nil {
		t.Errorf("listNetworkDrivers with nil client = %v, want nil", got)
	}

	// Nil lanIPFn with [IP] returns empty WebUIURL.
	info := dto.ContainerInfo{Name: "app", NetworkMode: "host"}
	EnrichContainerFromTemplateEntry(&info, map[string]string{
		dockerWebUILabel: "http://[IP]:[PORT:8080]/",
	}, usertemplate.Entry{Path: "/tmp/app.xml"}, true, nil)
	if info.WebUIURL != "" {
		t.Errorf("expected empty WebUIURL with nil lanIPFn, got %q", info.WebUIURL)
	}

	// Template without <WebUI> falls back to label net.unraid.docker.webui.
	info = dto.ContainerInfo{Name: "app", NetworkMode: "host"}
	EnrichContainerFromTemplateEntry(&info, map[string]string{
		dockerWebUILabel: "http://[IP]:[PORT:8080]/ui",
	}, usertemplate.Entry{Path: "/tmp/app.xml"}, true, func() string { return "192.168.1.50" })
	if info.WebUIURL != "http://192.168.1.50:8080/ui" {
		t.Errorf("label fallback WebUIURL = %q, want http://192.168.1.50:8080/ui", info.WebUIURL)
	}

	// Remote EnrichContainerFromTemplateEntryWithNetworks ignores local template & [IP].
	info = dto.ContainerInfo{Name: "app", NetworkMode: "host"}
	EnrichContainerFromTemplateEntryWithNetworks(&info, map[string]string{
		dockerWebUILabel: "https://safe.example.com/",
	}, usertemplate.Entry{Path: "/boot/tpl.xml", Template: usertemplate.Template{Supports: []string{"https://example.com/support"}}}, true, func() string { return "192.168.1.50" }, nil, false)
	if info.TemplatePath != "" || info.ManagedBy != dto.ContainerManagedByOther || info.WebUIURL != "https://safe.example.com/" {
		t.Errorf("remote EnrichContainerFromTemplateEntryWithNetworks = %+v", info)
	}

	// UDP-only Ports and malformed/UDP PortMappings fallback.
	udpOnly := dto.ContainerInfo{
		Name:        "udpapp",
		NetworkMode: "bridge",
		Ports:       []dto.PortMapping{{PrivatePort: 53, PublicPort: 1053, Type: "udp"}},
	}
	if got := resolveWebUIURL("http://[IP]:[PORT:53]/", &udpOnly, "bridge", func() string { return "192.168.1.50" }, nil, true); got != "http://192.168.1.50:1053/" {
		t.Errorf("UDP Ports fallback = %q, want http://192.168.1.50:1053/", got)
	}

	pmFallback := dto.ContainerInfo{
		Name:        "pmapp",
		NetworkMode: "bridge",
		PortMappings: []string{
			"invalid-no-colon",
			"18080:notanint/tcp",
			"99999:8080/tcp",
			"badhost:8080/tcp",
			"28080:8080/udp",
		},
	}
	if got := resolveWebUIURL("http://[IP]:[PORT:8080]/", &pmFallback, "bridge", func() string { return "192.168.1.50" }, nil, true); got != "http://192.168.1.50:28080/" {
		t.Errorf("UDP PortMappings fallback = %q, want http://192.168.1.50:28080/", got)
	}

	// Invalid placeholder ports & oversized/invalid URLs.
	for _, bad := range []string{
		"",
		"http://example.com/" + strings.Repeat("a", maxContainerURLLen),
		"http://[IP]:[PORT:0]/",
		"http://[IP]:[PORT:99999]/",
		"http://[hostname]:8080/",
		"http://example.com/\x00bad",
		"http://example.com/<script>",
		"http://[magicdns]/ui",
	} {
		if got := resolveWebUIURL(bad, &udpOnly, "host", func() string { return "192.168.1.50" }, nil, true); got != "" {
			t.Errorf("resolveWebUIURL(%q) = %q, want empty", bad, got)
		}
	}

	// Cache eviction when exceeding maxCachedTemplate.
	cache := newDockerTemplateCache()
	for i := range maxCachedTemplate {
		cache.entries["key-"+string(rune('a'+i%26))+strings.Repeat("x", i%17)+strings.Repeat("y", i/17)] = cachedUserTemplate{}
	}
	// Ensure len >= maxCachedTemplate directly before read triggers clear().
	for len(cache.entries) < maxCachedTemplate {
		cache.entries[strings.Repeat("z", len(cache.entries)+1)] = cachedUserTemplate{}
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "one.xml")
	if err := os.WriteFile(p, []byte(`<Container><Name>one</Name></Container>`), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("ReadDir: %v, len=%d", err, len(entries))
	}
	tpl, err := cache.read(p, entries[0])
	if err != nil || !tpl.Named("one") {
		t.Fatalf("cache.read after eviction = (%+v, %v)", tpl, err)
	}
	if len(cache.entries) != 1 {
		t.Errorf("cache len after eviction = %d, want 1", len(cache.entries))
	}
}

func TestDockerCollectorCanceledDuringNetworkListDoesNotPublish(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	socketDir, err := os.MkdirTemp("/tmp", "uma-dt-cancel-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socket := filepath.Join(socketDir, "docker.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/_ping"):
				w.Header().Set("API-Version", "1.51")
			case strings.HasSuffix(r.URL.Path, "/containers/json"):
				_, _ = w.Write([]byte(`[{"Id":"aaaaaaaaaaaa0001","Names":["/plex"],"Image":"plex:latest","State":"running","HostConfig":{"NetworkMode":"br0"}}]`))
			case strings.Contains(r.URL.Path, "/containers/aaaaaaaaaaaa0001/json"):
				_, _ = w.Write([]byte(`{"Id":"aaaaaaaaaaaa0001","Name":"/plex","State":{"Status":"running"},"Config":{"Image":"plex:latest"},"HostConfig":{"NetworkMode":"br0"}}`))
			case strings.HasSuffix(r.URL.Path, "/networks"):
				cancel()
				<-r.Context().Done()
			default:
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	t.Setenv("DOCKER_HOST", "unix://"+socket)

	hub := domain.NewEventBus(10)
	updates := hub.Sub(constants.TopicContainerListUpdate.Name)
	defer hub.Unsub(updates)

	c := NewDockerCollector(&domain.Context{Hub: hub}, nil)
	c.templatesDir = t.TempDir()
	defer c.Close()

	if err := c.Refresh(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Refresh() error = %v, want context.Canceled", err)
	}
	select {
	case msg := <-updates:
		t.Fatalf("expected no published snapshot on canceled Refresh, got %#v", msg)
	default:
	}
}

func TestTemplateOriginAmbiguousLabelledAndFailedIndex(t *testing.T) {
	dupDir := t.TempDir()
	for _, name := range []string{"my-plex.xml", "my-plex-backup.xml", "my-plex-old.xml"} {
		if err := os.WriteFile(filepath.Join(dupDir, name), []byte(`<Container><Name>plex</Name><Shell>bash</Shell></Container>`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	emptyDir := t.TempDir()
	missingDir := filepath.Join(emptyDir, "missing")
	managed := map[string]string{"net.unraid.docker.managed": "dockerman"}

	tests := []struct {
		name         string
		dir          string
		labels       map[string]string
		wantManaged  string
		wantOrphaned bool
	}{
		{"several templates share the name", dupDir, nil, dto.ContainerManagedByDockerMan, false},
		{"managed label without template", emptyDir, managed, dto.ContainerManagedByDockerMan, false},
		{"other managed label value", emptyDir, map[string]string{"net.unraid.docker.managed": "other"}, dto.ContainerManagedByOther, true},
		{"no template or label", emptyDir, nil, dto.ContainerManagedByOther, true},
		{"failed index", missingDir, nil, dto.ContainerManagedByOther, false},
		{"failed index with managed label", missingDir, managed, dto.ContainerManagedByDockerMan, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			check := func(source string, info dto.ContainerInfo) {
				t.Helper()
				if info.ManagedBy != tt.wantManaged || info.IsOrphaned != tt.wantOrphaned || info.TemplatePath != "" || info.Shell != "" {
					t.Errorf("%s origin = (%q, orphaned=%v, path=%q, shell=%q), want (%q, %v, empty, empty)",
						source, info.ManagedBy, info.IsOrphaned, info.TemplatePath, info.Shell, tt.wantManaged, tt.wantOrphaned)
				}
			}

			single := dto.ContainerInfo{Name: "plex"}
			EnrichContainerFromTemplates(t.Context(), &single, tt.labels, tt.dir, nil)
			check("single lookup", single)

			listed := &dto.ContainerInfo{Name: "plex", FullID: "plex-id"}
			c := &DockerCollector{templatesDir: tt.dir}
			c.enrichDockerTemplates(t.Context(), []*dto.ContainerInfo{listed}, []container.Summary{{ID: "plex-id", Labels: tt.labels}}, true)
			check("collector index", *listed)
		})
	}
}
