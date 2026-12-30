package controllers

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

const (
	// MaxNotificationBatchSize bounds the number of IDs accepted by batch
	// notification archive/unarchive endpoints and tools.
	MaxNotificationBatchSize = 200

	// DefaultWarningsAndAlertsLimit is the default limit for the warnings-and-alerts view.
	DefaultWarningsAndAlertsLimit = 50

	// MaxWarningsAndAlertsLimit is the maximum limit accepted by the warnings-and-alerts view.
	MaxWarningsAndAlertsLimit = 200
)

// ErrInvalidNotificationInput is returned when a notification request fails
// input validation (mapped to HTTP 400 Bad Request by REST handlers).
var ErrInvalidNotificationInput = errors.New("invalid notification input")

// notificationInputError wraps a validation error so errors.Is(err, ErrInvalidNotificationInput)
// matches while preserving the underlying error message verbatim.
type notificationInputError struct {
	err error
}

func (e notificationInputError) Error() string   { return e.err.Error() }
func (e notificationInputError) Unwrap() []error { return []error{ErrInvalidNotificationInput, e.err} }

func invalidNotificationInput(err error) error {
	return notificationInputError{err: err}
}

// Package-level variables for notification directories, clock, and snapshot
// collection (overridable in tests).
var (
	notificationsDir            = "/boot/config/plugins/dynamix/notifications/unread"
	notificationsArchiveDir     = "/boot/config/plugins/dynamix/notifications/archive"
	notificationNow             = time.Now
	collectNotificationSnapshot = collectors.CollectNotificationList

	// notificationWriteMu serializes all notification directory mutations and
	// if_unique check-and-create operations in-process.
	notificationWriteMu sync.Mutex
)

func init() {
	// Resolve the actual notification paths from dynamix.cfg at startup so that
	// controller operations (create/archive/delete) target the same directories
	// the notification collector watches.
	notificationsDir, notificationsArchiveDir = collectors.ResolveNotificationDirs(constants.DynamixCfg)
}

// SetNotificationDirsForTest overrides the unread and archive directories used
// by notification controllers and returns a restore function. Intended for
// deterministic temp-directory tests in other packages (e.g., api and mcp).
func SetNotificationDirsForTest(unread, archive string) func() {
	notificationWriteMu.Lock()
	oldUnread, oldArchive := notificationsDir, notificationsArchiveDir
	notificationsDir, notificationsArchiveDir = unread, archive
	notificationWriteMu.Unlock()

	return func() {
		notificationWriteMu.Lock()
		notificationsDir, notificationsArchiveDir = oldUnread, oldArchive
		notificationWriteMu.Unlock()
	}
}

// SetNotificationClockForTest overrides the clock used when creating
// notification filenames and timestamps and returns a restore function.
// Intended for deterministic contract and unit tests.
func SetNotificationClockForTest(nowFn func() time.Time) func() {
	notificationWriteMu.Lock()
	oldNow := notificationNow
	if nowFn != nil {
		notificationNow = nowFn
	} else {
		notificationNow = time.Now
	}
	notificationWriteMu.Unlock()

	return func() {
		notificationWriteMu.Lock()
		notificationNow = oldNow
		notificationWriteMu.Unlock()
	}
}

// CollectNotificationList reads the live unread and archive notification
// directories from disk and returns a fresh NotificationList snapshot.
func CollectNotificationList() *dto.NotificationList {
	notificationWriteMu.Lock()
	defer notificationWriteMu.Unlock()
	return collectNotificationListLocked()
}

func collectNotificationListLocked() *dto.NotificationList {
	return collectNotificationSnapshot(notificationsDir, notificationsArchiveDir)
}

type notificationFingerprint struct {
	importance  string
	title       string
	subject     string
	description string
	link        string
}

var notificationLineBreakReplacer = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func sanitizeNotificationField(s string) (string, error) {
	if strings.ContainsRune(s, 0) {
		return "", errors.New("notification fields must not contain null bytes")
	}
	return notificationLineBreakReplacer.Replace(s), nil
}

func makeNotificationFingerprint(importance, title, subject, description, link string) notificationFingerprint {
	return notificationFingerprint{
		importance:  lib.NormalizeNotificationImportance(importance),
		title:       strings.TrimSpace(notificationLineBreakReplacer.Replace(title)),
		subject:     strings.TrimSpace(notificationLineBreakReplacer.Replace(subject)),
		description: strings.TrimSpace(notificationLineBreakReplacer.Replace(description)),
		link:        strings.TrimSpace(notificationLineBreakReplacer.Replace(link)),
	}
}

// ensureRegularNotificationFile verifies via Lstat that path exists and is a
// regular file, rejecting symlinks, directories, FIFOs, and other special files.
func ensureRegularNotificationFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return invalidNotificationInput(errors.New("notification target is not a regular file"))
	}
	return nil
}

func isRegularNotificationFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// CreateNotification creates a new notification file in the same format as the
// stock webGui notify script so both stock consumers (the legacy PHP parser and
// unraid-api) can read it: an unquoted unix-epoch timestamp as the first line
// (the stock parser treats the first line as the timestamp), stock field order
// and value escaping, a safe_filename() style name, and an archive copy written
// first. Files are written atomically so a failed write (e.g. ENOSPC) never
// leaves a partial .notify file behind. See issue #134.
func CreateNotification(title, subject, description, importance, link string) error {
	_, err := createNotification(title, subject, description, importance, link, false, false)
	return err
}

// CreateNotificationWithOptions creates a notification and, when ifUnique is
// true, suppresses creation if an equivalent unread notification (matching the
// normalized 5-field fingerprint) already exists on disk. The check-and-create
// runs under an in-process mutex so concurrent callers never race.
func CreateNotificationWithOptions(title, subject, description, importance, link string, ifUnique bool) (*dto.NotificationCreateResponse, error) {
	return createNotification(title, subject, description, importance, link, ifUnique, true)
}

func createNotification(title, subject, description, importance, link string, ifUnique, includeSnapshot bool) (*dto.NotificationCreateResponse, error) {
	if err := lib.ValidateNotificationImportance(importance); err != nil {
		return nil, invalidNotificationInput(err)
	}

	var err error
	if title, err = sanitizeNotificationField(title); err != nil {
		return nil, invalidNotificationInput(err)
	}
	if subject, err = sanitizeNotificationField(subject); err != nil {
		return nil, invalidNotificationInput(err)
	}
	if description, err = sanitizeNotificationField(description); err != nil {
		return nil, invalidNotificationInput(err)
	}
	if link, err = sanitizeNotificationField(link); err != nil {
		return nil, invalidNotificationInput(err)
	}

	event := safeFilename(title)
	if len(event) > 50 {
		event = event[:50]
	}

	// Validate sanitized title to prevent path traversal
	if err := validateFilename(event); err != nil {
		return nil, invalidNotificationInput(fmt.Errorf("invalid title: %w", err))
	}

	notificationWriteMu.Lock()
	defer notificationWriteMu.Unlock()

	timestamp := notificationNow()
	fields := fmt.Sprintf("timestamp=%d\nevent=%s\nsubject=%s\ndescription=%s\nimportance=%s\n",
		timestamp.Unix(), iniQuote(title), iniQuote(subject), iniQuote(description), iniQuote(importance))
	unread := fields + fmt.Sprintf("link=%s\n", iniQuote(link))
	if len(unread) > collectors.MaxNotificationFileSize {
		return nil, invalidNotificationInput(fmt.Errorf("notification content exceeds maximum size of %d bytes", collectors.MaxNotificationFileSize))
	}

	if ifUnique {
		target := makeNotificationFingerprint(importance, title, subject, description, link)
		existing := collectors.CollectNotificationsFromDir(notificationsDir, "unread")
		for _, n := range existing {
			if makeNotificationFingerprint(n.Importance, n.Title, n.Subject, n.Description, n.Link) == target {
				return &dto.NotificationCreateResponse{
					Created:      false,
					Deduplicated: true,
					ExistingID:   n.ID,
					Message:      "Duplicate unread notification already exists",
				}, nil
			}
		}
	}

	filename := uniqueNotificationFilenameLocked(event, timestamp.Unix())
	path := filepath.Join(notificationsDir, filename)

	// Verify the final path is within the notifications directory
	cleanPath := filepath.Clean(path)
	if filepath.Dir(cleanPath) != filepath.Clean(notificationsDir) {
		return nil, invalidNotificationInput(errors.New("invalid notification path: path escapes notifications directory"))
	}

	// The stock script always writes the archive copy (without link) first and
	// ignores its failure; only the unread copy decides the call's outcome.
	// #nosec G301 - Unraid standard permissions (0755 for directories)
	if err := os.MkdirAll(notificationsArchiveDir, 0755); err != nil {
		logger.Warning("Failed to create archive directory for notification %q: %v", filename, err)
	} else if err := writeFileAtomic(notificationsArchiveDir, filename, []byte(fields)); err != nil {
		logger.Warning("Failed to write archive copy of notification %q: %v", filename, err)
	}

	if err := writeFileAtomic(notificationsDir, filename, []byte(unread)); err != nil {
		logger.Error("Failed to create notification: %v", err)
		return nil, fmt.Errorf("failed to create notification: %w", err)
	}

	logger.Info("Created notification: %q", filename)
	var snapshot *dto.NotificationList
	if includeSnapshot {
		snapshot = collectNotificationListLocked()
	}
	return &dto.NotificationCreateResponse{
		Created:  true,
		ID:       filename,
		Message:  "Notification created successfully",
		Snapshot: snapshot,
	}, nil
}

