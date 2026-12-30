package controllers

import (
	"archive/zip"
	"bufio"
	"compress/flate"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	// MinFlashBackupCompressionLevel is the lowest valid ZIP compression level (store only).
	MinFlashBackupCompressionLevel = lib.MinFlashBackupCompressionLevel
	// MaxFlashBackupCompressionLevel is the highest valid ZIP compression level.
	MaxFlashBackupCompressionLevel = lib.MaxFlashBackupCompressionLevel
	// DefaultFlashBackupCompressionLevel is the default ZIP deflate compression level.
	DefaultFlashBackupCompressionLevel = 6

	flashBackupCopyBufSize   = 32 * 1024
	maxBackupPublishAttempts = 100
	defaultServerName        = "tower"
	defaultUnraidVersion     = "unknown"
)

// ErrInsufficientStorage indicates the backup destination does not have enough
// available space to safely store the flash backup archive (HTTP 507).
var ErrInsufficientStorage = errors.New("insufficient storage")

// flashBackupExcludedTopLevel lists top-level /boot entries excluded from flash
// backups to match Unraid's native flash_backup script (stored lowercase for
// case-insensitive matching on FAT32 boot devices).
var flashBackupExcludedTopLevel = map[string]struct{}{
	"prev":                      {},
	"previous":                  {},
	"system volume information": {},
	".trash-0":                  {},
	".trashes":                  {},
	".spotlight-v100":           {},
	".fseventsd":                {},
	".temporaryitems":           {},
}

var flashBackupBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, flashBackupCopyBufSize)
		return &buf
	},
}

// FlashBackupOptions configures a FlashBackupController.
// Zero-value fields default to production Unraid paths and behavior.
type FlashBackupOptions struct {
	BootDir           string
	MountRoot         string
	VarIniPath        string
	IdentCfgPath      string
	UnraidVersionPath string
	StatfsFn          func(path string, stat *syscall.Statfs_t) error
	Now               func() time.Time
	SystemInfoFn      func() *dto.SystemInfo
	HostnameFn        func() (string, error)
}

// FlashBackupController creates pure-Go ZIP backups of the Unraid /boot flash
// drive for either direct HTTP streaming or atomic local save under /mnt/.
// A single-flight atomic lock prevents concurrent flash backup operations.
type FlashBackupController struct {
	bootDir           string
	mountRoot         string
	varIniPath        string
	identCfgPath      string
	unraidVersionPath string
	statfsFn          func(path string, stat *syscall.Statfs_t) error
	privatePermsFn    func(f *os.File, destDir string) error
	now               func() time.Time

	systemInfoMu sync.RWMutex
	systemInfoFn func() *dto.SystemInfo
	hostnameFn   func() (string, error)

	inFlight atomic.Bool
}

