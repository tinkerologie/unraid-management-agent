package collectors

import (
	"bufio"
	"cmp"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	defaultNotificationsBase = "/boot/config/plugins/dynamix/notifications"

	// MaxNotificationFileSize bounds single .notify files on both read and write
	// so an oversized or hostile file cannot exhaust memory or be silently
	// truncated when scanning notification directories.
	MaxNotificationFileSize = 256 * 1024 // 256 KiB
)

// Package-level variables for notification directories (overridable in tests)
var (
	notificationsDir        = defaultNotificationsBase + "/unread"
	notificationsArchiveDir = defaultNotificationsBase + "/archive"
	dynamixDefaultCfg       = constants.DynamixDefaultCfg
)

// ResolveNotificationDirs reads the notification base path from the [notify] section of
// dynamix.cfg, then from the stock default.cfg that dynamix.cfg overrides. Falls back to the
// default flash path if neither file sets a path.
// Exported so the controllers package can use the same resolved paths.
func ResolveNotificationDirs(cfgPath string) (unread, archive string) {
	base := cmp.Or(notifyPathFromCfg(cfgPath), notifyPathFromCfg(dynamixDefaultCfg), defaultNotificationsBase)
	return base + "/unread", base + "/archive"
}

// notifyPathFromCfg returns the path= value of the [notify] section, or "" when it is not set.
func notifyPathFromCfg(cfgPath string) string {
	f, err := os.Open(cfgPath) // #nosec G304 -- cfgPath is a compile-time constant or test-injected
	if err == nil {
		defer f.Close() //nolint:errcheck
		inNotify := false
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if strings.HasPrefix(line, "[") {
				inNotify = line == "[notify]"
				continue
			}
			if !inNotify {
				continue
			}
			if key, val, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == "path" {
				return strings.Trim(strings.TrimSpace(val), `"`)
			}
		}
		if err := scanner.Err(); err != nil {
			logger.Debug("Error reading %s: %v", cfgPath, err)
		}
	}
	return ""
}

// NotificationCollector collects Unraid notifications
type NotificationCollector struct {
	// WatchManualEvents installs the legacy directory watches before the first refresh.
	WatchManualEvents bool
	manualWatcher     *fsnotify.Watcher
	ctx               *domain.Context
	unreadDir         string
	archiveDir        string
	dynamixCfgPath    string // path to dynamix.cfg; injectable for tests
}

// NewNotificationCollector creates a new notification collector
func NewNotificationCollector(ctx *domain.Context) *NotificationCollector {
	return &NotificationCollector{ctx: ctx, dynamixCfgPath: constants.DynamixCfg}
}

// CollectNotificationList reads the unread and archive notification directories
// from disk and builds a complete NotificationList snapshot with overview counts.
// Exported so controllers and API handlers reuse the exact collector parsing and
// overview calculation after notification mutations.
func CollectNotificationList(unreadDir, archiveDir string) *dto.NotificationList {
	// Capture the snapshot timestamp before scanning disk so an in-flight
	// collector scan started before a mutation carries an earlier timestamp
	// than the post-mutation snapshot installed by RefreshNotificationsCache.
	collectedAt := time.Now()
	unread := CollectNotificationsFromDir(unreadDir, "unread")
	archived := CollectNotificationsFromDir(archiveDir, "archive")

	overview := CalculateNotificationOverview(unread, archived)

	all := make([]dto.Notification, 0, len(unread)+len(archived))
	all = append(all, unread...)
	all = append(all, archived...)

	return &dto.NotificationList{
		Overview:      overview,
		Notifications: all,
		Timestamp:     collectedAt,
	}
}

// collect gathers all notifications and publishes to event bus
func (c *NotificationCollector) collect() {
	unreadDir, archiveDir := c.unreadDir, c.archiveDir
	if unreadDir == "" {
		unreadDir, archiveDir = notificationsDir, notificationsArchiveDir
	}
	notificationList := CollectNotificationList(unreadDir, archiveDir)

	domain.Publish(c.ctx.Hub, constants.TopicNotificationsUpdate, notificationList)
}

// CollectNotificationsFromDir reads all .notify files from dir and returns them
// sorted newest-first.
func CollectNotificationsFromDir(dir string, notifType string) []dto.Notification {
	files, err := os.ReadDir(dir)
	if err != nil {
		logger.Debug("Failed to read notifications directory %s: %v", dir, err)
		return []dto.Notification{}
	}

	notifications := []dto.Notification{}
	for _, file := range files {
		if file.IsDir() || !file.Type().IsRegular() || !strings.HasSuffix(file.Name(), ".notify") {
			continue
		}

		notification := ParseNotificationFile(filepath.Join(dir, file.Name()), notifType)
		if notification != nil {
			notifications = append(notifications, *notification)
		}
	}

	// Sort by timestamp descending (newest first)
	slices.SortStableFunc(notifications, func(a, b dto.Notification) int {
		return b.Timestamp.Compare(a.Timestamp)
	})

	return notifications
}

