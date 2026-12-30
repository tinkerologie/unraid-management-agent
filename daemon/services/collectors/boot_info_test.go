package collectors

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestBootInfoProvider_VarIniFlagsAndLegacyFallback(t *testing.T) {
	fixedNow := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	t.Run("combines BootInfo with Unraid 7.3+ var.ini internal-boot flags", func(t *testing.T) {
		dir := t.TempDir()
		varPath := filepath.Join(dir, "var.ini")
		varContent := `mdState="STOPPED"
enableBootTransfer="yes"
bootSizeDefault="16384"
bootEligible="yes"
reservedNames="flash,user,user0,disk0,boot"
`
		if err := os.WriteFile(varPath, []byte(varContent), 0o600); err != nil {
			t.Fatalf("write var.ini: %v", err)
		}

		provider := NewBootInfoProvider(BootInfoOptions{
			VarIniPath:  varPath,
			DevsIniPath: filepath.Join(dir, "missing-devs.ini"),
			DetectBoot: func() *dto.BootInfo {
				return &dto.BootInfo{
					DeviceType: "usb",
					Device:     "sda1",
					FileSystem: "vfat",
				}
			},
			RunLSBLK: func(context.Context) (string, error) {
				return `{"blockdevices":[]}`, nil
			},
			Now: func() time.Time { return fixedNow },
		})

		got, err := provider.Get(context.Background())
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}

		if got.DeviceType != "usb" || got.Device != "sda1" || got.FileSystem != "vfat" {
			t.Errorf("boot device mismatch: %+v", got)
		}
		if got.BootEligible == nil || !*got.BootEligible {
			t.Errorf("BootEligible = %v, want true", got.BootEligible)
		}
		if got.EnableBootTransfer == nil || !*got.EnableBootTransfer {
			t.Errorf("EnableBootTransfer = %v, want true", got.EnableBootTransfer)
		}
		if got.BootSizeDefaultMiB == nil || *got.BootSizeDefaultMiB != 16384 {
			t.Errorf("BootSizeDefaultMiB = %v, want 16384", got.BootSizeDefaultMiB)
		}
		if got.ArrayStopped == nil || !*got.ArrayStopped {
			t.Errorf("ArrayStopped = %v, want true", got.ArrayStopped)
		}
		wantReserved := []string{"flash", "user", "user0", "disk0", "boot"}
		if len(got.ReservedNames) != len(wantReserved) {
			t.Fatalf("ReservedNames = %v, want %v", got.ReservedNames, wantReserved)
		}
		for i, name := range wantReserved {
			if got.ReservedNames[i] != name {
				t.Errorf("ReservedNames[%d] = %q, want %q", i, got.ReservedNames[i], name)
			}
		}
		if got.CandidateDrives == nil || len(got.CandidateDrives) != 0 {
			t.Errorf("CandidateDrives = %#v, want empty non-nil slice", got.CandidateDrives)
		}
		if !got.Timestamp.Equal(fixedNow) {
			t.Errorf("Timestamp = %v, want %v", got.Timestamp, fixedNow)
		}
	})

	t.Run("degrades gracefully on older Unraid 6.12/7.2 var.ini without internal-boot keys", func(t *testing.T) {
		dir := t.TempDir()
		varPath := filepath.Join(dir, "var.ini")
		varContent := `NAME="Tower"
version="6.12.15"
mdState="STARTED"
`
		if err := os.WriteFile(varPath, []byte(varContent), 0o600); err != nil {
			t.Fatalf("write var.ini: %v", err)
		}

		provider := NewBootInfoProvider(BootInfoOptions{
			VarIniPath:  varPath,
			DevsIniPath: filepath.Join(dir, "missing-devs.ini"),
			DetectBoot: func() *dto.BootInfo {
				return &dto.BootInfo{
					DeviceType: "usb",
					Device:     "sda1",
					FileSystem: "vfat",
				}
			},
			RunLSBLK: func(context.Context) (string, error) {
				return `{"blockdevices":[]}`, nil
			},
			Now: func() time.Time { return fixedNow },
		})

		got, err := provider.Get(context.Background())
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}

		if got.BootEligible != nil {
			t.Errorf("BootEligible = %v, want nil", *got.BootEligible)
		}
		if got.EnableBootTransfer != nil {
			t.Errorf("EnableBootTransfer = %v, want nil", *got.EnableBootTransfer)
		}
		if got.BootSizeDefaultMiB != nil {
			t.Errorf("BootSizeDefaultMiB = %v, want nil", *got.BootSizeDefaultMiB)
		}
		if got.ArrayStopped == nil || *got.ArrayStopped {
			t.Errorf("ArrayStopped = %v, want false", got.ArrayStopped)
		}
		if len(got.ReservedNames) != 0 {
			t.Errorf("ReservedNames = %v, want empty", got.ReservedNames)
		}

		rawJSON, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		text := string(rawJSON)
		for _, omitted := range []string{`"boot_eligible"`, `"enable_boot_transfer"`, `"boot_size_default_mib"`, `"reserved_names"`, `"drive_warnings"`} {
			if strings.Contains(text, omitted) {
				t.Errorf("legacy Unraid JSON should omit %s, got: %s", omitted, text)
			}
		}
		if !strings.Contains(text, `"array_stopped":false`) {
			t.Errorf("expected array_stopped:false in JSON, got: %s", text)
		}
		if !strings.Contains(text, `"candidate_drives":[]`) {
			t.Errorf("expected empty candidate_drives array in JSON, got: %s", text)
		}
	})
}

