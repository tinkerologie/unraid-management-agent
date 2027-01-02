package collectors

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

func TestNewDiskCollector(t *testing.T) {
	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}

	collector := NewDiskCollector(ctx)

	if collector == nil {
		t.Fatal("NewDiskCollector() returned nil")
	}

	if collector.ctx != ctx {
		t.Error("DiskCollector context not set correctly")
	}
}

func TestDiskCollectorCollectSkipsWhenAlreadyRunning(t *testing.T) {
	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}
	collector := NewDiskCollector(ctx)

	collector.mu.Lock()
	defer collector.mu.Unlock()

	done := make(chan struct{})
	go func() {
		collector.Collect()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Collect() blocked while collector mutex was already held")
	}
}

// TestSafeBlockSizeConversion tests that the int64 to uint64 conversion
// for stat.Bsize is safe and doesn't cause integer overflow issues.
// This tests the fix for gosec G115 (CWE-190).
func TestSafeBlockSizeConversion(t *testing.T) {
	tests := []struct {
		name   string
		bsize  int64
		blocks uint64
		want   uint64
	}{
		{
			name:   "typical 4KB block size",
			bsize:  4096,
			blocks: 1000000,
			want:   4096000000,
		},
		{
			name:   "512 byte block size (old systems)",
			bsize:  512,
			blocks: 1000000,
			want:   512000000,
		},
		{
			name:   "1KB block size",
			bsize:  1024,
			blocks: 1000000,
			want:   1024000000,
		},
		{
			name:   "8KB block size (some filesystems)",
			bsize:  8192,
			blocks: 1000000,
			want:   8192000000,
		},
		{
			name:   "zero blocks",
			bsize:  4096,
			blocks: 0,
			want:   0,
		},
		{
			name:   "large block count (100TB filesystem)",
			bsize:  4096,
			blocks: 27487790694, // ~100TB with 4KB blocks
			want:   112589990682624,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// This mirrors the safe conversion pattern used in the code:
			// bsize := uint64(stat.Bsize)
			// totalBytes := stat.Blocks * bsize
			bsize := uint64(tt.bsize)
			got := tt.blocks * bsize

			if got != tt.want {
				t.Errorf("block size conversion = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestStatfsConversion tests the actual syscall.Statfs_t conversion pattern
// used in the disk collector for calculating filesystem sizes.
func TestStatfsConversion(t *testing.T) {
	// Create a mock Statfs_t structure
	stat := syscall.Statfs_t{
		Bsize:  4096,
		Blocks: 1000000,
		Bfree:  500000,
		Bavail: 450000,
	}

	// Safe conversion pattern (as used in disk.go)
	//nolint:gosec // G115: Bsize is always positive on Linux systems
	bsize := uint64(stat.Bsize)
	totalBytes := stat.Blocks * bsize
	freeBytes := stat.Bfree * bsize
	availBytes := stat.Bavail * bsize // Available bytes (for non-root users)
	usedBytes := totalBytes - freeBytes

	// Verify Bavail is used (available space for unprivileged users)
	if availBytes != 450000*4096 {
		t.Errorf("Expected availBytes %d, got %d", 450000*4096, availBytes)
	}

	expectedTotal := uint64(4096000000)
	expectedFree := uint64(2048000000)
	expectedUsed := uint64(2048000000)

	if totalBytes != expectedTotal {
		t.Errorf("totalBytes = %d, want %d", totalBytes, expectedTotal)
	}
	if freeBytes != expectedFree {
		t.Errorf("freeBytes = %d, want %d", freeBytes, expectedFree)
	}
	if usedBytes != expectedUsed {
		t.Errorf("usedBytes = %d, want %d", usedBytes, expectedUsed)
	}
}

// TestUsagePercentCalculation tests the usage percentage calculation
func TestUsagePercentCalculation(t *testing.T) {
	tests := []struct {
		name    string
		total   uint64
		used    uint64
		wantMin float64
		wantMax float64
	}{
		{
			name:    "50% usage",
			total:   1000,
			used:    500,
			wantMin: 49.9,
			wantMax: 50.1,
		},
		{
			name:    "0% usage (empty)",
			total:   1000,
			used:    0,
			wantMin: -0.1,
			wantMax: 0.1,
		},
		{
			name:    "100% usage (full)",
			total:   1000,
			used:    1000,
			wantMin: 99.9,
			wantMax: 100.1,
		},
		{
			name:    "33% usage",
			total:   3000,
			used:    1000,
			wantMin: 33.0,
			wantMax: 34.0,
		},
		{
			name:    "zero total (edge case)",
			total:   0,
			used:    0,
			wantMin: -0.1,
			wantMax: 0.1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var usagePercent float64
			if tt.total > 0 {
				usagePercent = float64(tt.used) / float64(tt.total) * 100
			}

			if usagePercent < tt.wantMin || usagePercent > tt.wantMax {
				t.Errorf("usagePercent = %f, want between %f and %f", usagePercent, tt.wantMin, tt.wantMax)
			}
		})
	}
}

// TestDiskSpinStateValues tests valid spin state values
func TestDiskSpinStateValues(t *testing.T) {
	validStates := []string{"active", "standby", "unknown"}

	for _, state := range validStates {
		t.Run(state, func(t *testing.T) {
			// Verify the state is a valid string
			if state == "" {
				t.Error("spin state should not be empty")
			}
		})
	}
}

// TestDiskStatusValues tests valid disk status values
func TestDiskStatusValues(t *testing.T) {
	validStatuses := []string{
		"DISK_OK",
		"DISK_NP",
		"DISK_NP_DSBL",
		"DISK_DSBL",
		"DISK_NEW",
		"DISK_INVALID",
		"DISK_WRONG",
		"DISK_EMULATED",
	}

	for _, status := range validStatuses {
		t.Run(status, func(t *testing.T) {
			// These are the known Unraid disk statuses
			if status == "" {
				t.Error("status should not be empty")
			}
		})
	}
}

// TestParseDiskKeyValue tests parsing of disk INI key-value pairs
func TestParseDiskKeyValue(t *testing.T) {
	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}
	collector := NewDiskCollector(ctx)

	tests := []struct {
		name       string
		line       string
		checkField string
		expected   any
	}{
		{
			name:       "parse name",
			line:       "name=disk1",
			checkField: "name",
			expected:   "disk1",
		},
		{
			name:       "parse device",
			line:       "device=sda",
			checkField: "device",
			expected:   "sda",
		},
		{
			name:       "parse id",
			line:       `id="WDC_WD40EFAX"`,
			checkField: "id",
			expected:   "WDC_WD40EFAX",
		},
		{
			name:       "parse status",
			line:       "status=DISK_OK",
			checkField: "status",
			expected:   "DISK_OK",
		},
		{
			name:       "parse size (kibibytes to bytes)",
			line:       "size=1000",
			checkField: "size",
			expected:   uint64(1024000), // 1000 KiB * 1024 bytes
		},
		{
			name:       "parse temperature",
			line:       "temp=35",
			checkField: "temp",
			expected:   35.0,
		},
		{
			name:       "parse temperature wildcard",
			line:       "temp=*",
			checkField: "temp",
			expected:   nil, // "*" means temperature unavailable
		},
		{
			name:       "parse numErrors",
			line:       "numErrors=5",
			checkField: "errors",
			expected:   5,
		},
		{
			name:       "parse spindownDelay",
			line:       "spindownDelay=30",
			checkField: "spindown",
			expected:   30,
		},
		{
			name:       "ignore partition format",
			line:       "format=GPT: 4KiB-aligned",
			checkField: "format",
			expected:   "",
		},
		{
			name:       "invalid line (no equals)",
			line:       "invalid line",
			checkField: "none",
			expected:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			disk := &dto.DiskInfo{}
			collector.parseDiskKeyValue(disk, tt.line)

			switch tt.checkField {
			case "name":
				if disk.Name != tt.expected.(string) {
					t.Errorf("Name = %q, want %q", disk.Name, tt.expected)
				}
			case "device":
				if disk.Device != tt.expected.(string) {
					t.Errorf("Device = %q, want %q", disk.Device, tt.expected)
				}
			case "id":
				if disk.ID != tt.expected.(string) {
					t.Errorf("ID = %q, want %q", disk.ID, tt.expected)
				}
			case "status":
				if disk.Status != tt.expected.(string) {
					t.Errorf("Status = %q, want %q", disk.Status, tt.expected)
				}
			case "size":
				if disk.Size != tt.expected.(uint64) {
					t.Errorf("Size = %d, want %d", disk.Size, tt.expected)
				}
			case "temp":
				if (tt.expected == nil && disk.Temperature != nil) || (tt.expected != nil && (disk.Temperature == nil || *disk.Temperature != tt.expected.(float64))) {
					t.Errorf("Temperature = %v, want %v", disk.Temperature, tt.expected)
				}
			case "errors":
				if disk.SMARTErrors != tt.expected.(int) {
					t.Errorf("SMARTErrors = %d, want %d", disk.SMARTErrors, tt.expected)
				}
			case "spindown":
				if disk.SpindownDelay != tt.expected.(int) {
					t.Errorf("SpindownDelay = %d, want %d", disk.SpindownDelay, tt.expected)
				}
			case "format":
				if disk.FileSystem != tt.expected.(string) {
					t.Errorf("FileSystem = %q, want %q", disk.FileSystem, tt.expected)
				}
			case "none":
				// Line should be ignored
			}
		})
	}
}

func TestParseDisksINIFrom(t *testing.T) {
	ctx := &domain.Context{Hub: domain.NewEventBus(10)}
	collector := NewDiskCollector(ctx)

	t.Run("parses multiple disk sections", func(t *testing.T) {
		const ini = `["parity"]
name="parity"
device="sdb"
status="DISK_OK"
size="3907018532"
temp="34"
format="xfs"

["disk1"]
name="disk1"
device="sdc"
status="DISK_OK"
size="1000"
temp="*"
`
		disks, err := collector.parseDisksINIFrom(strings.NewReader(ini))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(disks) != 2 {
			t.Fatalf("expected 2 disks, got %d", len(disks))
		}
		if disks[0].Name != "parity" || disks[0].Device != "sdb" {
			t.Errorf("disk[0] = %+v, want parity/sdb", disks[0])
		}
		if disks[0].Temperature == nil || *disks[0].Temperature != 34 {
			t.Errorf("disk[0] temp = %v, want 34", disks[0].Temperature)
		}
		if disks[1].Name != "disk1" {
			t.Errorf("disk[1].Name = %q, want disk1", disks[1].Name)
		}
		// size=1000 KiB -> 1024000 bytes
		if disks[1].Size != 1024000 {
			t.Errorf("disk[1].Size = %d, want 1024000", disks[1].Size)
		}
		// temp="*" is unavailable -> temperature stays nil
		if disks[1].Temperature != nil {
			t.Errorf("disk[1] temp = %v, want nil (unavailable)", disks[1].Temperature)
		}
	})

	t.Run("empty input yields no disks", func(t *testing.T) {
		disks, err := collector.parseDisksINIFrom(strings.NewReader(""))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(disks) != 0 {
			t.Errorf("expected 0 disks, got %d", len(disks))
		}
	})

	t.Run("key-value lines before any section are ignored", func(t *testing.T) {
		const ini = `name="orphan"
device="sdz"

["disk1"]
name="disk1"
`
		disks, err := collector.parseDisksINIFrom(strings.NewReader(ini))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(disks) != 1 {
			t.Fatalf("expected 1 disk, got %d", len(disks))
		}
		if disks[0].Name != "disk1" {
			t.Errorf("disk[0].Name = %q, want disk1", disks[0].Name)
		}
	})

	t.Run("final section is captured", func(t *testing.T) {
		const ini = `["only"]
name="only"
device="sda"`
		disks, err := collector.parseDisksINIFrom(strings.NewReader(ini))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(disks) != 1 || disks[0].Name != "only" {
			t.Fatalf("expected single disk 'only', got %+v", disks)
		}
	})
}

// TestDescribeDiskNVMe verifies sysfs-based NVMe device detection.
func TestDescribeDiskNVMe(t *testing.T) {
	sysRoot, _ := fakeSysfs(t)
	if ref := describeDisk(sysRoot, "nvme0n1", nil); ref.smartType != "nvme" {
		t.Errorf("describeDisk(nvme0n1).smartType = %q, want %q", ref.smartType, "nvme")
	}
	if ref := describeDisk(sysRoot, "sdb", nil); ref.smartType != "scsi" {
		t.Errorf("describeDisk(sdb).smartType = %q, want %q", ref.smartType, "scsi")
	}
	if ref := describeDisk(sysRoot, "sdc", nil); ref.smartType != "sat" {
		t.Errorf("describeDisk(sdc).smartType = %q, want %q", ref.smartType, "sat")
	}
}

// TestDiskFilesystemTypes tests common filesystem type values
func TestDiskFilesystemTypes(t *testing.T) {
	validFilesystems := []string{
		"xfs",
		"btrfs",
		"ext4",
		"vfat",
		"ntfs",
		"zfs",
		"reiserfs",
	}

	for _, fs := range validFilesystems {
		t.Run(fs, func(t *testing.T) {
			if fs == "" {
				t.Error("filesystem type should not be empty")
			}
		})
	}
}

// TestDiskSMARTStatus tests valid SMART status values
func TestDiskSMARTStatus(t *testing.T) {
	validStatuses := []string{"PASSED", "FAILED", "UNKNOWN"}

	for _, status := range validStatuses {
		t.Run(status, func(t *testing.T) {
			if status == "" {
				t.Error("SMART status should not be empty")
			}
		})
	}
}

// TestParseModelSerialFromID tests parsing of model and serial from disk ID (Issue #56)
func TestParseModelSerialFromID(t *testing.T) {
	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}
	collector := NewDiskCollector(ctx)

	tests := []struct {
		name        string
		diskID      string
		wantModel   string
		wantSerial  string
		shouldParse bool // whether we expect successful parsing
	}{
		{
			name:        "simple model_serial format",
			diskID:      "WUH721816ALE6L4_2CGV0URP",
			wantModel:   "WUH721816ALE6L4",
			wantSerial:  "2CGV0URP",
			shouldParse: true,
		},
		{
			name:        "model with vendor prefix",
			diskID:      "WDC_WD100EFAX-68LHPN0_JEKV15MZ",
			wantModel:   "WDC WD100EFAX-68LHPN0",
			wantSerial:  "JEKV15MZ",
			shouldParse: true,
		},
		{
			name:        "Seagate disk",
			diskID:      "ST8000VN004-2M2101_WKD08FP6",
			wantModel:   "ST8000VN004-2M2101",
			wantSerial:  "WKD08FP6",
			shouldParse: true,
		},
		{
			name:        "NVMe SSD with underscores in model",
			diskID:      "SPCC_M.2_PCIe_SSD_A240910N4M051200021",
			wantModel:   "SPCC M.2 PCIe SSD",
			wantSerial:  "A240910N4M051200021",
			shouldParse: true,
		},
		{
			name:        "USB drive with simple name",
			diskID:      "Ultra_Fit",
			wantModel:   "", // Can't reliably parse - "Fit" doesn't look like a serial
			wantSerial:  "",
			shouldParse: false,
		},
		{
			name:        "empty ID",
			diskID:      "",
			wantModel:   "",
			wantSerial:  "",
			shouldParse: false,
		},
		{
			name:        "ID without underscore",
			diskID:      "SingleWord",
			wantModel:   "",
			wantSerial:  "",
			shouldParse: false,
		},
		{
			name:        "Samsung NVMe",
			diskID:      "Samsung_SSD_980_PRO_1TB_S5GXNF0T123456K",
			wantModel:   "Samsung SSD 980 PRO 1TB",
			wantSerial:  "S5GXNF0T123456K",
			shouldParse: true,
		},
		{
			name:        "HGST disk",
			diskID:      "HGST_HUH721212ALE604_8HJ8XXXX",
			wantModel:   "HGST HUH721212ALE604",
			wantSerial:  "8HJ8XXXX",
			shouldParse: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			disk := &dto.DiskInfo{ID: tt.diskID}
			collector.parseModelSerialFromID(disk)

			if tt.shouldParse {
				if disk.Model != tt.wantModel {
					t.Errorf("Model = %q, want %q", disk.Model, tt.wantModel)
				}
				if disk.SerialNumber != tt.wantSerial {
					t.Errorf("SerialNumber = %q, want %q", disk.SerialNumber, tt.wantSerial)
				}
			} else {
				// When parsing should fail, model and serial should remain empty
				if disk.Model != "" && disk.Model != tt.wantModel {
					t.Errorf("Model = %q, expected empty or %q for unparsable ID", disk.Model, tt.wantModel)
				}
				if disk.SerialNumber != "" && disk.SerialNumber != tt.wantSerial {
					t.Errorf("SerialNumber = %q, expected empty or %q for unparsable ID", disk.SerialNumber, tt.wantSerial)
				}
			}
		})
	}
}

