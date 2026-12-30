package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/gorilla/mux"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

const (
	dockerStreamChunkSize   = 32 * 1024
	dockerSystemErrMaxBytes = 4096

	// Docker splits container lines longer than this into partial messages.
	dockerPartialLineBytes = 16 * 1024
	// Longest RFC3339Nano timestamp with a numeric zone, plus its separator.
	dockerTimestampPrefixMaxBytes = len(time.RFC3339Nano) + 1

	dockerStreamStdin     byte = 0
	dockerStreamStdout    byte = 1
	dockerStreamStderr    byte = 2
	dockerStreamSystemErr byte = 3
)

type dockerStreamItem struct {
	logEvent *dto.LogStreamEvent
	errMsg   string
	eof      bool
}

// handleDockerLogStream godoc
//
//	@Summary		Stream Docker container logs live via SSE
//	@Description	Streams an initial tail (?lines=0..500, default 50) followed by live stdout/stderr (or TTY) log lines from a Docker container over Server-Sent Events (text/event-stream). Supports optional ?since= and ?timestamps=true query parameters, emits periodic heartbeat keepalives, truncates lines exceeding 64 KiB (truncated: true), and emits event: eof when the container log stream ends.
//	@Tags			Docker
//	@Produce		text/event-stream
//	@Param			id			path		string			true	"Container ID or name"
//	@Param			lines		query		integer			false	"Number of initial tail lines (0-500, default 50)"	minimum(0)	maximum(500)	default(50)
//	@Param			since		query		string			false	"Only logs since this timestamp (RFC3339/RFC3339Nano or non-negative Unix seconds)"
//	@Param			timestamps	query		boolean			false	"Parse and include RFC3339Nano timestamps on each log event (true or false)"
//	@Success		200			{string}	string			"Server-Sent Events stream (event: log, heartbeat, eof, error)"
//	@Failure		400			{object}	dto.Response	"Invalid container reference or query parameter"
//	@Failure		401			{object}	dto.Response	"Unauthorized"
//	@Failure		404			{object}	dto.Response	"Container not found"
//	@Failure		429			{object}	dto.Response	"Maximum concurrent SSE log streams reached"
//	@Failure		500			{object}	dto.Response	"Failed to open Docker container log stream"
//	@Router			/docker/{id}/logs/stream [get]
func (s *Server) handleDockerLogStream(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	containerRef := vars["id"]

	if err := lib.ValidateContainerRef(containerRef); err != nil {
		respondWithError(w, http.StatusBadRequest, fmt.Sprintf("Invalid container reference: %v", err))
		return
	}

	lines, err := parseLogStreamLines(r)
	if err != nil {
		respondWithError(w, http.StatusBadRequest, err.Error())
		return
	}

	timestamps, err := parseDockerLogStreamTimestamps(r)
	if err != nil {
		respondWithError(w, http.StatusBadRequest, err.Error())
		return
	}

	since, err := parseDockerLogStreamSince(r)
	if err != nil {
		respondWithError(w, http.StatusBadRequest, err.Error())
		return
	}

	limiter := s.getSSELimiter()
	release, ok := limiter.Acquire()
	if !ok {
		respondWithError(w, http.StatusTooManyRequests, fmt.Sprintf("Maximum concurrent log streams reached (%d)", limiter.Max()))
		return
	}
	defer release()

	streamCtx, cancelStream := s.newSSEStreamContext(r.Context())
	defer cancelStream()
	if streamCtx.Err() != nil {
		return
	}

	opts := controllers.ContainerLogStreamOptions{
		Tail:       lines,
		Since:      since,
		Timestamps: timestamps,
	}

	logStream, err := s.openDockerLogStream(streamCtx, containerRef, opts)
	if err != nil {
		if errors.Is(err, controllers.ErrContainerNotFound) || errdefs.IsNotFound(err) {
			respondWithError(w, http.StatusNotFound, fmt.Sprintf("Container not found: %s", containerRef))
			return
		}
		logger.Error("API: Failed to open Docker log stream for %s: %v", containerRef, err)
		respondWithError(w, http.StatusInternalServerError, "Failed to open Docker container log stream")
		return
	}
	defer func() { _ = logStream.Close() }()

	if streamCtx.Err() != nil {
		return
	}

	sse, err := newSSEWriter(w, s.getSSEWriteTimeout())
	if err != nil {
		logger.Debug("API: Failed to initialize Docker SSE stream for %s: %v", containerRef, err)
		return
	}
	sse.authorized = s.streamAuthorization(r.Context())

	s.streamDockerLogs(streamCtx, cancelStream, sse, logStream, timestamps, s.getSSEMaxLineBytes())
}

func (s *Server) openDockerLogStream(
	ctx context.Context,
	containerRef string,
	opts controllers.ContainerLogStreamOptions,
) (*controllers.ContainerLogStream, error) {
	if s.dockerLogStreamFn != nil {
		return s.dockerLogStreamFn(ctx, containerRef, opts)
	}
	controller := controllers.NewDockerController()
	stream, err := controller.ContainerLogStream(ctx, containerRef, opts)
	if err != nil {
		_ = controller.Close()
		return nil, err
	}
	return stream, nil
}