func TestBootInfoProvider_FlashWithInternalBootSetupDetection(t *testing.T) {
	tests := []struct {
		name       string
		bootInfo   *dto.BootInfo
		lsblkJSON  string
		lsblkErr   error
		wantResult bool
	}{
		{
			name: "true when USB booted and non-USB NVMe has ESP plus Unraid boot pool partition",
			bootInfo: &dto.BootInfo{
				DeviceType: "usb",
				Device:     "sda1",
				FileSystem: "vfat",
			},
			lsblkJSON: `{
				"blockdevices": [
					{
						"name": "sda",
						"type": "disk",
						"size": 32000000000,
						"tran": "usb",
						"children": [
							{"name": "sda1", "type": "part", "size": 31990000000, "fstype": "vfat", "partlabel": "UNRAID", "parttype": "0x0c"}
						]
					},
					{
						"name": "nvme0n1",
						"type": "disk",
						"size": 500107862016,
						"tran": "nvme",
						"children": [
							{"name": "nvme0n1p1", "type": "part", "size": 1073741824, "fstype": "vfat", "partlabel": "EFI", "parttype": "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"},
							{"name": "nvme0n1p2", "type": "part", "size": 17179869184, "fstype": "zfs_member", "partlabel": "UNRAID-BOOT", "parttype": "6a898cc3-1dd2-11b2-99a6-080020736631"}
						]
					}
				]
			}`,
			wantResult: true,
		},
		{
			name: "false when non-USB drive has generic FreeBSD or Linux EFI plus ZFS boot partition without Unraid marker",
			bootInfo: &dto.BootInfo{
				DeviceType: "usb",
				Device:     "sda1",
				FileSystem: "vfat",
			},
			lsblkJSON: `{
				"blockdevices": [
					{
						"name": "nvme0n1",
						"type": "disk",
						"size": 500107862016,
						"tran": "nvme",
						"children": [
							{"name": "nvme0n1p1", "type": "part", "size": 536870912, "fstype": "vfat", "partlabel": "EFI", "parttype": "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"},
							{"name": "nvme0n1p2", "type": "part", "size": 17179869184, "fstype": "zfs_member", "partlabel": "boot", "parttype": "516e7cba-6ecf-11d6-8ff8-00022d09712b"}
						]
					}
				]
			}`,
			wantResult: false,
		},
		{
			name: "true when USB booted and non-USB SATA SSD has ESP labeled UNRAID",
			bootInfo: &dto.BootInfo{
				DeviceType: "usb",
				Device:     "sda1",
				FileSystem: "vfat",
			},
			lsblkJSON: `{
				"blockdevices": [
					{
						"name": "sdb",
						"type": "disk",
						"size": 250059350016,
						"tran": "sata",
						"children": [
							{"name": "sdb1", "type": "part", "size": 17179869184, "fstype": "vfat", "partlabel": "UNRAID", "parttype": "C12A7328-F81F-11D2-BA4B-00A0C93EC93B"}
						]
					}
				]
			}`,
			wantResult: true,
		},
		{
			name: "false when only another USB drive has ESP and UNRAID partition",
			bootInfo: &dto.BootInfo{
				DeviceType: "usb",
				Device:     "sda1",
				FileSystem: "vfat",
			},
			lsblkJSON: `{
				"blockdevices": [
					{
						"name": "sdb",
						"type": "disk",
						"size": 64000000000,
						"tran": "usb",
						"children": [
							{"name": "sdb1", "type": "part", "size": 17179869184, "fstype": "vfat", "partlabel": "UNRAID", "parttype": "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"}
						]
					}
				]
			}`,
			wantResult: false,
		},
		{
			name: "false when non-USB drive only has a Windows ESP and NTFS data partition",
			bootInfo: &dto.BootInfo{
				DeviceType: "usb",
				Device:     "sda1",
				FileSystem: "vfat",
			},
			lsblkJSON: `{
				"blockdevices": [
					{
						"name": "nvme0n1",
						"type": "disk",
						"size": 500107862016,
						"tran": "nvme",
						"children": [
							{"name": "nvme0n1p1", "type": "part", "size": 104857600, "fstype": "vfat", "partlabel": "EFI system partition", "parttype": "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"},
							{"name": "nvme0n1p2", "type": "part", "size": 499000000000, "fstype": "ntfs", "partlabel": "Basic data partition", "parttype": "ebd0a0a2-b9e5-4433-87c0-68b6b72699c7"}
						]
					}
				]
			}`,
			wantResult: false,
		},
		{
			name: "false when already booted from internal ZFS boot pool",
			bootInfo: &dto.BootInfo{
				DeviceType:   "internal",
				FileSystem:   "zfs",
				BootPool:     "boot",
				BootPoolType: "mirror",
			},
			lsblkJSON: `{
				"blockdevices": [
					{
						"name": "nvme0n1",
						"type": "disk",
						"size": 500107862016,
						"tran": "nvme",
						"children": [
							{"name": "nvme0n1p1", "type": "part", "size": 1073741824, "fstype": "vfat", "partlabel": "EFI", "parttype": "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"},
							{"name": "nvme0n1p2", "type": "part", "size": 17179869184, "fstype": "zfs_member", "partlabel": "boot", "parttype": "6a898cc3-1dd2-11b2-99a6-080020736631"}
						]
					}
				]
			}`,
			wantResult: false,
		},
		{
			name: "false and succeeds when lsblk fails",
			bootInfo: &dto.BootInfo{
				DeviceType: "usb",
				Device:     "sda1",
				FileSystem: "vfat",
			},
			lsblkErr:   os.ErrNotExist,
			wantResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			provider := NewBootInfoProvider(BootInfoOptions{
				VarIniPath:  filepath.Join(dir, "missing-var.ini"),
				DevsIniPath: filepath.Join(dir, "missing-devs.ini"),
				DetectBoot:  func() *dto.BootInfo { return tt.bootInfo },
				RunLSBLK: func(context.Context) (string, error) {
					return tt.lsblkJSON, tt.lsblkErr
				},
			})

			got, err := provider.Get(context.Background())
			if err != nil {
				t.Fatalf("Get() error = %v", err)
			}
			if got.BootedFromFlashWithInternalBootSetup != tt.wantResult {
				t.Errorf("BootedFromFlashWithInternalBootSetup = %v, want %v", got.BootedFromFlashWithInternalBootSetup, tt.wantResult)
			}
		})
	}
}

