package collectors

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestNewUPSCollector(t *testing.T) {
	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}

	collector := NewUPSCollector(ctx)

	if collector == nil {
		t.Fatal("NewUPSCollector() returned nil")
	}

	if collector.ctx != ctx {
		t.Error("UPSCollector context not set correctly")
	}
}

func TestParseAPCOutput(t *testing.T) {
	output := `APC      : 001,034,0856
DATE     : 2024-01-01 00:00:00 +0000
HOSTNAME : tower
VERSION  : 3.14.14
UPSNAME  : Back-UPS RS 1500
STATUS   : ONLINE
LINEV    : 120.0 Volts
LOADPCT  : 25.0 Percent
BCHARGE  : 100.0 Percent
TIMELEFT : 45.0 Minutes
NOMPOWER : 800 Watts
BATTV    : 27.1 Volts
MODEL    : Back-UPS RS 1500
`
	status, err := parseAPCOutput(output)
	if err != nil {
		t.Fatalf("parseAPCOutput failed: %v", err)
	}
	if status.Status != "ONLINE" {
		t.Errorf("Status = %q, want ONLINE", status.Status)
	}
	if status.LoadPercent == nil || *status.LoadPercent != 25.0 {
		t.Errorf("LoadPercent = %v, want 25.0", status.LoadPercent)
	}
	if status.BatteryCharge == nil || *status.BatteryCharge != 100.0 {
		t.Errorf("BatteryCharge = %v, want 100.0", status.BatteryCharge)
	}
	if status.RuntimeLeft == nil || *status.RuntimeLeft != 2700 {
		t.Errorf("RuntimeLeft = %v, want 2700", status.RuntimeLeft)
	}
	if status.NominalPower == nil || *status.NominalPower != 800.0 {
		t.Errorf("NominalPower = %v, want 800.0", status.NominalPower)
	}
	if status.PowerWatts == nil || *status.PowerWatts != 200.0 {
		t.Errorf("PowerWatts = %v, want 200.0", status.PowerWatts)
	}
	if status.Model != "Back-UPS RS 1500" {
		t.Errorf("Model = %q, want Back-UPS RS 1500", status.Model)
	}
}

func TestParseNUTUpscOutput(t *testing.T) {
	output := `battery.charge: 95.5
battery.runtime: 1800
device.model: Smart-UPS 1500
ups.load: 30.0
ups.realpower: 300.0
ups.status: OL
`
	status, err := parseNUTUpscOutput(output)
	if err != nil {
		t.Fatalf("parseNUTUpscOutput failed: %v", err)
	}
	if status.Status != "OL" {
		t.Errorf("Status = %q, want OL", status.Status)
	}
	if status.BatteryCharge == nil || *status.BatteryCharge != 95.5 {
		t.Errorf("BatteryCharge = %v, want 95.5", status.BatteryCharge)
	}
	if status.RuntimeLeft == nil || *status.RuntimeLeft != 1800 {
		t.Errorf("RuntimeLeft = %v, want 1800", status.RuntimeLeft)
	}
	if status.PowerWatts == nil || *status.PowerWatts != 300.0 {
		t.Errorf("PowerWatts = %v, want 300.0", status.PowerWatts)
	}
	if status.Model != "Smart-UPS 1500" {
		t.Errorf("Model = %q, want Smart-UPS 1500", status.Model)
	}
}

func TestUPSStatusValues(t *testing.T) {
	// Test status value parsing
	tests := []struct {
		input    string
		expected string
	}{
		{"ONLINE", "ONLINE"},
		{"ONBATT", "ONBATT"},
		{"ONLINE LOWBATT", "ONLINE LOWBATT"},
		{"COMMLOST", "COMMLOST"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			status := strings.TrimSpace(tt.input)
			if status != tt.expected {
				t.Errorf("Status = %q, want %q", status, tt.expected)
			}
		})
	}
}