func parseDockerLogStreamTimestamps(r *http.Request) (bool, error) {
	vals, present := r.URL.Query()["timestamps"]
	if !present {
		return false, nil
	}
	if len(vals) != 1 {
		return false, fmt.Errorf("invalid timestamps parameter: must be specified at most once")
	}
	switch vals[0] {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("invalid timestamps parameter: must be true or false")
	}
}

func parseDockerLogStreamSince(r *http.Request) (string, error) {
	vals, present := r.URL.Query()["since"]
	if !present {
		return "", nil
	}
	if len(vals) != 1 {
		return "", fmt.Errorf("invalid since parameter: must be specified at most once")
	}
	raw := vals[0]
	if raw == "" {
		return "", nil
	}
	if strings.TrimSpace(raw) != raw {
		return "", fmt.Errorf("invalid since parameter: must be RFC3339/RFC3339Nano or non-negative Unix seconds")
	}
	if _, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return raw, nil
	}
	if isASCIIUint(raw) {
		if _, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return raw, nil
		}
	}
	return "", fmt.Errorf("invalid since parameter: must be RFC3339/RFC3339Nano or non-negative Unix seconds")
}

func isASCIIUint(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func splitDockerLogTimestamp(line string) (string, string) {
	if prefix, rest, found := strings.Cut(line, " "); found {
		if _, err := time.Parse(time.RFC3339Nano, prefix); err == nil {
			return prefix, rest
		}
		return "", line
	}
	if _, err := time.Parse(time.RFC3339Nano, line); err == nil {
		return line, ""
	}
	return "", line
}

// stripRepeatedTTYTimestamps removes the timestamp Docker repeats before each
// partial message of a long line. A TTY stream has no frames, so only an exact
// copy of the line's own timestamp at least one full partial message after the
// previous one is removed.
func stripRepeatedTTYTimestamps(ts, line string) string {
	prefix := ts + " "
	for from := dockerPartialLineBytes; ts != "" && from < len(line); from += dockerPartialLineBytes {
		i := strings.Index(line[from:], prefix)
		if i < 0 {
			break
		}
		from += i
		line = line[:from] + line[from+len(prefix):]
	}
	return line
}

func (s *Server) streamDockerLogs(
	ctx context.Context,
	cancelStream context.CancelFunc,
	sse *sseWriter,
	logStream *controllers.ContainerLogStream,
	timestamps bool,
	maxLineBytes int,
) {
	// Closing logStream when ctx is cancelled unblocks any pending Read() in
	// the reader goroutine so exit is immediate and leak-free.
	stopClose := context.AfterFunc(ctx, func() {
		_ = logStream.Close()
	})
	defer stopClose()

	items := make(chan dockerStreamItem, 32)
	readerDone := make(chan struct{})

	go func() {
		defer close(readerDone)
		defer close(items)
		if logStream.TTY {
			readDockerTTYStream(ctx, logStream.Reader, timestamps, maxLineBytes, items)
		} else {
			readDockerMultiplexedStream(ctx, logStream.Reader, timestamps, maxLineBytes, items)
		}
	}()

	defer func() {
		cancelStream()
		_ = logStream.Close()
		<-readerDone
	}()

	heartbeatTicker := time.NewTicker(s.getSSEHeartbeatInterval())
	defer heartbeatTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeatTicker.C:
			if err := sse.SendHeartbeat(time.Now().UTC()); err != nil {
				return
			}
		case item, ok := <-items:
			if !ok {
				return
			}
			if item.logEvent != nil {
				if err := sse.SendLog(*item.logEvent); err != nil {
					return
				}
				continue
			}
			if item.errMsg != "" {
				_ = sse.SendError(item.errMsg, time.Now().UTC())
				return
			}
			if item.eof {
				_ = sse.SendEOF("stream_ended", time.Now().UTC())
				return
			}
		}
	}
}

func sendDockerStreamItem(ctx context.Context, out chan<- dockerStreamItem, item dockerStreamItem) bool {
	select {
	case out <- item:
		return true
	case <-ctx.Done():
		return false
	}
}

func makeDockerLogEvent(streamName, rawLine string, timestamps, truncated bool) dto.LogStreamEvent {
	var ts string
	msg := rawLine
	if timestamps {
		ts, msg = splitDockerLogTimestamp(rawLine)
	}
	return dto.LogStreamEvent{
		Line:      msg,
		Stream:    streamName,
		Timestamp: ts,
		Truncated: truncated,
	}
}