func TestBootInfoProvider_CandidateDrivesAndWarnings(t *testing.T) {
	t.Run("filters out USB drives, sorts deterministically, and emits capacity and partition warnings", func(t *testing.T) {
		dir := t.TempDir()
		varPath := filepath.Join(dir, "var.ini")
		if err := os.WriteFile(varPath, []byte("bootEligible=\"yes\"\nbootSizeDefault=\"16384\"\nmdState=\"STOPPED\"\n"), 0o600); err != nil {
			t.Fatalf("write var.ini: %v", err)
		}

		devsPath := filepath.Join(dir, "devs.ini")
		devsContent := `["dev1"]
name="dev1"
device="sdf"
id="SanDisk_Ultra_USB_SECRET_USB_SN_999"
sectors="62530624"
transport="usb"

["dev2"]
name="dev2"
device="sde"
id="Crucial_CT500MX500SSD1_2101E1234567"
sectors="976773168"
transport="ata"

["dev3"]
name="dev3"
device="nvme1n1"
id="Samsung_SSD_980_PRO_2TB_S5GXNX0R999999"
sectors="3907029168"
transport="nvme"

["dev4"]
name="dev4"
device="sdd"
id="Kingston_Tiny_8GB_SNTINY0001"
sectors="16777216"
transport="ata"
`
		if err := os.WriteFile(devsPath, []byte(devsContent), 0o600); err != nil {
			t.Fatalf("write devs.ini: %v", err)
		}

		lsblkJSON := `{
			"blockdevices": [
				{
					"name": "sdf",
					"type": "disk",
					"size": 32015679488,
					"tran": "usb",
					"model": "SanDisk Ultra",
					"serial": "SECRET_USB_SN_999"
				},
				{
					"name": "nvme1n1",
					"type": "disk",
					"size": 2000398934016,
					"tran": "nvme",
					"model": "Samsung SSD 980 PRO 2TB",
					"serial": "S5GXNX0R999999"
				},
				{
					"name": "sde",
					"type": "disk",
					"size": 500107862016,
					"tran": "sata",
					"model": "CT500MX500SSD1",
					"serial": "2101E1234567",
					"children": [
						{"name": "sde1", "type": "part", "size": 500106813440, "fstype": "xfs", "parttype": "0fc63daf-8483-4772-8e79-3d69d8477de4"}
					]
				},
				{
					"name": "sdd",
					"type": "disk",
					"size": 8589934592,
					"tran": "sata",
					"model": "Kingston Tiny 8GB",
					"serial": "SNTINY0001"
				}
			]
		}`

		provider := NewBootInfoProvider(BootInfoOptions{
			VarIniPath:  varPath,
			DevsIniPath: devsPath,
			DetectBoot: func() *dto.BootInfo {
				return &dto.BootInfo{DeviceType: "usb", Device: "sda1", FileSystem: "vfat"}
			},
			RunLSBLK: func(context.Context) (string, error) {
				return lsblkJSON, nil
			},
		})

		got, err := provider.Get(context.Background())
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}

		if len(got.CandidateDrives) != 3 {
			t.Fatalf("CandidateDrives count = %d, want 3 (USB excluded): %+v", len(got.CandidateDrives), got.CandidateDrives)
		}

		// Verify deterministic sort order by device: nvme1n1, sdd, sde.
		if got.CandidateDrives[0].Device != "nvme1n1" ||
			got.CandidateDrives[1].Device != "sdd" ||
			got.CandidateDrives[2].Device != "sde" {
			t.Fatalf("CandidateDrives order = [%s, %s, %s], want [nvme1n1, sdd, sde]",
				got.CandidateDrives[0].Device, got.CandidateDrives[1].Device, got.CandidateDrives[2].Device)
		}

		// nvme1n1: clean, sufficient size, eligible, no warnings.
		nvme := got.CandidateDrives[0]
		if !nvme.Eligible || len(nvme.Warnings) != 0 || nvme.InterfaceType != "nvme" || nvme.SizeBytes != 2000398934016 {
			t.Errorf("nvme1n1 mismatch: %+v", nvme)
		}

		// sdd: 8 GiB < 16384 MiB -> ineligible + capacity warning.
		tiny := got.CandidateDrives[1]
		if tiny.Eligible {
			t.Errorf("sdd should not be eligible when below boot_size_default_mib: %+v", tiny)
		}
		if len(tiny.Warnings) != 1 || !strings.Contains(tiny.Warnings[0], "16384 MiB") {
			t.Errorf("sdd warnings = %v, want capacity warning mentioning 16384 MiB", tiny.Warnings)
		}

		// sde: sufficient size but has existing partition -> eligible with erasure warning.
		partitioned := got.CandidateDrives[2]
		if !partitioned.Eligible {
			t.Errorf("sde should remain eligible with warning: %+v", partitioned)
		}
		if len(partitioned.Warnings) != 1 || !strings.Contains(strings.ToLower(partitioned.Warnings[0]), "partition") || !strings.Contains(strings.ToLower(partitioned.Warnings[0]), "erased") {
			t.Errorf("sde warnings = %v, want existing-partition erasure warning", partitioned.Warnings)
		}

		// Top-level DriveWarnings aggregates warnings with device prefixes in deterministic order.
		if len(got.DriveWarnings) != 2 {
			t.Fatalf("DriveWarnings = %v, want 2 aggregated warnings", got.DriveWarnings)
		}
		if !strings.HasPrefix(got.DriveWarnings[0], "sdd:") || !strings.HasPrefix(got.DriveWarnings[1], "sde:") {
			t.Errorf("DriveWarnings prefixes mismatch: %v", got.DriveWarnings)
		}

		// Ensure excluded USB drive's serial never appears in serialized output.
		rawJSON, err := json.Marshal(got)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		if strings.Contains(string(rawJSON), "SECRET_USB_SN_999") {
			t.Errorf("excluded USB drive leaked into JSON: %s", string(rawJSON))
		}
	})

	t.Run("degrades gracefully when lsblk fails, using devs.ini metadata and warning about unverified partitions", func(t *testing.T) {
		dir := t.TempDir()
		varPath := filepath.Join(dir, "var.ini")
		if err := os.WriteFile(varPath, []byte("bootSizeDefault=\"16384\"\n"), 0o600); err != nil {
			t.Fatalf("write var.ini: %v", err)
		}
		devsPath := filepath.Join(dir, "devs.ini")
		devsContent := `["dev1"]
name="dev1"
device="sdd"
id="Tiny_SSD_SN12345"
size="8388608"
transport="ata"

["dev2"]
name="dev2"
device="sde"
id="Large_SSD_SN67890"
size="500107862"
transport="ata"
`
		if err := os.WriteFile(devsPath, []byte(devsContent), 0o600); err != nil {
			t.Fatalf("write devs.ini: %v", err)
		}

		provider := NewBootInfoProvider(BootInfoOptions{
			VarIniPath:  varPath,
			DevsIniPath: devsPath,
			DetectBoot: func() *dto.BootInfo {
				return &dto.BootInfo{DeviceType: "usb", Device: "sda1", FileSystem: "vfat"}
			},
			RunLSBLK: func(context.Context) (string, error) {
				return "", os.ErrNotExist
			},
		})

		got, err := provider.Get(context.Background())
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}
		if len(got.CandidateDrives) != 2 {
			t.Fatalf("CandidateDrives count = %d, want 2", len(got.CandidateDrives))
		}
		if got.CandidateDrives[0].Eligible {
			t.Errorf("expected undersized drive from devs.ini fallback to be ineligible: %+v", got.CandidateDrives[0])
		}
		if got.CandidateDrives[0].SizeBytes != 8388608*1024 {
			t.Errorf("SizeBytes = %d, want %d", got.CandidateDrives[0].SizeBytes, 8388608*1024)
		}
		// Large drive whose partitions could not be probed via lsblk must still emit an unverified-partition warning.
		large := got.CandidateDrives[1]
		if large.Device != "sde" || !large.Eligible {
			t.Fatalf("expected large drive sde to remain size-eligible, got: %+v", large)
		}
		if len(large.Warnings) == 0 || !strings.Contains(strings.ToLower(large.Warnings[0]), "partition metadata unavailable") {
			t.Errorf("expected lsblk-unavailable partition warning on sde, got: %v", large.Warnings)
		}
	})

	t.Run("ignores non-regular var.ini and devs.ini directories safely", func(t *testing.T) {
		dir := t.TempDir()
		varDir := filepath.Join(dir, "var-dir")
		devsDir := filepath.Join(dir, "devs-dir")
		if err := os.Mkdir(varDir, 0o700); err != nil {
			t.Fatalf("mkdir var-dir: %v", err)
		}
		if err := os.Mkdir(devsDir, 0o700); err != nil {
			t.Fatalf("mkdir devs-dir: %v", err)
		}

		provider := NewBootInfoProvider(BootInfoOptions{
			VarIniPath:  varDir,
			DevsIniPath: devsDir,
			DetectBoot:  func() *dto.BootInfo { return nil },
			RunLSBLK:    func(context.Context) (string, error) { return `{"blockdevices":[]}`, nil },
		})

		got, err := provider.Get(context.Background())
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}
		if got.DeviceType != "unknown" || len(got.CandidateDrives) != 0 {
			t.Errorf("unexpected result for non-regular paths: %+v", got)
		}
	})

	t.Run("propagates context cancellation instead of returning degraded data", func(t *testing.T) {
		dir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		provider := NewBootInfoProvider(BootInfoOptions{
			VarIniPath:  filepath.Join(dir, "missing-var.ini"),
			DevsIniPath: filepath.Join(dir, "missing-devs.ini"),
			DetectBoot:  func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb"} },
			RunLSBLK: func(runCtx context.Context) (string, error) {
				cancel()
				<-runCtx.Done()
				return "", runCtx.Err()
			},
		})

		_, err := provider.Get(ctx)
		if err == nil {
			t.Fatal("expected context cancellation error, got nil")
		}
	})

	t.Run("parses real Unraid 7.3.1 var.ini fixture and handles multi-partition warning and active boot drive exclusion", func(t *testing.T) {
		dir := t.TempDir()
		devsPath := filepath.Join(dir, "devs.ini")
		devsContent := `["dev1"]
name="dev1"
device="nvme0n1"
id="Active_Boot_NVMe_SNBOOT1"
sectors="976773168"
transport="nvme"

["dev2"]
name="dev2"
device="sde"
id="Samsung_870_EVO_500GB_SN870EVO"
sectors="976773168"
transport="ata"
`
		if err := os.WriteFile(devsPath, []byte(devsContent), 0o600); err != nil {
			t.Fatalf("write devs.ini: %v", err)
		}

		lsblkJSON := `{
			"blockdevices": [
				{
					"name": "sde",
					"type": "disk",
					"size": 500107862016,
					"tran": "sata",
					"model": "Samsung 870 EVO",
					"serial": "SN870EVO",
					"children": [
						{"name": "sde1", "type": "part", "size": 1073741824, "fstype": "vfat"},
						{"name": "sde2", "type": "part", "size": 499034120192, "fstype": "ext4"}
					]
				}
			]
		}`

		provider := NewBootInfoProvider(BootInfoOptions{
			VarIniPath:  filepath.Join("testdata", "fixtures", "unraid-7.3.1", "var.ini"),
			DevsIniPath: devsPath,
			DetectBoot: func() *dto.BootInfo {
				return &dto.BootInfo{
					DeviceType: "internal",
					Device:     "nvme0n1p1",
					FileSystem: "vfat",
				}
			},
			RunLSBLK: func(context.Context) (string, error) {
				return lsblkJSON, nil
			},
		})

		got, err := provider.Get(context.Background())
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}
		if got.BootEligible == nil || !*got.BootEligible {
			t.Errorf("BootEligible = %v, want true", got.BootEligible)
		}
		if got.EnableBootTransfer == nil || !*got.EnableBootTransfer {
			t.Errorf("EnableBootTransfer = %v, want true", got.EnableBootTransfer)
		}
		if got.BootSizeDefaultMiB == nil || *got.BootSizeDefaultMiB != 16384 {
			t.Errorf("BootSizeDefaultMiB = %v, want 16384", got.BootSizeDefaultMiB)
		}
		if got.ArrayStopped == nil || *got.ArrayStopped {
			t.Errorf("ArrayStopped = %v, want false (fixture mdState=STARTED)", got.ArrayStopped)
		}
		if len(got.ReservedNames) < 20 || got.ReservedNames[0] != "flash" {
			t.Errorf("ReservedNames unexpected: len=%d first=%q", len(got.ReservedNames), got.ReservedNames[0])
		}
		// Active boot drive nvme0n1 must be excluded; only sde remains.
		if len(got.CandidateDrives) != 1 || got.CandidateDrives[0].Device != "sde" {
			t.Fatalf("CandidateDrives = %+v, want only sde", got.CandidateDrives)
		}
		if len(got.CandidateDrives[0].Warnings) != 1 || !strings.Contains(got.CandidateDrives[0].Warnings[0], "2 existing partitions (sde1, sde2)") {
			t.Errorf("multi-partition warning mismatch: %v", got.CandidateDrives[0].Warnings)
		}
	})
}

