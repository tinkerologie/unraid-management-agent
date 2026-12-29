package lib

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReadBoundedRegularFile(t *testing.T) {
	t.Run("reads regular file within and at exact limit, rejects limit+1", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "attr")
		if err := os.WriteFile(path, []byte("0x10de\n"), 0o600); err != nil {
			t.Fatalf("write attr: %v", err)
		}

		got, err := ReadBoundedRegularFile(path, 64)
		if err != nil {
			t.Fatalf("ReadBoundedRegularFile within limit error = %v", err)
		}
		if string(got) != "0x10de\n" {
			t.Errorf("got %q, want %q", string(got), "0x10de\n")
		}

		gotExact, err := ReadBoundedRegularFile(path, int64(len("0x10de\n")))
		if err != nil {
			t.Fatalf("ReadBoundedRegularFile at exact limit error = %v", err)
		}
		if string(gotExact) != "0x10de\n" {
			t.Errorf("got %q, want %q", string(gotExact), "0x10de\n")
		}

		if _, err := ReadBoundedRegularFile(path, int64(len("0x10de\n")-1)); err == nil {
			t.Fatal("expected error when file exceeds maxBytes")
		}
	})

	t.Run("allows symlinked parent directory when leaf is regular file", func(t *testing.T) {
		dir := t.TempDir()
		realDev := filepath.Join(dir, "devices", "0000:01:00.0")
		if err := os.MkdirAll(realDev, 0o750); err != nil {
			t.Fatalf("mkdir realDev: %v", err)
		}
		if err := os.WriteFile(filepath.Join(realDev, "vendor"), []byte("0x10de\n"), 0o600); err != nil {
			t.Fatalf("write vendor: %v", err)
		}

		busDir := filepath.Join(dir, "bus", "pci", "devices")
		if err := os.MkdirAll(busDir, 0o750); err != nil {
			t.Fatalf("mkdir busDir: %v", err)
		}
		linkDev := filepath.Join(busDir, "0000:01:00.0")
		if err := os.Symlink(realDev, linkDev); err != nil {
			t.Fatalf("symlink dev dir: %v", err)
		}

		got, err := ReadBoundedRegularFile(filepath.Join(linkDev, "vendor"), 4096)
		if err != nil {
			t.Fatalf("ReadBoundedRegularFile via symlinked parent error = %v", err)
		}
		if string(got) != "0x10de\n" {
			t.Errorf("got %q, want %q", string(got), "0x10de\n")
		}
	})

	t.Run("rejects leaf symlink atomically via O_NOFOLLOW", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real.cfg")
		if err := os.WriteFile(target, []byte("BIND=0000:01:00.0\n"), 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		link := filepath.Join(dir, "link.cfg")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		if _, err := ReadBoundedRegularFile(link, 4096); err == nil {
			t.Fatal("expected error reading leaf symlink, got nil")
		}
	})

	t.Run("rejects FIFO without blocking", func(t *testing.T) {
		fifoPath := filepath.Join(t.TempDir(), "test.fifo")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			_, err := ReadBoundedRegularFile(fifoPath, 4096)
			done <- err
		}()

		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected error reading FIFO, got nil")
			}
		case <-time.After(time.Second):
			t.Fatal("ReadBoundedRegularFile blocked on FIFO")
		}
	})

	t.Run("rejects directory, missing file, and negative maxBytes", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := ReadBoundedRegularFile(dir, 4096); err == nil {
			t.Fatal("expected error reading directory, got nil")
		}

		_, err := ReadBoundedRegularFile(filepath.Join(dir, "does-not-exist"), 4096)
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing file err = %v, want os.ErrNotExist", err)
		}

		if _, err := ReadBoundedRegularFile(filepath.Join(dir, "any"), -1); err == nil {
			t.Fatal("expected error for negative maxBytes, got nil")
		}
	})
}
