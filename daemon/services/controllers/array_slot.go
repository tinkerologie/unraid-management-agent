package controllers

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
)

const (
	defaultArraySlotPollInterval       = 100 * time.Millisecond
	defaultArraySlotPollTimeout        = 2500 * time.Millisecond
	maxSlotNameLength                  = 64
	maxDiskIDLength                    = 256
	maxArraySlotIniBytes         int64 = 1 << 20 // 1 MiB
)

// ErrNotFound indicates a requested resource such as a canonical array slot was not found (HTTP 404).
var ErrNotFound = errors.New("not found")

// ArraySlotOptions configures an ArraySlotController.
// Zero-value fields default to production Unraid paths and behavior.
type ArraySlotOptions struct {
	VarIniPath        string
	DisksIniPath      string
	DevsIniPath       string
	EmhttpdSocketPath string
	Now               func() time.Time
	PollInterval      time.Duration
	PollTimeout       time.Duration
	OnUpdated         func()
}

// ArraySlotController manages guarded Unraid array slot assignments via emhttpd.
type ArraySlotController struct {
	mu                sync.Mutex
	varIniPath        string
	disksIniPath      string
	devsIniPath       string
	emhttpdSocketPath string
	emhttpd           *lib.EmhttpdClient
	now               func() time.Time
	pollInterval      time.Duration
	pollTimeout       time.Duration
	onUpdated         func()
}

// NewArraySlotController creates an ArraySlotController with the given options
// (or production Unraid defaults for zero-value fields).
func NewArraySlotController(opts ArraySlotOptions) *ArraySlotController {
	varIniPath := opts.VarIniPath
	if varIniPath == "" {
		varIniPath = constants.VarIni
	}
	disksIniPath := opts.DisksIniPath
	if disksIniPath == "" {
		disksIniPath = constants.DisksIni
	}
	devsIniPath := opts.DevsIniPath
	if devsIniPath == "" {
		devsIniPath = constants.DevsIni
	}
	emhttpdSocketPath := opts.EmhttpdSocketPath
	if emhttpdSocketPath == "" {
		emhttpdSocketPath = lib.EmhttpdSocket
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultArraySlotPollInterval
	}
	pollTimeout := opts.PollTimeout
	if pollTimeout <= 0 {
		pollTimeout = defaultArraySlotPollTimeout
	}

	return &ArraySlotController{
		varIniPath:        varIniPath,
		disksIniPath:      disksIniPath,
		devsIniPath:       devsIniPath,
		emhttpdSocketPath: emhttpdSocketPath,
		emhttpd:           lib.NewEmhttpdClient(emhttpdSocketPath, varIniPath),
		now:               nowFn,
		pollInterval:      pollInterval,
		pollTimeout:       pollTimeout,
		onUpdated:         opts.OnUpdated,
	}
}

// SetOnUpdatedIfNil installs a post-mutation callback (such as collector
// refresh) if none was explicitly provided in options.
func (c *ArraySlotController) SetOnUpdatedIfNil(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.onUpdated == nil {
		c.onUpdated = fn
	}
}

type arraySlotRecord struct {
	Name   string
	Idx    int
	HasIdx bool
	Type   string
	ID     string
	Device string
	Status string
}

type assignableDevRecord struct {
	Name   string
	Device string
	ID     string
}

// AssignSlot validates all array-slot guardrails and assigns an assignable disk
// from devs.ini to a canonical Data or Parity array slot via emhttpd.
func (c *ArraySlotController) AssignSlot(ctx context.Context, slot string, req *dto.ArraySlotAssignRequest) (*dto.ArraySlotAssignmentResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateCanonicalSlotName(slot); err != nil {
		return nil, err
	}
	if req == nil {
		return nil, fmt.Errorf("%w: request body is required", ErrInvalidRequest)
	}
	if err := validateDiskIDInput(req.DiskID); err != nil {
		return nil, err
	}

	return c.applySlotChange(ctx, slot, req.DiskID, req.Force, req.AllowParity, true)
}

// UnassignSlot validates all array-slot guardrails and clears a canonical Data
// or Parity array slot via emhttpd.
func (c *ArraySlotController) UnassignSlot(ctx context.Context, slot string, req *dto.ArraySlotUnassignRequest) (*dto.ArraySlotAssignmentResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateCanonicalSlotName(slot); err != nil {
		return nil, err
	}
	allowParity := false
	if req != nil {
		allowParity = req.AllowParity
	}
	return c.applySlotChange(ctx, slot, "", true, allowParity, false)
}

