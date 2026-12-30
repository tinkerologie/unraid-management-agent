package controllers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	defaultNTPServer            = "pool.ntp.org"
	ntpServerSlots              = 4
	defaultSettingsPollInterval = 100 * time.Millisecond
	defaultSettingsPollTimeout  = 2500 * time.Millisecond
	resetTZTimeout              = 10 * time.Second
	manualClockTolerance        = 5 * time.Second
)

// Typed controller error sentinels mapped to HTTP status codes by API handlers.
var (
	// ErrInvalidRequest indicates a client validation error (HTTP 400).
	ErrInvalidRequest = errors.New("invalid request")
	// ErrConflict indicates a configuration conflict such as a port collision (HTTP 409).
	ErrConflict = errors.New("conflict")
	// ErrUnavailable indicates a required Unraid runtime source or emhttpd socket is unavailable (HTTP 503).
	ErrUnavailable = errors.New("unavailable")
	// ErrUpstream indicates emhttpd rejected or failed to confirm an update (HTTP 502).
	ErrUpstream = errors.New("upstream error")
)

// SystemSettingsOptions configures a SystemSettingsController.
// Zero-value fields default to production Unraid paths and behavior.
type SystemSettingsOptions struct {
	VarIniPath        string
	IdentCfgPath      string
	TimezonesKeyPath  string
	EmhttpdSocketPath string
	AgentPort         int
	ListProcessNames  func() map[string]struct{}
	SSHPortTaken      func(port int) bool // whether a process other than sshd listens on port
	ResetTZ           func(ctx context.Context) error
	Now               func() time.Time
	PollInterval      time.Duration
	PollTimeout       time.Duration
	OnSettingsUpdated func()
}

// SystemSettingsController manages persistent Unraid system time/NTP and SSH
// configuration via emhttpd, serializing all mutations through a shared mutex.
type SystemSettingsController struct {
	mu                sync.Mutex
	varIniPath        string
	identCfgPath      string
	timezonesKeyPath  string
	agentPort         int
	emhttpd           *lib.EmhttpdClient
	listProcessNames  func() map[string]struct{}
	sshPortTaken      func(port int) bool
	resetTZ           func(ctx context.Context) error
	now               func() time.Time
	pollInterval      time.Duration
	pollTimeout       time.Duration
	onSettingsUpdated func()
}

// NewSystemSettingsController creates a new SystemSettingsController using the
// supplied options (or Unraid production defaults for zero values).
func NewSystemSettingsController(opts SystemSettingsOptions) *SystemSettingsController {
	varIniPath := opts.VarIniPath
	if varIniPath == "" {
		varIniPath = constants.VarIni
	}
	identCfgPath := opts.IdentCfgPath
	if identCfgPath == "" {
		identCfgPath = constants.IdentCfg
	}
	timezonesKeyPath := opts.TimezonesKeyPath
	if timezonesKeyPath == "" {
		timezonesKeyPath = constants.TimezonesKeyPath
	}
	sshPortTaken := opts.SSHPortTaken
	if sshPortTaken == nil {
		sshPortTaken = func(port int) bool { return lib.PortHeldByOther("/proc", port, "sshd") }
	}
	resetTZ := opts.ResetTZ
	if resetTZ == nil {
		resetTZ = defaultResetTZ
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultSettingsPollInterval
	}
	pollTimeout := opts.PollTimeout
	if pollTimeout <= 0 {
		pollTimeout = defaultSettingsPollTimeout
	}

	return &SystemSettingsController{
		varIniPath:        varIniPath,
		identCfgPath:      identCfgPath,
		timezonesKeyPath:  timezonesKeyPath,
		agentPort:         opts.AgentPort,
		emhttpd:           lib.NewEmhttpdClient(opts.EmhttpdSocketPath, varIniPath),
		listProcessNames:  opts.ListProcessNames,
		sshPortTaken:      sshPortTaken,
		resetTZ:           resetTZ,
		now:               nowFn,
		pollInterval:      pollInterval,
		pollTimeout:       pollTimeout,
		onSettingsUpdated: opts.OnSettingsUpdated,
	}
}