// NewFlashBackupController constructs a FlashBackupController with production
// Unraid defaults for any unset option fields.
func NewFlashBackupController(opts FlashBackupOptions) *FlashBackupController {
	bootDir := opts.BootDir
	if bootDir == "" {
		bootDir = constants.BootDir
	}
	mountRoot := opts.MountRoot
	if mountRoot == "" {
		mountRoot = constants.MntDir
	}
	varIniPath := opts.VarIniPath
	if varIniPath == "" {
		varIniPath = constants.VarIni
	}
	identCfgPath := opts.IdentCfgPath
	if identCfgPath == "" {
		identCfgPath = constants.IdentCfg
	}
	unraidVersionPath := opts.UnraidVersionPath
	if unraidVersionPath == "" {
		unraidVersionPath = constants.UnraidVersionFile
	}
	statfsFn := opts.StatfsFn
	if statfsFn == nil {
		statfsFn = syscall.Statfs
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	hostnameFn := opts.HostnameFn
	if hostnameFn == nil {
		hostnameFn = os.Hostname
	}

	return &FlashBackupController{
		bootDir:           bootDir,
		mountRoot:         mountRoot,
		varIniPath:        varIniPath,
		identCfgPath:      identCfgPath,
		unraidVersionPath: unraidVersionPath,
		statfsFn:          statfsFn,
		privatePermsFn:    enforcePrivateBackupPerms,
		now:               nowFn,
		systemInfoFn:      opts.SystemInfoFn,
		hostnameFn:        hostnameFn,
	}
}

// SetSystemInfoFnIfNil installs a SystemInfo lookup callback if none was
// provided when the controller was constructed.
func (c *FlashBackupController) SetSystemInfoFnIfNil(fn func() *dto.SystemInfo) {
	if fn == nil {
		return
	}
	c.systemInfoMu.Lock()
	if c.systemInfoFn == nil {
		c.systemInfoFn = fn
	}
	c.systemInfoMu.Unlock()
}

// ValidateCompressionLevel validates that level is within [0, 9].
func ValidateCompressionLevel(level int) error {
	if err := lib.ValidateFlashBackupCompressionLevel(level); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	return nil
}

// StreamBackup acquires the single-flight backup lock, validates compression
// level and /boot readability, invokes onReady(filename) before writing any
// ZIP bytes, and streams a pure-Go archive/zip backup of /boot to w.
func (c *FlashBackupController) StreamBackup(
	ctx context.Context,
	w io.Writer,
	level int,
	onReady func(filename string) error,
) error {
	if err := ValidateCompressionLevel(level); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.inFlight.CompareAndSwap(false, true) {
		return fmt.Errorf("%w: a flash backup is already in progress", ErrConflict)
	}
	defer c.inFlight.Store(false)

	root, err := c.openAndPreflightBoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if err := ctx.Err(); err != nil {
		return err
	}

	filename := c.buildBackupFilename(c.now().UTC())
	if onReady != nil {
		if err := onReady(filename); err != nil {
			return err
		}
	}

	return c.writeZipFromRoot(ctx, root, w, level)
}

// SaveBackup acquires the single-flight backup lock, validates destination_dir
// and compression_level, verifies /boot readability and destination free space
// (>= 1.5x included /boot bytes), atomically writes a 0600 ZIP archive into
// destination_dir, and returns archive metadata including SHA-256 digest.
func (c *FlashBackupController) SaveBackup(
	ctx context.Context,
	req *dto.FlashBackupRequest,
) (*dto.FlashBackupResponse, error) {
	return c.SaveBackupWithReady(ctx, req, nil)
}

// SaveBackupWithReady performs SaveBackup and invokes onReady once all
// validation, /boot preflight, and free-space checks succeed (just before
// streaming bytes to disk), enabling HTTP handlers to extend write deadlines
// only after preflight succeeds.
func (c *FlashBackupController) SaveBackupWithReady(
	ctx context.Context,
	req *dto.FlashBackupRequest,
	onReady func() error,
) (*dto.FlashBackupResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: request payload is required", ErrInvalidRequest)
	}

	level := DefaultFlashBackupCompressionLevel
	if req.CompressionLevel != nil {
		if err := ValidateCompressionLevel(*req.CompressionLevel); err != nil {
			return nil, err
		}
		level = *req.CompressionLevel
	}

	destRoot, resolvedDest, err := c.openValidatedDestinationDir(req.DestinationDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = destRoot.Close() }()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !c.inFlight.CompareAndSwap(false, true) {
		return nil, fmt.Errorf("%w: a flash backup is already in progress", ErrConflict)
	}
	defer c.inFlight.Store(false)

	root, err := c.openAndPreflightBoot()
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	includedBytes, err := c.measureIncludedBootBytes(ctx, root)
	if err != nil {
		return nil, err
	}

	if err := c.checkDestinationFreeSpace(resolvedDest, includedBytes); err != nil {
		return nil, err
	}

	if onReady != nil {
		if err := onReady(); err != nil {
			return nil, err
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	wallStart := time.Now()
	nowTS := c.now().UTC()
	filename := c.buildBackupFilename(nowTS)

	tmp, tmpName, err := createTempBackupFile(destRoot)
	if err != nil {
		return nil, fmt.Errorf("create temporary backup file in %q: %w", resolvedDest, err)
	}
	tmpClosed := false
	cleanup := true
	defer func() {
		if !tmpClosed {
			_ = tmp.Close()
		}
		if cleanup {
			_ = destRoot.Remove(tmpName)
		}
	}()

	if err := c.privatePermsFn(tmp, resolvedDest); err != nil {
		return nil, err
	}

	hasher := sha256.New()
	counter := &countingWriter{}
	mw := io.MultiWriter(tmp, hasher, counter)

	if err := c.writeZipFromRoot(ctx, root, mw, level); err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := tmp.Sync(); err != nil {
		return nil, fmt.Errorf("sync temporary backup file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		tmpClosed = true
		return nil, fmt.Errorf("close temporary backup file: %w", err)
	}
	tmpClosed = true

	committedFilename, err := publishBackupArchive(destRoot, tmpName, filename)
	if err != nil {
		return nil, err
	}
	cleanup = false

	finalPath := filepath.Join(resolvedDest, committedFilename)

	if err := syncBackupRoot(destRoot); err != nil {
		logger.Debug("FlashBackup: unable to sync destination directory %s: %v", resolvedDest, err)
	}

	return &dto.FlashBackupResponse{
		Filename:   committedFilename,
		Path:       finalPath,
		SizeBytes:  counter.n,
		SHA256:     hex.EncodeToString(hasher.Sum(nil)),
		DurationMS: time.Since(wallStart).Milliseconds(),
		Timestamp:  c.now().UTC(),
	}, nil
}

func (c *FlashBackupController) openValidatedDestinationDir(rawDest string) (*os.Root, string, error) {
	if err := lib.ValidateFlashBackupDestinationPath(rawDest, c.mountRoot); err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}

	resolvedMountRoot, err := filepath.EvalSymlinks(c.mountRoot)
	if err != nil {
		return nil, "", fmt.Errorf("%w: mount root %q is not accessible", ErrInvalidRequest, c.mountRoot)
	}
	resolvedMountRoot = filepath.Clean(resolvedMountRoot)

	resolvedDest, err := filepath.EvalSymlinks(rawDest)
	if err != nil {
		return nil, "", fmt.Errorf("%w: destination_dir does not exist or cannot be resolved", ErrInvalidRequest)
	}
	resolvedDest = filepath.Clean(resolvedDest)

	mountPrefix := resolvedMountRoot
	if !strings.HasSuffix(mountPrefix, string(filepath.Separator)) {
		mountPrefix += string(filepath.Separator)
	}
	if !strings.HasPrefix(resolvedDest, mountPrefix) || !isStrictSubpath(resolvedMountRoot, resolvedDest) {
		return nil, "", fmt.Errorf("%w: destination_dir must resolve strictly inside %s/", ErrInvalidRequest, c.mountRoot)
	}

	if resolvedBoot, err := filepath.EvalSymlinks(c.bootDir); err == nil {
		resolvedBoot = filepath.Clean(resolvedBoot)
		if resolvedDest == resolvedBoot || isStrictSubpath(resolvedBoot, resolvedDest) {
			return nil, "", fmt.Errorf("%w: destination_dir must not be inside %s", ErrInvalidRequest, c.bootDir)
		}
	}

	relDest, err := filepath.Rel(resolvedMountRoot, resolvedDest)
	if err != nil || relDest == "." || relDest == ".." || strings.HasPrefix(relDest, ".."+string(filepath.Separator)) {
		return nil, "", fmt.Errorf("%w: destination_dir must resolve strictly inside %s/", ErrInvalidRequest, c.mountRoot)
	}

	mountRoot, err := os.OpenRoot(resolvedMountRoot)
	if err != nil {
		return nil, "", fmt.Errorf("%w: mount root %q is not accessible", ErrInvalidRequest, c.mountRoot)
	}
	defer func() { _ = mountRoot.Close() }()

	destRoot, err := mountRoot.OpenRoot(relDest)
	if err != nil {
		return nil, "", fmt.Errorf("%w: destination_dir must be an existing directory", ErrInvalidRequest)
	}

	info, err := destRoot.Stat(".")
	if err != nil || !info.IsDir() {
		_ = destRoot.Close()
		return nil, "", fmt.Errorf("%w: destination_dir must be an existing directory", ErrInvalidRequest)
	}

	return destRoot, resolvedDest, nil
}

func createTempBackupFile(destRoot *os.Root) (*os.File, string, error) {
	var randBytes [8]byte
	for range 16 {
		if _, err := rand.Read(randBytes[:]); err != nil {
			return nil, "", fmt.Errorf("generate temporary backup filename: %w", err)
		}
		tmpName := ".flash-backup-" + hex.EncodeToString(randBytes[:]) + ".tmp"
		f, err := destRoot.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return f, tmpName, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", errors.New("could not allocate unique temporary backup filename")
}

func isStrictSubpath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func walkIncludedBootFiles(ctx context.Context, root *os.Root, visit func(relSlash string) error) error {
	return fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				logger.Warning("FlashBackup: skipping vanished boot entry %q: %v", rel, err)
				return nil
			}
			return fmt.Errorf("walk boot entry %q: %w", rel, err)
		}
		if rel == "." {
			return nil
		}

		// Normalize to forward slashes (fs.WalkDir already uses forward slashes).
		relSlash := path.Clean(rel)
		if isExcludedBootTopLevel(relSlash, d.IsDir()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}

		// Skip symlinks (even symlinks to directories), directories, and
		// non-regular special files (FIFOs, sockets, device nodes).
		entryType := d.Type()
		if entryType&fs.ModeSymlink != 0 || d.IsDir() || !entryType.IsRegular() {
			return nil
		}

		return visit(relSlash)
	})
}

