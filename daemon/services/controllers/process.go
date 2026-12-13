package controllers

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// ProcessController provides operations for listing running processes.
type ProcessController struct {
	// execCommand runs ps; nil defaults to lib.ExecCommand (tests inject a fake).
	execCommand func(command string, args ...string) ([]string, error)
}

const (
	maxProcessFilterLen = 512
	maxProcessUserLen   = 128
)

// ErrInvalidProcessQuery indicates an invalid filter, sort, or pagination parameter.
var ErrInvalidProcessQuery = errors.New("invalid process query")

// NewProcessController creates a new process controller.
func NewProcessController() *ProcessController {
	return &ProcessController{}
}

func (pc *ProcessController) runCommand(command string, args ...string) ([]string, error) {
	if pc.execCommand != nil {
		return pc.execCommand(command, args...)
	}
	return lib.ExecCommand(command, args...)
}

// ListProcesses returns running processes sorted and bounded by limit.
func (pc *ProcessController) ListProcesses(sortBy string, limit int) (*dto.ProcessList, error) {
	return pc.ListProcessesWithOptions(dto.ProcessListOptions{
		SortBy: sortBy,
		Limit:  limit,
	})
}

// ListProcessesWithOptions returns running processes with server-side filtering,
// deterministic sorting, offset/limit pagination, and optional compact projection.
func (pc *ProcessController) ListProcessesWithOptions(opts dto.ProcessListOptions) (*dto.ProcessList, error) {
	if opts.Offset < 0 {
		return nil, fmt.Errorf("%w: offset must be non-negative, got %d", ErrInvalidProcessQuery, opts.Offset)
	}
	if opts.Limit < 0 {
		return nil, fmt.Errorf("%w: limit must be non-negative, got %d", ErrInvalidProcessQuery, opts.Limit)
	}
	if opts.PID != nil && *opts.PID <= 0 {
		return nil, fmt.Errorf("%w: pid must be a positive integer, got %d", ErrInvalidProcessQuery, *opts.PID)
	}
	if len(opts.Name) > maxProcessFilterLen || len(opts.Command) > maxProcessFilterLen {
		return nil, fmt.Errorf("%w: process filter exceeds maximum length (%d)", ErrInvalidProcessQuery, maxProcessFilterLen)
	}
	if len(opts.User) > maxProcessUserLen {
		return nil, fmt.Errorf("%w: user filter exceeds maximum length (%d)", ErrInvalidProcessQuery, maxProcessUserLen)
	}

	sortBy := strings.ToLower(strings.TrimSpace(opts.SortBy))
	if sortBy == "" {
		sortBy = "cpu"
	}
	switch sortBy {
	case "cpu", "memory", "pid", "name":
	default:
		return nil, fmt.Errorf("%w: invalid sort_by %q: must be cpu, memory, pid, or name", ErrInvalidProcessQuery, opts.SortBy)
	}

	logger.Debug("Process: Listing running processes (sortBy=%s, limit=%d, offset=%d)", sortBy, opts.Limit, opts.Offset)

	// Use ps to get process list with key fields
	// aux format: USER PID %CPU %MEM VSZ RSS TTY STAT START TIME COMMAND
	lines, err := pc.runCommand("/bin/ps", "aux", "--sort=-pcpu")
	if err != nil {
		return nil, fmt.Errorf("failed to list processes: %w", err)
	}

	nameFilter := strings.ToLower(strings.TrimSpace(opts.Name))
	cmdFilter := strings.ToLower(strings.TrimSpace(opts.Command))
	userFilter := strings.TrimSpace(opts.User)
	hasFilter := nameFilter != "" || cmdFilter != "" || opts.PID != nil || userFilter != ""

	matched := make([]dto.ProcessInfo, 0, len(lines))
	for i, line := range lines {
		// Skip header line
		if i == 0 {
			continue
		}

		proc, err := parseProcessLine(line)
		if err != nil {
			continue
		}

		if opts.PID != nil && proc.PID != *opts.PID {
			continue
		}
		if userFilter != "" && proc.User != userFilter {
			continue
		}
		if nameFilter != "" && !strings.Contains(strings.ToLower(proc.Command), nameFilter) {
			continue
		}
		if cmdFilter != "" && !strings.Contains(strings.ToLower(proc.Command), cmdFilter) {
			continue
		}

		matched = append(matched, *proc)
	}

	totalMatches := len(matched)

	// Sort deterministically with PID ascending as tie-breaker so offset pagination is stable.
	sortProcesses(matched, sortBy)

	// Apply offset and limit pagination.
	var page []dto.ProcessInfo
	if opts.Offset >= len(matched) {
		page = make([]dto.ProcessInfo, 0)
	} else {
		end := len(matched)
		if opts.Limit > 0 && opts.Offset+opts.Limit < end {
			end = opts.Offset + opts.Limit
		}
		page = matched[opts.Offset:end]
	}

	hasMore := opts.Limit > 0 && opts.Offset+len(page) < totalMatches

	// Compact defaults to true when any filter is supplied, false for unfiltered top-N calls.
	compact := hasFilter
	if opts.Compact != nil {
		compact = *opts.Compact
	}
	if compact {
		for i := range page {
			page[i].SetCompact(true)
		}
	}

	result := &dto.ProcessList{
		Processes:  page,
		TotalCount: totalMatches,
		Offset:     opts.Offset,
		Limit:      opts.Limit,
		HasMore:    hasMore,
		Compact:    compact,
		Timestamp:  time.Now(),
	}

	logger.Debug("Process: Found %d matching processes (returning %d)", result.TotalCount, len(result.Processes))
	return result, nil
}

