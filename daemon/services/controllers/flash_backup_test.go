package controllers

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func createTestFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func readZipEntries(t *testing.T, data []byte) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("open zip: %v", err)
	}
	entries := make(map[string][]byte, len(zr.File))
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", f.Name, err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %s: %v", f.Name, err)
		}
		entries[f.Name] = b
	}
	return entries
}

func TestFlashBackupStreamExclusionsAndFilename(t *testing.T) {
	bootDir := t.TempDir()

	// Included files (including a nested "prev" directory that is NOT top-level).
	createTestFile(t, bootDir, "bzimage", []byte("kernel-image"))
	createTestFile(t, bootDir, "config/ident.cfg", []byte("NAME=\"My Server\"\n"))
	createTestFile(t, bootDir, "config/prev/keep.txt", []byte("nested-prev-must-be-kept"))
	createTestFile(t, bootDir, "config/old-boot-backup-20260101-000000.zip", []byte("nested-zip-kept"))

	// Excluded top-level directories (mix of exact and different casing for FAT32 resilience).
	for _, excludedDir := range []string{
		"prev",
		"PREVIOUS",
		"System Volume Information",
		".Trash-0",
		".Trashes",
		".Spotlight-V100",
		".fseventsd",
		".TemporaryItems",
	} {
		createTestFile(t, bootDir, excludedDir+"/ignored.dat", []byte("should-not-appear"))
	}

	// Excluded top-level stray backup archives (case-insensitive).
	createTestFile(t, bootDir, "tower-v7-2-0-boot-backup-20260101-120000.zip", []byte("old-backup"))
	createTestFile(t, bootDir, "TOWER-V7-BOOT-BACKUP-20260102-000000.ZIP", []byte("old-backup-upper"))

	fixedNow := time.Date(2026, 4, 17, 14, 30, 5, 0, time.UTC)
	ctrl := NewFlashBackupController(FlashBackupOptions{
		BootDir: bootDir,
		Now:     func() time.Time { return fixedNow },
		SystemInfoFn: func() *dto.SystemInfo {
			return &dto.SystemInfo{
				Hostname: "My Unraid.Server!",
				Version:  "7.2.0-beta.1",
			}
		},
	})

	var buf bytes.Buffer
	var gotFilename string
	err := ctrl.StreamBackup(context.Background(), &buf, DefaultFlashBackupCompressionLevel, func(filename string) error {
		gotFilename = filename
		return nil
	})
	if err != nil {
		t.Fatalf("StreamBackup failed: %v", err)
	}

	wantFilename := "my-unraid-server-v7-2-0-beta-1-boot-backup-20260417-143005.zip"
	if gotFilename != wantFilename {
		t.Fatalf("filename = %q, want %q", gotFilename, wantFilename)
	}

	entries := readZipEntries(t, buf.Bytes())
	wantFiles := map[string]string{
		"bzimage":              "kernel-image",
		"config/ident.cfg":     "NAME=\"My Server\"\n",
		"config/prev/keep.txt": "nested-prev-must-be-kept",
		"config/old-boot-backup-20260101-000000.zip": "nested-zip-kept",
	}

	var gotFileNames []string
	for name, content := range entries {
		if len(name) > 0 && name[len(name)-1] == '/' {
			continue // directory entry
		}
		gotFileNames = append(gotFileNames, name)
		wantContent, ok := wantFiles[name]
		if !ok {
			t.Errorf("unexpected file in zip: %q", name)
			continue
		}
		if string(content) != wantContent {
			t.Errorf("file %q content = %q, want %q", name, string(content), wantContent)
		}
	}
	sort.Strings(gotFileNames)
	if len(gotFileNames) != len(wantFiles) {
		t.Fatalf("got %d files (%v), want %d", len(gotFileNames), gotFileNames, len(wantFiles))
	}
}

func TestFlashBackupFilenameFallbacks(t *testing.T) {
	bootDir := t.TempDir()
	createTestFile(t, bootDir, "bzimage", []byte("k"))

	tmpMeta := t.TempDir()
	varIni := filepath.Join(tmpMeta, "var.ini")
	identCfg := filepath.Join(tmpMeta, "ident.cfg")
	versionFile := filepath.Join(tmpMeta, "unraid-version")

	if err := os.WriteFile(identCfg, []byte("NAME=\"Media_Box\"\n"), 0o600); err != nil {
		t.Fatalf("write ident.cfg: %v", err)
	}
	if err := os.WriteFile(versionFile, []byte("version=\"7.1.4\"\n"), 0o600); err != nil {
		t.Fatalf("write unraid-version: %v", err)
	}

	fixedNow := time.Date(2026, 4, 17, 1, 2, 3, 0, time.UTC)

	t.Run("ident.cfg and unraid-version fallback", func(t *testing.T) {
		ctrl := NewFlashBackupController(FlashBackupOptions{
			BootDir:           bootDir,
			VarIniPath:        varIni, // absent
			IdentCfgPath:      identCfg,
			UnraidVersionPath: versionFile,
			Now:               func() time.Time { return fixedNow },
			HostnameFn:        func() (string, error) { return "fallback-host", nil },
		})
		var buf bytes.Buffer
		var gotFilename string
		if err := ctrl.StreamBackup(context.Background(), &buf, 6, func(filename string) error {
			gotFilename = filename
			return nil
		}); err != nil {
			t.Fatalf("StreamBackup: %v", err)
		}
		want := "media_box-v7-1-4-boot-backup-20260417-010203.zip"
		if gotFilename != want {
			t.Fatalf("filename = %q, want %q", gotFilename, want)
		}
	})

	t.Run("defaults when all sources empty or disallowed", func(t *testing.T) {
		ctrl := NewFlashBackupController(FlashBackupOptions{
			BootDir:           bootDir,
			VarIniPath:        filepath.Join(tmpMeta, "missing-var.ini"),
			IdentCfgPath:      filepath.Join(tmpMeta, "missing-ident.cfg"),
			UnraidVersionPath: filepath.Join(tmpMeta, "missing-version"),
			Now:               func() time.Time { return fixedNow },
			SystemInfoFn: func() *dto.SystemInfo {
				return &dto.SystemInfo{Hostname: "!!!", Version: "..."}
			},
			HostnameFn: func() (string, error) { return "", os.ErrNotExist },
		})
		var buf bytes.Buffer
		var gotFilename string
		if err := ctrl.StreamBackup(context.Background(), &buf, 6, func(filename string) error {
			gotFilename = filename
			return nil
		}); err != nil {
			t.Fatalf("StreamBackup: %v", err)
		}
		want := "tower-vunknown-boot-backup-20260417-010203.zip"
		if gotFilename != want {
			t.Fatalf("filename = %q, want %q", gotFilename, want)
		}
	})
}

func TestFlashBackupSkipsSymlinksAndNonRegularFiles(t *testing.T) {
	bootDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "host-secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("MUST_NOT_LEAK"), 0o600); err != nil {
		t.Fatalf("write outside secret: %v", err)
	}

	createTestFile(t, bootDir, "config/go", []byte("#!/bin/bash\n"))

	// Symlink escaping /boot.
	if err := os.Symlink(outsideSecret, filepath.Join(bootDir, "escape-link")); err != nil {
		t.Fatalf("create escape symlink: %v", err)
	}
	// Symlink pointing inside /boot.
	if err := os.Symlink(filepath.Join(bootDir, "config", "go"), filepath.Join(bootDir, "internal-link")); err != nil {
		t.Fatalf("create internal symlink: %v", err)
	}
	// Symlink to an external directory.
	if err := os.Symlink(outsideDir, filepath.Join(bootDir, "dir-link")); err != nil {
		t.Fatalf("create dir symlink: %v", err)
	}
	// Real FIFO (named pipe) — would hang indefinitely if opened without skipping.
	fifoPath := filepath.Join(bootDir, "config", "hang.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	ctrl := NewFlashBackupController(FlashBackupOptions{
		BootDir: bootDir,
		Now:     func() time.Time { return time.Date(2026, 4, 17, 12, 0, 0, 0, time.UTC) },
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var buf bytes.Buffer
	if err := ctrl.StreamBackup(ctx, &buf, 6, nil); err != nil {
		t.Fatalf("StreamBackup failed: %v", err)
	}

	entries := readZipEntries(t, buf.Bytes())
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 regular file in zip, got %d: %v", len(entries), entries)
	}
	if got := string(entries["config/go"]); got != "#!/bin/bash\n" {
		t.Fatalf("config/go = %q, want #!/bin/bash\\n", got)
	}
}

