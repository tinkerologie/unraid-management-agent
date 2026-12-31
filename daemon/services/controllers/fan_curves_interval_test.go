package controllers

import (
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

// A PUT /fans/config body that omits poll_interval_seconds stores 0, and
// time.NewTicker panics on a non-positive interval.
func TestFanCurveEngineStartSurvivesNonPositiveInterval(t *testing.T) {
	e := NewFanCurveEngine(nil, NewFanSafetyGuard(nil, dto.FanSafetyConfig{}))
	e.Start(0)
	time.Sleep(50 * time.Millisecond) // the loop goroutine panics at once when unguarded
	e.Stop()
}
