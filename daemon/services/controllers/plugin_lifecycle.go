package controllers

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/plugininventory"
)

// Sentinel errors returned by PluginLifecycleService and mapped to HTTP status codes.
var (
	ErrInvalidPluginURL        = errors.New("invalid plugin install URL")
	ErrInvalidPluginName       = errors.New("invalid plugin name")
	ErrPluginNotFound          = errors.New("plugin not found")
	ErrOperationNotFound       = errors.New("plugin operation not found")
	ErrOperationNotRunning     = errors.New("plugin operation is not running")
	ErrOperationNotCancellable = errors.New("a running plugin removal cannot be cancelled because stopping it partway would leave the plugin half removed")
	ErrProtectedPlugin         = errors.New("plugin is protected and must be managed through Unraid's native Plugin Manager")
	ErrPluginAlreadyInstalled  = errors.New("plugin is already installed")
	ErrPluginUpdateBlocked     = errors.New("plugin update is blocked by compatibility or validation checks")
	ErrServiceClosed           = errors.New("plugin lifecycle service is shutting down")
)

const (
	pluginUpdateStatusCurrent          = "up_to_date"
	pluginUpdateStatusAvailable        = "update_available"
	pluginUpdateStatusIncompatible     = "update_incompatible"
	pluginUpdateStatusValidationFailed = "validation_failed"
)

// PluginLifecycleErrorCode maps a plugin lifecycle error to its stable
// machine-readable error code shared across REST and MCP responses.
func PluginLifecycleErrorCode(err error) string {
	var inProgress *OperationInProgressError
	if errors.As(err, &inProgress) {
		return "operation_in_progress"
	}

	switch {
	case errors.Is(err, ErrInvalidPluginURL):
		return "invalid_url"
	case errors.Is(err, ErrInvalidPluginName):
		return "invalid_plugin_name"
	case errors.Is(err, ErrPluginNotFound):
		return "plugin_not_found"
	case errors.Is(err, ErrOperationNotFound):
		return "operation_not_found"
	case errors.Is(err, ErrOperationNotRunning):
		return "operation_not_running"
	case errors.Is(err, ErrOperationNotCancellable):
		return "operation_not_cancellable"
	case errors.Is(err, ErrProtectedPlugin):
		return "protected_plugin"
	case errors.Is(err, ErrPluginAlreadyInstalled):
		return "plugin_already_installed"
	case errors.Is(err, ErrPluginUpdateBlocked):
		return "plugin_update_blocked"
	case errors.Is(err, ErrServiceClosed):
		return "service_unavailable"
	default:
		return "plugin_operation_failed"
	}
}

func isProtectedInstalledPlugin(item plugininventory.InstalledPlugin) bool {
	return lib.IsProtectedPluginName(item.Info.Name) ||
		lib.IsProtectedPluginName(item.Link) ||
		lib.IsProtectedPluginName(item.Target)
}

// OperationInProgressError is returned when a second plugin lifecycle mutation
// is requested while another mutation is already running.
type OperationInProgressError struct {
	ActiveOperationID string
}

// Error implements error.
func (e *OperationInProgressError) Error() string {
	return fmt.Sprintf("another plugin operation (%s) is already in progress", e.ActiveOperationID)
}

// PluginStreamRunner executes a plugin command and streams combined output lines.
type PluginStreamRunner func(ctx context.Context, onLine func(line string, truncated bool), command string, args ...string) error

// PluginLifecycleOptions configures a PluginLifecycleService.
// Zero values use production Unraid defaults.
type PluginLifecycleOptions struct {
	Resolver                  *plugininventory.Resolver
	Runner                    PluginStreamRunner
	DownloadManifest          PluginManifestDownloader
	LookupIP                  func(ctx context.Context, host string) ([]net.IP, error)
	Hub                       *domain.EventBus
	Slot                      chan struct{}
	Now                       func() time.Time
	CommandTimeout            time.Duration
	MaxOutputLines            int
	MaxLineBytes              int
	MaxCompleted              int
	CompletedTTL              time.Duration
	ProgressBroadcastInterval time.Duration
	PluginBin                 string
	BootDir                   string
}

