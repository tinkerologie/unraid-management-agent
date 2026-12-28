package collectors

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// ErrInvalidBootConfigValue indicates that a value supplied for a boot config
// file contains disallowed characters or exceeds bounds.
var ErrInvalidBootConfigValue = errors.New("invalid boot config value")

const (
	// maxBootConfigFileSize bounds reads of Unraid boot config files so a
	// corrupted or unexpected file cannot exhaust memory.
	maxBootConfigFileSize = 4 * 1024 * 1024
	// maxBootConfigValueLength bounds individual INI values written to boot
	// config files.
	maxBootConfigValueLength = 4096
	// defaultBootConfigFileMode is used when creating a new boot config file.
	defaultBootConfigFileMode os.FileMode = 0o600
)

// bootConfigUpdate describes a single key/value update to apply to a boot
// config file. When fallbackKey is non-empty and key does not exist in the
// file while fallbackKey does, fallbackKey is updated in place instead of
// appending key.
type bootConfigUpdate struct {
	key         string
	value       string
	fallbackKey string
}

// bootConfigPatchOptions controls how patchBootConfigFile handles missing files.
type bootConfigPatchOptions struct {
	// allowCreate allows creating the target boot config file when it does not
	// exist yet, provided its parent directory already exists.
	allowCreate bool
}

type pathLockEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	bootConfigLocksMu sync.Mutex
	bootConfigLocks   = make(map[string]*pathLockEntry)
)

// bootConfigLockKey normalizes a boot config path into a lock key.
// Unraid's /boot flash device is typically FAT32 (case-insensitive), so
// case-equivalent paths such as shares/Media.cfg and shares/media.cfg alias
// the same file and must share one lock.
func bootConfigLockKey(path string) string {
	key := filepath.Clean(path)
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	return strings.ToLower(key)
}

// lockBootConfigPath acquires a per-path mutex and returns an unlock function.
// Reference counting removes idle entries so temporary test paths do not leak.
func lockBootConfigPath(path string) func() {
	key := bootConfigLockKey(path)

	bootConfigLocksMu.Lock()
	entry, ok := bootConfigLocks[key]
	if !ok {
		entry = &pathLockEntry{}
		bootConfigLocks[key] = entry
	}
	entry.refs++
	bootConfigLocksMu.Unlock()

	entry.mu.Lock()

	return func() {
		entry.mu.Unlock()
		bootConfigLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(bootConfigLocks, key)
		}
		bootConfigLocksMu.Unlock()
	}
}

// validateBootConfigValue rejects invalid UTF-8 and characters that could
// corrupt a double-quoted Unraid INI boot config file or inject unintended
// directives.
func validateBootConfigValue(field, value string) error {
	if len(value) > maxBootConfigValueLength {
		return fmt.Errorf("%w: %s exceeds maximum length of %d bytes", ErrInvalidBootConfigValue, field, maxBootConfigValueLength)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%w: %s contains invalid UTF-8", ErrInvalidBootConfigValue, field)
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return fmt.Errorf("%w: %s contains disallowed control character", ErrInvalidBootConfigValue, field)
		}
		if r == '"' || r == '\\' {
			return fmt.Errorf("%w: %s contains disallowed character %q", ErrInvalidBootConfigValue, field, r)
		}
	}
	return nil
}

// patchBootConfigFile validates all updates before touching disk, serializes
// read-modify-write per path, takes a best-effort .bak copy without removing or
// renaming the live file, and atomically replaces the target file.
func (c *ConfigCollector) patchBootConfigFile(path string, updates []bootConfigUpdate, opts bootConfigPatchOptions) error {
	for _, u := range updates {
		if err := validateBootConfigValue(u.key, u.value); err != nil {
			return err
		}
	}

	unlock := lockBootConfigPath(path)
	defer unlock()

	info, err := os.Lstat(path)
	var (
		existed   bool
		origBytes []byte
		mode      = defaultBootConfigFileMode
	)

	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to patch symlink boot config file: %s", path)
		}
		if info.IsDir() {
			return fmt.Errorf("boot config path is a directory: %s", path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to patch non-regular boot config file: %s", path)
		}
		if len(updates) == 0 {
			return nil
		}
		origBytes, err = readBootConfigFileBounded(path, maxBootConfigFileSize)
		if err != nil {
			return fmt.Errorf("failed to read boot config file: %w", err)
		}
		if perm := info.Mode().Perm(); perm != 0 {
			mode = perm
		}
		existed = true
	case os.IsNotExist(err):
		if !opts.allowCreate {
			return fmt.Errorf("boot config file not found: %w", err)
		}
		parentDir := filepath.Dir(path)
		dirInfo, dirErr := os.Stat(parentDir)
		if dirErr != nil {
			return fmt.Errorf("boot config directory not found: %w", dirErr)
		}
		if !dirInfo.IsDir() {
			return fmt.Errorf("boot config parent path is not a directory: %s", parentDir)
		}
		if len(updates) == 0 {
			return nil
		}
	default:
		return fmt.Errorf("failed to stat boot config file: %w", err)
	}

	patchedBytes := patchBootConfigContent(origBytes, updates)

	if existed {
		c.writeBootConfigBackupBestEffort(path+".bak", origBytes, mode)
	}

	if err := c.writeBootConfigFileAtomic(path, patchedBytes, mode); err != nil {
		return fmt.Errorf("failed to write boot config file: %w", err)
	}

	return nil
}

func readBootConfigFileBounded(path string, maxSize int64) ([]byte, error) {
	// #nosec G304 -- path is resolved via bootConfigPath under the configured boot config directory
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			logger.Debug("Config: Error closing boot config file %s: %v", path, closeErr)
		}
	}()

	stat, statErr := f.Stat()
	if statErr != nil {
		return nil, statErr
	}
	if !stat.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to read non-regular boot config file: %s", path)
	}
	if stat.Size() > maxSize {
		return nil, fmt.Errorf("boot config file exceeds maximum size of %d bytes", maxSize)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxSize {
		return nil, fmt.Errorf("boot config file exceeds maximum size of %d bytes", maxSize)
	}
	return data, nil
}