func (c *ArraySlotController) applySlotChange(ctx context.Context, slot, targetDiskID string, force, allowParity, assigning bool) (*dto.ArraySlotAssignmentResponse, error) {
	c.mu.Lock()
	var onUpdated func()

	resp, err := func() (*dto.ArraySlotAssignmentResponse, error) {
		defer func() {
			onUpdated = c.onUpdated
			c.mu.Unlock()
		}()

		unlockEmhttpd := lib.LockConfigFilePath(c.emhttpdSocketPath)
		defer unlockEmhttpd()

		mdState, err := c.readMDState()
		if err != nil {
			return nil, err
		}
		if mdState != "STOPPED" {
			return nil, fmt.Errorf("%w: array must be STOPPED to modify slot assignments (current state: %s)", ErrConflict, mdState)
		}

		slots, err := c.readDisksIni()
		if err != nil {
			return nil, err
		}

		slotEntry, ok := slots[slot]
		if !ok {
			return nil, fmt.Errorf("%w: array slot %q not found in disks.ini", ErrNotFound, slot)
		}
		if !slotEntry.HasIdx || slotEntry.Idx < 0 {
			return nil, fmt.Errorf("%w: array slot %q is missing a valid numeric idx in disks.ini", ErrUnavailable, slot)
		}

		isData := strings.EqualFold(slotEntry.Type, "Data")
		isParity := strings.EqualFold(slotEntry.Type, "Parity")
		if !isData && !isParity {
			return nil, fmt.Errorf("%w: slot %q is a non-array slot (type %q); only Data and Parity array slots are supported", ErrConflict, slot, slotEntry.Type)
		}

		if isParity && !allowParity {
			return nil, fmt.Errorf("%w: modifying parity slot %q requires allow_parity=true", ErrConflict, slot)
		}

		var fallbackDevice string
		if assigning {
			devs, err := c.readDevsIni()
			if err != nil {
				return nil, err
			}

			if slotEntry.ID != "" && slotEntry.ID != targetDiskID && !force {
				return nil, fmt.Errorf("%w: slot %q is already occupied by disk %q; set force=true to replace", ErrConflict, slot, slotEntry.ID)
			}

			devEntry, found := devs[targetDiskID]
			if !found {
				return nil, fmt.Errorf("%w: disk_id %q is not an assignable disk in devs.ini", ErrInvalidRequest, targetDiskID)
			}

			for name, rec := range slots {
				if name != slot && rec.ID == targetDiskID {
					return nil, fmt.Errorf("%w: disk_id %q is already assigned to slot %q in disks.ini", ErrConflict, targetDiskID, name)
				}
			}
			fallbackDevice = devEntry.Device
		}

		form := url.Values{}
		form.Set("changeDevice", "apply")
		form.Set(fmt.Sprintf("slotId.%d", slotEntry.Idx), targetDiskID)

		if err := c.emhttpd.PostUpdate(ctx, form); err != nil {
			if errors.Is(err, lib.ErrEmhttpdUnavailable) {
				return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
			}
			return nil, fmt.Errorf("%w: %w", ErrUpstream, err)
		}

		verified, pollErr := c.pollDisksIni(ctx, slot, targetDiskID)
		if pollErr != nil {
			return nil, fmt.Errorf("%w: %w", ErrUpstream, pollErr)
		}
		if verified == nil {
			return nil, fmt.Errorf("%w: emhttpd did not confirm slot %q assignment in disks.ini", ErrUpstream, slot)
		}

		device := verified.Device
		if assigning && device == "" {
			device = fallbackDevice
		}

		return &dto.ArraySlotAssignmentResponse{
			Slot:      verified.Name,
			Idx:       verified.Idx,
			Role:      arraySlotRole(verified.Name, verified.Type),
			DiskID:    verified.ID,
			Device:    device,
			Timestamp: c.now().UTC(),
		}, nil
	}()

	if err != nil {
		return nil, err
	}
	if onUpdated != nil {
		onUpdated()
	}
	return resp, nil
}

func validateCanonicalSlotName(slot string) error {
	if slot == "" {
		return fmt.Errorf("%w: slot name must not be empty", ErrInvalidRequest)
	}
	if len(slot) > maxSlotNameLength {
		return fmt.Errorf("%w: slot name exceeds maximum length of %d", ErrInvalidRequest, maxSlotNameLength)
	}
	for i := 0; i < len(slot); i++ {
		ch := slot[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if !isAlphaNum && ch != '_' && ch != '-' {
			return fmt.Errorf("%w: slot name %q contains invalid characters", ErrInvalidRequest, slot)
		}
	}
	return nil
}

func validateDiskIDInput(diskID string) error {
	if strings.TrimSpace(diskID) == "" {
		return fmt.Errorf("%w: disk_id must not be empty", ErrInvalidRequest)
	}
	if len(diskID) > maxDiskIDLength {
		return fmt.Errorf("%w: disk_id exceeds maximum length of %d", ErrInvalidRequest, maxDiskIDLength)
	}
	for i := 0; i < len(diskID); i++ {
		if diskID[i] < 0x20 || diskID[i] == 0x7f {
			return fmt.Errorf("%w: disk_id contains invalid control characters", ErrInvalidRequest)
		}
	}
	return nil
}

func arraySlotRole(slotName, slotType string) string {
	if strings.EqualFold(slotType, "Parity") {
		if strings.EqualFold(slotName, "parity2") {
			return "parity2"
		}
		return "parity"
	}
	return "data"
}

func normalizeSlotDeviceName(dev string) string {
	return strings.TrimPrefix(strings.TrimSpace(dev), "/dev/")
}

func readBoundedRegularIniFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to read non-regular file: %s", path)
	}
	if info.Size() > maxArraySlotIniBytes {
		return nil, fmt.Errorf("file exceeds maximum size of %d bytes: %s", maxArraySlotIniBytes, path)
	}

	// #nosec G304 -- path is a controlled Unraid runtime INI path or test temp path
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to read non-regular file: %s", path)
	}
	if stat.Size() > maxArraySlotIniBytes {
		return nil, fmt.Errorf("file exceeds maximum size of %d bytes: %s", maxArraySlotIniBytes, path)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxArraySlotIniBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxArraySlotIniBytes {
		return nil, fmt.Errorf("file exceeds maximum size of %d bytes: %s", maxArraySlotIniBytes, path)
	}
	return data, nil
}

