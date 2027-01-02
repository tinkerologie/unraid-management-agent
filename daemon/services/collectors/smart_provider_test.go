package collectors

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

// TestSMARTProvider_SingleFlightDeduplicatesConcurrentDiskAndZFS verifies that
// concurrent DiskCollector and ZFSCollector requests for the same physical drive
// trigger exactly ONE smartctl execution and both receive their complete projections.
func TestSMARTProvider_SingleFlightDeduplicatesConcurrentDiskAndZFS(t *testing.T) {
	sysRoot, devRoot := fakeSysfs(t)
	clock := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)

	ataOut := readSmartctlFixture(t, "ata.json")
	started := make(chan struct{})
	release := make(chan struct{})
	var callCount atomic.Int32

	provider := NewSMARTProvider()
	bin := filepath.Join(t.TempDir(), "smartctl")
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	provider.binary = bin
	provider.spinStates = nil
	provider.now = func() time.Time { return clock }
	provider.run = func(_ time.Duration, disk, smartType string) (string, <-chan struct{}, error) {
		n := callCount.Add(1)
		if n == 1 {
			close(started)
		}
		<-release
		done := make(chan struct{})
		close(done)
		if disk == "sdc" && smartType == "sat" {
			return ataOut, done, nil
		}
		return "", done, errors.New("unexpected disk")
	}
	defer provider.Close()

	diskCollector := NewDiskCollector(&domain.Context{})
	diskCollector.sysRoot = sysRoot
	diskCollector.disksIni = filepath.Join(t.TempDir(), "missing.ini")
	diskCollector.runLSBLK = func(context.Context) (string, error) { return `{"blockdevices":[]}`, nil }
	diskCollector.SetSMARTProvider(provider)

	zfsCollector := NewZFSCollector(&domain.Context{})
	zfsCollector.sysRoot = sysRoot
	zfsCollector.devRoot = devRoot
	zfsCollector.disksIni = filepath.Join(t.TempDir(), "missing.ini")
	zfsCollector.SetSMARTProvider(provider)

	disks := []dto.DiskInfo{{ID: "ata_sdc", Name: "disk1", Device: "sdc"}}
	pools := []dto.ZFSPool{{
		Name: "tank",
		VDEVs: []dto.ZFSVdev{{
			Name: "mirror-0",
			Type: "mirror",
			Devices: []dto.ZFSDevice{{
				Name:  "sdc1",
				State: "ONLINE",
			}},
		}},
	}}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		diskCollector.enrichDisks(context.Background(), disks, true)
	}()

	// Wait until the first caller has launched smartctl, then start ZFS concurrently.
	<-started
	go func() {
		defer wg.Done()
		zfsCollector.attachDrives(context.Background(), pools)
	}()

	// Allow ZFS caller to enter single-flight wait before releasing smartctl.
	time.Sleep(25 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := callCount.Load(); got != 1 {
		t.Fatalf("smartctl invocations = %d, want 1 (single-flight deduplication failed)", got)
	}

	// Verify DiskCollector projection.
	if disks[0].SMARTStatus != "PASSED" {
		t.Errorf("DiskInfo.SMARTStatus = %q, want PASSED", disks[0].SMARTStatus)
	}
	if disks[0].PowerOnHours != 14791 || disks[0].PowerCycleCount != 123 {
		t.Errorf("DiskInfo hours/cycles = %d/%d, want 14791/123", disks[0].PowerOnHours, disks[0].PowerCycleCount)
	}
	if got := disks[0].SMARTAttributes["5"]; got.ID != 5 || got.Name != "Reallocated_Sector_Ct" {
		t.Errorf("DiskInfo attribute 5 = %+v", got)
	}

	// Verify ZFSCollector projection.
	if len(pools[0].Drives) != 1 || pools[0].Drives[0].Health == nil {
		t.Fatalf("ZFS drive health missing: %+v", pools[0].Drives)
	}
	h := pools[0].Drives[0].Health
	if h.Protocol != "ATA" || h.MediaType != "ssd" || h.SmartPassed == nil || !*h.SmartPassed {
		t.Errorf("ZFS DriveHealth = %+v", h)
	}
	if h.PowerOnHours == nil || *h.PowerOnHours != 14791 {
		t.Errorf("ZFS PowerOnHours = %v, want 14791", h.PowerOnHours)
	}
}

