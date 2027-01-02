package collectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/ini.v1"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	// driveHealthTTL is how long a disk's SMART reading is reused before
	// smartctl is run again. SMART values change slowly; this keeps the cost
	// at one smartctl run per drive every five minutes across all collectors.
	driveHealthTTL = 5 * time.Minute
	// driveHealthTimeout bounds one smartctl run.
	driveHealthTimeout = 15 * time.Second
	// driveHealthWorkers bounds how many smartctl processes exist at once,
	// including ones that timed out but have not exited yet.
	driveHealthWorkers = 4
)

// SMARTCaller identifies a collector sharing SMARTProvider so each caller's
// active disk set is tracked independently without evicting another caller's entries.
type SMARTCaller string

const (
	// SMARTCallerDefault is used for standalone lookups without a named collector scope.
	SMARTCallerDefault SMARTCaller = ""
	// SMARTCallerDisk identifies DiskCollector.
	SMARTCallerDisk SMARTCaller = "disk"
	// SMARTCallerZFS identifies ZFSCollector.
	SMARTCallerZFS SMARTCaller = "zfs"
)

// blockDeviceName matches a kernel block device name such as sda or nvme0n1.
var blockDeviceName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// lowPowerMessage matches smartctl's "Device is in STANDBY mode, exit(2)"
// (also SLEEP, LOW POWER, IDLE_B... for SCSI), printed when -n skipped the drive.
var lowPowerMessage = regexp.MustCompile(`^Device is in .+ mode, exit\(\d+\)`)

// ataReportedUncorrect is ATA SMART attribute 187 (Reported_Uncorrect).
const ataReportedUncorrect = 187

// DiskSMARTData is the dto.DiskInfo SMART projection derived from a single
// `smartctl -j -a` invocation.
type DiskSMARTData struct {
	Status          string
	ExitStatus      int
	ExitCompleted   bool
	Attributes      map[string]dto.SMARTAttribute
	PowerOnHours    uint64
	PowerCycleCount uint64
	Standby         bool
	Failed          bool
	CollectedAt     time.Time
}

func failedDiskSMART(exitStatus int, completed bool) *DiskSMARTData {
	return &DiskSMARTData{
		Status:        "UNKNOWN",
		ExitStatus:    exitStatus,
		ExitCompleted: completed,
		Failed:        true,
	}
}

// clone returns a deep copy of DiskSMARTData so callers cannot mutate cached maps.
func (d *DiskSMARTData) clone() *DiskSMARTData {
	if d == nil {
		return nil
	}
	cp := *d
	if len(d.Attributes) > 0 {
		cp.Attributes = make(map[string]dto.SMARTAttribute, len(d.Attributes))
		maps.Copy(cp.Attributes, d.Attributes)
	}
	return &cp
}

// ApplyToDisk copies the projected SMART fields onto disk without mutating cached data.
func (d *DiskSMARTData) ApplyToDisk(disk *dto.DiskInfo) {
	if disk == nil || d == nil {
		return
	}
	if d.Status != "" {
		disk.SMARTStatus = d.Status
	} else {
		disk.SMARTStatus = "UNKNOWN"
	}
	if d.ExitCompleted {
		disk.SMARTExitStatus = d.ExitStatus
	}
	if len(d.Attributes) > 0 {
		attrs := make(map[string]dto.SMARTAttribute, len(d.Attributes))
		maps.Copy(attrs, d.Attributes)
		disk.SMARTAttributes = attrs
	} else {
		disk.SMARTAttributes = nil
	}
	disk.PowerOnHours = d.PowerOnHours
	disk.PowerCycleCount = d.PowerCycleCount
}

// diskRef is a disk to read SMART data from.
type diskRef struct {
	name string // kernel name, e.g. sdb or nvme0n1
	// generation is the kernel's diskseq for the disk. It changes when the
	// disk is replaced or re-probed, even under the same name, so a cached
	// reading is never attributed to a different drive. Empty when unknown.
	generation string
	// smartType is the smartctl -d type (nvme, sat or scsi), chosen from
	// sysfs so smartctl does not probe the drive to detect it. Empty means
	// the disk is never read: USB bridges may ignore the standby check, and
	// smartctl's SCSI power check cannot fail closed (a stopped drive can
	// look active), so a rotational SCSI disk is read only when Unraid
	// manages it and reports its spin state.
	smartType string
	// asleep is true when Unraid reports the disk spun down. It is not read.
	asleep bool
	// unraidOnly is true for a rotational SCSI disk: it may only be read
	// while Unraid manages it and reports it spinning.
	unraidOnly bool
}