func (c *ArraySlotController) readMDState() (string, error) {
	data, err := readBoundedRegularIniFile(c.varIniPath)
	if err != nil {
		return "", fmt.Errorf("%w: failed to read var.ini: %w", ErrUnavailable, err)
	}

	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		key, val, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		if strings.TrimSpace(key) == "mdState" {
			state := strings.Trim(strings.TrimSpace(val), `"`)
			if state == "" {
				return "", fmt.Errorf("%w: mdState is empty in var.ini", ErrUnavailable)
			}
			return state, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("%w: failed to scan var.ini: %w", ErrUnavailable, err)
	}
	return "", fmt.Errorf("%w: mdState not found in var.ini", ErrUnavailable)
}

func (c *ArraySlotController) readDisksIni() (map[string]arraySlotRecord, error) {
	data, err := readBoundedRegularIniFile(c.disksIniPath)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to read disks.ini: %w", ErrUnavailable, err)
	}

	slots := make(map[string]arraySlotRecord)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	var current *arraySlotRecord

	flush := func() {
		if current != nil && current.Name != "" {
			slots[current.Name] = *current
		}
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			flush()
			sectionName := strings.Trim(strings.TrimSpace(line[1:len(line)-1]), `"`)
			current = &arraySlotRecord{Name: sectionName}
			continue
		}
		if current == nil {
			continue
		}
		key, val, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.Trim(strings.TrimSpace(val), `"`)
		switch key {
		case "name":
			if val != "" {
				current.Name = val
			}
		case "idx":
			if parsed, parseErr := strconv.Atoi(val); parseErr == nil {
				current.Idx = parsed
				current.HasIdx = true
			}
		case "type":
			current.Type = val
		case "id":
			current.ID = val
		case "device":
			current.Device = normalizeSlotDeviceName(val)
		case "status":
			current.Status = val
		}
	}
	flush()

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%w: failed to scan disks.ini: %w", ErrUnavailable, err)
	}
	return slots, nil
}

func (c *ArraySlotController) readDevsIni() (map[string]assignableDevRecord, error) {
	data, err := readBoundedRegularIniFile(c.devsIniPath)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to read devs.ini: %w", ErrUnavailable, err)
	}

	devs := make(map[string]assignableDevRecord)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	var current *assignableDevRecord

	flush := func() {
		if current != nil && current.ID != "" {
			devs[current.ID] = *current
		}
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			flush()
			sectionName := strings.Trim(strings.TrimSpace(line[1:len(line)-1]), `"`)
			current = &assignableDevRecord{Name: sectionName}
			continue
		}
		if current == nil {
			continue
		}
		key, val, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.Trim(strings.TrimSpace(val), `"`)
		switch key {
		case "name":
			if val != "" {
				current.Name = val
			}
		case "id":
			current.ID = val
		case "device":
			current.Device = normalizeSlotDeviceName(val)
		}
	}
	flush()

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%w: failed to scan devs.ini: %w", ErrUnavailable, err)
	}
	return devs, nil
}

func (c *ArraySlotController) pollDisksIni(ctx context.Context, slot, wantDiskID string) (*arraySlotRecord, error) {
	check := func() *arraySlotRecord {
		slots, err := c.readDisksIni()
		if err != nil {
			return nil
		}
		rec, ok := slots[slot]
		if !ok || rec.ID != wantDiskID {
			return nil
		}
		return &rec
	}

	if rec := check(); rec != nil {
		return rec, nil
	}

	deadline := time.NewTimer(c.pollTimeout)
	defer deadline.Stop()

	ticker := time.NewTicker(c.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return check(), nil
		case <-ticker.C:
			if rec := check(); rec != nil {
				return rec, nil
			}
		}
	}
}