// PluginLifecycleService manages asynchronous Unraid .plg plugin lifecycle
// operations (install, update, update-all, remove), sharing a single serialized
// slot with plugin update checks and enforcing bounded in-memory retention.
type PluginLifecycleService struct {
	resolver                  plugininventory.Resolver
	runner                    PluginStreamRunner
	downloadManifest          PluginManifestDownloader
	lookupIP                  func(ctx context.Context, host string) ([]net.IP, error)
	downloadDialContext       func(ctx context.Context, network, addr string) (net.Conn, error)
	downloadTLSConfig         *tls.Config
	hub                       *domain.EventBus
	slot                      chan struct{}
	now                       func() time.Time
	commandTimeout            time.Duration
	maxOutputLines            int
	maxLineBytes              int
	maxCompleted              int
	completedTTL              time.Duration
	progressBroadcastInterval time.Duration
	pluginBin                 string
	bootDir                   string

	baseCtx    context.Context
	baseCancel context.CancelFunc
	wg         sync.WaitGroup

	mu                    sync.Mutex
	closed                bool
	ops                   map[string]*dto.PluginOperation
	order                 []string
	activeOpID            string
	activeCancel          context.CancelFunc
	activeUncancellable   bool
	progressFlush         *time.Timer
	lastProgressBroadcast map[string]time.Time
}