// unraidSpinStates returns which disks Unraid reports as spun down, keyed
// by kernel device name, from disks.ini. Unraid tracks spin state for every
// array and pool device, including spin-downs from its UI, its timers and
// this agent's API. Disks Unraid does not manage, and disks whose spundown
// value is not "0" or "1", are absent.
func unraidSpinStates(path string) map[string]bool {
	cfg, err := ini.Load(path)
	if err != nil {
		return nil
	}
	states := make(map[string]bool)
	for _, section := range cfg.Sections() {
		device := strings.Trim(section.Key("device").String(), `"`)
		if device == "" {
			continue
		}
		switch strings.Trim(section.Key("spundown").String(), `"`) {
		case "0":
			states[device] = false
		case "1":
			states[device] = true
		}
		// Any other value (or none) leaves the disk out: its state is unknown.
	}
	return states
}

// describeDisk works out how to read a disk's SMART data from sysfs and
// Unraid's spin states (see unraidSpinStates), without touching the disk.
func describeDisk(sysRoot, disk string, spinStates map[string]bool) diskRef {
	ref := diskRef{name: disk}
	if !blockDeviceName.MatchString(disk) {
		return ref
	}
	block := filepath.Join(sysRoot, "class", "block", disk)
	if seq, err := os.ReadFile(filepath.Join(block, "diskseq")); err == nil { // #nosec G304 -- sysfs path built from a validated kernel device name
		ref.generation = strings.TrimSpace(string(seq))
	}
	spunDown, managed := spinStates[disk]
	ref.asleep = spunDown
	real, err := filepath.EvalSymlinks(block)
	switch {
	case err != nil || strings.Contains(real, "/usb"):
	case strings.HasPrefix(disk, "nvme"):
		ref.smartType = "nvme"
	case strings.HasPrefix(disk, "sd"):
		// libata disks (also SATA disks behind a SAS HBA's SATL) report "ATA".
		vendor, _ := os.ReadFile(filepath.Join(block, "device", "vendor"))        // #nosec G304 -- sysfs path built from a validated kernel device name
		rotational, _ := os.ReadFile(filepath.Join(block, "queue", "rotational")) // #nosec G304 -- sysfs path built from a validated kernel device name
		switch {
		case strings.TrimSpace(string(vendor)) == "ATA":
			ref.smartType = "sat"
		case strings.TrimSpace(string(rotational)) == "0":
			ref.smartType = "scsi"
		default:
			// Rotational, or unknown: treat as rotational.
			ref.unraidOnly = true
			if managed {
				ref.smartType = "scsi"
			}
		}
	}
	return ref
}

// smartctlRunner runs smartctl for one disk and returns its stdout. The
// channel is closed once the process has been reaped.
type smartctlRunner func(timeout time.Duration, disk, smartType string) (string, <-chan struct{}, error)

// runSmartctlBinary reads a disk's SMART data as JSON without waking it from
// standby. The device type is given explicitly so smartctl does not send
// detection commands before its power-mode check, and for ATA the check fails
// closed: when CHECK POWER MODE is unsupported or returns an unknown value,
// smartctl exits (status 3) instead of reading the drive.
func runSmartctlBinary(ctx context.Context, binary string, timeout time.Duration, disk, smartType string) (string, <-chan struct{}, error) {
	if !blockDeviceName.MatchString(disk) {
		done := make(chan struct{})
		close(done)
		return "", done, fmt.Errorf("invalid block device name %q", disk)
	}
	switch smartType {
	case "nvme", "sat", "scsi":
	default:
		done := make(chan struct{})
		close(done)
		return "", done, fmt.Errorf("unsupported smartctl device type %q", smartType)
	}
	return lib.ExecCommandStdoutGuarded(ctx, timeout,
		binary, "-j", "-a", "-n", "standby,2,3", "-d", smartType, "/dev/"+disk)
}