func readDockerTTYStream(
	ctx context.Context,
	r io.Reader,
	timestamps bool,
	maxLineBytes int,
	out chan<- dockerStreamItem,
) {
	acc := newBoundedLineAccumulator(maxLineBytes)
	buf := make([]byte, dockerStreamChunkSize)

	emit := func(line string, truncated bool) error {
		ev := makeDockerLogEvent("tty", line, timestamps, truncated)
		ev.Line = stripRepeatedTTYTimestamps(ev.Timestamp, ev.Line)
		if !sendDockerStreamItem(ctx, out, dockerStreamItem{logEvent: &ev}) {
			return ctx.Err()
		}
		return nil
	}

	for {
		if ctx.Err() != nil {
			return
		}
		n, err := r.Read(buf)
		if n > 0 {
			if feedErr := acc.Feed(buf[:n], emit); feedErr != nil {
				return
			}
		}
		if err == io.EOF {
			if flushErr := acc.Flush(emit); flushErr != nil {
				return
			}
			sendDockerStreamItem(ctx, out, dockerStreamItem{eof: true})
			return
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			_ = acc.Flush(emit)
			sendDockerStreamItem(ctx, out, dockerStreamItem{errMsg: "Error reading Docker container log stream"})
			return
		}
	}
}

func readDockerMultiplexedStream(
	ctx context.Context,
	r io.Reader,
	timestamps bool,
	maxLineBytes int,
	out chan<- dockerStreamItem,
) {
	stdoutAcc := newBoundedLineAccumulator(maxLineBytes)
	stderrAcc := newBoundedLineAccumulator(maxLineBytes)
	readBuf := make([]byte, dockerStreamChunkSize)
	br := bufio.NewReader(r)
	var header [8]byte

	makeEmit := func(streamName string) func(string, bool) error {
		return func(line string, truncated bool) error {
			ev := makeDockerLogEvent(streamName, line, timestamps, truncated)
			if !sendDockerStreamItem(ctx, out, dockerStreamItem{logEvent: &ev}) {
				return ctx.Err()
			}
			return nil
		}
	}
	emitStdout := makeEmit("stdout")
	emitStderr := makeEmit("stderr")

	flushBoth := func() bool {
		if err := stdoutAcc.Flush(emitStdout); err != nil {
			return false
		}
		if err := stderrAcc.Flush(emitStderr); err != nil {
			return false
		}
		return true
	}

	for {
		if ctx.Err() != nil {
			return
		}

		_, err := io.ReadFull(br, header[:])
		if err == io.EOF {
			if !flushBoth() {
				return
			}
			sendDockerStreamItem(ctx, out, dockerStreamItem{eof: true})
			return
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			_ = flushBoth()
			sendDockerStreamItem(ctx, out, dockerStreamItem{errMsg: "Error reading Docker log stream header"})
			return
		}

		streamType := header[0]
		if streamType > dockerStreamSystemErr || header[1] != 0 || header[2] != 0 || header[3] != 0 {
			_ = flushBoth()
			sendDockerStreamItem(ctx, out, dockerStreamItem{errMsg: "Invalid Docker multiplexed log frame header"})
			return
		}

		remaining := uint64(binary.BigEndian.Uint32(header[4:8]))
		var sysErrBuf bytes.Buffer

		// Each frame is one Docker message with its own timestamp. A frame that
		// continues an unfinished line must not repeat it inside the line.
		if timestamps && ((streamType == dockerStreamStdout && stdoutAcc.Pending()) ||
			(streamType == dockerStreamStderr && stderrAcc.Pending())) {
			peeked, _ := br.Peek(int(min(remaining, uint64(dockerTimestampPrefixMaxBytes))))
			if prefix, _, found := bytes.Cut(peeked, []byte(" ")); found {
				if _, err := time.Parse(time.RFC3339Nano, string(prefix)); err == nil {
					_, _ = br.Discard(len(prefix) + 1)
					remaining -= uint64(len(prefix)) + 1
				}
			}
		}

		for remaining > 0 {
			if ctx.Err() != nil {
				return
			}
			toRead := min(remaining, uint64(len(readBuf)))
			n, readErr := br.Read(readBuf[:toRead])
			if n > 0 {
				chunk := readBuf[:n]
				remaining -= uint64(n)
				switch streamType {
				case dockerStreamStdout:
					if feedErr := stdoutAcc.Feed(chunk, emitStdout); feedErr != nil {
						return
					}
				case dockerStreamStderr:
					if feedErr := stderrAcc.Feed(chunk, emitStderr); feedErr != nil {
						return
					}
				case dockerStreamSystemErr:
					if sysErrBuf.Len() < dockerSystemErrMaxBytes {
						take := min(len(chunk), dockerSystemErrMaxBytes-sysErrBuf.Len())
						_, _ = sysErrBuf.Write(chunk[:take])
					}
				case dockerStreamStdin:
					// Stdin frames are discarded safely.
				}
			}
			if readErr != nil {
				if ctx.Err() != nil {
					return
				}
				if readErr == io.EOF && remaining == 0 {
					break
				}
				_ = flushBoth()
				sendDockerStreamItem(ctx, out, dockerStreamItem{errMsg: "Unexpected EOF reading Docker log frame"})
				return
			}
		}

		if streamType == dockerStreamSystemErr {
			_ = flushBoth()
			msg := strings.TrimSpace(string(trimIncompleteUTF8Tail(sysErrBuf.Bytes())))
			if msg == "" {
				msg = "Docker daemon reported a stream error"
			}
			sendDockerStreamItem(ctx, out, dockerStreamItem{errMsg: msg})
			return
		}
	}
}
