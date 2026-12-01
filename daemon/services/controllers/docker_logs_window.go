package controllers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	defaultWindowLogLimit = 100
	maxWindowLogLimit     = 5000
	maxContainsLength     = 512
	maxWindowReadBytes    = 32 * 1024 * 1024 // 32 MiB bounded read
)

// ContainerLogsWindowOptions configures deterministic forward-window retrieval,
// substring filtering, and cursor pagination for ContainerLogsWindow.
type ContainerLogsWindowOptions struct {
	Since      string
	Until      string
	Contains   string
	Cursor     string
	Limit      int
	Timestamps bool
}

type logWindowCursor struct {
	TS   string `json:"ts"`
	Skip int    `json:"skip"`
}

type parsedWindowLogLine struct {
	ts    time.Time
	rawTS string
	msg   string
}

func encodeLogCursor(ts time.Time, skip int) (string, error) {
	payload, err := json.Marshal(logWindowCursor{
		TS:   ts.UTC().Format(time.RFC3339Nano),
		Skip: skip,
	})
	if err != nil {
		return "", fmt.Errorf("encode log cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(payload), nil
}

func decodeLogCursor(encoded string) (time.Time, int, error) {
	if encoded == "" {
		return time.Time{}, 0, nil
	}
	if len(encoded) > 512 {
		return time.Time{}, 0, fmt.Errorf("invalid cursor: cursor exceeds maximum length")
	}

	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("invalid cursor encoding: %w", err)
	}

	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	var c logWindowCursor
	if err := dec.Decode(&c); err != nil {
		return time.Time{}, 0, fmt.Errorf("invalid cursor payload: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return time.Time{}, 0, fmt.Errorf("invalid cursor payload: trailing tokens")
	}
	if c.TS == "" || c.Skip < 0 {
		return time.Time{}, 0, fmt.Errorf("invalid cursor fields")
	}
	ts, err := parseLogTimestamp(c.TS)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("invalid cursor timestamp: %w", err)
	}
	return ts, c.Skip, nil
}

func parseLogTimestamp(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts, nil
	}
	return time.Parse(time.RFC3339, raw)
}