type smartFlight struct {
	generation string
	done       chan struct{}
}

type flightJob struct {
	ref    diskRef
	entry  *smartEntry
	flight *smartFlight
}

// smartEntry is the cached SMART state of one physical disk shared across callers.
type smartEntry struct {
	generation string           // kernel diskseq the entry belongs to
	health     *dto.DriveHealth // last successful DriveHealth projection, nil if none
	disk       *DiskSMARTData   // latest DiskInfo SMART projection, nil if none
	standby    bool             // asleep at the last attempt
	attempted  time.Time        // last time smartctl was run
	call       *smartFlight     // non-nil while an active refresh goroutine is running
}

// SMARTProvider shares per-drive SMART polling, caching, single-flight
// deduplication, worker-slot bounding, and process reaping across collectors
// (DiskCollector and ZFSCollector).
type SMARTProvider struct {
	mu      sync.Mutex
	binary  string
	ttl     time.Duration
	timeout time.Duration
	// slots bounds the smartctl processes alive at once. A slot is held until
	// the process has been reaped, not just until it timed out.
	slots   chan struct{}
	workers sync.WaitGroup
	reapers sync.WaitGroup
	stopCh  chan struct{}
	closed  bool

	// spinStates returns Unraid's current spin states (see unraidSpinStates).
	// Checked again right before each smartctl run so a disk spun down while
	// waiting for a worker slot is never woken. nil skips the check.
	spinStates  func() map[string]bool
	now         func() time.Time
	run         smartctlRunner
	entries     map[string]*smartEntry
	inflight    map[string]<-chan struct{} // per-drive unreaped smartctl guard; survives entry pruning
	callerDisks map[SMARTCaller]map[string]struct{}
}

// NewSMARTProvider creates a shared SMARTProvider with default 5-minute TTL,
// 15-second per-drive timeout, and 4 bounded smartctl worker slots.
// Construction allocates no OS or background resources.
func NewSMARTProvider() *SMARTProvider {
	return &SMARTProvider{
		binary:      constants.SmartctlBin,
		ttl:         driveHealthTTL,
		timeout:     driveHealthTimeout,
		slots:       make(chan struct{}, driveHealthWorkers),
		stopCh:      make(chan struct{}),
		spinStates:  func() map[string]bool { return unraidSpinStates(constants.DisksIni) },
		now:         time.Now,
		entries:     make(map[string]*smartEntry),
		inflight:    make(map[string]<-chan struct{}),
		callerDisks: make(map[SMARTCaller]map[string]struct{}),
	}
}

// Close cancels pending SMART work and waits until all workers and in-flight
// smartctl child processes have been reaped.
func (p *SMARTProvider) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		if p.stopCh != nil {
			close(p.stopCh)
		}
	}
	p.mu.Unlock()

	// All p.workers.Go calls happen under p.mu while !p.closed, so Wait here
	// cannot race with Add. All p.reapers.Go calls happen inside workers, so
	// waiting on workers before reapers prevents any reapers Add/Wait race too.
	p.workers.Wait()
	p.reapers.Wait()
}

// CloseContext cancels pending SMART work and waits for all workers and
// in-flight smartctl processes to be reaped, or returns ctx.Err() if the
// context expires first.
func (p *SMARTProvider) CloseContext(ctx context.Context) error {
	if p == nil {
		return nil
	}
	if ctx == nil {
		p.Close()
		return nil
	}
	done := make(chan struct{})
	go func() {
		p.Close()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ReleaseCaller clears a caller's tracked disk set and prunes entries no
// longer referenced by any remaining caller.
func (p *SMARTProvider) ReleaseCaller(caller SMARTCaller) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.callerDisks, caller)
	p.pruneUnreferencedLocked()
}