// uniqueNotificationFilenameLocked selects the stock <event>_<unix>.notify name
// when unused and appends a numeric disambiguator only when another notification
// already occupies that filename in unread or archive during the same second.
func uniqueNotificationFilenameLocked(event string, epoch int64) string {
	base := fmt.Sprintf("%s_%d.notify", event, epoch)
	if !notificationFileExists(base) {
		return base
	}
	for seq := 1; ; seq++ {
		candidate := fmt.Sprintf("%s_%d_%d.notify", event, epoch, seq)
		if !notificationFileExists(candidate) {
			return candidate
		}
	}
}

func notificationFileExists(name string) bool {
	if _, err := os.Lstat(filepath.Join(notificationsDir, name)); err == nil {
		return true
	}
	if _, err := os.Lstat(filepath.Join(notificationsArchiveDir, name)); err == nil {
		return true
	}
	return false
}

// ArchiveNotification moves a notification to the archive directory
func ArchiveNotification(id string) error {
	_, err := archiveNotification(id, false)
	return err
}

// ArchiveNotificationWithSnapshot moves a notification to the archive directory
// and returns the post-mutation NotificationList snapshot captured under the
// notification write lock.
func ArchiveNotificationWithSnapshot(id string) (*dto.NotificationList, error) {
	return archiveNotification(id, true)
}

func archiveNotification(id string, includeSnapshot bool) (*dto.NotificationList, error) {
	notificationWriteMu.Lock()
	defer notificationWriteMu.Unlock()

	// Validate notification ID to prevent path traversal
	if err := validateNotificationID(id); err != nil {
		return nil, invalidNotificationInput(err)
	}

	src := filepath.Join(notificationsDir, id)
	dst := filepath.Join(notificationsArchiveDir, id)

	// Verify source exists and is a regular file (reject symlinks/directories).
	if err := ensureRegularNotificationFile(src); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("notification not found: %s", id)
		}
		return nil, err
	}

	// Ensure archive directory exists
	// #nosec G301 - Unraid standard permissions (0755 for directories)
	if err := os.MkdirAll(notificationsArchiveDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create archive directory: %w", err)
	}

	if err := archiveOrRemove(src, dst); err != nil {
		logger.Error("Failed to archive notification %q: %v", id, err)
		return nil, fmt.Errorf("failed to archive notification: %w", err)
	}

	logger.Info("Archived notification: %q", id)
	if !includeSnapshot {
		return nil, nil
	}
	return collectNotificationListLocked(), nil
}

// UnarchiveNotification moves a notification from archive back to active
func UnarchiveNotification(id string) error {
	_, err := unarchiveNotification(id, false)
	return err
}

// UnarchiveNotificationWithSnapshot moves a notification from archive back to
// active and returns the post-mutation NotificationList snapshot captured under
// the notification write lock.
func UnarchiveNotificationWithSnapshot(id string) (*dto.NotificationList, error) {
	return unarchiveNotification(id, true)
}

func unarchiveNotification(id string, includeSnapshot bool) (*dto.NotificationList, error) {
	notificationWriteMu.Lock()
	defer notificationWriteMu.Unlock()

	// Validate notification ID to prevent path traversal
	if err := validateNotificationID(id); err != nil {
		return nil, invalidNotificationInput(err)
	}

	src := filepath.Join(notificationsArchiveDir, id)
	dst := filepath.Join(notificationsDir, id)

	// Verify source exists and is a regular file (reject symlinks/directories).
	if err := ensureRegularNotificationFile(src); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("archived notification not found: %s", id)
		}
		return nil, err
	}

	// #nosec G301 - Unraid standard permissions (0755 for directories)
	if err := os.MkdirAll(notificationsDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create notifications directory: %w", err)
	}

	if dstInfo, err := os.Lstat(dst); err == nil {
		if !dstInfo.Mode().IsRegular() {
			return nil, invalidNotificationInput(errors.New("unread notification target is not a regular file"))
		}
		return nil, fmt.Errorf("%w: unread notification already exists: %s", ErrConflict, id)
	} else if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to inspect unread notification target: %w", err)
	}

	if err := os.Rename(src, dst); err != nil {
		logger.Error("Failed to unarchive notification %q: %v", id, err)
		return nil, fmt.Errorf("failed to unarchive notification: %w", err)
	}

	logger.Info("Unarchived notification: %q", id)
	if !includeSnapshot {
		return nil, nil
	}
	return collectNotificationListLocked(), nil
}