// ContainerLogsWindow reads Docker logs in forward chronological order within
// an optional [Since, Until] time window, applies an optional case-sensitive
// substring filter server-side, and paginates deterministically with cursors.
func (dc *DockerController) ContainerLogsWindow(ctx context.Context, containerRef string, opts ContainerLogsWindowOptions) (*dto.ContainerLogs, error) {
	if err := lib.ValidateContainerRef(containerRef); err != nil {
		return nil, fmt.Errorf("invalid container reference: %w", err)
	}

	if len(opts.Contains) > maxContainsLength || strings.ContainsRune(opts.Contains, '\x00') {
		return nil, fmt.Errorf("invalid contains filter: must be <= %d bytes without null bytes", maxContainsLength)
	}

	sinceTime, err := parseLogTimestamp(opts.Since)
	if err != nil {
		return nil, fmt.Errorf("invalid since timestamp %q: %w", opts.Since, err)
	}
	untilTime, err := parseLogTimestamp(opts.Until)
	if err != nil {
		return nil, fmt.Errorf("invalid until timestamp %q: %w", opts.Until, err)
	}
	if !sinceTime.IsZero() && !untilTime.IsZero() && sinceTime.After(untilTime) {
		return nil, fmt.Errorf("since timestamp (%s) must not be after until timestamp (%s)", opts.Since, opts.Until)
	}

	cursorTS, cursorSkip, err := decodeLogCursor(opts.Cursor)
	if err != nil {
		return nil, err
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultWindowLogLimit
	} else if limit > maxWindowLogLimit {
		limit = maxWindowLogLimit
	}

	if err := dc.initClient(); err != nil {
		return nil, err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	opCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	inspectResult, err := dc.client.ContainerInspect(opCtx, containerRef, client.ContainerInspectOptions{})
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("container %q not found: %w", containerRef, err)
		}
		return nil, fmt.Errorf("failed to inspect container %s: %w", containerRef, err)
	}

	containerInfo := inspectResult.Container
	containerName := strings.TrimPrefix(containerInfo.Name, "/")

	// If cursor is already strictly past the requested upper bound, return empty cleanly.
	if !cursorTS.IsZero() && !untilTime.IsZero() && cursorTS.After(untilTime) {
		return &dto.ContainerLogs{
			ContainerID:   shortID(containerInfo.ID),
			ContainerName: containerName,
			Logs:          "",
			LineCount:     0,
			Since:         opts.Since,
			Until:         opts.Until,
			Contains:      opts.Contains,
			Timestamp:     time.Now(),
		}, nil
	}

	// Advance daemon Since bound to the cursor timestamp when present so already-read
	// earlier seconds do not consume the bounded read buffer.
	dockerSince := opts.Since
	if !cursorTS.IsZero() {
		queryLower := cursorTS
		if !sinceTime.IsZero() && sinceTime.After(queryLower) {
			queryLower = sinceTime
		}
		dockerSince = queryLower.UTC().Format(time.RFC3339Nano)
	}

	logOptions := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       "all",
		Timestamps: true,
	}
	if dockerSince != "" {
		logOptions.Since = dockerSince
	}
	if opts.Until != "" {
		logOptions.Until = opts.Until
	}

	reader, err := dc.client.ContainerLogs(opCtx, containerInfo.ID, logOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to get logs for container %s: %w", containerRef, err)
	}
	defer func() { _ = reader.Close() }()

	readCap := dc.windowReadCap()
	rawBytes, err := io.ReadAll(io.LimitReader(reader, readCap+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read log stream for container %s: %w", containerRef, err)
	}
	readCapHit := len(rawBytes) > int(readCap)
	if readCapHit {
		rawBytes = rawBytes[:int(readCap)]
	}

	var decoded string
	if containerInfo.Config != nil && containerInfo.Config.Tty {
		decoded = string(rawBytes)
	} else {
		decoded = stripDockerStreamHeaders(rawBytes)
	}

	// Exclude a partial trailing line when truncated at readCap so callers never
	// receive a clipped record or advance the cursor past a half-read line.
	if readCapHit && decoded != "" && !strings.HasSuffix(decoded, "\n") {
		if lastNL := strings.LastIndexByte(decoded, '\n'); lastNL >= 0 {
			decoded = decoded[:lastNL+1]
		} else {
			decoded = ""
		}
	}

	lines := parseWindowLines(decoded)
	selected := make([]parsedWindowLogLine, 0, min(defaultWindowLogLimit, len(lines)))
	hasMore := false
	pastUntil := false
	skippedAtCursorTS := 0

	var lastCompleteTS time.Time
	matchedAtLastTS := 0

	for _, line := range lines {
		if !line.ts.IsZero() && !line.ts.Equal(lastCompleteTS) {
			lastCompleteTS = line.ts
			matchedAtLastTS = 0
		}
		if !sinceTime.IsZero() && line.ts.Before(sinceTime) {
			continue
		}
		if !untilTime.IsZero() && line.ts.After(untilTime) {
			pastUntil = true
			break
		}
		if opts.Contains != "" && !strings.Contains(line.msg, opts.Contains) {
			continue
		}
		if !cursorTS.IsZero() {
			if line.ts.Before(cursorTS) {
				continue
			}
			if line.ts.Equal(cursorTS) && skippedAtCursorTS < cursorSkip {
				skippedAtCursorTS++
				matchedAtLastTS++
				continue
			}
		}

		if len(selected) == limit {
			hasMore = true
			break
		}
		selected = append(selected, line)
		matchedAtLastTS++
	}

	var out strings.Builder
	for _, entry := range selected {
		if opts.Timestamps && entry.rawTS != "" {
			out.WriteString(entry.rawTS)
			out.WriteByte(' ')
		}
		out.WriteString(entry.msg)
		out.WriteByte('\n')
	}

	capTruncated := readCapHit && !hasMore && !pastUntil
	var nextCursor string
	switch {
	case hasMore && len(selected) > 0:
		lastTS := selected[len(selected)-1].ts
		sameAtLastTS := 0
		for i := len(selected) - 1; i >= 0; i-- {
			if selected[i].ts.Equal(lastTS) {
				sameAtLastTS++
				continue
			}
			break
		}
		totalSkip := sameAtLastTS
		if !cursorTS.IsZero() && lastTS.Equal(cursorTS) {
			totalSkip += cursorSkip
		}
		nextCursor, err = encodeLogCursor(lastTS, totalSkip)
		if err != nil {
			return nil, err
		}
	case capTruncated:
		if !cursorTS.IsZero() && lastCompleteTS.Equal(cursorTS) && matchedAtLastTS < cursorSkip {
			matchedAtLastTS = cursorSkip
		}
		if !cursorStrictlyAdvances(cursorTS, cursorSkip, lastCompleteTS, matchedAtLastTS) {
			return nil, fmt.Errorf("log window for container %s exceeded %d bytes before advancing past cursor", containerRef, readCap)
		}
		// Preserve a deterministic, strictly advancing resume cursor even when fewer
		// than limit+1 matches were found before the stream read cap.
		nextCursor, err = encodeLogCursor(lastCompleteTS, matchedAtLastTS)
		if err != nil {
			return nil, err
		}
	}

	logger.Debug("Retrieved %d windowed log lines for container %s (hasMore=%v, capTruncated=%v)", len(selected), containerRef, hasMore, capTruncated)

	return &dto.ContainerLogs{
		ContainerID:   shortID(containerInfo.ID),
		ContainerName: containerName,
		Logs:          out.String(),
		LineCount:     len(selected),
		Since:         opts.Since,
		Until:         opts.Until,
		Contains:      opts.Contains,
		NextCursor:    nextCursor,
		Truncated:     hasMore || capTruncated,
		Timestamp:     time.Now(),
	}, nil
}

