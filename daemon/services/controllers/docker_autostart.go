package controllers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

// maxAutostartBatchEntries bounds the number of entries accepted in a single
// batch autostart configuration request.
const maxAutostartBatchEntries = 1000

// dockerAutostartFile is the path to the Unraid autostart list. It is a package-level
// variable so tests can point it at a temp file without touching the real path.
//
// VERIFIED 2026-06-07 on Unraid 7.x (192.168.20.21):
//   - /var/lib/docker/unraid-autostart contains one entry per line in startup order:
//     "<name>" or "<name> <waitSeconds>". Empty lines are ignored by Unraid.
//   - /boot/config/plugins/dockerMan/userprefs.cfg holds WebGUI display ordering
//     and is NOT the runtime autostart gate; do not write to it.
var dockerAutostartFile = constants.DockerAutostartFile

// SetDockerAutostartFile overrides the controller's autostart file path for
// tests and returns a restore callback.
func SetDockerAutostartFile(path string) func() {
	unlock := collectors.LockAutostartFile()
	prev := dockerAutostartFile
	dockerAutostartFile = path
	unlock()
	return func() {
		unlockRestore := collectors.LockAutostartFile()
		dockerAutostartFile = prev
		unlockRestore()
	}
}

func getControllersAutostartFileLocked() string {
	return dockerAutostartFile
}

// ValidateAutostartWaitSeconds validates an optional autostart wait delay (0..3600).
func ValidateAutostartWaitSeconds(wait *int) error {
	if wait == nil {
		return nil
	}
	if *wait < dto.MinAutostartWaitSeconds || *wait > dto.MaxAutostartWaitSeconds {
		return &DockerUpdateError{
			Stage:         "validate",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: fmt.Sprintf("wait_seconds must be between %d and %d, got %d", dto.MinAutostartWaitSeconds, dto.MaxAutostartWaitSeconds, *wait),
			Err:           fmt.Errorf("wait_seconds %d out of range [%d, %d]", *wait, dto.MinAutostartWaitSeconds, dto.MaxAutostartWaitSeconds),
		}
	}
	return nil
}

