package api

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/communityapps"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/internal/communityappstest"
)

const dockerDetailTemplateDir = "boot/config/plugins/dockerMan/templates-user/"

func TestDockerDetailResolvesReplacementBeforeCollectorRefresh(t *testing.T) {
	server, _ := setupTestServer()
	root := t.TempDir()
	server.SetCommunityAppsService(communityapps.NewService(nil, communityapps.ServiceOptions{HostRoot: root}))
	communityappstest.WriteFile(t, root, dockerDetailTemplateDir+"my-heimdall.xml", `<Container version="2">
		<Name>heimdall</Name>
		<Repository>lscr.io/linuxserver/heimdall</Repository>
		<TemplateURL>https://raw.githubusercontent.com/linuxserver/templates/main/unraid/heimdall.xml</TemplateURL>
	</Container>`)
	current := `{
		"Id":"2222222222221111111111111111111111111111111111111111111111111111",
		"Name":"/heimdall",
		"State":{"Status":"running","Running":true,"StartedAt":"2026-11-18T00:00:00Z"},
		"Config":{"Image":"lscr.io/linuxserver/heimdall","Labels":{"net.unraid.docker.managed":"dockerman"}},
		"HostConfig":{"NetworkMode":"my-bridge","Memory":67108864,"RestartPolicy":{"Name":"unless-stopped"},"PortBindings":{"80/tcp":[{"HostIp":"127.0.0.1","HostPort":"18081"}]}},
		"Mounts":[{"Source":"/mnt/user/appdata/heimdall","Destination":"/config","Mode":"rw"}],
		"NetworkSettings":{"Networks":{"my-bridge":{"NetworkID":"bridge-id","IPAddress":"192.0.2.10"}},
			"Ports":{"80/tcp":[{"HostIp":"127.0.0.1","HostPort":"18081"}]}}
	}`
	communityappstest.UseDockerInspectEngine(t, map[string]string{
		"heimdall": current, "222222222222": current,
		"2222222222221111111111111111111111111111111111111111111111111111": current,
	})
	cache := []dto.ContainerInfo{{ID: "111111111111", Name: "heimdall", Image: "sha256:old", MemoryUsage: 999}}
	server.dockerCache.Store(&cache)

	for _, ref := range []string{"heimdall", "222222222222", "2222222222221111111111111111111111111111111111111111111111111111"} {
		t.Run(ref, func(t *testing.T) {
			response := dockerDetailRequest(server, ref)
			if response.Code != http.StatusOK {
				t.Fatalf("Docker detail status = %d: %s", response.Code, response.Body.String())
			}
			var result struct {
				dto.ContainerInfo
				CatalogLink string `json:"catalog_link"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.ID != "222222222222" || result.Name != "heimdall" || result.State != "running" ||
				result.Image != "lscr.io/linuxserver/heimdall" || result.MemoryUsage != 0 ||
				result.CatalogLink != "https://raw.githubusercontent.com/linuxserver/templates/main/unraid/heimdall.xml" {
				t.Fatalf("detail did not describe the live CA container: %+v", result)
			}
			if result.NetworkMode != "my-bridge" || result.IPAddress != "192.0.2.10" || result.RestartPolicy != "unless-stopped" ||
				result.ConfiguredMemoryLimit == nil || *result.ConfiguredMemoryLimit != 67108864 ||
				len(result.Ports) != 1 || result.Ports[0].PublicPort != 18081 ||
				len(result.PortMappings) != 1 || result.PortMappings[0] != "18081:80/tcp" ||
				len(result.VolumeMappings) != 1 || result.VolumeMappings[0].HostPath != "/mnt/user/appdata/heimdall" {
				t.Fatalf("replacement settings were unavailable before collection: %+v", result.ContainerInfo)
			}
		})
	}
	if response := dockerDetailRequest(server, "111111111111"); response.Code != http.StatusNotFound {
		t.Fatalf("stale ID was still returned: %d %s", response.Code, response.Body.String())
	}
}

func dockerDetailRequest(server *Server, ref string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	server.router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/docker/"+ref, nil))
	return response
}

func TestDockerDetailUsesOnlySafeNativeTemplateProvenance(t *testing.T) {
	const publicLink = "https://example.com/templates/heimdall.xml"
	const managed = `{"Id":"2222222222220001","Name":"/heimdall","Config":{"Image":"lscr.io/linuxserver/heimdall:latest","Env":["SECRET=fixture-secret"],"Labels":{"net.unraid.docker.managed":"dockerman"}},"State":{"Status":"exited"}}` // pragma: allowlist secret (synthetic fixture value)
	const unmanaged = `{"Id":"3333333333330002","Name":"/heimdall-b","Config":{"Image":"lscr.io/linuxserver/heimdall"},"State":{"Status":"running"}}`
	communityappstest.UseDockerInspectEngine(t, map[string]string{"heimdall": managed, "heimdall-b": unmanaged})

	for _, tc := range []struct {
		name, file, xml, ref, want string
		duplicate                  bool
		symlink                    bool
	}{
		{name: "arbitrary native filename", file: "alternate.xml", xml: nativeOriginFixture("heimdall", publicLink), want: publicLink},
		{name: "nested native filename", file: "saved/alternate.xml", xml: nativeOriginFixture("heimdall", publicLink), want: publicLink},
		{name: "hidden directory", file: ".backup/alternate.xml", xml: nativeOriginFixture("heimdall", publicLink)},
		{name: "ambiguous XML name", xml: nativeOriginFixture("heimdall", publicLink), duplicate: true},
		{name: "different name same image", xml: nativeOriginFixture("heimdall-b", publicLink)},
		{name: "unmanaged same image", ref: "heimdall-b", xml: nativeOriginFixture("heimdall-b", publicLink)},
		{name: "no template"},
		{name: "no link", xml: "<Container><Name>heimdall</Name></Container>"},
		{name: "empty link", xml: nativeOriginFixture("heimdall", "")},
		{name: "invalid scheme", xml: nativeOriginFixture("heimdall", "file:///fixture-secret")},
		{name: "URL credentials", xml: nativeOriginFixture("heimdall", "https://user:fixture-secret@example.com/heimdall.xml")},
		{name: "URL query token", xml: nativeOriginFixture("heimdall", publicLink+"?token=fixture-secret")},
		{name: "URL fragment token", xml: nativeOriginFixture("heimdall", publicLink+"#fixture-secret")},
		{name: "WebUI placeholder is not a catalog host", xml: nativeOriginFixture("heimdall", "http://[IP]:[PORT:80]")},
		{name: "unclosed XML", xml: nativeOriginFixture("heimdall", publicLink) + "<"},
		{name: "multiple roots", xml: nativeOriginFixture("heimdall", publicLink) + "<Container/>"},
		{name: "trailing text", xml: nativeOriginFixture("heimdall", publicLink) + "fixture-secret"},
		{name: "external entity declaration", xml: `<!DOCTYPE Container SYSTEM "file:///fixture-secret">` + nativeOriginFixture("heimdall", publicLink)},
		{name: "duplicate link elements", xml: "<Container><Name>heimdall</Name><TemplateURL>" + publicLink + "</TemplateURL><TemplateURL>fixture-secret</TemplateURL></Container>"},
		{name: "oversized file", xml: nativeOriginFixture("heimdall", publicLink) + strings.Repeat(" ", 1<<20)},
		{name: "symlinked template", xml: nativeOriginFixture("heimdall", publicLink), symlink: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := setupTestServer()
			root := t.TempDir()
			server.SetCommunityAppsService(communityapps.NewService(nil, communityapps.ServiceOptions{HostRoot: root}))
			filename := tc.file
			if filename == "" {
				filename = "my-heimdall.xml"
			}
			if tc.symlink {
				writeSymlinkedTemplate(t, root, filename, tc.xml)
			} else if tc.xml != "" {
				communityappstest.WriteFile(t, root, dockerDetailTemplateDir+filename, tc.xml)
			}
			if tc.duplicate {
				communityappstest.WriteFile(t, root, dockerDetailTemplateDir+"second.xml", tc.xml)
			}
			ref := tc.ref
			if ref == "" {
				ref = "heimdall"
			}
			response := dockerDetailRequest(server, ref)
			var detail dto.ContainerDetail
			if err := json.Unmarshal(response.Body.Bytes(), &detail); response.Code != http.StatusOK || err != nil {
				t.Fatalf("invalid lookup response (%d): %s", response.Code, response.Body.String())
			}
			if detail.CatalogLink != tc.want || detail.Name != ref || strings.Contains(response.Body.String(), "fixture-secret") {
				t.Fatalf("unexpected catalog provenance: %s", response.Body.String())
			}
			if tc.want == "" && strings.Contains(response.Body.String(), "catalog_link") {
				t.Fatalf("unknown origin did not omit catalog_link: %s", response.Body.String())
			}
		})
	}
}

func TestDockerDetailDoesNotReturnStaleIdentityOnEngineFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T)
	}{
		{name: "invalid Docker host", setup: func(t *testing.T) {
			t.Setenv("DOCKER_HOST", "invalid")
		}},
		{name: "unavailable Docker", setup: func(t *testing.T) {
			t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(t.TempDir(), "missing.sock"))
		}},
		{name: "malformed Docker response", setup: func(t *testing.T) {
			communityappstest.UseDockerInspectEngine(t, map[string]string{"heimdall": `{"Id":`})
		}},
		{name: "incomplete response", setup: func(t *testing.T) {
			communityappstest.UseDockerInspectEngine(t, map[string]string{"heimdall": `{"Id":"2222222222220001","Name":"/heimdall"}`})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t)
			server, _ := setupTestServer()
			cache := []dto.ContainerInfo{{ID: "111111111111", Name: "heimdall"}}
			server.dockerCache.Store(&cache)
			response := dockerDetailRequest(server, "heimdall")
			if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "111111111111") {
				t.Fatalf("expected live identity failure, got %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestDockerDetailRejectsInvalidReferenceBeforeOpeningEngine(t *testing.T) {
	t.Setenv("DOCKER_HOST", "invalid")
	server, _ := setupTestServer()
	t.Cleanup(server.Stop)
	response := dockerDetailRequest(server, "invalid!reference")
	if response.Code != http.StatusNotFound {
		t.Fatalf("invalid container reference returned %d: %s", response.Code, response.Body)
	}
}

func nativeOriginFixture(name, link string) string {
	return "<Container><Name>" + name + "</Name><Repository>lscr.io/linuxserver/heimdall</Repository><TemplateURL>" + link + "</TemplateURL></Container>"
}

func writeSymlinkedTemplate(t *testing.T, root, name, content string) {
	t.Helper()
	communityappstest.WriteFile(t, root, "outside.xml", content)
	dir := filepath.Join(root, dockerDetailTemplateDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "outside.xml"), filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

func TestDockerDetailPopulatesTemplateMetadataAndManagementOrigin(t *testing.T) {
	origLANIP := dockerDetailLANIPFn
	dockerDetailLANIPFn = func() string { return "192.168.1.50" }
	t.Cleanup(func() { dockerDetailLANIPFn = origLANIP })

	root := t.TempDir()
	server, _ := setupTestServer()
	server.SetCommunityAppsService(communityapps.NewService(nil, communityapps.ServiceOptions{HostRoot: root}))
	communityappstest.WriteFile(t, root, dockerDetailTemplateDir+"my-heimdall.xml", `<Container version="2">
		<Name>heimdall</Name>
		<WebUI>http://[IP]:[PORT:80]/</WebUI>
		<Support>https://forums.unraid.net/topic/heimdall/</Support>
		<Project>https://heimdall.site/</Project>
		<Registry>https://ghcr.io/linuxserver/heimdall</Registry>
		<Shell>bash</Shell>
	</Container>`)

	communityappstest.UseDockerInspectEngine(t, map[string]string{
		"heimdall": `{
			"Id":"2222222222221111111111111111111111111111111111111111111111111111",
			"Name":"/heimdall",
			"State":{"Status":"running","Running":true},
			"Config":{"Image":"lscr.io/linuxserver/heimdall","Labels":{"net.unraid.docker.managed":"dockerman"}},
			"HostConfig":{"NetworkMode":"bridge","PortBindings":{"80/tcp":[{"HostPort":"18081"}]}},
			"NetworkSettings":{"Ports":{"80/tcp":[{"HostPort":"18081"}]}}
		}`,
		"composeweb": `{
			"Id":"3333333333331111111111111111111111111111111111111111111111111111",
			"Name":"/composeweb",
			"State":{"Status":"running","Running":true},
			"Config":{"Image":"nginx:latest","Labels":{"com.docker.compose.project":"webstack","com.docker.compose.service":"web"}}
		}`,
		"orphan": `{
			"Id":"4444444444441111111111111111111111111111111111111111111111111111",
			"Name":"/orphan",
			"State":{"Status":"exited"},
			"Config":{"Image":"alpine:latest"}
		}`,
	})

	// DockerMan container
	resp := dockerDetailRequest(server, "heimdall")
	if resp.Code != http.StatusOK {
		t.Fatalf("heimdall status = %d: %s", resp.Code, resp.Body.String())
	}
	var detail dto.ContainerDetail
	if err := json.Unmarshal(resp.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	wantPath := filepath.Join(server.communityAppsService.UserTemplatesDir(), "my-heimdall.xml")
	if detail.ManagedBy != dto.ContainerManagedByDockerMan || detail.IsOrphaned ||
		detail.TemplatePath != wantPath ||
		detail.WebUIURL != "http://192.168.1.50:18081/" ||
		detail.SupportURL != "https://forums.unraid.net/topic/heimdall/" ||
		detail.ProjectURL != "https://heimdall.site/" ||
		detail.RegistryURL != "https://ghcr.io/linuxserver/heimdall" ||
		detail.Shell != "bash" {
		t.Fatalf("unexpected heimdall detail: %+v", detail.ContainerInfo)
	}

	// Compose container without template
	resp = dockerDetailRequest(server, "composeweb")
	if resp.Code != http.StatusOK {
		t.Fatalf("composeweb status = %d: %s", resp.Code, resp.Body.String())
	}
	var composeDetail dto.ContainerDetail
	if err := json.Unmarshal(resp.Body.Bytes(), &composeDetail); err != nil {
		t.Fatal(err)
	}
	if composeDetail.ManagedBy != dto.ContainerManagedByCompose || composeDetail.IsOrphaned {
		t.Fatalf("composeweb origin = (%q, orphaned=%v), want (compose, false)", composeDetail.ManagedBy, composeDetail.IsOrphaned)
	}
	if !strings.Contains(resp.Body.String(), `"is_orphaned":false`) {
		t.Errorf("composeweb JSON missing explicit is_orphaned:false: %s", resp.Body.String())
	}

	// Truly unmanaged container
	resp = dockerDetailRequest(server, "orphan")
	if resp.Code != http.StatusOK {
		t.Fatalf("orphan status = %d: %s", resp.Code, resp.Body.String())
	}
	var orphanDetail dto.ContainerDetail
	if err := json.Unmarshal(resp.Body.Bytes(), &orphanDetail); err != nil {
		t.Fatal(err)
	}
	if orphanDetail.ManagedBy != dto.ContainerManagedByOther || !orphanDetail.IsOrphaned {
		t.Fatalf("orphan origin = (%q, orphaned=%v), want (other, true)", orphanDetail.ManagedBy, orphanDetail.IsOrphaned)
	}
}

func TestDockerSizeEndpointReportsLogBytes(t *testing.T) {
	dir := t.TempDir()
	primary := filepath.Join(dir, "abc-json.log")
	if err := os.WriteFile(primary, make([]byte, 300), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(primary+".1", make([]byte, 150), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty-json.log")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	withLogs, _ := json.Marshal(map[string]any{
		"Id": "abcdef1234567890", "Name": "/plex", "Image": "sha256:img", // pragma: allowlist secret
		"LogPath": primary, "SizeRw": 100, "SizeRootFs": 5000,
	})
	withEmpty, _ := json.Marshal(map[string]any{
		"Id": "123456abcdef7890", "Name": "/empty", "Image": "sha256:img", // pragma: allowlist secret
		"LogPath": empty, "SizeRw": 10, "SizeRootFs": 500,
	})
	withoutLogs, _ := json.Marshal(map[string]any{
		"Id": "999999abcdef7890", "Name": "/nolog", "Image": "sha256:img",
		"LogPath": "", "SizeRw": 10, "SizeRootFs": 500,
	})
	communityappstest.UseDockerInspectEngine(t, map[string]string{
		"plex":  string(withLogs),
		"empty": string(withEmpty),
		"nolog": string(withoutLogs),
	})

	server, _ := setupTestServer()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/docker/plex/size", nil)
	rec := httptest.NewRecorder()
	server.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /docker/plex/size status = %d: %s", rec.Code, rec.Body.String())
	}
	var plexSize dto.ContainerSizeInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &plexSize); err != nil {
		t.Fatal(err)
	}
	if plexSize.SizeLog == nil || *plexSize.SizeLog != 450 {
		t.Fatalf("plex size_log_bytes = %v, want 450 (body: %s)", plexSize.SizeLog, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	server.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/docker/empty/size", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"size_log_bytes":0`) {
		t.Fatalf("empty log size response = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	server.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/docker/nolog/size", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "size_log_bytes") {
		t.Fatalf("missing log size response unexpectedly included size_log_bytes: %d %s", rec.Code, rec.Body.String())
	}
}

func TestDockerDetailSkipsAutostartOnRemoteDaemon(t *testing.T) {
	autostartPath := filepath.Join(t.TempDir(), "unraid-autostart")
	if err := os.WriteFile(autostartPath, []byte("remoteapp 45\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	restore := collectors.SetDockerAutostartFile(autostartPath)
	t.Cleanup(restore)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.56")
		case strings.Contains(r.URL.Path, "/containers/remoteapp/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"5555555555551111111111111111111111111111111111111111111111111111","Name":"/remoteapp","State":{"Status":"running"},"Config":{"Image":"alpine:latest"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", srv.URL)

	server, _ := setupTestServer()
	resp := dockerDetailRequest(server, "remoteapp")
	if resp.Code != http.StatusOK {
		t.Fatalf("remote detail status = %d: %s", resp.Code, resp.Body.String())
	}
	var detail dto.ContainerDetail
	if err := json.Unmarshal(resp.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.AutoStart || detail.AutoStartOrder != 0 || detail.AutoStartWait != 0 {
		t.Fatalf("remote Docker host must not read local unraid-autostart, got auto_start=%v order=%d wait=%d",
			detail.AutoStart, detail.AutoStartOrder, detail.AutoStartWait)
	}
}

func TestDockerDetailCacheMissPopulatesTemplateAndCatalogLinkTogether(t *testing.T) {
	origLANIP := dockerDetailLANIPFn
	dockerDetailLANIPFn = func() string { return "192.168.1.50" }
	t.Cleanup(func() { dockerDetailLANIPFn = origLANIP })

	root := t.TempDir()
	server, _ := setupTestServer()
	server.SetCommunityAppsService(communityapps.NewService(nil, communityapps.ServiceOptions{HostRoot: root}))
	communityappstest.WriteFile(t, root, dockerDetailTemplateDir+"my-managed.xml", `<Container version="2">
		<Name>managed</Name>
		<TemplateURL>https://example.com/templates/managed.xml</TemplateURL>
		<WebUI>http://[IP]:[PORT:8080]/</WebUI>
		<Support>https://forums.unraid.net/topic/managed/</Support>
		<Shell>bash</Shell>
	</Container>`)
	communityappstest.WriteFile(t, root, dockerDetailTemplateDir+"my-unlabeled.xml", `<Container version="2">
		<Name>unlabeled</Name>
		<TemplateURL>https://example.com/templates/unlabeled.xml</TemplateURL>
		<Support>https://forums.unraid.net/topic/unlabeled/</Support>
	</Container>`)

	communityappstest.UseDockerInspectEngine(t, map[string]string{
		"managed": `{
			"Id":"6666666666661111111111111111111111111111111111111111111111111111",
			"Name":"/managed",
			"State":{"Status":"running","Running":true},
			"Config":{"Image":"example/managed:latest","Labels":{"net.unraid.docker.managed":"dockerman"}},
			"HostConfig":{"NetworkMode":"bridge","PortBindings":{"8080/tcp":[{"HostPort":"18080"}]}},
			"NetworkSettings":{"Ports":{"8080/tcp":[{"HostPort":"18080"}]}}
		}`,
		"unlabeled": `{
			"Id":"7777777777771111111111111111111111111111111111111111111111111111",
			"Name":"/unlabeled",
			"State":{"Status":"exited"},
			"Config":{"Image":"example/unlabeled:latest"}
		}`,
	})

	// Managed dockerman container gets BOTH template metadata AND CatalogLink from one lookup.
	resp := dockerDetailRequest(server, "managed")
	if resp.Code != http.StatusOK {
		t.Fatalf("managed status = %d: %s", resp.Code, resp.Body.String())
	}
	var managed dto.ContainerDetail
	if err := json.Unmarshal(resp.Body.Bytes(), &managed); err != nil {
		t.Fatal(err)
	}
	if managed.ManagedBy != dto.ContainerManagedByDockerMan || managed.WebUIURL != "http://192.168.1.50:18080/" ||
		managed.SupportURL != "https://forums.unraid.net/topic/managed/" || managed.Shell != "bash" ||
		managed.CatalogLink != "https://example.com/templates/managed.xml" {
		t.Fatalf("unexpected managed detail: %+v", managed)
	}

	// Container without net.unraid.docker.managed=dockerman still preserves CatalogLink="" semantics.
	resp = dockerDetailRequest(server, "unlabeled")
	if resp.Code != http.StatusOK {
		t.Fatalf("unlabeled status = %d: %s", resp.Code, resp.Body.String())
	}
	var unlabeled dto.ContainerDetail
	if err := json.Unmarshal(resp.Body.Bytes(), &unlabeled); err != nil {
		t.Fatal(err)
	}
	if unlabeled.CatalogLink != "" {
		t.Fatalf("unlabeled container must not expose CatalogLink, got %q", unlabeled.CatalogLink)
	}
	if unlabeled.ManagedBy != dto.ContainerManagedByDockerMan || unlabeled.SupportURL != "https://forums.unraid.net/topic/unlabeled/" {
		t.Fatalf("unexpected unlabeled template enrichment: %+v", unlabeled.ContainerInfo)
	}
}

func TestDockerDetailResolvesDirectLANWebUIViaNetworkInspect(t *testing.T) {
	origLANIP := dockerDetailLANIPFn
	dockerDetailLANIPFn = func() string { return "192.168.1.50" }
	t.Cleanup(func() { dockerDetailLANIPFn = origLANIP })

	var netInspectCalls atomic.Int32
	socketDir, err := os.MkdirTemp("", "uma-detail-")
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
				w.Header().Set("API-Version", "1.56")
			case strings.Contains(r.URL.Path, "/containers/pihole/json"):
				_, _ = w.Write([]byte(`{
					"Id":"8888888888881111111111111111111111111111111111111111111111111111",
					"Name":"/pihole",
					"State":{"Status":"running","Running":true},
					"Config":{"Image":"pihole/pihole:latest","Labels":{"net.unraid.docker.managed":"dockerman"}},
					"HostConfig":{"NetworkMode":"vlan20"},
					"NetworkSettings":{"Networks":{"vlan20":{"NetworkID":"net-vlan20","IPAddress":"10.0.20.99"}}}
				}`))
			case strings.Contains(r.URL.Path, "/networks/vlan20"):
				netInspectCalls.Add(1)
				_, _ = w.Write([]byte(`{"Id":"net-vlan20","Name":"vlan20","Driver":"macvlan"}`))
			default:
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	t.Setenv("DOCKER_HOST", "unix://"+socket)

	root := t.TempDir()
	server, _ := setupTestServer()
	server.SetCommunityAppsService(communityapps.NewService(nil, communityapps.ServiceOptions{HostRoot: root}))
	communityappstest.WriteFile(t, root, dockerDetailTemplateDir+"my-pihole.xml", `<Container version="2">
		<Name>pihole</Name>
		<WebUI>http://[IP]:[PORT:80]/admin</WebUI>
	</Container>`)

	// 1. Cache-miss resolves macvlan driver via NetworkInspect -> uses container IP 10.0.20.99 and port 80.
	resp := dockerDetailRequest(server, "pihole")
	if resp.Code != http.StatusOK {
		t.Fatalf("pihole detail status = %d: %s", resp.Code, resp.Body.String())
	}
	var detail dto.ContainerDetail
	if err := json.Unmarshal(resp.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.WebUIURL != "http://10.0.20.99:80/admin" {
		t.Fatalf("pihole WebUIURL = %q, want http://10.0.20.99:80/admin", detail.WebUIURL)
	}
	if netInspectCalls.Load() != 1 {
		t.Fatalf("NetworkInspect calls = %d, want 1 on network cache miss", netInspectCalls.Load())
	}

	// 2. When dockerNetworksCache already contains vlan20, NetworkInspect is skipped.
	server.dockerNetworksCache.Store(&dto.DockerNetworkList{
		Networks: []dto.DockerNetworkInfo{{ID: "net-vlan20", Name: "vlan20", Driver: "macvlan"}},
	})
	resp = dockerDetailRequest(server, "pihole")
	if resp.Code != http.StatusOK {
		t.Fatalf("pihole cached-net status = %d: %s", resp.Code, resp.Body.String())
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.WebUIURL != "http://10.0.20.99:80/admin" {
		t.Fatalf("pihole cached-net WebUIURL = %q, want http://10.0.20.99:80/admin", detail.WebUIURL)
	}
	if netInspectCalls.Load() != 1 {
		t.Fatalf("NetworkInspect calls = %d, want 1 (should reuse cached network driver)", netInspectCalls.Load())
	}
}

func TestDockerDetailSlowNetworkInspectPreservesTemplateBudget(t *testing.T) {
	origLANIP := dockerDetailLANIPFn
	dockerDetailLANIPFn = func() string { return "192.168.1.50" }
	t.Cleanup(func() { dockerDetailLANIPFn = origLANIP })

	origTimeout := dockerDetailNetworkInspectTimeout
	dockerDetailNetworkInspectTimeout = 50 * time.Millisecond
	t.Cleanup(func() { dockerDetailNetworkInspectTimeout = origTimeout })

	socketDir, err := os.MkdirTemp("/tmp", "uma-dn-slow-")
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
				w.Header().Set("API-Version", "1.56")
			case strings.Contains(r.URL.Path, "/containers/slownet/json"):
				_, _ = w.Write([]byte(`{
					"Id":"7777777777771111111111111111111111111111111111111111111111111111",
					"Name":"/slownet",
					"State":{"Status":"running","Running":true},
					"Config":{"Image":"app:latest","Labels":{"net.unraid.docker.managed":"dockerman"}},
					"HostConfig":{"NetworkMode":"slowcustom"},
					"NetworkSettings":{"Networks":{"slowcustom":{"NetworkID":"net-slow","IPAddress":"172.30.0.5"}},"Ports":{"8080/tcp":[{"HostPort":"18080"}]}}
				}`))
			case strings.Contains(r.URL.Path, "/networks/slowcustom"):
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
				}
			default:
				http.NotFound(w, r)
			}
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	t.Setenv("DOCKER_HOST", "unix://"+socket)

	root := t.TempDir()
	server, _ := setupTestServer()
	server.SetCommunityAppsService(communityapps.NewService(nil, communityapps.ServiceOptions{HostRoot: root}))
	communityappstest.WriteFile(t, root, dockerDetailTemplateDir+"my-slownet.xml", `<Container version="2">
		<Name>slownet</Name>
		<TemplateURL>https://example.com/templates/slownet.xml</TemplateURL>
		<WebUI>http://[IP]:[PORT:8080]/</WebUI>
		<Support>https://forums.unraid.net/topic/slownet/</Support>
	</Container>`)

	detail, err := server.GetDockerContainer(t.Context(), "slownet")
	if err != nil {
		t.Fatalf("GetDockerContainer() error = %v", err)
	}
	if detail == nil || detail.ManagedBy != dto.ContainerManagedByDockerMan || detail.IsOrphaned {
		t.Fatalf("slow NetworkInspect must not drop template metadata: got %+v", detail)
	}
	if detail.CatalogLink != "https://example.com/templates/slownet.xml" {
		t.Fatalf("CatalogLink = %q, want template URL", detail.CatalogLink)
	}
}
