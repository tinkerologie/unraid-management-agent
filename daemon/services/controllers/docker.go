package controllers

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// Update-check timeouts. Registry calls (DistributionInspect) hang on networks
// without outbound internet access (issue #123), so checks are bounded tightly:
// a healthy registry answers in well under a second, while an unreachable one
// must fail fast instead of wedging the update collector for minutes.
const (
	// allContainersUpdateCheckTimeout bounds a full all-containers check.
	allContainersUpdateCheckTimeout = 30 * time.Second
	// containerUpdateCheckTimeout bounds a single container's registry check.
	containerUpdateCheckTimeout = 10 * time.Second
)

// DockerController provides control operations for Docker containers using the Docker SDK.
// It handles container lifecycle operations including start, stop, restart, pause, and unpause.
type DockerController struct {
	client            *client.Client
	composeExecFn     composeExecFunc
	composeResolveFn  composeResolveFunc
	logWindowMaxBytes int64
}

// NewDockerController creates a new Docker controller with SDK client.
func NewDockerController() *DockerController {
	return &DockerController{}
}

// initClient initializes the Docker client if not already done
func (dc *DockerController) initClient() error {
	if dc.client != nil {
		return nil
	}

	dockerClient, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation()) //nolint:staticcheck,govet // SA1019: Updating to new API in future version
	if err != nil {
		return fmt.Errorf("failed to create Docker client: %w", err)
	}

	dc.client = dockerClient
	return nil
}

// Start starts a Docker container by ID or name using the Docker SDK.
func (dc *DockerController) Start(containerID string) error {
	logger.Info("Starting Docker container: %s", containerID)

	if err := dc.initClient(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := dc.client.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("failed to start container %s: %w", containerID, err)
	}

	logger.Info("Successfully started Docker container: %s", containerID)
	return nil
}

// Stop stops a Docker container by ID or name using the Docker SDK.
func (dc *DockerController) Stop(containerID string) error {
	logger.Info("Stopping Docker container: %s", containerID)

	if err := dc.initClient(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Use default timeout (container's StopTimeout or 10 seconds)
	if _, err := dc.client.ContainerStop(ctx, containerID, client.ContainerStopOptions{}); err != nil {
		return fmt.Errorf("failed to stop container %s: %w", containerID, err)
	}

	logger.Info("Successfully stopped Docker container: %s", containerID)
	return nil
}

// Restart restarts a Docker container by ID or name using the Docker SDK.
func (dc *DockerController) Restart(containerID string) error {
	logger.Info("Restarting Docker container: %s", containerID)

	if err := dc.initClient(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Use default timeout for restart
	if _, err := dc.client.ContainerRestart(ctx, containerID, client.ContainerRestartOptions{}); err != nil {
		return fmt.Errorf("failed to restart container %s: %w", containerID, err)
	}

	logger.Info("Successfully restarted Docker container: %s", containerID)
	return nil
}

// Pause pauses a running Docker container by ID or name using the Docker SDK.
func (dc *DockerController) Pause(containerID string) error {
	logger.Info("Pausing Docker container: %s", containerID)

	if err := dc.initClient(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := dc.client.ContainerPause(ctx, containerID, client.ContainerPauseOptions{}); err != nil {
		return fmt.Errorf("failed to pause container %s: %w", containerID, err)
	}

	logger.Info("Successfully paused Docker container: %s", containerID)
	return nil
}

// Unpause resumes a paused Docker container by ID or name using the Docker SDK.
func (dc *DockerController) Unpause(containerID string) error {
	logger.Info("Unpausing Docker container: %s", containerID)

	if err := dc.initClient(); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := dc.client.ContainerUnpause(ctx, containerID, client.ContainerUnpauseOptions{}); err != nil {
		return fmt.Errorf("failed to unpause container %s: %w", containerID, err)
	}

	logger.Info("Successfully unpaused Docker container: %s", containerID)
	return nil
}

// Remove removes a Docker container by ID or name (force-stopping it if running).
// When removeImage is true it also removes the container's image (best-effort;
// logs a warning if the image is still in use by other containers).
func (dc *DockerController) Remove(containerID string, removeImage bool) error {
	logger.Info("Removing Docker container: %s (removeImage=%v)", containerID, removeImage)

	if err := dc.initClient(); err != nil {
		return fmt.Errorf("docker unavailable: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Capture image reference before removal so we can optionally clean it up.
	var imageRef string
	if removeImage {
		if inspectResult, err := dc.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{}); err == nil && inspectResult.Container.Config != nil {
			imageRef = inspectResult.Container.Config.Image
		}
	}

	if _, err := dc.client.ContainerRemove(ctx, containerID, client.ContainerRemoveOptions{Force: true}); err != nil {
		return fmt.Errorf("failed to remove container %q: %w", containerID, err)
	}

	logger.Info("Successfully removed Docker container: %s", containerID)

	if removeImage && imageRef != "" {
		if _, err := dc.client.ImageRemove(ctx, imageRef, client.ImageRemoveOptions{}); err != nil {
			logger.Warning("Docker: container removed but image %s not removed (may be in use by other containers): %v", imageRef, err)
		} else {
			logger.Info("Docker: removed image %s", imageRef)
		}
	}

	return nil
}

// dockerAutostartFile is the path to the Unraid autostart list. It is a package-level
// variable so tests can point it at a temp file without touching the real path.
//
// VERIFIED 2026-06-07 on Unraid 7.x (192.168.20.21):
//   - /var/lib/docker/unraid-autostart contains one container NAME per line (no quotes,
//     no extra fields), in the order Unraid starts them at boot. The file is the
//     canonical source of truth for which containers auto-start — the WebUI reads/writes
//     this file directly. Empty lines are ignored by Unraid.
//   - /boot/config/plugins/dockerMan/userprefs.cfg holds the UI ordering (indexed
//     key=value pairs) and is NOT the runtime autostart gate; do not write to it.
var dockerAutostartFile = "/var/lib/docker/unraid-autostart"

// SetAutostart enables or disables autostart for a container by adding or removing its
// name from the Unraid autostart file (/var/lib/docker/unraid-autostart).
//
// The file format is one container name per line (plain text, no quotes). Order is
// preserved for names that remain in the file. The write is atomic (write-then-rename).
// The container ID is resolved to a name via ContainerInspect when it does not look like
// a plain name (i.e. when a Docker daemon is reachable and the ID is a hash).
func (dc *DockerController) SetAutostart(containerID string, enabled bool) error {
	logger.Info("Docker: SetAutostart(%s, %v)", containerID, enabled)

	// Resolve the container name. The autostart file uses names, not IDs.
	name, err := dc.resolveContainerName(containerID)
	if err != nil {
		return fmt.Errorf("cannot resolve container name for %q: %w", containerID, err)
	}

	return modifyAutostartFile(dockerAutostartFile, name, enabled)
}

// resolveContainerName returns the plain container name for a given ID or name.
// If the Docker daemon is unreachable (no client), the input is returned unchanged so
// that callers that already have a plain name (e.g. from the cache) still work.
func (dc *DockerController) resolveContainerName(containerID string) (string, error) {
	if err := dc.initClient(); err != nil {
		// No daemon available — treat containerID as the name as-is.
		logger.Warning("Docker: daemon unavailable for name resolution, using %q as-is: %v", containerID, err)
		return containerID, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	info, err := dc.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		return "", fmt.Errorf("ContainerInspect failed: %w", err)
	}

	name := strings.TrimPrefix(info.Container.Name, "/")
	return name, nil
}

// modifyAutostartFile is the pure, testable file-manipulation helper.
// It reads the autostart file at path, adds or removes containerName, and writes the
// result atomically. Order of existing entries is preserved; appends at end when adding.
func modifyAutostartFile(path, containerName string, enabled bool) error {
	// Read existing entries (file may not exist yet — treat as empty).
	// path is the package-level dockerAutostartFile constant (or a test temp path) — not user input.
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is a controlled constant, not user input
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to read autostart file %s: %w", path, err)
	}

	// Parse: split on newlines, keep non-empty, non-duplicate names.
	lines := strings.Split(string(data), "\n")
	entries := make([]string, 0, len(lines))
	found := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if trimmed == containerName {
			found = true
			if enabled {
				// Already present — keep it.
				entries = append(entries, trimmed)
			}
			// If !enabled: skip (i.e. remove) this entry.
		} else {
			entries = append(entries, trimmed)
		}
	}

	if enabled && !found {
		// Container not in the list — append it.
		entries = append(entries, containerName)
	}

	if !enabled && !found {
		// Already absent — nothing to do.
		logger.Info("Docker: autostart: %s was not in the list (no change)", containerName)
	}

	// Build file content: one name per line, trailing newline.
	content := strings.Join(entries, "\n")
	if len(entries) > 0 {
		content += "\n"
	}

	// Atomic write: write to a temp file in the same directory, then rename.
	dir := "."
	if idx := strings.LastIndex(path, "/"); idx >= 0 {
		dir = path[:idx]
	}
	tmp, err := os.CreateTemp(dir, ".autostart-tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file for autostart write: %w", err)
	}
	tmpName := tmp.Name()

	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("failed to write autostart temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("failed to close autostart temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("failed to rename autostart temp file to %s: %w", path, err)
	}

	action := "added to"
	if !enabled {
		action = "removed from"
	}
	logger.Info("Docker: %s autostart list (%s)", containerName, action)
	return nil
}

// Close closes the Docker client connection.
func (dc *DockerController) Close() error {
	if dc.client != nil {
		return dc.client.Close()
	}
	return nil
}

// ContainerLogs retrieves stdout/stderr logs from a specific Docker container.
// This is equivalent to `docker logs <container_id>`.
func (dc *DockerController) ContainerLogs(containerRef string, tail int, since string, timestamps bool) (*dto.ContainerLogs, error) {
	logger.Info("Getting logs for Docker container: %s (tail=%d)", containerRef, tail)

	if err := dc.initClient(); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Inspect container to get its name
	inspectResult, err := dc.client.ContainerInspect(ctx, containerRef, client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to inspect container %s: %w", containerRef, err)
	}

	containerInfo := inspectResult.Container
	containerName := strings.TrimPrefix(containerInfo.Name, "/")

	// Build log options
	tailStr := "100"
	if tail > 0 {
		if tail > 5000 {
			tail = 5000
		}
		tailStr = fmt.Sprintf("%d", tail)
	}

	logOptions := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       tailStr,
		Timestamps: timestamps,
	}

	if since != "" {
		logOptions.Since = since
	}

	reader, err := dc.client.ContainerLogs(ctx, containerRef, logOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to get logs for container %s: %w", containerRef, err)
	}
	defer func() { _ = reader.Close() }()

	// Read log output — Docker multiplexes stdout/stderr with 8-byte headers.
	// We read raw bytes and strip the Docker stream headers.
	rawBytes, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read log stream for container %s: %w", containerRef, err)
	}

	// Strip Docker multiplexed stream headers (8 bytes per frame).
	// Each frame: [stream_type(1)][0][0][0][size(4)][payload(size)]
	logContent := stripDockerStreamHeaders(rawBytes)

	lineCount := 0
	for _, b := range logContent {
		if b == '\n' {
			lineCount++
		}
	}

	result := &dto.ContainerLogs{
		ContainerID:   containerInfo.ID[:12],
		ContainerName: containerName,
		Logs:          logContent,
		LineCount:     lineCount,
		Since:         since,
		Timestamp:     time.Now(),
	}

	logger.Debug("Retrieved %d log lines for container %s", lineCount, containerRef)
	return result, nil
}

