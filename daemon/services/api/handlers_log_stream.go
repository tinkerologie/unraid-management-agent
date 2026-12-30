package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/gorilla/mux"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	logTailChunkSize        = 32 * 1024
	maxInitialTailScanBytes = 32 * 1024 * 1024
)

// errNonRegularLogFile is returned when a log path resolves to a symlink, FIFO,
// directory, or any other non-regular filesystem object.
var errNonRegularLogFile = errors.New("log target is not a regular file")

// logFileIOError distinguishes filesystem read/stat/seek I/O failures from
// client SSE write failures or context cancellations.
type logFileIOError struct {
	err error
}

func (e *logFileIOError) Error() string { return e.err.Error() }
func (e *logFileIOError) Unwrap() error { return e.err }

// openRegularLogFile atomically opens a regular log file without following a
// final-component symlink or blocking on FIFOs/devices, and verifies via fstat
// that the opened descriptor refers to a regular file.
func openRegularLogFile(path string) (*os.File, os.FileInfo, error) {
	// #nosec G304,G703 -- path is resolved against the known log allowlist.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, fmt.Errorf("%w: %w", errNonRegularLogFile, err)
		}
		return nil, nil, err
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: %s", errNonRegularLogFile, path)
	}

	return f, info, nil
}

// handleLogStream godoc
//
//	@Summary		Stream a system log file live via SSE
//	@Description	Streams an initial tail (?lines=0..500, default 50) followed by live appended lines from an allowlisted Unraid system or plugin log file over Server-Sent Events (text/event-stream). Emits periodic heartbeat keepalives, truncates lines exceeding 64 KiB (truncated: true), and detects file truncation or rename rotation (emitting event: rotated).
//	@Tags			Logs
//	@Produce		text/event-stream
//	@Param			filename	path		string	true	"Log filename from the known-logs allowlist"
//	@Param			lines		query		integer	false	"Number of initial tail lines (0-500, default 50)"	minimum(0)	maximum(500)	default(50)
//	@Success		200			{string}	string	"Server-Sent Events stream (event: log, heartbeat, rotated, error)"
//	@Failure		400			{object}	dto.Response	"Invalid filename, query parameter, or non-regular file"
//	@Failure		401			{object}	dto.Response	"Unauthorized"
//	@Failure		404			{object}	dto.Response	"Log file not found"
//	@Failure		429			{object}	dto.Response	"Maximum concurrent SSE log streams reached"
//	@Failure		500			{object}	dto.Response	"Failed to open log file"
//	@Router			/logs/{filename}/stream [get]
func (s *Server) handleLogStream(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	filename := vars["filename"]

	if err := lib.ValidateLogFilename(filename); err != nil {
		respondWithError(w, http.StatusBadRequest, fmt.Sprintf("Invalid filename: %v", err))
		return
	}

	lines, err := parseLogStreamLines(r)
	if err != nil {
		respondWithError(w, http.StatusBadRequest, err.Error())
		return
	}

	allowedPath, found := s.resolveAllowedLogFileByName(filename)
	if !found {
		respondWithError(w, http.StatusNotFound, fmt.Sprintf("Log file not found: %s", filename))
		return
	}

	file, info, err := openRegularLogFile(allowedPath)
	if err != nil {
		if errors.Is(err, errNonRegularLogFile) {
			respondWithError(w, http.StatusBadRequest, fmt.Sprintf("Log target is not a regular file: %s", filename))
			return
		}
		if os.IsNotExist(err) {
			respondWithError(w, http.StatusNotFound, fmt.Sprintf("Log file not found: %s", filename))
			return
		}
		logger.Error("API: Failed to open log file %s for streaming: %v", allowedPath, err)
		respondWithError(w, http.StatusInternalServerError, "Failed to open log file")
		return
	}

	limiter := s.getSSELimiter()
	release, ok := limiter.Acquire()
	if !ok {
		_ = file.Close()
		respondWithError(w, http.StatusTooManyRequests, fmt.Sprintf("Maximum concurrent log streams reached (%d)", limiter.Max()))
		return
	}
	defer release()

	streamCtx, cancelStream := s.newSSEStreamContext(r.Context())
	defer cancelStream()
	if streamCtx.Err() != nil {
		_ = file.Close()
		return
	}

	sse, err := newSSEWriter(w, s.getSSEWriteTimeout())
	if err != nil {
		_ = file.Close()
		logger.Debug("API: Failed to initialize SSE stream for %s: %v", filename, err)
		return
	}

	maxLineBytes := s.getSSEMaxLineBytes()
	offset, err := streamInitialLogTail(streamCtx, file, info.Size(), lines, maxLineBytes, sse)
	if err != nil {
		var ioErr *logFileIOError
		if streamCtx.Err() == nil && errors.As(err, &ioErr) {
			_ = sse.SendError("Error reading log file", time.Now().UTC())
		}
		_ = file.Close()
		return
	}

	s.tailLogFile(streamCtx, sse, filename, allowedPath, file, info, offset, maxLineBytes)
}