func (c *FlashBackupController) measureIncludedBootBytes(ctx context.Context, root *os.Root) (uint64, error) {
	var total uint64
	err := walkIncludedBootFiles(ctx, root, func(relSlash string) error {
		linfo, err := root.Lstat(relSlash)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("lstat %q: %w", relSlash, err)
		}
		if !linfo.Mode().IsRegular() || linfo.Size() <= 0 {
			return nil
		}
		//nolint:gosec // G115: linfo.Size() > 0 checked above
		size := uint64(linfo.Size())
		if total > math.MaxUint64-size {
			total = math.MaxUint64
			return nil
		}
		total += size
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

// isVolatileFilesystem reports whether a statfs magic number belongs to a
// filesystem that Unraid keeps in RAM: tmpfs, ramfs (both used for the root
// filesystem) or an overlay on top of them.
func isVolatileFilesystem(magic uint32) bool {
	switch magic {
	case 0x01021994, 0x858458f6, 0x794c7630:
		return true
	}
	return false
}

func (c *FlashBackupController) checkDestinationFreeSpace(resolvedDest string, includedBytes uint64) error {
	var requiredBytes uint64
	if includedBytes > math.MaxUint64/2 {
		return fmt.Errorf("%w: included boot size (%d bytes) exceeds free-space calculation limits", ErrInsufficientStorage, includedBytes)
	}
	// Exact integer ceil(1.5 * includedBytes).
	requiredBytes = includedBytes + (includedBytes+1)/2

	var st syscall.Statfs_t
	if err := c.statfsFn(resolvedDest, &st); err != nil {
		return fmt.Errorf("check destination free space: %w", err)
	}
	//nolint:gosec,unconvert // G115: filesystem magic numbers are 32-bit; st.Type is uint32 on macOS and int64 on Linux
	if isVolatileFilesystem(uint32(st.Type)) {
		return fmt.Errorf("%w: destination_dir %q is not on a persistent filesystem (it is held in RAM and lost at reboot); check that the disk or share is mounted", ErrInvalidRequest, resolvedDest)
	}
	if st.Bsize <= 0 {
		return fmt.Errorf("invalid filesystem block size %d for %q", st.Bsize, resolvedDest)
	}

	//nolint:gosec // G115: st.Bsize > 0 checked above
	bsize := uint64(st.Bsize)
	var availBytes uint64
	if st.Bavail > 0 && bsize > math.MaxUint64/st.Bavail {
		availBytes = math.MaxUint64
	} else {
		availBytes = bsize * st.Bavail
	}

	if availBytes < requiredBytes {
		return fmt.Errorf(
			"%w: destination has %d bytes available, need at least %d bytes (1.5x %d included boot bytes)",
			ErrInsufficientStorage, availBytes, requiredBytes, includedBytes,
		)
	}
	return nil
}

type backupPermFile interface {
	Chmod(os.FileMode) error
	Stat() (os.FileInfo, error)
}

func enforcePrivateBackupPerms(f *os.File, destDir string) error {
	return enforcePrivateBackupPermsFile(f, destDir)
}

func enforcePrivateBackupPermsFile(f backupPermFile, destDir string) error {
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("%w: destination %q cannot enforce private 0600 permissions: %w", ErrInvalidRequest, destDir, err)
	}
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat temporary backup file: %w", err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%w: destination %q does not enforce private 0600 permissions (got %04o)", ErrInvalidRequest, destDir, perm)
	}
	return nil
}