func TestFlashBackupCompressionLevels(t *testing.T) {
	bootDir := t.TempDir()
	// Highly compressible 64 KiB payload.
	compressible := bytes.Repeat([]byte("unraid-flash-backup-compressible-data-"), 2000)
	createTestFile(t, bootDir, "config/large.cfg", compressible)

	ctrl := NewFlashBackupController(FlashBackupOptions{BootDir: bootDir})

	// Level 0 uses zip.Store.
	var bufStore bytes.Buffer
	if err := ctrl.StreamBackup(context.Background(), &bufStore, 0, nil); err != nil {
		t.Fatalf("level 0 failed: %v", err)
	}
	zrStore, err := zip.NewReader(bytes.NewReader(bufStore.Bytes()), int64(bufStore.Len()))
	if err != nil {
		t.Fatalf("read store zip: %v", err)
	}
	if len(zrStore.File) != 1 || zrStore.File[0].Method != zip.Store {
		t.Fatalf("level 0 expected zip.Store, got method %v", zrStore.File[0].Method)
	}

	// Level 9 uses zip.Deflate and compresses significantly smaller than Store.
	var bufBest bytes.Buffer
	if err := ctrl.StreamBackup(context.Background(), &bufBest, 9, nil); err != nil {
		t.Fatalf("level 9 failed: %v", err)
	}
	zrBest, err := zip.NewReader(bytes.NewReader(bufBest.Bytes()), int64(bufBest.Len()))
	if err != nil {
		t.Fatalf("read best zip: %v", err)
	}
	if len(zrBest.File) != 1 || zrBest.File[0].Method != zip.Deflate {
		t.Fatalf("level 9 expected zip.Deflate, got method %v", zrBest.File[0].Method)
	}
	if bufBest.Len() >= bufStore.Len() {
		t.Fatalf("expected level 9 (%d bytes) < level 0 (%d bytes)", bufBest.Len(), bufStore.Len())
	}

	// Invalid compression levels rejected with ErrInvalidRequest.
	for _, invalid := range []int{-1, 10, 99} {
		var out bytes.Buffer
		err := ctrl.StreamBackup(context.Background(), &out, invalid, nil)
		if !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("level %d: got err %v, want ErrInvalidRequest", invalid, err)
		}
	}
}

func TestFlashBackupMultipleFilesAllCompressionLevels(t *testing.T) {
	bootDir := t.TempDir()
	incompressible := make([]byte, 4096)
	for i := range incompressible {
		incompressible[i] = byte((i*73 + 19) ^ (i >> 3))
	}
	wantFiles := map[string][]byte{
		"empty.txt":             {},
		"bzimage":               bytes.Repeat([]byte("kernel-chunk-"), 1500),
		"config/ident.cfg":      []byte("NAME=\"Tower\"\nCOMMENT=\"Media server\"\n"),
		"config/network.cfg":    bytes.Repeat([]byte("IFNAME[0]=\"br0\"\n"), 300),
		"config/plugins/a.plg":  incompressible,
		"config/plugins/b.plg":  []byte("short"),
		"config/ssh/host_key":   bytes.Repeat([]byte{0x01, 0x02, 0xfe, 0xff}, 512),
		"syslinux/syslinux.cfg": []byte("default menu.c32\nmenu title Lime Technology\n"),
	}
	for rel, content := range wantFiles {
		createTestFile(t, bootDir, rel, content)
	}

	ctrl := NewFlashBackupController(FlashBackupOptions{BootDir: bootDir})

	for _, level := range []int{0, 1, 6, 9} {
		t.Run("level_"+string(rune('0'+level)), func(t *testing.T) {
			var buf bytes.Buffer
			if err := ctrl.StreamBackup(context.Background(), &buf, level, nil); err != nil {
				t.Fatalf("StreamBackup(level=%d) failed: %v", level, err)
			}

			zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
			if err != nil {
				t.Fatalf("zip.NewReader(level=%d) failed: %v", level, err)
			}
			if len(zr.File) != len(wantFiles) {
				t.Fatalf("level=%d: got %d entries, want %d", level, len(zr.File), len(wantFiles))
			}

			wantMethod := zip.Deflate
			if level == 0 {
				wantMethod = zip.Store
			}

			seen := make(map[string]bool, len(wantFiles))
			for _, f := range zr.File {
				if f.Method != wantMethod {
					t.Errorf("level=%d file %q method = %d, want %d", level, f.Name, f.Method, wantMethod)
				}
				rc, err := f.Open()
				if err != nil {
					t.Fatalf("level=%d open %q: %v", level, f.Name, err)
				}
				got, err := io.ReadAll(rc)
				_ = rc.Close()
				if err != nil {
					t.Fatalf("level=%d read %q: %v", level, f.Name, err)
				}
				want, ok := wantFiles[f.Name]
				if !ok {
					t.Fatalf("level=%d unexpected zip entry %q", level, f.Name)
				}
				if !bytes.Equal(got, want) {
					t.Errorf("level=%d file %q content mismatch (got %d bytes, want %d bytes)", level, f.Name, len(got), len(want))
				}
				seen[f.Name] = true
			}
			for name := range wantFiles {
				if !seen[name] {
					t.Errorf("level=%d missing file %q", level, name)
				}
			}
		})
	}
}

func TestFlashBackupPreflightUnavailable(t *testing.T) {
	t.Run("missing boot dir", func(t *testing.T) {
		ctrl := NewFlashBackupController(FlashBackupOptions{
			BootDir: filepath.Join(t.TempDir(), "does-not-exist"),
		})
		onReadyCalled := false
		var buf bytes.Buffer
		err := ctrl.StreamBackup(context.Background(), &buf, 6, func(string) error {
			onReadyCalled = true
			return nil
		})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got err %v, want ErrUnavailable", err)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("got err %v, want wrapped os.ErrNotExist", err)
		}
		if onReadyCalled {
			t.Fatalf("onReady must not be called when /boot preflight fails")
		}
	})

	t.Run("boot path is a regular file", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatalf("write file: %v", err)
		}
		ctrl := NewFlashBackupController(FlashBackupOptions{BootDir: f})
		var buf bytes.Buffer
		err := ctrl.StreamBackup(context.Background(), &buf, 6, nil)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got err %v, want ErrUnavailable", err)
		}
	})

	t.Run("unreadable boot dir", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 0000")
		}
		bootDir := filepath.Join(t.TempDir(), "unreadable-boot")
		if err := os.Mkdir(bootDir, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(bootDir, 0o000); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(bootDir, 0o700) })

		ctrl := NewFlashBackupController(FlashBackupOptions{BootDir: bootDir})
		onReadyCalled := false
		var buf bytes.Buffer
		err := ctrl.StreamBackup(context.Background(), &buf, 6, func(string) error {
			onReadyCalled = true
			return nil
		})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("got err %v, want ErrUnavailable", err)
		}
		if !errors.Is(err, os.ErrPermission) {
			t.Fatalf("got err %v, want wrapped os.ErrPermission", err)
		}
		if onReadyCalled {
			t.Fatalf("onReady must not be called when /boot is unreadable")
		}
	})
}

func TestFlashBackupSingleFlightAndCancellation(t *testing.T) {
	bootDir := t.TempDir()
	// Multi-chunk file (> 32 KiB) so mid-stream cancellation triggers during copy.
	createTestFile(t, bootDir, "bzroot", []byte(strings.Repeat("A", 128*1024)))

	ctrl := NewFlashBackupController(FlashBackupOptions{BootDir: bootDir})

	started := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	go func() {
		var buf bytes.Buffer
		firstDone <- ctrl.StreamBackup(ctx1, &buf, 6, func(string) error {
			close(started)
			<-release
			return nil
		})
	}()

	<-started

	// Overlapping backup must fail immediately with ErrConflict.
	var buf2 bytes.Buffer
	onReady2 := false
	err2 := ctrl.StreamBackup(context.Background(), &buf2, 6, func(string) error {
		onReady2 = true
		return nil
	})
	if !errors.Is(err2, ErrConflict) {
		t.Fatalf("overlapping backup err = %v, want ErrConflict", err2)
	}
	if onReady2 {
		t.Fatalf("onReady must not be called on ErrConflict")
	}

	// Cancel first backup mid-flight and release it.
	cancel1()
	close(release)
	err1 := <-firstDone
	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("cancelled backup err = %v, want context.Canceled", err1)
	}

	// Lock must be released so a subsequent backup succeeds.
	var buf3 bytes.Buffer
	if err := ctrl.StreamBackup(context.Background(), &buf3, 6, nil); err != nil {
		t.Fatalf("subsequent backup after cancellation failed: %v", err)
	}
	entries := readZipEntries(t, buf3.Bytes())
	if len(entries["bzroot"]) != 128*1024 {
		t.Fatalf("subsequent backup bzroot len = %d, want %d", len(entries["bzroot"]), 128*1024)
	}
}

