package controllers

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	minGwPriorityAPIMajor = 1
	minGwPriorityAPIMinor = 48
)

func apiVersionAtLeast(version string, minMajor, minMinor int) (bool, error) {
	v := strings.TrimSpace(version)
	v = strings.TrimPrefix(v, "v")
	if v == "" {
		return false, fmt.Errorf("empty Docker Engine API version")
	}

	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return false, fmt.Errorf("invalid Docker Engine API version %q", version)
	}

	major, err := strconv.Atoi(parts[0])
	if err != nil || major < 0 {
		return false, fmt.Errorf("invalid Docker Engine API major version in %q", version)
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil || minor < 0 {
		return false, fmt.Errorf("invalid Docker Engine API minor version in %q", version)
	}

	if major != minMajor {
		return major > minMajor, nil
	}
	return minor >= minMinor, nil
}

// AttachNetwork attaches an existing container to an existing Docker network
// without restarting the container or disturbing existing endpoints. Nonzero
// gw_priority is gated strictly on Docker Engine API >= 1.48 (fail-closed).
func (dc *DockerController) AttachNetwork(ctx context.Context, containerRef, networkRef string, gwPriority *int) (*dto.ContainerNetworkAttachResult, error) {
	if err := lib.ValidateContainerRef(containerRef); err != nil {
		return nil, &DockerUpdateError{
			Stage:         "validation",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: fmt.Sprintf("Invalid container reference: %v", err),
			Err:           err,
		}
	}
	if err := lib.ValidateDockerNetworkRef(networkRef); err != nil {
		return nil, &DockerUpdateError{
			Stage:         "validation",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: fmt.Sprintf("Invalid network reference: %v", err),
			Err:           err,
		}
	}

	if err := dc.initClient(); err != nil {
		return nil, err
	}

	opCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	inspected, err := dc.inspectContainerForAttach(opCtx, containerRef)
	if err != nil {
		return nil, err
	}
	resolvedNet, err := dc.inspectNetworkForAttach(opCtx, networkRef)
	if err != nil {
		return nil, err
	}

	engineAPIVersion, err := dc.verifyGwPrioritySupport(opCtx, gwPriority)
	if err != nil {
		return nil, err
	}

	containerName := strings.TrimPrefix(inspected.Name, "/")
	if isAlreadyAttached(inspected, resolvedNet.ID, resolvedNet.Name) {
		msg := fmt.Sprintf("Container %q is already attached to network %q", containerName, resolvedNet.Name)
		return nil, &DockerUpdateError{
			Stage:         "conflict",
			StatusCode:    http.StatusConflict,
			PublicMessage: msg,
			Err:           fmt.Errorf("%s", msg),
		}
	}

	release, err := reserveDockerUpdate(inspected.ID, containerName)
	if err != nil {
		return nil, err
	}
	defer release()

	// Re-check live state under reservation lock before mutating endpoints.
	inspected, err = dc.inspectContainerForAttach(opCtx, inspected.ID)
	if err != nil {
		return nil, err
	}
	resolvedNet, err = dc.inspectNetworkForAttach(opCtx, resolvedNet.ID)
	if err != nil {
		return nil, err
	}
	containerName = strings.TrimPrefix(inspected.Name, "/")
	if isAlreadyAttached(inspected, resolvedNet.ID, resolvedNet.Name) {
		msg := fmt.Sprintf("Container %q is already attached to network %q", containerName, resolvedNet.Name)
		return nil, &DockerUpdateError{
			Stage:         "conflict",
			StatusCode:    http.StatusConflict,
			PublicMessage: msg,
			Err:           fmt.Errorf("%s", msg),
		}
	}

	beforeStartedAt := ""
	if inspected.State != nil {
		beforeStartedAt = inspected.State.StartedAt
	}
	beforeEndpoints := snapshotAttachedNetworks(inspected)

	var endpointCfg *network.EndpointSettings
	if gwPriority != nil {
		endpointCfg = &network.EndpointSettings{GwPriority: *gwPriority}
	}

	logger.Info("Attaching container %s (%s) to Docker network %s (%s) with gw_priority=%v",
		containerName, shortID(inspected.ID), resolvedNet.Name, shortID(resolvedNet.ID), formatGwPriority(gwPriority))

	if _, err := dc.client.NetworkConnect(opCtx, resolvedNet.ID, client.NetworkConnectOptions{
		Container:      inspected.ID,
		EndpointConfig: endpointCfg,
	}); err != nil {
		status := http.StatusInternalServerError
		if errdefs.IsInvalidArgument(err) {
			status = http.StatusBadRequest
		} else if errdefs.IsConflict(err) {
			status = http.StatusConflict
		} else if errdefs.IsNotFound(err) {
			status = http.StatusNotFound
		}
		return nil, &DockerUpdateError{
			Stage:         "network_connect",
			StatusCode:    status,
			PublicMessage: fmt.Sprintf("Failed to attach network %q to container %q: %v", resolvedNet.Name, containerName, err),
			Err:           fmt.Errorf("network connect failed: %w", err),
		}
	}

	postInspect, err := dc.inspectContainerForAttach(opCtx, inspected.ID)
	if err != nil {
		return nil, &DockerUpdateError{
			Stage:         "verify",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: "Network attach verification failed while re-inspecting container",
			Err:           fmt.Errorf("post-connect inspect failed: %w", err),
		}
	}

	afterStartedAt := ""
	if postInspect.State != nil {
		afterStartedAt = postInspect.State.StartedAt
	}
	if beforeStartedAt != "" && afterStartedAt != beforeStartedAt {
		return nil, &DockerUpdateError{
			Stage:         "verify",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: fmt.Sprintf("Container %q unexpectedly restarted during network attach", containerName),
			Err:           fmt.Errorf("container StartedAt changed from %q to %q during attach", beforeStartedAt, afterStartedAt),
		}
	}

	for prevName, prevID := range beforeEndpoints {
		if !isAlreadyAttached(postInspect, prevID, prevName) {
			return nil, &DockerUpdateError{
				Stage:         "verify",
				StatusCode:    http.StatusInternalServerError,
				PublicMessage: fmt.Sprintf("Existing network attachment %q was lost during attach", prevName),
				Err:           fmt.Errorf("existing network %q (%s) missing after attach", prevName, prevID),
			}
		}
	}

	attachedEndpoint, found := findAttachedEndpoint(postInspect, resolvedNet.ID, resolvedNet.Name)
	if !found || attachedEndpoint == nil {
		return nil, &DockerUpdateError{
			Stage:         "verify",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: fmt.Sprintf("Network %q endpoint not present on container %q after connect", resolvedNet.Name, containerName),
			Err:           fmt.Errorf("attached endpoint for network %q (%s) missing after connect", resolvedNet.Name, resolvedNet.ID),
		}
	}

	if gwPriority != nil && attachedEndpoint.GwPriority != *gwPriority {
		return nil, &DockerUpdateError{
			Stage:         "verify",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: fmt.Sprintf("Attached network %q reports gw_priority=%d instead of requested %d", resolvedNet.Name, attachedEndpoint.GwPriority, *gwPriority),
			Err:           fmt.Errorf("gw_priority mismatch after connect: got %d, want %d", attachedEndpoint.GwPriority, *gwPriority),
		}
	}

	preserved := make([]string, 0, len(beforeEndpoints))
	for name := range beforeEndpoints {
		preserved = append(preserved, name)
	}
	slices.Sort(preserved)

	res := &dto.ContainerNetworkAttachResult{
		ContainerID:       shortID(postInspect.ID),
		ContainerName:     containerName,
		NetworkID:         shortID(resolvedNet.ID),
		NetworkName:       resolvedNet.Name,
		MACAddress:        attachedEndpoint.MacAddress.String(),
		GwPriority:        attachedEndpoint.GwPriority,
		StartedAt:         afterStartedAt,
		PreservedNetworks: preserved,
		EngineAPIVersion:  engineAPIVersion,
		Message:           fmt.Sprintf("Attached container %q to network %q", containerName, resolvedNet.Name),
		Timestamp:         time.Now(),
	}
	if attachedEndpoint.IPAddress.IsValid() {
		res.IPAddress = attachedEndpoint.IPAddress.String()
	}
	if attachedEndpoint.GlobalIPv6Address.IsValid() {
		res.IPv6Address = attachedEndpoint.GlobalIPv6Address.String()
	}
	return res, nil
}