// stripDockerStreamHeaders removes Docker multiplexed stream headers from raw log output.
// Docker stream format: [type(1)][0(3)][size(4 big-endian)][payload(size)]
func stripDockerStreamHeaders(raw []byte) string {
	var result strings.Builder
	i := 0
	for i < len(raw) {
		// Need at least 8 bytes for header
		if i+8 > len(raw) {
			// Remaining bytes without valid header — append as-is
			result.Write(raw[i:])
			break
		}

		// Check for valid stream type header (0=stdin, 1=stdout, 2=stderr)
		streamType := raw[i]
		if streamType > 2 {
			// Not a multiplexed stream — return the entire content as-is
			return string(raw)
		}

		// Read payload size (big-endian uint32)
		size := int(raw[i+4])<<24 | int(raw[i+5])<<16 | int(raw[i+6])<<8 | int(raw[i+7])
		i += 8

		// Read payload
		end := min(i+size, len(raw))
		result.Write(raw[i:end])
		i = end
	}
	return result.String()
}

// CheckContainerUpdate checks if a specific container has an update available.
// It uses DistributionInspect to compare the local image digest with the registry digest
// without pulling the image, making it significantly faster and bandwidth-free.
// The check is bounded by both the caller's context (cancellable on shutdown)
// and containerUpdateCheckTimeout.
func (dc *DockerController) CheckContainerUpdate(parentCtx context.Context, containerRef string) (*dto.ContainerUpdateInfo, error) {
	logger.Info("Checking for update: container %s", containerRef)

	if err := dc.initClient(); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(parentCtx, containerUpdateCheckTimeout)
	defer cancel()

	// Inspect container to get image reference
	inspectResult, err := dc.client.ContainerInspect(ctx, containerRef, client.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to inspect container %s: %w", containerRef, err)
	}

	containerInfo := inspectResult.Container
	imageName := containerInfo.Config.Image
	containerName := strings.TrimPrefix(containerInfo.Name, "/")

	// Get local image info to extract current digest from RepoDigests
	imageResult, err := dc.client.ImageInspect(ctx, containerInfo.Image)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect local image for %s: %w", containerName, err)
	}

	// Extract current digest from RepoDigests (format: "repo@sha256:abc...")
	currentDigest := ""
	for _, rd := range imageResult.RepoDigests {
		if idx := strings.LastIndex(rd, "@"); idx != -1 {
			currentDigest = rd[idx+1:]
			break
		}
	}

	// If no RepoDigests (locally built image), fall back to image ID comparison
	if currentDigest == "" {
		currentDigest = imageResult.ID
	}

	// Use DistributionInspect to get the remote registry digest without pulling
	auth := resolveRegistryAuthForImage(imageName)
	distResult, err := dc.client.DistributionInspect(ctx, imageName, client.DistributionInspectOptions{
		EncodedRegistryAuth: auth.Encoded,
	})
	if err != nil {
		// Fall back: if DistributionInspect fails (e.g., auth required, registry down),
		// report as unable to check rather than failing entirely
		logger.Warning("Docker: DistributionInspect failed for %s, cannot check update: %s",
			imageName, redactRegistrySecrets(err.Error(), auth.Secrets))
		return &dto.ContainerUpdateInfo{
			ContainerID:     shortID(containerInfo.ID),
			ContainerName:   containerName,
			Image:           imageName,
			CurrentDigest:   currentDigest,
			UpdateAvailable: false,
			Timestamp:       time.Now(),
		}, nil
	}

	latestDigest := distResult.Descriptor.Digest.String()
	updateAvailable := currentDigest != latestDigest

	logger.Info("Update check for %s: current=%s, latest=%s, update=%v",
		containerName, shortDigest(currentDigest), shortDigest(latestDigest), updateAvailable)

	return &dto.ContainerUpdateInfo{
		ContainerID:     shortID(containerInfo.ID),
		ContainerName:   containerName,
		Image:           imageName,
		CurrentDigest:   currentDigest,
		LatestDigest:    latestDigest,
		UpdateAvailable: updateAvailable,
		Timestamp:       time.Now(),
	}, nil
}

