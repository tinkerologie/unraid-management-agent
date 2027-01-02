package controllers

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

type fakeTuningKernel struct {
	mu              sync.Mutex
	turboAvailable  bool
	turboVendor     string
	turboEnabled    bool
	sysctls         map[string]int
	writeLog        []string
	failTurboWrite  error
	failSysctlRead  map[string]error
	failSysctlWrite map[string]error
	checkInvariant  bool
	invariantErrors []string
}

func newFakeTuningKernel() *fakeTuningKernel {
	return &fakeTuningKernel{
		turboAvailable: true,
		turboVendor:    "intel",
		turboEnabled:   true,
		sysctls: map[string]int{
			sysctlDirtyBackgroundRatio: 10,
			sysctlDirtyRatio:           20,
			sysctlDirtyWritebackCenti:  500,
			sysctlDirtyExpireCenti:     3000,
			sysctlInotifyMaxWatches:    524288,
			sysctlInotifyMaxInstances:  128,
			sysctlInotifyMaxEvents:     16384,
		},
		failSysctlRead:  make(map[string]error),
		failSysctlWrite: make(map[string]error),
		checkInvariant:  true,
	}
}

func (k *fakeTuningKernel) controller() *TuningController {
	c := NewTuningController()
	c.readTurboBoost = k.readTurboBoost
	c.writeTurboBoost = k.writeTurboBoost
	c.readSysctlInt = k.readSysctlInt
	c.writeSysctl = k.writeSysctl
	return c
}

func (k *fakeTuningKernel) readTurboBoost() lib.TurboBoostStatus {
	k.mu.Lock()
	defer k.mu.Unlock()
	return lib.TurboBoostStatus{
		Available: k.turboAvailable,
		Enabled:   k.turboEnabled,
		Vendor:    k.turboVendor,
	}
}

func (k *fakeTuningKernel) writeTurboBoost(enabled bool) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.failTurboWrite != nil {
		return k.failTurboWrite
	}
	k.turboEnabled = enabled
	k.writeLog = append(k.writeLog, fmt.Sprintf("turbo=%v", enabled))
	return nil
}

func (k *fakeTuningKernel) readSysctlInt(key string) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.failSysctlRead[key]; err != nil {
		return 0, err
	}
	val, ok := k.sysctls[key]
	if !ok {
		return 0, fmt.Errorf("missing sysctl %s", key)
	}
	return val, nil
}

func (k *fakeTuningKernel) writeSysctl(key, value string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.failSysctlWrite[key]; err != nil {
		return err
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return err
	}
	k.sysctls[key] = n
	k.writeLog = append(k.writeLog, fmt.Sprintf("%s=%d", key, n))
	if k.checkInvariant && (key == sysctlDirtyBackgroundRatio || key == sysctlDirtyRatio) {
		if k.sysctls[sysctlDirtyBackgroundRatio] > k.sysctls[sysctlDirtyRatio] {
			k.invariantErrors = append(k.invariantErrors,
				fmt.Sprintf("invariant violated after %s=%d: bg=%d > ratio=%d",
					key, n, k.sysctls[sysctlDirtyBackgroundRatio], k.sysctls[sysctlDirtyRatio]))
		}
	}
	return nil
}

func (k *fakeTuningKernel) writes() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	cp := make([]string, len(k.writeLog))
	copy(cp, k.writeLog)
	return cp
}

func (k *fakeTuningKernel) resetLog() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.writeLog = nil
}