// LookupDriveHealth returns ZFS DriveHealth projections for the requested disks,
// refreshing stale entries while deduplicating concurrent requests across callers.
func (p *SMARTProvider) LookupDriveHealth(ctx context.Context, caller SMARTCaller, disks []diskRef) map[string]*dto.DriveHealth {
	if p == nil {
		return nil
	}
	if _, err := os.Stat(p.binary); err != nil {
		return nil
	}
	entries := p.ensureRefreshed(ctx, caller, disks, true)
	if entries == nil {
		return nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	result := make(map[string]*dto.DriveHealth, len(entries))
	for disk, entry := range entries {
		switch {
		case entry.health != nil:
			health := *entry.health
			health.Standby = entry.standby
			result[disk] = &health
		case entry.standby:
			result[disk] = &dto.DriveHealth{Standby: true}
		}
	}
	return result
}

func projectEntryDiskSMART(entry *smartEntry) *DiskSMARTData {
	if entry == nil {
		return nil
	}
	if entry.disk != nil {
		return entry.disk.clone()
	}
	if entry.standby {
		return &DiskSMARTData{
			Status:  "UNKNOWN",
			Standby: true,
		}
	}
	return nil
}

// LookupDiskSMART returns DiskInfo SMART projections for the requested disks,
// sharing single-flight execution and the 5-minute TTL cache with ZFSCollector.
func (p *SMARTProvider) LookupDiskSMART(ctx context.Context, caller SMARTCaller, disks []diskRef) map[string]*DiskSMARTData {
	if p == nil {
		return nil
	}
	if _, err := os.Stat(p.binary); err != nil {
		return nil
	}
	entries := p.ensureRefreshed(ctx, caller, disks, true)
	if entries == nil {
		return nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	result := make(map[string]*DiskSMARTData, len(entries))
	for disk, entry := range entries {
		if data := projectEntryDiskSMART(entry); data != nil {
			result[disk] = data
		}
	}
	return result
}

// LookupSingleDiskSMART reads or reuses cached SMART data for a single disk
// without altering any batch caller's tracked disk set.
func (p *SMARTProvider) LookupSingleDiskSMART(ctx context.Context, ref diskRef) *DiskSMARTData {
	if p == nil {
		return nil
	}
	if _, err := os.Stat(p.binary); err != nil {
		return nil
	}
	entries := p.ensureRefreshed(ctx, SMARTCallerDefault, []diskRef{ref}, false)
	if entries == nil {
		return nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	return projectEntryDiskSMART(entries[ref.name])
}

func (p *SMARTProvider) ensureRefreshed(ctx context.Context, caller SMARTCaller, disks []diskRef, replaceCallerSet bool) map[string]*smartEntry {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	if p.entries == nil {
		p.entries = make(map[string]*smartEntry)
	}
	if p.inflight == nil {
		p.inflight = make(map[string]<-chan struct{})
	}
	if p.callerDisks == nil {
		p.callerDisks = make(map[SMARTCaller]map[string]struct{})
	}
	if p.stopCh == nil {
		p.stopCh = make(chan struct{})
	}
	if p.now == nil {
		p.now = time.Now
	}

	now := p.now()
	wantedEntries := make(map[string]*smartEntry, len(disks))
	wantedNames := make(map[string]struct{}, len(disks))
	var toLaunch []flightJob
	var toWait []*smartFlight

	for _, ref := range disks {
		if _, dup := wantedEntries[ref.name]; dup || !blockDeviceName.MatchString(ref.name) {
			continue
		}
		wantedNames[ref.name] = struct{}{}

		entry := p.entries[ref.name]
		if entry == nil || entry.generation != ref.generation {
			// New disk, or kernel diskseq changed (replacement/re-probe):
			// invalidate cached data for the previous drive immediately.
			entry = &smartEntry{generation: ref.generation}
			p.entries[ref.name] = entry
		}
		wantedEntries[ref.name] = entry

		if ref.asleep {
			// Keep last DriveHealth for ZFS; reset attempted so spin-up reads immediately.
			entry.standby = true
			entry.attempted = time.Time{}
			entry.disk = &DiskSMARTData{
				Status:  "UNKNOWN",
				Standby: true,
			}
			continue
		}

		if ref.smartType == "" {
			continue
		}

		// Join an already in-flight refresh for the same physical drive and generation.
		if entry.call != nil && entry.call.generation == ref.generation {
			toWait = append(toWait, entry.call)
			continue
		}

		if !entry.attempted.IsZero() && now.Sub(entry.attempted) < p.ttl {
			continue
		}

		if ch := p.inflight[ref.name]; ch != nil && !closed(ch) {
			// A previous smartctl process for this disk is still stuck/unreaped;
			// don't pile up another process even after caller release or restart.
			continue
		}

		flight := &smartFlight{
			generation: ref.generation,
			done:       make(chan struct{}),
		}
		entry.call = flight
		toLaunch = append(toLaunch, flightJob{ref: ref, entry: entry, flight: flight})
		toWait = append(toWait, flight)
	}

	if replaceCallerSet {
		p.callerDisks[caller] = wantedNames
		p.pruneUnreferencedLocked()
	}

	// Register and launch workers while still holding p.mu and !p.closed so
	// Close() can never race p.workers.Wait() against p.workers.Add().
	if len(toLaunch) > 0 {
		p.launchRefreshesLocked(p.stopCh, toLaunch, now)
	}
	p.mu.Unlock()

	for _, flight := range toWait {
		select {
		case <-flight.done:
		case <-ctx.Done():
			return nil
		}
	}
	return wantedEntries
}

// pruneUnreferencedLocked removes entries not referenced by any active caller
// (unless a refresh flight is currently running for that entry). Caller holds p.mu.
func (p *SMARTProvider) pruneUnreferencedLocked() {
	for disk, entry := range p.entries {
		if entry.call != nil {
			continue
		}
		referenced := false
		for _, disks := range p.callerDisks {
			if _, ok := disks[disk]; ok {
				referenced = true
				break
			}
		}
		if !referenced {
			delete(p.entries, disk)
		}
	}
}

// launchRefreshesLocked spawns bounded refresh workers while p.mu is held.
func (p *SMARTProvider) launchRefreshesLocked(stopCh <-chan struct{}, jobs []flightJob, now time.Time) {
	queueTimer := time.NewTimer(p.timeout)
	queueDone := make(chan struct{})
	var batchWG sync.WaitGroup
	for _, job := range jobs {
		batchWG.Add(1)
		p.workers.Go(func() {
			defer batchWG.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.LogPanicWithStack("SMART provider worker", r)
				}
			}()
			p.runFlight(stopCh, queueDone, job, now)
		})
	}
	p.workers.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("SMART provider batch timer", r)
			}
		}()
		select {
		case <-queueTimer.C:
			close(queueDone)
		case <-stopCh:
			queueTimer.Stop()
			close(queueDone)
		case <-waitGroupDone(&batchWG):
			queueTimer.Stop()
			return
		}
		batchWG.Wait()
	})
}

