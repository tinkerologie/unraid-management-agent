package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/internal/communityappstest"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/resourceicon"
)

const iconTestToken = "icon-test-token"

var iconTestPNG = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRicon")

// iconTestServer serves a Docker container and VM whose icons live in
// temporary Unraid icon directories, behind API token authentication.
func iconTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	base := t.TempDir()
	roots := resourceicon.Roots{
		DockerRAM: filepath.Join(base, "docker-ram"),
		VMBuiltin: filepath.Join(base, "vm-builtin"),
	}
	for _, dir := range []string{roots.DockerRAM, roots.VMBuiltin, filepath.Join(base, "outside")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dockerIcon := filepath.Join(roots.DockerRAM, "plex-icon.png")
	vmIcon := filepath.Join(roots.VMBuiltin, "windows.png")
	outside := filepath.Join(base, "outside", "secret.png")
	for _, path := range []string{dockerIcon, vmIcon, outside} {
		if err := os.WriteFile(path, iconTestPNG, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha256.Sum256(iconTestPNG)
	hash := hex.EncodeToString(sum[:])[:16]

	server := NewServer(&domain.Context{Config: domain.Config{APIToken: iconTestToken, WebSocketDisabled: true}})
	t.Cleanup(server.Stop)
	server.resourceIcons = resourceicon.New(roots)
	containers := []dto.ContainerInfo{
		{ID: "abc123def456", FullID: "abc123def456" + "0123456789abcdef0123456789abcdef0123456789abcdef0123", Name: "plex", State: "running", // pragma: allowlist secret
			ResourceIcon: dto.ResourceIcon{IconURL: "https://example.com/plex.png", HasLocalIcon: true, IconHash: hash, LocalIconPath: dockerIcon}},
		{ID: "fed321cba654", Name: "plain", State: "exited"}, // pragma: allowlist secret
		{ID: "0a0a0a0a0a0a", Name: "tampered", State: "exited",
			ResourceIcon: dto.ResourceIcon{HasLocalIcon: true, IconHash: hash, LocalIconPath: outside}},
	}
	server.dockerCache.Store(&containers)
	vms := []dto.VMInfo{
		{ID: "6a1f", Name: "Windows 11", State: "running",
			ResourceIcon: dto.ResourceIcon{HasLocalIcon: true, IconHash: hash, LocalIconPath: vmIcon}},
		{ID: "7b2e", Name: "Unknown OS", State: "shut off"},
	}
	server.vmsCache.Store(&vms)
	return server, hash
}

func iconRequest(t *testing.T, server *Server, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+iconTestToken)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rr := httptest.NewRecorder()
	server.GetRouter().ServeHTTP(rr, req)
	return rr
}

func TestResourceIconFieldsInPayloads(t *testing.T) {
	server, hash := iconTestServer(t)
	tests := []struct {
		name, path string
		index      int
		want       map[string]any
	}{
		{"docker list", "/api/v1/docker", 0, map[string]any{"icon_url": "https://example.com/plex.png", "has_local_icon": true, "icon_hash": hash}},
		{"docker list without icon", "/api/v1/docker", 1, map[string]any{}},
		{"vm list", "/api/v1/vm", 0, map[string]any{"has_local_icon": true, "icon_hash": hash}},
		{"vm list without icon", "/api/v1/vm", 1, map[string]any{}},
		{"vm detail by name", "/api/v1/vm/Windows%2011", -1, map[string]any{"has_local_icon": true, "icon_hash": hash}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := iconRequest(t, server, tt.path, nil)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rr.Code, rr.Body)
			}
			var item map[string]any
			if tt.index < 0 {
				if err := json.Unmarshal(rr.Body.Bytes(), &item); err != nil {
					t.Fatal(err)
				}
			} else {
				var items []map[string]any
				if err := json.Unmarshal(rr.Body.Bytes(), &items); err != nil {
					t.Fatal(err)
				}
				item = items[tt.index]
			}
			for _, key := range []string{"icon_url", "has_local_icon", "icon_hash"} {
				got, present := item[key]
				want, wanted := tt.want[key]
				if present != wanted || got != want {
					t.Errorf("%s = %v (present %v), want %v (present %v)", key, got, present, want, wanted)
				}
			}
			for key := range item {
				if key == "LocalIconPath" || key == "local_icon_path" {
					t.Errorf("payload exposes local icon path as %q", key)
				}
			}
		})
	}
}