// SetOnSettingsUpdatedIfNil installs a post-mutation callback (such as cache
// refresh) if none was explicitly provided in options.
func (c *SystemSettingsController) SetOnSettingsUpdatedIfNil(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.onSettingsUpdated == nil {
		c.onSettingsUpdated = fn
	}
}

// GetSystemTime returns the server's current UTC time, configured timezone,
// NTP state, NTP daemon status, and 4 positional NTP server slots.
func (c *SystemSettingsController) GetSystemTime(_ context.Context) (*dto.SystemTime, error) {
	return c.readSystemTime()
}

// ListTimezones parses Unraid's selectable timezone table (IANA|Display Label).
// Returns ErrUnavailable if the timezone table cannot be read.
func (c *SystemSettingsController) ListTimezones(_ context.Context) (*dto.TimezoneList, error) {
	options, err := c.loadTimezoneTable()
	if err != nil {
		return nil, fmt.Errorf("%w: failed to read timezone table: %v", ErrUnavailable, err)
	}
	return &dto.TimezoneList{
		Timezones: options,
		Count:     len(options),
		Timestamp: c.now().UTC(),
	}, nil
}

// UpdateSystemTime validates and applies a partial persistent update to system
// time, timezone, and NTP configuration via emhttpd (setDateTime=apply).
func (c *SystemSettingsController) UpdateSystemTime(ctx context.Context, req *dto.SystemTimeUpdateRequest) (*dto.SystemTime, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil || (req.TimeZone == nil && req.UseNTP == nil && req.NTPServers == nil && req.ManualDateTime == nil) {
		return nil, fmt.Errorf("%w: at least one field must be provided", ErrInvalidRequest)
	}

	// Validate standalone fields before acquiring the write lock or touching emhttpd.
	if req.TimeZone != nil {
		if err := c.validateTimezone(*req.TimeZone); err != nil {
			return nil, err
		}
	}

	var parsedServers [ntpServerSlots]string
	if req.NTPServers != nil {
		var err error
		parsedServers, err = validateNTPServers(*req.NTPServers)
		if err != nil {
			return nil, err
		}
	}

	if req.ManualDateTime != nil && *req.ManualDateTime != "" {
		if _, err := lib.ValidateManualDateTime(*req.ManualDateTime); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
	}

	c.mu.Lock()
	var onUpdated func()

	updated, err := func() (*dto.SystemTime, error) {
		defer func() {
			onUpdated = c.onSettingsUpdated
			c.mu.Unlock()
		}()
		if c.identCfgPath != "" {
			unlockIdent := lib.LockConfigFilePath(c.identCfgPath)
			defer unlockIdent()
		}

		current, err := c.readSystemTimeConfig()
		if err != nil {
			return nil, err
		}

		effectiveTZ := current.timeZone
		if req.TimeZone != nil {
			effectiveTZ = *req.TimeZone
		}

		effectiveUseNTP := current.useNTP
		if req.UseNTP != nil {
			effectiveUseNTP = *req.UseNTP
		}

		var effectiveServers [ntpServerSlots]string
		if req.NTPServers != nil {
			effectiveServers = parsedServers
		} else {
			for i := 0; i < ntpServerSlots && i < len(current.ntpServers); i++ {
				effectiveServers[i] = current.ntpServers[i]
			}
		}

		if effectiveUseNTP && allEmpty(effectiveServers) {
			effectiveServers[0] = defaultNTPServer
		}

		// localNow returns the wall-clock time in the effective timezone.
		localNow := func() string {
			now := c.now()
			if effectiveTZ != "" && !strings.EqualFold(effectiveTZ, "custom") {
				if loc, loadErr := time.LoadLocation(effectiveTZ); loadErr == nil {
					now = now.In(loc)
				}
			}
			return now.Format(lib.ManualDateTimeLayout)
		}

		var effectiveManualDT string
		if effectiveUseNTP {
			if req.ManualDateTime != nil {
				return nil, fmt.Errorf("%w: manual_date_time cannot be set when use_ntp is true", ErrInvalidRequest)
			}
		} else {
			switch {
			case req.ManualDateTime != nil:
				if _, err := lib.ValidateManualDateTime(*req.ManualDateTime); err != nil {
					return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
				}
				effectiveManualDT = *req.ManualDateTime
			case current.useNTP:
				return nil, fmt.Errorf("%w: manual_date_time is required when disabling NTP", ErrInvalidRequest)
			default:
				effectiveManualDT = localNow()
			}
		}

		form := url.Values{}
		form.Set("setDateTime", "apply")
		form.Set("timeZone", effectiveTZ)
		if effectiveUseNTP {
			form.Set("USE_NTP", "yes")
		} else {
			form.Set("USE_NTP", "no")
			form.Set("newDateTime", effectiveManualDT)
		}
		form.Set("NTP_SERVER1", effectiveServers[0])
		form.Set("NTP_SERVER2", effectiveServers[1])
		form.Set("NTP_SERVER3", effectiveServers[2])
		form.Set("NTP_SERVER4", effectiveServers[3])

		postedAt := time.Now()
		if err := c.emhttpd.PostUpdate(ctx, form); err != nil {
			if errors.Is(err, lib.ErrEmhttpdUnavailable) {
				return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
			}
			return nil, fmt.Errorf("%w: %v", ErrUpstream, err)
		}

		confirmed, pollErr := c.pollVarIni(ctx, func(varIni map[string]string) bool {
			return varIniMatchesTimeSettings(varIni, effectiveTZ, effectiveUseNTP, effectiveServers)
		})
		if pollErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrUpstream, pollErr)
		}
		if !confirmed {
			return nil, fmt.Errorf("%w: emhttpd did not confirm system time update in var.ini", ErrUpstream)
		}

		if effectiveTZ != current.timeZone {
			if tzErr := c.resetTZ(ctx); tzErr != nil {
				logger.Warning("SystemSettings: ResetTZ.php failed (best-effort): %v", tzErr)
			}
		}

		// var.ini never shows whether emhttpd set the clock, so compare the clock itself.
		if req.ManualDateTime != nil {
			clockSet, pollErr := c.pollVarIni(ctx, func(map[string]string) bool {
				return manualClockMatches(localNow(), effectiveManualDT, time.Since(postedAt))
			})
			if pollErr != nil {
				return nil, fmt.Errorf("%w: %w", ErrUpstream, pollErr)
			}
			if !clockSet {
				return nil, fmt.Errorf("%w: time settings were saved but the system clock did not change to %s", ErrUpstream, effectiveManualDT)
			}
		}

		return c.readSystemTime()
	}()

	if err != nil {
		return nil, err
	}
	if onUpdated != nil {
		onUpdated()
	}
	return updated, nil
}

