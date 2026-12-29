package lib

import (
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// ReadBoundedRegularFile atomically opens a regular file without following a
// final-component symlink or blocking on FIFOs/devices, verifies via fstat that
// the opened descriptor is a regular file, and reads at most maxBytes.
//
// It intentionally does not pre-reject based on stat.Size() > maxBytes because
// Linux sysfs and procfs regular files often report st_size == PAGE_SIZE (4 KiB
// or larger on 16/64 KiB page kernels) even when the actual content is only a
// few bytes.
func ReadBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("invalid maximum file size %d for %s", maxBytes, path)
	}

	// #nosec G304 -- path is built from configured sysfs/emhttp/boot roots by trusted internal callers.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			logger.Debug("Error closing file %s: %v", path, closeErr)
		}
	}()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to read non-regular file: %s", path)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds maximum size of %d bytes: %s", maxBytes, path)
	}
	return data, nil
}