func TestTuningController_SetDiskCache_Validation(t *testing.T) {
	k := newFakeTuningKernel()
	c := k.controller()

	tests := []struct {
		name           string
		bgRatio, ratio int
		writebackCenti int
		expireCenti    int
		wantErr        bool
		errContains    string
	}{
		{"valid defaults", 10, 20, 500, 3000, false, ""},
		{"valid equal ratios", 50, 50, 500, 3000, false, ""},
		{"valid zeros", 0, 0, 0, 0, false, ""},
		{"bg_ratio > ratio", 30, 20, 500, 3000, true, "must not exceed"},
		{"bg_ratio negative", -1, 20, 500, 3000, true, "must be 0-100"},
		{"bg_ratio over 100", 101, 20, 500, 3000, true, "must be 0-100"},
		{"ratio negative", 10, -1, 500, 3000, true, "must be 0-100"},
		{"ratio over 100", 10, 101, 500, 3000, true, "must be 0-100"},
		{"writeback negative", 10, 20, -1, 3000, true, "must be non-negative"},
		{"expire negative", 10, 20, 500, -1, true, "must be non-negative"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := c.SetDiskCache(tt.bgRatio, tt.ratio, tt.writebackCenti, tt.expireCenti)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
					return
				}
				if tt.errContains != "" && !containsStr(err.Error(), tt.errContains) {
					t.Errorf("error %q should contain %q", err.Error(), tt.errContains)
				}
			} else if err != nil {
				t.Errorf("unexpected error for valid input: %v", err)
			}
		})
	}
	if len(k.invariantErrors) > 0 {
		t.Fatalf("dirty ratio invariant violated: %v", k.invariantErrors)
	}
}