type backupPublishRoot interface {
	Link(oldname, newname string) error
	Remove(name string) error
	Lstat(name string) (os.FileInfo, error)
	Rename(oldname, newname string) error
}

func backupCandidateFilename(desiredFilename string, attempt int) string {
	if attempt == 0 {
		return desiredFilename
	}
	return strings.TrimSuffix(desiredFilename, ".zip") + fmt.Sprintf("-%d.zip", attempt+1)
}

func isHardlinkUnsupportedErr(err error) bool {
	return errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.ENOSYS) ||
		errors.Is(err, syscall.EPERM) ||
		errors.Is(err, syscall.EXDEV)
}

func publishBackupArchive(destRoot *os.Root, tmpName, desiredFilename string) (string, error) {
	return publishBackupArchiveRoot(destRoot, tmpName, desiredFilename)
}

func publishBackupArchiveRoot(destRoot backupPublishRoot, tmpName, desiredFilename string) (string, error) {
	for attempt := range maxBackupPublishAttempts {
		candidate := backupCandidateFilename(desiredFilename, attempt)
		err := destRoot.Link(tmpName, candidate)
		if err == nil {
			_ = destRoot.Remove(tmpName)
			return candidate, nil
		}
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if isHardlinkUnsupportedErr(err) {
			_, statErr := destRoot.Lstat(candidate)
			if statErr == nil {
				continue
			}
			if errors.Is(statErr, os.ErrNotExist) {
				if renameErr := destRoot.Rename(tmpName, candidate); renameErr != nil {
					return "", fmt.Errorf("commit flash backup archive %q: %w", candidate, renameErr)
				}
				return candidate, nil
			}
			return "", fmt.Errorf("stat candidate flash backup archive %q: %w", candidate, statErr)
		}
		return "", fmt.Errorf("commit flash backup archive %q: %w", candidate, err)
	}
	return "", fmt.Errorf("%w: backup filename %q already exists", ErrConflict, desiredFilename)
}