// SetAutostartWithWait enables or disables autostart for a single container,
// optionally configuring its post-start wait delay in seconds (0..3600).
// When enabled is true and waitSeconds is nil, any existing wait delay is
// preserved; passing waitSeconds = 0 explicitly clears the wait delay.
func (dc *DockerController) SetAutostartWithWait(ctx context.Context, containerID string, enabled bool, waitSeconds *int) error {
	logger.Info("Docker: SetAutostart(%s, enabled=%v, wait_set=%v)", containerID, enabled, waitSeconds != nil)

	if err := lib.ValidateContainerRef(containerID); err != nil {
		return &DockerUpdateError{
			Stage:         "validate",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: err.Error(),
			Err:           err,
		}
	}
	if err := ValidateAutostartWaitSeconds(waitSeconds); err != nil {
		return err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	_, name, err := dc.resolveContainerIdentity(inspectCtx, containerID)
	if err != nil {
		return err
	}

	unlock := collectors.LockAutostartFile()
	path := getControllersAutostartFileLocked()
	unlock()

	return modifyAutostartFileWithWait(path, name, enabled, waitSeconds)
}

// SetAutostartOrder atomically validates all entries, resolves every container
// reference via Docker Engine, and rewrites Unraid's autostart file in the exact
// requested order (removing the file cleanly if zero entries have auto_start=true).
// An omitted wait_seconds preserves the container's existing wait delay. Entries
// for containers the request does not list are dropped and reported in Removed.
func (dc *DockerController) SetAutostartOrder(ctx context.Context, entries []dto.DockerAutostartEntry) (*dto.DockerAutostartOrderResult, error) {
	if entries == nil {
		return nil, &DockerUpdateError{
			Stage:         "validate",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: "containers list is required",
			Err:           errors.New("containers list is required"),
		}
	}
	if len(entries) > maxAutostartBatchEntries {
		return nil, &DockerUpdateError{
			Stage:         "validate",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: fmt.Sprintf("too many container entries: %d exceeds maximum %d", len(entries), maxAutostartBatchEntries),
			Err:           fmt.Errorf("too many container entries: %d", len(entries)),
		}
	}

	// Phase 1: Validate every entry up front before talking to Docker or touching disk.
	seenRaw := make(map[string]struct{}, len(entries))
	for i, entry := range entries {
		if err := lib.ValidateContainerRef(entry.ID); err != nil {
			return nil, &DockerUpdateError{
				Stage:         "validate",
				StatusCode:    http.StatusBadRequest,
				PublicMessage: fmt.Sprintf("containers[%d].id: %s", i, err.Error()),
				Err:           fmt.Errorf("containers[%d].id: %w", i, err),
			}
		}
		if _, dup := seenRaw[entry.ID]; dup {
			return nil, &DockerUpdateError{
				Stage:         "validate",
				StatusCode:    http.StatusBadRequest,
				PublicMessage: fmt.Sprintf("duplicate container reference %q at index %d", entry.ID, i),
				Err:           fmt.Errorf("duplicate container reference %q at index %d", entry.ID, i),
			}
		}
		seenRaw[entry.ID] = struct{}{}

		if err := ValidateAutostartWaitSeconds(entry.WaitSeconds); err != nil {
			var updErr *DockerUpdateError
			if errors.As(err, &updErr) {
				return nil, &DockerUpdateError{
					Stage:         "validate",
					StatusCode:    http.StatusBadRequest,
					PublicMessage: fmt.Sprintf("containers[%d].%s", i, updErr.PublicMessage),
					Err:           fmt.Errorf("containers[%d]: %w", i, err),
				}
			}
			return nil, err
		}
	}

	// Phase 2: Resolve all refs to canonical container IDs and names via Docker Engine.
	type resolvedAutostart struct {
		fullID      string
		name        string
		autoStart   bool
		waitSeconds *int
	}
	resolved := make([]resolvedAutostart, 0, len(entries))
	if len(entries) > 0 {
		inspectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		seenNames := make(map[string]struct{}, len(entries))
		seenIDs := make(map[string]struct{}, len(entries))

		for i, entry := range entries {
			fullID, name, err := dc.resolveContainerIdentity(inspectCtx, entry.ID)
			if err != nil {
				return nil, err
			}
			if _, dupName := seenNames[name]; dupName {
				return nil, &DockerUpdateError{
					Stage:         "validate",
					StatusCode:    http.StatusBadRequest,
					PublicMessage: fmt.Sprintf("duplicate container %q referenced at index %d", name, i),
					Err:           fmt.Errorf("duplicate container %q at index %d", name, i),
				}
			}
			if fullID != "" {
				if _, dupID := seenIDs[fullID]; dupID {
					return nil, &DockerUpdateError{
						Stage:         "validate",
						StatusCode:    http.StatusBadRequest,
						PublicMessage: fmt.Sprintf("duplicate container %q referenced at index %d", name, i),
						Err:           fmt.Errorf("duplicate container ID %q at index %d", fullID, i),
					}
				}
				seenIDs[fullID] = struct{}{}
			}
			seenNames[name] = struct{}{}

			resolved = append(resolved, resolvedAutostart{
				fullID:      fullID,
				name:        name,
				autoStart:   entry.AutoStart,
				waitSeconds: entry.WaitSeconds,
			})
		}
	}

	// Phase 3: Build final ordered lines and write atomically under exclusive lock.
	unlock := collectors.LockAutostartFile()
	defer unlock()
	path := getControllersAutostartFileLocked()
	existing, err := collectors.ReadAutostartEntriesLocked(path)
	if err != nil {
		return nil, &DockerUpdateError{
			Stage:         "read",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: "Failed to read Docker autostart file",
			Err:           err,
		}
	}
	existingWaits := make(map[string]int, len(existing))
	for _, entry := range existing {
		existingWaits[entry.Name] = entry.WaitSeconds
	}

	lines := make([]autostartLine, 0, len(resolved))
	applied := make([]dto.DockerAutostartAppliedEntry, 0, len(resolved))
	order := 0
	for _, r := range resolved {
		wait := existingWaits[r.name]
		delete(existingWaits, r.name)
		if r.autoStart {
			if r.waitSeconds != nil {
				wait = *r.waitSeconds
			}
			order++
			lines = append(lines, autostartLine{
				name:        r.name,
				waitSeconds: wait,
			})
			applied = append(applied, dto.DockerAutostartAppliedEntry{
				ContainerID:    shortID(r.fullID),
				ContainerName:  r.name,
				AutoStart:      true,
				AutoStartOrder: order,
				AutoStartWait:  wait,
			})
		} else {
			applied = append(applied, dto.DockerAutostartAppliedEntry{
				ContainerID:   shortID(r.fullID),
				ContainerName: r.name,
				AutoStart:     false,
			})
		}
	}

	// Only entries the request did not list remain in existingWaits.
	var removed []string
	for _, entry := range existing {
		if _, unlisted := existingWaits[entry.Name]; unlisted {
			removed = append(removed, entry.Name)
		}
	}

	fileRemoved, err := writeAutostartFileLocked(path, lines)
	if err != nil {
		return nil, &DockerUpdateError{
			Stage:         "write",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: "Failed to write Docker autostart file",
			Err:           err,
		}
	}

	msg := fmt.Sprintf("Updated Docker autostart order for %d enabled container(s)", order)
	if fileRemoved {
		msg = "Cleared Docker autostart configuration (0 enabled containers)"
	}
	logger.Info("Docker: %s", msg)

	return &dto.DockerAutostartOrderResult{
		Containers:   applied,
		Removed:      removed,
		EnabledCount: order,
		FileRemoved:  fileRemoved,
		Message:      msg,
		Timestamp:    time.Now(),
	}, nil
}

// resolveContainerIdentity inspects ref via Docker Engine and returns its canonical
// full ID and plain container name (without leading '/').
func (dc *DockerController) resolveContainerIdentity(ctx context.Context, ref string) (string, string, error) {
	if err := dc.initClient(); err != nil {
		return "", "", &DockerUpdateError{
			Stage:         "init",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: "Docker client unavailable",
			Err:           err,
		}
	}

	info, err := dc.client.ContainerInspect(ctx, ref, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return "", "", &DockerUpdateError{
				Stage:         "inspect",
				StatusCode:    http.StatusNotFound,
				PublicMessage: fmt.Sprintf("Container %q not found", ref),
				Err:           fmt.Errorf("container %q not found: %w", ref, err),
			}
		}
		return "", "", &DockerUpdateError{
			Stage:         "inspect",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: "Failed to inspect container",
			Err:           fmt.Errorf("ContainerInspect(%q) failed: %w", ref, err),
		}
	}

	name := strings.TrimPrefix(info.Container.Name, "/")
	if name == "" || strings.ContainsAny(name, " \t\r\n\x00") {
		return "", "", &DockerUpdateError{
			Stage:         "inspect",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: "Container returned an invalid name from Docker",
			Err:           fmt.Errorf("invalid resolved container name %q for ref %q", name, ref),
		}
	}
	return info.Container.ID, name, nil
}