func fakeStatfsWithAvailable(availBytes uint64) func(string, *syscall.Statfs_t) error {
	return func(_ string, st *syscall.Statfs_t) error {
		st.Bsize = 1
		st.Bavail = availBytes
		return nil
	}
}

func TestFlashBackupSaveDestinationValidation(t *testing.T) {
	bootDir := t.TempDir()
	createTestFile(t, bootDir, "bzimage", []byte("kernel"))

	mntRoot := t.TempDir()
	validDest := filepath.Join(mntRoot, "user", "backups")
	if err := os.MkdirAll(validDest, 0o750); err != nil {
		t.Fatalf("mkdir validDest: %v", err)
	}

	regularFileInMnt := filepath.Join(mntRoot, "not-a-dir.txt")
	if err := os.WriteFile(regularFileInMnt, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	outsideDir := t.TempDir()
	symlinkEscape := filepath.Join(mntRoot, "escape-to-outside")
	if err := os.Symlink(outsideDir, symlinkEscape); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	symlinkToRoot := filepath.Join(mntRoot, "self-link")
	if err := os.Symlink(mntRoot, symlinkToRoot); err != nil {
		t.Fatalf("symlink to root: %v", err)
	}
	symlinkValidInside := filepath.Join(mntRoot, "valid-link")
	if err := os.Symlink(validDest, symlinkValidInside); err != nil {
		t.Fatalf("symlink inside: %v", err)
	}

	ctrl := NewFlashBackupController(FlashBackupOptions{
		BootDir:   bootDir,
		MountRoot: mntRoot,
		StatfsFn:  fakeStatfsWithAvailable(10 * 1024 * 1024),
		Now:       func() time.Time { return time.Date(2026, 4, 17, 15, 0, 0, 0, time.UTC) },
	})

	invalidCases := []struct {
		name string
		dest string
	}{
		{name: "empty", dest: ""},
		{name: "whitespace", dest: "   "},
		{name: "null byte", dest: validDest + "\x00"},
		{name: "relative path", dest: "user/backups"},
		{name: "traversal segment", dest: mntRoot + "/user/../user/backups"},
		{name: "traversal out of mnt", dest: mntRoot + "/../etc"},
		{name: "mount root itself", dest: mntRoot},
		{name: "mount root with slash", dest: mntRoot + string(filepath.Separator)},
		{name: "boot dir", dest: bootDir},
		{name: "outside dir", dest: outsideDir},
		{name: "non-existent dir inside mnt", dest: filepath.Join(mntRoot, "user", "missing")},
		{name: "regular file inside mnt", dest: regularFileInMnt},
		{name: "symlink escaping mnt", dest: symlinkEscape},
		{name: "symlink resolving to mnt root", dest: symlinkToRoot},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{
				DestinationDir: tc.dest,
			})
			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("dest %q: got err %v, resp %+v; want ErrInvalidRequest", tc.dest, err, resp)
			}
		})
	}

	t.Run("symlink inside mnt resolving inside mnt succeeds", func(t *testing.T) {
		resp, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{
			DestinationDir: symlinkValidInside,
		})
		if err != nil {
			t.Fatalf("expected valid internal symlink to succeed: %v", err)
		}
		resolvedValidDest, err := filepath.EvalSymlinks(validDest)
		if err != nil {
			t.Fatalf("eval validDest: %v", err)
		}
		if filepath.Dir(resp.Path) != resolvedValidDest {
			t.Fatalf("resp.Path dir = %q, want canonical %q", filepath.Dir(resp.Path), resolvedValidDest)
		}
	})

	t.Run("boot dir nested under mount root is still rejected", func(t *testing.T) {
		nestedBoot := filepath.Join(mntRoot, "nested-boot")
		createTestFile(t, nestedBoot, "bzimage", []byte("k"))
		nestedCtrl := NewFlashBackupController(FlashBackupOptions{
			BootDir:   nestedBoot,
			MountRoot: mntRoot,
			StatfsFn:  fakeStatfsWithAvailable(10 * 1024 * 1024),
		})
		if _, err := nestedCtrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{
			DestinationDir: nestedBoot,
		}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("expected ErrInvalidRequest for boot inside mnt, got %v", err)
		}
	})
}

// setStatfsType sets Statfs_t.Type, whose integer type differs per platform.
func setStatfsType[T ~uint32 | ~int64](field *T, magic uint32) { *field = T(magic) }

func TestFlashBackupSaveRequiresPersistentFilesystem(t *testing.T) {
	bootDir := t.TempDir()
	createTestFile(t, bootDir, "bzimage", []byte("kernel"))

	for _, tt := range []struct {
		name    string
		magic   uint32
		wantErr bool
	}{
		{"tmpfs", 0x01021994, true},
		{"ramfs", 0x858458f6, true},
		{"overlay", 0x794c7630, true},
		{"fuse", 0x65735546, false},
		{"xfs", 0x58465342, false},
		{"btrfs", 0x9123683e, false},
		{"zfs", 0x2fc12fc1, false},
		{"vfat", 0x4d44, false},
		{"ntfs3", 0x7366746e, false},
		{"exfat", 0x2011bab0, false},
		{"cifs", 0xff534d42, false},
		{"smb2", 0xfe534d42, false},
		{"nfs", 0x6969, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mntRoot := t.TempDir()
			destDir := filepath.Join(mntRoot, "disks", "x")
			if err := os.MkdirAll(destDir, 0o750); err != nil {
				t.Fatal(err)
			}
			ctrl := NewFlashBackupController(FlashBackupOptions{
				BootDir:   bootDir,
				MountRoot: mntRoot,
				StatfsFn: func(path string, st *syscall.Statfs_t) error {
					setStatfsType(&st.Type, tt.magic)
					return fakeStatfsWithAvailable(10*1024*1024)(path, st)
				},
			})
			_, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{DestinationDir: destDir})
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("SaveBackup error = %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "persistent") {
				t.Fatalf("err = %v, want ErrInvalidRequest about a persistent filesystem", err)
			}
			if entries, _ := os.ReadDir(destDir); len(entries) != 0 {
				t.Errorf("destination has %d files, want 0", len(entries))
			}
		})
	}
}

func TestFlashBackupSaveFreeSpaceCheck(t *testing.T) {
	bootDir := t.TempDir()
	// Included bytes: 1001 bytes -> ceil(1.5 * 1001) = 1502 bytes required.
	createTestFile(t, bootDir, "config/data.bin", bytes.Repeat([]byte("X"), 1001))
	// Excluded top-level prev/ file (100 KiB) must NOT inflate included size!
	createTestFile(t, bootDir, "prev/old-bzroot", bytes.Repeat([]byte("Z"), 100*1024))

	mntRoot := t.TempDir()
	destDir := filepath.Join(mntRoot, "user", "backups")
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}

	t.Run("below 1.5x returns ErrInsufficientStorage and leaves no temp files", func(t *testing.T) {
		ctrl := NewFlashBackupController(FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
			StatfsFn:  fakeStatfsWithAvailable(1501),
		})
		_, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{DestinationDir: destDir})
		if !errors.Is(err, ErrInsufficientStorage) {
			t.Fatalf("got err %v, want ErrInsufficientStorage", err)
		}
		entries, err := os.ReadDir(destDir)
		if err != nil {
			t.Fatalf("readdir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected 0 files left in destDir, got %d", len(entries))
		}
	})

	t.Run("exact 1.5x boundary succeeds", func(t *testing.T) {
		ctrl := NewFlashBackupController(FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
			StatfsFn:  fakeStatfsWithAvailable(1502),
			Now:       func() time.Time { return time.Date(2026, 4, 17, 16, 0, 0, 0, time.UTC) },
		})
		resp, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{DestinationDir: destDir})
		if err != nil {
			t.Fatalf("expected exact 1.5x boundary to succeed, got: %v", err)
		}
		if resp.SizeBytes <= 0 {
			t.Fatalf("expected positive SizeBytes, got %d", resp.SizeBytes)
		}
	})
}

