package controllers

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

func TestNewProcessController(t *testing.T) {
	pc := NewProcessController()
	if pc == nil {
		t.Fatal("NewProcessController returned nil")
	}
}

func TestSortProcessesByIO(t *testing.T) {
	procs := []dto.ProcessInfo{
		{PID: 1, DiskReadBytesPerSec: 100, DiskWriteBytesPerSec: 0},
		{PID: 2, DiskReadBytesPerSec: 500, DiskWriteBytesPerSec: 500},
		{PID: 3, DiskReadBytesPerSec: 0, DiskWriteBytesPerSec: 50},
	}
	sortProcessesByIO(procs)

	if procs[0].PID != 2 {
		t.Errorf("expected highest-I/O process (PID 2) first, got PID %d", procs[0].PID)
	}
	if procs[len(procs)-1].PID != 3 {
		t.Errorf("expected lowest-I/O process (PID 3) last, got PID %d", procs[len(procs)-1].PID)
	}
}

func TestListProcessIONoPanic(t *testing.T) {
	// Smoke test: must not panic and must return a non-nil result on any platform.
	pc := NewProcessController()
	result, err := pc.ListProcessIO(5)
	if err != nil {
		t.Fatalf("ListProcessIO returned error: %v", err)
	}
	if result == nil {
		t.Fatal("ListProcessIO returned nil result")
	}
	if len(result.Processes) > 5 {
		t.Errorf("limit not respected: got %d processes", len(result.Processes))
	}
}