// TestEnrichWithModelAndSerialNoDevice tests enrichment when device is empty
func TestEnrichWithModelAndSerialNoDevice(t *testing.T) {
	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}
	collector := NewDiskCollector(ctx)

	// Test with empty device - should still try to parse from ID
	disk := &dto.DiskInfo{
		ID:     "WUH721816ALE6L4_2CGV0URP",
		Device: "", // No device, can't read from sysfs
	}

	collector.enrichWithModelAndSerial(disk)

	// Should fall back to parsing from ID
	if disk.Model != "WUH721816ALE6L4" {
		t.Errorf("Model = %q, want %q", disk.Model, "WUH721816ALE6L4")
	}
	if disk.SerialNumber != "2CGV0URP" {
		t.Errorf("SerialNumber = %q, want %q", disk.SerialNumber, "2CGV0URP")
	}
}

func TestResolveZFSPoolName(t *testing.T) {
	poolUsages := map[string]zfsPoolUsage{
		"cache":    {},
		"fastpool": {},
		"cache2":   {},
	}

	tests := []struct {
		name     string
		disk     dto.DiskInfo
		pools    map[string]zfsPoolUsage
		wantPool string
		wantOK   bool
	}{
		{
			name:     "exact pool name match",
			disk:     dto.DiskInfo{Name: "cache"},
			pools:    poolUsages,
			wantPool: "cache",
			wantOK:   true,
		},
		{
			name: "mirror member resolves by stripping suffix digits",
			disk: dto.DiskInfo{Name: "cache2"},
			pools: map[string]zfsPoolUsage{
				"cache": {},
			},
			wantPool: "cache",
			wantOK:   true,
		},
		{
			name: "other pool member resolves by stripping suffix digits",
			disk: dto.DiskInfo{Name: "fastpool2"},
			pools: map[string]zfsPoolUsage{
				"fastpool": {},
			},
			wantPool: "fastpool",
			wantOK:   true,
		},
		{
			name:     "non matching disk name does not resolve",
			disk:     dto.DiskInfo{Name: "disk1"},
			pools:    poolUsages,
			wantPool: "",
			wantOK:   false,
		},
		{
			name: "exact pool name wins before stripping digits",
			disk: dto.DiskInfo{Name: "cache2"},
			pools: map[string]zfsPoolUsage{
				"cache2": {},
				"cache":  {},
			},
			wantPool: "cache2",
			wantOK:   true,
		},
		{
			name:     "mount point can resolve pool",
			disk:     dto.DiskInfo{Name: "member1", MountPoint: "/mnt/cache/appdata"},
			pools:    poolUsages,
			wantPool: "cache",
			wantOK:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotPool, gotOK := resolveZFSPoolName(&tt.disk, tt.pools)
			if gotOK != tt.wantOK {
				t.Fatalf("resolveZFSPoolName() ok = %v, want %v", gotOK, tt.wantOK)
			}
			if gotPool != tt.wantPool {
				t.Errorf("resolveZFSPoolName() pool = %q, want %q", gotPool, tt.wantPool)
			}
		})
	}
}

