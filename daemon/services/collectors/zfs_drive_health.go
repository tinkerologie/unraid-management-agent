package collectors

import (
	"context"
	"os"
	"path/filepath"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

// poolDrives lists the leaf members of a pool: the devices under each vdev,
// or the vdev itself when it is a single disk. It returns nil when the pool
// has no vdevs (status unavailable).
func poolDrives(pool *dto.ZFSPool) []dto.ZFSDrive {
	var drives []dto.ZFSDrive
	for _, vdev := range pool.VDEVs {
		if len(vdev.Devices) == 0 {
			if vdev.Type == "disk" {
				drives = append(drives, dto.ZFSDrive{Name: vdev.Name, State: vdev.State})
			}
			continue
		}
		for _, dev := range vdev.Devices {
			drives = append(drives, dto.ZFSDrive{Name: dev.Name, Vdev: vdev.Name, State: dev.State})
		}
	}
	return drives
}

// resolveWholeDisk maps a pool member as `zpool status` prints it (a
// partition such as sdb1 or nvme0n1p1, a whole disk, a device-mapper name or
// a /dev/disk/by-* link name) to the kernel name of the disk it lives on.
// It returns "" when the member cannot be found (e.g. a missing device that
// zpool shows by GUID).
func resolveWholeDisk(sysRoot, devRoot, member string) string {
	alias := filepath.Base(member)
	if alias == "." || alias == ".." || alias == string(filepath.Separator) {
		return ""
	}
	node := alias
	if _, err := os.Stat(filepath.Join(sysRoot, "class", "block", node)); err != nil {
		// Alias names (by-id links such as nvme-eui.0025...) may contain
		// characters kernel names don't; the resolved name is checked below.
		node = ""
		for _, dir := range []string{"mapper", filepath.Join("disk", "by-id"), filepath.Join("disk", "by-partuuid")} {
			target, err := filepath.EvalSymlinks(filepath.Join(devRoot, dir, alias))
			if err == nil {
				node = filepath.Base(target)
				break
			}
		}
		if node == "" {
			return ""
		}
	}

	// Follow device-mapper layers (LUKS) down to the partition, then the
	// partition up to its disk. Three hops cover dm -> partition -> disk.
	for range 3 {
		if !blockDeviceName.MatchString(node) {
			return ""
		}
		block := filepath.Join(sysRoot, "class", "block", node)
		if slaves, err := os.ReadDir(filepath.Join(block, "slaves")); err == nil && len(slaves) > 0 {
			node = slaves[0].Name()
			continue
		}
		// A partition's sysfs directory sits inside its disk's directory.
		if real, err := filepath.EvalSymlinks(filepath.Join(block, "partition")); err == nil {
			return filepath.Base(filepath.Dir(filepath.Dir(real)))
		}
		if _, err := os.Stat(block); err != nil {
			return ""
		}
		return node
	}
	return ""
}

// attachDrives fills each pool's Drives with its members, the disk
// each one is on, and that disk's shared cached SMART health, honoring ctx.
func (c *ZFSCollector) attachDrives(ctx context.Context, pools []dto.ZFSPool) {
	spinStates := unraidSpinStates(c.disksIni)
	var disks []diskRef
	for i := range pools {
		pools[i].Drives = poolDrives(&pools[i])
		for j := range pools[i].Drives {
			drive := &pools[i].Drives[j]
			drive.Disk = resolveWholeDisk(c.sysRoot, c.devRoot, drive.Name)
			if drive.Disk != "" {
				disks = append(disks, describeDisk(c.sysRoot, drive.Disk, spinStates))
			}
		}
	}
	if c.driveHealth == nil {
		return
	}
	health := c.driveHealth.LookupDriveHealth(ctx, SMARTCallerZFS, disks)
	for i := range pools {
		for j := range pools[i].Drives {
			drive := &pools[i].Drives[j]
			if h, ok := health[drive.Disk]; ok {
				drive.Health = h
			}
		}
	}
}