type autostartLine struct {
	name        string
	waitSeconds int
}

// modifyAutostartFileWithWait reads the autostart file under exclusive lock,
// matches both "<name>" and "<name> <waitSeconds>" lines cleanly, preserves an
// existing wait delay when enabled=true and waitSeconds==nil, updates/clears the
// wait delay when waitSeconds is provided, and writes the result atomically.
func modifyAutostartFileWithWait(path, containerName string, enabled bool, waitSeconds *int) error {
	if err := ValidateAutostartWaitSeconds(waitSeconds); err != nil {
		return err
	}
	if containerName == "" || strings.ContainsAny(containerName, " \t\r\n\x00") {
		return &DockerUpdateError{
			Stage:         "validate",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: "Invalid container name",
			Err:           fmt.Errorf("invalid container name %q", containerName),
		}
	}

	unlock := collectors.LockAutostartFile()
	defer unlock()

	existing, err := collectors.ReadAutostartEntriesLocked(path)
	if err != nil {
		return &DockerUpdateError{
			Stage:         "read",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: "Failed to read Docker autostart file",
			Err:           err,
		}
	}

	lines := make([]autostartLine, 0, len(existing)+1)
	found := false
	for _, entry := range existing {
		if entry.Name == containerName {
			found = true
			if enabled {
				wait := entry.WaitSeconds
				if waitSeconds != nil {
					wait = *waitSeconds
				}
				lines = append(lines, autostartLine{
					name:        entry.Name,
					waitSeconds: wait,
				})
			}
			continue
		}
		lines = append(lines, autostartLine{
			name:        entry.Name,
			waitSeconds: entry.WaitSeconds,
		})
	}

	if enabled && !found {
		wait := 0
		if waitSeconds != nil {
			wait = *waitSeconds
		}
		lines = append(lines, autostartLine{
			name:        containerName,
			waitSeconds: wait,
		})
	}

	if !enabled && !found {
		logger.Info("Docker: autostart: %s was not in the list (no change)", containerName)
		return nil
	}

	if _, err := writeAutostartFileLocked(path, lines); err != nil {
		return &DockerUpdateError{
			Stage:         "write",
			StatusCode:    http.StatusInternalServerError,
			PublicMessage: "Failed to write Docker autostart file",
			Err:           err,
		}
	}

	action := "added to"
	if !enabled {
		action = "removed from"
	} else if found {
		action = "updated in"
	}
	logger.Info("Docker: %s autostart list (%s)", containerName, action)
	return nil
}