func syncBackupRoot(destRoot *os.Root) error {
	d, err := destRoot.Open(".")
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

type countingWriter struct {
	n int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	cw.n += int64(len(p))
	return len(p), nil
}

// openAndPreflightBoot verifies that bootDir exists, is a directory, and is
// readable, returning an open os.Root confined to bootDir.
func (c *FlashBackupController) openAndPreflightBoot() (*os.Root, error) {
	info, err := os.Stat(c.bootDir)
	if err != nil {
		return nil, fmt.Errorf("%w: boot directory %q is not accessible: %w", ErrUnavailable, c.bootDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: boot path %q is not a directory", ErrUnavailable, c.bootDir)
	}

	root, err := os.OpenRoot(c.bootDir)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to open boot directory %q: %w", ErrUnavailable, c.bootDir, err)
	}

	dir, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("%w: boot directory %q is not readable: %w", ErrUnavailable, c.bootDir, err)
	}
	_, readErr := dir.ReadDir(1)
	_ = dir.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		_ = root.Close()
		return nil, fmt.Errorf("%w: failed to read boot directory %q: %w", ErrUnavailable, c.bootDir, readErr)
	}

	return root, nil
}

func (c *FlashBackupController) writeZipFromRoot(ctx context.Context, root *os.Root, dst io.Writer, level int) error {
	cw := &ctxWriter{ctx: ctx, w: dst}
	zw := zip.NewWriter(cw)

	method := zip.Deflate
	if level == 0 {
		method = zip.Store
	} else {
		var fw *flate.Writer
		zw.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
			if fw == nil {
				var err error
				fw, err = flate.NewWriter(out, level)
				if err != nil {
					return nil, err
				}
				return fw, nil
			}
			fw.Reset(out)
			return fw, nil
		})
	}

	bufPtr, _ := flashBackupBufPool.Get().(*[]byte)
	if bufPtr == nil || len(*bufPtr) == 0 {
		b := make([]byte, flashBackupCopyBufSize)
		bufPtr = &b
	}
	defer flashBackupBufPool.Put(bufPtr)
	copyBuf := *bufPtr

	walkErr := walkIncludedBootFiles(ctx, root, func(relSlash string) error {
		return addRegularFileToZip(ctx, root, zw, relSlash, method, copyBuf)
	})

	if walkErr != nil {
		return walkErr
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("finalize flash backup archive: %w", err)
	}
	return nil
}

