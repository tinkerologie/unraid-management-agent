// Package resourceicon resolves the Unraid resource icons of Docker containers
// and VMs. It reads only allowlisted Unraid icon directories and serves only
// raster images, so labels, libvirt metadata and request IDs cannot select
// arbitrary files (CWE-22) or unsanitized SVG.
package resourceicon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

const (
	// MaxIconBytes is the largest local icon file the resolver serves.
	MaxIconBytes = 2 << 20
	// DockerIconLabel is the Docker Manager label holding a container's icon.
	DockerIconLabel = "net.unraid.docker.icon"

	maxURLLength      = 2048
	maxTemplateBytes  = 1 << 20
	maxKnownIcons     = 256
	hashLength        = 16
	dockerUnknownIcon = "/plugins/dynamix.docker.manager/images/question.png"
	vmDefaultIcon     = "default.png"
)

// rasterTypes are the sniffed content types served from disk. SVG is excluded.
var rasterTypes = map[string]bool{
	"image/png":    true,
	"image/jpeg":   true,
	"image/webp":   true,
	"image/gif":    true,
	"image/x-icon": true,
}

var errRejected = errors.New("resource icon rejected")

// Roots are the Unraid directories the resolver reads. Only the Docker cache
// and VM image directories may serve icon files.
type Roots struct {
	DockerRAM        string
	DockerPersistent string
	DockerTemplates  string
	VMBuiltin        string
	VMUser           string
}

// Asset is a validated local icon file.
type Asset struct {
	Data        []byte
	ContentType string
	Hash        string
}

type knownIcon struct {
	size    int64
	modTime time.Time
	hash    string
}

// Resolver resolves and reads resource icons below its roots.
type Resolver struct {
	roots Roots
	mu    sync.Mutex
	known map[string]knownIcon // digests by resolved path, refreshed on change
}

// New returns a resolver confined to roots.
func New(roots Roots) *Resolver {
	return &Resolver{roots: roots, known: make(map[string]knownIcon)}
}

// NewHost returns a resolver for the Unraid host directories.
func NewHost() *Resolver {
	return New(Roots{
		DockerRAM:        constants.DockerIconRAMDir,
		DockerPersistent: constants.DockerIconPersistentDir,
		DockerTemplates:  constants.DockerUserTemplatesDir,
		VMBuiltin:        constants.VMTemplateImagesDir,
		VMUser:           constants.VMUserTemplateImagesDir,
	})
}

// ExternalURL returns raw when it is an http(s) URL with a host and no
// credentials, and an empty string otherwise.
func ExternalURL(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" || len(value) > maxURLLength || strings.IndexFunc(value, unicode.IsControl) >= 0 ||
		strings.IndexFunc(value, unicode.IsSpace) >= 0 {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.User != nil || parsed.Opaque != "" || parsed.Hostname() == "" {
		return ""
	}
	if scheme := strings.ToLower(parsed.Scheme); scheme != "http" && scheme != "https" {
		return ""
	}
	if strings.HasSuffix(parsed.Path, dockerUnknownIcon) {
		return ""
	}
	return value
}

// Docker resolves a container's icon from its Docker Manager label or, when
// the label is missing, its native user template. A local icon is reported
// only for a configured icon, as Docker Manager does.
func (r *Resolver) Docker(name string, labels map[string]string) dto.ResourceIcon {
	configured := strings.TrimSpace(labels[DockerIconLabel])
	if configured == "" {
		configured = r.templateIcon(name)
	}
	if configured == "" || configured == dockerUnknownIcon {
		return dto.ResourceIcon{}
	}
	icon := dto.ResourceIcon{IconURL: ExternalURL(configured)}
	if !singleElement(name) {
		return icon
	}
	for _, dir := range []string{r.roots.DockerRAM, r.roots.DockerPersistent} {
		if local, ok := r.describe(filepath.Join(dir, name+"-icon.png")); ok {
			local.IconURL = icon.IconURL
			return local
		}
	}
	return icon
}

// VM resolves a VM's icon from the Unraid vmtemplate metadata in its libvirt
// domain XML, inferring the OS icon from the clock offset when none is set.
// VM Manager's generic default icon is not reported.
func (r *Resolver) VM(domainXML string) dto.ResourceIcon {
	var domain struct {
		XMLName   xml.Name `xml:"domain"`
		Templates []struct {
			Icon string `xml:"icon,attr"`
		} `xml:"metadata>vmtemplate"`
		Clock struct {
			Offset string `xml:"offset,attr"`
		} `xml:"clock"`
	}
	if err := xml.Unmarshal([]byte(domainXML), &domain); err != nil {
		return dto.ResourceIcon{}
	}
	icon := ""
	if len(domain.Templates) > 0 {
		icon = domain.Templates[0].Icon
	}
	if icon == "" {
		icon = "linux.png"
		if domain.Clock.Offset == "localtime" {
			icon = "windows.png"
		}
	}
	if external := ExternalURL(icon); external != "" {
		return dto.ResourceIcon{IconURL: external}
	}
	var candidates []string
	switch {
	case filepath.IsAbs(icon):
		candidates = []string{filepath.Clean(icon)}
	case singleElement(icon):
		candidates = []string{filepath.Join(r.roots.VMBuiltin, icon), filepath.Join(r.roots.VMUser, icon)}
	}
	for _, candidate := range candidates {
		if filepath.Base(candidate) == vmDefaultIcon {
			continue
		}
		if local, ok := r.describe(candidate); ok {
			return local
		}
	}
	return dto.ResourceIcon{}
}

// Read validates and returns the local icon at path.
func (r *Resolver) Read(path string) (Asset, error) {
	file, info, resolved, err := r.open(path)
	if err != nil {
		return Asset{}, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, MaxIconBytes+1))
	contentType := http.DetectContentType(data)
	if err != nil || len(data) == 0 || len(data) > MaxIconBytes || !rasterTypes[contentType] {
		return Asset{}, errRejected
	}
	sum := sha256.Sum256(data)
	asset := Asset{Data: data, ContentType: contentType, Hash: hex.EncodeToString(sum[:])[:hashLength]}
	r.mu.Lock()
	if len(r.known) >= maxKnownIcons {
		clear(r.known)
	}
	r.known[resolved] = knownIcon{size: info.Size(), modTime: info.ModTime(), hash: asset.Hash}
	r.mu.Unlock()
	return asset, nil
}

