package collectors

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const maxAssignableDevsIniBytes int64 = 1 << 20 // 1 MiB

// ErrAssignableDisksUnavailable indicates that Unraid's native devs.ini cannot
// be read, making assignable disk discovery unavailable.
var ErrAssignableDisksUnavailable = errors.New("assignable disks source unavailable")

// AssignableDisksOptions configures an AssignableDisksProvider.
type AssignableDisksOptions struct {
	DevsIniPath string
	RunLSBLK    func(ctx context.Context) (string, error)
	Now         func() time.Time
}

// AssignableDisksProvider reads Unraid's native devs.ini and enriches each
// assignable physical drive with kernel-only lsblk metadata without waking
// spun-down standby disks.
type AssignableDisksProvider struct {
	devsIniPath string
	runLSBLK    func(ctx context.Context) (string, error)
	now         func() time.Time
}

type devsINIEntry struct {
	Section    string
	Name       string
	Device     string
	ID         string
	Sectors    uint64
	SizeKiB    uint64
	SectorSize int
	Transport  string
}

// NewAssignableDisksProvider creates a provider for reading assignable drives
// from Unraid's native devs.ini.
func NewAssignableDisksProvider(opts AssignableDisksOptions) *AssignableDisksProvider {
	devsPath := opts.DevsIniPath
	if devsPath == "" {
		devsPath = constants.DevsIni
	}
	runLSBLK := opts.RunLSBLK
	if runLSBLK == nil {
		runLSBLK = defaultRunLSBLK
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &AssignableDisksProvider{
		devsIniPath: devsPath,
		runLSBLK:    runLSBLK,
		now:         now,
	}
}

// List reads devs.ini and enriches each entry with a single kernel-only lsblk
// invocation. Returns an empty non-nil list when devs.ini is readable and has
// no entries, or an error wrapping ErrAssignableDisksUnavailable when devs.ini
// cannot be opened or read.
func (p *AssignableDisksProvider) List(ctx context.Context) (*dto.AssignableDiskList, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data, err := readBoundedRegularFile(p.devsIniPath, maxAssignableDevsIniBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAssignableDisksUnavailable, err)
	}

	entries, err := parseDevsINI(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAssignableDisksUnavailable, err)
	}

	timestamp := p.now()
	if len(entries) == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &dto.AssignableDiskList{
			Disks:     []dto.AssignableDisk{},
			Count:     0,
			Timestamp: timestamp,
		}, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lsblkByDevice := loadLSBLKMetadata(ctx, p.runLSBLK)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	disks := make([]dto.AssignableDisk, 0, len(entries))
	for _, entry := range entries {
		disks = append(disks, buildAssignableDisk(entry, lsblkByDevice))
	}

	return &dto.AssignableDiskList{
		Disks:     disks,
		Count:     len(disks),
		Timestamp: timestamp,
	}, nil
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to read non-regular file: %s", path)
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file exceeds maximum size of %d bytes: %s", maxBytes, path)
	}

	// #nosec G304 -- path is configured from constants.DevsIni or test options, never user input.
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			logger.Debug("AssignableDisks: error closing devs.ini: %v", closeErr)
		}
	}()

	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to read non-regular file: %s", path)
	}
	if stat.Size() > maxBytes {
		return nil, fmt.Errorf("file exceeds maximum size of %d bytes: %s", maxBytes, path)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds maximum size of %d bytes: %s", maxBytes, path)
	}
	return data, nil
}

func parseDevsINI(r io.Reader) ([]devsINIEntry, error) {
	var entries []devsINIEntry
	var current *devsINIEntry

	flush := func() {
		if current == nil {
			return
		}
		if current.ID != "" || current.Device != "" {
			if current.Name == "" {
				current.Name = current.Section
			}
			entries = append(entries, *current)
		}
		current = nil
	}

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}

		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			flush()
			section := strings.Trim(strings.TrimSpace(line[1:len(line)-1]), `"`)
			current = &devsINIEntry{Section: section}
			continue
		}

		if current == nil {
			continue
		}

		key, rawVal, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val := strings.Trim(strings.TrimSpace(rawVal), `"`)

		switch key {
		case "name":
			current.Name = val
		case "device":
			current.Device = normalizeBlockDeviceName(val)
		case "id":
			current.ID = val
		case "sectors":
			// Cap at 55 bits so sectors * 512 cannot overflow uint64.
			if sectors, err := strconv.ParseUint(val, 10, 55); err == nil {
				current.Sectors = sectors
			}
		case "size":
			// Cap at 54 bits so KiB * 1024 cannot overflow uint64.
			if kib, err := strconv.ParseUint(val, 10, 54); err == nil {
				current.SizeKiB = kib
			}
		case "sector_size":
			if secSize, err := strconv.Atoi(val); err == nil && secSize > 0 {
				current.SectorSize = secSize
			}
		case "transport":
			current.Transport = val
		}
	}

	flush()

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan devs.ini: %w", err)
	}
	return entries, nil
}

func buildAssignableDisk(entry devsINIEntry, lsblkByDevice map[string]lsblkDiskMeta) dto.AssignableDisk {
	disk := dto.AssignableDisk{
		ID:             entry.ID,
		Name:           entry.Name,
		Device:         entry.Device,
		BytesPerSector: entry.SectorSize,
	}

	// Fallback size from devs.ini (size KiB preferred over 512-byte sectors).
	switch {
	case entry.SizeKiB > 0:
		disk.Size = entry.SizeKiB * 1024
	case entry.Sectors > 0:
		disk.Size = entry.Sectors * 512
	}

	var lsblkTran string
	if entry.Device != "" {
		if meta, ok := lsblkByDevice[entry.Device]; ok {
			lsblkTran = meta.Transport
			if meta.Size > 0 {
				disk.Size = meta.Size
			}
			if meta.BytesPerSector > 0 {
				disk.BytesPerSector = meta.BytesPerSector
			}
			if meta.FirmwareRevision != "" {
				disk.FirmwareRevision = meta.FirmwareRevision
			}
			if meta.Model != "" {
				disk.Model = meta.Model
			}
			if meta.SerialNumber != "" {
				disk.SerialNumber = meta.SerialNumber
			}
			if len(meta.Partitions) > 0 {
				disk.Partitions = cloneDiskPartitions(meta.Partitions)
			}
		}
	}

	disk.InterfaceType = resolveInterfaceType(lsblkTran, entry.Transport)

	if (disk.Model == "" || disk.SerialNumber == "") && disk.ID != "" {
		parsedModel, parsedSerial := parseModelSerialFromDiskID(disk.ID)
		if disk.Model == "" {
			disk.Model = parsedModel
		}
		if disk.SerialNumber == "" {
			disk.SerialNumber = parsedSerial
		}
	}

	return disk
}

func parseModelSerialFromDiskID(id string) (model, serial string) {
	lastUnderscore := strings.LastIndex(id, "_")
	if lastUnderscore <= 0 || lastUnderscore >= len(id)-1 {
		return "", ""
	}
	potentialModel := id[:lastUnderscore]
	potentialSerial := id[lastUnderscore+1:]
	if len(potentialSerial) < 4 || len(potentialSerial) > 30 {
		return "", ""
	}
	for _, ch := range potentialSerial {
		valid := (ch >= 'A' && ch <= 'Z') ||
			(ch >= 'a' && ch <= 'z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '-'
		if !valid {
			return "", ""
		}
	}
	return strings.ReplaceAll(potentialModel, "_", " "), potentialSerial
}
