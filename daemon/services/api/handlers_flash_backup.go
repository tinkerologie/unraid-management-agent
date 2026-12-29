package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

const (
	flashBackupChunkWriteTimeout       = 60 * time.Second
	flashBackupDeadlineRefreshInterval = time.Second
)

// rollingDeadlineWriter wraps an io.Writer and periodically extends the
// underlying HTTP response write deadline during streaming writes so a stalled
// reader cannot hold the single-flight backup lock indefinitely while healthy
// slow downloads continue uninterrupted.
type rollingDeadlineWriter struct {
	w           io.Writer
	setDeadline func(time.Time) error
	now         func() time.Time
	timeout     time.Duration
	minInterval time.Duration
	lastSet     time.Time
}

func newRollingDeadlineWriter(w io.Writer, rc *http.ResponseController) *rollingDeadlineWriter {
	return &rollingDeadlineWriter{
		w:           w,
		setDeadline: rc.SetWriteDeadline,
		now:         time.Now,
		timeout:     flashBackupChunkWriteTimeout,
		minInterval: flashBackupDeadlineRefreshInterval,
	}
}

func (rw *rollingDeadlineWriter) extendDeadline() {
	now := rw.now()
	if !rw.lastSet.IsZero() && now.Sub(rw.lastSet) < rw.minInterval {
		return
	}
	rw.lastSet = now
	_ = rw.setDeadline(now.Add(rw.timeout))
}

func (rw *rollingDeadlineWriter) Write(p []byte) (int, error) {
	rw.extendDeadline()
	return rw.w.Write(p)
}

// requireFlashBackupDownloadCredential enforces strict verified-bearer
// authentication on GET /api/v1/system/flash/backup. Unauthenticated callers
// (including when ALLOW_UNAUTHENTICATED_WRITES=true) are rejected with 403
// Forbidden and Cache-Control: no-store. Authenticated reads remain permitted
// in read-only mode.
func (s *Server) requireFlashBackupDownloadCredential(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if !hasVerifiedCredential(r.Context()) {
		respondWithError(w, http.StatusForbidden, "Flash backup download requires a verified bearer API token")
		return false
	}
	return true
}

// requireFlashBackupCreateCredential enforces strict verified-bearer
// authentication and read-only mode gating on POST /api/v1/system/flash/backup.
// Read-only mode and unauthenticated callers (including when
// ALLOW_UNAUTHENTICATED_WRITES=true) are rejected with 403 Forbidden and
// Cache-Control: no-store.
func (s *Server) requireFlashBackupCreateCredential(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if s.ctx != nil && s.ctx.ReadOnly {
		respondWithError(w, http.StatusForbidden, "Flash backup creation is disabled in read-only mode")
		return false
	}
	if !hasVerifiedCredential(r.Context()) {
		respondWithError(w, http.StatusForbidden, "Flash backup creation requires a verified bearer API token")
		return false
	}
	return true
}

