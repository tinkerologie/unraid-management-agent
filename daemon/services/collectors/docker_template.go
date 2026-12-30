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
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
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
	if usertemplate.IsReadFailure(readErr) {
		return usertemplate.Template{}, readErr // not cached: the file itself may be fine
	}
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

// listNetworkDrivers fetches Docker network drivers once per collect cycle so
// WebUI URL resolution can distinguish directly addressed LAN networks
// (macvlan/ipvlan) from bridged networks. Non-fatal errors return nil and fall
// back to Unraid custom LAN network name detection.
func (c *DockerCollector) listNetworkDrivers(ctx context.Context) map[string]string {
	if c.dockerClient == nil {
		return nil
	}
	netCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	res, err := c.dockerClient.NetworkList(netCtx, client.NetworkListOptions{})
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		logger.Debug("Docker SDK: NetworkList failed during template enrichment (falling back to network names): %v", err)
		return nil
	}
	if len(res.Items) == 0 {
		return nil
	}
	drivers := make(map[string]string, len(res.Items)*2)
	for _, netInfo := range res.Items {
		if netInfo.Driver == "" {
			continue
		}
		if netInfo.Name != "" {
			drivers[netInfo.Name] = netInfo.Driver
		}
		if netInfo.ID != "" {
			drivers[netInfo.ID] = netInfo.Driver
		}
	}
	return drivers
}

// enrichDockerTemplates scans the native DockerMan templates directory once per
// collection cycle (for local Docker daemons) and applies management origin,
// orphan status, and validated template metadata to every container. For remote
// Docker daemons (isLocal == false), local template files and the agent host's
// LAN IP are never consulted; only safe label-only metadata is applied.
func (c *DockerCollector) enrichDockerTemplates(
	ctx context.Context,
	containers []*dto.ContainerInfo,
	apiContainers []container.Summary,
	isLocal bool,
) {
	if len(containers) == 0 {
		return
	}

	var (
		templates      map[string]usertemplate.Entry
		networkDrivers map[string]string
		getLANIP       func() string
		indexErr       error
	)
	if isLocal {
		var readFn usertemplate.ReadFunc
		if c.templateCache != nil {
			readFn = c.templateCache.read
		}
		templates, indexErr = usertemplate.Index(ctx, c.templatesDir, readFn)
		networkDrivers = c.listNetworkDrivers(ctx)

		lanIPResolved := false
		lanIP := ""
		getLANIP = func() string {
			if !lanIPResolved {
				lanIPResolved = true
				if c.lanIPFn != nil {
					lanIP = strings.TrimSpace(c.lanIPFn())
				}
			}
			return lanIP
		}
	}

	labelsByID := make(map[string]map[string]string, len(apiContainers))
	netModeByID := make(map[string]string, len(apiContainers))
	for _, ac := range apiContainers {
		labelsByID[ac.ID] = ac.Labels
		netModeByID[ac.ID] = ac.HostConfig.NetworkMode
	}

	for _, cont := range containers {
		networkMode := cont.NetworkMode
		if networkMode == "" {
			networkMode = netModeByID[cont.FullID]
		}
		var (
			entry       usertemplate.Entry
			hasTemplate bool
		)
		if isLocal {
			entry, hasTemplate = templates[cont.Name]
		}
		applyDockerTemplateMetadata(cont, labelsByID[cont.FullID], networkMode, entry, hasTemplate, getLANIP, networkDrivers, isLocal)
		if indexErr != nil {
			// Without the index, a missing template proves nothing.
			cont.IsOrphaned = false
		}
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
		err         error
	)
	if templatesDir != "" && info.ComposeProject == "" && info.Name != "" {
		entry, hasTemplate, err = usertemplate.FindWithPath(ctx, templatesDir, info.Name, nil)
	}
	EnrichContainerFromTemplateEntry(info, labels, entry, hasTemplate, lanIPFn)
	if err != nil {
		info.IsOrphaned = false
	}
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
	EnrichContainerFromTemplateEntryWithNetworks(info, labels, entry, hasTemplate, lanIPFn, nil, true)
}

// EnrichContainerFromTemplateEntryWithNetworks populates management origin,
// orphan status, and validated template metadata using optional Docker network
// driver metadata for direct-LAN ([IP]/[PORT:N]) WebUI resolution. When isLocal
// is false, [IP] placeholder expansion is disabled so remote containers never
// inherit the agent host's LAN IP.
func EnrichContainerFromTemplateEntryWithNetworks(
	info *dto.ContainerInfo,
	labels map[string]string,
	entry usertemplate.Entry,
	hasTemplate bool,
	lanIPFn func() string,
	networkDrivers map[string]string,
	isLocal bool,
) {
	if info == nil {
		return
	}
	var getLANIP func() string
	if isLocal {
		getLANIP = func() string {
			if lanIPFn == nil {
				return ""
			}
			return strings.TrimSpace(lanIPFn())
		}
	}
	if !isLocal {
		entry = usertemplate.Entry{}
		hasTemplate = false
	}
	applyDockerTemplateMetadata(info, labels, info.NetworkMode, entry, hasTemplate, getLANIP, networkDrivers, isLocal)
}

