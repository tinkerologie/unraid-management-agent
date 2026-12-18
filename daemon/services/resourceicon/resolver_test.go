package resourceicon

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

var (
	testPNG  = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRpng-body")
	testJPEG = []byte("\xff\xd8\xff\xe0\x00\x10JFIFjpeg-body")
	testGIF  = []byte("GIF89a\x01\x00\x01\x00gif-body")
	testWEBP = []byte("RIFF\x10\x00\x00\x00WEBPVP8 webp-body")
	testICO  = []byte("\x00\x00\x01\x00\x01\x00ico-body")
)

// testRoots lays out the allowlisted Unraid icon directories under a temporary root.
func testRoots(t *testing.T) (Roots, string) {
	t.Helper()
	base := t.TempDir()
	roots := Roots{
		DockerRAM:        filepath.Join(base, "usr/local/emhttp/state/plugins/dynamix.docker.manager/images"),
		DockerPersistent: filepath.Join(base, "var/lib/docker/unraid/images"),
		DockerTemplates:  filepath.Join(base, "boot/config/plugins/dockerMan/templates-user"),
		VMBuiltin:        filepath.Join(base, "usr/local/emhttp/plugins/dynamix.vm.manager/templates/images"),
		VMUser:           filepath.Join(base, "boot/config/plugins/dynamix.vm.manager/templates/images"),
	}
	for _, dir := range []string{roots.DockerRAM, roots.DockerPersistent, roots.DockerTemplates, roots.VMBuiltin, roots.VMUser} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return roots, base
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func shortHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

func TestReadServesAllowlistedRasterIcons(t *testing.T) {
	roots, _ := testRoots(t)
	tests := []struct {
		name, contentType string
		data              []byte
	}{
		{"png", "image/png", testPNG},
		{"jpeg", "image/jpeg", testJPEG},
		{"gif", "image/gif", testGIF},
		{"webp", "image/webp", testWEBP},
		{"ico", "image/x-icon", testICO},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(roots.DockerRAM, tt.name+"-icon.png")
			writeFile(t, path, tt.data)
			asset, err := New(roots).Read(path)
			if err != nil {
				t.Fatalf("Read() error = %v", err)
			}
			if asset.ContentType != tt.contentType || string(asset.Data) != string(tt.data) {
				t.Errorf("Read() = %q %q, want %q", asset.ContentType, asset.Data, tt.contentType)
			}
			// Independent digest: first 16 hex characters of SHA-256.
			if asset.Hash != shortHash(tt.data) {
				t.Errorf("Hash = %q, want %q", asset.Hash, shortHash(tt.data))
			}
		})
	}
}