// procIOSampleInterval is the delay between the two /proc/<pid>/io reads used
// to derive a per-process I/O rate.
const procIOSampleInterval = 500 * time.Millisecond

// ListProcessIO returns the top processes by current disk I/O rate, derived
// from two samples of /proc/<pid>/io. This is a lightweight, native alternative
// to spawning iotop-c (bundled in Unraid 7.3) and incurs no always-on cost.
func (pc *ProcessController) ListProcessIO(limit int) (*dto.ProcessList, error) {
	if limit < 0 {
		return nil, fmt.Errorf("limit must be non-negative, got %d", limit)
	}
	logger.Debug("Process: Sampling per-process disk I/O (limit=%d)", limit)

	first := sampleProcIO()
	time.Sleep(procIOSampleInterval)
	second := sampleProcIO()

	elapsed := procIOSampleInterval.Seconds()
	result := &dto.ProcessList{
		Processes: make([]dto.ProcessInfo, 0, len(second)),
		Timestamp: time.Now(),
	}

	for pid, cur := range second {
		prev, ok := first[pid]
		if !ok || cur.read < prev.read || cur.write < prev.write {
			continue // process started mid-sample or counters reset
		}

		readRate := uint64(float64(cur.read-prev.read) / elapsed)
		writeRate := uint64(float64(cur.write-prev.write) / elapsed)
		if readRate == 0 && writeRate == 0 {
			continue
		}

		result.Processes = append(result.Processes, dto.ProcessInfo{
			PID:                  pid,
			Command:              readProcComm(pid),
			DiskReadBytesPerSec:  readRate,
			DiskWriteBytesPerSec: writeRate,
		})
	}

	result.TotalCount = len(result.Processes)
	sortProcessesByIO(result.Processes)

	if limit > 0 && limit < len(result.Processes) {
		result.Processes = result.Processes[:limit]
	}

	logger.Debug("Process: %d processes with active I/O", result.TotalCount)
	return result, nil
}

// procIOCounters holds cumulative read/write bytes for a process.
type procIOCounters struct {
	read  uint64
	write uint64
}