func (dc *DockerController) windowReadCap() int64 {
	if dc != nil && dc.logWindowMaxBytes > 0 {
		return dc.logWindowMaxBytes
	}
	return maxWindowReadBytes
}

func cursorStrictlyAdvances(prevTS time.Time, prevSkip int, nextTS time.Time, nextSkip int) bool {
	if nextTS.IsZero() {
		return false
	}
	if prevTS.IsZero() {
		return true
	}
	if nextTS.After(prevTS) {
		return true
	}
	if nextTS.Equal(prevTS) {
		return nextSkip > prevSkip
	}
	return false
}

func parseWindowLines(decoded string) []parsedWindowLogLine {
	if decoded == "" {
		return nil
	}
	rawLines := strings.Split(decoded, "\n")
	parsed := make([]parsedWindowLogLine, 0, len(rawLines))
	var lastTS time.Time
	var lastRawTS string

	for idx, raw := range rawLines {
		raw = strings.TrimSuffix(raw, "\r")
		if idx == len(rawLines)-1 && raw == "" {
			continue
		}
		tsStr, msg, hasSpace := strings.Cut(raw, " ")
		if hasSpace {
			if ts, err := time.Parse(time.RFC3339Nano, tsStr); err == nil {
				lastTS = ts
				lastRawTS = tsStr
				parsed = append(parsed, parsedWindowLogLine{
					ts:    ts,
					rawTS: tsStr,
					msg:   msg,
				})
				continue
			}
		}
		parsed = append(parsed, parsedWindowLogLine{
			ts:    lastTS,
			rawTS: lastRawTS,
			msg:   raw,
		})
	}
	return parsed
}