// NewPluginLifecycleService constructs a PluginLifecycleService with production
// defaults for any omitted options.
func NewPluginLifecycleService(opts PluginLifecycleOptions) *PluginLifecycleService {
	resolver := plugininventory.NewResolver()
	if opts.Resolver != nil {
		resolver = *opts.Resolver
	}
	maxOutputLines := opts.MaxOutputLines
	if maxOutputLines <= 0 {
		maxOutputLines = constants.PluginOperationMaxOutputLines
	}
	maxLineBytes := opts.MaxLineBytes
	if maxLineBytes <= 0 {
		maxLineBytes = constants.PluginOperationMaxLineBytes
	}
	maxCompleted := opts.MaxCompleted
	if maxCompleted <= 0 {
		maxCompleted = constants.PluginOperationMaxCompleted
	}
	completedTTL := opts.CompletedTTL
	if completedTTL <= 0 {
		completedTTL = constants.PluginOperationTTL
	}
	commandTimeout := opts.CommandTimeout
	if commandTimeout <= 0 {
		commandTimeout = constants.PluginOperationTimeout
	}
	progressInterval := opts.ProgressBroadcastInterval
	if progressInterval <= 0 {
		progressInterval = 100 * time.Millisecond
	}
	slot := opts.Slot
	if slot == nil {
		slot = pluginCheckSlot
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	lookupIP := opts.LookupIP
	if lookupIP == nil {
		lookupIP = defaultLookupIP
	}
	pluginBin := opts.PluginBin
	if pluginBin == "" {
		pluginBin = constants.PluginBin
	}
	bootDir := opts.BootDir
	if bootDir == "" {
		bootDir = constants.PluginsConfigDir
	}
	runner := opts.Runner
	if runner == nil {
		lineCap := maxLineBytes
		runner = func(ctx context.Context, onLine func(string, bool), command string, args ...string) error {
			return lib.ExecCommandStreamWithCancelHook(ctx, lineCap, pluginLifecycleCancelInspect, onLine, command, args...)
		}
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	svc := &PluginLifecycleService{
		resolver:                  resolver,
		runner:                    runner,
		lookupIP:                  lookupIP,
		hub:                       opts.Hub,
		slot:                      slot,
		now:                       nowFn,
		commandTimeout:            commandTimeout,
		maxOutputLines:            maxOutputLines,
		maxLineBytes:              maxLineBytes,
		maxCompleted:              maxCompleted,
		completedTTL:              completedTTL,
		progressBroadcastInterval: progressInterval,
		pluginBin:                 pluginBin,
		bootDir:                   bootDir,
		baseCtx:                   baseCtx,
		baseCancel:                baseCancel,
		ops:                       make(map[string]*dto.PluginOperation),
		lastProgressBroadcast:     make(map[string]time.Time),
	}
	if opts.DownloadManifest != nil {
		svc.downloadManifest = opts.DownloadManifest
	} else {
		svc.downloadManifest = svc.downloadPluginManifest
	}
	return svc
}

// Close cancels any running plugin operation, kills its process group cleanly,
// and waits for all background workers to exit. It does not wait for a running
// remove, which must finish; call Wait for that.
func (s *PluginLifecycleService) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	// Cancel under the lock so makeUncancellable cannot slip in between.
	if s.activeCancel != nil {
		s.activeCancel()
	}
	removing := s.activeUncancellable
	s.mu.Unlock()

	s.baseCancel()
	if !removing {
		s.wg.Wait()
	}
}

// Wait blocks until all background workers have exited, including a running remove.
func (s *PluginLifecycleService) Wait() {
	if s == nil {
		return
	}
	s.wg.Wait()
}

// InstallPlugin validates a remote HTTPS .plg URL, enforces protected-plugin
// and duplicate-install guardrails, and launches an asynchronous install.
func (s *PluginLifecycleService) InstallPlugin(ctx context.Context, rawURL string, forced bool) (dto.PluginOperation, error) {
	filename, err := lib.PluginInstallFilenameFromURL(rawURL)
	if err != nil {
		return dto.PluginOperation{}, fmt.Errorf("%w: %w", ErrInvalidPluginURL, err)
	}
	if lib.IsProtectedPluginName(filename) {
		return dto.PluginOperation{}, fmt.Errorf("%w: %q cannot be installed or overwritten through the Management Agent", ErrProtectedPlugin, filename)
	}
	if err := s.checkAvailableForMutation(); err != nil {
		return dto.PluginOperation{}, err
	}
	if err := lib.ValidatePluginInstallHostIPs(ctx, rawURL, s.lookupIP); err != nil {
		return dto.PluginOperation{}, fmt.Errorf("%w: %w", ErrInvalidPluginURL, err)
	}

	installed, found, err := s.resolver.LookupInstalled(ctx, filename)
	if err != nil {
		return dto.PluginOperation{}, fmt.Errorf("inspect installed plugins: %w", err)
	}
	if found {
		if isProtectedInstalledPlugin(installed) {
			return dto.PluginOperation{}, fmt.Errorf("%w: %q cannot be overwritten through the Management Agent", ErrProtectedPlugin, installed.Info.Name)
		}
		if !forced {
			return dto.PluginOperation{}, fmt.Errorf("%w: %q is already installed (pass forced=true to reinstall)", ErrPluginAlreadyInstalled, installed.Info.Name)
		}
	}

	stem := trimPluginExt(filename)
	initial := dto.PluginOperation{
		Action:   dto.PluginOperationActionInstall,
		Target:   stem,
		Filename: filename,
		URL:      rawURL,
		Forced:   forced,
	}

	return s.startOperation(initial, func(opCtx context.Context, handle *operationHandle) {
		handle.RecordAffectedLink(filename)
		if found && installed.Link != "" {
			handle.RecordAffectedLink(installed.Link)
		}

		dlCtx, dlCancel := context.WithTimeout(opCtx, s.commandTimeout)
		localPath, cleanup, err := s.downloadManifest(dlCtx, rawURL, filename)
		dlCancel()
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			switch {
			case errors.Is(opCtx.Err(), context.Canceled):
				handle.SetOutcome(dto.PluginOperationStatusCancelled, "operation cancelled")
			case errors.Is(err, context.DeadlineExceeded) || errors.Is(dlCtx.Err(), context.DeadlineExceeded):
				handle.SetOutcome(dto.PluginOperationStatusFailed, fmt.Sprintf("plugin manifest download timed out after %v", s.commandTimeout))
			default:
				handle.SetOutcome(dto.PluginOperationStatusFailed, err.Error())
			}
			return
		}

		manifest, err := plugininventory.ParseManifestFile(localPath)
		if err != nil {
			handle.SetOutcome(dto.PluginOperationStatusFailed, fmt.Sprintf("invalid plugin manifest %q: %v", filename, err))
			return
		}

		if protectedID, isProtected := protectedManifestIdentity(filename, manifest); isProtected {
			handle.SetOutcome(
				dto.PluginOperationStatusFailed,
				fmt.Sprintf("%s: %q cannot be installed or overwritten through the Management Agent", ErrProtectedPlugin.Error(), protectedID),
			)
			return
		}

		queries := []string{filename}
		if manifestName := strings.TrimSpace(manifest.Name); manifestName != "" && !strings.EqualFold(manifestName, filename) {
			queries = append(queries, manifestName)
		}
		for _, query := range queries {
			cur, curFound, lookupErr := s.resolver.LookupInstalled(opCtx, query)
			if lookupErr != nil {
				if errors.Is(opCtx.Err(), context.Canceled) {
					handle.SetOutcome(dto.PluginOperationStatusCancelled, "operation cancelled")
					return
				}
				handle.SetOutcome(dto.PluginOperationStatusFailed, fmt.Sprintf("inspect installed plugins: %v", lookupErr))
				return
			}
			if !curFound {
				continue
			}
			if isProtectedInstalledPlugin(cur) {
				handle.SetOutcome(
					dto.PluginOperationStatusFailed,
					fmt.Sprintf("%s: %q cannot be overwritten through the Management Agent", ErrProtectedPlugin.Error(), cur.Info.Name),
				)
				return
			}
			if !forced {
				handle.SetOutcome(
					dto.PluginOperationStatusFailed,
					fmt.Sprintf("%s: %q is already installed (pass forced=true to reinstall)", ErrPluginAlreadyInstalled.Error(), cur.Info.Name),
				)
				return
			}
			handle.RecordAffectedLink(cur.Link)
		}

		args := []string{"install", localPath}
		if forced {
			args = append(args, "forced")
		}
		err = handle.runPackageCommand(opCtx, localPath, filename, args...)
		switch {
		case err == nil:
			handle.SetOutcome(dto.PluginOperationStatusSucceeded, "")
		case errors.Is(opCtx.Err(), context.Canceled):
			handle.SetOutcome(dto.PluginOperationStatusCancelled, "operation cancelled")
		case errors.Is(err, context.DeadlineExceeded):
			handle.SetOutcome(dto.PluginOperationStatusFailed, fmt.Sprintf("plugin install timed out after %v", s.commandTimeout))
		default:
			handle.SetOutcome(dto.PluginOperationStatusFailed, err.Error())
		}
	})
}

