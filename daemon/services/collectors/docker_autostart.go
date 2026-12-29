package collectors

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// MaxAutostartFileBytes caps the maximum size of Unraid's autostart file read
// into memory to prevent unbounded allocations on corrupt or unexpected files.
const MaxAutostartFileBytes = 1 << 20 // 1 MiB

// AutostartEntry represents one parsed container entry from Unraid's
// /var/lib/docker/unraid-autostart file.
type AutostartEntry struct {
	Name        string
	Order       int // 1-based startup order
	WaitSeconds int // 0 means no explicit post-start wait delay
}

var (
	dockerAutostartMu   sync.RWMutex
	dockerAutostartPath = constants.DockerAutostartFile
)

// LockAutostartFile acquires the exclusive write lock protecting reads and
// writes of Unraid's autostart file, returning an unlock callback.
func LockAutostartFile() func() {
	dockerAutostartMu.Lock()
	return dockerAutostartMu.Unlock
}

// SetDockerAutostartFile overrides the autostart file path read by the Docker
// collector and inspect fallback, returning a restore callback. Intended for tests.
func SetDockerAutostartFile(path string) func() {
	dockerAutostartMu.Lock()
	prev := dockerAutostartPath
	dockerAutostartPath = path
	dockerAutostartMu.Unlock()
	return func() {
		dockerAutostartMu.Lock()
		dockerAutostartPath = prev
		dockerAutostartMu.Unlock()
	}
}

func getDockerAutostartFile() string {
	dockerAutostartMu.RLock()
	path := dockerAutostartPath
	dockerAutostartMu.RUnlock()
	return path
}

// ReadAutostartEntries reads and parses Unraid's autostart file at path while
// holding the shared read lock. A missing file returns an empty slice and nil error.
func ReadAutostartEntries(path string) ([]AutostartEntry, error) {
	dockerAutostartMu.RLock()
	defer dockerAutostartMu.RUnlock()
	return ReadAutostartEntriesLocked(path)
}

// ReadAutostartEntriesLocked reads and parses Unraid's autostart file at path.
// Callers must hold either the read lock or the exclusive write lock from LockAutostartFile.
func ReadAutostartEntriesLocked(path string) ([]AutostartEntry, error) {
	// #nosec G304 -- path is the controlled Unraid autostart path or a test fixture.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to open autostart file %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("failed to stat autostart file %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to read non-regular autostart file %s (mode %s)", path, info.Mode())
	}

	entries, err := ParseAutostartEntries(f)
	if err != nil {
		return nil, fmt.Errorf("failed to parse autostart file %s: %w", path, err)
	}
	return entries, nil
}

// ParseAutostartEntries parses Unraid autostart lines ("<name>" or "<name> <waitSeconds>")
// from r with a strict MaxAutostartFileBytes read cap.
// Blank lines are ignored, duplicate container names keep their first occurrence,
// and Order is assigned densely starting at 1.
func ParseAutostartEntries(r io.Reader) ([]AutostartEntry, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxAutostartFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read autostart content: %w", err)
	}
	if len(data) > MaxAutostartFileBytes {
		return nil, fmt.Errorf("autostart file exceeds maximum size of %d bytes", MaxAutostartFileBytes)
	}

	lines := strings.Split(string(data), "\n")
	entries := make([]AutostartEntry, 0, len(lines))
	seen := make(map[string]struct{}, len(lines))
	order := 0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		name := fields[0]
		if _, exists := seen[name]; exists {
			continue
		}
		seen[name] = struct{}{}

		waitSeconds := 0
		if len(fields) >= 2 {
			if parsed, parseErr := strconv.Atoi(fields[1]); parseErr == nil && parsed > 0 {
				waitSeconds = parsed
			}
		}

		order++
		entries = append(entries, AutostartEntry{
			Name:        name,
			Order:       order,
			WaitSeconds: waitSeconds,
		})
	}

	return entries, nil
}

// ApplyDockerAutostartInfo populates AutoStart, AutoStartOrder, and AutoStartWait
// on info from Unraid's autostart file. Used by the live-inspect fallback path.
func ApplyDockerAutostartInfo(info *dto.ContainerInfo) {
	if info == nil || info.Name == "" {
		return
	}
	path := getDockerAutostartFile()
	entries, err := ReadAutostartEntries(path)
	if err != nil {
		logger.Warning("Docker: failed to read autostart file %s: %v", path, err)
		return
	}
	for _, entry := range entries {
		if entry.Name == info.Name {
			info.AutoStart = true
			info.AutoStartOrder = entry.Order
			info.AutoStartWait = entry.WaitSeconds
			return
		}
	}
	info.AutoStart = false
	info.AutoStartOrder = 0
	info.AutoStartWait = 0
}

// applyAutostartMetadata enriches all collected containers (running and stopped)
// with Unraid autostart order and wait metadata from a single bounded file read.
func (c *DockerCollector) applyAutostartMetadata(containers []*dto.ContainerInfo) {
	if len(containers) == 0 {
		return
	}
	path := getDockerAutostartFile()
	entries, err := ReadAutostartEntries(path)
	if err != nil {
		logger.Warning("Docker: failed to read autostart file %s: %v", path, err)
		return
	}
	if len(entries) == 0 {
		return
	}
	byName := make(map[string]AutostartEntry, len(entries))
	for _, entry := range entries {
		byName[entry.Name] = entry
	}
	for _, cont := range containers {
		if entry, ok := byName[cont.Name]; ok {
			cont.AutoStart = true
			cont.AutoStartOrder = entry.Order
			cont.AutoStartWait = entry.WaitSeconds
		}
	}
}