func TestBootInfoProvider_LongVarIniLineAndOverflowBootSizeDefault(t *testing.T) {
	t.Run("scans var.ini lines longer than 64 KiB cleanly", func(t *testing.T) {
		dir := t.TempDir()
		varPath := filepath.Join(dir, "var.ini")
		longValue := strings.Repeat("x", 80*1024)
		varContent := "hugeComment=\"" + longValue + "\"\nbootEligible=\"yes\"\nbootSizeDefault=\"16384\"\n"
		if err := os.WriteFile(varPath, []byte(varContent), 0o600); err != nil {
			t.Fatalf("write var.ini: %v", err)
		}

		provider := NewBootInfoProvider(BootInfoOptions{
			VarIniPath:  varPath,
			DevsIniPath: filepath.Join(dir, "missing-devs.ini"),
			DetectBoot:  func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb", Device: "sda1"} },
			RunLSBLK:    func(context.Context) (string, error) { return `{"blockdevices":[]}`, nil },
		})

		got, err := provider.Get(context.Background())
		if err != nil {
			t.Fatalf("Get() error = %v", err)
		}
		if got.BootEligible == nil || !*got.BootEligible {
			t.Errorf("BootEligible = %v, want true after >64 KiB line", got.BootEligible)
		}
		if got.BootSizeDefaultMiB == nil || *got.BootSizeDefaultMiB != 16384 {
			t.Errorf("BootSizeDefaultMiB = %v, want 16384 after >64 KiB line", got.BootSizeDefaultMiB)
		}
	})

	t.Run("ignores overflowing or non-positive bootSizeDefault in var.ini", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			val  string
		}{
			{"zero", "0"},
			{"negative", "-1024"},
			{"overflows uint64 when multiplied by MiB (2^44)", "17592186044416"},
			{"max int64", "9223372036854775807"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				varPath := filepath.Join(dir, "var.ini")
				if err := os.WriteFile(varPath, []byte("bootSizeDefault=\""+tc.val+"\"\n"), 0o600); err != nil {
					t.Fatalf("write var.ini: %v", err)
				}

				provider := NewBootInfoProvider(BootInfoOptions{
					VarIniPath:  varPath,
					DevsIniPath: filepath.Join(dir, "missing-devs.ini"),
					DetectBoot:  func() *dto.BootInfo { return &dto.BootInfo{DeviceType: "usb", Device: "sda1"} },
					RunLSBLK:    func(context.Context) (string, error) { return `{"blockdevices":[]}`, nil },
				})

				got, err := provider.Get(context.Background())
				if err != nil {
					t.Fatalf("Get() error = %v", err)
				}
				if got.BootSizeDefaultMiB != nil {
					t.Errorf("BootSizeDefaultMiB = %d for %q, want nil", *got.BootSizeDefaultMiB, tc.val)
				}
			})
		}
	})

	t.Run("evaluateBootCandidateDrive guards against uint64 overflow directly", func(t *testing.T) {
		overflowMiB := int(maxBootSizeDefaultMiB + 1) // 2^44 MiB -> wraps to 0 bytes without guard
		tinyDrive := dto.AssignableDisk{
			ID:            "Tiny_8GB_SN1",
			Device:        "sdd",
			Size:          8 * 1024 * 1024 * 1024, // 8 GiB
			InterfaceType: "sata",
		}
		cand := evaluateBootCandidateDrive(tinyDrive, &overflowMiB, true)
		if cand.Eligible {
			t.Fatalf("undersized drive must not be marked eligible when bootSizeDefaultMiB overflows uint64: %+v", cand)
		}
		if len(cand.Warnings) == 0 {
			t.Errorf("expected capacity warning for overflowing bootSizeDefaultMiB, got none")
		}
	})
}