func protectedManifestIdentity(filename string, manifest plugininventory.ManifestInfo) (string, bool) {
	if lib.IsProtectedPluginName(filename) {
		return filename, true
	}
	if name := strings.TrimSpace(manifest.Name); name != "" && lib.IsProtectedPluginName(name) {
		return name, true
	}
	if rawURL := strings.TrimSpace(manifest.URL); rawURL != "" {
		if parsed, err := url.Parse(rawURL); err == nil && parsed.Path != "" {
			if base := path.Base(parsed.Path); base != "" && base != "." && base != "/" && lib.IsProtectedPluginName(base) {
				return base, true
			}
		}
		if base := path.Base(rawURL); base != "" && base != "." && base != "/" && lib.IsProtectedPluginName(base) {
			return base, true
		}
	}
	return "", false
}

// ListOperations returns tracked in-memory operations sorted newest-first after
// evicting any completed operations past their TTL.
func (s *PluginLifecycleService) ListOperations() dto.PluginOperationList {
	s.mu.Lock()
	now := s.now()
	s.pruneExpiredLocked(now)
	ops := make([]dto.PluginOperation, 0, len(s.order))
	for i := len(s.order) - 1; i >= 0; i-- {
		if op, ok := s.ops[s.order[i]]; ok {
			ops = append(ops, op.Clone())
		}
	}
	s.mu.Unlock()

	return dto.PluginOperationList{
		Operations: ops,
		TotalCount: len(ops),
		Timestamp:  now,
	}
}

// GetOperation returns a snapshot of one tracked operation by ID.
func (s *PluginLifecycleService) GetOperation(id string) (dto.PluginOperation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.pruneExpiredLocked(s.now())
	op, ok := s.ops[id]
	if !ok {
		return dto.PluginOperation{}, ErrOperationNotFound
	}
	return op.Clone(), nil
}

// CancelOperation requests cancellation of a running plugin operation. A remove
// can only be cancelled while it is still queued.
func (s *PluginLifecycleService) CancelOperation(id string) (dto.PluginOperation, error) {
	s.mu.Lock()
	s.pruneExpiredLocked(s.now())
	op, ok := s.ops[id]
	if !ok {
		s.mu.Unlock()
		return dto.PluginOperation{}, ErrOperationNotFound
	}
	if op.Status != dto.PluginOperationStatusRunning {
		s.mu.Unlock()
		return dto.PluginOperation{}, ErrOperationNotRunning
	}
	if s.activeUncancellable {
		s.mu.Unlock()
		return dto.PluginOperation{}, ErrOperationNotCancellable
	}
	// Cancel under the lock so makeUncancellable cannot slip in between.
	if s.activeCancel != nil {
		s.activeCancel()
	}
	snapshot := op.Clone()
	s.mu.Unlock()
	return snapshot, nil
}