// CheckAllContainerUpdates checks all running containers for available updates.
// Uses concurrent registry checks with a semaphore to avoid overwhelming the registry.
// The run is bounded by both the caller's context (cancellable on shutdown) and
// allContainersUpdateCheckTimeout; containers not checked before the deadline
// are reported without update information.
func (dc *DockerController) CheckAllContainerUpdates(parentCtx context.Context) (*dto.ContainerUpdatesResult, error) {
	logger.Info("Checking all containers for updates")

	if err := dc.initClient(); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(parentCtx, allContainersUpdateCheckTimeout)
	defer cancel()

	// List all containers
	listResult, err := dc.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	// Check updates concurrently with a semaphore (max 5 concurrent registry calls)
	const maxConcurrency = 5
	sem := make(chan struct{}, maxConcurrency)

	results := make([]dto.ContainerUpdateInfo, len(listResult.Items))
	var mu sync.Mutex
	updatesAvailable := 0

	var wg sync.WaitGroup
	for i, c := range listResult.Items {
		wg.Go(func() {
			// Acquire semaphore
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			name := ""
			if len(c.Names) > 0 {
				name = strings.TrimPrefix(c.Names[0], "/")
			}

			updateInfo, err := dc.CheckContainerUpdate(ctx, c.ID)
			if err != nil {
				logger.Warning("Docker: Failed to check update for %s: %v", name, err)
				results[i] = dto.ContainerUpdateInfo{
					ContainerID:     shortID(c.ID),
					ContainerName:   name,
					Image:           c.Image,
					UpdateAvailable: false,
					Timestamp:       time.Now(),
				}
				return
			}

			results[i] = *updateInfo
			if updateInfo.UpdateAvailable {
				mu.Lock()
				updatesAvailable++
				mu.Unlock()
			}
		})
	}

	wg.Wait()

	result := &dto.ContainerUpdatesResult{
		Containers:       results,
		TotalCount:       len(results),
		UpdatesAvailable: updatesAvailable,
		Timestamp:        time.Now(),
	}

	logger.Info("Update check complete: %d containers, %d updates available", result.TotalCount, result.UpdatesAvailable)
	return result, nil
}

// GetContainerSize returns size information for a specific container.
func (dc *DockerController) GetContainerSize(containerRef string) (*dto.ContainerSizeInfo, error) {
	logger.Debug("Getting container size: %s", containerRef)

	if err := dc.initClient(); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Inspect with size option
	inspectResult, err := dc.client.ContainerInspect(ctx, containerRef, client.ContainerInspectOptions{Size: true})
	if err != nil {
		return nil, fmt.Errorf("failed to inspect container %s: %w", containerRef, err)
	}

	containerInfo := inspectResult.Container
	containerName := strings.TrimPrefix(containerInfo.Name, "/")

	// Get image size
	var imageSize int64
	imageResult, err := dc.client.ImageInspect(ctx, containerInfo.Image)
	if err == nil {
		imageSize = imageResult.Size
	}

	var sizeRw, sizeRootFs int64
	if containerInfo.SizeRw != nil {
		sizeRw = *containerInfo.SizeRw
	}
	if containerInfo.SizeRootFs != nil {
		sizeRootFs = *containerInfo.SizeRootFs
	}

	var sizeLog *int64
	if isLocalDockerDaemon(dc.client.DaemonHost()) {
		sizeLog = containerLogSizeBytes(containerInfo.LogPath)
	}

	return &dto.ContainerSizeInfo{
		ContainerID:   shortID(containerInfo.ID),
		ContainerName: containerName,
		SizeRw:        sizeRw,
		SizeRootFs:    sizeRootFs,
		ImageSize:     imageSize,
		SizeLog:       sizeLog,
		SizeDisplay:   formatBytes(sizeRootFs),
		Timestamp:     time.Now(),
	}, nil
}

var sha256DigestPattern = regexp.MustCompile(`^sha256:[0-9a-fA-F]{64}$`)

// DockerUpdateOptions configures container update behavior for UpdateContainerWithOptions.
type DockerUpdateOptions struct {
	Pull           bool
	Recreate       bool
	DryRun         bool
	ExpectedDigest string
}

// UpdateContainer updates a specific container by pulling the latest image and recreating it.
func (dc *DockerController) UpdateContainer(containerRef string, force bool) (*dto.ContainerUpdateResult, error) {
	return dc.UpdateContainerWithOptions(context.Background(), containerRef, DockerUpdateOptions{
		Pull:     true,
		Recreate: force,
	})
}

