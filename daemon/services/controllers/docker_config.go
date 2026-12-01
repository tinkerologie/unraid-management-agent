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

	return buildContainerConfigInfo(res.Container, includeSecrets), nil
}

func buildContainerConfigInfo(inspected container.InspectResponse, includeSecrets bool) *dto.ContainerConfigInfo {
	name := strings.TrimPrefix(inspected.Name, "/")
	state := ""
	if inspected.State != nil {
		state = string(inspected.State.Status)
	}

	info := &dto.ContainerConfigInfo{
		ContainerID:   shortID(inspected.ID),
		FullID:        inspected.ID,
		ContainerName: name,
		State:         state,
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
		info.Mounts = append(info.Mounts, dto.ContainerMountConfig{
			Type:        string(m.Type),
			Name:        m.Name,
			Source:      m.Source,
			Destination: m.Destination,
			Driver:      m.Driver,
			Mode:        m.Mode,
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