// manualClockMatches reports whether the local wall-clock time now is the requested time plus
// at most the time elapsed since it was submitted.
func manualClockMatches(now, requested string, elapsed time.Duration) bool {
	nowTime, nowErr := time.Parse(lib.ManualDateTimeLayout, now)
	requestedTime, requestedErr := time.Parse(lib.ManualDateTimeLayout, requested)
	if nowErr != nil || requestedErr != nil {
		return false
	}
	diff := nowTime.Sub(requestedTime)
	return diff >= -manualClockTolerance && diff <= elapsed+manualClockTolerance
}

type systemTimeConfig struct {
	timeZone   string
	useNTP     bool
	ntpServers []string
}

func (c *SystemSettingsController) readSystemTimeConfig() (*systemTimeConfig, error) {
	varIni, varErr := c.readVarIni()
	identCfg, identErr := c.readIdentCfg()
	if varErr != nil && identErr != nil {
		return nil, fmt.Errorf("%w: failed to read runtime and boot system time configuration", ErrUnavailable)
	}

	tz := firstNonEmpty(varIni["timeZone"], varIni["TIMEZONE"], identCfg["timeZone"], identCfg["TIMEZONE"])

	useNTPRaw := ""
	if v, ok := varIni["USE_NTP"]; ok {
		useNTPRaw = v
	} else {
		useNTPRaw = identCfg["USE_NTP"]
	}
	useNTP := strings.EqualFold(useNTPRaw, "yes")

	// When var.ini contains time/NTP keys, treat absent NTP_SERVER1..4 slots as ""
	// so cleared runtime slots never fall back to stale ident.cfg entries.
	serverSource := identCfg
	if varErr == nil && hasVarIniNTPState(varIni) {
		serverSource = varIni
	}

	servers := []string{
		serverSource["NTP_SERVER1"],
		serverSource["NTP_SERVER2"],
		serverSource["NTP_SERVER3"],
		serverSource["NTP_SERVER4"],
	}

	return &systemTimeConfig{
		timeZone:   tz,
		useNTP:     useNTP,
		ntpServers: servers,
	}, nil
}