// UpdateContainerWithOptions updates or recreates a container according to opts.
func (dc *DockerController) UpdateContainerWithOptions(parentCtx context.Context, containerRef string, opts DockerUpdateOptions) (*dto.ContainerUpdateResult, error) {
	if err := lib.ValidateContainerRef(containerRef); err != nil {
		return nil, &DockerUpdateError{
			Stage:         "validate",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: err.Error(),
			Err:           err,
		}
	}
	expectedDigest, err := normalizeExpectedDigest(opts.ExpectedDigest)
	if err != nil {
		return nil, err
	}
	logger.Info("Updating container: %s (pull=%v, recreate=%v, dry_run=%v, expected_digest=%v)",
		containerRef, opts.Pull, opts.Recreate, opts.DryRun, expectedDigest != "")

	if err := dc.initClient(); err != nil {
		return nil, &DockerUpdateError{
			Stage:         "init",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: "Docker client unavailable",
			Err:           err,
		}
	}

	ctx, cancel := context.WithTimeout(parentCtx, 10*time.Minute)
	defer cancel()

	// Inspect container
	inspectResult, err := dc.client.ContainerInspect(ctx, containerRef, client.ContainerInspectOptions{})
	if err != nil {
		status := http.StatusInternalServerError
		msg := "Failed to inspect container"
		if errdefs.IsNotFound(err) {
			status = http.StatusNotFound
			msg = fmt.Sprintf("Container %q not found", containerRef)
		}
		return nil, &DockerUpdateError{
			Stage:         "inspect",
			StatusCode:    status,
			PublicMessage: msg,
			Err:           fmt.Errorf("failed to inspect container: %w", err),
		}
	}

	containerInfo := inspectResult.Container
	if containerInfo.Config == nil || containerInfo.HostConfig == nil || containerInfo.ID == "" || strings.TrimPrefix(containerInfo.Name, "/") == "" {
		return nil, &DockerUpdateError{
			Stage:         "validate",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: "Incomplete container configuration in Docker inspect",
			Err:           fmt.Errorf("incomplete container configuration in Docker inspect"),
		}
	}
	if containerInfo.HostConfig.AutoRemove {
		return nil, &DockerUpdateError{
			Stage:         "validate",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: "Cannot safely update an auto-remove container",
			Err:           fmt.Errorf("cannot safely update an auto-remove container"),
		}
	}
	imageName := containerInfo.Config.Image
	previousImageID := containerInfo.Image
	containerName := strings.TrimPrefix(containerInfo.Name, "/")

	localImage, localImageErr := dc.client.ImageInspect(ctx, previousImageID)
	localDigest := ""
	if localImageErr == nil {
		localDigest = extractDigestForImage(localImage.RepoDigests, imageName)
	}
	targetPlatform := resolveTargetPlatform(localImage, localImageErr == nil)
	platformStr := formatPlatform(targetPlatform)

	if opts.DryRun {
		return dc.dryRunContainerUpdate(ctx, containerInfo.ID, containerName, imageName, previousImageID, localImage, localImageErr == nil, localDigest, targetPlatform, platformStr, opts, expectedDigest)
	}

	release, err := reserveDockerUpdate(containerInfo.ID, containerName)
	if err != nil {
		return nil, err
	}
	defer release()

	// Re-inspect under reservation so concurrent operations (such as AttachNetwork)
	// that finished right before reserveDockerUpdate cannot have their NetworkSettings discarded.
	if freshResult, freshErr := dc.client.ContainerInspect(ctx, containerRef, client.ContainerInspectOptions{}); freshErr != nil {
		status := http.StatusInternalServerError
		msg := "Failed to re-inspect reserved container"
		if errdefs.IsNotFound(freshErr) {
			status = http.StatusNotFound
			msg = fmt.Sprintf("Container %q not found", containerRef)
		}
		return nil, &DockerUpdateError{
			Stage:         "inspect",
			StatusCode:    status,
			PublicMessage: msg,
			Err:           fmt.Errorf("failed to re-inspect container: %w", freshErr),
		}
	} else if freshResult.Container.Config != nil && freshResult.Container.HostConfig != nil && freshResult.Container.ID == containerInfo.ID {
		containerInfo = freshResult.Container
		imageName = containerInfo.Config.Image
		previousImageID = containerInfo.Image
	}

	if !opts.Pull {
		if !opts.Recreate {
			if expectedDigest != "" {
				if localImageErr != nil || !repoDigestsContainDigest(localImage.RepoDigests, expectedDigest) {
					return nil, &DockerUpdateError{
						Stage:         "preflight",
						StatusCode:    http.StatusConflict,
						PublicMessage: fmt.Sprintf("Local image does not match expected digest %s and pull=false", expectedDigest),
						Err:           fmt.Errorf("local image %s does not contain expected digest %s", previousImageID, expectedDigest),
					}
				}
			}
			unchanged := false
			return &dto.ContainerUpdateResult{
				ContainerID:    shortID(containerInfo.ID),
				ContainerName:  containerName,
				Image:          imageName,
				CurrentImageID: previousImageID,
				TargetImageID:  previousImageID,
				ResolvedDigest: localDigest,
				ExpectedDigest: expectedDigest,
				Platform:       platformStr,
				Pulled:         false,
				ImageChanged:   &unchanged,
				Updated:        false,
				Recreated:      false,
				Decision:       "skipped",
				Reason:         "pull=false and recreate=false",
				Message:        "No pull or recreate requested",
				Timestamp:      time.Now(),
			}, nil
		}

		// Resolve the actual local image referenced by Config.Image before stopping
		// the container so recreate verifies against what Docker will actually create.
		targetImage, err := dc.client.ImageInspect(ctx, imageName)
		if err != nil {
			status := http.StatusInternalServerError
			msg := "Failed to inspect local target image"
			if errdefs.IsNotFound(err) {
				status = http.StatusNotFound
				msg = fmt.Sprintf("Local image %q not found", imageName)
			}
			return nil, &DockerUpdateError{
				Stage:         "inspect",
				StatusCode:    status,
				PublicMessage: msg,
				Err:           fmt.Errorf("failed to inspect local image %s: %w", imageName, err),
			}
		}
		targetImageID := targetImage.ID
		targetDigest := extractDigestForImage(targetImage.RepoDigests, imageName)
		if targetDigest == "" && targetImageID == previousImageID {
			targetDigest = localDigest
		}
		if expectedDigest != "" && !repoDigestsContainDigest(targetImage.RepoDigests, expectedDigest) {
			return nil, &DockerUpdateError{
				Stage:         "preflight",
				StatusCode:    http.StatusConflict,
				PublicMessage: fmt.Sprintf("Local image does not match expected digest %s and pull=false", expectedDigest),
				Err:           fmt.Errorf("local image %s does not contain expected digest %s", targetImageID, expectedDigest),
			}
		}
		imageChanged := previousImageID != targetImageID

		replacementID, message, err := dc.recreateDockerContainerWithOptions(ctx, containerInfo, nil, targetImageID)
		if err != nil {
			return nil, &DockerUpdateError{
				Stage:         "recreate",
				StatusCode:    http.StatusInternalServerError,
				PublicMessage: err.Error(),
				Err:           err,
			}
		}
		decision := "recreated"
		reason := "recreate=true with pull=false"
		if imageChanged {
			reason = "recreate=true with pull=false (local tag points to different image ID)"
		}
		logger.Info("Successfully recreated container %s without pulling", containerName)
		return &dto.ContainerUpdateResult{
			ContainerID:    shortID(replacementID),
			ContainerName:  containerName,
			Image:          imageName,
			PreviousDigest: previousImageID,
			NewDigest:      targetImageID,
			CurrentImageID: previousImageID,
			TargetImageID:  targetImageID,
			ResolvedDigest: targetDigest,
			ExpectedDigest: expectedDigest,
			Platform:       platformStr,
			Pulled:         false,
			ImageChanged:   &imageChanged,
			Updated:        imageChanged,
			Recreated:      true,
			Decision:       decision,
			Reason:         reason,
			Message:        message,
			Timestamp:      time.Now(),
		}, nil
	}

	auth := resolveRegistryAuthForImage(imageName)
	var targetImageID string
	var resolvedDigest string
	var createPlatform *ocispec.Platform
	var verifyImageID string

	if expectedDigest != "" {
		distResult, err := dc.client.DistributionInspect(ctx, imageName, client.DistributionInspectOptions{
			EncodedRegistryAuth: auth.Encoded,
		})
		if err != nil {
			return nil, classifyRegistryError(err, "preflight", imageName, auth.Secrets)
		}
		resolvedDigest = strings.ToLower(distResult.Descriptor.Digest.String())
		if resolvedDigest != expectedDigest {
			return nil, &DockerUpdateError{
				Stage:         "preflight",
				StatusCode:    http.StatusConflict,
				PublicMessage: fmt.Sprintf("Registry digest %s does not match expected digest %s", resolvedDigest, expectedDigest),
				Err:           fmt.Errorf("expected digest %s, got %s", expectedDigest, resolvedDigest),
			}
		}
		if len(distResult.Platforms) > 0 && !platformSupported(distResult.Platforms, targetPlatform) {
			return nil, &DockerUpdateError{
				Stage:         "preflight",
				StatusCode:    http.StatusBadRequest,
				PublicMessage: fmt.Sprintf("Image manifest does not support target platform %s", platformStr),
				Err:           fmt.Errorf("target platform %s not present in manifest platforms", platformStr),
			}
		}

		immutableRef := repoWithoutTagOrDigest(imageName) + "@" + resolvedDigest
		pullResp, err := dc.client.ImagePull(ctx, immutableRef, client.ImagePullOptions{
			RegistryAuth: auth.Encoded,
			Platforms:    []ocispec.Platform{targetPlatform},
		})
		if err != nil {
			return nil, classifyRegistryError(err, "pull", imageName, auth.Secrets)
		}
		if err := pullResp.Wait(ctx); err != nil {
			return nil, classifyRegistryError(err, "pull", imageName, auth.Secrets)
		}

		pulledImage, err := dc.client.ImageInspect(ctx, immutableRef)
		if err != nil {
			return nil, &DockerUpdateError{
				Stage:         "verify",
				StatusCode:    http.StatusInternalServerError,
				PublicMessage: "Failed to inspect pulled image",
				Err:           fmt.Errorf("failed to inspect pulled image %s: %w", immutableRef, err),
			}
		}
		if len(pulledImage.RepoDigests) > 0 && !repoDigestsContainDigest(pulledImage.RepoDigests, resolvedDigest) {
			return nil, &DockerUpdateError{
				Stage:         "verify",
				StatusCode:    http.StatusConflict,
				PublicMessage: fmt.Sprintf("Pulled image does not contain verified digest %s", resolvedDigest),
				Err:           fmt.Errorf("pulled image %s missing repo digest %s", pulledImage.ID, resolvedDigest),
			}
		}
		if pulledImage.Os != "" && pulledImage.Architecture != "" && !imageMatchesPlatform(pulledImage, targetPlatform) {
			return nil, &DockerUpdateError{
				Stage:         "verify",
				StatusCode:    http.StatusBadRequest,
				PublicMessage: fmt.Sprintf("Pulled image platform %s/%s does not match target %s", pulledImage.Os, pulledImage.Architecture, platformStr),
				Err:           fmt.Errorf("pulled image platform %s/%s mismatches target %s", pulledImage.Os, pulledImage.Architecture, platformStr),
			}
		}

		// Docker cannot tag to a digest reference (repo@sha256:...); the immutable
		// pull above already makes digest-pinned references available locally.
		if !strings.Contains(imageName, "@") {
			if _, err := dc.client.ImageTag(ctx, client.ImageTagOptions{
				Source: pulledImage.ID,
				Target: imageName,
			}); err != nil {
				return nil, &DockerUpdateError{
					Stage:         "tag",
					StatusCode:    http.StatusInternalServerError,
					PublicMessage: "Failed to tag verified image",
					Err:           fmt.Errorf("failed to tag %s as %s: %w", pulledImage.ID, imageName, err),
				}
			}
		}

		targetImageID = pulledImage.ID
		verifyImageID = pulledImage.ID
		createPlatform = &targetPlatform
	} else {
		pullResp, err := dc.client.ImagePull(ctx, imageName, client.ImagePullOptions{
			RegistryAuth: auth.Encoded,
		})
		if err != nil {
			return nil, classifyRegistryError(err, "pull", imageName, auth.Secrets)
		}
		// Moby Wait consumes and closes the pull stream and reports embedded errors.
		if err := pullResp.Wait(ctx); err != nil {
			return nil, classifyRegistryError(err, "pull", imageName, auth.Secrets)
		}

		imageResult, err := dc.client.ImageInspect(ctx, imageName)
		if err != nil {
			return nil, &DockerUpdateError{
				Stage:         "inspect",
				StatusCode:    http.StatusInternalServerError,
				PublicMessage: "Failed to inspect pulled image",
				Err:           fmt.Errorf("failed to inspect image: %w", err),
			}
		}
		targetImageID = imageResult.ID
		resolvedDigest = extractDigestForImage(imageResult.RepoDigests, imageName)
	}

	imageChanged := previousImageID != targetImageID
	if !opts.Recreate && !imageChanged {
		reconcileUnraidUpdateStatus(imageName, resolvedDigest)
		return &dto.ContainerUpdateResult{
			ContainerID:    shortID(containerInfo.ID),
			ContainerName:  containerName,
			Image:          imageName,
			CurrentImageID: previousImageID,
			TargetImageID:  targetImageID,
			ResolvedDigest: resolvedDigest,
			ExpectedDigest: expectedDigest,
			Platform:       platformStr,
			Pulled:         true,
			ImageChanged:   &imageChanged,
			Updated:        false,
			Recreated:      false,
			Decision:       "up_to_date",
			Reason:         "image digest unchanged and recreate=false",
			Message:        "Container is already up to date",
			Timestamp:      time.Now(),
		}, nil
	}

	replacementID, message, err := dc.recreateDockerContainerWithOptions(ctx, containerInfo, createPlatform, verifyImageID)
	if err != nil {
		return nil, &DockerUpdateError{
			Stage:         "recreate",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: err.Error(),
			Err:           err,
		}
	}

	reconcileUnraidUpdateStatus(imageName, resolvedDigest)

	decision := "updated"
	reason := "pulled new image and recreated container"
	if !imageChanged {
		decision = "recreated"
		reason = "image unchanged and recreate=true"
	}

	logger.Info("Successfully updated container %s", containerName)
	return &dto.ContainerUpdateResult{
		ContainerID:    shortID(replacementID),
		ContainerName:  containerName,
		Image:          imageName,
		PreviousDigest: previousImageID,
		NewDigest:      targetImageID,
		CurrentImageID: previousImageID,
		TargetImageID:  targetImageID,
		ResolvedDigest: resolvedDigest,
		ExpectedDigest: expectedDigest,
		Platform:       platformStr,
		Pulled:         true,
		ImageChanged:   &imageChanged,
		Updated:        imageChanged,
		Recreated:      true,
		Decision:       decision,
		Reason:         reason,
		Message:        message,
		Timestamp:      time.Now(),
	}, nil
}