// handleFlashBackupDownload godoc
//
//	@Summary		Stream a ZIP backup of the Unraid USB flash drive
//	@Description	Streams a freshly built pure-Go ZIP archive of /boot directly to the authenticated caller without staging temporary files in RAM or on disk. Excludes Unraid's native top-level skip list (prev, previous, System Volume Information, macOS/Trash metadata, and stray *-boot-backup-*.zip files) and skips symlinks and non-regular files. Requires a verified bearer API token even when ALLOW_UNAUTHENTICATED_WRITES is enabled; allowed in read-only mode when bearer-authenticated.
//	@Tags			System
//	@Produce		application/zip
//	@Security		BearerAuth
//	@Param			level	query		int				false	"ZIP compression level (0 = store, 1-9 = deflate, default 6)"	minimum(0)	maximum(9)	default(6)
//	@Success		200		{string}	binary			"ZIP archive of /boot (binary stream)"
//	@Failure		400		{object}	dto.Response	"Invalid compression level query parameter"
//	@Failure		401		{object}	dto.Response	"Unauthorized"
//	@Failure		403		{object}	dto.Response	"Verified bearer API token required"
//	@Failure		409		{object}	dto.Response	"Another flash backup is already in progress"
//	@Failure		503		{object}	dto.Response	"Unraid /boot directory is missing or unreadable"
//	@Failure		500		{object}	dto.Response	"Failed to stream flash backup archive"
//	@Router			/system/flash/backup [get]
func (s *Server) handleFlashBackupDownload(w http.ResponseWriter, r *http.Request) {
	if !s.requireFlashBackupDownloadCredential(w, r) {
		return
	}

	level := controllers.DefaultFlashBackupCompressionLevel
	if r.URL.Query().Has("level") {
		parsed, err := strconv.Atoi(r.URL.Query().Get("level"))
		if err != nil || controllers.ValidateCompressionLevel(parsed) != nil {
			respondWithError(w, http.StatusBadRequest, "Invalid compression level: must be an integer between 0 and 9")
			return
		}
		level = parsed
	}

	logger.Info("API: Streaming flash drive backup (compression level %d)", level)

	headersWritten := false
	rw := newRollingDeadlineWriter(w, http.NewResponseController(w))
	err := s.GetFlashBackupController().StreamBackup(r.Context(), rw, level, func(filename string) error {
		// Extend write deadline only after auth, validation, single-flight lock,
		// and /boot readability preflight succeed; keep it bounded with a
		// rolling per-chunk deadline instead of disabling it permanently.
		rw.extendDeadline()

		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		headersWritten = true
		return nil
	})
	if err != nil {
		if headersWritten {
			logger.Warning("API: Flash backup stream interrupted after headers were sent: %v", err)
			panic(http.ErrAbortHandler)
		}
		respondFlashBackupError(w, err)
	}
}

// handleFlashBackupCreate godoc
//
//	@Summary		Atomically save a ZIP backup of the Unraid USB flash drive locally
//	@Description	Creates a pure-Go ZIP archive of /boot and atomically saves it with 0600 permissions inside a validated existing directory strictly under /mnt/. Verifies available destination space is at least 1.5x the included /boot size before writing and returns archive metadata with SHA-256 digest. Requires a verified bearer API token even when ALLOW_UNAUTHENTICATED_WRITES is enabled and is disabled in read-only mode.
//	@Tags			System
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			request	body		dto.FlashBackupRequest	true	"Flash backup destination and optional compression level"
//	@Success		200		{object}	dto.FlashBackupResponse	"Saved flash backup archive metadata"
//	@Failure		400		{object}	dto.Response			"Invalid request payload, destination_dir, or compression_level"
//	@Failure		401		{object}	dto.Response			"Unauthorized"
//	@Failure		403		{object}	dto.Response			"Verified bearer API token required or read-only mode active"
//	@Failure		409		{object}	dto.Response			"Another flash backup is already in progress"
//	@Failure		413		{object}	dto.Response			"Request body too large"
//	@Failure		503		{object}	dto.Response			"Unraid /boot directory is missing or unreadable"
//	@Failure		507		{object}	dto.Response			"Insufficient storage space at destination directory"
//	@Failure		500		{object}	dto.Response			"Failed to create flash backup archive"
//	@Router			/system/flash/backup [post]
func (s *Server) handleFlashBackupCreate(w http.ResponseWriter, r *http.Request) {
	if !s.requireFlashBackupCreateCredential(w, r) {
		return
	}

	var req dto.FlashBackupRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	logger.Info("API: Creating local flash drive backup in %q", req.DestinationDir)

	resp, err := s.GetFlashBackupController().SaveBackupWithReady(r.Context(), &req, func() error {
		// Extend write deadline only after auth, validation, single-flight lock,
		// /boot preflight, and destination free-space check succeed.
		rc := http.NewResponseController(w)
		_ = rc.SetWriteDeadline(time.Time{})
		return nil
	})
	if err != nil {
		respondFlashBackupError(w, err)
		return
	}

	respondJSON(w, http.StatusOK, resp)
}

func respondFlashBackupError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, controllers.ErrInvalidRequest):
		respondWithError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, controllers.ErrConflict):
		respondWithError(w, http.StatusConflict, err.Error())
	case errors.Is(err, controllers.ErrUnavailable):
		respondWithError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, controllers.ErrInsufficientStorage):
		respondWithError(w, http.StatusInsufficientStorage, err.Error())
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		logger.Warning("API: Flash backup request cancelled: %v", err)
		respondWithError(w, http.StatusRequestTimeout, "Flash backup request cancelled")
	default:
		logger.Error("API: Flash backup operation failed: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Internal flash backup error")
	}
}