// writeAutostartFileLocked writes lines atomically (CreateTemp + Chmod + Write +
// Sync + Close + Rename) rejecting symlinks and non-regular files via os.Lstat,
// and masking preserved permissions with (perm & 0o644) | 0o600 (defaulting to
// 0644). When lines is empty, it removes a regular autostart file cleanly
// (ignoring ErrNotExist).
func writeAutostartFileLocked(path string, lines []autostartLine) (bool, error) {
	perm := os.FileMode(0o644)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return false, fmt.Errorf("refusing to modify non-regular autostart file %s (mode %s)", path, info.Mode())
		}
		perm = (info.Mode().Perm() & 0o644) | 0o600
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("failed to inspect autostart file %s: %w", path, err)
	}

	if len(lines) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("failed to remove empty autostart file %s: %w", path, err)
		}
		return true, nil
	}

	var sb strings.Builder
	for _, line := range lines {
		if line.waitSeconds > 0 {
			fmt.Fprintf(&sb, "%s %d\n", line.name, line.waitSeconds)
		} else {
			sb.WriteString(line.name)
			sb.WriteByte('\n')
		}
	}

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".autostart-tmp-*")
	if err != nil {
		return false, fmt.Errorf("failed to create temp file for autostart write: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return false, fmt.Errorf("failed to set permissions on autostart temp file: %w", err)
	}
	if _, err := tmp.WriteString(sb.String()); err != nil {
		cleanup()
		return false, fmt.Errorf("failed to write autostart temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return false, fmt.Errorf("failed to sync autostart temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return false, fmt.Errorf("failed to close autostart temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return false, fmt.Errorf("failed to rename autostart temp file to %s: %w", path, err)
	}

	return false, nil
}