func (dc *DockerController) dryRunContainerUpdate(
	ctx context.Context,
	containerID, containerName, imageName, previousImageID string,
	localImage client.ImageInspectResult,
	hasLocalImage bool,
	localDigest string,
	targetPlatform ocispec.Platform,
	platformStr string,
	opts DockerUpdateOptions,
	expectedDigest string,
) (*dto.ContainerUpdateResult, error) {
	result := &dto.ContainerUpdateResult{
		ContainerID:    shortID(containerID),
		ContainerName:  containerName,
		Image:          imageName,
		CurrentImageID: previousImageID,
		TargetImageID:  previousImageID,
		ResolvedDigest: localDigest,
		ExpectedDigest: expectedDigest,
		Platform:       platformStr,
		Pulled:         false,
		DryRun:         true,
		Timestamp:      time.Now(),
	}

	if !opts.Pull {
		if !opts.Recreate {
			unchanged := false
			result.ImageChanged = &unchanged
			if expectedDigest != "" && (!hasLocalImage || !repoDigestsContainDigest(localImage.RepoDigests, expectedDigest)) {
				result.Decision = "would_abort"
				result.Reason = fmt.Sprintf("local image does not match expected digest %s and pull=false", expectedDigest)
				result.Message = "Dry run: update would abort due to expected_digest mismatch"
				return result, nil
			}
			result.Decision = "would_skip"
			result.Reason = "pull=false and recreate=false"
			result.Message = "Dry run: no pull or recreate would occur"
			return result, nil
		}

		targetImage, err := dc.client.ImageInspect(ctx, imageName)
		if err != nil {
			result.TargetImageID = ""
			result.ResolvedDigest = ""
			result.ImageChanged = nil
			result.Decision = "would_abort"
			result.Reason = fmt.Sprintf("local target image %q could not be inspected: %v", imageName, err)
			result.Message = "Dry run: update would abort because local target image is unavailable"
			return result, nil
		}
		targetImageID := targetImage.ID
		targetDigest := extractDigestForImage(targetImage.RepoDigests, imageName)
		if targetDigest == "" && targetImageID == previousImageID {
			targetDigest = localDigest
		}
		imageChanged := previousImageID != targetImageID
		result.TargetImageID = targetImageID
		result.ResolvedDigest = targetDigest
		result.ImageChanged = &imageChanged
		if expectedDigest != "" && !repoDigestsContainDigest(targetImage.RepoDigests, expectedDigest) {
			result.Decision = "would_abort"
			result.Reason = fmt.Sprintf("local image does not match expected digest %s and pull=false", expectedDigest)
			result.Message = "Dry run: update would abort due to expected_digest mismatch"
			return result, nil
		}
		result.Decision = "would_recreate"
		if imageChanged {
			result.Reason = "pull=false and recreate=true (local tag points to different image ID)"
		} else {
			result.Reason = "pull=false and recreate=true"
		}
		result.Message = "Dry run: container would be recreated from existing local image"
		return result, nil
	}

	auth := resolveRegistryAuthForImage(imageName)
	distResult, err := dc.client.DistributionInspect(ctx, imageName, client.DistributionInspectOptions{
		EncodedRegistryAuth: auth.Encoded,
	})
	if err != nil {
		if expectedDigest != "" {
			return nil, classifyRegistryError(err, "preflight", imageName, auth.Secrets)
		}
		result.ImageChanged = nil
		if opts.Recreate {
			result.Decision = "would_recreate"
			result.Reason = "recreate=true (registry manifest check unavailable)"
			result.Message = "Dry run: container would be recreated (registry digest could not be checked)"
		} else {
			result.Decision = "unknown"
			result.Reason = "unable to inspect registry manifest before pull"
			result.Message = "Dry run: image change unknown because registry manifest check failed"
		}
		return result, nil
	}

	resolvedDigest := strings.ToLower(distResult.Descriptor.Digest.String())
	result.ResolvedDigest = resolvedDigest
	manifestDiffers := false
	if localDigest != "" && resolvedDigest != "" {
		if strings.EqualFold(localDigest, resolvedDigest) {
			unchanged := false
			result.ImageChanged = &unchanged
		} else {
			// Manifest digest differs (e.g., another platform in a multi-platform
			// index changed), but the selected platform's image ID cannot be known
			// without pulling, so keep ImageChanged nil.
			manifestDiffers = true
		}
	}

	if expectedDigest != "" && resolvedDigest != expectedDigest {
		result.Decision = "would_abort"
		result.Reason = fmt.Sprintf("registry digest %s does not match expected_digest %s", resolvedDigest, expectedDigest)
		result.Message = "Dry run: update would abort due to expected_digest mismatch"
		return result, nil
	}
	if len(distResult.Platforms) > 0 && !platformSupported(distResult.Platforms, targetPlatform) {
		result.Decision = "would_abort"
		result.Reason = fmt.Sprintf("target platform %s not supported by manifest", platformStr)
		result.Message = "Dry run: update would abort due to unsupported platform"
		return result, nil
	}

	switch {
	case opts.Recreate:
		result.Decision = "would_recreate"
		result.Reason = "recreate=true"
		result.Message = "Dry run: container would be recreated"
	case manifestDiffers:
		result.Decision = "would_pull"
		result.Reason = "registry manifest digest differs from local digest; pull required to confirm whether image ID changed"
		result.Message = "Dry run: newer registry manifest digest detected; pull required to determine if container will be recreated"
	case result.ImageChanged != nil && !*result.ImageChanged:
		result.Decision = "would_skip"
		result.Reason = "image digest unchanged and recreate=false"
		result.Message = "Dry run: container is already up to date"
	default:
		result.Decision = "unknown"
		result.Reason = "local image has no repo digest to compare before pull"
		result.Message = "Dry run: pull required to determine whether image changed"
	}
	return result, nil
}