// describe reports the local icon at path, reusing the digest of an unchanged file.
func (r *Resolver) describe(path string) (dto.ResourceIcon, bool) {
	file, info, resolved, err := r.open(path)
	if err != nil {
		return dto.ResourceIcon{}, false
	}
	_ = file.Close()
	r.mu.Lock()
	known, ok := r.known[resolved]
	r.mu.Unlock()
	if !ok || known.size != info.Size() || !known.modTime.Equal(info.ModTime()) {
		asset, err := r.Read(path)
		if err != nil {
			return dto.ResourceIcon{}, false
		}
		known.hash = asset.Hash
	}
	return dto.ResourceIcon{HasLocalIcon: true, IconHash: known.hash, LocalIconPath: path}, true
}

// open opens a regular file of at most MaxIconBytes whose resolved path lies
// within an icon root.
func (r *Resolver) open(path string) (*os.File, os.FileInfo, string, error) {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return nil, nil, "", errRejected
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !r.confined(resolved) {
		return nil, nil, "", errRejected
	}
	file, err := os.Open(resolved) //nolint:gosec // G304: confined to allowlisted icon roots above
	if err != nil {
		return nil, nil, "", errRejected
	}
	info, err := file.Stat()
	checked, lerr := os.Lstat(resolved)
	if err != nil || lerr != nil || !os.SameFile(info, checked) || !info.Mode().IsRegular() ||
		info.Size() == 0 || info.Size() > MaxIconBytes {
		_ = file.Close()
		return nil, nil, "", errRejected
	}
	return file, info, resolved, nil
}

func (r *Resolver) confined(resolved string) bool {
	for _, root := range []string{r.roots.DockerRAM, r.roots.DockerPersistent, r.roots.VMBuiltin, r.roots.VMUser} {
		if root == "" {
			continue
		}
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realRoot, resolved)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// templateIcon reads the Icon of the native my-<name>.xml user template.
func (r *Resolver) templateIcon(name string) string {
	if !singleElement(name) || r.roots.DockerTemplates == "" {
		return ""
	}
	file, err := os.Open(filepath.Join(r.roots.DockerTemplates, "my-"+name+".xml")) //nolint:gosec // G304: name is one path element below the templates root
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	var template struct {
		XMLName xml.Name `xml:"Container"`
		Name    string   `xml:"Name"`
		Icon    string   `xml:"Icon"`
	}
	if err := xml.NewDecoder(io.LimitReader(file, maxTemplateBytes)).Decode(&template); err != nil ||
		strings.TrimSpace(template.Name) != name {
		return ""
	}
	return strings.TrimSpace(template.Icon)
}

// singleElement reports whether name is one path element.
func singleElement(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}
