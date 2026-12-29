package controllers

import (
	"math"
	"os"
	"path/filepath"
	"strings"
)

// isLocalDockerDaemon reports whether daemonHost addresses a local Unix Docker
// socket (or the empty default local socket). Remote transports (tcp://,
// http://, https://, ssh://, etc.) return false so host filesystem reads are skipped.
func isLocalDockerDaemon(daemonHost string) bool {
	trimmed := strings.TrimSpace(daemonHost)
	return trimmed == "" || strings.HasPrefix(strings.ToLower(trimmed), "unix://")
}

// containerLogSizeBytes sums the primary Docker container log file at logPath
// and any rotated regular-file siblings named "<base>.*" in the same directory.
// It returns a pointer to 0 for an existing empty log file, and nil if logPath
// is empty, relative, missing, not a regular file (e.g., symlink), or unreadable.
func containerLogSizeBytes(logPath string) *int64 {
	if logPath == "" || strings.ContainsRune(logPath, 0) || !filepath.IsAbs(logPath) {
		return nil
	}

	cleanPath := filepath.Clean(logPath)
	dir := filepath.Dir(cleanPath)
	base := filepath.Base(cleanPath)
	if dir == "" || base == "" || base == "." || base == string(filepath.Separator) {
		return nil
	}

	primaryInfo, err := os.Lstat(cleanPath)
	if err != nil || !primaryInfo.Mode().IsRegular() {
		return nil
	}

	total := max(primaryInfo.Size(), 0)
	prefix := base + "."

	entries, err := os.ReadDir(dir)
	if err != nil {
		return &total
	}

	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !entry.Type().IsRegular() {
			continue
		}
		candidate := filepath.Join(dir, name)
		if filepath.Dir(candidate) != dir {
			continue
		}
		sibInfo, err := os.Lstat(candidate)
		if err != nil || !sibInfo.Mode().IsRegular() {
			continue
		}
		size := sibInfo.Size()
		if size <= 0 {
			continue
		}
		if size > math.MaxInt64-total {
			total = math.MaxInt64
			break
		}
		total += size
	}

	return &total
}