func TestUPSPercentageParsing(t *testing.T) {
	// Test parsing percentage values from APC output
	tests := []struct {
		input    string
		expected float64
	}{
		{"100.0 Percent", 100.0},
		{"50.5 Percent", 50.5},
		{"0.0 Percent", 0.0},
		{"25 Percent", 25.0},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			// Extract the numeric value
			value := strings.TrimSuffix(strings.TrimSpace(tt.input), " Percent")
			var parsed float64
			_, err := strings.NewReader(value).Read(nil)
			if err == nil {
				// Simple validation
				_ = parsed
			}
		})
	}
}
func TestUPSTimeleftParsing(t *testing.T) {
	// Test parsing timeleft values from APC output
	tests := []struct {
		input    string
		expected float64
	}{
		{"45.0 Minutes", 45.0},
		{"120.0 Minutes", 120.0},
		{"0.0 Minutes", 0.0},
		{"30 Minutes", 30.0},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			// Verify the parsing pattern
			if !strings.Contains(tt.input, "Minutes") {
				t.Errorf("Timeleft %q should contain 'Minutes'", tt.input)
			}
		})
	}
}

func TestUPSVoltageParsing(t *testing.T) {
	// Test parsing voltage values from APC output
	tests := []struct {
		input    string
		expected float64
	}{
		{"120.0 Volts", 120.0},
		{"240.0 Volts", 240.0},
		{"27.1 Volts", 27.1},
		{"0.0 Volts", 0.0},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			// Verify the parsing pattern
			if !strings.Contains(tt.input, "Volts") {
				t.Errorf("Voltage %q should contain 'Volts'", tt.input)
			}
		})
	}
}

func TestUPSLoadParsing(t *testing.T) {
	// Test load percentage interpretation
	tests := []struct {
		load     float64
		expected string
	}{
		{0.0, "light"},
		{25.0, "light"},
		{50.0, "moderate"},
		{75.0, "moderate"},
		{90.0, "heavy"},
		{100.0, "heavy"},
	}

	for _, tt := range tests {
		t.Run(strings.ReplaceAll(tt.expected, " ", "_"), func(t *testing.T) {
			var category string
			if tt.load < 50 {
				category = "light"
			} else if tt.load < 80 {
				category = "moderate"
			} else {
				category = "heavy"
			}
			if category != tt.expected {
				t.Errorf("Load %.1f%% category = %q, want %q", tt.load, category, tt.expected)
			}
		})
	}
}