func TestResourceIconEndpoints(t *testing.T) {
	server, hash := iconTestServer(t)
	etag := `"` + hash + `"`
	tests := []struct {
		name, path  string
		ifNoneMatch string
		status      int
	}{
		{"docker by name", "/api/v1/docker/plex/icon", "", http.StatusOK},
		{"docker by short id", "/api/v1/docker/abc123def456/icon", "", http.StatusOK},
		{"docker by full id", "/api/v1/docker/abc123def4560123456789abcdef0123456789abcdef0123456789abcdef0123/icon", "", http.StatusOK},
		{"vm by name", "/api/v1/vm/Windows%2011/icon", "", http.StatusOK},
		{"vm by id", "/api/v1/vm/6a1f/icon", "", http.StatusOK},
		{"docker not modified", "/api/v1/docker/plex/icon", etag, http.StatusNotModified},
		{"vm not modified in list", "/api/v1/vm/6a1f/icon", `"other", ` + etag, http.StatusNotModified},
		{"weak validator matches", "/api/v1/vm/6a1f/icon", "W/" + etag, http.StatusNotModified},
		{"wildcard validator matches", "/api/v1/vm/6a1f/icon", "*", http.StatusNotModified},
		{"stale validator", "/api/v1/docker/plex/icon", `"0000000000000000"`, http.StatusOK},
		{"docker without icon", "/api/v1/docker/plain/icon", "", http.StatusNotFound},
		{"docker unknown", "/api/v1/docker/missing/icon", "", http.StatusNotFound},
		{"docker invalid reference", "/api/v1/docker/plex..%5Cetc/icon", "", http.StatusNotFound},
		{"docker path outside roots", "/api/v1/docker/tampered/icon", "", http.StatusNotFound},
		{"vm without icon", "/api/v1/vm/Unknown%20OS/icon", "", http.StatusNotFound},
		{"vm unknown", "/api/v1/vm/missing/icon", "", http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headers := map[string]string{}
			if tt.ifNoneMatch != "" {
				headers["If-None-Match"] = tt.ifNoneMatch
			}
			rr := iconRequest(t, server, tt.path, headers)
			if rr.Code != tt.status {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tt.status, rr.Body)
			}
			if tt.status == http.StatusNotFound {
				if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
					t.Errorf("404 Content-Type = %q", ct)
				}
				return
			}
			for header, want := range map[string]string{
				"ETag":                   etag,
				"Cache-Control":          "private, max-age=3600",
				"X-Content-Type-Options": "nosniff",
			} {
				if got := rr.Header().Get(header); got != want {
					t.Errorf("%s = %q, want %q", header, got, want)
				}
			}
			if tt.status == http.StatusNotModified {
				if rr.Body.Len() != 0 {
					t.Errorf("304 body = %q, want empty", rr.Body)
				}
				return
			}
			if ct := rr.Header().Get("Content-Type"); ct != "image/png" {
				t.Errorf("Content-Type = %q, want image/png", ct)
			}
			if rr.Body.String() != string(iconTestPNG) {
				t.Errorf("body = %q, want icon bytes", rr.Body)
			}
		})
	}
}

func TestResourceIconEndpointsRequireAuthentication(t *testing.T) {
	server, _ := iconTestServer(t)
	for _, path := range []string{"/api/v1/docker/plex/icon", "/api/v1/vm/6a1f/icon"} {
		for name, auth := range map[string]string{"missing": "", "wrong": "Bearer wrong-token"} {
			t.Run(path+" "+name, func(t *testing.T) {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
				if auth != "" {
					req.Header.Set("Authorization", auth)
				}
				rr := httptest.NewRecorder()
				server.GetRouter().ServeHTTP(rr, req)
				if rr.Code != http.StatusUnauthorized {
					t.Errorf("status = %d, want 401", rr.Code)
				}
				if rr.Body.String() == string(iconTestPNG) {
					t.Error("unauthenticated request received icon bytes")
				}
			})
		}
	}
}

func TestResourceIconServesCurrentFileDigest(t *testing.T) {
	server, _ := iconTestServer(t)
	containers := server.GetDockerCache()
	changed := []byte("GIF89a\x01\x00\x01\x00changed")
	if err := os.WriteFile(containers[0].LocalIconPath, changed, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(changed)
	rr := iconRequest(t, server, "/api/v1/docker/plex/icon", nil)
	if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != "image/gif" {
		t.Fatalf("status %d type %q", rr.Code, rr.Header().Get("Content-Type"))
	}
	if got, want := rr.Header().Get("ETag"), `"`+hex.EncodeToString(sum[:])[:16]+`"`; got != want {
		t.Errorf("ETag = %q, want %q", got, want)
	}
}

func TestDockerDetailIncludesResourceIcon(t *testing.T) {
	server, _ := setupTestServer()
	ram := t.TempDir()
	if err := os.WriteFile(filepath.Join(ram, "heimdall-icon.png"), iconTestPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	server.resourceIcons = resourceicon.New(resourceicon.Roots{DockerRAM: ram})
	sum := sha256.Sum256(iconTestPNG)
	current := `{"Id":"3333333333331111111111111111111111111111111111111111111111111111","Name":"/heimdall",
		"State":{"Status":"running","Running":true},
		"Config":{"Image":"lscr.io/linuxserver/heimdall","Labels":{"net.unraid.docker.icon":"https://example.com/heimdall.png"}}}`
	communityappstest.UseDockerInspectEngine(t, map[string]string{"heimdall": current})

	response := dockerDetailRequest(server, "heimdall")
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body)
	}
	var detail map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail["icon_url"] != "https://example.com/heimdall.png" || detail["has_local_icon"] != true ||
		detail["icon_hash"] != hex.EncodeToString(sum[:])[:16] {
		t.Errorf("detail icon = %v %v %v", detail["icon_url"], detail["has_local_icon"], detail["icon_hash"])
	}
}