func TestTuningController_SetInotifyLimits_Validation(t *testing.T) {
	k := newFakeTuningKernel()
	c := k.controller()

	tests := []struct {
		name        string
		watches     int
		instances   int
		events      int
		wantErr     bool
		errContains string
	}{
		{"valid defaults", 524288, 128, 16384, false, ""},
		{"valid minimums", 1, 1, 1, false, ""},
		{"watches zero", 0, 128, 16384, true, "must be positive"},
		{"watches negative", -1, 128, 16384, true, "must be positive"},
		{"instances zero", 524288, 0, 16384, true, "must be positive"},
		{"instances negative", 524288, -1, 16384, true, "must be positive"},
		{"events zero", 524288, 128, 0, true, "must be positive"},
		{"events negative", 524288, 128, -1, true, "must be positive"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := c.SetInotifyLimits(tt.watches, tt.instances, tt.events)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
					return
				}
				if tt.errContains != "" && !containsStr(err.Error(), tt.errContains) {
					t.Errorf("error %q should contain %q", err.Error(), tt.errContains)
				}
			} else if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestTuningController_SetTurboBoost_NotAvailable(t *testing.T) {
	c := NewTuningController()
	// Without calling Initialize(), turboAvailable is false
	err := c.SetTurboBoost(true)
	if err == nil {
		t.Fatal("expected error when turbo not available")
	}
	if !containsStr(err.Error(), "not available") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestNewTuningController(t *testing.T) {
	c := NewTuningController()
	if c == nil {
		t.Fatal("NewTuningController returned nil")
	}
	if c.turboAvailable {
		t.Error("turboAvailable should be false before Initialize()")
	}
}

func TestTuningController_ShutdownUntouchedPerformsZeroWrites(t *testing.T) {
	k := newFakeTuningKernel()
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	c.Shutdown()

	if writes := k.writes(); len(writes) != 0 {
		t.Fatalf("Shutdown() wrote %v on untouched controller, want zero writes", writes)
	}
}

func TestTuningController_ExternalChangesWithoutAgentWriteArePreserved(t *testing.T) {
	k := newFakeTuningKernel()
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	// Simulate external tools (e.g. Tips and Tweaks, sysctl) changing values while agent runs.
	k.turboEnabled = false
	k.sysctls[sysctlDirtyBackgroundRatio] = 5
	k.sysctls[sysctlDirtyRatio] = 40
	k.sysctls[sysctlDirtyWritebackCenti] = 1500
	k.sysctls[sysctlDirtyExpireCenti] = 6000
	k.sysctls[sysctlInotifyMaxWatches] = 1048576
	k.sysctls[sysctlInotifyMaxInstances] = 1024
	k.sysctls[sysctlInotifyMaxEvents] = 32768

	c.Shutdown()

	if writes := k.writes(); len(writes) != 0 {
		t.Fatalf("Shutdown() wrote %v when agent made no writes, want zero writes", writes)
	}
	if k.turboEnabled != false {
		t.Errorf("turboEnabled = %v, want false", k.turboEnabled)
	}
	if k.sysctls[sysctlInotifyMaxInstances] != 1024 {
		t.Errorf("max_user_instances = %d, want 1024", k.sysctls[sysctlInotifyMaxInstances])
	}
	if k.sysctls[sysctlDirtyRatio] != 40 {
		t.Errorf("dirty_ratio = %d, want 40", k.sysctls[sysctlDirtyRatio])
	}
}

func TestTuningController_AgentWritesRestoredOnShutdown(t *testing.T) {
	k := newFakeTuningKernel()
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	// External change BEFORE agent writes: lazy capture must record these values as originals.
	k.turboEnabled = false
	k.sysctls[sysctlDirtyBackgroundRatio] = 20
	k.sysctls[sysctlDirtyRatio] = 40
	k.sysctls[sysctlDirtyWritebackCenti] = 750
	k.sysctls[sysctlDirtyExpireCenti] = 4500
	k.sysctls[sysctlInotifyMaxWatches] = 600000
	k.sysctls[sysctlInotifyMaxInstances] = 512
	k.sysctls[sysctlInotifyMaxEvents] = 24576

	if err := c.SetTurboBoost(true); err != nil {
		t.Fatalf("SetTurboBoost() error = %v", err)
	}
	// Lower bg and ratio below original bg (20 > 10) to exercise ratio-first restore ordering.
	if err := c.SetDiskCache(5, 10, 200, 1000); err != nil {
		t.Fatalf("SetDiskCache() error = %v", err)
	}
	if err := c.SetInotifyLimits(700000, 256, 32768); err != nil {
		t.Fatalf("SetInotifyLimits() error = %v", err)
	}

	k.resetLog()
	c.Shutdown()

	if len(k.invariantErrors) > 0 {
		t.Fatalf("dirty ratio invariant violated: %v", k.invariantErrors)
	}
	if k.turboEnabled != false {
		t.Errorf("turboEnabled = %v, want false (pre-mutation original)", k.turboEnabled)
	}
	wantSysctls := map[string]int{
		sysctlDirtyBackgroundRatio: 20,
		sysctlDirtyRatio:           40,
		sysctlDirtyWritebackCenti:  750,
		sysctlDirtyExpireCenti:     4500,
		sysctlInotifyMaxWatches:    600000,
		sysctlInotifyMaxInstances:  512,
		sysctlInotifyMaxEvents:     24576,
	}
	for key, want := range wantSysctls {
		if got := k.sysctls[key]; got != want {
			t.Errorf("%s = %d, want %d", key, got, want)
		}
	}

	// Second Shutdown must be a no-op.
	k.resetLog()
	c.Shutdown()
	if writes := k.writes(); len(writes) != 0 {
		t.Fatalf("second Shutdown() wrote %v, want zero writes", writes)
	}
}

func TestTuningController_ExternalChangeAfterAgentWriteSkipsRestore(t *testing.T) {
	k := newFakeTuningKernel()
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	if err := c.SetTurboBoost(false); err != nil {
		t.Fatalf("SetTurboBoost() error = %v", err)
	}
	if err := c.SetDiskCache(5, 15, 600, 4000); err != nil {
		t.Fatalf("SetDiskCache() error = %v", err)
	}
	if err := c.SetInotifyLimits(655360, 256, 32768); err != nil {
		t.Fatalf("SetInotifyLimits() error = %v", err)
	}

	// External actor overrides all agent-written values afterward.
	k.turboEnabled = true
	k.sysctls[sysctlDirtyBackgroundRatio] = 8
	k.sysctls[sysctlDirtyRatio] = 35
	k.sysctls[sysctlDirtyWritebackCenti] = 900
	k.sysctls[sysctlDirtyExpireCenti] = 5000
	k.sysctls[sysctlInotifyMaxWatches] = 999999
	k.sysctls[sysctlInotifyMaxInstances] = 1024
	k.sysctls[sysctlInotifyMaxEvents] = 65536

	k.resetLog()
	c.Shutdown()

	if writes := k.writes(); len(writes) != 0 {
		t.Fatalf("Shutdown() wrote %v despite external overrides, want zero writes", writes)
	}
	if k.sysctls[sysctlInotifyMaxInstances] != 1024 {
		t.Errorf("max_user_instances = %d, want 1024", k.sysctls[sysctlInotifyMaxInstances])
	}
}

func TestTuningController_PartialExternalChangeRestoresOnlyUntouchedSiblings(t *testing.T) {
	t.Run("inotify partial external change", func(t *testing.T) {
		k := newFakeTuningKernel()
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}
		if err := c.SetInotifyLimits(600000, 256, 32768); err != nil {
			t.Fatalf("SetInotifyLimits() error = %v", err)
		}

		// External tool updates only max_user_instances.
		k.sysctls[sysctlInotifyMaxInstances] = 2048

		k.resetLog()
		c.Shutdown()

		if k.sysctls[sysctlInotifyMaxWatches] != 524288 {
			t.Errorf("max_user_watches = %d, want 524288 (restored)", k.sysctls[sysctlInotifyMaxWatches])
		}
		if k.sysctls[sysctlInotifyMaxInstances] != 2048 {
			t.Errorf("max_user_instances = %d, want 2048 (preserved external)", k.sysctls[sysctlInotifyMaxInstances])
		}
		if k.sysctls[sysctlInotifyMaxEvents] != 16384 {
			t.Errorf("max_queued_events = %d, want 16384 (restored)", k.sysctls[sysctlInotifyMaxEvents])
		}
	})

	t.Run("disk cache external dirty_ratio higher allows bg restore", func(t *testing.T) {
		k := newFakeTuningKernel()
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}
		if err := c.SetDiskCache(5, 15, 600, 4000); err != nil {
			t.Fatalf("SetDiskCache() error = %v", err)
		}

		// External actor raises dirty_ratio to 30 and changes writeback to 900.
		k.sysctls[sysctlDirtyRatio] = 30
		k.sysctls[sysctlDirtyWritebackCenti] = 900

		k.resetLog()
		c.Shutdown()

		if len(k.invariantErrors) > 0 {
			t.Fatalf("invariant violated: %v", k.invariantErrors)
		}
		if k.sysctls[sysctlDirtyBackgroundRatio] != 10 {
			t.Errorf("dirty_background_ratio = %d, want 10 (restored)", k.sysctls[sysctlDirtyBackgroundRatio])
		}
		if k.sysctls[sysctlDirtyRatio] != 30 {
			t.Errorf("dirty_ratio = %d, want 30 (preserved external)", k.sysctls[sysctlDirtyRatio])
		}
		if k.sysctls[sysctlDirtyWritebackCenti] != 900 {
			t.Errorf("dirty_writeback_centisecs = %d, want 900 (preserved external)", k.sysctls[sysctlDirtyWritebackCenti])
		}
		if k.sysctls[sysctlDirtyExpireCenti] != 3000 {
			t.Errorf("dirty_expire_centisecs = %d, want 3000 (restored)", k.sysctls[sysctlDirtyExpireCenti])
		}
	})

	t.Run("disk cache external dirty_ratio lower blocks unsafe bg restore", func(t *testing.T) {
		k := newFakeTuningKernel()
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}
		// Original is bg=10, ratio=20. Agent sets bg=5, ratio=15.
		if err := c.SetDiskCache(5, 15, 600, 4000); err != nil {
			t.Fatalf("SetDiskCache() error = %v", err)
		}

		// External actor lowers dirty_ratio to 8 (< original bg=10).
		k.sysctls[sysctlDirtyRatio] = 8

		k.resetLog()
		c.Shutdown()

		if len(k.invariantErrors) > 0 {
			t.Fatalf("invariant violated: %v", k.invariantErrors)
		}
		// Restoring bg to 10 would violate bg <= ratio (10 <= 8), so bg must stay at 5.
		if k.sysctls[sysctlDirtyBackgroundRatio] != 5 {
			t.Errorf("dirty_background_ratio = %d, want 5 (skipped to preserve invariant)", k.sysctls[sysctlDirtyBackgroundRatio])
		}
		if k.sysctls[sysctlDirtyRatio] != 8 {
			t.Errorf("dirty_ratio = %d, want 8 (preserved external)", k.sysctls[sysctlDirtyRatio])
		}
		// Sibling writeback/expire still restored.
		if k.sysctls[sysctlDirtyWritebackCenti] != 500 || k.sysctls[sysctlDirtyExpireCenti] != 3000 {
			t.Errorf("siblings not restored: wb=%d exp=%d", k.sysctls[sysctlDirtyWritebackCenti], k.sysctls[sysctlDirtyExpireCenti])
		}
	})

	t.Run("disk cache external bg higher blocks unsafe ratio restore", func(t *testing.T) {
		k := newFakeTuningKernel()
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}
		// Original is bg=10, ratio=20. Agent raises to bg=25, ratio=50.
		if err := c.SetDiskCache(25, 50, 600, 4000); err != nil {
			t.Fatalf("SetDiskCache() error = %v", err)
		}

		// External actor changes bg to 30 (> original ratio=20).
		k.sysctls[sysctlDirtyBackgroundRatio] = 30

		k.resetLog()
		c.Shutdown()

		if len(k.invariantErrors) > 0 {
			t.Fatalf("invariant violated: %v", k.invariantErrors)
		}
		if k.sysctls[sysctlDirtyBackgroundRatio] != 30 {
			t.Errorf("dirty_background_ratio = %d, want 30 (preserved external)", k.sysctls[sysctlDirtyBackgroundRatio])
		}
		// Restoring ratio to 20 would violate 30 <= 20, so ratio must stay at 50.
		if k.sysctls[sysctlDirtyRatio] != 50 {
			t.Errorf("dirty_ratio = %d, want 50 (skipped to preserve invariant)", k.sysctls[sysctlDirtyRatio])
		}
	})

	t.Run("disk cache restore decreasing bg and ratio orders bg first", func(t *testing.T) {
		k := newFakeTuningKernel()
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}
		// Original bg=10, ratio=20. Agent raises to bg=30, ratio=50.
		if err := c.SetDiskCache(30, 50, 500, 3000); err != nil {
			t.Fatalf("SetDiskCache() error = %v", err)
		}

		k.resetLog()
		c.Shutdown()

		if len(k.invariantErrors) > 0 {
			t.Fatalf("invariant violated: %v", k.invariantErrors)
		}
		if k.sysctls[sysctlDirtyBackgroundRatio] != 10 || k.sysctls[sysctlDirtyRatio] != 20 {
			t.Errorf("got bg=%d ratio=%d, want 10/20",
				k.sysctls[sysctlDirtyBackgroundRatio], k.sysctls[sysctlDirtyRatio])
		}
	})

	t.Run("disk cache restore failure on first write does not violate invariant", func(t *testing.T) {
		k := newFakeTuningKernel()
		k.sysctls[sysctlDirtyBackgroundRatio] = 25
		k.sysctls[sysctlDirtyRatio] = 50
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}
		// Lower to bg=5, ratio=15 so restore needs dirty_ratio written first.
		if err := c.SetDiskCache(5, 15, 500, 3000); err != nil {
			t.Fatalf("SetDiskCache() error = %v", err)
		}

		// Fail dirty_ratio write during shutdown.
		k.failSysctlWrite[sysctlDirtyRatio] = errors.New("permission denied")
		k.resetLog()
		c.Shutdown()

		if len(k.invariantErrors) > 0 {
			t.Fatalf("invariant violated: %v", k.invariantErrors)
		}
		// bg must NOT be written to 25 while ratio is still 15.
		if k.sysctls[sysctlDirtyBackgroundRatio] != 5 {
			t.Errorf("dirty_background_ratio = %d, want 5", k.sysctls[sysctlDirtyBackgroundRatio])
		}
	})
}

