//go:build darwin || linux

package lib

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// writeProcStat writes a fake /proc/<pid>/stat with the given state and group.
func writeProcStat(t *testing.T, root string, pid int, state string, pgid int) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	stat := strconv.Itoa(pid) + " (odd) name) " + state + " 1 " + strconv.Itoa(pgid) + " 0 0 -1\n"
	if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestGroupFreezerInspectsOnlyOnceMembersAreStopped(t *testing.T) {
	root := t.TempDir()
	writeProcStat(t, root, 100, "S", 100)
	writeProcStat(t, root, 101, "R", 100)
	writeProcStat(t, root, 102, "Z", 100)
	writeProcStat(t, root, 200, "R", 200) // another group keeps running
	if err := os.WriteFile(filepath.Join(root, "uptime"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Unparseable or vanished members are ignored.
	for pid, stat := range map[string]string{"300": "garbage", "301": "301 (short) R 1", "302": "302 (x) R 1 notanumber"} {
		if err := os.MkdirAll(filepath.Join(root, pid), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, pid, "stat"), []byte(stat), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "303"), 0o750); err != nil {
		t.Fatal(err)
	}
	stops := 0
	stop := func() error {
		stops++
		switch stops {
		case 2:
			writeProcStat(t, root, 100, "T", 100)
		case 3:
			// A child forked before the stop is stopped by the re-sent signal.
			writeProcStat(t, root, 101, "t", 100)
			writeProcStat(t, root, 103, "T", 100)
		}
		return nil
	}
	inspected := 0
	f := groupFreezer{procRoot: root, limit: 5 * time.Second, poll: time.Millisecond}
	f.freeze(100, stop, func(pgid int) {
		inspected++
		if pgid != 100 || stops != 3 {
			t.Errorf("inspect(%d) after %d stops, want group 100 after 3", pgid, stops)
		}
	})
	if inspected != 1 {
		t.Fatalf("inspect ran %d times", inspected)
	}
}

func TestGroupFreezerHonoursBound(t *testing.T) {
	root := t.TempDir()
	writeProcStat(t, root, 100, "R", 100)
	inspected := false
	f := groupFreezer{procRoot: root, limit: 40 * time.Millisecond, poll: 2 * time.Millisecond}
	start := time.Now()
	f.freeze(100, func() error { return nil }, func(int) { inspected = true })
	elapsed := time.Since(start)
	if !inspected {
		t.Fatal("inspect skipped after the bound expired")
	}
	if elapsed < 40*time.Millisecond || elapsed > time.Second {
		t.Fatalf("freeze took %v, want the 40ms bound", elapsed)
	}
}

func TestGroupFreezerWithoutProcInspectsAtOnce(t *testing.T) {
	stops := 0
	inspected := false
	f := groupFreezer{procRoot: filepath.Join(t.TempDir(), "missing"), limit: 5 * time.Second, poll: time.Millisecond}
	f.freeze(100, func() error { stops++; return nil }, func(int) { inspected = true })
	if stops != 1 || !inspected {
		t.Fatalf("stops=%d inspected=%v, want one stop and an inspection", stops, inspected)
	}
}

func TestGroupFreezerSkipsInspectWhenStopFails(t *testing.T) {
	f := groupFreezer{procRoot: t.TempDir(), limit: time.Second, poll: time.Millisecond}
	f.freeze(100, func() error { return errors.New("no such process") }, func(int) {
		t.Fatal("inspect ran for a group that could not be stopped")
	})
}

func TestGroupFreezerStopsWhenResentSignalFails(t *testing.T) {
	root := t.TempDir()
	writeProcStat(t, root, 100, "R", 100)
	stops := 0
	inspected := false
	f := groupFreezer{procRoot: root, limit: 5 * time.Second, poll: time.Millisecond}
	f.freeze(100, func() error {
		stops++
		if stops > 1 {
			return errors.New("no such process")
		}
		return nil
	}, func(int) { inspected = true })
	if stops != 2 || !inspected {
		t.Fatalf("stops=%d inspected=%v, want inspection after the group vanished", stops, inspected)
	}
}