func TestFlashBackupSaveAtomicPermissionsSHA256AndCleanup(t *testing.T) {
	bootDir := t.TempDir()
	createTestFile(t, bootDir, "config/ident.cfg", []byte("NAME=\"Vault\"\n"))
	createTestFile(t, bootDir, "bzimage", bytes.Repeat([]byte("kernel-bytes-"), 8192))

	mntRoot := t.TempDir()
	destDir := filepath.Join(mntRoot, "user", "flash-backups")
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}

	fixedNow := time.Date(2026, 4, 17, 18, 45, 30, 0, time.UTC)
	ctrl := NewFlashBackupController(FlashBackupOptions{
		BootDir:   bootDir,
		MountRoot: mntRoot,
		StatfsFn:  fakeStatfsWithAvailable(100 * 1024 * 1024),
		Now:       func() time.Time { return fixedNow },
		SystemInfoFn: func() *dto.SystemInfo {
			return &dto.SystemInfo{Hostname: "Vault", Version: "7.2.0"}
		},
	})

	level := 1
	resp, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{
		DestinationDir:   destDir,
		CompressionLevel: &level,
	})
	if err != nil {
		t.Fatalf("SaveBackup failed: %v", err)
	}

	wantFilename := "vault-v7-2-0-boot-backup-20260417-184530.zip"
	if resp.Filename != wantFilename {
		t.Fatalf("Filename = %q, want %q", resp.Filename, wantFilename)
	}
	if !resp.Timestamp.Equal(fixedNow) {
		t.Fatalf("Timestamp = %v, want %v", resp.Timestamp, fixedNow)
	}
	if resp.DurationMS < 0 {
		t.Fatalf("DurationMS = %d, want >= 0", resp.DurationMS)
	}

	fi, err := os.Stat(resp.Path)
	if err != nil {
		t.Fatalf("stat saved backup: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup file mode = %o, want 0600", fi.Mode().Perm())
	}
	if fi.Size() != resp.SizeBytes {
		t.Fatalf("file size = %d, resp.SizeBytes = %d", fi.Size(), resp.SizeBytes)
	}

	raw, err := os.ReadFile(resp.Path)
	if err != nil {
		t.Fatalf("read saved backup: %v", err)
	}
	sum := sha256.Sum256(raw)
	wantSHA := hex.EncodeToString(sum[:])
	if resp.SHA256 != wantSHA {
		t.Fatalf("SHA256 = %q, want %q", resp.SHA256, wantSHA)
	}

	entries := readZipEntries(t, raw)
	if string(entries["config/ident.cfg"]) != "NAME=\"Vault\"\n" {
		t.Fatalf("unexpected ident.cfg in saved zip: %q", string(entries["config/ident.cfg"]))
	}

	// Only the final zip file should exist in destDir (zero temp files).
	dirEntries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("readdir destDir: %v", err)
	}
	if len(dirEntries) != 1 || dirEntries[0].Name() != wantFilename {
		t.Fatalf("unexpected destDir entries: %v", dirEntries)
	}
}

func TestFlashBackupSaveCancellationCleansTempAndCrossLocks(t *testing.T) {
	bootDir := t.TempDir()
	createTestFile(t, bootDir, "bzroot", bytes.Repeat([]byte("B"), 128*1024))

	mntRoot := t.TempDir()
	destDir := filepath.Join(mntRoot, "user", "cancel-test")
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}

	ctrl := NewFlashBackupController(FlashBackupOptions{
		BootDir:   bootDir,
		MountRoot: mntRoot,
		StatfsFn:  fakeStatfsWithAvailable(100 * 1024 * 1024),
	})

	started := make(chan struct{})
	release := make(chan struct{})
	saveDone := make(chan error, 1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		_, err := ctrl.SaveBackupWithReady(ctx, &dto.FlashBackupRequest{
			DestinationDir: destDir,
		}, func() error {
			close(started)
			<-release
			return nil
		})
		saveDone <- err
	}()

	<-started

	// While SaveBackup is active, StreamBackup must fail immediately with ErrConflict.
	var streamBuf bytes.Buffer
	if err := ctrl.StreamBackup(context.Background(), &streamBuf, 6, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("StreamBackup during SaveBackup err = %v, want ErrConflict", err)
	}

	// Cancel SaveBackup and release hook.
	cancel()
	close(release)
	if err := <-saveDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled SaveBackup err = %v, want context.Canceled", err)
	}

	// Zero temp or partial files remain in destDir.
	dirEntries, err := os.ReadDir(destDir)
	if err != nil {
		t.Fatalf("readdir destDir: %v", err)
	}
	if len(dirEntries) != 0 {
		t.Fatalf("expected 0 files left after cancelled SaveBackup, got %d", len(dirEntries))
	}

	// Lock is released, so subsequent SaveBackup succeeds.
	if _, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{DestinationDir: destDir}); err != nil {
		t.Fatalf("SaveBackup after cancelled SaveBackup failed: %v", err)
	}
}

type cancelAfterFirstWriteWriter struct {
	buf      bytes.Buffer
	cancel   context.CancelFunc
	canceled bool
}

func (w *cancelAfterFirstWriteWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if !w.canceled && w.buf.Len() > 0 {
		w.canceled = true
		w.cancel()
	}
	return n, err
}

func TestFlashBackupMidStreamErrorDoesNotFinalizeZip(t *testing.T) {
	t.Run("mid-stream context cancellation leaves archive unfinalized", func(t *testing.T) {
		bootDir := t.TempDir()
		createTestFile(t, bootDir, "a_first.bin", bytes.Repeat([]byte("A"), 64*1024))
		createTestFile(t, bootDir, "z_second.bin", bytes.Repeat([]byte("Z"), 64*1024))

		ctrl := NewFlashBackupController(FlashBackupOptions{BootDir: bootDir})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		w := &cancelAfterFirstWriteWriter{cancel: cancel}
		err := ctrl.StreamBackup(ctx, w, 0, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("StreamBackup err = %v, want context.Canceled", err)
		}
		if w.buf.Len() == 0 {
			t.Fatal("expected partial bytes to have been written before cancellation")
		}
		if _, zipErr := zip.NewReader(bytes.NewReader(w.buf.Bytes()), int64(w.buf.Len())); zipErr == nil {
			t.Fatal("truncated archive after mid-stream error must not be a valid readable ZIP")
		}
	})

	t.Run("mid-stream unreadable file leaves archive unfinalized", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 0000")
		}
		bootDir := t.TempDir()
		// Exceed zip.Writer's internal 4 KiB buffer so partial ZIP bytes are
		// flushed to the output stream before the second file fails to open.
		createTestFile(t, bootDir, "a_readable.bin", bytes.Repeat([]byte("first-file-content-"), 512))
		unreadable := filepath.Join(bootDir, "z_unreadable.txt")
		if err := os.WriteFile(unreadable, []byte("secret"), 0o600); err != nil {
			t.Fatalf("write unreadable: %v", err)
		}
		if err := os.Chmod(unreadable, 0o000); err != nil {
			t.Fatalf("chmod unreadable: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })

		ctrl := NewFlashBackupController(FlashBackupOptions{BootDir: bootDir})
		var buf bytes.Buffer
		err := ctrl.StreamBackup(context.Background(), &buf, 0, nil)
		if err == nil {
			t.Fatal("expected error reading chmod 0000 file")
		}
		if buf.Len() == 0 {
			t.Fatal("expected first file bytes to have been streamed before failure")
		}
		if _, zipErr := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len())); zipErr == nil {
			t.Fatal("partial archive after unreadable file error must not be a valid readable ZIP")
		}
	})
}

func TestFlashBackupControllerDefaultsAndSetSystemInfoFn(t *testing.T) {
	ctrl := NewFlashBackupController(FlashBackupOptions{})
	if ctrl.bootDir != constants.BootDir {
		t.Errorf("bootDir = %q, want %q", ctrl.bootDir, constants.BootDir)
	}
	if ctrl.mountRoot != constants.MntDir {
		t.Errorf("mountRoot = %q, want %q", ctrl.mountRoot, constants.MntDir)
	}
	if ctrl.varIniPath != constants.VarIni {
		t.Errorf("varIniPath = %q, want %q", ctrl.varIniPath, constants.VarIni)
	}
	if ctrl.identCfgPath != constants.IdentCfg {
		t.Errorf("identCfgPath = %q, want %q", ctrl.identCfgPath, constants.IdentCfg)
	}
	if ctrl.unraidVersionPath != constants.UnraidVersionFile {
		t.Errorf("unraidVersionPath = %q, want %q", ctrl.unraidVersionPath, constants.UnraidVersionFile)
	}
	if ctrl.statfsFn == nil || ctrl.now == nil || ctrl.hostnameFn == nil {
		t.Fatal("expected non-nil default statfsFn, now, and hostnameFn")
	}

	// Nil callback is ignored.
	ctrl.SetSystemInfoFnIfNil(nil)
	if ctrl.systemInfoFn != nil {
		t.Fatal("expected systemInfoFn to remain nil after SetSystemInfoFnIfNil(nil)")
	}

	// First non-nil callback is installed.
	ctrl.SetSystemInfoFnIfNil(func() *dto.SystemInfo {
		return &dto.SystemInfo{Hostname: "First-Host", Version: "7.1.0"}
	})
	if got := ctrl.resolveServerName(); got != "First-Host" {
		t.Fatalf("resolveServerName() = %q, want First-Host", got)
	}

	// Second non-nil callback does not overwrite the existing one.
	ctrl.SetSystemInfoFnIfNil(func() *dto.SystemInfo {
		return &dto.SystemInfo{Hostname: "Second-Host", Version: "7.9.9"}
	})
	if got := ctrl.resolveServerName(); got != "First-Host" {
		t.Fatalf("resolveServerName() after second SetSystemInfoFnIfNil = %q, want First-Host", got)
	}
}