func TestTuningController_FailedWritesAndMultipleSequentialWrites(t *testing.T) {
	t.Run("failed first write does not mark parameter owned", func(t *testing.T) {
		k := newFakeTuningKernel()
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}

		k.failTurboWrite = errors.New("io error")
		k.failSysctlWrite[sysctlInotifyMaxWatches] = errors.New("eperm")
		k.failSysctlWrite[sysctlDirtyBackgroundRatio] = errors.New("eperm")

		if err := c.SetTurboBoost(false); err == nil {
			t.Fatal("expected turbo write error")
		}
		if err := c.SetInotifyLimits(600000, 256, 32768); err == nil {
			t.Fatal("expected inotify write error")
		}
		if err := c.SetDiskCache(5, 15, 600, 4000); err == nil {
			t.Fatal("expected disk cache write error")
		}

		// Clear failures and mutate externally; Shutdown must perform zero writes.
		k.failTurboWrite = nil
		delete(k.failSysctlWrite, sysctlInotifyMaxWatches)
		delete(k.failSysctlWrite, sysctlDirtyBackgroundRatio)
		k.turboEnabled = false
		k.sysctls[sysctlInotifyMaxWatches] = 777777

		k.resetLog()
		c.Shutdown()
		if writes := k.writes(); len(writes) != 0 {
			t.Fatalf("Shutdown() wrote %v after failed writes, want zero writes", writes)
		}
	})

	t.Run("partial write failure only tracks succeeded keys", func(t *testing.T) {
		k := newFakeTuningKernel()
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}

		// Watches succeeds, instances fails.
		k.failSysctlWrite[sysctlInotifyMaxInstances] = errors.New("eperm")
		if err := c.SetInotifyLimits(600000, 256, 32768); err == nil {
			t.Fatal("expected partial inotify error")
		}
		delete(k.failSysctlWrite, sysctlInotifyMaxInstances)

		// External actor changes instances and events (which never succeeded).
		k.sysctls[sysctlInotifyMaxInstances] = 999
		k.sysctls[sysctlInotifyMaxEvents] = 33333

		k.resetLog()
		c.Shutdown()

		if k.sysctls[sysctlInotifyMaxWatches] != 524288 {
			t.Errorf("max_user_watches = %d, want 524288 (restored)", k.sysctls[sysctlInotifyMaxWatches])
		}
		if k.sysctls[sysctlInotifyMaxInstances] != 999 {
			t.Errorf("max_user_instances = %d, want 999 (untouched)", k.sysctls[sysctlInotifyMaxInstances])
		}
		if k.sysctls[sysctlInotifyMaxEvents] != 33333 {
			t.Errorf("max_queued_events = %d, want 33333 (untouched)", k.sysctls[sysctlInotifyMaxEvents])
		}
	})

	t.Run("multiple sequential writes preserve first original and update lastWritten", func(t *testing.T) {
		k := newFakeTuningKernel()
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}

		// Original instances=128, turbo=true.
		if err := c.SetInotifyLimits(600000, 256, 20000); err != nil {
			t.Fatalf("first SetInotifyLimits error = %v", err)
		}
		if err := c.SetInotifyLimits(700000, 512, 30000); err != nil {
			t.Fatalf("second SetInotifyLimits error = %v", err)
		}
		// Third write fails: must NOT corrupt original (128) or lastWritten (512).
		k.failSysctlWrite[sysctlInotifyMaxInstances] = errors.New("eperm")
		if err := c.SetInotifyLimits(800000, 1024, 40000); err == nil {
			t.Fatal("expected third SetInotifyLimits error")
		}
		delete(k.failSysctlWrite, sysctlInotifyMaxInstances)

		if err := c.SetTurboBoost(false); err != nil {
			t.Fatalf("first SetTurboBoost error = %v", err)
		}
		k.failTurboWrite = errors.New("eperm")
		if err := c.SetTurboBoost(true); err == nil {
			t.Fatal("expected second SetTurboBoost error")
		}
		k.failTurboWrite = nil

		c.Shutdown()

		if k.sysctls[sysctlInotifyMaxWatches] != 524288 {
			t.Errorf("max_user_watches = %d, want 524288", k.sysctls[sysctlInotifyMaxWatches])
		}
		if k.sysctls[sysctlInotifyMaxInstances] != 128 {
			t.Errorf("max_user_instances = %d, want 128", k.sysctls[sysctlInotifyMaxInstances])
		}
		if k.sysctls[sysctlInotifyMaxEvents] != 16384 {
			t.Errorf("max_queued_events = %d, want 16384", k.sysctls[sysctlInotifyMaxEvents])
		}
		if !k.turboEnabled {
			t.Errorf("turboEnabled = false, want true (first original)")
		}
	})
}

