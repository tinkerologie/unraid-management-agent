package controllers

import (
	"errors"
	"sync"
	"testing"
)

type fakeCPUKernel struct {
	mu           sync.Mutex
	governor     string
	available    []string
	readErr      error
	writeErr     error
	writeHistory []string
}

func newFakeCPUKernel(initial string) *fakeCPUKernel {
	return &fakeCPUKernel{
		governor:  initial,
		available: []string{"performance", "powersave", "ondemand", "schedutil"},
	}
}

func (k *fakeCPUKernel) controller() *CPUController {
	c := NewCPUController()
	c.readGovernor = k.readGovernor
	c.validateGovernor = k.validateGovernor
	c.writeGovernor = k.writeGovernor
	return c
}

func (k *fakeCPUKernel) readGovernor() (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.readErr != nil {
		return "", k.readErr
	}
	return k.governor, nil
}

func (k *fakeCPUKernel) validateGovernor(gov string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, a := range k.available {
		if a == gov {
			return nil
		}
	}
	return errors.New("invalid governor")
}

func (k *fakeCPUKernel) writeGovernor(gov string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.writeErr != nil {
		return k.writeErr
	}
	k.governor = gov
	k.writeHistory = append(k.writeHistory, gov)
	return nil
}

func (k *fakeCPUKernel) writes() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	cp := make([]string, len(k.writeHistory))
	copy(cp, k.writeHistory)
	return cp
}

func (k *fakeCPUKernel) resetWrites() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.writeHistory = nil
}

func TestCPUController_UntouchedShutdownPerformsZeroWrites(t *testing.T) {
	k := newFakeCPUKernel("powersave")
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	c.Shutdown()

	if writes := k.writes(); len(writes) != 0 {
		t.Fatalf("Shutdown() wrote %v on untouched CPUController, want zero writes", writes)
	}
}

func TestCPUController_ExternalChangeWithoutAgentWritePreserved(t *testing.T) {
	k := newFakeCPUKernel("powersave")
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	// External tool switches governor to performance without calling agent.
	k.governor = "performance"

	c.Shutdown()

	if writes := k.writes(); len(writes) != 0 {
		t.Fatalf("Shutdown() wrote %v when agent made no writes, want zero writes", writes)
	}
	if k.governor != "performance" {
		t.Errorf("governor = %q, want %q", k.governor, "performance")
	}
}

func TestCPUController_AgentWriteRestoredOnShutdown(t *testing.T) {
	k := newFakeCPUKernel("powersave")
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	// External change before first agent write must be lazily captured as original.
	k.governor = "schedutil"

	if err := c.SetGovernor("performance"); err != nil {
		t.Fatalf("SetGovernor() error = %v", err)
	}
	k.resetWrites()

	c.Shutdown()

	if k.governor != "schedutil" {
		t.Errorf("governor = %q, want %q (pre-mutation original)", k.governor, "schedutil")
	}
	if writes := k.writes(); len(writes) != 1 || writes[0] != "schedutil" {
		t.Errorf("Shutdown() writes = %v, want [schedutil]", writes)
	}

	// Second Shutdown must be idempotent.
	k.resetWrites()
	c.Shutdown()
	if writes := k.writes(); len(writes) != 0 {
		t.Fatalf("second Shutdown() wrote %v, want zero writes", writes)
	}
}

func TestCPUController_ExternalChangeAfterAgentWriteSkipsRestore(t *testing.T) {
	k := newFakeCPUKernel("powersave")
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	if err := c.SetGovernor("performance"); err != nil {
		t.Fatalf("SetGovernor() error = %v", err)
	}
	// External tool switches governor to ondemand afterward.
	k.governor = "ondemand"
	k.resetWrites()

	c.Shutdown()

	if writes := k.writes(); len(writes) != 0 {
		t.Fatalf("Shutdown() wrote %v despite external override, want zero writes", writes)
	}
	if k.governor != "ondemand" {
		t.Errorf("governor = %q, want %q", k.governor, "ondemand")
	}
}

func TestCPUController_FailedAndSequentialWrites(t *testing.T) {
	t.Run("failed first write does not mark governor owned", func(t *testing.T) {
		k := newFakeCPUKernel("powersave")
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}

		k.writeErr = errors.New("eperm")
		if err := c.SetGovernor("performance"); err == nil {
			t.Fatal("expected write error")
		}
		k.writeErr = nil
		k.governor = "ondemand"

		c.Shutdown()
		if writes := k.writes(); len(writes) != 0 {
			t.Fatalf("Shutdown() wrote %v after failed first write, want zero writes", writes)
		}
	})

	t.Run("validation failure does not mark governor owned", func(t *testing.T) {
		k := newFakeCPUKernel("powersave")
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}

		if err := c.SetGovernor("bogus"); err == nil {
			t.Fatal("expected validation error")
		}
		c.Shutdown()
		if writes := k.writes(); len(writes) != 0 {
			t.Fatalf("Shutdown() wrote %v after validation failure, want zero writes", writes)
		}
	})

	t.Run("multiple sequential writes preserve first original and ignore failed subsequent write", func(t *testing.T) {
		k := newFakeCPUKernel("powersave")
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}

		if err := c.SetGovernor("ondemand"); err != nil {
			t.Fatalf("first SetGovernor error = %v", err)
		}
		if err := c.SetGovernor("performance"); err != nil {
			t.Fatalf("second SetGovernor error = %v", err)
		}
		k.writeErr = errors.New("eperm")
		if err := c.SetGovernor("schedutil"); err == nil {
			t.Fatal("expected third SetGovernor error")
		}
		k.writeErr = nil

		k.resetWrites()
		c.Shutdown()

		if k.governor != "powersave" {
			t.Errorf("governor = %q, want %q", k.governor, "powersave")
		}
		if writes := k.writes(); len(writes) != 1 || writes[0] != "powersave" {
			t.Errorf("Shutdown() writes = %v, want [powersave]", writes)
		}
	})

	t.Run("unavailable controller rejects writes and skips shutdown", func(t *testing.T) {
		k := newFakeCPUKernel("powersave")
		k.readErr = errors.New("no cpufreq")
		c := k.controller()
		if err := c.Initialize(); err == nil {
			t.Fatal("expected Initialize error")
		}
		if err := c.SetGovernor("performance"); err == nil {
			t.Fatal("expected SetGovernor error when unavailable")
		}
		c.Shutdown()
		if writes := k.writes(); len(writes) != 0 {
			t.Fatalf("Shutdown() wrote %v when unavailable", writes)
		}
	})
}

func TestCPUController_ConcurrentMutationsAndShutdown(t *testing.T) {
	k := newFakeCPUKernel("powersave")
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	govs := []string{"performance", "ondemand", "schedutil", "powersave"}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_ = c.SetGovernor(govs[id%len(govs)])
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.Shutdown()
	}()
	wg.Wait()
	c.Shutdown()
}