func TestReadRejectsUnsafeIcons(t *testing.T) {
	roots, base := testRoots(t)
	outside := filepath.Join(base, "etc/secret.png")
	writeFile(t, outside, testPNG)
	writeFile(t, filepath.Join(roots.DockerRAM, "svg-icon.png"), []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`))
	writeFile(t, filepath.Join(roots.DockerRAM, "html-icon.png"), []byte(`<!DOCTYPE html><html><script>alert(1)</script></html>`))
	writeFile(t, filepath.Join(roots.DockerRAM, "text-icon.png"), []byte("plain text"))
	writeFile(t, filepath.Join(roots.DockerRAM, "empty-icon.png"), nil)
	writeFile(t, filepath.Join(roots.DockerRAM, "huge-icon.png"), append(append([]byte{}, testPNG...), make([]byte, MaxIconBytes)...))
	writeFile(t, filepath.Join(roots.DockerRAM, "max-icon.png"), append(append([]byte{}, testPNG...), make([]byte, MaxIconBytes-len(testPNG))...))
	if err := os.Symlink(outside, filepath.Join(roots.DockerRAM, "escape-icon.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "etc"), filepath.Join(roots.VMUser, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(roots.DockerRAM, "dir-icon.png"), 0o755); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		path string
	}{
		{"empty path", ""},
		{"relative path", "usr/local/emhttp/state/plugins/dynamix.docker.manager/images/svg-icon.png"},
		{"traversal out of root", roots.DockerRAM + "/../../../../../../etc/secret.png"},
		{"absolute path outside roots", outside},
		{"system file", "/etc/passwd"},
		{"null byte", roots.DockerRAM + "/a\x00.png"},
		{"symlink escape", filepath.Join(roots.DockerRAM, "escape-icon.png")},
		{"symlinked directory escape", filepath.Join(roots.VMUser, "linked", "secret.png")},
		{"svg disguised as png", filepath.Join(roots.DockerRAM, "svg-icon.png")},
		{"html disguised as png", filepath.Join(roots.DockerRAM, "html-icon.png")},
		{"text file", filepath.Join(roots.DockerRAM, "text-icon.png")},
		{"empty file", filepath.Join(roots.DockerRAM, "empty-icon.png")},
		{"oversized file", filepath.Join(roots.DockerRAM, "huge-icon.png")},
		{"directory", filepath.Join(roots.DockerRAM, "dir-icon.png")},
		{"missing file", filepath.Join(roots.DockerRAM, "missing-icon.png")},
		{"templates directory is not an icon root", filepath.Join(roots.DockerTemplates, "x.png")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := New(roots).Read(tt.path); err == nil {
				t.Errorf("Read(%q) succeeded, want rejection", tt.path)
			}
		})
	}

	t.Run("file at the 2 MiB cap", func(t *testing.T) {
		if _, err := New(roots).Read(filepath.Join(roots.DockerRAM, "max-icon.png")); err != nil {
			t.Errorf("Read() error = %v", err)
		}
	})
}

func TestReadFollowsSymlinksWithinRoots(t *testing.T) {
	roots, base := testRoots(t)
	// Unraid links /usr/local/emhttp/boot to /boot; a symlinked root still confines reads.
	linkedRoot := filepath.Join(base, "linked-user-images")
	if err := os.Symlink(roots.VMUser, linkedRoot); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(roots.VMUser, "custom.png"), testPNG)
	roots.VMUser = linkedRoot
	if _, err := New(roots).Read(filepath.Join(linkedRoot, "custom.png")); err != nil {
		t.Errorf("Read() through symlinked root error = %v", err)
	}
}

func TestExternalURL(t *testing.T) {
	tests := []struct {
		name, raw, want string
	}{
		{"https", "https://example.com/icons/plex.png", "https://example.com/icons/plex.png"},
		{"http with port", "http://192.0.2.10:8080/icon.png", "http://192.0.2.10:8080/icon.png"},
		{"surrounding spaces", "  https://example.com/a.png  ", "https://example.com/a.png"},
		{"uppercase scheme", "HTTPS://example.com/a.png", "HTTPS://example.com/a.png"},
		{"empty", "", ""},
		{"credentials", "https://user:pass@example.com/a.png", ""}, // pragma: allowlist secret
		{"user only", "https://user@example.com/a.png", ""},
		{"javascript scheme", "javascript:alert(1)", ""},
		{"data scheme", "data:image/png;base64,AAAA", ""},
		{"file scheme", "file:///etc/passwd", ""},
		{"ftp scheme", "ftp://example.com/a.png", ""},
		{"no host", "https:///a.png", ""},
		{"local path", "/boot/config/plugins/compose.manager/projects/app/icon.svg", ""},
		{"relative", "example.com/a.png", ""},
		{"control character", "https://example.com/a\n.png", ""},
		{"too long", "https://example.com/" + strings.Repeat("a", 4096), ""},
		{"unraid question fallback", "https://example.com/plugins/dynamix.docker.manager/images/question.png", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ExternalURL(tt.raw); got != tt.want {
				t.Errorf("ExternalURL(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestDockerIcon(t *testing.T) {
	roots, _ := testRoots(t)
	writeFile(t, filepath.Join(roots.DockerRAM, "plex-icon.png"), testPNG)
	writeFile(t, filepath.Join(roots.DockerPersistent, "sonarr-icon.png"), testJPEG)
	writeFile(t, filepath.Join(roots.DockerRAM, "unlabeled-icon.png"), testPNG)
	writeFile(t, filepath.Join(roots.DockerRAM, "question-icon.png"), testPNG)
	writeFile(t, filepath.Join(roots.DockerRAM, "svg-icon.png"), []byte("<svg/>"))
	writeFile(t, filepath.Join(roots.DockerTemplates, "my-radarr.xml"),
		[]byte("<?xml version=\"1.0\"?>\n<Container version=\"2\">\n  <Name>radarr</Name>\n  <Icon>https://example.com/radarr.png</Icon>\n</Container>\n"))
	writeFile(t, filepath.Join(roots.DockerTemplates, "my-mismatch.xml"),
		[]byte("<Container><Name>other</Name><Icon>https://example.com/other.png</Icon></Container>"))
	writeFile(t, filepath.Join(roots.DockerTemplates, "my-broken.xml"), []byte("<Container><Name>broken"))
	plexPath := filepath.Join(roots.DockerRAM, "plex-icon.png")
	sonarrPath := filepath.Join(roots.DockerPersistent, "sonarr-icon.png")

	tests := []struct {
		name   string
		cname  string
		labels map[string]string
		want   dto.ResourceIcon
	}{
		{"label URL with RAM cache", "plex", map[string]string{DockerIconLabel: "https://example.com/plex.png"},
			dto.ResourceIcon{IconURL: "https://example.com/plex.png", HasLocalIcon: true, IconHash: shortHash(testPNG), LocalIconPath: plexPath}},
		{"persistent cache when RAM cache is missing", "sonarr", map[string]string{DockerIconLabel: "https://example.com/sonarr.png"},
			dto.ResourceIcon{IconURL: "https://example.com/sonarr.png", HasLocalIcon: true, IconHash: shortHash(testJPEG), LocalIconPath: sonarrPath}},
		{"external URL without cached file", "lidarr", map[string]string{DockerIconLabel: "https://example.com/lidarr.png"},
			dto.ResourceIcon{IconURL: "https://example.com/lidarr.png"}},
		{"template icon when label is missing", "radarr", map[string]string{},
			dto.ResourceIcon{IconURL: "https://example.com/radarr.png"}},
		{"template for another container", "mismatch", nil, dto.ResourceIcon{}},
		{"malformed template", "broken", nil, dto.ResourceIcon{}},
		{"no configured icon ignores stale cache", "unlabeled", nil, dto.ResourceIcon{}},
		{"question fallback suppressed", "question", map[string]string{DockerIconLabel: "/plugins/dynamix.docker.manager/images/question.png"}, dto.ResourceIcon{}},
		{"local label path keeps cached icon", "plex", map[string]string{DockerIconLabel: "/boot/config/plugins/compose.manager/projects/plex/icon.svg"},
			dto.ResourceIcon{HasLocalIcon: true, IconHash: shortHash(testPNG), LocalIconPath: plexPath}},
		{"credentialed URL dropped", "lidarr", map[string]string{DockerIconLabel: "https://u:p@example.com/a.png"}, dto.ResourceIcon{}},
		{"svg cache rejected", "svg", map[string]string{DockerIconLabel: "https://example.com/a.svg"},
			dto.ResourceIcon{IconURL: "https://example.com/a.svg"}},
		{"traversal in name", "../../../../etc/passwd", map[string]string{DockerIconLabel: "https://example.com/a.png"},
			dto.ResourceIcon{IconURL: "https://example.com/a.png"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := New(roots).Docker(tt.cname, tt.labels); got != tt.want {
				t.Errorf("Docker(%q) = %+v, want %+v", tt.cname, got, tt.want)
			}
		})
	}
}

func TestDockerIconRefreshesChangedFile(t *testing.T) {
	roots, _ := testRoots(t)
	path := filepath.Join(roots.DockerRAM, "plex-icon.png")
	writeFile(t, path, testPNG)
	resolver := New(roots)
	labels := map[string]string{DockerIconLabel: "https://example.com/plex.png"}
	if got := resolver.Docker("plex", labels).IconHash; got != shortHash(testPNG) {
		t.Fatalf("IconHash = %q", got)
	}
	writeFile(t, path, testGIF)
	if got := resolver.Docker("plex", labels).IconHash; got != shortHash(testGIF) {
		t.Errorf("IconHash after change = %q, want %q", got, shortHash(testGIF))
	}
}

func vmXML(metadata, clock string) string {
	return "<domain type='kvm'><name>vm</name>" + metadata + clock + "</domain>"
}

func TestVMIcon(t *testing.T) {
	roots, base := testRoots(t)
	writeFile(t, filepath.Join(roots.VMBuiltin, "windows.png"), testPNG)
	writeFile(t, filepath.Join(roots.VMBuiltin, "linux.png"), testGIF)
	writeFile(t, filepath.Join(roots.VMBuiltin, "fedora.png"), testWEBP)
	writeFile(t, filepath.Join(roots.VMBuiltin, "default.png"), testICO)
	writeFile(t, filepath.Join(roots.VMUser, "custom.png"), testJPEG)
	writeFile(t, filepath.Join(roots.VMUser, "fake.png"), []byte("<svg/>"))
	writeFile(t, filepath.Join(base, "etc/secret.png"), testPNG)

	local := func(path string, data []byte) dto.ResourceIcon {
		return dto.ResourceIcon{HasLocalIcon: true, IconHash: shortHash(data), LocalIconPath: path}
	}
	tmpl := func(icon string) string {
		return "<metadata><vmtemplate xmlns=\"http://unraid\" name=\"Fedora\" icon=\"" + icon + "\" os=\"fedora\"/></metadata>"
	}
	tests := []struct {
		name string
		xml  string
		want dto.ResourceIcon
	}{
		{"built-in template icon", vmXML(tmpl("fedora.png"), "<clock offset='localtime'/>"), local(filepath.Join(roots.VMBuiltin, "fedora.png"), testWEBP)},
		{"user custom icon", vmXML(tmpl("custom.png"), ""), local(filepath.Join(roots.VMUser, "custom.png"), testJPEG)},
		{"absolute path inside roots", vmXML(tmpl(filepath.Join(roots.VMUser, "custom.png")), ""), local(filepath.Join(roots.VMUser, "custom.png"), testJPEG)},
		{"no icon attribute with localtime", vmXML("<metadata><vmtemplate xmlns=\"unraid\" name=\"Windows 11\"/></metadata>", "<clock offset='localtime'/>"),
			local(filepath.Join(roots.VMBuiltin, "windows.png"), testPNG)},
		{"empty icon attribute with utc", vmXML(tmpl(""), "<clock offset='utc'/>"), local(filepath.Join(roots.VMBuiltin, "linux.png"), testGIF)},
		{"no metadata or clock", vmXML("", ""), local(filepath.Join(roots.VMBuiltin, "linux.png"), testGIF)},
		{"default fallback suppressed", vmXML(tmpl("default.png"), ""), dto.ResourceIcon{}},
		{"missing icon suppressed", vmXML(tmpl("missing.png"), ""), dto.ResourceIcon{}},
		{"traversal rejected", vmXML(tmpl("../../../../etc/secret.png"), ""), dto.ResourceIcon{}},
		{"absolute path outside roots", vmXML(tmpl(filepath.Join(base, "etc/secret.png")), ""), dto.ResourceIcon{}},
		{"svg disguised as png", vmXML(tmpl("fake.png"), ""), dto.ResourceIcon{}},
		{"external URL", vmXML(tmpl("https://example.com/vm.png"), ""), dto.ResourceIcon{IconURL: "https://example.com/vm.png"}},
		{"malformed XML", "<domain><metadata>", dto.ResourceIcon{}},
		{"empty XML", "", dto.ResourceIcon{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := New(roots).VM(tt.xml); got != tt.want {
				t.Errorf("VM() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestHostRootsMatchUnraid(t *testing.T) {
	want := Roots{
		DockerRAM:        "/usr/local/emhttp/state/plugins/dynamix.docker.manager/images",
		DockerPersistent: "/var/lib/docker/unraid/images",
		DockerTemplates:  "/boot/config/plugins/dockerMan/templates-user",
		VMBuiltin:        "/usr/local/emhttp/plugins/dynamix.vm.manager/templates/images",
		VMUser:           "/boot/config/plugins/dynamix.vm.manager/templates/images",
	}
	if got := NewHost().roots; got != want {
		t.Errorf("host roots = %+v, want %+v", got, want)
	}
}

func TestResolverToleratesMissingRootsAndUnreadableFiles(t *testing.T) {
	roots, base := testRoots(t)
	unreadable := filepath.Join(roots.VMBuiltin, "locked.png")
	writeFile(t, unreadable, testPNG)
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(roots.DockerTemplates, "my-dir.xml"), 0o755); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if _, err := New(roots).Read(unreadable); err == nil {
			t.Error("Read() of unreadable file succeeded")
		}
	}
	if got := New(roots).Docker("dir", nil); got != (dto.ResourceIcon{}) {
		t.Errorf("Docker() with directory template = %+v", got)
	}

	sparse := Roots{DockerRAM: filepath.Join(base, "missing"), VMBuiltin: roots.VMBuiltin}
	writeFile(t, filepath.Join(roots.VMBuiltin, "linux.png"), testPNG)
	if got := New(sparse).VM(vmXML("", "")); !got.HasLocalIcon {
		t.Errorf("VM() with missing and empty roots = %+v, want local icon", got)
	}
	if got := New(sparse).Docker("plex", nil); got != (dto.ResourceIcon{}) {
		t.Errorf("Docker() without templates root = %+v", got)
	}
}

func TestResolverBoundsRememberedDigests(t *testing.T) {
	roots, _ := testRoots(t)
	resolver := New(roots)
	for i := range maxKnownIcons + 1 {
		path := filepath.Join(roots.DockerRAM, strings.Repeat("a", i%50)+string(rune('a'+i/50))+"-icon.png")
		writeFile(t, path, testPNG)
		if _, err := resolver.Read(path); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(resolver.digests); n > maxKnownIcons {
		t.Errorf("remembered digests = %d, want at most %d", n, maxKnownIcons)
	}
}

func TestDockerUnknownIconSuppressedOnAnyHost(t *testing.T) {
	roots, _ := testRoots(t)
	writeFile(t, filepath.Join(roots.DockerRAM, "plex-icon.png"), testPNG)
	for _, label := range []string{
		"/plugins/dynamix.docker.manager/images/question.png",
		"https://tower.local/plugins/dynamix.docker.manager/images/question.png",
		"http://192.0.2.10:8080/plugins/dynamix.docker.manager/images/question.png?v=1",
		"  //tower/plugins/dynamix.docker.manager/images/question.png  ",
	} {
		t.Run(label, func(t *testing.T) {
			if got := New(roots).Docker("plex", map[string]string{DockerIconLabel: label}); got != (dto.ResourceIcon{}) {
				t.Errorf("Docker() = %+v, want no icon", got)
			}
		})
	}
}

func TestDockerTemplateIconCachedUntilFileChanges(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	roots, _ := testRoots(t)
	path := filepath.Join(roots.DockerTemplates, "my-radarr.xml")
	writeFile(t, path, []byte("<Container><Name>radarr</Name><Icon>https://example.com/a.png</Icon></Container>"))
	resolver := New(roots)
	if got := resolver.Docker("radarr", nil).IconURL; got != "https://example.com/a.png" {
		t.Fatalf("IconURL = %q", got)
	}
	// An unchanged template is not re-read: it stays resolvable while unreadable.
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if got := resolver.Docker("radarr", nil).IconURL; got != "https://example.com/a.png" {
		t.Errorf("IconURL of unchanged template = %q, want cached icon", got)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, []byte("<Container><Name>radarr</Name><Icon>https://example.com/changed-icon.png</Icon></Container>"))
	if got := resolver.Docker("radarr", nil).IconURL; got != "https://example.com/changed-icon.png" {
		t.Errorf("IconURL after change = %q", got)
	}
}

func TestReadRejectsSwappedIntermediateDirectory(t *testing.T) {
	roots, base := testRoots(t)
	sub := filepath.Join(roots.VMUser, "sub")
	path := filepath.Join(sub, "custom.png")
	writeFile(t, path, testPNG)
	writeFile(t, filepath.Join(base, "etc/custom.png"), testPNG)
	resolver := New(roots)
	if _, err := resolver.Read(path); err != nil {
		t.Fatalf("Read() before swap error = %v", err)
	}
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "etc"), sub); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.Read(path); err == nil {
		t.Error("Read() through swapped directory succeeded")
	}
	if _, ok := resolver.Digest(path); ok {
		t.Error("Digest() through swapped directory succeeded")
	}
}

func TestDigestReportsOnlyUnchangedReadIcons(t *testing.T) {
	roots, _ := testRoots(t)
	path := filepath.Join(roots.DockerRAM, "plex-icon.png")
	writeFile(t, path, testPNG)
	resolver := New(roots)
	if _, ok := resolver.Digest(path); ok {
		t.Error("Digest() before Read succeeded")
	}
	if _, err := resolver.Read(path); err != nil {
		t.Fatal(err)
	}
	if got, ok := resolver.Digest(path); !ok || got != shortHash(testPNG) {
		t.Errorf("Digest() = %q %v, want %q", got, ok, shortHash(testPNG))
	}
	writeFile(t, path, testGIF)
	if _, ok := resolver.Digest(path); ok {
		t.Error("Digest() of changed file succeeded")
	}
	for _, bad := range []string{"", "relative.png", "/etc/passwd", filepath.Join(roots.DockerRAM, "missing-icon.png"), roots.DockerRAM} {
		if _, ok := resolver.Digest(bad); ok {
			t.Errorf("Digest(%q) succeeded", bad)
		}
	}
}

func TestNilResolverReportsNoIcons(t *testing.T) {
	var resolver *Resolver
	if got := resolver.Docker("plex", map[string]string{DockerIconLabel: "https://example.com/a.png"}); got != (dto.ResourceIcon{}) {
		t.Errorf("Docker() = %+v", got)
	}
	if got := resolver.VM(vmXML("", "")); got != (dto.ResourceIcon{}) {
		t.Errorf("VM() = %+v", got)
	}
	if _, err := resolver.Read("/x.png"); err == nil {
		t.Error("Read() succeeded")
	}
	if _, ok := resolver.Digest("/x.png"); ok {
		t.Error("Digest() succeeded")
	}
}

func TestReadRejectsRemovedRoot(t *testing.T) {
	roots, _ := testRoots(t)
	path := filepath.Join(roots.DockerRAM, "plex-icon.png")
	writeFile(t, path, testPNG)
	resolver := New(roots)
	if _, err := resolver.Read(path); err != nil {
		t.Fatal(err)
	}
	// Docker Manager's RAM cache disappears when Docker stops.
	if err := os.RemoveAll(roots.DockerRAM); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.Read(path); err == nil {
		t.Error("Read() below removed root succeeded")
	}
	if _, ok := resolver.Digest(path); ok {
		t.Error("Digest() below removed root succeeded")
	}
}

func TestDockerTemplateIconFoundByName(t *testing.T) {
	const radarr = "<Container><Name>radarr</Name><Icon>https://example.com/radarr.png</Icon></Container>"
	tests := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"my-<name>.xml", map[string]string{"my-radarr.xml": radarr}, "https://example.com/radarr.png"},
		{"other filename", map[string]string{"Radarr-custom.xml": radarr}, "https://example.com/radarr.png"},
		{"subdirectory", map[string]string{"backup/radarr.xml": radarr}, "https://example.com/radarr.png"},
		{"duplicate names are ambiguous", map[string]string{"my-radarr.xml": radarr, "more/radarr.xml": radarr}, ""},
		{"hidden file ignored", map[string]string{".radarr.xml": radarr}, ""},
		{"hidden directory ignored", map[string]string{".old/my-radarr.xml": radarr}, ""},
		{"directive rejected", map[string]string{"my-radarr.xml": "<!DOCTYPE Container>" + radarr}, ""},
		{"multiple icons rejected", map[string]string{"my-radarr.xml": "<Container><Name>radarr</Name><Icon>https://example.com/a.png</Icon><Icon>https://example.com/b.png</Icon></Container>"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			roots, _ := testRoots(t)
			for rel, content := range tt.files {
				writeFile(t, filepath.Join(roots.DockerTemplates, rel), []byte(content))
			}
			if got := New(roots).Docker("radarr", nil).IconURL; got != tt.want {
				t.Errorf("IconURL = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDockerTemplateIconRejectsSymlinkedTemplate(t *testing.T) {
	roots, base := testRoots(t)
	target := filepath.Join(base, "elsewhere/radarr.xml")
	writeFile(t, target, []byte("<Container><Name>radarr</Name><Icon>https://example.com/radarr.png</Icon></Container>"))
	if err := os.Symlink(target, filepath.Join(roots.DockerTemplates, "my-radarr.xml")); err != nil {
		t.Fatal(err)
	}
	if got := New(roots).Docker("radarr", nil); got != (dto.ResourceIcon{}) {
		t.Errorf("Docker() with symlinked template = %+v, want no icon", got)
	}
}