func TestFlashBackupHelperEdgeCases(t *testing.T) {
	t.Run("enforcePrivateBackupPermsFile", func(t *testing.T) {
		// Real file passes 0600 enforcement.
		realPath := filepath.Join(t.TempDir(), "backup.tmp")
		realFile, err := os.OpenFile(realPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			t.Fatalf("create realFile: %v", err)
		}
		t.Cleanup(func() { _ = realFile.Close() })
		if err := enforcePrivateBackupPerms(realFile, "/mnt/user/backups"); err != nil {
			t.Fatalf("enforcePrivateBackupPerms(realFile) unexpected err: %v", err)
		}

		// Fake file returning 0600 passes.
		if err := enforcePrivateBackupPermsFile(&fakeBackupPermFile{mode: 0o600}, "/mnt/user/backups"); err != nil {
			t.Fatalf("expected 0600 to pass, got: %v", err)
		}

		// Non-private effective permissions (e.g. FAT/exFAT/remote mount ignoring chmod) rejected with ErrInvalidRequest.
		for _, mode := range []os.FileMode{0o644, 0o660, 0o777, 0o604} {
			err := enforcePrivateBackupPermsFile(&fakeBackupPermFile{mode: mode}, "/mnt/disks/fat32")
			if !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("mode %04o: got err %v, want ErrInvalidRequest", mode, err)
			}
			if err != nil && !strings.Contains(err.Error(), fmt.Sprintf("%04o", mode)) {
				t.Errorf("mode %04o: err %q missing effective mode", mode, err.Error())
			}
		}

		// Chmod errors (including EPERM, ENOTSUP, ENOSYS) must NOT be ignored; all return ErrInvalidRequest.
		for _, chmodErr := range []error{syscall.EPERM, syscall.ENOTSUP, syscall.ENOSYS, syscall.EIO} {
			err := enforcePrivateBackupPermsFile(&fakeBackupPermFile{chmodErr: chmodErr, mode: 0o600}, "/mnt/disks/cifs")
			if !errors.Is(err, ErrInvalidRequest) || !errors.Is(err, chmodErr) {
				t.Errorf("chmodErr %v: got err %v, want wrapped ErrInvalidRequest + %v", chmodErr, err, chmodErr)
			}
		}

		// Stat failure propagates cleanly.
		statErr := errors.New("stat boom")
		err = enforcePrivateBackupPermsFile(&fakeBackupPermFile{statErr: statErr}, "/mnt/user/backups")
		if !errors.Is(err, statErr) {
			t.Errorf("statErr: got err %v, want wrapped %v", err, statErr)
		}
	})

	t.Run("isStrictSubpath", func(t *testing.T) {
		cases := []struct {
			parent string
			child  string
			want   bool
		}{
			{"/mnt", "/mnt/user/backups", true},
			{"/mnt", "/mnt", false},
			{"/mnt/user", "/mnt", false},
			{"/mnt/user", "/etc/passwd", false},
			{"/mnt", "relative/path", false},
		}
		for _, tc := range cases {
			if got := isStrictSubpath(tc.parent, tc.child); got != tc.want {
				t.Errorf("isStrictSubpath(%q, %q) = %v, want %v", tc.parent, tc.child, got, tc.want)
			}
		}
	})

	t.Run("checkDestinationFreeSpace edge cases", func(t *testing.T) {
		destDir := t.TempDir()

		// Overflow guard on includedBytes > math.MaxUint64/2.
		ctrl := NewFlashBackupController(FlashBackupOptions{
			StatfsFn: fakeStatfsWithAvailable(math.MaxUint64),
		})
		if err := ctrl.checkDestinationFreeSpace(destDir, math.MaxUint64/2+1); !errors.Is(err, ErrInsufficientStorage) {
			t.Fatalf("overflow includedBytes err = %v, want ErrInsufficientStorage", err)
		}

		// statfsFn error propagation.
		statErr := errors.New("statfs failed")
		ctrlErr := NewFlashBackupController(FlashBackupOptions{
			StatfsFn: func(string, *syscall.Statfs_t) error { return statErr },
		})
		if err := ctrlErr.checkDestinationFreeSpace(destDir, 100); !errors.Is(err, statErr) {
			t.Fatalf("statfs error = %v, want %v", err, statErr)
		}

		// Zero block size rejected (portable across darwin uint32 and linux int64 Statfs_t.Bsize).
		ctrlZeroBsize := NewFlashBackupController(FlashBackupOptions{
			StatfsFn: func(_ string, st *syscall.Statfs_t) error {
				st.Bsize = 0
				st.Bavail = 1000
				return nil
			},
		})
		if err := ctrlZeroBsize.checkDestinationFreeSpace(destDir, 10); err == nil {
			t.Fatal("expected error for Bsize=0")
		}

		// bsize * Bavail overflow saturates safely to math.MaxUint64 and succeeds.
		ctrlSat := NewFlashBackupController(FlashBackupOptions{
			StatfsFn: func(_ string, st *syscall.Statfs_t) error {
				st.Bsize = 4096
				st.Bavail = math.MaxUint64
				return nil
			},
		})
		if err := ctrlSat.checkDestinationFreeSpace(destDir, 1024*1024); err != nil {
			t.Fatalf("expected saturated availBytes to succeed, got: %v", err)
		}
	})

	t.Run("ctxReader returns context error when canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		cr := &ctxReader{ctx: ctx, r: strings.NewReader("payload")}
		buf := make([]byte, 8)
		n, err := cr.Read(buf)
		if n != 0 || !errors.Is(err, context.Canceled) {
			t.Fatalf("ctxReader.Read = (%d, %v), want (0, context.Canceled)", n, err)
		}
	})

	t.Run("syncBackupRoot on closed root returns error", func(t *testing.T) {
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		if err := root.Close(); err != nil {
			t.Fatalf("Close root: %v", err)
		}
		if err := syncBackupRoot(root); err == nil {
			t.Fatal("expected syncBackupRoot on closed os.Root to return error")
		}
	})
}

func TestFlashBackupINIParsingAndMetadataFallbacks(t *testing.T) {
	tmp := t.TempDir()
	iniPath := filepath.Join(tmp, "sample.ini")
	content := strings.Join([]string{
		"",
		"# hash comment",
		"; semicolon comment",
		"[section]",
		"line without equals sign",
		`OTHER="ignored"`,
		`SINGLE='Single_Server'`,
		`DOUBLE="Double_Server"`,
		`NAME="VarIni-Box"`,
		`version="7.0.9"`,
	}, "\n") + "\n"
	if err := os.WriteFile(iniPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write sample.ini: %v", err)
	}

	if got := readINIKey("", "NAME"); got != "" {
		t.Errorf("readINIKey empty path = %q, want empty", got)
	}
	if got := readINIKey(filepath.Join(tmp, "missing.ini"), "NAME"); got != "" {
		t.Errorf("readINIKey missing file = %q, want empty", got)
	}
	if got := readINIKey(iniPath, "SINGLE"); got != "Single_Server" {
		t.Errorf("readINIKey SINGLE = %q, want Single_Server", got)
	}
	if got := readINIKey(iniPath, "DOUBLE"); got != "Double_Server" {
		t.Errorf("readINIKey DOUBLE = %q, want Double_Server", got)
	}
	if got := readINIKey(iniPath, "NONEXISTENT"); got != "" {
		t.Errorf("readINIKey NONEXISTENT = %q, want empty", got)
	}

	t.Run("resolveServerName and resolveUnraidVersion fall back to var.ini", func(t *testing.T) {
		ctrl := NewFlashBackupController(FlashBackupOptions{
			VarIniPath:        iniPath,
			IdentCfgPath:      filepath.Join(tmp, "missing-ident.cfg"),
			UnraidVersionPath: filepath.Join(tmp, "missing-unraid-version"),
			HostnameFn:        func() (string, error) { return "", errors.New("no host") },
		})
		if got := ctrl.resolveServerName(); got != "VarIni-Box" {
			t.Errorf("resolveServerName() = %q, want VarIni-Box", got)
		}
		if got := ctrl.resolveUnraidVersion(); got != "7.0.9" {
			t.Errorf("resolveUnraidVersion() = %q, want 7.0.9", got)
		}
	})

	t.Run("resolveServerName uses hostnameFn then defaultServerName", func(t *testing.T) {
		ctrlHost := NewFlashBackupController(FlashBackupOptions{
			VarIniPath:        filepath.Join(tmp, "missing-var.ini"),
			IdentCfgPath:      filepath.Join(tmp, "missing-ident.cfg"),
			UnraidVersionPath: filepath.Join(tmp, "missing-ver"),
			SystemInfoFn:      func() *dto.SystemInfo { return &dto.SystemInfo{Hostname: "unknown", Version: "unknown"} },
			HostnameFn:        func() (string, error) { return "os-hostname", nil },
		})
		if got := ctrlHost.resolveServerName(); got != "os-hostname" {
			t.Errorf("resolveServerName() = %q, want os-hostname", got)
		}
		if got := ctrlHost.resolveUnraidVersion(); got != defaultUnraidVersion {
			t.Errorf("resolveUnraidVersion() = %q, want %q", got, defaultUnraidVersion)
		}

		ctrlDefault := NewFlashBackupController(FlashBackupOptions{
			VarIniPath:        filepath.Join(tmp, "missing-var.ini"),
			IdentCfgPath:      filepath.Join(tmp, "missing-ident.cfg"),
			UnraidVersionPath: filepath.Join(tmp, "missing-ver"),
			HostnameFn:        func() (string, error) { return "", errors.New("unavailable") },
		})
		if got := ctrlDefault.resolveServerName(); got != defaultServerName {
			t.Errorf("resolveServerName() = %q, want %q", got, defaultServerName)
		}
	})
}