func (c *SystemSettingsController) readSystemTime() (*dto.SystemTime, error) {
	cfg, err := c.readSystemTimeConfig()
	if err != nil {
		return nil, err
	}

	nowUTC := c.now().UTC()
	return &dto.SystemTime{
		CurrentTime: nowUTC.Format(time.RFC3339),
		TimeZone:    cfg.timeZone,
		UseNTP:      cfg.useNTP,
		NTPRunning:  c.isProcessRunning("ntpd", "chronyd"),
		NTPServers:  cfg.ntpServers,
		Timestamp:   nowUTC,
	}, nil
}

func (c *SystemSettingsController) loadTimezoneTable() ([]dto.TimezoneOption, error) {
	// #nosec G304 -- timezonesKeyPath is a controlled Unraid path or test fixture
	data, err := os.ReadFile(c.timezonesKeyPath)
	if err != nil {
		return nil, err
	}

	options := make([]dto.TimezoneOption, 0)
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		value, label, found := strings.Cut(line, "|")
		if !found {
			continue
		}
		value = strings.TrimSpace(value)
		label = strings.TrimSpace(label)
		if value == "" {
			continue
		}
		if label == "" {
			label = value
		}
		options = append(options, dto.TimezoneOption{
			Value: value,
			Label: label,
		})
	}
	return options, nil
}

func (c *SystemSettingsController) validateTimezone(tz string) error {
	if err := lib.ValidateTimezone(tz); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}

	options, err := c.loadTimezoneTable()
	if err == nil {
		for _, opt := range options {
			if opt.Value == tz {
				return nil
			}
		}
		return fmt.Errorf("%w: timezone %q is not in Unraid's timezone list", ErrInvalidRequest, tz)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: failed to read timezone allowlist: %v", ErrUnavailable, err)
	}

	// Fallback to safe IANA validation only when timezones.key is absent.
	if _, loadErr := time.LoadLocation(tz); loadErr != nil {
		return fmt.Errorf("%w: invalid IANA timezone %q", ErrInvalidRequest, tz)
	}
	return nil
}

func validateNTPServers(servers []string) ([ntpServerSlots]string, error) {
	var out [ntpServerSlots]string
	if len(servers) > ntpServerSlots {
		return out, fmt.Errorf("%w: ntp_servers accepts at most %d entries", ErrInvalidRequest, ntpServerSlots)
	}
	for i, raw := range servers {
		cleaned := strings.Trim(raw, " ")
		if cleaned == "" {
			continue
		}
		if err := lib.ValidateNTPServer(cleaned); err != nil {
			return out, fmt.Errorf("%w: ntp_servers[%d]: %v", ErrInvalidRequest, i, err)
		}
		out[i] = cleaned
	}
	return out, nil
}