func addRegularFileToZip(
	ctx context.Context,
	root *os.Root,
	zw *zip.Writer,
	relSlash string,
	method uint16,
	copyBuf []byte,
) error {
	linfo, err := root.Lstat(relSlash)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			logger.Warning("FlashBackup: skipping vanished file %q: %v", relSlash, err)
			return nil
		}
		return fmt.Errorf("lstat %q: %w", relSlash, err)
	}
	if !linfo.Mode().IsRegular() {
		return nil
	}

	f, err := root.OpenFile(relSlash, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			logger.Warning("FlashBackup: skipping file %q: %v", relSlash, err)
			return nil
		}
		return fmt.Errorf("open %q: %w", relSlash, err)
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat opened file %q: %w", relSlash, err)
	}
	if !fi.Mode().IsRegular() {
		return nil
	}

	hdr, err := zip.FileInfoHeader(fi)
	if err != nil {
		return fmt.Errorf("build zip header for %q: %w", relSlash, err)
	}
	hdr.Name = relSlash
	hdr.Method = method

	entryWriter, err := zw.CreateHeader(hdr)
	if err != nil {
		return fmt.Errorf("create zip entry %q: %w", relSlash, err)
	}

	if _, err := io.CopyBuffer(entryWriter, &ctxReader{ctx: ctx, r: f}, copyBuf); err != nil {
		return fmt.Errorf("copy %q into archive: %w", relSlash, err)
	}
	return nil
}

func isExcludedBootTopLevel(relSlash string, isDir bool) bool {
	if strings.Contains(relSlash, "/") {
		return false
	}
	lower := strings.ToLower(relSlash)
	if _, excluded := flashBackupExcludedTopLevel[lower]; excluded {
		return true
	}
	if !isDir {
		matched, err := path.Match("*-boot-backup-*.zip", lower)
		if err == nil && matched {
			return true
		}
	}
	return false
}

func (c *FlashBackupController) buildBackupFilename(ts time.Time) string {
	server := sanitizeFilenameSegment(c.resolveServerName(), defaultServerName)
	rawVersion := strings.TrimSpace(c.resolveUnraidVersion())
	rawVersion = strings.TrimPrefix(strings.TrimPrefix(rawVersion, "v"), "V")
	version := sanitizeFilenameSegment(rawVersion, defaultUnraidVersion)
	return fmt.Sprintf("%s-v%s-boot-backup-%s.zip", server, version, ts.UTC().Format("20060102-150405"))
}

func (c *FlashBackupController) resolveServerName() string {
	c.systemInfoMu.RLock()
	sysFn := c.systemInfoFn
	c.systemInfoMu.RUnlock()

	if sysFn != nil {
		if info := sysFn(); info != nil {
			if name := strings.TrimSpace(info.Hostname); name != "" && !strings.EqualFold(name, "unknown") {
				return name
			}
		}
	}
	if name := readINIKey(c.varIniPath, "NAME"); name != "" {
		return name
	}
	if name := readINIKey(c.identCfgPath, "NAME"); name != "" {
		return name
	}
	if c.hostnameFn != nil {
		if host, err := c.hostnameFn(); err == nil {
			if name := strings.TrimSpace(host); name != "" {
				return name
			}
		}
	}
	return defaultServerName
}

func (c *FlashBackupController) resolveUnraidVersion() string {
	c.systemInfoMu.RLock()
	sysFn := c.systemInfoFn
	c.systemInfoMu.RUnlock()

	if sysFn != nil {
		if info := sysFn(); info != nil {
			if ver := strings.TrimSpace(info.Version); ver != "" && !strings.EqualFold(ver, "unknown") {
				return ver
			}
		}
	}
	if ver := readINIKey(c.unraidVersionPath, "version"); ver != "" {
		return ver
	}
	if ver := readINIKey(c.varIniPath, "version"); ver != "" {
		return ver
	}
	return defaultUnraidVersion
}

func readINIKey(filePath, targetKey string) string {
	if filePath == "" {
		return ""
	}
	//nolint:gosec // G304: filePath is a configured Unraid metadata file (var.ini, ident.cfg, or unraid-version)
	f, err := os.Open(filePath)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "[") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) != targetKey {
			continue
		}
		val := strings.TrimSpace(v)
		val = strings.Trim(val, `"'`)
		return strings.TrimSpace(val)
	}
	return ""
}

func sanitizeFilenameSegment(raw, fallback string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	b.Grow(len(s))
	lastDash := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
			lastDash = false
		default:
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	cleaned := strings.Trim(b.String(), "-_")
	if cleaned == "" {
		return fallback
	}
	return cleaned
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (cr *ctxReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}

type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (cw *ctxWriter) Write(p []byte) (int, error) {
	if err := cw.ctx.Err(); err != nil {
		return 0, err
	}
	return cw.w.Write(p)
}