// sampleProcIO reads cumulative disk I/O counters for every process from
// /proc/<pid>/io. Processes whose io file is unreadable are skipped.
func sampleProcIO() map[int]procIOCounters {
	samples := make(map[int]procIOCounters)

	entries, err := os.ReadDir("/proc")
	if err != nil {
		return samples
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue // not a PID directory
		}

		// #nosec G304 -- path is /proc/<numeric-pid>/io, bounded to the proc fs.
		data, err := os.ReadFile("/proc/" + entry.Name() + "/io")
		if err != nil {
			continue
		}

		var c procIOCounters
		for line := range strings.SplitSeq(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 {
				continue
			}
			switch fields[0] {
			case "read_bytes:":
				c.read, _ = strconv.ParseUint(fields[1], 10, 64)
			case "write_bytes:":
				c.write, _ = strconv.ParseUint(fields[1], 10, 64)
			}
		}
		samples[pid] = c
	}

	return samples
}

// readProcComm reads the process command name from /proc/<pid>/comm.
func readProcComm(pid int) string {
	// #nosec G304 -- path is /proc/<numeric-pid>/comm, bounded to the proc fs.
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// sortProcessesByIO sorts processes by total disk I/O rate descending.
func sortProcessesByIO(procs []dto.ProcessInfo) {
	sort.Slice(procs, func(i, j int) bool {
		return procs[i].DiskReadBytesPerSec+procs[i].DiskWriteBytesPerSec >
			procs[j].DiskReadBytesPerSec+procs[j].DiskWriteBytesPerSec
	})
}

// parseProcessLine parses a single line from ps aux output.
func parseProcessLine(line string) (*dto.ProcessInfo, error) {
	// ps aux fields: USER PID %CPU %MEM VSZ RSS TTY STAT START TIME COMMAND
	// Fields are whitespace-separated, but COMMAND can contain spaces
	fields := strings.Fields(line)
	if len(fields) < 11 {
		return nil, fmt.Errorf("invalid process line: too few fields")
	}

	pid, err := strconv.Atoi(fields[1])
	if err != nil {
		return nil, fmt.Errorf("invalid PID: %w", err)
	}

	cpuPercent, _ := strconv.ParseFloat(fields[2], 64)
	memPercent, _ := strconv.ParseFloat(fields[3], 64)
	vsz, _ := strconv.ParseUint(fields[4], 10, 64)
	rss, _ := strconv.ParseUint(fields[5], 10, 64)

	// Command is everything from field 10 onwards (may contain spaces)
	command := strings.Join(fields[10:], " ")

	return &dto.ProcessInfo{
		PID:           pid,
		User:          fields[0],
		CPUPercent:    cpuPercent,
		MemoryPercent: memPercent,
		VSZBytes:      vsz * 1024, // VSZ is in KB
		RSSBytes:      rss * 1024, // RSS is in KB
		TTY:           fields[6],
		State:         fields[7],
		Started:       fields[8],
		Time:          fields[9],
		Command:       command,
	}, nil
}

// sortProcesses sorts processes deterministically using PID ascending as tie-breaker.
func sortProcesses(procs []dto.ProcessInfo, sortBy string) {
	switch sortBy {
	case "memory":
		sort.SliceStable(procs, func(i, j int) bool {
			if procs[i].MemoryPercent != procs[j].MemoryPercent {
				return procs[i].MemoryPercent > procs[j].MemoryPercent
			}
			return procs[i].PID < procs[j].PID
		})
	case "pid":
		sort.SliceStable(procs, func(i, j int) bool {
			return procs[i].PID < procs[j].PID
		})
	case "name":
		sort.SliceStable(procs, func(i, j int) bool {
			li := strings.ToLower(procs[i].Command)
			lj := strings.ToLower(procs[j].Command)
			if li != lj {
				return li < lj
			}
			return procs[i].PID < procs[j].PID
		})
	default: // "cpu"
		sort.SliceStable(procs, func(i, j int) bool {
			if procs[i].CPUPercent != procs[j].CPUPercent {
				return procs[i].CPUPercent > procs[j].CPUPercent
			}
			return procs[i].PID < procs[j].PID
		})
	}
}