// DeleteNotification deletes a notification file
func DeleteNotification(id string, isArchived bool) error {
	_, err := deleteNotification(id, isArchived, false)
	return err
}

// DeleteNotificationWithSnapshot deletes a notification file and returns the
// post-mutation NotificationList snapshot captured under the notification write
// lock.
func DeleteNotificationWithSnapshot(id string, isArchived bool) (*dto.NotificationList, error) {
	return deleteNotification(id, isArchived, true)
}

func deleteNotification(id string, isArchived, includeSnapshot bool) (*dto.NotificationList, error) {
	notificationWriteMu.Lock()
	defer notificationWriteMu.Unlock()

	// Validate notification ID to prevent path traversal
	if err := validateNotificationID(id); err != nil {
		return nil, invalidNotificationInput(err)
	}

	dir := notificationsDir
	if isArchived {
		dir = notificationsArchiveDir
	}
	path := filepath.Join(dir, id)

	// Verify target exists and is a regular file (reject symlinks/directories).
	if err := ensureRegularNotificationFile(path); err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("notification not found: %s", id)
		}
		return nil, err
	}

	if err := os.Remove(path); err != nil {
		logger.Error("Failed to delete notification %q: %v", id, err)
		return nil, fmt.Errorf("failed to delete notification: %w", err)
	}

	logger.Info("Deleted notification: %q", id)
	if !includeSnapshot {
		return nil, nil
	}
	return collectNotificationListLocked(), nil
}

// bulkNotificationMessage returns success unless notifications were skipped.
func bulkNotificationMessage(success string, affected, skipped int) string {
	if skipped == 0 {
		return success
	}
	return fmt.Sprintf("Processed %d notification(s), skipped %d", affected, skipped)
}

// ArchiveAllNotifications archives all unread notifications
func ArchiveAllNotifications() error {
	_, err := archiveAllNotificationsFiltered("", false)
	return err
}

// ArchiveAllNotificationsFiltered archives all unread notifications matching
// importance (when non-empty, normalizing "normal" <-> "info"), or all unread
// notifications when importance is empty.
func ArchiveAllNotificationsFiltered(importance string) (*dto.NotificationBulkResponse, error) {
	return archiveAllNotificationsFiltered(importance, true)
}

func archiveAllNotificationsFiltered(importance string, includeSnapshot bool) (*dto.NotificationBulkResponse, error) {
	wantImportance := ""
	if importance != "" {
		if err := lib.ValidateNotificationImportance(importance); err != nil {
			return nil, invalidNotificationInput(err)
		}
		wantImportance = lib.NormalizeNotificationImportance(importance)
	}

	notificationWriteMu.Lock()
	defer notificationWriteMu.Unlock()

	files, err := os.ReadDir(notificationsDir)
	if err != nil {
		if os.IsNotExist(err) {
			if !includeSnapshot {
				return nil, nil
			}
			snapshot := collectNotificationListLocked()
			return &dto.NotificationBulkResponse{
				Message:       "All notifications archived successfully",
				AffectedCount: 0,
				SkippedCount:  0,
				Overview:      snapshot.Overview,
				Timestamp:     snapshot.Timestamp,
				Snapshot:      snapshot,
			}, nil
		}
		return nil, fmt.Errorf("failed to read notifications directory: %w", err)
	}

	// Ensure archive directory exists
	// #nosec G301 - Unraid standard permissions (0755 for directories)
	if err := os.MkdirAll(notificationsArchiveDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create archive directory: %w", err)
	}

	affected := 0
	skipped := 0
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".notify") {
			continue
		}

		src := filepath.Join(notificationsDir, file.Name())
		if !isRegularNotificationFile(src) {
			continue
		}
		if wantImportance != "" {
			parsed := collectors.ParseNotificationFile(src, "unread")
			if parsed == nil || lib.NormalizeNotificationImportance(parsed.Importance) != wantImportance {
				continue
			}
		}

		dst := filepath.Join(notificationsArchiveDir, file.Name())
		if err := archiveOrRemove(src, dst); err != nil {
			logger.Warning("Failed to archive %q: %v", file.Name(), err)
			skipped++
			continue
		}
		affected++
	}

	logger.Info("Archived %d notifications (skipped %d)", affected, skipped)
	if !includeSnapshot {
		return nil, nil
	}
	snapshot := collectNotificationListLocked()
	return &dto.NotificationBulkResponse{
		Message:       bulkNotificationMessage("All notifications archived successfully", affected, skipped),
		AffectedCount: affected,
		SkippedCount:  skipped,
		Overview:      snapshot.Overview,
		Timestamp:     snapshot.Timestamp,
		Snapshot:      snapshot,
	}, nil
}