// makeUncancellable marks the active operation as past the point of no return.
// It reports false when the operation was already cancelled.
func (s *PluginLifecycleService) makeUncancellable(opCtx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if opCtx.Err() != nil {
		return false
	}
	s.activeUncancellable = true
	return true
}

// operationHandle gives an async operation worker thread-safe access to append
// bounded output lines, run per-plugin timed commands, record batch items, and
// set its final outcome.
type operationHandle struct {
	svc           *PluginLifecycleService
	id            string
	affectedMu    sync.Mutex
	affectedLinks []string
	outcomeStatus string
	outcomeErr    string
}

func (h *operationHandle) RecordAffectedLink(link string) {
	if link == "" {
		return
	}
	h.affectedMu.Lock()
	h.affectedLinks = append(h.affectedLinks, link)
	h.affectedMu.Unlock()
}

func (h *operationHandle) AppendLine(line string, truncated bool) {
	h.svc.appendOutputLine(h.id, line, truncated)
}

func (h *operationHandle) AddResult(item dto.PluginOperationItem) {
	h.svc.appendResultItem(h.id, item)
}

func (h *operationHandle) SetResults(items []dto.PluginOperationItem) {
	h.svc.setResultItems(h.id, items)
}

func (h *operationHandle) SetOutcome(status, errMsg string) {
	h.affectedMu.Lock()
	h.outcomeStatus = status
	h.outcomeErr = errMsg
	h.affectedMu.Unlock()
}

func (h *operationHandle) outcome() (string, string, []string) {
	h.affectedMu.Lock()
	defer h.affectedMu.Unlock()
	links := make([]string, len(h.affectedLinks))
	copy(links, h.affectedLinks)
	return h.outcomeStatus, h.outcomeErr, links
}

// RunCommand runs one native plugin CLI invocation bounded by CommandTimeout.
func (h *operationHandle) RunCommand(opCtx context.Context, args ...string) error {
	return h.runCommand(opCtx, h.svc.commandTimeout, h.AppendLine, args...)
}

func (h *operationHandle) runCommand(opCtx context.Context, timeout time.Duration, onLine func(string, bool), args ...string) error {
	cmdCtx, cancel := context.WithTimeout(opCtx, timeout)
	defer cancel()
	err := h.svc.runner(cmdCtx, onLine, h.svc.pluginBin, args...)
	if err != nil {
		if opCtx.Err() != nil {
			return fmt.Errorf("%w: %w", opCtx.Err(), err)
		}
		if cmdCtx.Err() != nil {
			return fmt.Errorf("%w: %w", cmdCtx.Err(), err)
		}
	}
	return err
}

func (s *PluginLifecycleService) startOperation(
	initial dto.PluginOperation,
	run func(opCtx context.Context, handle *operationHandle),
) (dto.PluginOperation, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return dto.PluginOperation{}, ErrServiceClosed
	}
	now := s.now()
	s.pruneExpiredLocked(now)
	if s.activeOpID != "" {
		activeID := s.activeOpID
		s.mu.Unlock()
		return dto.PluginOperation{}, &OperationInProgressError{ActiveOperationID: activeID}
	}

	id := newOperationID()
	op := initial.Clone()
	op.ID = id
	op.Status = dto.PluginOperationStatusRunning
	op.Output = []string{}
	op.StartedAt = now
	op.UpdatedAt = now
	op.CompletedAt = nil

	opCtx, opCancel := context.WithCancel(s.baseCtx)
	s.ops[id] = &op
	s.order = append(s.order, id)
	s.activeOpID = id
	s.activeCancel = opCancel
	snapshot := op.Clone()
	s.wg.Add(1)
	s.mu.Unlock()

	s.publishOperation(&snapshot)

	go s.runWorker(opCtx, opCancel, id, run)
	return snapshot, nil
}