func waitGroupDone(wg *sync.WaitGroup) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		wg.Wait()
		close(ch)
	}()
	return ch
}

func (p *SMARTProvider) runFlight(stopCh, queueDone <-chan struct{}, job flightJob, now time.Time) {
	defer func() {
		p.mu.Lock()
		if cur := p.entries[job.ref.name]; cur != nil && cur.call == job.flight {
			cur.call = nil
		}
		p.mu.Unlock()
		close(job.flight.done)
	}()

	select {
	case p.slots <- struct{}{}:
	case <-queueDone:
		return
	case <-stopCh:
		return
	}

	// Double-check Unraid spin state right before spawning smartctl so a disk
	// spun down (or removed from Unraid management) while waiting for a slot
	// is never woken.
	if p.spinStates != nil {
		spunDown, managed := p.spinStates()[job.ref.name]
		if spunDown || (job.ref.unraidOnly && !managed) {
			<-p.slots
			return
		}
	}

	flightCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-stopCh:
			cancel()
		case <-flightCtx.Done():
		}
	}()

	out, done, runErr := p.executeSmartctl(flightCtx, job.ref.name, job.ref.smartType)
	if done != nil && !closed(done) {
		p.mu.Lock()
		if p.inflight == nil {
			p.inflight = make(map[string]<-chan struct{})
		}
		p.inflight[job.ref.name] = done
		p.mu.Unlock()
	}
	diskName := job.ref.name
	p.reapers.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogPanicWithStack("SMART provider reaper", r)
			}
		}()
		if done != nil {
			<-done
			p.mu.Lock()
			if p.inflight[diskName] == done {
				delete(p.inflight, diskName)
			}
			p.mu.Unlock()
		}
		<-p.slots
	})

	health, diskData, standby, parseErr := parseSmartctlJSONFull(out, runErr, now)
	if parseErr != nil {
		logger.Debug("SMART: read of %s (-d %s) failed: %v (smartctl: %v)",
			job.ref.name, job.ref.smartType, parseErr, runErr)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	cur := p.entries[job.ref.name]
	if cur != job.entry || cur.generation != job.flight.generation {
		// Entry was replaced (e.g. diskseq changed) while smartctl ran: discard stale data.
		return
	}

	cur.attempted = now
	if diskData != nil {
		cur.disk = diskData
	}
	switch {
	case standby:
		cur.standby = true
	case health != nil:
		cur.health = health
		cur.standby = false
	}
}