func TestBootInfoProvider_ArrayStoppedFollowsFSState(t *testing.T) {
	tests := []struct {
		name, varIni string
		want         *bool
	}{
		{"stopped with new array", "fsState=\"Stopped\"\nmdState=\"NEW_ARRAY\"\n", new(true)},
		{"stopped with array error", "mdState=\"ERROR:PARITY_NOT_BIGGEST\"\nfsState=\"Stopped\"\n", new(true)},
		{"stopped with started md driver", "fsState=\"Stopped\"\nmdState=\"STARTED\"\n", new(false)},
		{"starting", "fsState=\"Starting\"\nmdState=\"STOPPED\"\n", new(false)},
		{"empty fsState", "fsState=\"\"\nmdState=\"STOPPED\"\n", new(false)},
		{"no fsState and mdState stopped", "mdState=\"STOPPED\"\n", new(true)},
		{"no fsState and new array", "mdState=\"NEW_ARRAY\"\n", new(false)},
		{"no state keys", "NAME=\"Tower\"\n", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			varPath := filepath.Join(t.TempDir(), "var.ini")
			if err := os.WriteFile(varPath, []byte(tt.varIni), 0o600); err != nil {
				t.Fatal(err)
			}
			info := &dto.SystemBootInfo{}
			(&BootInfoProvider{varIniPath: varPath}).populateFromVarIni(info)
			if (info.ArrayStopped == nil) != (tt.want == nil) || (tt.want != nil && *info.ArrayStopped != *tt.want) {
				t.Errorf("ArrayStopped = %v, want %v", info.ArrayStopped, tt.want)
			}
		})
	}
}
