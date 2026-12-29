package collectors

import (
	"context"
	"io/fs"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/moby/moby/api/types/container"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/internal/usertemplate"
)

const (
	dockerWebUILabel   = "net.unraid.docker.webui"
	maxCachedTemplate  = 1024
	maxContainerURLLen = 2048
	maxTemplateShell   = 64
)

var (
	dockerPortPlaceholderPattern = regexp.MustCompile(`\[PORT:([0-9]{1,5})\]`)
	dockerSafeShellPattern       = regexp.MustCompile(`^[a-zA-Z0-9_./+-]+$`)
)

type cachedUserTemplate struct {
	size     int64
	modTime  time.Time
	mode     fs.FileMode
	template usertemplate.Template
	valid    bool
}

type dockerTemplateCache struct {
	mu      sync.Mutex
	entries map[string]cachedUserTemplate
}

func newDockerTemplateCache() *dockerTemplateCache {
	return &dockerTemplateCache{entries: make(map[string]cachedUserTemplate)}
}

func (c *dockerTemplateCache) read(path string, entry fs.DirEntry) (usertemplate.Template, error) {
	info, err := entry.Info()
	if err != nil {
		return usertemplate.Template{}, err
	}

	c.mu.Lock()
	cached, ok := c.entries[path]
	c.mu.Unlock()
	if ok && cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) && cached.mode == info.Mode() {
		if !cached.valid {
			return usertemplate.Template{}, fs.ErrInvalid
		}
		return cached.template, nil
	}

	tpl, readErr := usertemplate.Read(path)
	rec := cachedUserTemplate{
		size:     info.Size(),
		modTime:  info.ModTime(),
		mode:     info.Mode(),
		template: tpl,
		valid:    readErr == nil,
	}

	c.mu.Lock()
	if len(c.entries) >= maxCachedTemplate {
		clear(c.entries)
	}
	c.entries[path] = rec
	c.mu.Unlock()

	if readErr != nil {
		return usertemplate.Template{}, readErr
	}
	return tpl, nil
}

// enrichDockerTemplates scans the native DockerMan templates directory once per
// collection cycle and applies management origin, orphan status, and validated
// template metadata to every container.
func (c *DockerCollector) enrichDockerTemplates(
	ctx context.Context,
	containers []*dto.ContainerInfo,
	apiContainers []container.Summary,
) {
	if len(containers) == 0 {
		return
	}

	var readFn usertemplate.ReadFunc
	if c.templateCache != nil {
		readFn = c.templateCache.read
	}
	templates := usertemplate.Index(ctx, c.templatesDir, readFn)

	labelsByID := make(map[string]map[string]string, len(apiContainers))
	netModeByID := make(map[string]string, len(apiContainers))
	for _, ac := range apiContainers {
		labelsByID[ac.ID] = ac.Labels
		netModeByID[ac.ID] = ac.HostConfig.NetworkMode
	}

	lanIPResolved := false
	lanIP := ""
	getLANIP := func() string {
		if !lanIPResolved {
			lanIPResolved = true
			if c.lanIPFn != nil {
				lanIP = strings.TrimSpace(c.lanIPFn())
			}
		}
		return lanIP
	}

	for _, cont := range containers {
		networkMode := cont.NetworkMode
		if networkMode == "" {
			networkMode = netModeByID[cont.FullID]
		}
		entry, hasTemplate := templates[cont.Name]
		applyDockerTemplateMetadata(cont, labelsByID[cont.FullID], networkMode, entry, hasTemplate, getLANIP)
	}
}

// EnrichContainerFromTemplates populates management origin, orphan status, and
// validated native DockerMan template metadata on info using a single host
// template lookup. When templatesDir is empty, only Compose/label metadata is applied.
func EnrichContainerFromTemplates(
	ctx context.Context,
	info *dto.ContainerInfo,
	labels map[string]string,
	templatesDir string,
	lanIPFn func() string,
) {
	if info == nil {
		return
	}
	var (
		entry       usertemplate.Entry
		hasTemplate bool
	)
	if templatesDir != "" && info.ComposeProject == "" && info.Name != "" {
		entry, hasTemplate = usertemplate.FindWithPath(ctx, templatesDir, info.Name, nil)
	}
	EnrichContainerFromTemplateEntry(info, labels, entry, hasTemplate, lanIPFn)
}