func (c *ConfigCollector) writeBootConfigBackupBestEffort(backupPath string, origBytes []byte, mode os.FileMode) {
	if info, err := os.Lstat(backupPath); err == nil {
		if !info.Mode().IsRegular() {
			logger.Warning("Config: Skipping backup for %s because backup path is not a regular file", backupPath)
			return
		}
	} else if !os.IsNotExist(err) {
		logger.Warning("Config: Unable to inspect backup path %s: %v", backupPath, err)
		return
	}

	if err := c.writeBootConfigFileAtomic(backupPath, origBytes, mode); err != nil {
		logger.Warning("Config: Failed to write backup %s: %v", backupPath, err)
	}
}

func (c *ConfigCollector) writeBootConfigFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	// Use a short prefix independent of filepath.Base(path) so valid long
	// share names (up to 250 chars / 254-byte .cfg filenames) never exceed the
	// 255-byte filesystem filename limit during CreateTemp.
	tmp, err := os.CreateTemp(dir, ".bootcfg.tmp-*")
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

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}

	chmod := c.chmodFn
	if chmod == nil {
		chmod = (*os.File).Chmod
	}
	if err := chmod(tmp, mode); err != nil {
		// Unraid's /boot flash drive is typically FAT32 (vfat), where chmod may
		// return EPERM/ENOTSUP; tolerate permission-change errors safely.
		logger.Debug("Config: Unable to set file mode %o on %s (tolerable on FAT32): %v", mode, tmpPath, err)
	}

	syncFile := c.syncFileFn
	if syncFile == nil {
		syncFile = (*os.File).Sync
	}
	if err := syncFile(tmp); err != nil {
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

	syncDir := c.syncDirFn
	if syncDir == nil {
		syncDir = syncParentDir
	}
	if err := syncDir(dir); err != nil {
		// Some filesystems do not support fsync on directory descriptors; tolerate
		// unsupported-fs errors after the atomic rename has already succeeded.
		logger.Debug("Config: Unable to sync directory %s (tolerable on unsupported filesystems): %v", dir, err)
	}
	return nil
}

func syncParentDir(dir string) error {
	// #nosec G304 -- dir is filepath.Dir of a validated boot config path
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

type bootConfigLine struct {
	raw string
	eol string
}

func splitBootConfigLines(data []byte) []bootConfigLine {
	if len(data) == 0 {
		return nil
	}
	var lines []bootConfigLine
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			if i > start && data[i-1] == '\r' {
				lines = append(lines, bootConfigLine{
					raw: string(data[start : i-1]),
					eol: "\r\n",
				})
			} else {
				lines = append(lines, bootConfigLine{
					raw: string(data[start:i]),
					eol: "\n",
				})
			}
			start = i + 1
		}
	}
	if start < len(data) {
		lines = append(lines, bootConfigLine{
			raw: string(data[start:]),
			eol: "",
		})
	}
	return lines
}

func parseBootConfigLineKey(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
		return "", false
	}
	idx := strings.IndexByte(trimmed, '=')
	if idx <= 0 {
		return "", false
	}
	key := strings.TrimSpace(trimmed[:idx])
	if key == "" {
		return "", false
	}
	return key, true
}

// patchBootConfigContent updates patched keys in place (dropping subsequent
// duplicate occurrences of patched keys only), preserves comments, blank lines,
// unknown keys, untouched duplicates, key order, and existing line endings, and
// appends newly added keys at the end.
func patchBootConfigContent(orig []byte, updates []bootConfigUpdate) []byte {
	defaultEOL := "\n"
	if bytes.Contains(orig, []byte("\r\n")) {
		defaultEOL = "\r\n"
	}

	lines := splitBootConfigLines(orig)
	presentKeys := make(map[string]bool, len(lines))
	for _, line := range lines {
		if key, ok := parseBootConfigLineKey(line.raw); ok {
			presentKeys[key] = true
		}
	}

	updateValues := make(map[string]string, len(updates))
	orderedKeys := make([]string, 0, len(updates))
	for _, u := range updates {
		targetKey := u.key
		if u.fallbackKey != "" && !presentKeys[u.key] && presentKeys[u.fallbackKey] {
			targetKey = u.fallbackKey
		}
		if _, exists := updateValues[targetKey]; !exists {
			orderedKeys = append(orderedKeys, targetKey)
		}
		updateValues[targetKey] = u.value
	}

	var out bytes.Buffer
	out.Grow(len(orig) + len(updates)*32)

	written := make(map[string]bool, len(updateValues))
	for _, line := range lines {
		if key, ok := parseBootConfigLineKey(line.raw); ok {
			if val, patched := updateValues[key]; patched {
				if written[key] {
					continue
				}
				out.WriteString(key)
				out.WriteString(`="`)
				out.WriteString(val)
				out.WriteByte('"')
				out.WriteString(line.eol)
				written[key] = true
				continue
			}
		}
		out.WriteString(line.raw)
		out.WriteString(line.eol)
	}

	for _, key := range orderedKeys {
		if written[key] {
			continue
		}
		if out.Len() > 0 {
			b := out.Bytes()
			if b[len(b)-1] != '\n' {
				out.WriteString(defaultEOL)
			}
		}
		out.WriteString(key)
		out.WriteString(`="`)
		out.WriteString(updateValues[key])
		out.WriteByte('"')
		out.WriteString(defaultEOL)
		written[key] = true
	}

	return out.Bytes()
}