func normalizeExpectedDigest(raw string) (string, error) {
	d := strings.TrimSpace(raw)
	if d == "" {
		return "", nil
	}
	if !sha256DigestPattern.MatchString(d) {
		return "", &DockerUpdateError{
			Stage:         "validate",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: "Invalid expected_digest: must be sha256:<64 hex characters>",
			Err:           fmt.Errorf("invalid expected_digest %q", d),
		}
	}
	return strings.ToLower(d), nil
}

func repoWithoutTagOrDigest(imageRef string) string {
	ref := strings.TrimSpace(imageRef)
	if at := strings.IndexByte(ref, '@'); at != -1 {
		ref = ref[:at]
	}
	lastSlash := strings.LastIndexByte(ref, '/')
	lastColon := strings.LastIndexByte(ref, ':')
	if lastColon > lastSlash {
		ref = ref[:lastColon]
	}
	return ref
}

func extractDigestForImage(repoDigests []string, imageRef string) string {
	targetRepo := normalizeRepoWithoutTag(imageRef)
	for _, rd := range repoDigests {
		repo, digest, ok := strings.Cut(rd, "@")
		if !ok || digest == "" {
			continue
		}
		if targetRepo == "" || normalizeRepoWithoutTag(repo) == targetRepo {
			return strings.ToLower(digest)
		}
	}
	for _, rd := range repoDigests {
		if _, digest, ok := strings.Cut(rd, "@"); ok && digest != "" {
			return strings.ToLower(digest)
		}
	}
	return ""
}

