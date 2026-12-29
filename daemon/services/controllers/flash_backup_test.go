package controllers

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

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