func (p *SMARTProvider) executeSmartctl(ctx context.Context, disk, smartType string) (string, <-chan struct{}, error) {
	if p.run != nil {
		return p.run(p.timeout, disk, smartType)
	}
	return runSmartctlBinary(ctx, p.binary, p.timeout, disk, smartType)
}

// closed reports whether ch has been closed.
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// smartExitStatus returns smartctl's exit status from the error ExecCommand
// returned. completed is false when smartctl did not run to its own exit, as
// with a timeout, a start failure or a signal.
func smartExitStatus(err error) (status int, completed bool) {
	if err == nil {
		return 0, true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
		return exitErr.ExitCode(), true
	}
	return 0, false
}

// smartctlJSON is the subset of `smartctl -j -a` output the agent uses for both
// ZFS DriveHealth and DiskInfo SMART projections.
type smartctlJSON struct {
	Smartctl struct {
		ExitStatus int `json:"exit_status"`
		Messages   []struct {
			String string `json:"string"`
		} `json:"messages"`
	} `json:"smartctl"`
	Device struct {
		Protocol string `json:"protocol"`
	} `json:"device"`
	ModelName    string `json:"model_name"`
	RotationRate *int   `json:"rotation_rate"`
	SmartStatus  *struct {
		Passed *bool `json:"passed"`
	} `json:"smart_status"`
	Temperature *struct {
		Current *int `json:"current"`
	} `json:"temperature"`
	PowerOnTime *struct {
		Hours *uint64 `json:"hours"`
	} `json:"power_on_time"`
	PowerCycleCount *uint64 `json:"power_cycle_count"`
	NVMeLog         *struct {
		CriticalWarning *int    `json:"critical_warning"`
		AvailableSpare  *int    `json:"available_spare"`
		PercentageUsed  *int    `json:"percentage_used"`
		MediaErrors     *uint64 `json:"media_errors"`
		PowerOnHours    *uint64 `json:"power_on_hours"`
		PowerCycles     *uint64 `json:"power_cycles"`
	} `json:"nvme_smart_health_information_log"`
	SCSIErrors *struct {
		Read   *scsiErrorCounters `json:"read"`
		Write  *scsiErrorCounters `json:"write"`
		Verify *scsiErrorCounters `json:"verify"`
	} `json:"scsi_error_counter_log"`
	SCSIStartStop *struct {
		AccumulatedStartStopCycles *uint64 `json:"accumulated_start_stop_cycles"`
	} `json:"scsi_start_stop_cycle_counter"`
	ATAAttributes *struct {
		Table []struct {
			ID         int    `json:"id"`
			Name       string `json:"name"`
			Value      int    `json:"value"`
			Worst      int    `json:"worst"`
			Thresh     int    `json:"thresh"`
			WhenFailed string `json:"when_failed"`
			Raw        struct {
				Value  *uint64 `json:"value"`
				String string  `json:"string"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
}

type scsiErrorCounters struct {
	TotalUncorrected *uint64 `json:"total_uncorrected_errors"`
}

// parseSmartctlJSONFull projects both dto.DriveHealth and DiskSMARTData from
// a single `smartctl -j -a -n standby,2,3` execution while preserving
// smartctl(8) exit-status bitmask semantics and ZFS DriveHealth parsing.
func parseSmartctlJSONFull(out string, runErr error, now time.Time) (*dto.DriveHealth, *DiskSMARTData, bool, error) {
	procExit, procCompleted := smartExitStatus(runErr)
	if !procCompleted {
		if runErr != nil {
			return nil, failedDiskSMART(0, false), false, runErr
		}
		return nil, failedDiskSMART(0, false), false, errors.New("smartctl did not complete")
	}

	if strings.TrimSpace(out) == "" {
		return nil, failedDiskSMART(procExit, true), false, errors.New("no output")
	}

	var raw smartctlJSON
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		// A value that does not fit its field (e.g. a 128-bit NVMe counter)
		// only loses that field; anything else is unusable output.
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &typeErr) {
			return nil, failedDiskSMART(procExit, true), false, fmt.Errorf("parse smartctl JSON: %w", err)
		}
	}

	exitStatus := procExit
	if exitStatus == 0 && raw.Smartctl.ExitStatus != 0 {
		exitStatus = raw.Smartctl.ExitStatus
	}

	for _, msg := range raw.Smartctl.Messages {
		switch {
		case lowPowerMessage.MatchString(msg.String):
			disk := &DiskSMARTData{
				Status:        "UNKNOWN",
				ExitStatus:    exitStatus,
				ExitCompleted: true,
				Standby:       true,
			}
			return nil, disk, true, nil
		case strings.HasPrefix(msg.String, "CHECK POWER MODE"):
			return nil, failedDiskSMART(exitStatus, true), false,
				fmt.Errorf("power mode unknown, drive not read: %s", strings.TrimSpace(msg.String))
		}
	}

	if exitStatus&(dto.SMARTExitCommandLine|dto.SMARTExitDeviceOpen) != 0 {
		return nil, failedDiskSMART(exitStatus, true), false,
			fmt.Errorf("smartctl open/cli error (exit status %d)", exitStatus)
	}

	if raw.Device.Protocol == "" && raw.ModelName == "" {
		return nil, failedDiskSMART(exitStatus, true), false,
			fmt.Errorf("no device data (exit status %d)", exitStatus)
	}

	failing := exitStatus&dto.SMARTExitDiskFailing != 0

	// ZFS DriveHealth is parsed whenever device data is present, even when
	// bit 2 (SMARTExitCommandFailed) is set by an optional log page failure.
	health := projectDriveHealth(&raw, failing, now)

	// DiskInfo preserves smartctl(8) exit-bit semantics: bit 2 without bit 3
	// leaves SMARTStatus UNKNOWN with no attributes while recording SMARTExitStatus.
	if exitStatus&dto.SMARTExitCommandFailed != 0 && !failing {
		return health, failedDiskSMART(exitStatus, true), false,
			fmt.Errorf("smartctl command failed (exit status %d)", exitStatus)
	}

	disk := projectDiskSMART(&raw, exitStatus, failing, now)
	return health, disk, false, nil
}

func projectDriveHealth(raw *smartctlJSON, failing bool, now time.Time) *dto.DriveHealth {
	health := &dto.DriveHealth{
		Model:       strings.TrimSpace(raw.ModelName),
		Protocol:    raw.Device.Protocol,
		CollectedAt: now,
	}
	switch {
	case raw.Device.Protocol == "NVMe":
		health.MediaType = "nvme"
	case raw.RotationRate != nil && *raw.RotationRate == 0:
		health.MediaType = "ssd"
	case raw.RotationRate != nil:
		health.MediaType = "hdd"
	}
	if raw.SmartStatus != nil {
		health.SmartPassed = raw.SmartStatus.Passed
	}
	if failing {
		health.SmartPassed = new(false)
	}
	if raw.Temperature != nil {
		health.TemperatureCelsius = raw.Temperature.Current
	}
	if raw.PowerOnTime != nil {
		health.PowerOnHours = raw.PowerOnTime.Hours
	}
	if log := raw.NVMeLog; log != nil {
		health.PercentageUsed = log.PercentageUsed
		health.AvailableSpare = log.AvailableSpare
		health.CriticalWarning = log.CriticalWarning
		health.MediaErrors = log.MediaErrors
	}
	if scsi := raw.SCSIErrors; scsi != nil {
		health.MediaErrors = sumUncorrected(scsi.Read, scsi.Write, scsi.Verify)
	}
	if ata := raw.ATAAttributes; ata != nil && health.MediaErrors == nil {
		for _, attr := range ata.Table {
			if attr.ID == ataReportedUncorrect {
				health.MediaErrors = attr.Raw.Value
				break
			}
		}
	}
	return health
}

func projectDiskSMART(raw *smartctlJSON, exitStatus int, failing bool, now time.Time) *DiskSMARTData {
	disk := &DiskSMARTData{
		Status:        "UNKNOWN",
		ExitStatus:    exitStatus,
		ExitCompleted: true,
		CollectedAt:   now,
	}

	if raw.SmartStatus != nil && raw.SmartStatus.Passed != nil {
		if *raw.SmartStatus.Passed {
			disk.Status = "PASSED"
		} else {
			disk.Status = "FAILED"
		}
	}
	if failing {
		disk.Status = "FAILED"
	}

	var ataPowerOnHours, ataPowerCycles *uint64
	if raw.ATAAttributes != nil && len(raw.ATAAttributes.Table) > 0 {
		attrs := make(map[string]dto.SMARTAttribute, len(raw.ATAAttributes.Table))
		for _, a := range raw.ATAAttributes.Table {
			if a.ID <= 0 {
				continue
			}
			rawValue := a.Raw.String
			if rawValue == "" && a.Raw.Value != nil {
				rawValue = strconv.FormatUint(*a.Raw.Value, 10)
			}
			attr := dto.SMARTAttribute{
				ID:         a.ID,
				Name:       a.Name,
				Value:      a.Value,
				Worst:      a.Worst,
				Threshold:  a.Thresh,
				WhenFailed: a.WhenFailed,
				RawValue:   rawValue,
			}
			attrs[strconv.Itoa(a.ID)] = attr

			switch a.ID {
			case 9:
				if v, ok := parseATAAttrUint64(a.Raw.String, a.Raw.Value); ok {
					ataPowerOnHours = &v
				}
			case 12:
				if v, ok := parseATAAttrUint64(a.Raw.String, a.Raw.Value); ok {
					ataPowerCycles = &v
				}
			}
		}
		if len(attrs) > 0 {
			disk.Attributes = attrs
		}
	}

	switch {
	case raw.PowerOnTime != nil && raw.PowerOnTime.Hours != nil:
		disk.PowerOnHours = *raw.PowerOnTime.Hours
	case raw.NVMeLog != nil && raw.NVMeLog.PowerOnHours != nil:
		disk.PowerOnHours = *raw.NVMeLog.PowerOnHours
	case ataPowerOnHours != nil:
		disk.PowerOnHours = *ataPowerOnHours
	}

	switch {
	case raw.PowerCycleCount != nil:
		disk.PowerCycleCount = *raw.PowerCycleCount
	case raw.NVMeLog != nil && raw.NVMeLog.PowerCycles != nil:
		disk.PowerCycleCount = *raw.NVMeLog.PowerCycles
	case ataPowerCycles != nil:
		disk.PowerCycleCount = *ataPowerCycles
	case raw.SCSIStartStop != nil && raw.SCSIStartStop.AccumulatedStartStopCycles != nil:
		disk.PowerCycleCount = *raw.SCSIStartStop.AccumulatedStartStopCycles
	}

	return disk
}

func parseATAAttrUint64(rawString string, rawVal *uint64) (uint64, bool) {
	if fields := strings.Fields(rawString); len(fields) > 0 {
		if v, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
			return v, true
		}
	}
	if rawVal != nil {
		return *rawVal, true
	}
	return 0, false
}

// sumUncorrected adds the SCSI uncorrected-error counters that are present,
// or returns nil when none are.
func sumUncorrected(logs ...*scsiErrorCounters) *uint64 {
	var total uint64
	found := false
	for _, l := range logs {
		if l != nil && l.TotalUncorrected != nil {
			total += *l.TotalUncorrected
			found = true
		}
	}
	if !found {
		return nil
	}
	return &total
}