// TestSMARTProvider_BackToBackReusesCacheAndMultiCallerRetention verifies that
// DiskCollector and ZFSCollector share the 5-minute TTL cache in both directions
// and never evict each other's exclusive drives.
func TestSMARTProvider_BackToBackReusesCacheAndMultiCallerRetention(t *testing.T) {
	clock := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	runner := &fakeSmartctl{outputs: map[string]string{
		"sdb":     readSmartctlFixture(t, "scsi.json"),
		"sdc":     readSmartctlFixture(t, "ata.json"),
		"nvme0n1": readSmartctlFixture(t, "nvme.json"),
	}}
	provider := newTestCache(t, runner, &clock)
	defer provider.Close()

	diskRefs := []diskRef{
		{name: "sdb", generation: "7", smartType: "scsi"},
		{name: "sdc", generation: "7", smartType: "sat"},
	}
	zfsRefs := []diskRef{
		{name: "sdb", generation: "7", smartType: "scsi"},
		{name: "nvme0n1", generation: "7", smartType: "nvme"},
	}

	// 1. DiskCollector polls sdb + sdc -> 2 smartctl calls.
	diskRes := provider.LookupDiskSMART(context.Background(), SMARTCallerDisk, diskRefs)
	if calls := runner.takeCalls(); !sameSet(calls, []string{"sdb", "sdc"}) {
		t.Fatalf("Disk first lookup calls = %v, want [sdb sdc]", calls)
	}
	if diskRes["sdb"] == nil || diskRes["sdb"].Status != "PASSED" || diskRes["sdc"] == nil || diskRes["sdc"].Status != "PASSED" {
		t.Fatalf("Disk first lookup result = %+v", diskRes)
	}

	// 2. ZFSCollector polls sdb + nvme0n1 1 minute later -> ONLY nvme0n1 runs; sdb is cached, sdc is NOT evicted!
	clock = clock.Add(time.Minute)
	zfsRes := provider.LookupDriveHealth(context.Background(), SMARTCallerZFS, zfsRefs)
	if calls := runner.takeCalls(); !sameSet(calls, []string{"nvme0n1"}) {
		t.Fatalf("ZFS lookup calls = %v, want only [nvme0n1]", calls)
	}
	if zfsRes["sdb"] == nil || zfsRes["sdb"].Protocol != "SCSI" {
		t.Errorf("ZFS sdb from shared cache = %+v", zfsRes["sdb"])
	}
	if zfsRes["nvme0n1"] == nil || zfsRes["nvme0n1"].MediaType != "nvme" {
		t.Errorf("ZFS nvme0n1 = %+v", zfsRes["nvme0n1"])
	}

	// 3. DiskCollector polls sdb + sdc again 1 minute later -> ZERO calls (sdc was NOT evicted by ZFS!).
	clock = clock.Add(time.Minute)
	diskRes = provider.LookupDiskSMART(context.Background(), SMARTCallerDisk, diskRefs)
	if calls := runner.takeCalls(); len(calls) != 0 {
		t.Fatalf("Disk second lookup calls = %v, want 0 (ZFS must not evict Disk-only drives)", calls)
	}
	if diskRes["sdc"] == nil || diskRes["sdc"].PowerOnHours != 14791 {
		t.Errorf("Disk sdc after ZFS lookup = %+v", diskRes["sdc"])
	}

	// 4. Releasing ZFS caller drops ZFS-only nvme0n1 while preserving shared sdb and Disk-only sdc.
	provider.ReleaseCaller(SMARTCallerZFS)
	provider.mu.Lock()
	_, hasNVMe := provider.entries["nvme0n1"]
	_, hasSDB := provider.entries["sdb"]
	_, hasSDC := provider.entries["sdc"]
	provider.mu.Unlock()
	if hasNVMe {
		t.Error("nvme0n1 should be pruned after ZFS caller release")
	}
	if !hasSDB || !hasSDC {
		t.Errorf("Disk caller entries should survive ZFS release: sdb=%v sdc=%v", hasSDB, hasSDC)
	}
}

