package lib

import (
	"path/filepath"
	"strings"
	"sync"
)

type configPathLockEntry struct {
	mu   sync.Mutex
	refs int
}

var (
	configFileLocksMu sync.Mutex
	configFileLocks   = make(map[string]*configPathLockEntry)
)

// ConfigFileLockKey normalizes a config file path into a canonical lock key.
// Unraid's /boot flash device is typically FAT32 (case-insensitive), so
// case-equivalent paths such as shares/Media.cfg and shares/media.cfg alias
// the same file and must share one lock.
func ConfigFileLockKey(path string) string {
	key := filepath.Clean(path)
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	return strings.ToLower(key)
}

// LockConfigFilePath acquires a per-path mutex and returns an unlock function.
// Reference counting removes idle entries so temporary test paths do not leak.
func LockConfigFilePath(path string) func() {
	key := ConfigFileLockKey(path)

	configFileLocksMu.Lock()
	entry, ok := configFileLocks[key]
	if !ok {
		entry = &configPathLockEntry{}
		configFileLocks[key] = entry
	}
	entry.refs++
	configFileLocksMu.Unlock()

	entry.mu.Lock()

	return func() {
		entry.mu.Unlock()
		configFileLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(configFileLocks, key)
		}
		configFileLocksMu.Unlock()
	}
}
