package controllers

import (
	"errors"
	"fmt"
	"maps"
	"sync"
	"testing"
)

type fakeCPUKernel struct {
	mu           sync.Mutex
	governors    map[string]string
	available    []string
	readErr      error
	writeErrs    map[string]error
	writeHistory []string
}

func newFakeCPUKernel(policies map[string]string) *fakeCPUKernel {
	cp := make(map[string]string, len(policies))
	maps.Copy(cp, policies)
	return &fakeCPUKernel{
		governors: cp,
		available: []string{"performance", "powersave", "ondemand", "schedutil"},
		writeErrs: make(map[string]error),
	}
}

func (k *fakeCPUKernel) controller() *CPUController {
	c := NewCPUController()
	c.readGovernors = k.readGovernors
	c.validateGovernor = k.validateGovernor
	c.writeGovernorTarget = k.writeGovernorTarget
	return c
}

func (k *fakeCPUKernel) readGovernors() (map[string]string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.readErr != nil {
		return nil, k.readErr
	}
	cp := make(map[string]string, len(k.governors))
	maps.Copy(cp, k.governors)
	return cp, nil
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

func (k *fakeCPUKernel) writeGovernorTarget(target, gov string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.writeErrs[target]; err != nil {
		return err
	}
	k.governors[target] = gov
	k.writeHistory = append(k.writeHistory, fmt.Sprintf("%s=%s", target, gov))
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
	k := newFakeCPUKernel(map[string]string{"policy0": "powersave", "policy1": "powersave"})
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
	k := newFakeCPUKernel(map[string]string{"policy0": "powersave", "policy1": "powersave"})
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	k.governors["policy0"] = "performance"
	k.governors["policy1"] = "schedutil"

	c.Shutdown()

	if writes := k.writes(); len(writes) != 0 {
		t.Fatalf("Shutdown() wrote %v when agent made no writes, want zero writes", writes)
	}
	if k.governors["policy0"] != "performance" || k.governors["policy1"] != "schedutil" {
		t.Errorf("governors = %v, want external values preserved", k.governors)
	}
}

func TestCPUController_AgentWriteRestoredPerPolicyOnShutdown(t *testing.T) {
	k := newFakeCPUKernel(map[string]string{"policy0": "powersave", "policy1": "powersave"})
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	// External changes BEFORE first agent write must be lazily captured per policy.
	k.governors["policy0"] = "schedutil"
	k.governors["policy1"] = "ondemand"

	if err := c.SetGovernor("performance"); err != nil {
		t.Fatalf("SetGovernor() error = %v", err)
	}
	k.resetWrites()

	c.Shutdown()

	if k.governors["policy0"] != "schedutil" || k.governors["policy1"] != "ondemand" {
		t.Errorf("governors = %v, want policy0=schedutil policy1=ondemand", k.governors)
	}

	// Second Shutdown must be idempotent.
	k.resetWrites()
	c.Shutdown()
	if writes := k.writes(); len(writes) != 0 {
		t.Fatalf("second Shutdown() wrote %v, want zero writes", writes)
	}
}

func TestCPUController_ExternalChangeOnSinglePolicyPreservedWhileSiblingRestored(t *testing.T) {
	k := newFakeCPUKernel(map[string]string{"policy0": "powersave", "policy1": "powersave"})
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	if err := c.SetGovernor("performance"); err != nil {
		t.Fatalf("SetGovernor() error = %v", err)
	}

	// External tool changes ONLY policy1 to schedutil while leaving policy0 at performance.
	k.governors["policy1"] = "schedutil"
	k.resetWrites()

	c.Shutdown()

	if k.governors["policy0"] != "powersave" {
		t.Errorf("policy0 = %q, want %q (untouched policy restored)", k.governors["policy0"], "powersave")
	}
	if k.governors["policy1"] != "schedutil" {
		t.Errorf("policy1 = %q, want %q (externally modified policy preserved)", k.governors["policy1"], "schedutil")
	}
	if writes := k.writes(); len(writes) != 1 || writes[0] != "policy0=powersave" {
		t.Errorf("Shutdown() writes = %v, want [policy0=powersave]", writes)
	}
}

func TestCPUController_PartialWriteFailureTracksAndRestoresSucceededPolicies(t *testing.T) {
	k := newFakeCPUKernel(map[string]string{"policy0": "powersave", "policy1": "powersave", "policy2": "powersave"})
	c := k.controller()
	if err := c.Initialize(); err != nil {
		t.Fatalf("Initialize() error = %v", err)
	}

	// policy0 succeeds, policy1 fails, policy2 is never written.
	k.writeErrs["policy1"] = errors.New("eperm")
	if err := c.SetGovernor("performance"); err == nil {
		t.Fatal("expected partial SetGovernor error")
	}
	delete(k.writeErrs, "policy1")

	// External actor updates untouched policy1 and policy2.
	k.governors["policy1"] = "ondemand"
	k.governors["policy2"] = "schedutil"
	k.resetWrites()

	c.Shutdown()

	if k.governors["policy0"] != "powersave" {
		t.Errorf("policy0 = %q, want powersave (succeeded before partial failure, must be restored)", k.governors["policy0"])
	}
	if k.governors["policy1"] != "ondemand" {
		t.Errorf("policy1 = %q, want ondemand (failed write must stay untracked)", k.governors["policy1"])
	}
	if k.governors["policy2"] != "schedutil" {
		t.Errorf("policy2 = %q, want schedutil (never written must stay untracked)", k.governors["policy2"])
	}
}

func TestCPUController_FailedSequentialAndShutdownEdgeCases(t *testing.T) {
	t.Run("failed first write on policy0 does not mark anything owned", func(t *testing.T) {
		k := newFakeCPUKernel(map[string]string{"policy0": "powersave"})
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}

		k.writeErrs["policy0"] = errors.New("eperm")
		if err := c.SetGovernor("performance"); err == nil {
			t.Fatal("expected write error")
		}
		delete(k.writeErrs, "policy0")
		k.governors["policy0"] = "ondemand"

		c.Shutdown()
		if writes := k.writes(); len(writes) != 0 {
			t.Fatalf("Shutdown() wrote %v after failed first write, want zero writes", writes)
		}
	})

	t.Run("validation failure and read failure during SetGovernor", func(t *testing.T) {
		k := newFakeCPUKernel(map[string]string{"policy0": "powersave"})
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}
		if err := c.SetGovernor("bogus"); err == nil {
			t.Fatal("expected validation error")
		}
		k.readErr = errors.New("io error")
		if err := c.SetGovernor("performance"); err == nil {
			t.Fatal("expected read error during SetGovernor")
		}
		k.readErr = nil
		c.Shutdown()
		if writes := k.writes(); len(writes) != 0 {
			t.Fatalf("Shutdown() wrote %v, want zero writes", writes)
		}
	})

	t.Run("multiple sequential writes preserve first original and skip restore when already at original", func(t *testing.T) {
		k := newFakeCPUKernel(map[string]string{"policy0": "powersave", "policy1": "powersave"})
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}
		if err := c.SetGovernor("ondemand"); err != nil {
			t.Fatalf("first SetGovernor error = %v", err)
		}
		if err := c.SetGovernor("powersave"); err != nil {
			t.Fatalf("second SetGovernor error = %v", err)
		}
		k.resetWrites()
		c.Shutdown()
		if writes := k.writes(); len(writes) != 0 {
			t.Fatalf("Shutdown() wrote %v when already at original, want zero writes", writes)
		}
	})

	t.Run("shutdown handles read error, missing offline policy, and write error cleanly", func(t *testing.T) {
		k := newFakeCPUKernel(map[string]string{"policy0": "powersave", "policy1": "powersave"})
		c := k.controller()
		if err := c.Initialize(); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}
		if err := c.SetGovernor("performance"); err != nil {
			t.Fatalf("SetGovernor error = %v", err)
		}
		k.readErr = errors.New("read failed")
		k.resetWrites()
		c.Shutdown()
		if writes := k.writes(); len(writes) != 0 {
			t.Fatalf("Shutdown() wrote %v on read error", writes)
		}

		// Re-modify, remove policy0 (offline), fail policy1 write.
		k.readErr = nil
		k.governors["policy0"] = "powersave"
		k.governors["policy1"] = "powersave"
		if err := c.SetGovernor("performance"); err != nil {
			t.Fatalf("SetGovernor error = %v", err)
		}
		delete(k.governors, "policy0")
		k.writeErrs["policy1"] = errors.New("write failed")
		c.Shutdown()
	})

	t.Run("unavailable controller and zero-value fallback", func(t *testing.T) {
		k := newFakeCPUKernel(map[string]string{"policy0": "powersave"})
		k.readErr = errors.New("no cpufreq")
		c := k.controller()
		if err := c.Initialize(); err == nil {
			t.Fatal("expected Initialize error")
		}
		if err := c.SetGovernor("performance"); err == nil {
			t.Fatal("expected SetGovernor error when unavailable")
		}
		c.Shutdown()

		// Zero-value struct initializes defaults cleanly without panicking.
		var zero CPUController
		zero.ensureInitialized()
		if zero.readGovernors == nil || zero.validateGovernor == nil || zero.writeGovernorTarget == nil {
			t.Fatal("ensureInitialized did not populate defaults")
		}
	})
}

func TestCPUController_ConcurrentMutationsAndShutdown(t *testing.T) {
	k := newFakeCPUKernel(map[string]string{"policy0": "powersave", "policy1": "powersave"})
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