// TestSMARTProvider_DiskseqInvalidationAndCallerCancelIsolation verifies both
// diskseq replacement invalidation across Disk+ZFS and that one caller canceling
// its context does not abort a sibling caller joined on the same single-flight.
func TestSMARTProvider_DiskseqInvalidationAndCallerCancelIsolation(t *testing.T) {
	clock := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)

	t.Run("diskseq change immediately invalidates both Disk and ZFS views", func(t *testing.T) {
		runner := &fakeSmartctl{outputs: map[string]string{
			"sdc": readSmartctlFixture(t, "ata.json"),
		}}
		provider := newTestCache(t, runner, &clock)
		defer provider.Close()

		refV1 := []diskRef{{name: "sdc", generation: "10", smartType: "sat"}}
		got := provider.LookupDiskSMART(context.Background(), SMARTCallerDisk, refV1)
		if got["sdc"] == nil || got["sdc"].Status != "PASSED" {
			t.Fatalf("v1 Disk SMART = %+v", got["sdc"])
		}
		runner.takeCalls()

		// Swap drive under sdc (new diskseq "11") with failing output within TTL.
		runner.mu.Lock()
		runner.outputs["sdc"] = `{"smartctl":{"exit_status":8},"device":{"protocol":"ATA"},"model_name":"NEW","smart_status":{"passed":false}}`
		runner.mu.Unlock()

		refV2 := []diskRef{{name: "sdc", generation: "11", smartType: "sat"}}
		gotV2 := provider.LookupDiskSMART(context.Background(), SMARTCallerDisk, refV2)
		if calls := runner.takeCalls(); len(calls) != 1 {
			t.Fatalf("replacement disk calls = %v, want 1", calls)
		}
		if gotV2["sdc"] == nil || gotV2["sdc"].Status != "FAILED" || gotV2["sdc"].ExitStatus != 8 {
			t.Fatalf("v2 Disk SMART = %+v, want FAILED/8", gotV2["sdc"])
		}
		// ZFS sees the new drive's health from the shared cache without another smartctl call.
		zfsV2 := provider.LookupDriveHealth(context.Background(), SMARTCallerZFS, refV2)
		if calls := runner.takeCalls(); len(calls) != 0 {
			t.Fatalf("ZFS v2 calls = %v, want 0", calls)
		}
		if zfsV2["sdc"] == nil || zfsV2["sdc"].Model != "NEW" || zfsV2["sdc"].SmartPassed == nil || *zfsV2["sdc"].SmartPassed {
			t.Errorf("ZFS v2 DriveHealth = %+v", zfsV2["sdc"])
		}
	})

	t.Run("caller A cancel does not abort caller B joined on the same flight", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		scsiOut := readSmartctlFixture(t, "scsi.json")

		provider := NewSMARTProvider()
		bin := filepath.Join(t.TempDir(), "smartctl")
		if err := os.WriteFile(bin, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		provider.binary = bin
		provider.spinStates = nil
		provider.now = func() time.Time { return clock }
		provider.run = func(_ time.Duration, _, _ string) (string, <-chan struct{}, error) {
			close(started)
			<-release
			done := make(chan struct{})
			close(done)
			return scsiOut, done, nil
		}
		defer provider.Close()

		ref := []diskRef{{name: "sdb", generation: "7", smartType: "scsi"}}
		ctxA, cancelA := context.WithCancel(context.Background())

		doneA := make(chan map[string]*DiskSMARTData, 1)
		go func() {
			doneA <- provider.LookupDiskSMART(ctxA, SMARTCallerDisk, ref)
		}()

		<-started
		doneB := make(chan map[string]*dto.DriveHealth, 1)
		go func() {
			doneB <- provider.LookupDriveHealth(context.Background(), SMARTCallerZFS, ref)
		}()
		time.Sleep(20 * time.Millisecond)

		// Cancel caller A; it must exit promptly while caller B still gets the result.
		cancelA()
		select {
		case resA := <-doneA:
			if resA != nil {
				t.Errorf("canceled caller A returned %+v, want nil", resA)
			}
		case <-time.After(time.Second):
			t.Fatal("canceled caller A did not return promptly")
		}

		close(release)
		select {
		case resB := <-doneB:
			if resB["sdb"] == nil || resB["sdb"].Protocol != "SCSI" {
				t.Errorf("caller B result = %+v, want SCSI health", resB["sdb"])
			}
		case <-time.After(time.Second):
			t.Fatal("caller B did not receive single-flight result")
		}
	})
}