func normalizeRepoWithoutTag(imageRef string) string {
	repo := repoWithoutTagOrDigest(imageRef)
	if repo == "" {
		return ""
	}
	firstSlash := strings.IndexByte(repo, '/')
	if firstSlash == -1 {
		return "index.docker.io/library/" + repo
	}
	first := repo[:firstSlash]
	if first != "localhost" && !strings.ContainsAny(first, ".:") {
		return "index.docker.io/" + repo
	}
	return normalizeRegistryAuthority(first) + repo[firstSlash:]
}

func repoDigestsContainDigest(repoDigests []string, digest string) bool {
	for _, rd := range repoDigests {
		if _, d, ok := strings.Cut(rd, "@"); ok && strings.EqualFold(d, digest) {
			return true
		}
	}
	return false
}

func resolveTargetPlatform(img client.ImageInspectResult, ok bool) ocispec.Platform {
	if ok && img.Os != "" && img.Architecture != "" {
		return ocispec.Platform{
			OS:           img.Os,
			Architecture: img.Architecture,
			Variant:      img.Variant,
		}
	}
	return ocispec.Platform{
		OS:           runtime.GOOS,
		Architecture: runtime.GOARCH,
	}
}

func formatPlatform(p ocispec.Platform) string {
	if p.Variant != "" {
		return p.OS + "/" + p.Architecture + "/" + p.Variant
	}
	return p.OS + "/" + p.Architecture
}

func platformSupported(platforms []ocispec.Platform, target ocispec.Platform) bool {
	for _, p := range platforms {
		if !strings.EqualFold(p.OS, target.OS) || !strings.EqualFold(p.Architecture, target.Architecture) {
			continue
		}
		if target.Variant != "" && p.Variant != "" && !strings.EqualFold(p.Variant, target.Variant) {
			continue
		}
		return true
	}
	return false
}

func imageMatchesPlatform(img client.ImageInspectResult, target ocispec.Platform) bool {
	if !strings.EqualFold(img.Os, target.OS) || !strings.EqualFold(img.Architecture, target.Architecture) {
		return false
	}
	if target.Variant != "" && img.Variant != "" && !strings.EqualFold(img.Variant, target.Variant) {
		return false
	}
	return true
}

// UpdateAllContainers updates all containers that have updates available.
func (dc *DockerController) UpdateAllContainers() (*dto.ContainerBulkUpdateResult, error) {
	logger.Info("Updating all containers")

	// First check for updates
	updatesResult, err := dc.CheckAllContainerUpdates(context.Background())
	if err != nil {
		return nil, fmt.Errorf("failed to check for updates: %w", err)
	}

	result := &dto.ContainerBulkUpdateResult{
		Results:   make([]dto.ContainerUpdateResult, 0),
		Timestamp: time.Now(),
	}

	for _, container := range updatesResult.Containers {
		if !container.UpdateAvailable {
			result.Skipped++
			continue
		}

		updateResult, err := dc.UpdateContainer(container.ContainerID, false)
		if err != nil {
			logger.Error("Docker: Failed to update container %s: %v", container.ContainerName, err)
			result.Results = append(result.Results, dto.ContainerUpdateResult{
				ContainerID:   container.ContainerID,
				ContainerName: container.ContainerName,
				Image:         container.Image,
				Updated:       false,
				Recreated:     false,
				Message:       fmt.Sprintf("Failed to update: %v", err),
				Timestamp:     time.Now(),
			})
			result.Failed++
			continue
		}

		result.Results = append(result.Results, *updateResult)
		if updateResult.Updated {
			result.Succeeded++
		} else {
			result.Skipped++
		}
	}

	logger.Info("Bulk update complete: %d succeeded, %d failed, %d skipped", result.Succeeded, result.Failed, result.Skipped)
	return result, nil
}