// UnarchiveAllNotificationsFiltered unarchives all archived notifications
// matching importance (when non-empty, normalizing "normal" <-> "info"), or all
// archived notifications when importance is empty. Archive files whose ID still
// exists in the unread directory (creation-time copies) are skipped so live
// unread files and their link metadata are never overwritten.
func UnarchiveAllNotificationsFiltered(importance string) (*dto.NotificationBulkResponse, error) {
	wantImportance := ""
	if importance != "" {
		if err := lib.ValidateNotificationImportance(importance); err != nil {
			return nil, invalidNotificationInput(err)
		}
		wantImportance = lib.NormalizeNotificationImportance(importance)
	}

	notificationWriteMu.Lock()
	defer notificationWriteMu.Unlock()

	files, err := os.ReadDir(notificationsArchiveDir)
	if err != nil {
		if os.IsNotExist(err) {
			snapshot := collectNotificationListLocked()
			return &dto.NotificationBulkResponse{
				Message:       "All notifications unarchived successfully",
				AffectedCount: 0,
				SkippedCount:  0,
				Overview:      snapshot.Overview,
				Timestamp:     snapshot.Timestamp,
				Snapshot:      snapshot,
			}, nil
		}
		return nil, fmt.Errorf("failed to read archive directory: %w", err)
	}

	// Ensure unread directory exists
	// #nosec G301 - Unraid standard permissions (0755 for directories)
	if err := os.MkdirAll(notificationsDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create notifications directory: %w", err)
	}

	affected := 0
	skipped := 0
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".notify") {
			continue
		}

		src := filepath.Join(notificationsArchiveDir, file.Name())
		if !isRegularNotificationFile(src) {
			continue
		}
		if wantImportance != "" {
			parsed := collectors.ParseNotificationFile(src, "archive")
			if parsed == nil || lib.NormalizeNotificationImportance(parsed.Importance) != wantImportance {
				continue
			}
		}

		dst := filepath.Join(notificationsDir, file.Name())
		if _, err := os.Lstat(dst); err == nil {
			// Skip creation-time archive copy whose ID is still present in unread/.
			skipped++
			continue
		} else if !os.IsNotExist(err) {
			logger.Warning("Failed to inspect unread notification %q: %v", file.Name(), err)
			skipped++
			continue
		}

		if err := os.Rename(src, dst); err != nil {
			logger.Warning("Failed to unarchive %q: %v", file.Name(), err)
			skipped++
			continue
		}
		affected++
	}

	logger.Info("Unarchived %d notifications (skipped %d)", affected, skipped)
	snapshot := collectNotificationListLocked()
	return &dto.NotificationBulkResponse{
		Message:       bulkNotificationMessage("All notifications unarchived successfully", affected, skipped),
		AffectedCount: affected,
		SkippedCount:  skipped,
		Overview:      snapshot.Overview,
		Timestamp:     snapshot.Timestamp,
		Snapshot:      snapshot,
	}, nil
}

// PurgeArchivedNotifications removes all .notify files from the archive
// directory while preserving the directory itself, subdirectories, and any
// non-.notify files.
func PurgeArchivedNotifications() (*dto.NotificationBulkResponse, error) {
	notificationWriteMu.Lock()
	defer notificationWriteMu.Unlock()

	files, err := os.ReadDir(notificationsArchiveDir)
	if err != nil {
		if os.IsNotExist(err) {
			snapshot := collectNotificationListLocked()
			return &dto.NotificationBulkResponse{
				Message:       "Archived notifications purged successfully",
				AffectedCount: 0,
				SkippedCount:  0,
				Overview:      snapshot.Overview,
				Timestamp:     snapshot.Timestamp,
				Snapshot:      snapshot,
			}, nil
		}
		return nil, fmt.Errorf("failed to read archive directory: %w", err)
	}

	affected := 0
	skipped := 0
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".notify") {
			continue
		}

		target := filepath.Join(notificationsArchiveDir, file.Name())
		if !isRegularNotificationFile(target) {
			continue
		}
		if err := os.Remove(target); err != nil {
			logger.Warning("Failed to remove archived notification %q: %v", file.Name(), err)
			skipped++
			continue
		}
		affected++
	}

	logger.Info("Purged %d archived notifications (skipped %d)", affected, skipped)
	snapshot := collectNotificationListLocked()
	return &dto.NotificationBulkResponse{
		Message:       bulkNotificationMessage("Archived notifications purged successfully", affected, skipped),
		AffectedCount: affected,
		SkippedCount:  skipped,
		Overview:      snapshot.Overview,
		Timestamp:     snapshot.Timestamp,
		Snapshot:      snapshot,
	}, nil
}