func (dc *DockerController) inspectContainerForAttach(ctx context.Context, ref string) (container.InspectResponse, error) {
	res, err := dc.client.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return container.InspectResponse{}, &DockerUpdateError{
				Stage:         "not_found",
				StatusCode:    http.StatusNotFound,
				PublicMessage: fmt.Sprintf("Container %q not found", ref),
				Err:           err,
			}
		}
		return container.InspectResponse{}, fmt.Errorf("failed to inspect container %q: %w", ref, err)
	}
	if res.Container.ID == "" {
		return container.InspectResponse{}, fmt.Errorf("incomplete container inspection response for %q", ref)
	}
	return res.Container, nil
}

func (dc *DockerController) inspectNetworkForAttach(ctx context.Context, ref string) (network.Inspect, error) {
	res, err := dc.client.NetworkInspect(ctx, ref, client.NetworkInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return network.Inspect{}, &DockerUpdateError{
				Stage:         "not_found",
				StatusCode:    http.StatusNotFound,
				PublicMessage: fmt.Sprintf("Docker network %q not found", ref),
				Err:           err,
			}
		}
		return network.Inspect{}, fmt.Errorf("failed to inspect Docker network %q: %w", ref, err)
	}
	if res.Network.ID == "" || res.Network.Name == "" {
		return network.Inspect{}, fmt.Errorf("incomplete Docker network inspection response for %q", ref)
	}
	return res.Network, nil
}