func (s *Server) resolveAllowedLogFileByName(filename string) (string, bool) {
	logs := s.listLogFiles()
	for _, logFile := range logs {
		if logFile.Name == filename || filepath.Base(logFile.Path) == filename {
			allowedPath, err := s.resolveAllowedLogPath(logFile.Path)
			if err != nil {
				return "", false
			}
			return allowedPath, true
		}
	}
	return "", false
}

// findTailStartOffset scans backward in bounded chunks from endOffset to find
// the byte offset where the last `lines` lines begin without loading the whole
// file into memory.
func findTailStartOffset(f *os.File, endOffset int64, lines int) (int64, error) {
	if endOffset <= 0 || lines <= 0 {
		return endOffset, nil
	}

	scanEnd := endOffset
	var lastByte [1]byte
	if _, err := f.ReadAt(lastByte[:], endOffset-1); err != nil {
		if err == io.EOF {
			return 0, nil
		}
		return 0, err
	}
	if lastByte[0] == '\n' {
		scanEnd = endOffset - 1
	}
	if scanEnd <= 0 {
		return 0, nil
	}

	buf := make([]byte, logTailChunkSize)
	pos := scanEnd
	newlinesFound := 0
	var scanned int64

	for pos > 0 && scanned < maxInitialTailScanBytes {
		readSize := min(int64(len(buf)), pos)
		if remaining := maxInitialTailScanBytes - scanned; readSize > remaining {
			readSize = remaining
		}
		pos -= readSize
		n, err := f.ReadAt(buf[:readSize], pos)
		if err != nil && err != io.EOF {
			return 0, err
		}
		if err == io.EOF && n == 0 {
			return 0, nil
		}
		chunk := buf[:n]
		for i := len(chunk) - 1; i >= 0; i-- {
			if chunk[i] == '\n' {
				newlinesFound++
				if newlinesFound == lines {
					return pos + int64(i) + 1, nil
				}
			}
		}
		scanned += readSize
	}

	return pos, nil
}

// streamInitialLogTail streams up to `lines` trailing lines from f up to
// endOffset and leaves f positioned at the returned offset for live tailing.
func streamInitialLogTail(
	ctx context.Context,
	f *os.File,
	endOffset int64,
	lines int,
	maxLineBytes int,
	sse *sseWriter,
) (int64, error) {
	if lines == 0 {
		offset, err := f.Seek(0, io.SeekEnd)
		if err != nil {
			return offset, &logFileIOError{err: err}
		}
		return offset, nil
	}

	if endOffset <= 0 {
		return 0, nil
	}

	startOffset, err := findTailStartOffset(f, endOffset, lines)
	if err != nil {
		return 0, &logFileIOError{err: err}
	}

	if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
		return 0, &logFileIOError{err: err}
	}

	acc := newBoundedLineAccumulator(maxLineBytes)
	readBuf := make([]byte, logTailChunkSize)
	remaining := endOffset - startOffset
	currentOffset := startOffset

	emit := func(line string, truncated bool) error {
		return sse.SendLog(dto.LogStreamEvent{
			Line:      line,
			Truncated: truncated,
		})
	}

	for remaining > 0 {
		if ctx.Err() != nil {
			return currentOffset, ctx.Err()
		}
		toRead := min(int64(len(readBuf)), remaining)
		n, readErr := f.Read(readBuf[:toRead])
		if n > 0 {
			currentOffset += int64(n)
			remaining -= int64(n)
			if err := acc.Feed(readBuf[:n], emit); err != nil {
				return currentOffset, err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return currentOffset, &logFileIOError{err: readErr}
		}
	}

	if err := acc.Flush(emit); err != nil {
		return currentOffset, err
	}

	return currentOffset, nil
}