// shortID returns the first 12 characters of a Docker ID.
func shortID(id string) string {
	// Strip sha256: prefix if present
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// ListNetworks returns all Docker networks with their IPAM and connected-container metadata.
// NetworkList is called first for the full list; NetworkInspect is called per network to
// retrieve the connected-container map, which is not included in the list response.
func (dc *DockerController) ListNetworks(parentCtx context.Context) ([]dto.DockerNetworkInfo, error) {
	logger.Debug("Listing Docker networks")

	if err := dc.initClient(); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(parentCtx, 30*time.Second)
	defer cancel()

	listResult, err := dc.client.NetworkList(ctx, client.NetworkListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list docker networks: %w", err)
	}

	now := time.Now()
	result := make([]dto.DockerNetworkInfo, 0, len(listResult.Items))
	for _, s := range listResult.Items {
		info := dto.DockerNetworkInfo{
			ID:             s.ID,
			Name:           s.Name,
			Driver:         s.Driver,
			Scope:          s.Scope,
			Internal:       s.Internal,
			Attachable:     s.Attachable,
			Labels:         s.Labels,
			ContainerNames: []string{},
			Timestamp:      now,
		}

		if !s.Created.IsZero() {
			info.Created = s.Created.UTC().Format(time.RFC3339)
		}

		// Extract first subnet and gateway from IPAM config (may be empty for host/none networks).
		for _, cfg := range s.IPAM.Config {
			if info.Subnet == "" && cfg.Subnet.IsValid() {
				info.Subnet = cfg.Subnet.String()
			}
			if info.Gateway == "" && cfg.Gateway.IsValid() {
				info.Gateway = cfg.Gateway.String()
			}
			if info.Subnet != "" && info.Gateway != "" {
				break
			}
		}

		// Retrieve connected-container names via NetworkInspect (not included in list response).
		inspectResult, inspectErr := dc.client.NetworkInspect(ctx, s.ID, client.NetworkInspectOptions{})
		if errdefs.IsNotFound(inspectErr) {
			continue // The network disappeared after NetworkList.
		}
		if inspectErr != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			logger.Debug("Docker: cannot inspect membership for network %q (%s): %v", s.Name, shortID(s.ID), inspectErr)
			info.MembershipUnavailable = true
		} else {
			for _, ep := range inspectResult.Network.Containers {
				if ep.Name != "" {
					info.ContainerNames = append(info.ContainerNames, ep.Name)
				}
			}
			slices.Sort(info.ContainerNames)
			info.ContainerNames = slices.Compact(info.ContainerNames)
		}

		result = append(result, info)
	}

	logger.Info("Listed %d Docker networks", len(result))
	return result, nil
}

// detectPortConflicts groups container names by (host port, protocol) and
// returns entries where more than one container binds the same host port.
// Input is keyed "<hostPort>/<proto>" → container names.
// Output is sorted by HostPort then Protocol.
func detectPortConflicts(bindings map[string][]string) []dto.PortConflict {
	var conflicts []dto.PortConflict
	for key, names := range bindings {
		if len(names) < 2 {
			continue
		}
		// Parse "<port>/<proto>"
		slash := strings.LastIndex(key, "/")
		if slash < 0 {
			continue
		}
		portStr := key[:slash]
		proto := key[slash+1:]
		portNum, err := strconv.Atoi(portStr)
		if err != nil {
			continue
		}
		sort.Strings(names)
		conflicts = append(conflicts, dto.PortConflict{
			HostPort:   portNum,
			Protocol:   proto,
			Containers: names,
		})
	}
	sort.Slice(conflicts, func(i, j int) bool {
		if conflicts[i].HostPort != conflicts[j].HostPort {
			return conflicts[i].HostPort < conflicts[j].HostPort
		}
		return conflicts[i].Protocol < conflicts[j].Protocol
	})
	return conflicts
}

const portConflictWarnInterval = 10 * time.Minute

type portConflictWarnState struct {
	errMsg string
	lastAt time.Time
}

var (
	portConflictWarnMu     sync.Mutex
	portConflictWarnStates = make(map[string]portConflictWarnState)
)

func shouldWarnPortConflictInspect(id, errMsg string, now time.Time) bool {
	portConflictWarnMu.Lock()
	defer portConflictWarnMu.Unlock()
	if prev, ok := portConflictWarnStates[id]; ok && prev.errMsg == errMsg && now.Sub(prev.lastAt) < portConflictWarnInterval {
		return false
	}
	portConflictWarnStates[id] = portConflictWarnState{errMsg: errMsg, lastAt: now}
	return true
}

func clearPortConflictInspectWarn(id string) {
	portConflictWarnMu.Lock()
	delete(portConflictWarnStates, id)
	portConflictWarnMu.Unlock()
}

func prunePortConflictInspectWarns(seen map[string]struct{}, now time.Time) {
	portConflictWarnMu.Lock()
	for id, st := range portConflictWarnStates {
		if _, ok := seen[id]; !ok || now.Sub(st.lastAt) >= portConflictWarnInterval {
			delete(portConflictWarnStates, id)
		}
	}
	portConflictWarnMu.Unlock()
}

// PortConflicts returns any host port bound by more than one running container.
// It lists all containers, inspects each one's HostConfig.PortBindings to build
// a map of "<hostPort>/<proto>" → container names, and then calls detectPortConflicts.
//
// The moby port field shape used here:
//
//	HostConfig.PortBindings  — network.PortMap = map[network.Port][]network.PortBinding
//	  containerPort.Port()   — host port number as a string (e.g. "8080")
//	  containerPort.Proto()  — protocol as IPProtocol (e.g. "tcp")
//	  binding.HostPort       — the actual host-side port string
func (dc *DockerController) PortConflicts() ([]dto.PortConflict, error) {
	if err := dc.initClient(); err != nil {
		return nil, fmt.Errorf("docker unavailable: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	listResult, err := dc.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("failed to list containers: %w", err)
	}

	// bindings maps "<hostPort>/<proto>" → []containerNames
	bindings := make(map[string][]string)
	seen := make(map[string]struct{}, len(listResult.Items))

	for _, c := range listResult.Items {
		seen[c.ID] = struct{}{}
		name := shortID(c.ID)
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}

		inspectResult, err := dc.client.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if err != nil {
			if shouldWarnPortConflictInspect(c.ID, err.Error(), time.Now()) {
				logger.Warning("DockerPortConflicts: inspect failed for %s (suppressing identical warnings for %s): %v",
					name, portConflictWarnInterval, err)
			}
			continue
		}
		clearPortConflictInspectWarn(c.ID)

		// Only running containers actually hold host ports; skip stopped ones.
		if inspectResult.Container.State == nil || !inspectResult.Container.State.Running {
			continue
		}

		if inspectResult.Container.HostConfig == nil {
			continue
		}

		for containerPort, portBindings := range inspectResult.Container.HostConfig.PortBindings {
			for _, binding := range portBindings {
				if binding.HostPort == "" {
					continue
				}
				// Key is "<hostPort>/<proto>"
				key := binding.HostPort + "/" + string(containerPort.Proto())
				bindings[key] = append(bindings[key], name)
			}
		}
	}

	prunePortConflictInspectWarns(seen, time.Now())
	return detectPortConflicts(bindings), nil
}

// shortDigest returns a truncated digest for logging.
func shortDigest(digest string) string {
	digest = strings.TrimPrefix(digest, "sha256:")
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

// formatBytes converts bytes to a human-readable string.
func formatBytes(bytes int64) string {
	const (
		kb = 1024
		mb = kb * 1024
		gb = mb * 1024
	)

	switch {
	case bytes >= gb:
		return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(gb))
	case bytes >= mb:
		return fmt.Sprintf("%.1f MiB", float64(bytes)/float64(mb))
	case bytes >= kb:
		return fmt.Sprintf("%.1f KiB", float64(bytes)/float64(kb))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}