func (dc *DockerController) verifyGwPrioritySupport(ctx context.Context, gwPriority *int) (string, error) {
	needNonzero := gwPriority != nil && *gwPriority != 0
	ver, err := dc.client.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		if needNonzero {
			return "", &DockerUpdateError{
				Stage:         "version_check",
				StatusCode:    http.StatusBadRequest,
				PublicMessage: "Unable to verify Docker Engine API version >= 1.48 required for nonzero gw_priority",
				Err:           fmt.Errorf("server version check failed for nonzero gw_priority: %w", err),
			}
		}
		return "", nil
	}

	if needNonzero {
		ok, parseErr := apiVersionAtLeast(ver.APIVersion, minGwPriorityAPIMajor, minGwPriorityAPIMinor)
		if parseErr != nil || !ok {
			msg := fmt.Sprintf("Nonzero gw_priority requires Docker Engine API >= %d.%d (server reports %q)",
				minGwPriorityAPIMajor, minGwPriorityAPIMinor, ver.APIVersion)
			return ver.APIVersion, &DockerUpdateError{
				Stage:         "unsupported_api_version",
				StatusCode:    http.StatusBadRequest,
				PublicMessage: msg,
				Err:           fmt.Errorf("%s", msg),
			}
		}
	}

	return ver.APIVersion, nil
}

func snapshotAttachedNetworks(inspected container.InspectResponse) map[string]string {
	out := make(map[string]string)
	if inspected.NetworkSettings == nil {
		return out
	}
	for name, ep := range inspected.NetworkSettings.Networks {
		if ep == nil {
			continue
		}
		out[name] = ep.NetworkID
	}
	return out
}

func findAttachedEndpoint(inspected container.InspectResponse, networkID, networkName string) (*network.EndpointSettings, bool) {
	if inspected.NetworkSettings == nil {
		return nil, false
	}
	if ep, ok := inspected.NetworkSettings.Networks[networkName]; ok && ep != nil {
		return ep, true
	}
	for name, ep := range inspected.NetworkSettings.Networks {
		if ep != nil && (ep.NetworkID == networkID || name == networkName) {
			return ep, true
		}
	}
	return nil, false
}

func isAlreadyAttached(inspected container.InspectResponse, networkID, networkName string) bool {
	_, found := findAttachedEndpoint(inspected, networkID, networkName)
	return found
}

func formatGwPriority(v *int) string {
	if v == nil {
		return "unset"
	}
	return strconv.Itoa(*v)
}