// ParseNotificationFile parses a single .notify file and returns a Notification.
// Symlinks, directories, other non-regular files, and files exceeding
// MaxNotificationFileSize bytes are skipped and return nil rather than
// returning a truncated partial notification.
func ParseNotificationFile(path string, notifType string) *dto.Notification {
	info, err := os.Lstat(path)
	if err != nil {
		logger.Debug("Failed to stat notification file %q: %v", path, err)
		return nil
	}
	if !info.Mode().IsRegular() {
		logger.Debug("Skipping non-regular notification file %q (mode=%s)", path, info.Mode())
		return nil
	}
	if info.Size() > MaxNotificationFileSize {
		logger.Debug("Skipping oversized notification file %q (%d bytes > %d)", path, info.Size(), MaxNotificationFileSize)
		return nil
	}

	f, err := os.Open(path) // #nosec G304 - Path is from controlled directory scan and Lstat-verified regular file
	if err != nil {
		logger.Debug("Failed to open notification file %q: %v", path, err)
		return nil
	}
	defer f.Close() //nolint:errcheck

	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		logger.Debug("Skipping non-regular opened notification file %q: %v", path, err)
		return nil
	}
	if fi.Size() > MaxNotificationFileSize {
		logger.Debug("Skipping oversized notification file %q (%d bytes > %d)", path, fi.Size(), MaxNotificationFileSize)
		return nil
	}

	content, err := io.ReadAll(io.LimitReader(f, MaxNotificationFileSize+1))
	if err != nil {
		logger.Debug("Failed to read notification file %q: %v", path, err)
		return nil
	}
	if len(content) > MaxNotificationFileSize {
		logger.Debug("Skipping oversized notification file %q (read > %d bytes)", path, MaxNotificationFileSize)
		return nil
	}

	notification := &dto.Notification{
		ID:   filepath.Base(path),
		Type: notifType,
	}

	lines := strings.SplitSeq(string(content), "\n")
	for line := range lines {
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		value := iniDecodeValue(parts[1])

		switch key {
		case "event":
			notification.Title = value
		case "subject":
			notification.Subject = value
		case "description":
			notification.Description = value
		case "importance":
			notification.Importance = value
		case "timestamp":
			// Stock notify files carry an unquoted unix epoch; agent versions
			// before the issue #134 fix wrote a quoted datetime string. Bound
			// the epoch to years [1970,9999]: a rogue value (e.g. a millisecond
			// epoch) would yield a time.Time that fails JSON marshaling and
			// kill encoding of the whole NotificationList. The value is stored
			// as UTC, so the cap (9999-12-31T23:59:59Z) alone bounds the year
			// MarshalJSON validates, and every parse path renders the same
			// Z-suffixed RFC3339 form regardless of host timezone.
			if epoch, err := strconv.ParseInt(value, 10, 64); err == nil && epoch >= 0 && epoch <= 253402300799 {
				notification.Timestamp = time.Unix(epoch, 0).UTC()
				notification.FormattedTimestamp = notification.Timestamp.Format(time.RFC3339)
			} else if ts, err := time.Parse("2006-01-02 15:04:05", value); err == nil {
				notification.Timestamp = ts
				notification.FormattedTimestamp = ts.Format(time.RFC3339)
			}
		case "link":
			notification.Link = value
		}
	}

	// If timestamp wasn't parsed, use file modification time
	if notification.Timestamp.IsZero() {
		notification.Timestamp = fi.ModTime().UTC()
		notification.FormattedTimestamp = notification.Timestamp.Format(time.RFC3339)
	}

	return notification
}

// iniDecodeValue mirrors the stock notify script's ini_decode_value(): trim
// whitespace and, when the value is wrapped in double quotes, unwrap it and
// remove the backslash escaping added by the stock ini_encode_value().
func iniDecodeValue(raw string) string {
	v := strings.TrimSpace(raw)
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		return stripSlashes(v[1 : len(v)-1])
	}
	return v
}

// stripSlashes mirrors PHP's stripslashes(): a backslash escapes the character
// that follows it; a trailing lone backslash is dropped.
func stripSlashes(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			if i == len(s) {
				break
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// CalculateNotificationOverview calculates notification counts by type and importance.
func CalculateNotificationOverview(unread, archived []dto.Notification) dto.NotificationOverview {
	return dto.NotificationOverview{
		Unread:  countNotificationsByImportance(unread),
		Archive: countNotificationsByImportance(archived),
	}
}

// countNotificationsByImportance counts notifications by importance level.
func countNotificationsByImportance(notifications []dto.Notification) dto.NotificationCounts {
	counts := dto.NotificationCounts{}
	for _, n := range notifications {
		switch lib.NormalizeNotificationImportance(n.Importance) {
		case "alert":
			counts.Alert++
		case "warning":
			counts.Warning++
		case "info":
			counts.Info++
		}
	}
	counts.Total = counts.Alert + counts.Warning + counts.Info
	return counts
}