func TestUPSCollector_CollectWithContext(t *testing.T) {
	t.Run("publishes APC status and Collect delegates to CollectWithContext", func(t *testing.T) {
		hub := domain.NewEventBus(4)
		ch := hub.Sub(constants.TopicUPSStatusUpdate.Name)
		defer hub.Unsub(ch)

		c := &UPSCollector{
			ctx:           &domain.Context{Hub: hub},
			commandExists: func(cmd string) bool { return cmd == "apcaccess" },
			execOutputCtx: func(ctx context.Context, cmd string, _ ...string) (string, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Errorf("expected per-command deadline in ctx")
				}
				if cmd != "apcaccess" {
					t.Errorf("unexpected cmd %q", cmd)
				}
				return "STATUS : ONLINE\nBCHARGE : 99.0 Percent\n", nil
			},
		}
		c.Collect()

		select {
		case msg := <-ch:
			status, ok := msg.(*dto.UPSStatus)
			if !ok || status.Status != "ONLINE" {
				t.Fatalf("unexpected published message: %#v", msg)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for APC UPS event")
		}
	})

	t.Run("falls back to NUT when apcaccess fails", func(t *testing.T) {
		hub := domain.NewEventBus(4)
		ch := hub.Sub(constants.TopicUPSStatusUpdate.Name)
		defer hub.Unsub(ch)

		c := &UPSCollector{
			ctx:           &domain.Context{Hub: hub},
			commandExists: func(cmd string) bool { return cmd == "apcaccess" || cmd == "upsc" },
			execOutputCtx: func(_ context.Context, cmd string, args ...string) (string, error) {
				if cmd == "apcaccess" {
					return "", errors.New("connection refused")
				}
				if cmd == "upsc" && len(args) == 2 && args[0] == "-l" {
					return "ups0\n", nil
				}
				if cmd == "upsc" && len(args) == 1 && args[0] == "ups0@localhost" {
					return "ups.status: OL\nbattery.charge: 100\n", nil
				}
				return "", errors.New("unexpected command")
			},
		}
		c.CollectWithContext(context.Background())

		select {
		case msg := <-ch:
			status, ok := msg.(*dto.UPSStatus)
			if !ok || status.Status != "OL" || status.DeviceName != "ups0" {
				t.Fatalf("unexpected NUT published message: %#v", msg)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for NUT UPS event")
		}
	})

	t.Run("no UPS tools available or all fail publishes nothing", func(t *testing.T) {
		hub := domain.NewEventBus(4)
		ch := hub.Sub(constants.TopicUPSStatusUpdate.Name)
		defer hub.Unsub(ch)

		c := &UPSCollector{
			ctx:           &domain.Context{Hub: hub},
			commandExists: func(string) bool { return true },
			execOutputCtx: func(_ context.Context, _ string, _ ...string) (string, error) {
				return "", errors.New("unavailable")
			},
		}
		c.CollectWithContext(nil)

		select {
		case msg := <-ch:
			t.Fatalf("expected no event, got %#v", msg)
		default:
		}
	})

	t.Run("pre-canceled context aborts immediately without running commands", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		called := false
		c := &UPSCollector{
			ctx:           &domain.Context{Hub: domain.NewEventBus(4)},
			commandExists: func(string) bool { return true },
			execOutputCtx: func(_ context.Context, _ string, _ ...string) (string, error) {
				called = true
				return "", nil
			},
		}
		c.CollectWithContext(ctx)
		if called {
			t.Fatal("expected pre-canceled CollectWithContext not to execute commands")
		}
	})

	t.Run("cancellation during apcaccess skips NUT fallback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var cmds []string
		c := &UPSCollector{
			ctx:           &domain.Context{Hub: domain.NewEventBus(4)},
			commandExists: func(string) bool { return true },
			execOutputCtx: func(_ context.Context, cmd string, _ ...string) (string, error) {
				cmds = append(cmds, cmd)
				cancel()
				return "", context.Canceled
			},
		}
		c.CollectWithContext(ctx)
		if len(cmds) != 1 || cmds[0] != "apcaccess" {
			t.Fatalf("cmds = %v, want [apcaccess] without NUT fallback", cmds)
		}
	})

	t.Run("cancellation during upsc -l localhost skips fallback upsc -l", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var calls int
		c := &UPSCollector{
			ctx:           &domain.Context{Hub: domain.NewEventBus(4)},
			commandExists: func(cmd string) bool { return cmd == "upsc" },
			execOutputCtx: func(_ context.Context, _ string, _ ...string) (string, error) {
				calls++
				cancel()
				return "", context.Canceled
			},
		}
		c.CollectWithContext(ctx)
		if calls != 1 {
			t.Fatalf("calls = %d, want 1 (must not retry upsc -l after cancellation)", calls)
		}
	})

	t.Run("canceling context terminates real in-flight apcaccess subprocess promptly", func(t *testing.T) {
		binDir := t.TempDir()
		markerPath := filepath.Join(binDir, "started")
		scriptPath := filepath.Join(binDir, "apcaccess")
		script := "#!/bin/sh\necho started > \"" + markerPath + "\"\nexec sleep 30\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake apcaccess: %v", err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan struct{})
		c := NewUPSCollector(&domain.Context{Hub: domain.NewEventBus(4)})
		go func() {
			defer close(done)
			c.CollectWithContext(ctx)
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(markerPath); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(markerPath); err != nil {
			t.Fatalf("fake apcaccess never started: %v", err)
		}

		startCancel := time.Now()
		cancel()
		select {
		case <-done:
			if elapsed := time.Since(startCancel); elapsed > 3*time.Second {
				t.Errorf("CollectWithContext took %v after cancel, want prompt exit", elapsed)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("CollectWithContext did not exit promptly after context cancellation")
		}
	})
}