func (s *PluginLifecycleService) runWorker(
	opCtx context.Context,
	opCancel context.CancelFunc,
	id string,
	run func(opCtx context.Context, handle *operationHandle),
) {
	handle := &operationHandle{svc: s, id: id}
	slotHeld := false

	defer func() {
		if r := recover(); r != nil {
			logger.LogPanicWithStack("PluginLifecycle worker", r)
			if slotHeld {
				<-s.slot
				slotHeld = false
			}
			s.finishOperation(id, dto.PluginOperationStatusFailed, fmt.Sprintf("internal error: %v", r))
		}
		if slotHeld {
			<-s.slot
		}
		opCancel()
		s.wg.Done()
	}()

	// Acquire the shared plugin-manager serialization slot so mutations and
	// update checks never overlap on /tmp/plugins or /var/log/plugins.
	select {
	case s.slot <- struct{}{}:
		slotHeld = true
	case <-opCtx.Done():
		s.finishOperation(id, dto.PluginOperationStatusCancelled, "operation cancelled")
		return
	}
	if opCtx.Err() != nil {
		<-s.slot
		slotHeld = false
		s.finishOperation(id, dto.PluginOperationStatusCancelled, "operation cancelled")
		return
	}

	run(opCtx, handle)

	status, errMsg, links := handle.outcome()
	if status == "" {
		if opCtx.Err() != nil {
			status = dto.PluginOperationStatusCancelled
			errMsg = "operation cancelled"
		} else {
			status = dto.PluginOperationStatusSucceeded
		}
	}

	for _, link := range links {
		ClearPluginCheckCooldown(link)
	}
	s.refreshInventory()

	// Release the serialization slot before marking the operation complete so
	// callers observing terminal status can immediately start a new operation.
	<-s.slot
	slotHeld = false

	s.finishOperation(id, status, errMsg)
}

func (s *PluginLifecycleService) appendOutputLine(id, line string, truncated bool) {
	if len(line) > s.maxLineBytes {
		line = line[:s.maxLineBytes]
		truncated = true
	}

	var toBroadcast *dto.PluginOperation

	s.mu.Lock()
	op, ok := s.ops[id]
	if ok && op.Status == dto.PluginOperationStatusRunning {
		atCap := len(op.Output) >= s.maxOutputLines
		if atCap && op.OutputTruncated {
			s.mu.Unlock()
			return
		}
		wasTruncated := op.OutputTruncated
		if last := len(op.Output) - 1; last >= 0 && isSameDownload(op.Output[last], line) {
			op.Output[last] = line
			atCap = false
		} else if !atCap {
			op.Output = append(op.Output, line)
		}
		if atCap || truncated {
			op.OutputTruncated = true
		}
		flippedTruncated := !wasTruncated && op.OutputTruncated
		now := s.now()
		op.UpdatedAt = now
		last, seen := s.lastProgressBroadcast[id]
		if !seen || flippedTruncated || now.Sub(last) >= s.progressBroadcastInterval {
			s.lastProgressBroadcast[id] = now
			s.stopProgressFlushLocked()
			snap := op.Clone()
			toBroadcast = &snap
		} else if s.progressFlush == nil {
			s.progressFlush = time.AfterFunc(s.progressBroadcastInterval, func() { s.flushProgress(id) })
		}
	}
	s.mu.Unlock()

	if toBroadcast != nil {
		s.publishOperation(toBroadcast)
	}
}

// isSameDownload reports whether two output lines are progress updates of the
// same file, e.g. "plugin: downloading: foo.txz ... 57%".
func isSameDownload(previous, line string) bool {
	const marker = " ..."
	end := strings.LastIndex(line, marker)
	return strings.HasPrefix(line, "plugin: downloading: ") && end >= 0 &&
		strings.HasPrefix(previous, line[:end+len(marker)])
}

// flushProgress broadcasts output held back by the throttle once the command
// goes quiet. It publishes under the lock so it cannot follow the terminal event.
func (s *PluginLifecycleService) flushProgress(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeOpID != id || s.progressFlush == nil {
		return
	}
	s.progressFlush = nil
	s.lastProgressBroadcast[id] = s.now()
	snap := s.ops[id].Clone()
	s.publishOperation(&snap)
}

func (s *PluginLifecycleService) stopProgressFlushLocked() {
	if s.progressFlush != nil {
		s.progressFlush.Stop()
		s.progressFlush = nil
	}
}

func (s *PluginLifecycleService) appendResultItem(id string, item dto.PluginOperationItem) {
	var toBroadcast *dto.PluginOperation

	s.mu.Lock()
	if op, ok := s.ops[id]; ok {
		now := s.now()
		op.Results = append(op.Results, item)
		op.UpdatedAt = now
		snap := op.Clone()
		toBroadcast = &snap
	}
	s.mu.Unlock()

	if toBroadcast != nil {
		s.publishOperation(toBroadcast)
	}
}