func TestParseZFSPoolUsageLine(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		wantPool string
		want     zfsPoolUsage
		wantOK   bool
	}{
		{
			name:     "plain capacity number",
			output:   "cache\t965845127168\t180000000000\t785845127168\t18",
			wantPool: "cache",
			want: zfsPoolUsage{
				Size:         965845127168,
				Used:         180000000000,
				Free:         785845127168,
				UsagePercent: 18,
			},
			wantOK: true,
		},
		{
			name:     "capacity with percent suffix",
			output:   "cache\t965845127168\t180000000000\t785845127168\t18%",
			wantPool: "cache",
			want: zfsPoolUsage{
				Size:         965845127168,
				Used:         180000000000,
				Free:         785845127168,
				UsagePercent: 18,
			},
			wantOK: true,
		},
		{
			name:   "invalid output is rejected",
			output: "cache\tbad\t180000000000\t785845127168\t18",
			wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotPool, got, gotOK := parseZFSPoolUsageLine(tt.output)
			if gotOK != tt.wantOK {
				t.Fatalf("parseZFSPoolUsageLine() ok = %v, want %v", gotOK, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}

			if gotPool != tt.wantPool {
				t.Errorf("parseZFSPoolUsageLine() pool = %q, want %q", gotPool, tt.wantPool)
			}
			if got != tt.want {
				t.Errorf("parseZFSPoolUsageLine() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestEnrichWithZFSPoolUsage(t *testing.T) {
	collector := &DiskCollector{}
	poolUsages := map[string]zfsPoolUsage{
		"cache": {
			Size:         965845127168,
			Used:         180000000000,
			Free:         785845127168,
			UsagePercent: 18,
		},
	}

	t.Run("zfs cache disk gets pool usage", func(t *testing.T) {
		disk := &dto.DiskInfo{
			Name:         "cache2",
			Role:         "cache",
			FileSystem:   "zfs",
			Size:         1,
			Used:         2,
			Free:         3,
			UsagePercent: 4,
		}

		applied := collector.enrichWithZFSPoolUsage(disk, poolUsages)
		if !applied {
			t.Fatal("enrichWithZFSPoolUsage() = false, want true")
		}

		if disk.Size != poolUsages["cache"].Size {
			t.Errorf("Size = %d, want %d", disk.Size, poolUsages["cache"].Size)
		}
		if disk.Used != poolUsages["cache"].Used {
			t.Errorf("Used = %d, want %d", disk.Used, poolUsages["cache"].Used)
		}
		if disk.Free != poolUsages["cache"].Free {
			t.Errorf("Free = %d, want %d", disk.Free, poolUsages["cache"].Free)
		}
		if disk.UsagePercent != poolUsages["cache"].UsagePercent {
			t.Errorf("UsagePercent = %f, want %f", disk.UsagePercent, poolUsages["cache"].UsagePercent)
		}
	})

	t.Run("non zfs non pool disk is unchanged", func(t *testing.T) {
		disk := &dto.DiskInfo{
			Name:         "disk1",
			Role:         "data",
			FileSystem:   "xfs",
			Size:         10,
			Used:         20,
			Free:         30,
			UsagePercent: 40,
		}

		applied := collector.enrichWithZFSPoolUsage(disk, poolUsages)
		if applied {
			t.Fatal("enrichWithZFSPoolUsage() = true, want false")
		}

		if disk.Size != 10 || disk.Used != 20 || disk.Free != 30 || disk.UsagePercent != 40 {
			t.Errorf("disk was modified unexpectedly: %+v", disk)
		}
	})
}

// TestProjectDiskSMARTFromJSON tests projecting ATA/SAS/NVMe smartctl -j -a
// JSON output into DiskInfo SMART fields, attributes, and exit-status semantics.
func TestProjectDiskSMARTFromJSON(t *testing.T) {
	now := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)

	t.Run("ata fixture projects attributes, hours, and cycles", func(t *testing.T) {
		out := readSmartctlFixture(t, "ata.json")
		_, diskData, standby, err := parseSmartctlJSONFull(out, nil, now)
		if err != nil || standby || diskData == nil {
			t.Fatalf("parseSmartctlJSONFull() = (%+v, standby=%v, err=%v)", diskData, standby, err)
		}
		disk := &dto.DiskInfo{Device: "sdc"}
		diskData.ApplyToDisk(disk)
		if disk.SMARTStatus != "PASSED" || disk.SMARTExitStatus != 0 {
			t.Errorf("status=%q exit=%d, want PASSED/0", disk.SMARTStatus, disk.SMARTExitStatus)
		}
		if disk.PowerOnHours != 14791 || disk.PowerCycleCount != 123 {
			t.Errorf("PowerOnHours=%d PowerCycleCount=%d, want 14791/123", disk.PowerOnHours, disk.PowerCycleCount)
		}
		if got := disk.SMARTAttributes["5"]; got.ID != 5 || got.Name != "Reallocated_Sector_Ct" || got.RawValue != "0" {
			t.Errorf("attr 5 = %+v", got)
		}
		if got := disk.SMARTAttributes["194"]; got.RawValue != "32 (Min/Max 18/42)" {
			t.Errorf("attr 194 = %+v", got)
		}
	})

	t.Run("nvme fixture projects status, hours, and cycles", func(t *testing.T) {
		out := readSmartctlFixture(t, "nvme.json")
		_, diskData, standby, err := parseSmartctlJSONFull(out, nil, now)
		if err != nil || standby || diskData == nil {
			t.Fatalf("parseSmartctlJSONFull() = (%+v, standby=%v, err=%v)", diskData, standby, err)
		}
		disk := &dto.DiskInfo{Device: "nvme0n1"}
		diskData.ApplyToDisk(disk)
		if disk.SMARTStatus != "PASSED" || disk.PowerOnHours != 31520 || disk.PowerCycleCount != 681 {
			t.Errorf("nvme projection = status:%q hours:%d cycles:%d", disk.SMARTStatus, disk.PowerOnHours, disk.PowerCycleCount)
		}
	})

	t.Run("scsi fixture projects status, hours, and start-stop cycles", func(t *testing.T) {
		out := readSmartctlFixture(t, "scsi.json")
		_, diskData, standby, err := parseSmartctlJSONFull(out, nil, now)
		if err != nil || standby || diskData == nil {
			t.Fatalf("parseSmartctlJSONFull() = (%+v, standby=%v, err=%v)", diskData, standby, err)
		}
		disk := &dto.DiskInfo{Device: "sdb"}
		diskData.ApplyToDisk(disk)
		if disk.SMARTStatus != "PASSED" || disk.PowerOnHours != 14219 || disk.PowerCycleCount != 9 {
			t.Errorf("scsi projection = status:%q hours:%d cycles:%d", disk.SMARTStatus, disk.PowerOnHours, disk.PowerCycleCount)
		}
	})

	t.Run("exit status bitmask semantics", func(t *testing.T) {
		makeATAJSON := func(exit int, passed bool) string {
			return `{"smartctl":{"exit_status":` + strconv.Itoa(exit) + `},"device":{"protocol":"ATA"},"model_name":"M",` +
				`"smart_status":{"passed":` + strconv.FormatBool(passed) + `},` +
				`"ata_smart_attributes":{"table":[` +
				`{"id":9,"name":"Power_On_Hours","value":93,"worst":93,"thresh":0,"when_failed":"","raw":{"value":6400,"string":"6400"}},` +
				`{"id":12,"name":"Power_Cycle_Count","value":100,"worst":100,"thresh":20,"when_failed":"","raw":{"value":37,"string":"37"}},` +
				`{"id":190,"name":"Airflow_Temperature_Cel","value":74,"worst":39,"thresh":40,"when_failed":"In_the_past","raw":{"value":26,"string":"26 (Min/Max 21/50 #9)"}}` +
				`]}}`
		}
		tests := []struct {
			name       string
			json       string
			wantStatus string
			wantExit   int
			wantAttrs  bool
		}{
			{"clean", makeATAJSON(0, true), "PASSED", 0, true},
			{"pre-fail now", makeATAJSON(16, true), "PASSED", 16, true},
			{"past threshold", makeATAJSON(32, true), "PASSED", 32, true},
			{"past threshold and error log", makeATAJSON(96, true), "PASSED", 96, true},
			{"self-test log", makeATAJSON(128, true), "PASSED", 128, true},
			{"standby", readSmartctlFixture(t, "standby.json"), "UNKNOWN", 2, false},
			{"bad command line ignores output", makeATAJSON(1, true), "UNKNOWN", 1, false},
			{"command failed", makeATAJSON(4, true), "UNKNOWN", 4, false},
			{"failing", makeATAJSON(8, false), "FAILED", 8, true},
			{"failing wins over command failed and passed output", makeATAJSON(12, true), "FAILED", 12, true},
			{"failing keeps informational bits", makeATAJSON(40, false), "FAILED", 40, true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, diskData, _, _ := parseSmartctlJSONFull(tt.json, nil, now)
				if diskData == nil {
					t.Fatal("diskData is nil")
				}
				disk := &dto.DiskInfo{Device: "sdc", SMARTStatus: "UNKNOWN"}
				diskData.ApplyToDisk(disk)
				if disk.SMARTStatus != tt.wantStatus {
					t.Errorf("SMARTStatus = %q, want %q", disk.SMARTStatus, tt.wantStatus)
				}
				if disk.SMARTExitStatus != tt.wantExit {
					t.Errorf("SMARTExitStatus = %d, want %d", disk.SMARTExitStatus, tt.wantExit)
				}
				if got := len(disk.SMARTAttributes) > 0; got != tt.wantAttrs {
					t.Fatalf("attributes present = %v, want %v", got, tt.wantAttrs)
				}
				if !tt.wantAttrs {
					return
				}
				if got := disk.SMARTAttributes["190"]; got.WhenFailed != "In_the_past" || got.RawValue != "26 (Min/Max 21/50 #9)" {
					t.Errorf("attribute 190 = %+v", got)
				}
				if disk.PowerOnHours != 6400 || disk.PowerCycleCount != 37 {
					t.Errorf("PowerOnHours = %d, PowerCycleCount = %d", disk.PowerOnHours, disk.PowerCycleCount)
				}
			})
		}
	})
}

// TestEnrichWithModelAndSerialEmptyID tests enrichment when ID is empty
func TestEnrichWithModelAndSerialEmptyID(t *testing.T) {
	hub := domain.NewEventBus(10)
	ctx := &domain.Context{Hub: hub}
	collector := NewDiskCollector(ctx)

	disk := &dto.DiskInfo{
		ID:     "",
		Device: "sda",
	}

	collector.enrichWithModelAndSerial(disk)

	// With empty ID, model and serial should remain empty (sysfs read will likely fail in test env)
	// This test just ensures no panic occurs
	if disk.Model != "" && disk.SerialNumber != "" {
		// If both are populated, sysfs read worked (unlikely in test environment)
		t.Logf("Sysfs read succeeded: Model=%q, Serial=%q", disk.Model, disk.SerialNumber)
	}
}

func TestEnrichWithSMARTDataCommandResult(t *testing.T) {
	const jsonOutput = `{"smartctl":{"exit_status":0},"device":{"protocol":"ATA"},"model_name":"M","smart_status":{"passed":true},"ata_smart_attributes":{"table":[{"id":9,"name":"Power_On_Hours","value":93,"worst":93,"thresh":0,"when_failed":"","raw":{"value":6400,"string":"6400"}},{"id":12,"name":"Power_Cycle_Count","value":100,"worst":100,"thresh":20,"when_failed":"","raw":{"value":37,"string":"37"}}]}}`
	const standbyJSON = `{"smartctl":{"messages":[{"string":"Device is in STANDBY mode, exit(2)"}],"exit_status":2},"device":{"protocol":"ATA"}}`

	tests := []struct {
		name       string
		action     string
		output     string
		wantStatus string
		wantExit   int
		wantAttrs  bool
	}{
		{"success", "exit 0", jsonOutput, "PASSED", 0, true},
		{"informational exit preserves data", "exit 96", jsonOutput, "PASSED", 96, true},
		{"failing exit overrides passed output", "exit 8", jsonOutput, "FAILED", 8, true},
		{"standby exit ignores output", "exit 2", standbyJSON, "UNKNOWN", 2, false},
		{"signal ignores partial output", "kill -KILL $$", jsonOutput, "UNKNOWN", 128, false},
		{"start failure", "", jsonOutput, "UNKNOWN", 128, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sysRoot, _ := fakeSysfs(t)
			binDir := t.TempDir()
			binPath := filepath.Join(binDir, "smartctl")
			argsPath := filepath.Join(t.TempDir(), "args")
			t.Setenv("SMARTCTL_TEST_ARGS", argsPath)
			t.Setenv("SMARTCTL_TEST_OUTPUT", tt.output)
			if tt.action != "" {
				script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$SMARTCTL_TEST_ARGS\"\nprintf '%s\\n' \"$SMARTCTL_TEST_OUTPUT\"\n" + tt.action + "\n"
				if err := os.WriteFile(binPath, []byte(script), 0o700); err != nil { // #nosec G306 -- owner-only executable fixture in t.TempDir.
					t.Fatal(err)
				}
			}

			provider := NewSMARTProvider()
			provider.binary = binPath
			provider.spinStates = nil
			defer provider.Close()

			// Seed a previous result to verify incomplete commands do not replace
			// the last completed exit status or retain a stale healthy status.
			disk := &dto.DiskInfo{Device: "sdc", SMARTStatus: "PASSED", SMARTExitStatus: 128}
			collector := &DiskCollector{
				sysRoot:       sysRoot,
				smartProvider: provider,
			}
			collector.enrichWithSMARTData(context.Background(), disk)

			if tt.action != "" {
				args, err := os.ReadFile(argsPath) // #nosec G304 -- fixed filename inside t.TempDir, not user input.
				if err != nil {
					t.Fatalf("smartctl was not invoked: %v", err)
				}
				if got, want := string(args), "-j\n-a\n-n\nstandby,2,3\n-d\nsat\n/dev/sdc\n"; got != want {
					t.Errorf("smartctl arguments = %q, want %q", got, want)
				}
			}
			if disk.SMARTStatus != tt.wantStatus {
				t.Errorf("SMARTStatus = %q, want %q", disk.SMARTStatus, tt.wantStatus)
			}
			if disk.SMARTExitStatus != tt.wantExit {
				t.Errorf("SMARTExitStatus = %d, want %d", disk.SMARTExitStatus, tt.wantExit)
			}
			if !tt.wantAttrs {
				if len(disk.SMARTAttributes) != 0 || disk.PowerOnHours != 0 || disk.PowerCycleCount != 0 {
					t.Errorf("unusable output populated SMART data: %+v", disk)
				}
				return
			}
			if len(disk.SMARTAttributes) != 2 {
				t.Errorf("SMARTAttributes = %v, want two attributes", disk.SMARTAttributes)
			}
			if got := disk.SMARTAttributes["9"]; got.ID != 9 || got.Name != "Power_On_Hours" || got.RawValue != "6400" {
				t.Errorf("power-on-hours attribute = %+v", got)
			}
			if got := disk.SMARTAttributes["12"]; got.ID != 12 || got.Name != "Power_Cycle_Count" || got.RawValue != "37" {
				t.Errorf("power-cycle-count attribute = %+v", got)
			}
			if disk.PowerOnHours != 6400 || disk.PowerCycleCount != 37 {
				t.Errorf("PowerOnHours = %d, PowerCycleCount = %d; want 6400 and 37", disk.PowerOnHours, disk.PowerCycleCount)
			}
		})
	}
}

func TestSMARTExitStatus(t *testing.T) {
	lines, err := lib.ExecCommand("sh", "-c", "echo 'SMART Health Status: OK'; exit 96")
	if err == nil {
		t.Fatal("expected an error from a non-zero exit")
	}
	if len(lines) != 1 {
		t.Errorf("stdout must survive a non-zero exit, got %q", lines)
	}
	if status, completed := smartExitStatus(err); status != 96 || !completed {
		t.Errorf("real exit: got (%d, %v), want (96, true)", status, completed)
	}
	if status, completed := smartExitStatus(nil); status != 0 || !completed {
		t.Errorf("nil: got (%d, %v), want (0, true)", status, completed)
	}
	if _, completed := smartExitStatus(errors.New("command timed out after 60s")); completed {
		t.Error("timeout must not count as completed")
	}
	_, err = lib.ExecCommand("sh", "-c", "kill -9 $$")
	if _, completed := smartExitStatus(err); completed {
		t.Error("a killed process must not count as completed")
	}
}