type failingWriter struct {
	err error
}

func (f failingWriter) Write([]byte) (int, error) {
	return 0, f.err
}

func TestFlashBackupStreamAndSaveErrorPaths(t *testing.T) {
	bootDir := t.TempDir()
	createTestFile(t, bootDir, "bzimage", []byte("kernel-bytes"))
	createTestFile(t, bootDir, "empty.txt", nil)

	mntRoot := t.TempDir()
	destDir := filepath.Join(mntRoot, "user", "backups")
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}

	fixedNow := time.Date(2026, 4, 21, 9, 0, 0, 0, time.UTC)

	t.Run("StreamBackup pre-canceled context and onReady error", func(t *testing.T) {
		ctrl := NewFlashBackupController(FlashBackupOptions{BootDir: bootDir})

		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		var buf bytes.Buffer
		if err := ctrl.StreamBackup(canceledCtx, &buf, 6, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled StreamBackup err = %v, want context.Canceled", err)
		}

		readyErr := errors.New("onReady boom")
		if err := ctrl.StreamBackup(context.Background(), &buf, 6, func(string) error {
			return readyErr
		}); !errors.Is(err, readyErr) {
			t.Fatalf("onReady error StreamBackup err = %v, want %v", err, readyErr)
		}

		// Failing writer during zip finalization (empty boot dir triggers zw.Close failure).
		emptyBoot := t.TempDir()
		emptyCtrl := NewFlashBackupController(FlashBackupOptions{BootDir: emptyBoot})
		writeErr := errors.New("disk full")
		if err := emptyCtrl.StreamBackup(context.Background(), failingWriter{err: writeErr}, 0, nil); !errors.Is(err, writeErr) {
			t.Fatalf("failing writer StreamBackup err = %v, want %v", err, writeErr)
		}
	})

	t.Run("SaveBackupWithReady validation, cancellation, conflict, and onReady errors", func(t *testing.T) {
		ctrl := NewFlashBackupController(FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
			StatfsFn:  fakeStatfsWithAvailable(10 * 1024 * 1024),
			Now:       func() time.Time { return fixedNow },
		})

		// Nil request.
		if _, err := ctrl.SaveBackupWithReady(context.Background(), nil, nil); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("nil req err = %v, want ErrInvalidRequest", err)
		}

		// Invalid compression level.
		badLevel := 10
		if _, err := ctrl.SaveBackupWithReady(context.Background(), &dto.FlashBackupRequest{
			DestinationDir:   destDir,
			CompressionLevel: &badLevel,
		}, nil); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("bad compression level err = %v, want ErrInvalidRequest", err)
		}

		// Pre-canceled context.
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := ctrl.SaveBackupWithReady(canceledCtx, &dto.FlashBackupRequest{
			DestinationDir: destDir,
		}, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled SaveBackup err = %v, want context.Canceled", err)
		}

		// Conflict when another backup holds the lock.
		ctrl.inFlight.Store(true)
		_, conflictErr := ctrl.SaveBackupWithReady(context.Background(), &dto.FlashBackupRequest{
			DestinationDir: destDir,
		}, nil)
		ctrl.inFlight.Store(false)
		if !errors.Is(conflictErr, ErrConflict) {
			t.Fatalf("in-flight SaveBackup err = %v, want ErrConflict", conflictErr)
		}

		// onReady returns error.
		readyErr := errors.New("save onReady failed")
		if _, err := ctrl.SaveBackupWithReady(context.Background(), &dto.FlashBackupRequest{
			DestinationDir: destDir,
		}, func() error {
			return readyErr
		}); !errors.Is(err, readyErr) {
			t.Fatalf("onReady SaveBackup err = %v, want %v", err, readyErr)
		}
	})

	t.Run("SaveBackupWithReady mountRoot missing and bootDir missing", func(t *testing.T) {
		ctrlBadMount := NewFlashBackupController(FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: filepath.Join(t.TempDir(), "missing-mnt"),
			StatfsFn:  fakeStatfsWithAvailable(10 * 1024 * 1024),
		})
		if _, err := ctrlBadMount.SaveBackup(context.Background(), &dto.FlashBackupRequest{
			DestinationDir: destDir,
		}); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("missing mountRoot err = %v, want ErrInvalidRequest", err)
		}

		ctrlBadBoot := NewFlashBackupController(FlashBackupOptions{
			BootDir:   filepath.Join(t.TempDir(), "missing-boot"),
			MountRoot: mntRoot,
			StatfsFn:  fakeStatfsWithAvailable(10 * 1024 * 1024),
		})
		if _, err := ctrlBadBoot.SaveBackup(context.Background(), &dto.FlashBackupRequest{
			DestinationDir: destDir,
		}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("missing bootDir err = %v, want ErrUnavailable", err)
		}
	})

	t.Run("SaveBackupWithReady read-only destination dir fails temp file creation", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 0500")
		}
		roDest := filepath.Join(mntRoot, "user", "ro-backups")
		if err := os.MkdirAll(roDest, 0o750); err != nil {
			t.Fatalf("mkdir roDest: %v", err)
		}
		if err := os.Chmod(roDest, 0o500); err != nil {
			t.Fatalf("chmod roDest: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDest, 0o750) })

		ctrl := NewFlashBackupController(FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
			StatfsFn:  fakeStatfsWithAvailable(10 * 1024 * 1024),
			Now:       func() time.Time { return fixedNow },
		})
		if _, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{
			DestinationDir: roDest,
		}); err == nil {
			t.Fatal("expected error saving into read-only destination dir")
		}
	})

	t.Run("SaveBackupWithReady fails cleanly on unreadable boot subdir, unreadable boot file, and rename collision", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 0000")
		}

		// 1. Unreadable subdirectory inside bootDir fails measureIncludedBootBytes / walkIncludedBootFiles.
		bootWithBadSub := t.TempDir()
		badSub := filepath.Join(bootWithBadSub, "restricted")
		if err := os.MkdirAll(badSub, 0o700); err != nil {
			t.Fatalf("mkdir badSub: %v", err)
		}
		if err := os.Chmod(badSub, 0o000); err != nil {
			t.Fatalf("chmod badSub: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(badSub, 0o700) })

		ctrlBadSub := NewFlashBackupController(FlashBackupOptions{
			BootDir:   bootWithBadSub,
			MountRoot: mntRoot,
			StatfsFn:  fakeStatfsWithAvailable(10 * 1024 * 1024),
		})
		if _, err := ctrlBadSub.SaveBackup(context.Background(), &dto.FlashBackupRequest{
			DestinationDir: destDir,
		}); err == nil {
			t.Fatal("expected error walking unreadable boot subdirectory")
		}

		// 2. Unreadable regular file inside bootDir passes Lstat in measureIncludedBootBytes,
		//    then fails writeZipFromRoot and triggers temp file cleanup.
		bootWithBadFile := t.TempDir()
		badFile := filepath.Join(bootWithBadFile, "secret.key")
		if err := os.WriteFile(badFile, []byte("secret"), 0o600); err != nil {
			t.Fatalf("write badFile: %v", err)
		}
		if err := os.Chmod(badFile, 0o000); err != nil {
			t.Fatalf("chmod badFile: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(badFile, 0o600) })

		cleanDest := filepath.Join(mntRoot, "user", "cleanup-check")
		if err := os.MkdirAll(cleanDest, 0o750); err != nil {
			t.Fatalf("mkdir cleanDest: %v", err)
		}
		ctrlBadFile := NewFlashBackupController(FlashBackupOptions{
			BootDir:   bootWithBadFile,
			MountRoot: mntRoot,
			StatfsFn:  fakeStatfsWithAvailable(10 * 1024 * 1024),
		})
		if _, err := ctrlBadFile.SaveBackup(context.Background(), &dto.FlashBackupRequest{
			DestinationDir: cleanDest,
		}); err == nil {
			t.Fatal("expected error archiving unreadable file")
		}
		entries, err := os.ReadDir(cleanDest)
		if err != nil {
			t.Fatalf("readdir cleanDest: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected temp file cleanup after writeZipFromRoot error, found %d entries", len(entries))
		}

		// 3. Existing directory at target filename is never overwritten; backup publishes to -2.zip instead.
		collideDest := filepath.Join(mntRoot, "user", "dir-collide")
		ctrlCollide := NewFlashBackupController(FlashBackupOptions{
			BootDir:   bootDir,
			MountRoot: mntRoot,
			StatfsFn:  fakeStatfsWithAvailable(10 * 1024 * 1024),
			Now:       func() time.Time { return fixedNow },
			SystemInfoFn: func() *dto.SystemInfo {
				return &dto.SystemInfo{Hostname: "Collide", Version: "7.2.0"}
			},
		})
		targetName := ctrlCollide.buildBackupFilename(fixedNow)
		if err := os.MkdirAll(filepath.Join(collideDest, targetName, "blocker"), 0o750); err != nil {
			t.Fatalf("mkdir collision target: %v", err)
		}
		respCollide, err := ctrlCollide.SaveBackup(context.Background(), &dto.FlashBackupRequest{
			DestinationDir: collideDest,
		})
		if err != nil {
			t.Fatalf("SaveBackup with occupied directory name should fall back to -2.zip, got err: %v", err)
		}
		wantSuffixed := strings.TrimSuffix(targetName, ".zip") + "-2.zip"
		if respCollide.Filename != wantSuffixed {
			t.Fatalf("respCollide.Filename = %q, want %q", respCollide.Filename, wantSuffixed)
		}
		if info, statErr := os.Stat(filepath.Join(collideDest, targetName, "blocker")); statErr != nil || !info.IsDir() {
			t.Fatalf("existing collision directory must remain untouched: err=%v", statErr)
		}
	})

	t.Run("addRegularFileToZip skips vanished files and symlinks directly", func(t *testing.T) {
		rootDir := t.TempDir()
		createTestFile(t, rootDir, "real.txt", []byte("ok"))
		if err := os.Symlink(filepath.Join(rootDir, "real.txt"), filepath.Join(rootDir, "sym.txt")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		root, err := os.OpenRoot(rootDir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		copyBuf := make([]byte, 1024)

		if err := addRegularFileToZip(context.Background(), root, zw, "vanished.txt", zip.Store, copyBuf); err != nil {
			t.Fatalf("vanished file should be skipped, got err: %v", err)
		}
		if err := addRegularFileToZip(context.Background(), root, zw, "sym.txt", zip.Store, copyBuf); err != nil {
			t.Fatalf("symlink should be skipped, got err: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("zw.Close: %v", err)
		}
		zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
		if err != nil {
			t.Fatalf("zip.NewReader: %v", err)
		}
		if len(zr.File) != 0 {
			t.Fatalf("expected 0 entries in zip, got %d", len(zr.File))
		}

		// CreateHeader error when given an unsupported compression method.
		var bufUnsupported bytes.Buffer
		zwUnsupported := zip.NewWriter(&bufUnsupported)
		if err := addRegularFileToZip(context.Background(), root, zwUnsupported, "real.txt", 999, copyBuf); !errors.Is(err, zip.ErrAlgorithm) {
			t.Fatalf("unsupported method err = %v, want zip.ErrAlgorithm", err)
		}
		_ = zwUnsupported.Close()

		// Non-ErrNotExist Lstat error when os.Root is closed.
		if err := root.Close(); err != nil {
			t.Fatalf("Close root: %v", err)
		}
		var buf2 bytes.Buffer
		zw2 := zip.NewWriter(&buf2)
		if err := addRegularFileToZip(context.Background(), root, zw2, "real.txt", zip.Store, copyBuf); err == nil {
			t.Fatal("expected lstat error on closed os.Root")
		}
		_ = zw2.Close()
	})

	t.Run("writeZipFromRoot rejects invalid flate level directly", func(t *testing.T) {
		root, err := os.OpenRoot(bootDir)
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer func() { _ = root.Close() }()

		ctrl := NewFlashBackupController(FlashBackupOptions{BootDir: bootDir})
		var buf bytes.Buffer
		if err := ctrl.writeZipFromRoot(context.Background(), root, &buf, 99); err == nil {
			t.Fatal("expected flate.NewWriter error for invalid compression level 99")
		}
	})

	t.Run("openAndPreflightBoot rejects execute-only (0100) boot dir", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 0100")
		}
		execOnlyBoot := filepath.Join(t.TempDir(), "exec-only-boot")
		if err := os.Mkdir(execOnlyBoot, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Chmod(execOnlyBoot, 0o100); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(execOnlyBoot, 0o700) })

		ctrl := NewFlashBackupController(FlashBackupOptions{BootDir: execOnlyBoot})
		if root, err := ctrl.openAndPreflightBoot(); !errors.Is(err, ErrUnavailable) {
			if root != nil {
				_ = root.Close()
			}
			t.Fatalf("openAndPreflightBoot(0100) err = %v, want ErrUnavailable", err)
		}
	})
}

type fakeFileInfo struct {
	mode os.FileMode
}

func (f fakeFileInfo) Name() string       { return "backup.tmp" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return false }
func (f fakeFileInfo) Sys() any           { return nil }

type fakeBackupPermFile struct {
	chmodErr error
	statErr  error
	mode     os.FileMode
}

func (f *fakeBackupPermFile) Chmod(os.FileMode) error {
	return f.chmodErr
}

func (f *fakeBackupPermFile) Stat() (os.FileInfo, error) {
	if f.statErr != nil {
		return nil, f.statErr
	}
	return fakeFileInfo{mode: f.mode}, nil
}

func TestFlashBackupSaveEnforcesPrivatePermissionsBeforeWriting(t *testing.T) {
	bootDir := t.TempDir()
	createTestFile(t, bootDir, "config/shadow", []byte("SUPER_SECRET_BOOT_DATA"))

	mntRoot := t.TempDir()
	destDir := filepath.Join(mntRoot, "user", "perm-test")
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}

	cases := []struct {
		name      string
		fakeFile  *fakeBackupPermFile
		wantSub   string
		wantError error
	}{
		{
			name:      "effective mode 0644 rejected before writing bytes",
			fakeFile:  &fakeBackupPermFile{mode: 0o644},
			wantSub:   "0644",
			wantError: ErrInvalidRequest,
		},
		{
			name:      "effective mode 0777 rejected before writing bytes",
			fakeFile:  &fakeBackupPermFile{mode: 0o777},
			wantSub:   "0777",
			wantError: ErrInvalidRequest,
		},
		{
			name:      "chmod ENOTSUP rejected before writing bytes",
			fakeFile:  &fakeBackupPermFile{chmodErr: syscall.ENOTSUP, mode: 0o600},
			wantSub:   "cannot enforce private 0600 permissions",
			wantError: ErrInvalidRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := NewFlashBackupController(FlashBackupOptions{
				BootDir:   bootDir,
				MountRoot: mntRoot,
				StatfsFn:  fakeStatfsWithAvailable(10 * 1024 * 1024),
			})
			var bytesWrittenAtPermCheck int64 = -1
			ctrl.privatePermsFn = func(f *os.File, dest string) error {
				fi, err := f.Stat()
				if err != nil {
					return err
				}
				bytesWrittenAtPermCheck = fi.Size()
				return enforcePrivateBackupPermsFile(tc.fakeFile, dest)
			}

			_, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{
				DestinationDir: destDir,
			})
			if !errors.Is(err, tc.wantError) {
				t.Fatalf("SaveBackup err = %v, want %v", err, tc.wantError)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("SaveBackup err = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if bytesWrittenAtPermCheck != 0 {
				t.Fatalf("temp file size during permission check = %d, want 0 (must check before writing /boot bytes)", bytesWrittenAtPermCheck)
			}
			entries, err := os.ReadDir(destDir)
			if err != nil {
				t.Fatalf("readdir destDir: %v", err)
			}
			if len(entries) != 0 {
				t.Fatalf("expected temp file cleanup after permission failure, found %d entries", len(entries))
			}
		})
	}
}