// TestSMARTProvider_CloseContextRespectsDeadline verifies shutdown draining.
func TestSMARTProvider_CloseContextRespectsDeadline(t *testing.T) {
	clock := time.Now()
	reaped := make(chan struct{})
	release := sync.OnceFunc(func() { close(reaped) })
	defer release()

	runner := &fakeSmartctl{
		outputs:  map[string]string{"sdb": readSmartctlFixture(t, "scsi.json")},
		inflight: map[string]chan struct{}{"sdb": reaped},
	}
	provider := newTestCache(t, runner, &clock)
	provider.LookupDriveHealth(context.Background(), SMARTCallerZFS, refs("sdb"))

	shortCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if err := provider.CloseContext(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CloseContext with stuck reaper = %v, want DeadlineExceeded", err)
	}

	release()
	if err := provider.CloseContext(context.Background()); err != nil {
		t.Fatalf("CloseContext after reaper finished = %v, want nil", err)
	}
}

// TestSMARTProvider_SpunDownAndUSBDrivesSkipped verifies DiskCollector never
// wakes spun-down drives or queries USB flash drives.
func TestSMARTProvider_SpunDownAndUSBDrivesSkipped(t *testing.T) {
	sysRoot, _ := fakeSysfs(t)
	clock := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	runner := &fakeSmartctl{outputs: map[string]string{
		"sdb": readSmartctlFixture(t, "scsi.json"),
		"sdc": readSmartctlFixture(t, "ata.json"),
	}}
	provider := newTestCache(t, runner, &clock)
	defer provider.Close()

	disksIni := filepath.Join(t.TempDir(), "disks.ini")
	content := `["disk1"]
name="disk1"
device="sdc"
spundown="1"
["disk2"]
name="disk2"
device="sdb"
spundown="0"
["flash"]
name="flash"
device="sdu"
`
	if err := os.WriteFile(disksIni, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	provider.spinStates = func() map[string]bool { return unraidSpinStates(disksIni) }

	c := NewDiskCollector(&domain.Context{})
	c.sysRoot = sysRoot
	c.disksIni = disksIni
	c.runLSBLK = func(context.Context) (string, error) { return `{"blockdevices":[]}`, nil }
	c.SetSMARTProvider(provider)

	disks := []dto.DiskInfo{
		{ID: "ata_sdc", Name: "disk1", Device: "sdc", SpinState: "standby"},
		{ID: "sas_sdb", Name: "disk2", Device: "sdb", SpinState: "active"},
		{ID: "usb_sdu", Name: "flash", Device: "sdu"},
	}
	c.enrichDisks(context.Background(), disks, true)

	if calls := runner.takeCalls(); !sameSet(calls, []string{"sdb"}) {
		t.Fatalf("smartctl calls = %v, want only [sdb] (must skip spun-down sdc and USB sdu)", calls)
	}
	if disks[0].SMARTStatus != "UNKNOWN" {
		t.Errorf("spun-down disk SMARTStatus = %q, want UNKNOWN", disks[0].SMARTStatus)
	}
	if disks[1].SMARTStatus != "PASSED" {
		t.Errorf("active disk SMARTStatus = %q, want PASSED", disks[1].SMARTStatus)
	}
	if disks[2].SMARTStatus != "UNKNOWN" {
		t.Errorf("USB disk SMARTStatus = %q, want UNKNOWN", disks[2].SMARTStatus)
	}
}

// TestSMARTProvider_FailurePreservesLastKnownHealthAndReportsDiskError verifies
// that a failed smartctl call does not clobber valid DriveHealth and reports
// UNKNOWN + exit status on DiskInfo.
func TestSMARTProvider_FailurePreservesLastKnownHealthAndReportsDiskError(t *testing.T) {
	clock := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	runner := &fakeSmartctl{outputs: map[string]string{
		"sdc": readSmartctlFixture(t, "ata.json"),
	}}
	provider := newTestCache(t, runner, &clock)
	defer provider.Close()

	ref := []diskRef{{name: "sdc", generation: "7", smartType: "sat"}}
	firstZFS := provider.LookupDriveHealth(context.Background(), SMARTCallerZFS, ref)
	if firstZFS["sdc"] == nil || firstZFS["sdc"].SmartPassed == nil || !*firstZFS["sdc"].SmartPassed {
		t.Fatalf("initial health = %+v", firstZFS["sdc"])
	}
	runner.takeCalls()

	// After TTL, smartctl fails with open-failed (exit 2): DiskInfo reports error,
	// and ZFS last-known DriveHealth must remain intact (not clobbered).
	runner.mu.Lock()
	runner.outputs["sdc"] = readSmartctlFixture(t, "open-failed.json")
	runner.mu.Unlock()
	clock = clock.Add(driveHealthTTL)

	diskRes := provider.LookupDiskSMART(context.Background(), SMARTCallerDisk, ref)
	if diskRes["sdc"] == nil || diskRes["sdc"].Status != "UNKNOWN" || diskRes["sdc"].ExitStatus != 2 {
		t.Errorf("failed DiskSMARTData = %+v, want UNKNOWN/exit=2", diskRes["sdc"])
	}

	zfsAfter := provider.LookupDriveHealth(context.Background(), SMARTCallerZFS, ref)
	if zfsAfter["sdc"] == nil || zfsAfter["sdc"].Model != "Micron_5400_MTFDDAK7T6TGA" {
		t.Errorf("ZFS DriveHealth was clobbered after failed read: %+v", zfsAfter["sdc"])
	}

	// After next TTL, exit bit 2 (SMARTExitCommandFailed=4) with valid device JSON:
	// DiskInfo preserves exit-bit-2 rejection (UNKNOWN/exit=4, no attributes),
	// while ZFSCollector still preserves DriveHealth parsing from the JSON payload.
	runner.mu.Lock()
	runner.outputs["sdc"] = `{"smartctl":{"exit_status":4},"device":{"protocol":"ATA"},"model_name":"UPDATED","smart_status":{"passed":true},"temperature":{"current":41}}`
	runner.mu.Unlock()
	clock = clock.Add(driveHealthTTL)

	diskBit2 := provider.LookupDiskSMART(context.Background(), SMARTCallerDisk, ref)
	if diskBit2["sdc"] == nil || diskBit2["sdc"].Status != "UNKNOWN" || diskBit2["sdc"].ExitStatus != 4 || len(diskBit2["sdc"].Attributes) != 0 {
		t.Errorf("bit-2 DiskSMARTData = %+v, want UNKNOWN/exit=4 without attributes", diskBit2["sdc"])
	}
	zfsBit2 := provider.LookupDriveHealth(context.Background(), SMARTCallerZFS, ref)
	if zfsBit2["sdc"] == nil || zfsBit2["sdc"].Model != "UPDATED" || zfsBit2["sdc"].TemperatureCelsius == nil || *zfsBit2["sdc"].TemperatureCelsius != 41 {
		t.Errorf("bit-2 ZFS DriveHealth = %+v, want parsed DriveHealth with Model=UPDATED and Temp=41", zfsBit2["sdc"])
	}
}

// TestSMARTProvider_ConcurrentLookupsAndCloseRaceFree verifies that calling
// Close() concurrently with active Disk and ZFS lookups never panics or races
// on the internal WaitGroups.
func TestSMARTProvider_ConcurrentLookupsAndCloseRaceFree(t *testing.T) {
	for range 20 {
		clock := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
		runner := &fakeSmartctl{outputs: map[string]string{
			"sdb": readSmartctlFixture(t, "scsi.json"),
			"sdc": readSmartctlFixture(t, "ata.json"),
		}}
		provider := newTestCache(t, runner, &clock)

		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			provider.LookupDiskSMART(context.Background(), SMARTCallerDisk, []diskRef{
				{name: "sdb", generation: "1", smartType: "scsi"},
				{name: "sdc", generation: "1", smartType: "sat"},
			})
		}()
		go func() {
			defer wg.Done()
			provider.LookupDriveHealth(context.Background(), SMARTCallerZFS, []diskRef{
				{name: "sdb", generation: "1", smartType: "scsi"},
			})
		}()
		go func() {
			defer wg.Done()
			provider.Close()
		}()
		wg.Wait()
	}
}