// prepareBatchNotificationIDsLocked validates every ID upfront before any
// mutation occurs and returns deduplicated IDs preserving first-seen order.
func prepareBatchNotificationIDsLocked(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, invalidNotificationInput(errors.New("ids must contain at least 1 notification ID"))
	}
	if len(ids) > MaxNotificationBatchSize {
		return nil, invalidNotificationInput(fmt.Errorf("ids cannot exceed %d items (got %d)", MaxNotificationBatchSize, len(ids)))
	}

	seen := make(map[string]struct{}, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if err := validateNotificationID(id); err != nil {
			return nil, invalidNotificationInput(err)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return unique, nil
}

// ArchiveNotificationsBatch validates all IDs upfront (aborting with zero
// mutations if any ID is invalid), deduplicates preserving order, and archives
// each unread notification continue-on-error.
func ArchiveNotificationsBatch(ids []string) (*dto.NotificationBatchResponse, error) {
	notificationWriteMu.Lock()
	defer notificationWriteMu.Unlock()

	uniqueIDs, err := prepareBatchNotificationIDsLocked(ids)
	if err != nil {
		return nil, err
	}

	// Ensure archive directory exists
	// #nosec G301 - Unraid standard permissions (0755 for directories)
	if err := os.MkdirAll(notificationsArchiveDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create archive directory: %w", err)
	}

	results := make([]dto.NotificationBatchItemResult, 0, len(uniqueIDs))
	succeeded, failed, skipped := 0, 0, 0
	for _, id := range uniqueIDs {
		src := filepath.Join(notificationsDir, id)
		dst := filepath.Join(notificationsArchiveDir, id)

		info, err := os.Lstat(src)
		if err != nil {
			failed++
			msg := "notification not found"
			if !os.IsNotExist(err) {
				msg = "failed to access notification"
			}
			results = append(results, dto.NotificationBatchItemResult{
				ID:      id,
				Status:  "failed",
				Message: msg,
			})
			continue
		}
		if !info.Mode().IsRegular() {
			failed++
			results = append(results, dto.NotificationBatchItemResult{
				ID:      id,
				Status:  "failed",
				Message: "notification target is not a regular file",
			})
			continue
		}

		if err := archiveOrRemove(src, dst); err != nil {
			logger.Warning("Failed to archive notification %q in batch: %v", id, err)
			failed++
			results = append(results, dto.NotificationBatchItemResult{
				ID:      id,
				Status:  "failed",
				Message: "failed to archive notification",
			})
			continue
		}

		succeeded++
		results = append(results, dto.NotificationBatchItemResult{
			ID:     id,
			Status: "succeeded",
		})
	}

	logger.Info("Batch archived notifications: succeeded=%d failed=%d skipped=%d", succeeded, failed, skipped)
	snapshot := collectNotificationListLocked()
	return &dto.NotificationBatchResponse{
		Succeeded: succeeded,
		Failed:    failed,
		Skipped:   skipped,
		Results:   results,
		Overview:  snapshot.Overview,
		Timestamp: snapshot.Timestamp,
		Snapshot:  snapshot,
	}, nil
}

// UnarchiveNotificationsBatch validates all IDs upfront (aborting with zero
// mutations if any ID is invalid), deduplicates preserving order, and unarchives
// each archived notification continue-on-error. IDs already present in the unread
// directory (creation-time copies) are skipped without overwriting live unread files.
func UnarchiveNotificationsBatch(ids []string) (*dto.NotificationBatchResponse, error) {
	notificationWriteMu.Lock()
	defer notificationWriteMu.Unlock()

	uniqueIDs, err := prepareBatchNotificationIDsLocked(ids)
	if err != nil {
		return nil, err
	}

	// Ensure unread directory exists
	// #nosec G301 - Unraid standard permissions (0755 for directories)
	if err := os.MkdirAll(notificationsDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create notifications directory: %w", err)
	}

	results := make([]dto.NotificationBatchItemResult, 0, len(uniqueIDs))
	succeeded, failed, skipped := 0, 0, 0
	for _, id := range uniqueIDs {
		src := filepath.Join(notificationsArchiveDir, id)
		dst := filepath.Join(notificationsDir, id)

		if _, err := os.Lstat(dst); err == nil {
			skipped++
			results = append(results, dto.NotificationBatchItemResult{
				ID:      id,
				Status:  "skipped",
				Message: "notification already exists in unread",
			})
			continue
		} else if !os.IsNotExist(err) {
			failed++
			results = append(results, dto.NotificationBatchItemResult{
				ID:      id,
				Status:  "failed",
				Message: "failed to inspect unread notification",
			})
			continue
		}

		info, err := os.Lstat(src)
		if err != nil {
			failed++
			msg := "archived notification not found"
			if !os.IsNotExist(err) {
				msg = "failed to access archived notification"
			}
			results = append(results, dto.NotificationBatchItemResult{
				ID:      id,
				Status:  "failed",
				Message: msg,
			})
			continue
		}
		if !info.Mode().IsRegular() {
			failed++
			results = append(results, dto.NotificationBatchItemResult{
				ID:      id,
				Status:  "failed",
				Message: "archived notification target is not a regular file",
			})
			continue
		}

		if err := os.Rename(src, dst); err != nil {
			logger.Warning("Failed to unarchive notification %q in batch: %v", id, err)
			failed++
			results = append(results, dto.NotificationBatchItemResult{
				ID:      id,
				Status:  "failed",
				Message: "failed to unarchive notification",
			})
			continue
		}

		succeeded++
		results = append(results, dto.NotificationBatchItemResult{
			ID:     id,
			Status: "succeeded",
		})
	}

	logger.Info("Batch unarchived notifications: succeeded=%d failed=%d skipped=%d", succeeded, failed, skipped)
	snapshot := collectNotificationListLocked()
	return &dto.NotificationBatchResponse{
		Succeeded: succeeded,
		Failed:    failed,
		Skipped:   skipped,
		Results:   results,
		Overview:  snapshot.Overview,
		Timestamp: snapshot.Timestamp,
		Snapshot:  snapshot,
	}, nil
}

// FilterWarningsAndAlerts filters notifications to unread warning and alert
// items, sorts them newest-first, deduplicates by the canonical 5-field
// fingerprint keeping the newest entry per fingerprint, and truncates to limit.
// The input slice is never mutated.
func FilterWarningsAndAlerts(notifications []dto.Notification, limit int) ([]dto.Notification, int) {
	if limit <= 0 {
		limit = DefaultWarningsAndAlertsLimit
	}

	candidates := make([]dto.Notification, 0, len(notifications))
	for _, n := range notifications {
		if n.Type != "unread" {
			continue
		}
		imp := lib.NormalizeNotificationImportance(n.Importance)
		if imp != "warning" && imp != "alert" {
			continue
		}
		candidates = append(candidates, n)
	}

	slices.SortStableFunc(candidates, func(a, b dto.Notification) int {
		return b.Timestamp.Compare(a.Timestamp)
	})

	seen := make(map[notificationFingerprint]struct{}, len(candidates))
	deduped := []dto.Notification{}
	for _, n := range candidates {
		fp := makeNotificationFingerprint(n.Importance, n.Title, n.Subject, n.Description, n.Link)
		if _, dup := seen[fp]; dup {
			continue
		}
		seen[fp] = struct{}{}
		deduped = append(deduped, n)
	}

	totalUnique := len(deduped)
	if len(deduped) > limit {
		deduped = deduped[:limit]
	}
	return deduped, totalUnique
}

var (
	// notifySpecialChars removes the special characters the stock notify
	// script's safe_filename() strips from notification file names.
	notifySpecialChars = strings.NewReplacer(
		"?", "", "[", "", "]", "", "/", "", "\\", "", "=", "", "<", "", ">", "",
		":", "", ";", "", ",", "", "'", "", "\"", "", "&", "", "$", "", "#", "",
		"*", "", "(", "", ")", "", "|", "", "~", "", "`", "", "!", "", "{", "", "}", "",
	)
	// notifyDisallowedChars matches everything else the stock safe_filename()
	// removes: characters outside 0-9, a-z and the ASCII range 0x20-0x5F
	// (written " -_" in the stock script; it already contains A-Z, which is
	// why stock's /i flag is redundant). Deliberately no (?i): Go would apply
	// Unicode case folding to the class, keeping U+212A/U+017F, which the
	// stock byte-oriented pattern strips like any other non-ASCII input.
	notifyDisallowedChars = regexp.MustCompile(`[^0-9a-z -_]`)
	// notifyDashSpace converts hyphens and spaces to underscores like the
	// stock safe_filename().
	notifyDashSpace = strings.NewReplacer("-", "_", " ", "_")
	// iniEscaper escapes backslashes and double quotes the same way the stock
	// notify script's ini_encode_value() does (PHP strtr, single pass).
	iniEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)
)