func TestTuningController_ConcurrentMutationsAndShutdown(t *testing.T) {
	k := newFakeTuningKernel()
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_ = c.SetTurboBoost(id%2 == 0)
			_ = c.SetDiskCache(5+id, 20+id, 500+id, 3000+id)
			_ = c.SetInotifyLimits(500000+id, 128+id, 16384+id)
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.Shutdown()
	}()
	wg.Wait()
	c.Shutdown()

	if len(k.invariantErrors) > 0 {
		t.Fatalf("concurrent dirty ratio invariant violated: %v", k.invariantErrors)
	}
}

func TestTuningController_ShutdownErrorAndEdgePaths(t *testing.T) {
	t.Run("zero-value controller initializes defaults safely", func(t *testing.T) {
		var zero TuningController
		zero.ensureInitialized()
		if zero.sysctls == nil || zero.readTurboBoost == nil || zero.writeTurboBoost == nil ||
			zero.readSysctlInt == nil || zero.writeSysctl == nil {
			t.Fatal("ensureInitialized did not populate defaults")
		}
	})

	t.Run("turbo unavailable at capture, already at original, unavailable at shutdown, and write error at shutdown", func(t *testing.T) {
		k := newFakeTuningKernel()
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatal(err)
		}
		// Unavailable when capturing original before first write -> skips tracking.
		k.turboAvailable = false
		if err := c.SetTurboBoost(false); err != nil {
			t.Fatalf("SetTurboBoost() error = %v", err)
		}
		k.resetLog()
		c.Shutdown()
		if len(k.writes()) != 0 {
			t.Fatalf("unexpected writes when original unavailable: %v", k.writes())
		}

		// Already at original at shutdown -> no write.
		k.turboAvailable = true
		k.turboEnabled = true
		if err := c.SetTurboBoost(false); err != nil {
			t.Fatal(err)
		}
		if err := c.SetTurboBoost(true); err != nil {
			t.Fatal(err)
		}
		k.resetLog()
		c.Shutdown()
		if len(k.writes()) != 0 {
			t.Fatalf("unexpected writes when already at original: %v", k.writes())
		}

		// Turbo becomes unavailable before shutdown -> skipped.
		if err := c.SetTurboBoost(false); err != nil {
			t.Fatal(err)
		}
		k.turboAvailable = false
		k.resetLog()
		c.Shutdown()
		if len(k.writes()) != 0 {
			t.Fatalf("unexpected writes when unavailable at shutdown: %v", k.writes())
		}

		// Turbo write error during shutdown -> logged and handled cleanly.
		k.turboAvailable = true
		k.turboEnabled = true
		if err := c.SetTurboBoost(false); err != nil {
			t.Fatal(err)
		}
		k.failTurboWrite = errors.New("eperm")
		c.Shutdown()
	})

	t.Run("SetDiskCache and SetInotifyLimits write errors and original read error", func(t *testing.T) {
		for _, failKey := range []string{
			sysctlDirtyRatio,
			sysctlDirtyBackgroundRatio,
			sysctlDirtyWritebackCenti,
			sysctlDirtyExpireCenti,
		} {
			k := newFakeTuningKernel()
			c := k.controller()
			k.failSysctlWrite[failKey] = errors.New("write fail")
			// Trigger bg > currentDirtyRatio (30 > 20) so ratio-first branch is also exercised.
			if err := c.SetDiskCache(30, 40, 600, 4000); err == nil {
				t.Errorf("SetDiskCache with failKey=%s returned nil", failKey)
			}
		}

		// Exercise bg-first branch failure on dirty_ratio write.
		k := newFakeTuningKernel()
		c := k.controller()
		k.failSysctlWrite[sysctlDirtyRatio] = errors.New("write fail")
		if err := c.SetDiskCache(5, 15, 600, 4000); err == nil {
			t.Error("expected dirty_ratio write error in bg-first path")
		}

		// Original read failure skips tracking without failing write.
		k2 := newFakeTuningKernel()
		c2 := k2.controller()
		k2.failSysctlRead[sysctlInotifyMaxEvents] = errors.New("read fail")
		if err := c2.SetInotifyLimits(600000, 256, 32768); err != nil {
			t.Fatalf("SetInotifyLimits() error = %v", err)
		}
		k2.failSysctlWrite[sysctlInotifyMaxEvents] = errors.New("write fail")
		if err := c2.SetInotifyLimits(600000, 256, 40000); err == nil {
			t.Error("expected events write error")
		}
	})

	t.Run("dirty ratio pair shutdown error branches and single-key restores", func(t *testing.T) {
		// Only dirty_ratio restored (bg externally changed to 15 <= origRatio 20).
		k := newFakeTuningKernel()
		c := k.controller()
		if err := c.SetDiskCache(5, 30, 500, 3000); err != nil {
			t.Fatal(err)
		}
		k.sysctls[sysctlDirtyBackgroundRatio] = 15
		k.resetLog()
		c.Shutdown()
		if k.sysctls[sysctlDirtyRatio] != 20 || k.sysctls[sysctlDirtyBackgroundRatio] != 15 {
			t.Errorf("single dirty_ratio restore got bg=%d ratio=%d, want 15/20",
				k.sysctls[sysctlDirtyBackgroundRatio], k.sysctls[sysctlDirtyRatio])
		}

		// Read errors during shutdown for ratio pair and single sysctl.
		k2 := newFakeTuningKernel()
		c2 := k2.controller()
		if err := c2.SetDiskCache(5, 30, 600, 4000); err != nil {
			t.Fatal(err)
		}
		k2.failSysctlRead[sysctlDirtyRatio] = errors.New("read err")
		k2.failSysctlRead[sysctlDirtyWritebackCenti] = errors.New("read err")
		k2.failSysctlWrite[sysctlDirtyExpireCenti] = errors.New("write err")
		c2.Shutdown()

		// Read error on dirty_background_ratio when only dirty_ratio wants restore.
		k3 := newFakeTuningKernel()
		c3 := k3.controller()
		if err := c3.SetDiskCache(5, 30, 500, 3000); err != nil {
			t.Fatal(err)
		}
		k3.failSysctlRead[sysctlDirtyBackgroundRatio] = errors.New("read err")
		c3.Shutdown()

		// Write errors on both-restore bg-first path (when curBG > origRatio blocks ratio restore)
		// and ratio-first path (second write fails), plus single-key write errors.
		k4 := newFakeTuningKernel()
		c4 := k4.controller()
		if err := c4.SetDiskCache(25, 40, 500, 3000); err != nil {
			t.Fatal(err)
		}
		k4.failSysctlWrite[sysctlDirtyBackgroundRatio] = errors.New("write err")
		c4.Shutdown() // curBG=25 > origRatio=20 -> skips dirty_ratio safely!
		if len(k4.invariantErrors) > 0 {
			t.Fatalf("invariant violated: %v", k4.invariantErrors)
		}

		// bg-first path where bg succeeds and ratio fails, and ratio-first where ratio succeeds and bg fails.
		k5 := newFakeTuningKernel()
		c5 := k5.controller()
		if err := c5.SetDiskCache(15, 30, 500, 3000); err != nil {
			t.Fatal(err)
		}
		k5.failSysctlWrite[sysctlDirtyRatio] = errors.New("write err")
		c5.Shutdown()

		k6 := newFakeTuningKernel()
		k6.sysctls[sysctlDirtyBackgroundRatio] = 25
		k6.sysctls[sysctlDirtyRatio] = 50
		c6 := k6.controller()
		if err := c6.SetDiskCache(5, 15, 500, 3000); err != nil {
			t.Fatal(err)
		}
		k6.failSysctlWrite[sysctlDirtyBackgroundRatio] = errors.New("write err")
		c6.Shutdown()

		// Single-key write errors for bg-only and ratio-only restores.
		k7 := newFakeTuningKernel()
		c7 := k7.controller()
		if err := c7.SetDiskCache(5, 30, 500, 3000); err != nil {
			t.Fatal(err)
		}
		k7.sysctls[sysctlDirtyRatio] = 35
		k7.failSysctlWrite[sysctlDirtyBackgroundRatio] = errors.New("write err")
		c7.Shutdown()

		k8 := newFakeTuningKernel()
		c8 := k8.controller()
		if err := c8.SetDiskCache(5, 30, 500, 3000); err != nil {
			t.Fatal(err)
		}
		k8.sysctls[sysctlDirtyBackgroundRatio] = 15
		k8.failSysctlWrite[sysctlDirtyRatio] = errors.New("write err")
		c8.Shutdown()

		// Inconsistent original invariant (origBG > origRatio) skipped safely.
		k9 := newFakeTuningKernel()
		c9 := k9.controller()
		c9.sysctls[sysctlDirtyBackgroundRatio] = trackedValue[int]{modified: true, original: 40, lastWritten: 10}
		c9.sysctls[sysctlDirtyRatio] = trackedValue[int]{modified: true, original: 20, lastWritten: 20}
		k9.sysctls[sysctlDirtyBackgroundRatio] = 10
		k9.sysctls[sysctlDirtyRatio] = 20
		c9.Shutdown()
	})
}

// containsStr is a test helper to check if a string contains a substring.
func containsStr(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(substr) == 0 || findSubstring(s, substr))
}

func findSubstring(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
