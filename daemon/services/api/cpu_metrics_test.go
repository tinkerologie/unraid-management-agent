package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestHandleMetricsCPUBreakdownGauges(t *testing.T) {
	gaugeNames := []string{
		"unraid_cpu_user_percent",
		"unraid_cpu_system_percent",
		"unraid_cpu_iowait_percent",
		"unraid_cpu_steal_percent",
	}

	scrape := func(t *testing.T, server *Server) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		w := httptest.NewRecorder()
		server.handleMetrics(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET /metrics status = %d, want 200", w.Code)
		}
		return w.Body.String()
	}

	t.Run("omitted when system cache is nil", func(t *testing.T) {
		server := NewServer(&domain.Context{Port: 8043})
		body := scrape(t, server)
		for _, name := range gaugeNames {
			if strings.Contains(body, name) {
				t.Errorf("expected %s omitted when systemCache is nil, found in metrics output", name)
			}
		}
	})

	t.Run("omitted when cpu_breakdown is nil", func(t *testing.T) {
		server := NewServer(&domain.Context{Port: 8043})
		server.systemCache.Store(&dto.SystemInfo{
			Hostname:  "tower",
			CPUUsage:  35.0,
			Timestamp: time.Now(),
		})
		body := scrape(t, server)
		for _, name := range gaugeNames {
			if strings.Contains(body, name) {
				t.Errorf("expected %s omitted when cpu_breakdown is nil, found in metrics output", name)
			}
		}
	})

	t.Run("exported with exact values when cpu_breakdown is present and cleared when nil", func(t *testing.T) {
		server := NewServer(&domain.Context{Port: 8043})
		server.systemCache.Store(&dto.SystemInfo{
			Hostname: "tower",
			CPUUsage: 39.0,
			CPUBreakdown: &dto.CPUBreakdown{
				User:    25.5,
				Nice:    0.5,
				System:  8.25,
				Idle:    59.5,
				IOWait:  3.75,
				IRQ:     0.25,
				SoftIRQ: 0.75,
				Steal:   1.5,
				Guest:   4.0,
			},
			Timestamp: time.Now(),
		})

		body := scrape(t, server)
		wantLines := []string{
			"# TYPE unraid_cpu_user_percent gauge",
			"unraid_cpu_user_percent 25.5",
			"# TYPE unraid_cpu_system_percent gauge",
			"unraid_cpu_system_percent 8.25",
			"# TYPE unraid_cpu_iowait_percent gauge",
			"unraid_cpu_iowait_percent 3.75",
			"# TYPE unraid_cpu_steal_percent gauge",
			"unraid_cpu_steal_percent 1.5",
		}
		for _, line := range wantLines {
			if !strings.Contains(body, line+"\n") {
				t.Errorf("expected line %q in /metrics output", line)
			}
		}

		// Transition back to nil breakdown: gauges must disappear with no stale values.
		server.systemCache.Store(&dto.SystemInfo{
			Hostname:  "tower",
			CPUUsage:  10.0,
			Timestamp: time.Now(),
		})
		bodyAfter := scrape(t, server)
		for _, name := range gaugeNames {
			if strings.Contains(bodyAfter, name) {
				t.Errorf("expected %s omitted after cpu_breakdown became nil", name)
			}
		}
	})

	t.Run("exported as zero when cpu_breakdown is non-nil with zero values", func(t *testing.T) {
		server := NewServer(&domain.Context{Port: 8043})
		server.systemCache.Store(&dto.SystemInfo{
			Hostname:     "tower",
			CPUBreakdown: &dto.CPUBreakdown{Idle: 100.0},
			Timestamp:    time.Now(),
		})
		body := scrape(t, server)
		for _, name := range gaugeNames {
			want := name + " 0\n"
			if !strings.Contains(body, want) {
				t.Errorf("expected %q in /metrics output", want)
			}
		}
	})
}