// safeFilename replicates the stock webGui notify script's safe_filename()
// so agent notifications get the same file names the stock script produces.
func safeFilename(s string) string {
	s = strings.TrimSpace(notifySpecialChars.Replace(s))
	s = notifyDisallowedChars.ReplaceAllString(s, "")
	s = notifyDashSpace.Replace(s)
	return strings.TrimSpace(s)
}

// iniQuote wraps a string value in double quotes with stock-compatible escaping.
func iniQuote(v string) string {
	return `"` + iniEscaper.Replace(v) + `"`
}

// writeFileAtomic writes content to dir/name via a temporary file and rename,
// so a failed write (e.g. ENOSPC) never leaves a partial or empty .notify
// file for the Unraid UI to flag as invalid. The temporary name does not end
// in .notify, keeping it invisible to notification consumers.
func writeFileAtomic(dir, name string, content []byte) error {
	tmp, err := os.CreateTemp(dir, ".notify-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	n, err := tmp.Write(content)
	if err == nil && n < len(content) {
		// Belt-and-braces like os.WriteFile: surface a short write as an error.
		err = io.ErrShortWrite
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		// #nosec G302 - Notification files need to be readable by Unraid web UI (0644)
		err = os.Chmod(tmpName, 0644)
	}
	if err == nil {
		err = os.Rename(tmpName, filepath.Join(dir, name))
	}
	if err != nil {
		if rmErr := os.Remove(tmpName); rmErr != nil {
			logger.Warning("Failed to clean up temp notification file %s: %v", tmpName, rmErr)
		}
		return err
	}
	return nil
}

// archiveOrRemove moves the unread file src into the archive as dst. Since the
// issue #134 fix an archive copy (without link) is written at creation, so
// archiving normally only needs to remove the unread file, like the stock
// notify script's 'archive' verb; renaming over the copy would clobber it.
// Files with no creation copy (legacy format) fall back to the rename. When
// the check itself fails, the error is returned without touching either file:
// renaming could clobber an existing copy and removing could delete the only
// copy, and neither risk is worth taking blind.
func archiveOrRemove(src, dst string) error {
	if _, err := os.Stat(dst); err == nil {
		linfo, lerr := os.Lstat(dst)
		if lerr != nil {
			return lerr
		}
		if !linfo.Mode().IsRegular() {
			return invalidNotificationInput(errors.New("archive destination is not a regular file"))
		}
		return os.Remove(src)
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, lerr := os.Lstat(dst); lerr == nil {
		return invalidNotificationInput(errors.New("archive destination is not a regular file"))
	} else if !os.IsNotExist(lerr) {
		return lerr
	}
	return os.Rename(src, dst)
}

// validateFilename validates a filename to prevent path traversal attacks
// This is used after safeFilename to ensure the sanitized result is safe
func validateFilename(filename string) error {
	if filename == "" {
		return fmt.Errorf("filename cannot be empty")
	}

	// Check for parent directory references
	if strings.Contains(filename, "..") {
		return fmt.Errorf("parent directory references not allowed")
	}

	// Check for absolute paths
	if strings.HasPrefix(filename, "/") || strings.HasPrefix(filename, "\\") {
		return fmt.Errorf("absolute paths not allowed")
	}

	// Check for path separators
	if strings.Contains(filename, "/") || strings.Contains(filename, "\\") {
		return fmt.Errorf("path separators not allowed")
	}

	return nil
}

// validateNotificationID validates a notification ID to prevent path traversal attacks
// Notification IDs should be filenames only (no path separators or parent directory references)
func validateNotificationID(id string) error {
	if id == "" {
		return fmt.Errorf("notification ID cannot be empty")
	}

	// Reject null bytes (CWE-158)
	if strings.ContainsRune(id, 0) {
		return fmt.Errorf("invalid notification ID: null bytes not allowed")
	}

	// Check for parent directory references first (most specific attack)
	if strings.Contains(id, "..") {
		return fmt.Errorf("invalid notification ID: parent directory references not allowed")
	}

	// Check for absolute paths
	if strings.HasPrefix(id, "/") || strings.HasPrefix(id, "\\") {
		return fmt.Errorf("invalid notification ID: absolute paths not allowed")
	}

	// Check for path separators (both Unix and Windows)
	if strings.Contains(id, "/") || strings.Contains(id, "\\") {
		return fmt.Errorf("invalid notification ID: path separators not allowed")
	}

	// Validate file extension (must be .notify) and reject bare ".notify"
	if !strings.HasSuffix(id, ".notify") || id == ".notify" {
		return fmt.Errorf("invalid notification ID: must have .notify extension")
	}

	// Additional security: ensure the resolved paths stay directly inside the
	// unread and archive directories without prefix-collision ambiguity.
	cleanUnread := filepath.Clean(filepath.Join(notificationsDir, id))
	if filepath.Dir(cleanUnread) != filepath.Clean(notificationsDir) {
		return fmt.Errorf("invalid notification ID: path escapes notifications directory")
	}
	cleanArchive := filepath.Clean(filepath.Join(notificationsArchiveDir, id))
	if filepath.Dir(cleanArchive) != filepath.Clean(notificationsArchiveDir) {
		return fmt.Errorf("invalid notification ID: path escapes archive directory")
	}

	return nil
}