func TestParseProcessLine(t *testing.T) {
	tests := []struct {
		name    string
		line    string
		wantErr bool
		check   func(t *testing.T, p *dto.ProcessInfo)
	}{
		{
			name: "standard ps aux line",
			line: "root         1  0.0  0.1 168404 11628 ?        Ss   Jun10   0:45 /sbin/init",
			check: func(t *testing.T, p *dto.ProcessInfo) {
				if p.User != "root" {
					t.Errorf("User = %q, want %q", p.User, "root")
				}
				if p.PID != 1 {
					t.Errorf("PID = %d, want %d", p.PID, 1)
				}
				if p.CPUPercent != 0.0 {
					t.Errorf("CPUPercent = %f, want %f", p.CPUPercent, 0.0)
				}
				if p.MemoryPercent != 0.1 {
					t.Errorf("MemoryPercent = %f, want %f", p.MemoryPercent, 0.1)
				}
				if p.VSZBytes != 168404*1024 {
					t.Errorf("VSZBytes = %d, want %d", p.VSZBytes, 168404*1024)
				}
				if p.RSSBytes != 11628*1024 {
					t.Errorf("RSSBytes = %d, want %d", p.RSSBytes, 11628*1024)
				}
				if p.TTY != "?" {
					t.Errorf("TTY = %q, want %q", p.TTY, "?")
				}
				if p.State != "Ss" {
					t.Errorf("State = %q, want %q", p.State, "Ss")
				}
				if p.Started != "Jun10" {
					t.Errorf("Started = %q, want %q", p.Started, "Jun10")
				}
				if p.Time != "0:45" {
					t.Errorf("Time = %q, want %q", p.Time, "0:45")
				}
				if p.Command != "/sbin/init" {
					t.Errorf("Command = %q, want %q", p.Command, "/sbin/init")
				}
			},
		},
		{
			name: "command with spaces",
			line: "nobody    1234 25.5 12.3 523456 125432 ?        Sl   10:00   1:23 /usr/bin/python3 /opt/app/server.py --config /etc/conf.d",
			check: func(t *testing.T, p *dto.ProcessInfo) {
				if p.User != "nobody" {
					t.Errorf("User = %q, want %q", p.User, "nobody")
				}
				if p.PID != 1234 {
					t.Errorf("PID = %d, want %d", p.PID, 1234)
				}
				if p.CPUPercent != 25.5 {
					t.Errorf("CPUPercent = %f, want %f", p.CPUPercent, 25.5)
				}
				if p.MemoryPercent != 12.3 {
					t.Errorf("MemoryPercent = %f, want %f", p.MemoryPercent, 12.3)
				}
				if p.Command != "/usr/bin/python3 /opt/app/server.py --config /etc/conf.d" {
					t.Errorf("Command = %q, want command with args", p.Command)
				}
			},
		},
		{
			name: "tty with pts",
			line: "user     5678  1.2  0.5  34567  12345 pts/0    R+   12:34   0:01 top",
			check: func(t *testing.T, p *dto.ProcessInfo) {
				if p.TTY != "pts/0" {
					t.Errorf("TTY = %q, want %q", p.TTY, "pts/0")
				}
				if p.State != "R+" {
					t.Errorf("State = %q, want %q", p.State, "R+")
				}
			},
		},
		{
			name:    "too few fields",
			line:    "root 1 0.0 0.1",
			wantErr: true,
		},
		{
			name:    "empty line",
			line:    "",
			wantErr: true,
		},
		{
			name:    "invalid PID",
			line:    "root     abc  0.0  0.1 168404 11628 ?        Ss   Jun10   0:45 /sbin/init",
			wantErr: true,
		},
		{
			name: "zero values for CPU/MEM",
			line: "root         2  0.0  0.0      0     0 ?        S    Jun10   0:00 [kthreadd]",
			check: func(t *testing.T, p *dto.ProcessInfo) {
				if p.PID != 2 {
					t.Errorf("PID = %d, want %d", p.PID, 2)
				}
				if p.CPUPercent != 0.0 {
					t.Errorf("CPUPercent = %f, want %f", p.CPUPercent, 0.0)
				}
				if p.MemoryPercent != 0.0 {
					t.Errorf("MemoryPercent = %f, want %f", p.MemoryPercent, 0.0)
				}
				if p.Command != "[kthreadd]" {
					t.Errorf("Command = %q, want %q", p.Command, "[kthreadd]")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proc, err := parseProcessLine(tt.line)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseProcessLine() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.check != nil && proc != nil {
				tt.check(t, proc)
			}
		})
	}
}

func TestSortProcessesByMemory(t *testing.T) {
	procs := []dto.ProcessInfo{
		{PID: 1, MemoryPercent: 1.5},
		{PID: 2, MemoryPercent: 10.0},
		{PID: 3, MemoryPercent: 5.0},
		{PID: 4, MemoryPercent: 0.1},
	}

	sortProcesses(procs, "memory")

	expected := []float64{10.0, 5.0, 1.5, 0.1}
	for i, exp := range expected {
		if procs[i].MemoryPercent != exp {
			t.Errorf("sortProcessesByMemory: position %d = %f, want %f", i, procs[i].MemoryPercent, exp)
		}
	}
}

func TestSortProcessesByMemory_Empty(t *testing.T) {
	procs := []dto.ProcessInfo{}
	sortProcesses(procs, "memory")
}

func TestSortProcessesByMemory_SingleElement(t *testing.T) {
	procs := []dto.ProcessInfo{{PID: 1, MemoryPercent: 5.0}}
	sortProcesses(procs, "memory")
	if procs[0].MemoryPercent != 5.0 {
		t.Errorf("expected 5.0, got %f", procs[0].MemoryPercent)
	}
}

func TestSortProcessesByMemory_AlreadySorted(t *testing.T) {
	procs := []dto.ProcessInfo{
		{PID: 1, MemoryPercent: 10.0},
		{PID: 2, MemoryPercent: 5.0},
		{PID: 3, MemoryPercent: 1.0},
	}
	sortProcesses(procs, "memory")
	if procs[0].MemoryPercent != 10.0 || procs[1].MemoryPercent != 5.0 || procs[2].MemoryPercent != 1.0 {
		t.Error("sortProcessesByMemory changed already sorted list")
	}
}

func TestSortProcessesByPID(t *testing.T) {
	procs := []dto.ProcessInfo{
		{PID: 500},
		{PID: 1},
		{PID: 100},
		{PID: 50},
	}

	sortProcesses(procs, "pid")

	expected := []int{1, 50, 100, 500}
	for i, exp := range expected {
		if procs[i].PID != exp {
			t.Errorf("sortProcessesByPID: position %d = %d, want %d", i, procs[i].PID, exp)
		}
	}
}

func TestSortProcessesByPID_Empty(t *testing.T) {
	procs := []dto.ProcessInfo{}
	sortProcesses(procs, "pid")
}

func TestSortProcessesByPID_SingleElement(t *testing.T) {
	procs := []dto.ProcessInfo{{PID: 42}}
	sortProcesses(procs, "pid")
	if procs[0].PID != 42 {
		t.Errorf("expected PID 42, got %d", procs[0].PID)
	}
}

func TestSortProcessesByPID_EqualValues(t *testing.T) {
	procs := []dto.ProcessInfo{
		{PID: 100, User: "a"},
		{PID: 100, User: "b"},
	}
	sortProcesses(procs, "pid")
	if procs[0].PID != 100 || procs[1].PID != 100 {
		t.Error("sort altered equal PID values unexpectedly")
	}
}

func fakeProcessController(lines []string) *ProcessController {
	return &ProcessController{
		execCommand: func(string, ...string) ([]string, error) {
			return lines, nil
		},
	}
}

var samplePSLines = []string{
	"USER                     PID %CPU %MEM    VSZ   RSS TTY      STAT START   TIME COMMAND",
	"root                     101  5.5  1.0 100000 10000 ?        Ssl  Dec01   5:00 /usr/bin/dockerd -H fd://",
	"root                     205  2.0  4.2 200000 42000 ?        Sl   Dec01   2:10 /usr/local/bin/Certificate-Management --daemon",
	"nobody                   309  2.0  0.8  50000  8000 ?        S    Dec01   0:30 /usr/bin/rsync --archive /mnt/a /mnt/b",
	"systemd-timesyncd-svc    412  0.5  0.5  40000  5000 ?        S    Dec01   0:10 /usr/bin/rclone sync remote:bucket /mnt/user/backup",
	"nobody                   518  0.1  8.5 300000 85000 ?        Ssl  Dec01  12:00 /usr/bin/alpha-worker --jobs=4",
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

	t.Run("older processes with start_time format parse and sort without column shift", func(t *testing.T) {
		var gotArgs []string
		pc := &ProcessController{
			execCommand: func(_ string, args ...string) ([]string, error) {
				gotArgs = args
				return []string{
					"USER                     PID %CPU %MEM    VSZ   RSS TTY      STAT START     TIME COMMAND",
					"root                       1  0.0  0.1 168404 11628 ?        Ss   Dec01 00:05:12 /sbin/init",
					"systemd-timesyncd-svc    200  0.1  0.2  50000  4000 ?        Ssl   2025 01:02:03 /usr/bin/chronyd -n",
				}, nil
			},
		}
		res, err := pc.ListProcessesWithOptions(dto.ProcessListOptions{
			SortBy: "name",
			Limit:  10,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(gotArgs) < 2 || !strings.Contains(gotArgs[1], "start_time") {
			t.Fatalf("expected ps format to request single-word start_time, got args=%v", gotArgs)
		}
		if len(res.Processes) != 2 {
			t.Fatalf("expected 2 processes, got %d", len(res.Processes))
		}
		if res.Processes[0].Started != "Dec01" || res.Processes[0].Time != "00:05:12" || res.Processes[0].Command != "/sbin/init" {
			t.Fatalf("older Dec01 process fields shifted: %+v", res.Processes[0])
		}
		if res.Processes[1].Started != "2025" || res.Processes[1].Time != "01:02:03" || res.Processes[1].Command != "/usr/bin/chronyd -n" {
			t.Fatalf("older year process fields shifted: %+v", res.Processes[1])
		}
	})

	t.Run("full-width long username filter matches cleanly", func(t *testing.T) {
		res, err := pc.ListProcessesWithOptions(dto.ProcessListOptions{
			User:  "systemd-timesyncd-svc",
			Limit: 50,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.TotalCount != 1 || len(res.Processes) != 1 || res.Processes[0].PID != 412 {
			t.Fatalf("expected long username match PID 412, got %+v", res)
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
		{name: "oversized name filter", opts: dto.ProcessListOptions{Name: strings.Repeat("a", lib.MaxProcessFilterLen+1)}},
		{name: "oversized command filter", opts: dto.ProcessListOptions{Command: strings.Repeat("c", lib.MaxProcessFilterLen+1)}},
		{name: "oversized user filter", opts: dto.ProcessListOptions{User: strings.Repeat("u", lib.MaxProcessUserLen+1)}},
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