func (s *Server) tailLogFile(
	ctx context.Context,
	sse *sseWriter,
	filename string,
	allowedPath string,
	initialFile *os.File,
	initialInfo os.FileInfo,
	initialOffset int64,
	maxLineBytes int,
) {
	currentFile := initialFile
	curInfo := initialInfo
	offset := initialOffset
	defer func() {
		if currentFile != nil {
			_ = currentFile.Close()
		}
	}()

	cleanPath := filepath.Clean(allowedPath)
	baseName := filepath.Base(cleanPath)
	watchDir := filepath.Dir(cleanPath)

	var watcherEvents <-chan fsnotify.Event
	var watcherErrors <-chan error
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		logger.Warning("API: Failed to create fsnotify watcher for %s, falling back to polling: %v", filename, err)
	} else {
		defer func() {
			_ = watcher.Close()
		}()
		if err := watcher.Add(watchDir); err != nil {
			logger.Warning("API: Failed to watch directory %s for %s, falling back to polling: %v", watchDir, filename, err)
		} else {
			watcherEvents = watcher.Events
			watcherErrors = watcher.Errors
		}
	}

	heartbeatTicker := time.NewTicker(s.getSSEHeartbeatInterval())
	defer heartbeatTicker.Stop()

	pollTicker := time.NewTicker(s.getSSERotationPollInterval())
	defer pollTicker.Stop()

	acc := newBoundedLineAccumulator(maxLineBytes)
	readBuf := make([]byte, logTailChunkSize)

	emit := func(line string, truncated bool) error {
		return sse.SendLog(dto.LogStreamEvent{
			Line:      line,
			Truncated: truncated,
		})
	}

	drainFile := func() error {
		for {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			n, readErr := currentFile.Read(readBuf)
			if n > 0 {
				offset += int64(n)
				if err := acc.Feed(readBuf[:n], emit); err != nil {
					return err
				}
			}
			if readErr == io.EOF {
				return nil
			}
			if readErr != nil {
				return &logFileIOError{err: readErr}
			}
			if n == 0 {
				return nil
			}
		}
	}

	checkAndRead := func() error {
		// 1. Check for rename/replacement rotation at the target path.
		pathInfo, statErr := os.Lstat(cleanPath) // #nosec G703 -- cleanPath is resolved against the known log allowlist
		if statErr != nil {
			if !os.IsNotExist(statErr) {
				_ = sse.SendError("Error inspecting log file", time.Now().UTC())
				return statErr
			}
		} else if !os.SameFile(curInfo, pathInfo) {
			newFile, newInfo, openErr := openRegularLogFile(cleanPath)
			if openErr != nil {
				if errors.Is(openErr, errNonRegularLogFile) {
					_ = sse.SendError("Rotated log target is not a regular file", time.Now().UTC())
					return openErr
				}
				if os.IsNotExist(openErr) {
					// File may be mid-rotation; retry on next event or poll tick.
					return nil
				}
				_ = sse.SendError("Failed to open rotated log file", time.Now().UTC())
				return openErr
			}

			if err := drainFile(); err != nil {
				_ = newFile.Close()
				return err
			}
			if err := acc.Flush(emit); err != nil {
				_ = newFile.Close()
				return err
			}

			_ = currentFile.Close()
			currentFile = newFile
			curInfo = newInfo
			offset = 0
			acc.Reset()

			if err := sse.SendRotated(filename, "rotated", time.Now().UTC()); err != nil {
				return err
			}
			return drainFile()
		}

		// 2. Check for in-place truncation on the open file descriptor.
		fdInfo, fdErr := currentFile.Stat()
		if fdErr != nil {
			return &logFileIOError{err: fdErr}
		}
		if fdInfo.Size() < offset {
			if _, seekErr := currentFile.Seek(0, io.SeekStart); seekErr != nil {
				return &logFileIOError{err: seekErr}
			}
			curInfo = fdInfo
			offset = 0
			acc.Reset()

			if err := sse.SendRotated(filename, "truncated", time.Now().UTC()); err != nil {
				return err
			}
			return drainFile()
		}

		// 3. Drain any newly appended bytes.
		return drainFile()
	}

	runCheckAndRead := func() bool {
		err := checkAndRead()
		if err == nil {
			return true
		}
		var ioErr *logFileIOError
		if ctx.Err() == nil && errors.As(err, &ioErr) {
			_ = sse.SendError("Error reading log file", time.Now().UTC())
		}
		return false
	}

	// Drain any bytes appended between initial tail and watcher setup.
	if !runCheckAndRead() {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeatTicker.C:
			if err := sse.SendHeartbeat(time.Now().UTC()); err != nil {
				return
			}
		case ev, ok := <-watcherEvents:
			if !ok {
				watcherEvents = nil
				continue
			}
			if filepath.Base(ev.Name) == baseName {
				if !runCheckAndRead() {
					return
				}
			}
		case watchErr, ok := <-watcherErrors:
			if !ok {
				watcherErrors = nil
				continue
			}
			logger.Debug("API: fsnotify watcher error for %s: %v", filename, watchErr)
		case <-pollTicker.C:
			if !runCheckAndRead() {
				return
			}
		}
	}
}
