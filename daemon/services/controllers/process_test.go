package controllers

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func fakeProcessController(lines []string) *ProcessController {
	return &ProcessController{
		execCommand: func(string, ...string) ([]string, error) {
			return lines, nil
		},
	}
}

var samplePSLines = []string{
	"USER       PID %CPU %MEM    VSZ   RSS TTY      STAT START   TIME COMMAND",
	"root       101  5.5  1.0 100000 10000 ?        Ssl  Dec01   5:00 /usr/bin/dockerd -H fd://",
	"root       205  2.0  4.2 200000 42000 ?        Sl   Dec01   2:10 /usr/local/bin/Certificate-Management --daemon",
	"nobody     309  2.0  0.8  50000  8000 ?        S    Dec01   0:30 /usr/bin/rsync --archive /mnt/a /mnt/b",
	"root       412  0.5  0.5  40000  5000 ?        S    Dec01   0:10 /usr/bin/rclone sync remote:bucket /mnt/user/backup",
	"nobody     518  0.1  8.5 300000 85000 ?        Ssl  Dec01  12:00 /usr/bin/alpha-worker --jobs=4",
}

func TestListProcessesWithOptionsFiltering(t *testing.T) {
	pc := fakeProcessController(samplePSLines)

	t.Run("case-insensitive name filter defaults to compact", func(t *testing.T) {
		res, err := pc.ListProcessesWithOptions(dto.ProcessListOptions{
			Name:  "certificate-management",
			Limit: 50,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.TotalCount != 1 || len(res.Processes) != 1 || res.Processes[0].PID != 205 {
			t.Fatalf("unexpected filtered result: %+v", res)
		}
		if !res.Compact || res.HasMore {
			t.Fatalf("expected compact=true and has_more=false, got compact=%v has_more=%v", res.Compact, res.HasMore)
		}

		raw, err := json.Marshal(res.Processes[0])
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		if len(fields) != 5 {
			t.Fatalf("compact process must have exactly 5 fields, got %d: %s", len(fields), string(raw))
		}
		for _, want := range []string{"pid", "user", "cpu_percent", "memory_percent", "command"} {
			if _, ok := fields[want]; !ok {
				t.Fatalf("compact process missing %q: %s", want, string(raw))
			}
		}
	})

	t.Run("no match returns empty list", func(t *testing.T) {
		res, err := pc.ListProcessesWithOptions(dto.ProcessListOptions{
			Name:  "does-not-exist-daemon",
			Limit: 50,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.TotalCount != 0 || len(res.Processes) != 0 || res.HasMore {
			t.Fatalf("expected empty result, got %+v", res)
		}
	})

	t.Run("exact pid match and miss", func(t *testing.T) {
		pid := 309
		res, err := pc.ListProcessesWithOptions(dto.ProcessListOptions{PID: &pid, Limit: 50})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.TotalCount != 1 || len(res.Processes) != 1 || res.Processes[0].PID != 309 {
			t.Fatalf("expected PID 309, got %+v", res)
		}

		missing := 99999
		res, err = pc.ListProcessesWithOptions(dto.ProcessListOptions{PID: &missing, Limit: 50})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.TotalCount != 0 || len(res.Processes) != 0 {
			t.Fatalf("expected empty list for missing PID, got %+v", res)
		}
	})

	t.Run("combined user and command filter with explicit compact=false", func(t *testing.T) {
		compactFalse := false
		res, err := pc.ListProcessesWithOptions(dto.ProcessListOptions{
			User:    "nobody",
			Command: "rsync",
			Compact: &compactFalse,
			Limit:   50,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.TotalCount != 1 || len(res.Processes) != 1 || res.Processes[0].PID != 309 || res.Compact {
			t.Fatalf("unexpected combined result: %+v", res)
		}
		raw, err := json.Marshal(res.Processes[0])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"vsz_bytes"`) || !strings.Contains(string(raw), `"rss_bytes"`) {
			t.Fatalf("expected full process fields when compact=false: %s", string(raw))
		}
	})
}

func TestListProcessesWithOptionsSortingAndPagination(t *testing.T) {
	// Generate 12 matching worker processes plus noise to test pagination beyond page 1.
	lines := []string{
		"USER       PID %CPU %MEM    VSZ   RSS TTY      STAT START   TIME COMMAND",
		"root         1  0.0  0.1  10000  1000 ?        Ss   Dec01   0:01 /sbin/init",
	}
	for i := 1; i <= 12; i++ {
		lines = append(lines, fmt.Sprintf(
			"root      %4d  1.0  0.5  20000  2000 ?        S    Dec01   0:01 /usr/bin/worker-%02d --pool=io",
			1000+i, 13-i,
		))
	}
	pc := fakeProcessController(lines)

	t.Run("sort by name with stable pagination across pages", func(t *testing.T) {
		page1, err := pc.ListProcessesWithOptions(dto.ProcessListOptions{
			Name:   "worker-",
			SortBy: "name",
			Offset: 0,
			Limit:  5,
		})
		if err != nil {
			t.Fatalf("page1 error: %v", err)
		}
		if page1.TotalCount != 12 || len(page1.Processes) != 5 || !page1.HasMore {
			t.Fatalf("unexpected page1 metadata: total=%d len=%d has_more=%v", page1.TotalCount, len(page1.Processes), page1.HasMore)
		}
		if !strings.Contains(page1.Processes[0].Command, "worker-01") || !strings.Contains(page1.Processes[4].Command, "worker-05") {
			t.Fatalf("page1 not sorted by name: first=%q last=%q", page1.Processes[0].Command, page1.Processes[4].Command)
		}

		page2, err := pc.ListProcessesWithOptions(dto.ProcessListOptions{
			Name:   "worker-",
			SortBy: "name",
			Offset: 5,
			Limit:  5,
		})
		if err != nil {
			t.Fatalf("page2 error: %v", err)
		}
		if page2.TotalCount != 12 || len(page2.Processes) != 5 || !page2.HasMore || page2.Offset != 5 {
			t.Fatalf("unexpected page2 metadata: %+v", page2)
		}
		if !strings.Contains(page2.Processes[0].Command, "worker-06") || !strings.Contains(page2.Processes[4].Command, "worker-10") {
			t.Fatalf("page2 mismatch: first=%q last=%q", page2.Processes[0].Command, page2.Processes[4].Command)
		}

		page3, err := pc.ListProcessesWithOptions(dto.ProcessListOptions{
			Name:   "worker-",
			SortBy: "name",
			Offset: 10,
			Limit:  5,
		})
		if err != nil {
			t.Fatalf("page3 error: %v", err)
		}
		if page3.TotalCount != 12 || len(page3.Processes) != 2 || page3.HasMore {
			t.Fatalf("unexpected page3 metadata: total=%d len=%d has_more=%v", page3.TotalCount, len(page3.Processes), page3.HasMore)
		}

		pastEnd, err := pc.ListProcessesWithOptions(dto.ProcessListOptions{
			Name:   "worker-",
			SortBy: "name",
			Offset: 50,
			Limit:  5,
		})
		if err != nil {
			t.Fatalf("pastEnd error: %v", err)
		}
		if pastEnd.TotalCount != 12 || len(pastEnd.Processes) != 0 || pastEnd.HasMore {
			t.Fatalf("unexpected pastEnd metadata: %+v", pastEnd)
		}
	})

	t.Run("unfiltered top-N preserves full fields by default", func(t *testing.T) {
		pcSample := fakeProcessController(samplePSLines)
		res, err := pcSample.ListProcesses("memory", 2)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.TotalCount != 5 || len(res.Processes) != 2 || res.Compact || !res.HasMore {
			t.Fatalf("unexpected unfiltered result: total=%d len=%d compact=%v has_more=%v", res.TotalCount, len(res.Processes), res.Compact, res.HasMore)
		}
		if res.Processes[0].PID != 518 || res.Processes[1].PID != 205 {
			t.Fatalf("memory sort order wrong: got PIDs %d, %d", res.Processes[0].PID, res.Processes[1].PID)
		}
		raw, err := json.Marshal(res.Processes[0])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"tty":"?"`) || !strings.Contains(string(raw), `"state":"Ssl"`) {
			t.Fatalf("unfiltered default must keep full process fields: %s", string(raw))
		}
	})
}

func TestListProcessesWithOptionsValidation(t *testing.T) {
	pc := fakeProcessController(samplePSLines)
	zeroPID := 0
	negPID := -5

	cases := []struct {
		name string
		opts dto.ProcessListOptions
	}{
		{name: "negative offset", opts: dto.ProcessListOptions{Offset: -1}},
		{name: "negative limit", opts: dto.ProcessListOptions{Limit: -10}},
		{name: "zero pid", opts: dto.ProcessListOptions{PID: &zeroPID}},
		{name: "negative pid", opts: dto.ProcessListOptions{PID: &negPID}},
		{name: "invalid sort_by", opts: dto.ProcessListOptions{SortBy: "invalid"}},
		{name: "oversized name filter", opts: dto.ProcessListOptions{Name: strings.Repeat("a", maxProcessFilterLen+1)}},
		{name: "oversized user filter", opts: dto.ProcessListOptions{User: strings.Repeat("u", maxProcessUserLen+1)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pc.ListProcessesWithOptions(tc.opts)
			if err == nil || !errors.Is(err, ErrInvalidProcessQuery) {
				t.Fatalf("expected ErrInvalidProcessQuery, got %v", err)
			}
		})
	}
}