func TestFlashBackupSaveNeverOverwritesExistingBackups(t *testing.T) {
	bootDir := t.TempDir()
	mntRoot := t.TempDir()
	destDir := filepath.Join(mntRoot, "user", "no-overwrite")
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		t.Fatalf("mkdir destDir: %v", err)
	}

	fixedNow := time.Date(2026, 12, 29, 21, 0, 0, 0, time.UTC)
	ctrl := NewFlashBackupController(FlashBackupOptions{
		BootDir:   bootDir,
		MountRoot: mntRoot,
		StatfsFn:  fakeStatfsWithAvailable(100 * 1024 * 1024),
		Now:       func() time.Time { return fixedNow },
		SystemInfoFn: func() *dto.SystemInfo {
			return &dto.SystemInfo{Hostname: "Tower", Version: "7.2.0"}
		},
	})

	// 1. First backup in the frozen UTC second.
	createTestFile(t, bootDir, "config/ident.cfg", []byte("FIRST_ARCHIVE_PAYLOAD"))
	resp1, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{DestinationDir: destDir})
	if err != nil {
		t.Fatalf("first SaveBackup failed: %v", err)
	}
	want1 := "tower-v7-2-0-boot-backup-20261229-210000.zip"
	if resp1.Filename != want1 {
		t.Fatalf("first Filename = %q, want %q", resp1.Filename, want1)
	}

	// 2. Second backup in the exact same UTC second gets -2.zip without overwriting first.
	createTestFile(t, bootDir, "config/ident.cfg", []byte("SECOND_ARCHIVE_PAYLOAD"))
	resp2, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{DestinationDir: destDir})
	if err != nil {
		t.Fatalf("second SaveBackup failed: %v", err)
	}
	want2 := "tower-v7-2-0-boot-backup-20261229-210000-2.zip"
	if resp2.Filename != want2 {
		t.Fatalf("second Filename = %q, want %q", resp2.Filename, want2)
	}
	if resp2.Path == resp1.Path {
		t.Fatalf("second Path %q collided with first Path", resp2.Path)
	}

	// 3. Third backup in the exact same UTC second gets -3.zip.
	createTestFile(t, bootDir, "config/ident.cfg", []byte("THIRD_ARCHIVE_PAYLOAD"))
	resp3, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{DestinationDir: destDir})
	if err != nil {
		t.Fatalf("third SaveBackup failed: %v", err)
	}
	want3 := "tower-v7-2-0-boot-backup-20261229-210000-3.zip"
	if resp3.Filename != want3 {
		t.Fatalf("third Filename = %q, want %q", resp3.Filename, want3)
	}

	// Verify all three archives exist intact with distinct expected payloads and matching SHA-256 digests.
	for _, tc := range []struct {
		resp        *dto.FlashBackupResponse
		wantPayload string
	}{
		{resp1, "FIRST_ARCHIVE_PAYLOAD"},
		{resp2, "SECOND_ARCHIVE_PAYLOAD"},
		{resp3, "THIRD_ARCHIVE_PAYLOAD"},
	} {
		raw, err := os.ReadFile(tc.resp.Path)
		if err != nil {
			t.Fatalf("read %s: %v", tc.resp.Path, err)
		}
		sum := sha256.Sum256(raw)
		if gotSHA := hex.EncodeToString(sum[:]); gotSHA != tc.resp.SHA256 {
			t.Errorf("%s sha256 = %q, want %q", tc.resp.Filename, gotSHA, tc.resp.SHA256)
		}
		entries := readZipEntries(t, raw)
		if got := string(entries["config/ident.cfg"]); got != tc.wantPayload {
			t.Errorf("%s config/ident.cfg = %q, want %q (archive overwritten!)", tc.resp.Filename, got, tc.wantPayload)
		}
	}

	// 4. Exhaust all 100 collision slots -> returns ErrConflict and deletes temp file without touching existing files.
	exhaustDest := filepath.Join(mntRoot, "user", "exhaust-slots")
	if err := os.MkdirAll(exhaustDest, 0o750); err != nil {
		t.Fatalf("mkdir exhaustDest: %v", err)
	}
	for attempt := range maxBackupPublishAttempts {
		name := backupCandidateFilename(want1, attempt)
		if err := os.WriteFile(filepath.Join(exhaustDest, name), []byte("existing-"+name), 0o600); err != nil {
			t.Fatalf("seed collision slot %s: %v", name, err)
		}
	}
	if _, err := ctrl.SaveBackup(context.Background(), &dto.FlashBackupRequest{DestinationDir: exhaustDest}); !errors.Is(err, ErrConflict) {
		t.Fatalf("exhausted collision slots err = %v, want ErrConflict", err)
	}
	entries, err := os.ReadDir(exhaustDest)
	if err != nil {
		t.Fatalf("readdir exhaustDest: %v", err)
	}
	if len(entries) != maxBackupPublishAttempts {
		t.Fatalf("expected exactly %d files (no leaked temp files), got %d", maxBackupPublishAttempts, len(entries))
	}
	gotFirst, err := os.ReadFile(filepath.Join(exhaustDest, want1))
	if err != nil || string(gotFirst) != "existing-"+want1 {
		t.Fatalf("existing archive %s was modified: got=%q err=%v", want1, string(gotFirst), err)
	}
}