func applyDockerTemplateMetadata(
	info *dto.ContainerInfo,
	labels map[string]string,
	networkMode string,
	entry usertemplate.Entry,
	hasTemplate bool,
	getLANIP func() string,
	networkDrivers map[string]string,
	allowIPPlaceholder bool,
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
			info.WebUIURL = resolveWebUIURL(raw, info, networkMode, getLANIP, networkDrivers, allowIPPlaceholder)
		}
	case hasTemplate:
		info.ManagedBy = dto.ContainerManagedByDockerMan
		info.IsOrphaned = false
		info.TemplatePath = entry.Path

		tpl := entry.Template
		rawWebUI := singleTemplateElement(tpl.WebUIs)
		switch {
		case rawWebUI != "":
			info.WebUIURL = resolveWebUIURL(rawWebUI, info, networkMode, getLANIP, networkDrivers, allowIPPlaceholder)
		case len(tpl.WebUIs) == 0:
			if labelWebUI := strings.TrimSpace(labels[dockerWebUILabel]); labelWebUI != "" {
				info.WebUIURL = resolveWebUIURL(labelWebUI, info, networkMode, getLANIP, networkDrivers, allowIPPlaceholder)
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
			info.WebUIURL = resolveWebUIURL(raw, info, networkMode, getLANIP, networkDrivers, allowIPPlaceholder)
		}
	}
}

func singleTemplateElement(values []string) string {
	if len(values) != 1 {
		return ""
	}
	return strings.TrimSpace(values[0])
}

// isCustomLANNetworkName detects Unraid custom LAN network names (e.g. br0,
// br0.10, eth0, eth0.20, bond0, bond0.30) when Docker network driver metadata
// is unavailable. It excludes Docker's default "bridge" network and auto-named
// user bridge interfaces ("br-<hex>").
func isCustomLANNetworkName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{"br", "eth", "bond"} {
		if !strings.HasPrefix(lower, prefix) {
			continue
		}
		rest := lower[len(prefix):]
		if len(rest) == 0 || rest[0] < '0' || rest[0] > '9' {
			continue
		}
		return true
	}
	return false
}

func lookupNetworkDriver(networkName, networkID string, networkDrivers map[string]string) (string, bool) {
	if networkName != "" {
		if driver, ok := networkDrivers[networkName]; ok && driver != "" {
			return driver, true
		}
	}
	if networkID != "" {
		if driver, ok := networkDrivers[networkID]; ok && driver != "" {
			return driver, true
		}
	}
	return "", false
}

func isDirectLANNetwork(networkName, networkID string, networkDrivers map[string]string) bool {
	if len(networkDrivers) > 0 {
		if driver, ok := lookupNetworkDriver(networkName, networkID, networkDrivers); ok {
			return strings.EqualFold(driver, "macvlan") || strings.EqualFold(driver, "ipvlan")
		}
	}
	return isCustomLANNetworkName(networkName)
}

func preferredAttachmentIP(att dto.ContainerNetworkAttachment) string {
	if ip := strings.TrimSpace(att.IPAddress); ip != "" {
		return ip
	}
	return strings.TrimSpace(att.IPv6Address)
}

// resolveDirectLANAddress reports whether the container's active network is a
// directly addressed LAN network (macvlan/ipvlan driver or Unraid custom LAN
// interface such as br0/eth0/bond0) and returns the container's own IP on that
// network (preferring IPv4 and falling back to IPv6).
func resolveDirectLANAddress(
	info *dto.ContainerInfo,
	networkMode string,
	networkDrivers map[string]string,
) (string, bool) {
	if info == nil {
		return "", false
	}
	mode := strings.TrimSpace(networkMode)
	if mode == "" {
		mode = strings.TrimSpace(info.NetworkMode)
	}
	if mode == "default" {
		mode = "bridge"
	}

	if mode != "" {
		for _, att := range info.Networks {
			if att.Network == mode || (att.NetworkID != "" && att.NetworkID == mode) {
				if !isDirectLANNetwork(att.Network, att.NetworkID, networkDrivers) {
					return "", false
				}
				if ip := preferredAttachmentIP(att); ip != "" {
					return ip, true
				}
				return strings.TrimSpace(info.IPAddress), true
			}
		}
		if isDirectLANNetwork(mode, mode, networkDrivers) {
			return strings.TrimSpace(info.IPAddress), true
		}
		return "", false
	}

	for _, att := range info.Networks {
		if isDirectLANNetwork(att.Network, att.NetworkID, networkDrivers) {
			if ip := preferredAttachmentIP(att); ip != "" {
				return ip, true
			}
			return strings.TrimSpace(info.IPAddress), true
		}
	}
	return "", false
}

func resolveWebUIURL(
	raw string,
	info *dto.ContainerInfo,
	networkMode string,
	getLANIP func() string,
	networkDrivers map[string]string,
	allowIPPlaceholder bool,
) string {
	resolved := strings.TrimSpace(raw)
	if resolved == "" || len(resolved) > maxContainerURLLen {
		return ""
	}

	directIP, directLAN := resolveDirectLANAddress(info, networkMode, networkDrivers)

	if strings.Contains(resolved, "[IP]") {
		if !allowIPPlaceholder {
			return ""
		}
		targetIP := ""
		if directLAN {
			targetIP = directIP
		} else if getLANIP != nil {
			targetIP = strings.TrimSpace(getLANIP())
		}
		if targetIP == "" {
			return ""
		}
		if strings.Contains(targetIP, ":") && !strings.HasPrefix(targetIP, "[") {
			targetIP = "[" + targetIP + "]"
		}
		resolved = strings.ReplaceAll(resolved, "[IP]", targetIP)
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
			hostPort, ok := resolveContainerHostPort(info, networkMode, containerPort, directLAN)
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

func resolveContainerHostPort(info *dto.ContainerInfo, networkMode string, containerPort int, directLAN bool) (int, bool) {
	// On directly addressed LAN networks (macvlan/ipvlan/br0), the container owns
	// its own LAN IP and exposes containerPort directly without host NAT.
	if directLAN && containerPort >= 1 && containerPort <= 65535 {
		return containerPort, true
	}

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