// EnrichContainerFromTemplateEntry populates management origin, orphan status,
// and validated native DockerMan template metadata on info from a pre-resolved
// template lookup result without re-walking the templates directory.
func EnrichContainerFromTemplateEntry(
	info *dto.ContainerInfo,
	labels map[string]string,
	entry usertemplate.Entry,
	hasTemplate bool,
	lanIPFn func() string,
) {
	if info == nil {
		return
	}
	getLANIP := func() string {
		if lanIPFn == nil {
			return ""
		}
		return strings.TrimSpace(lanIPFn())
	}
	applyDockerTemplateMetadata(info, labels, info.NetworkMode, entry, hasTemplate, getLANIP)
}

func applyDockerTemplateMetadata(
	info *dto.ContainerInfo,
	labels map[string]string,
	networkMode string,
	entry usertemplate.Entry,
	hasTemplate bool,
	getLANIP func() string,
) {
	if info == nil {
		return
	}

	// Clear any prior template fields before populating so re-enrichment is idempotent.
	info.TemplatePath = ""
	info.WebUIURL = ""
	info.SupportURL = ""
	info.ProjectURL = ""
	info.RegistryURL = ""
	info.Shell = ""

	switch {
	case info.ComposeProject != "":
		info.ManagedBy = dto.ContainerManagedByCompose
		info.IsOrphaned = false
		if raw := strings.TrimSpace(labels[dockerWebUILabel]); raw != "" {
			info.WebUIURL = resolveWebUIURL(raw, info, networkMode, getLANIP)
		}
	case hasTemplate:
		info.ManagedBy = dto.ContainerManagedByDockerMan
		info.IsOrphaned = false
		info.TemplatePath = entry.Path

		tpl := entry.Template
		rawWebUI := singleTemplateElement(tpl.WebUIs)
		switch {
		case rawWebUI != "":
			info.WebUIURL = resolveWebUIURL(rawWebUI, info, networkMode, getLANIP)
		case len(tpl.WebUIs) == 0:
			if labelWebUI := strings.TrimSpace(labels[dockerWebUILabel]); labelWebUI != "" {
				info.WebUIURL = resolveWebUIURL(labelWebUI, info, networkMode, getLANIP)
			}
		}

		info.SupportURL = validateContainerHTTPURL(singleTemplateElement(tpl.Supports))
		info.ProjectURL = validateContainerHTTPURL(singleTemplateElement(tpl.Projects))
		info.RegistryURL = validateContainerHTTPURL(singleTemplateElement(tpl.Registries))
		info.Shell = sanitizeTemplateShell(singleTemplateElement(tpl.Shells))
	default:
		info.ManagedBy = dto.ContainerManagedByOther
		info.IsOrphaned = true
		if raw := strings.TrimSpace(labels[dockerWebUILabel]); raw != "" {
			info.WebUIURL = resolveWebUIURL(raw, info, networkMode, getLANIP)
		}
	}
}

func singleTemplateElement(values []string) string {
	if len(values) != 1 {
		return ""
	}
	return strings.TrimSpace(values[0])
}

func resolveWebUIURL(raw string, info *dto.ContainerInfo, networkMode string, getLANIP func() string) string {
	resolved := strings.TrimSpace(raw)
	if resolved == "" || len(resolved) > maxContainerURLLen {
		return ""
	}

	if strings.Contains(resolved, "[IP]") {
		lanIP := ""
		if getLANIP != nil {
			lanIP = strings.TrimSpace(getLANIP())
		}
		if lanIP == "" {
			return ""
		}
		if strings.Contains(lanIP, ":") && !strings.HasPrefix(lanIP, "[") {
			lanIP = "[" + lanIP + "]"
		}
		resolved = strings.ReplaceAll(resolved, "[IP]", lanIP)
	}

	if strings.Contains(resolved, "[PORT:") {
		portFailed := false
		resolved = dockerPortPlaceholderPattern.ReplaceAllStringFunc(resolved, func(match string) string {
			sub := dockerPortPlaceholderPattern.FindStringSubmatch(match)
			if len(sub) != 2 {
				portFailed = true
				return match
			}
			containerPort, err := strconv.Atoi(sub[1])
			if err != nil || containerPort < 1 || containerPort > 65535 {
				portFailed = true
				return match
			}
			hostPort, ok := resolveContainerHostPort(info, networkMode, containerPort)
			if !ok {
				portFailed = true
				return match
			}
			return strconv.Itoa(hostPort)
		})
		if portFailed {
			return ""
		}
	}

	return validateContainerHTTPURL(resolved)
}