func (s *PluginLifecycleService) setResultItems(id string, items []dto.PluginOperationItem) {
	var toBroadcast *dto.PluginOperation

	s.mu.Lock()
	if op, ok := s.ops[id]; ok {
		now := s.now()
		if items != nil {
			cloned := make([]dto.PluginOperationItem, len(items))
			copy(cloned, items)
			op.Results = cloned
		} else {
			op.Results = nil
		}
		op.UpdatedAt = now
		snap := op.Clone()
		toBroadcast = &snap
	}
	s.mu.Unlock()

	if toBroadcast != nil {
		s.publishOperation(toBroadcast)
	}
}

func (s *PluginLifecycleService) finishOperation(id, status, errMsg string) {
	var toBroadcast *dto.PluginOperation

	s.mu.Lock()
	now := s.now()
	if op, ok := s.ops[id]; ok {
		op.Status = status
		op.Error = errMsg
		op.UpdatedAt = now
		completedAt := now
		op.CompletedAt = &completedAt
		snap := op.Clone()
		toBroadcast = &snap
	}
	if s.activeOpID == id {
		s.activeOpID = ""
		s.activeCancel = nil
		s.activeUncancellable = false
		s.stopProgressFlushLocked()
	}
	delete(s.lastProgressBroadcast, id)
	s.pruneExpiredLocked(now)
	s.enforceCompletedCapLocked()
	s.mu.Unlock()

	if toBroadcast != nil {
		s.publishOperation(toBroadcast)
	}
}

func (s *PluginLifecycleService) pruneExpiredLocked(now time.Time) {
	if len(s.order) == 0 {
		return
	}
	kept := s.order[:0]
	for _, id := range s.order {
		op, ok := s.ops[id]
		if !ok {
			continue
		}
		if op.CompletedAt != nil && now.Sub(*op.CompletedAt) >= s.completedTTL {
			delete(s.ops, id)
			delete(s.lastProgressBroadcast, id)
			continue
		}
		kept = append(kept, id)
	}
	s.order = kept
}

func (s *PluginLifecycleService) enforceCompletedCapLocked() {
	completedCount := 0
	for _, id := range s.order {
		if op, ok := s.ops[id]; ok && op.CompletedAt != nil {
			completedCount++
		}
	}
	if completedCount <= s.maxCompleted {
		return
	}
	excess := completedCount - s.maxCompleted
	kept := s.order[:0]
	for _, id := range s.order {
		op, ok := s.ops[id]
		if !ok {
			continue
		}
		if excess > 0 && op.CompletedAt != nil {
			delete(s.ops, id)
			delete(s.lastProgressBroadcast, id)
			excess--
			continue
		}
		kept = append(kept, id)
	}
	s.order = kept
}

func (s *PluginLifecycleService) publishOperation(op *dto.PluginOperation) {
	if s.hub == nil || op == nil {
		return
	}
	domain.Publish(s.hub, constants.TopicPluginOperationUpdate, op)
}

func (s *PluginLifecycleService) refreshInventory() {
	if s.hub == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.baseCtx, 15*time.Second)
	defer cancel()

	list, err := s.resolver.Resolve(ctx)
	if err != nil {
		logger.Warning("PluginLifecycle: failed to refresh plugin inventory: %v", err)
		return
	}
	updates := make([]dto.PluginInfo, 0, list.UpdatesAvailable)
	for _, plugin := range list.Plugins {
		if plugin.UpdateAvailable {
			updates = append(updates, plugin)
		}
	}
	snapshot := &dto.PluginList{
		Plugins:          updates,
		TotalCount:       len(updates),
		UpdatesAvailable: len(updates),
		Timestamp:        s.now(),
	}
	domain.Publish(s.hub, constants.TopicPluginUpdatesUpdate, snapshot)
}

func pluginLifecycleCancelInspect(pgid int) func() {
	owned := pluginCheckTempScanner.ownedFiles(pgid)
	return func() { pluginCheckTempScanner.remove(owned) }
}

func defaultLookupIP(ctx context.Context, host string) ([]net.IP, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return net.DefaultResolver.LookupIP(lookupCtx, "ip", host)
}

func newOperationID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("plgop_%d", time.Now().UnixNano())
	}
	return "plgop_" + hex.EncodeToString(raw[:])
}

func trimPluginExt(filename string) string {
	if len(filename) >= 4 && strings.EqualFold(filename[len(filename)-4:], ".plg") {
		return filename[:len(filename)-4]
	}
	return filename
}
