// Package resourceicon resolves the Unraid resource icons of Docker containers
// and VMs. It reads only allowlisted Unraid icon directories and serves only
// raster images, so labels, libvirt metadata and request IDs cannot select
// arbitrary files (CWE-22) or unsanitized SVG.
package resourceicon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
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
	"github.com/tinkerologie/unraid-management-agent/daemon/services/internal/usertemplate"
)

const (
	// MaxIconBytes is the largest local icon file the resolver serves.
	MaxIconBytes = 2 << 20
	// DockerIconLabel is the Docker Manager label holding a container's icon.
	DockerIconLabel = "net.unraid.docker.icon"

	maxURLLength      = 2048
	maxKnownIcons     = 256
	maxKnownTemplates = 1024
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

// known is a value derived from a file, valid while its size and mtime hold.
type known struct {
	size    int64
	modTime time.Time
	value   string
}

func (k known) matches(info os.FileInfo) bool {
	return k.size == info.Size() && k.modTime.Equal(info.ModTime())
}

// knownTemplate is a parsed user template, valid while its size and mtime hold.
type knownTemplate struct {
	known
	template usertemplate.Template
}

// Resolver resolves and reads resource icons below its roots. A nil Resolver
// reports no icons.
type Resolver struct {
	roots     Roots
	mu        sync.Mutex
	realRoots map[string]string        // resolved icon roots, by configured root
	digests   map[string]known         // icon digests by path below a resolved root
	templates map[string]knownTemplate // parsed user templates by path
}

// New returns a resolver confined to roots.
func New(roots Roots) *Resolver {
	return &Resolver{
		roots:     roots,
		realRoots: make(map[string]string),
		digests:   make(map[string]known),
		templates: make(map[string]knownTemplate),
	}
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
	if r == nil {
		return dto.ResourceIcon{}
	}
	configured := strings.TrimSpace(labels[DockerIconLabel])
	if configured == "" {
		configured = r.templateIcon(name)
	}
	if configured == "" || unknownIcon(configured) {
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
	if r == nil {
		return dto.ResourceIcon{}
	}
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
	root, rel, ok := r.locate(path)
	if !ok {
		return Asset{}, errRejected
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return Asset{}, errRejected
	}
	defer func() { _ = dir.Close() }()
	// os.Root keeps every path component, intermediate directories included,
	// inside the root at open time.
	file, err := dir.Open(rel)
	if err != nil {
		return Asset{}, errRejected
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !iconFile(info) {
		return Asset{}, errRejected
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxIconBytes+1))
	contentType := http.DetectContentType(data)
	if err != nil || len(data) == 0 || len(data) > MaxIconBytes || !rasterTypes[contentType] {
		return Asset{}, errRejected
	}
	sum := sha256.Sum256(data)
	asset := Asset{Data: data, ContentType: contentType, Hash: hex.EncodeToString(sum[:])[:hashLength]}
	r.mu.Lock()
	remember(r.digests, filepath.Join(root, rel), known{size: info.Size(), modTime: info.ModTime(), value: asset.Hash}, maxKnownIcons)
	r.mu.Unlock()
	return asset, nil
}

// Digest returns the digest a previous Read recorded for path while the file
// is unchanged, without reading it.
func (r *Resolver) Digest(path string) (string, bool) {
	root, rel, ok := r.locate(path)
	if !ok {
		return "", false
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return "", false
	}
	defer func() { _ = dir.Close() }()
	info, err := dir.Stat(rel)
	if err != nil || !iconFile(info) {
		return "", false
	}
	r.mu.Lock()
	digest, ok := r.digests[filepath.Join(root, rel)]
	r.mu.Unlock()
	if !ok || !digest.matches(info) {
		return "", false
	}
	return digest.value, true
}

// describe reports the local icon at path, reusing the digest of an unchanged file.
func (r *Resolver) describe(path string) (dto.ResourceIcon, bool) {
	hash, ok := r.Digest(path)
	if !ok {
		asset, err := r.Read(path)
		if err != nil {
			return dto.ResourceIcon{}, false
		}
		hash = asset.Hash
	}
	return dto.ResourceIcon{HasLocalIcon: true, IconHash: hash, LocalIconPath: path}, true
}

// locate maps an absolute path to the resolved icon root containing it and
// the path relative to that root.
func (r *Resolver) locate(path string) (root, rel string, ok bool) {
	if r == nil || !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", "", false
	}
	path = filepath.Clean(path)
	for _, configured := range []string{r.roots.DockerRAM, r.roots.DockerPersistent, r.roots.VMBuiltin, r.roots.VMUser} {
		real := r.realRoot(configured)
		if real == "" {
			continue
		}
		for _, base := range []string{configured, real} {
			if rel, err := filepath.Rel(base, path); err == nil && rel != "." && rel != ".." &&
				!strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return real, rel, true
			}
		}
	}
	return "", "", false
}

// realRoot resolves a configured icon root once. Roots that do not exist yet,
// such as Docker's before the array starts, are retried on the next call.
func (r *Resolver) realRoot(configured string) string {
	if configured == "" {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if real, ok := r.realRoots[configured]; ok {
		return real
	}
	real, err := filepath.EvalSymlinks(configured)
	if err != nil {
		return ""
	}
	r.realRoots[configured] = real
	return real
}

// iconFile reports whether info describes a servable icon file.
func iconFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= MaxIconBytes
}

// templateIcon returns the Icon of the one native user template named name,
// parsing a template file again only when its size or mtime changes.
func (r *Resolver) templateIcon(name string) string {
	if !singleElement(name) || r.roots.DockerTemplates == "" {
		return ""
	}
	template, ok := usertemplate.Find(context.Background(), r.roots.DockerTemplates, name, r.readTemplate)
	if !ok || len(template.Icons) != 1 {
		return ""
	}
	return strings.TrimSpace(template.Icons[0])
}

// readTemplate reads the template at path, reusing the parse of an unchanged
// file. Unreadable templates are remembered as empty.
func (r *Resolver) readTemplate(path string, entry fs.DirEntry) (usertemplate.Template, error) {
	info, err := entry.Info()
	if err != nil {
		return usertemplate.Template{}, err
	}
	r.mu.Lock()
	cached, ok := r.templates[path]
	r.mu.Unlock()
	if ok && cached.matches(info) {
		return cached.template, nil
	}
	template, _ := usertemplate.Read(path)
	r.mu.Lock()
	remember(r.templates, path, knownTemplate{known: known{size: info.Size(), modTime: info.ModTime()}, template: template}, maxKnownTemplates)
	r.mu.Unlock()
	return template, nil
}

// remember records value under key, bounding the cache to limit entries.
// Callers hold r.mu.
func remember[V any](cache map[string]V, key string, value V, limit int) {
	if len(cache) >= limit {
		clear(cache)
	}
	cache[key] = value
}

// unknownIcon reports whether raw names Docker Manager's question-mark
// fallback, on any scheme or host.
func unknownIcon(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && strings.HasSuffix(parsed.Path, dockerUnknownIcon)
}

// singleElement reports whether name is one path element.
func singleElement(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}