type fakePublishRoot struct {
	linkFn   func(oldname, newname string) error
	removeFn func(name string) error
	lstatFn  func(name string) (os.FileInfo, error)
	renameFn func(oldname, newname string) error
}

func (f *fakePublishRoot) Link(oldname, newname string) error     { return f.linkFn(oldname, newname) }
func (f *fakePublishRoot) Remove(name string) error               { return f.removeFn(name) }
func (f *fakePublishRoot) Lstat(name string) (os.FileInfo, error) { return f.lstatFn(name) }
func (f *fakePublishRoot) Rename(oldname, newname string) error   { return f.renameFn(oldname, newname) }

func TestPublishBackupArchiveHardlinkFallbackAndErrors(t *testing.T) {
	desired := "tower-v7-2-0-boot-backup-20261229-210000.zip"
	wantSecond := "tower-v7-2-0-boot-backup-20261229-210000-2.zip"

	for _, linkErr := range []error{syscall.ENOTSUP, syscall.ENOSYS, syscall.EPERM, syscall.EXDEV} {
		t.Run("hardlink unsupported fallback "+linkErr.Error(), func(t *testing.T) {
			var renamedTo string
			root := &fakePublishRoot{
				linkFn:   func(_, _ string) error { return linkErr },
				removeFn: func(_ string) error { return nil },
				lstatFn: func(name string) (os.FileInfo, error) {
					if name == desired {
						return fakeFileInfo{mode: 0o600}, nil // first slot occupied
					}
					return nil, os.ErrNotExist
				},
				renameFn: func(_, newname string) error {
					renamedTo = newname
					return nil
				},
			}
			got, err := publishBackupArchiveRoot(root, ".tmp", desired)
			if err != nil {
				t.Fatalf("publishBackupArchiveRoot fallback failed: %v", err)
			}
			if got != wantSecond || renamedTo != wantSecond {
				t.Fatalf("got=%q renamedTo=%q, want %q", got, renamedTo, wantSecond)
			}
		})
	}

	t.Run("hardlink unsupported lstat error propagates", func(t *testing.T) {
		lstatErr := syscall.EIO
		root := &fakePublishRoot{
			linkFn:   func(_, _ string) error { return syscall.ENOTSUP },
			removeFn: func(_ string) error { return nil },
			lstatFn:  func(_ string) (os.FileInfo, error) { return nil, lstatErr },
			renameFn: func(_, _ string) error { return nil },
		}
		if _, err := publishBackupArchiveRoot(root, ".tmp", desired); !errors.Is(err, lstatErr) {
			t.Fatalf("got err %v, want %v", err, lstatErr)
		}
	})

	t.Run("hardlink unsupported rename error propagates", func(t *testing.T) {
		renameErr := syscall.ENOSPC
		root := &fakePublishRoot{
			linkFn:   func(_, _ string) error { return syscall.ENOTSUP },
			removeFn: func(_ string) error { return nil },
			lstatFn:  func(_ string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			renameFn: func(_, _ string) error { return renameErr },
		}
		if _, err := publishBackupArchiveRoot(root, ".tmp", desired); !errors.Is(err, renameErr) {
			t.Fatalf("got err %v, want %v", err, renameErr)
		}
	})

	t.Run("unexpected link error propagates immediately", func(t *testing.T) {
		ioErr := syscall.EIO
		root := &fakePublishRoot{
			linkFn:   func(_, _ string) error { return ioErr },
			removeFn: func(_ string) error { return nil },
			lstatFn:  func(_ string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			renameFn: func(_, _ string) error { return nil },
		}
		if _, err := publishBackupArchiveRoot(root, ".tmp", desired); !errors.Is(err, ioErr) {
			t.Fatalf("got err %v, want %v", err, ioErr)
		}
	})
}
