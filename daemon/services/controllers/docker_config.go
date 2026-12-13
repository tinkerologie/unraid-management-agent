package controllers

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

const redactedEnvValue = "[REDACTED]"

var urlCredentialsPattern = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s/@:]+:[^\s/@]+@`)

func hasSensitiveEnvValue(val string) bool {
	if val == "" {
		return false
	}
	if u, err := url.Parse(strings.TrimSpace(val)); err == nil && u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			return true
		}
	}
	if urlCredentialsPattern.MatchString(val) {
		return true
	}
	return lib.Redact(val) != val
}

// ParseContainerEnv splits raw container Env strings strictly on the first "="
// preserving declaration order, distinguishing empty string values ("KEY=")
// from unset entries ("KEY" with no "="), and redacting sensitive keys or
// embedded connection/credential URLs unless includeSecrets is true.
func ParseContainerEnv(raw []string, includeSecrets bool) []dto.ContainerEnvEntry {
	entries := make([]dto.ContainerEnvEntry, 0, len(raw))
	for _, item := range raw {
		key, val, found := strings.Cut(item, "=")
		if !found {
			entries = append(entries, dto.ContainerEnvEntry{
				Key:   item,
				Unset: true,
			})
			continue
		}

		if !includeSecrets && (lib.IsSensitiveEnvKey(key) || hasSensitiveEnvValue(val)) {
			redacted := redactedEnvValue
			entries = append(entries, dto.ContainerEnvEntry{
				Key:      key,
				Value:    &redacted,
				Redacted: true,
			})
			continue
		}

		v := val
		entries = append(entries, dto.ContainerEnvEntry{
			Key:   key,
			Value: &v,
		})
	}
	return entries
}

// ContainerConfig retrieves the live effective configuration of a container
// directly from Docker ContainerInspect (never cached).
func (dc *DockerController) ContainerConfig(ctx context.Context, containerRef string, includeSecrets bool) (*dto.ContainerConfigInfo, error) {
	if err := lib.ValidateContainerRef(containerRef); err != nil {
		return nil, fmt.Errorf("invalid container reference: %w", err)
	}

	if err := dc.initClient(); err != nil {
		return nil, err
	}

	inspectCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	res, err := dc.client.ContainerInspect(inspectCtx, containerRef, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("container %q not found: %w", containerRef, err)
		}
		return nil, fmt.Errorf("failed to inspect container %q: %w", containerRef, err)
	}

	var imgResult *client.ImageInspectResult
	if res.Container.Image != "" {
		if img, imgErr := dc.client.ImageInspect(inspectCtx, res.Container.Image); imgErr == nil {
			imgResult = &img
		}
	}

	return buildContainerConfigInfo(res.Container, imgResult, includeSecrets), nil
}

// ExtractContainerHealth builds a structured runtime health summary from Docker State.
// Containers without an active healthcheck report status "none".
func ExtractContainerHealth(state *container.State) dto.ContainerHealthStatus {
	if state == nil || state.Health == nil || state.Health.Status == "" {
		return dto.ContainerHealthStatus{Status: "none"}
	}
	status := dto.ContainerHealthStatus{
		Status:        strings.ToLower(string(state.Health.Status)),
		FailingStreak: state.Health.FailingStreak,
	}
	for i := len(state.Health.Log) - 1; i >= 0; i-- {
		entry := state.Health.Log[i]
		if entry == nil {
			continue
		}
		if !entry.End.IsZero() {
			t := entry.End
			status.LastCheck = &t
			break
		}
		if !entry.Start.IsZero() {
			t := entry.Start
			status.LastCheck = &t
			break
		}
	}
	return status
}

func buildContainerSecurityConfig(inspected container.InspectResponse) dto.ContainerSecurityConfig {
	sec := dto.ContainerSecurityConfig{
		GroupAdd:    []string{},
		CapAdd:      []string{},
		CapDrop:     []string{},
		SecurityOpt: []string{},
	}
	if inspected.Config != nil {
		sec.User = inspected.Config.User
	}

	var seccompSet, apparmorSet bool
	if hc := inspected.HostConfig; hc != nil {
		sec.ReadOnly = hc.ReadonlyRootfs
		sec.Privileged = hc.Privileged
		if len(hc.GroupAdd) > 0 {
			sec.GroupAdd = slices.Clone(hc.GroupAdd)
		}
		if len(hc.CapAdd) > 0 {
			sec.CapAdd = slices.Clone(hc.CapAdd)
		}
		if len(hc.CapDrop) > 0 {
			sec.CapDrop = slices.Clone(hc.CapDrop)
		}
		if len(hc.SecurityOpt) > 0 {
			sec.SecurityOpt = slices.Clone(hc.SecurityOpt)
		}

		for _, opt := range hc.SecurityOpt {
			key, val, hasVal := splitSecurityOpt(opt)
			switch strings.ToLower(key) {
			case "no-new-privileges":
				if !hasVal || strings.EqualFold(val, "true") || val == "1" {
					sec.NoNewPrivileges = true
				} else if strings.EqualFold(val, "false") || val == "0" {
					sec.NoNewPrivileges = false
				}
			case "seccomp":
				seccompSet = true
				sec.Seccomp = classifySeccomp(val)
			case "apparmor":
				apparmorSet = true
				sec.AppArmor = classifyAppArmor(val)
			}
		}
	}

	if !seccompSet {
		if sec.Privileged {
			sec.Seccomp = "unconfined"
		} else {
			sec.Seccomp = "default"
		}
	}
	if !apparmorSet && inspected.AppArmorProfile != "" {
		sec.AppArmor = classifyAppArmor(inspected.AppArmorProfile)
	}

	return sec
}

// splitSecurityOpt splits a Docker security_opt token on the first '=' or ':'.
func splitSecurityOpt(opt string) (key, val string, hasVal bool) {
	trimmed := strings.TrimSpace(opt)
	eqIdx := strings.IndexByte(trimmed, '=')
	colonIdx := strings.IndexByte(trimmed, ':')
	idx := -1
	switch {
	case eqIdx >= 0 && colonIdx >= 0:
		idx = min(eqIdx, colonIdx)
	case eqIdx >= 0:
		idx = eqIdx
	case colonIdx >= 0:
		idx = colonIdx
	}
	if idx < 0 {
		return trimmed, "", false
	}
	return strings.TrimSpace(trimmed[:idx]), strings.TrimSpace(trimmed[idx+1:]), true
}

func classifySeccomp(val string) string {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "", "default", "builtin":
		return "default"
	case "unconfined":
		return "unconfined"
	default:
		return "custom"
	}
}

func classifyAppArmor(val string) string {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "":
		return ""
	case "unconfined":
		return "unconfined"
	case "docker-default", "default":
		return "default"
	default:
		return "custom"
	}
}

func buildContainerImageInfo(inspected container.InspectResponse, img *client.ImageInspectResult) *dto.ContainerImageInfo {
	info := &dto.ContainerImageInfo{
		ImageID: inspected.Image,
	}
	if inspected.Config != nil {
		info.Ref = inspected.Config.Image
	}
	if inspected.ImageManifestDescriptor != nil {
		if d := inspected.ImageManifestDescriptor.Digest.String(); d != "" {
			info.Digest = d
		}
		if p := inspected.ImageManifestDescriptor.Platform; p != nil {
			info.Architecture = p.Architecture
			info.OS = p.OS
		}
	}
	if img != nil {
		if info.Digest == "" {
			info.Digest = resolveImageDigest(info.Ref, img.RepoDigests, img.ID)
		}
		if info.Architecture == "" {
			info.Architecture = img.Architecture
		}
		if info.OS == "" {
			info.OS = img.Os
		}
	}
	if info.Digest == "" && strings.HasPrefix(inspected.Image, "sha256:") {
		info.Digest = inspected.Image
	}
	if info.OS == "" && inspected.Platform != "" {
		info.OS = inspected.Platform
	}
	if info.Ref == "" && info.ImageID == "" && info.Digest == "" && info.Architecture == "" && info.OS == "" {
		return nil
	}
	return info
}

// resolveImageDigest extracts a manifest digest from RepoDigests, preferring an
// entry whose repository matches imageRef, and falling back to imageID.
func resolveImageDigest(imageRef string, repoDigests []string, imageID string) string {
	repoPrefix := imageRef
	if atIdx := strings.IndexByte(repoPrefix, '@'); atIdx != -1 {
		repoPrefix = repoPrefix[:atIdx]
	} else if colonIdx := strings.LastIndexByte(repoPrefix, ':'); colonIdx > strings.LastIndexByte(repoPrefix, '/') {
		repoPrefix = repoPrefix[:colonIdx]
	}

	fallback := ""
	for _, rd := range repoDigests {
		repo, digest, ok := strings.Cut(rd, "@")
		if !ok || digest == "" {
			continue
		}
		if fallback == "" {
			fallback = digest
		}
		if repoPrefix != "" && (repo == repoPrefix || strings.HasSuffix(repo, "/"+repoPrefix)) {
			return digest
		}
	}
	if fallback != "" {
		return fallback
	}
	return imageID
}

func buildContainerConfigInfo(inspected container.InspectResponse, img *client.ImageInspectResult, includeSecrets bool) *dto.ContainerConfigInfo {
	name := strings.TrimPrefix(inspected.Name, "/")
	state := ""
	if inspected.State != nil {
		state = string(inspected.State.Status)
	}

	info := &dto.ContainerConfigInfo{
		ContainerID:   shortID(inspected.ID),
		FullID:        inspected.ID,
		ContainerName: name,
		ImageInfo:     buildContainerImageInfo(inspected, img),
		State:         state,
		Health:        ExtractContainerHealth(inspected.State),
		Security:      buildContainerSecurityConfig(inspected),
		Env:           []dto.ContainerEnvEntry{},
		EnvRedacted:   !includeSecrets,
		Labels:        map[string]string{},
		Cmd:           []string{},
		Entrypoint:    []string{},
		Mounts:        make([]dto.ContainerMountConfig, 0, len(inspected.Mounts)),
		Networks:      []dto.ContainerNetworkConfig{},
		RestartPolicy: dto.ContainerRestartPolicyConfig{Name: "no"},
		Timestamp:     time.Now(),
	}

	if inspected.Config != nil {
		info.Image = inspected.Config.Image
		info.User = inspected.Config.User
		info.WorkingDir = inspected.Config.WorkingDir
		info.Env = ParseContainerEnv(inspected.Config.Env, includeSecrets)
		if len(inspected.Config.Labels) > 0 {
			info.Labels = maps.Clone(inspected.Config.Labels)
		}
		if len(inspected.Config.Cmd) > 0 {
			info.Cmd = slices.Clone(inspected.Config.Cmd)
		}
		if len(inspected.Config.Entrypoint) > 0 {
			info.Entrypoint = slices.Clone(inspected.Config.Entrypoint)
		}
		info.Compose = lib.ExtractComposeMetadata(inspected.Config.Labels)
		if hc := inspected.Config.Healthcheck; hc != nil {
			hcCfg := &dto.ContainerHealthcheckConfig{
				Test:    slices.Clone(hc.Test),
				Retries: hc.Retries,
			}
			if hc.Interval > 0 {
				hcCfg.Interval = hc.Interval.String()
			}
			if hc.Timeout > 0 {
				hcCfg.Timeout = hc.Timeout.String()
			}
			if hc.StartPeriod > 0 {
				hcCfg.StartPeriod = hc.StartPeriod.String()
			}
			if hc.StartInterval > 0 {
				hcCfg.StartInterval = hc.StartInterval.String()
			}
			info.Healthcheck = hcCfg
		}
	}

	for _, m := range inspected.Mounts {
		mode := "ro"
		if m.RW {
			mode = "rw"
		}
		info.Mounts = append(info.Mounts, dto.ContainerMountConfig{
			Type:        string(m.Type),
			Name:        m.Name,
			Source:      m.Source,
			Destination: m.Destination,
			Driver:      m.Driver,
			Mode:        mode,
			RW:          m.RW,
			Propagation: string(m.Propagation),
		})
	}

	if inspected.HostConfig != nil && inspected.HostConfig.RestartPolicy.Name != "" {
		info.RestartPolicy = dto.ContainerRestartPolicyConfig{
			Name:              string(inspected.HostConfig.RestartPolicy.Name),
			MaximumRetryCount: inspected.HostConfig.RestartPolicy.MaximumRetryCount,
		}
	}

	if inspected.NetworkSettings != nil && len(inspected.NetworkSettings.Networks) > 0 {
		networks := make([]dto.ContainerNetworkConfig, 0, len(inspected.NetworkSettings.Networks))
		for netName, ep := range inspected.NetworkSettings.Networks {
			if ep == nil {
				continue
			}
			cfg := dto.ContainerNetworkConfig{
				Network:    netName,
				NetworkID:  ep.NetworkID,
				MACAddress: ep.MacAddress.String(),
				GwPriority: ep.GwPriority,
				Aliases:    slices.Clone(ep.Aliases),
			}
			if ep.IPAddress.IsValid() {
				cfg.IPAddress = ep.IPAddress.String()
			}
			if ep.Gateway.IsValid() {
				cfg.Gateway = ep.Gateway.String()
			}
			if ep.GlobalIPv6Address.IsValid() {
				cfg.IPv6Address = ep.GlobalIPv6Address.String()
			}
			networks = append(networks, cfg)
		}
		slices.SortFunc(networks, func(a, b dto.ContainerNetworkConfig) int {
			return cmp.Compare(a.Network, b.Network)
		})
		info.Networks = networks
	}

	return info
}