func TestSMARTProvider_DefensiveAndEdgeCases(t *testing.T) {
	// Nil receiver guards must never panic.
	var nilProvider *SMARTProvider
	nilProvider.Close()
	if err := nilProvider.CloseContext(context.Background()); err != nil {
		t.Errorf("nil CloseContext = %v", err)
	}
	nilProvider.ReleaseCaller(SMARTCallerDisk)
	if got := nilProvider.LookupDriveHealth(context.Background(), SMARTCallerZFS, nil); got != nil {
		t.Errorf("nil LookupDriveHealth = %v", got)
	}
	if got := nilProvider.LookupDiskSMART(context.Background(), SMARTCallerDisk, nil); got != nil {
		t.Errorf("nil LookupDiskSMART = %v", got)
	}
	if got := nilProvider.LookupSingleDiskSMART(context.Background(), diskRef{name: "sdb"}); got != nil {
		t.Errorf("nil LookupSingleDiskSMART = %v", got)
	}

	// ApplyToDisk and clone handle nil and empty status cleanly.
	var nilData *DiskSMARTData
	if nilData.clone() != nil {
		t.Error("nil clone should return nil")
	}
	nilData.ApplyToDisk(&dto.DiskInfo{})
	emptyStatus := &DiskSMARTData{}
	disk := &dto.DiskInfo{SMARTStatus: "PASSED"}
	emptyStatus.ApplyToDisk(disk)
	if disk.SMARTStatus != "UNKNOWN" {
		t.Errorf("ApplyToDisk empty status = %q, want UNKNOWN", disk.SMARTStatus)
	}

	// runSmartctlBinary rejects invalid disk names and unsupported smart types.
	if _, _, err := runSmartctlBinary(context.Background(), "/bin/false", time.Second, "../bad", "sat"); err == nil {
		t.Error("expected error for invalid disk name")
	}
	if _, _, err := runSmartctlBinary(context.Background(), "/bin/false", time.Second, "sda", "badtype"); err == nil {
		t.Error("expected error for unsupported smartType")
	}

	// describeDisk rejects invalid device names.
	if ref := describeDisk("/sys", "../bad", nil); ref.smartType != "" {
		t.Errorf("describeDisk invalid name = %+v", ref)
	}

	// CloseContext(nil) completes cleanly and closed provider skips subsequent lookups.
	p := NewSMARTProvider()
	p.binary = filepath.Join(t.TempDir(), "smartctl")
	if err := os.WriteFile(p.binary, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := p.CloseContext(nil); err != nil { //nolint:staticcheck // intentionally testing nil context fallback
		t.Fatalf("CloseContext(nil) = %v", err)
	}
	if got := p.LookupDiskSMART(context.Background(), SMARTCallerDisk, refs("sdb")); got != nil {
		t.Errorf("closed LookupDiskSMART = %v, want nil", got)
	}
	if got := p.LookupSingleDiskSMART(context.Background(), diskRef{name: "sdb", smartType: "scsi"}); got != nil {
		t.Errorf("closed LookupSingleDiskSMART = %v, want nil", got)
	}

	// Missing binary returns nil on DiskSMART lookups too.
	pMissing := NewSMARTProvider()
	pMissing.binary = filepath.Join(t.TempDir(), "does-not-exist")
	if got := pMissing.LookupDiskSMART(context.Background(), SMARTCallerDisk, refs("sdb")); got != nil {
		t.Errorf("missing binary LookupDiskSMART = %v", got)
	}
	if got := pMissing.LookupSingleDiskSMART(context.Background(), diskRef{name: "sdb", smartType: "scsi"}); got != nil {
		t.Errorf("missing binary LookupSingleDiskSMART = %v", got)
	}

	// DiskCollector default sysRootPath and nil smartProvider Close/enrichWithSMARTData.
	bareDisk := &DiskCollector{}
	if bareDisk.sysRootPath() != "/sys" {
		t.Errorf("sysRootPath() = %q, want /sys", bareDisk.sysRootPath())
	}
	bareDisk.enrichWithSMARTData(context.Background(), &dto.DiskInfo{Device: "sda"})
	bareDisk.Close()
	(&ZFSCollector{}).Close()

	// Fallback ATA attribute numeric parsing when raw.string is non-numeric/empty.
	jsonRawValOnly := `{"smartctl":{"exit_status":0},"device":{"protocol":"ATA"},"model_name":"M","smart_status":{"passed":true},` +
		`"ata_smart_attributes":{"table":[{"id":0,"name":"Zero"},{"id":9,"name":"Power_On_Hours","raw":{"value":1234,"string":""}},` +
		`{"id":12,"name":"Power_Cycle_Count","raw":{"value":56,"string":"bad"}}]}}`
	_, dData, _, err := parseSmartctlJSONFull(jsonRawValOnly, nil, time.Now())
	if err != nil || dData == nil || dData.PowerOnHours != 1234 || dData.PowerCycleCount != 56 {
		t.Errorf("raw.value fallback = (%+v, err=%v), want 1234/56", dData, err)
	}
}

// TestSMARTProvider_ReleaseCallerPreservesStuckInflightGuard verifies that
// restarting a collector (ReleaseCaller pruning its cached entry) does not
// drop the per-drive guard for an unreaped stuck smartctl process.
func TestSMARTProvider_ReleaseCallerPreservesStuckInflightGuard(t *testing.T) {
	clock := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	stuck := make(chan struct{})
	release := sync.OnceFunc(func() { close(stuck) })

	runner := &fakeSmartctl{
		outputs:  map[string]string{"sdb": readSmartctlFixture(t, "scsi.json")},
		inflight: map[string]chan struct{}{"sdb": stuck},
	}
	provider := newTestCache(t, runner, &clock)
	defer func() {
		release()
		provider.Close()
	}()

	// ZFS is the sole caller for sdb; smartctl returns but the OS process stays stuck.
	provider.LookupDriveHealth(context.Background(), SMARTCallerZFS, refs("sdb"))
	if calls := runner.takeCalls(); len(calls) != 1 {
		t.Fatalf("initial calls = %v, want 1", calls)
	}

	// Simulate ZFS collector restart: ReleaseCaller prunes the cached entry.
	provider.ReleaseCaller(SMARTCallerZFS)
	provider.mu.Lock()
	_, cached := provider.entries["sdb"]
	provider.mu.Unlock()
	if cached {
		t.Fatal("cached entry for sdb should have been pruned on ReleaseCaller")
	}

	// Restarted ZFS collector queries sdb while the first process is still stuck:
	// must NOT spawn a second smartctl.
	provider.LookupDriveHealth(context.Background(), SMARTCallerZFS, refs("sdb"))
	if calls := runner.takeCalls(); len(calls) != 0 {
		t.Fatalf("calls after ReleaseCaller while process still stuck = %v, want 0", calls)
	}

	// Once the stuck process is reaped, the per-drive guard clears and reads resume.
	release()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		provider.mu.Lock()
		_, stillInflight := provider.inflight["sdb"]
		provider.mu.Unlock()
		if !stillInflight {
			break
		}
		time.Sleep(time.Millisecond)
	}

	clock = clock.Add(driveHealthTTL)
	got := provider.LookupDriveHealth(context.Background(), SMARTCallerZFS, refs("sdb"))
	if calls := runner.takeCalls(); len(calls) != 1 {
		t.Fatalf("calls after stuck process reaped = %v, want 1", calls)
	}
	if got["sdb"] == nil || got["sdb"].Protocol != "SCSI" {
		t.Errorf("health after reap = %+v, want SCSI health", got["sdb"])
	}
}