func resolveContainerHostPort(info *dto.ContainerInfo, networkMode string, containerPort int) (int, bool) {
	if info != nil {
		// 1. Check structured Ports (prefer tcp when multiple protocols map the same container port).
		udpMatch := 0
		for _, p := range info.Ports {
			if p.PrivatePort != containerPort || p.PublicPort < 1 || p.PublicPort > 65535 {
				continue
			}
			if p.Type == "" || strings.EqualFold(p.Type, "tcp") {
				return p.PublicPort, true
			}
			if udpMatch == 0 {
				udpMatch = p.PublicPort
			}
		}
		if udpMatch > 0 {
			return udpMatch, true
		}

		// 2. Fall back to PortMappings ("hostPort:containerPort/proto") from HostConfig.PortBindings.
		for _, raw := range info.PortMappings {
			hostStr, containerSpec, ok := strings.Cut(raw, ":")
			if !ok {
				continue
			}
			portStr, proto, _ := strings.Cut(containerSpec, "/")
			cPort, err := strconv.Atoi(portStr)
			if err != nil || cPort != containerPort {
				continue
			}
			hPort, err := strconv.Atoi(hostStr)
			if err != nil || hPort < 1 || hPort > 65535 {
				continue
			}
			if proto == "" || strings.EqualFold(proto, "tcp") {
				return hPort, true
			}
			if udpMatch == 0 {
				udpMatch = hPort
			}
		}
		if udpMatch > 0 {
			return udpMatch, true
		}
	}

	// 3. In host networking mode, the container binds containerPort directly on the host.
	if strings.EqualFold(networkMode, "host") && containerPort >= 1 && containerPort <= 65535 {
		return containerPort, true
	}

	return 0, false
}

// validateContainerHTTPURL strictly validates an exposed container HTTP/HTTPS URL
// (shared by DockerMan templates and Tailscale WebUI labels):
//   - trimmed length <= maxContainerURLLen (2048)
//   - no Unicode control or whitespace characters
//   - no unsafe quote/HTML/escape characters (" ' < > ` \)
//   - no unresolved Unraid placeholders ([ip], [port:, [hostname], [magicdns], case-insensitive)
//   - only http/https schemes, no opaque URI, no embedded credentials
//   - non-empty host, no bracketed non-IP hosts (e.g. [hostname]), valid optional port 1..65535
func validateContainerHTTPURL(raw string) string {
	value := strings.Trim(raw, " ")
	if value == "" || len(value) > maxContainerURLLen {
		return ""
	}
	if strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) >= 0 {
		return ""
	}
	if strings.ContainsAny(value, "\"'<>`\\") {
		return ""
	}
	lower := strings.ToLower(value)
	if strings.Contains(lower, "[ip]") ||
		strings.Contains(lower, "[port:") ||
		strings.Contains(lower, "[hostname]") ||
		strings.Contains(lower, "[magicdns]") {
		return ""
	}

	parsed, err := url.Parse(value)
	if err != nil || parsed.Opaque != "" || parsed.User != nil {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := parsed.Hostname()
	if host == "" || strings.ContainsAny(host, "[]") {
		return ""
	}
	if strings.ContainsAny(parsed.Host, "[]") && net.ParseIP(host) == nil {
		return ""
	}
	if portStr := parsed.Port(); portStr != "" {
		portNum, err := strconv.Atoi(portStr)
		if err != nil || portNum < 1 || portNum > 65535 {
			return ""
		}
	}
	return value
}

func sanitizeTemplateShell(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" || len(value) > maxTemplateShell || strings.Contains(value, "..") {
		return ""
	}
	if !dockerSafeShellPattern.MatchString(value) {
		return ""
	}
	return value
}
