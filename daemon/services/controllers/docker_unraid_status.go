package controllers

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// unraidUpdateStatusPath is Unraid Docker Manager's on-disk update status map.
// Overridable in tests.
var unraidUpdateStatusPath = "/var/lib/docker/unraid-update-status.json"

var unraidUpdateStatusMu sync.Mutex

// reconcileUnraidUpdateStatus updates the matching existing entry in Unraid's
// unraid-update-status.json on a best-effort basis after a container pull/recreate,
// mirroring DockerClient::setUpdateStatus semantics (local = remote = digest,
// status = "true"). Missing files or non-matching entries are ignored cleanly.
func reconcileUnraidUpdateStatus(imageRef, digest string) {
	if strings.TrimSpace(imageRef) == "" || strings.TrimSpace(digest) == "" {
		return
	}

	unraidUpdateStatusMu.Lock()
	defer unraidUpdateStatusMu.Unlock()

	raw, err := os.ReadFile(unraidUpdateStatusPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logger.Warning("Docker: failed to read %s: %v", unraidUpdateStatusPath, err)
		}
		return
	}

	var entries map[string]map[string]any
	if err := json.Unmarshal(raw, &entries); err != nil {
		logger.Warning("Docker: failed to parse %s: %v", unraidUpdateStatusPath, err)
		return
	}
	if len(entries) == 0 {
		return
	}

	matchedKeys := findMatchingUnraidStatusKeys(entries, imageRef)
	if len(matchedKeys) == 0 {
		return
	}

	changed := false
	for _, key := range matchedKeys {
		entry := entries[key]
		if entry == nil {
			continue
		}
		if entry["local"] == digest && entry["remote"] == digest && entry["status"] == "true" {
			continue
		}
		entry["local"] = digest
		entry["remote"] = digest
		entry["status"] = "true"
		entries[key] = entry
		changed = true
	}
	if !changed {
		return
	}

	encoded, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		logger.Warning("Docker: failed to encode %s: %v", unraidUpdateStatusPath, err)
		return
	}
	encoded = append(encoded, '\n')

	mode := os.FileMode(0o644)
	if info, err := os.Stat(unraidUpdateStatusPath); err == nil {
		mode = info.Mode().Perm()
	}
	if err := writeStatusFileAtomic(unraidUpdateStatusPath, encoded, mode); err != nil {
		logger.Warning("Docker: failed to update %s: %v", unraidUpdateStatusPath, err)
	}
}

func findMatchingUnraidStatusKeys(entries map[string]map[string]any, imageRef string) []string {
	if _, ok := entries[imageRef]; ok {
		return []string{imageRef}
	}
	targetNorm := normalizeDockerImageRef(imageRef)
	var matches []string
	for key := range entries {
		if normalizeDockerImageRef(key) == targetNorm {
			matches = append(matches, key)
		}
	}
	return matches
}

func normalizeDockerImageRef(imageRef string) string {
	ref := strings.TrimSpace(imageRef)
	digest := ""
	if at := strings.IndexByte(ref, '@'); at != -1 {
		digest = "@" + strings.ToLower(ref[at+1:])
		ref = ref[:at]
	}
	firstSlash := strings.IndexByte(ref, '/')
	registry := ""
	rest := ref
	if firstSlash != -1 {
		first := ref[:firstSlash]
		if first == "localhost" || strings.ContainsAny(first, ".:") {
			registry = normalizeRegistryAuthority(first)
			rest = ref[firstSlash+1:]
		}
	}
	if registry == "" {
		registry = "index.docker.io"
	}
	if registry == "index.docker.io" && !strings.ContainsRune(rest, '/') {
		rest = "library/" + rest
	}
	if digest != "" {
		return registry + "/" + rest + digest
	}
	lastSlash := strings.LastIndexByte(rest, '/')
	lastColon := strings.LastIndexByte(rest, ':')
	if lastColon <= lastSlash {
		rest += ":latest"
	}
	return registry + "/" + rest
}

func writeStatusFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
