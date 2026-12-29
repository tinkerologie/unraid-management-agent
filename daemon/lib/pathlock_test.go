package lib

import (
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConfigFileLockKey(t *testing.T) {
	dir := t.TempDir()
	upper := filepath.Join(dir, "Config", "Ident.cfg")
	lower := filepath.Join(dir, "config", "ident.cfg")
	unclean := filepath.Join(dir, "config", "sub", "..", "ident.cfg")

	kUpper := ConfigFileLockKey(upper)
	kLower := ConfigFileLockKey(lower)
	kUnclean := ConfigFileLockKey(unclean)

	if kUpper != kLower {
		t.Errorf("case-equivalent keys differ: %q vs %q", kUpper, kLower)
	}
	if kLower != kUnclean {
		t.Errorf("unclean path key differs: %q vs %q", kLower, kUnclean)
	}
}

func TestLockConfigFilePath_MutualExclusionAndCleanup(t *testing.T) {
	dir := t.TempDir()
	upper := filepath.Join(dir, "Ident.cfg")
	lower := filepath.Join(dir, "ident.cfg")

	unlockUpper := LockConfigFilePath(upper)
	acquiredLower := make(chan struct{})
	doneLower := make(chan struct{})
	go func() {
		defer close(doneLower)
		unlockLower := LockConfigFilePath(lower)
		close(acquiredLower)
		unlockLower()
	}()

	select {
	case <-acquiredLower:
		t.Fatal("case-equivalent path acquired lock while lock was still held")
	case <-time.After(30 * time.Millisecond):
	}

	unlockUpper()

	select {
	case <-doneLower:
	case <-time.After(2 * time.Second):
		t.Fatal("second waiter did not acquire lock after unlock")
	}

	key := ConfigFileLockKey(lower)
	configFileLocksMu.Lock()
	_, exists := configFileLocks[key]
	configFileLocksMu.Unlock()
	if exists {
		t.Fatalf("expected idle lock entry for %q to be deleted after all unlocks", key)
	}
}

func TestLockConfigFilePath_IndependentPathsDoNotBlock(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "ident.cfg")
	pathB := filepath.Join(dir, "disk.cfg")

	unlockA := LockConfigFilePath(pathA)
	defer unlockA()

	acquiredB := make(chan struct{})
	go func() {
		unlockB := LockConfigFilePath(pathB)
		close(acquiredB)
		unlockB()
	}()

	select {
	case <-acquiredB:
	case <-time.After(1 * time.Second):
		t.Fatal("independent path blocked on unrelated path lock")
	}
}

func TestLockConfigFilePath_ConcurrentStress(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "ident.cfg")
	p2 := filepath.Join(dir, "IDENT.CFG")

	var active atomic.Int32
	var maxActive atomic.Int32

	const workers = 12
	const iters = 15
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			target := p1
			if id%2 == 1 {
				target = p2
			}
			for range iters {
				unlock := LockConfigFilePath(target)
				cur := active.Add(1)
				for {
					prev := maxActive.Load()
					if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				active.Add(-1)
				unlock()
			}
		}(w)
	}
	wg.Wait()

	if got := maxActive.Load(); got != 1 {
		t.Fatalf("max concurrent holders = %d, want 1", got)
	}

	key := ConfigFileLockKey(p1)
	configFileLocksMu.Lock()
	_, exists := configFileLocks[key]
	configFileLocksMu.Unlock()
	if exists {
		t.Fatalf("expected lock map entry for %q to be cleaned up after stress test", key)
	}
}