func varIniMatchesTimeSettings(varIni map[string]string, tz string, useNTP bool, servers [ntpServerSlots]string) bool {
	if varIni["timeZone"] != tz {
		return false
	}
	if strings.EqualFold(varIni["USE_NTP"], "yes") != useNTP {
		return false
	}
	return varIni["NTP_SERVER1"] == servers[0] &&
		varIni["NTP_SERVER2"] == servers[1] &&
		varIni["NTP_SERVER3"] == servers[2] &&
		varIni["NTP_SERVER4"] == servers[3]
}

func hasVarIniNTPState(varIni map[string]string) bool {
	for _, key := range []string{"USE_NTP", "NTP_SERVER1", "NTP_SERVER2", "NTP_SERVER3", "NTP_SERVER4"} {
		if _, ok := varIni[key]; ok {
			return true
		}
	}
	return false
}

func allEmpty(servers [ntpServerSlots]string) bool {
	for _, s := range servers {
		if s != "" {
			return false
		}
	}
	return true
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (c *SystemSettingsController) readVarIni() (map[string]string, error) {
	return parseKeyValueFile(c.varIniPath)
}

func (c *SystemSettingsController) readIdentCfg() (map[string]string, error) {
	return parseKeyValueFile(c.identCfgPath)
}

func parseKeyValueFile(path string) (map[string]string, error) {
	// #nosec G304 -- controlled runtime/boot config path or test fixture
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	values := make(map[string]string)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.Trim(strings.TrimSpace(val), `"`)
		if key != "" {
			values[key] = val
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

func (c *SystemSettingsController) isProcessRunning(names ...string) bool {
	if c.listProcessNames != nil {
		processes := c.listProcessNames()
		for _, name := range names {
			if _, ok := processes[name]; ok {
				return true
			}
		}
		return false
	}
	return anyProcessRunning("/proc", names...)
}

func (c *SystemSettingsController) pollVarIni(ctx context.Context, match func(map[string]string) bool) (bool, error) {
	if varIni, err := c.readVarIni(); err == nil && match(varIni) {
		return true, nil
	}

	deadline := time.NewTimer(c.pollTimeout)
	defer deadline.Stop()

	ticker := time.NewTicker(c.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-deadline.C:
			if varIni, err := c.readVarIni(); err == nil && match(varIni) {
				return true, nil
			}
			return false, nil
		case <-ticker.C:
			if varIni, err := c.readVarIni(); err == nil && match(varIni) {
				return true, nil
			}
		}
	}
}

func anyProcessRunning(root string, names ...string) bool {
	if len(names) == 0 {
		return false
	}
	targets := make(map[string]struct{}, len(names))
	for _, name := range names {
		targets[name] = struct{}{}
	}

	// #nosec G304 -- root is /proc in production or a test temp directory
	procDir, err := os.Open(root)
	if err != nil {
		return false
	}
	defer func() { _ = procDir.Close() }()

	entries, err := procDir.Readdirnames(-1)
	if err != nil {
		return false
	}

	for _, entry := range entries {
		if _, err := strconv.Atoi(entry); err != nil {
			continue
		}
		// #nosec G304 -- path built from controlled proc root and numeric PID directory entry
		commBytes, err := os.ReadFile(filepath.Join(root, entry, "comm"))
		if err != nil {
			continue
		}
		if _, ok := targets[strings.TrimSpace(string(commBytes))]; ok {
			return true
		}
	}
	return false
}

func defaultResetTZ(ctx context.Context) error {
	runCtx, cancel := context.WithTimeout(ctx, resetTZTimeout)
	defer cancel()
	_, err := lib.ExecCommandOutputWithContext(runCtx, constants.PHPBin, constants.ResetTZScript)
	return err
}
