// Package lib provides utility functions for the Unraid Management Agent.
package lib

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const maxEmhttpdResponseBytes = 64 * 1024

// ErrEmhttpdUnavailable indicates that emhttpd cannot be reached (missing
// Unix socket, unreadable var.ini, or missing CSRF token).
var ErrEmhttpdUnavailable = errors.New("emhttpd unavailable")

// ErrEmhttpdDisconnected indicates that an established Unix-socket connection
// to emhttpd dropped mid-request (for example, while emhttpd restarted network
// services during a port change).
var ErrEmhttpdDisconnected = errors.New("emhttpd disconnected")

// EmhttpdError represents an application-level error returned by emhttpd
// (either a non-2xx HTTP status or a non-empty trimmed response body).
type EmhttpdError struct {
	StatusCode int
	Body       string
}

// Error implements the error interface without exposing any CSRF token.
func (e *EmhttpdError) Error() string {
	if e.Body != "" {
		return fmt.Sprintf("emhttpd update error (status %d): %s", e.StatusCode, e.Body)
	}
	return fmt.Sprintf("emhttpd update error (status %d)", e.StatusCode)
}

type emhttpdDialError struct {
	err error
}

func (e *emhttpdDialError) Error() string { return e.err.Error() }
func (e *emhttpdDialError) Unwrap() error { return e.err }

// EmhttpdClient sends form-encoded updates to Unraid's emhttpd daemon over its
// Unix domain socket.
type EmhttpdClient struct {
	socketPath string
	varIniPath string
	httpClient *http.Client
}

// NewEmhttpdClient creates a context-aware emhttpd Unix-socket client. Empty
// paths fall back to EmhttpdSocket and VarIniPath.
func NewEmhttpdClient(socketPath, varIniPath string) *EmhttpdClient {
	if socketPath == "" {
		socketPath = EmhttpdSocket
	}
	if varIniPath == "" {
		varIniPath = VarIniPath
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, "unix", socketPath)
			if err != nil {
				return nil, &emhttpdDialError{err: err}
			}
			return conn, nil
		},
	}

	return &EmhttpdClient{
		socketPath: socketPath,
		varIniPath: varIniPath,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// PostUpdate submits form-encoded values to POST http://localhost/update over
// the emhttpd Unix socket, automatically attaching the runtime csrf_token from
// var.ini without mutating values or logging the token.
func (c *EmhttpdClient) PostUpdate(ctx context.Context, values url.Values) error {
	if ctx == nil {
		ctx = context.Background()
	}

	info, err := os.Stat(c.socketPath)
	if err != nil {
		return fmt.Errorf("%w: emhttpd socket unavailable: %v", ErrEmhttpdUnavailable, err)
	}
	if info.Mode().Type() != os.ModeSocket {
		return fmt.Errorf("%w: %s is not a Unix domain socket", ErrEmhttpdUnavailable, c.socketPath)
	}

	csrfToken, err := readCSRFTokenFrom(c.varIniPath)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrEmhttpdUnavailable, err)
	}

	payload := make(url.Values, len(values)+1)
	keys := make([]string, 0, len(values))
	for k, vals := range values {
		payload[k] = slices.Clone(vals)
		if k != "csrf_token" {
			keys = append(keys, k)
		}
	}
	payload.Set("csrf_token", csrfToken)
	slices.Sort(keys)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/update", strings.NewReader(payload.Encode()))
	if err != nil {
		return fmt.Errorf("failed to build emhttpd request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("emhttpd request aborted: %w", ctx.Err())
		}
		var dialErr *emhttpdDialError
		if errors.As(err, &dialErr) {
			if errors.Is(dialErr, os.ErrNotExist) || errors.Is(dialErr, syscall.ENOENT) || errors.Is(dialErr, syscall.ECONNREFUSED) {
				return fmt.Errorf("%w: failed to connect to emhttpd socket: %v", ErrEmhttpdUnavailable, dialErr.err)
			}
			return fmt.Errorf("emhttpd socket dial failed: %w", dialErr.err)
		}
		if isEmhttpdDisconnectError(err) {
			return fmt.Errorf("%w: %v", ErrEmhttpdDisconnected, err)
		}
		return fmt.Errorf("emhttpd socket request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxEmhttpdResponseBytes))
	if readErr != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("emhttpd response aborted: %w", ctx.Err())
		}
		if isEmhttpdDisconnectError(readErr) {
			return fmt.Errorf("%w: %v", ErrEmhttpdDisconnected, readErr)
		}
		return fmt.Errorf("failed to read emhttpd response: %w", readErr)
	}

	trimmed := strings.TrimSpace(string(bodyBytes))
	if csrfToken != "" && trimmed != "" {
		trimmed = strings.ReplaceAll(trimmed, csrfToken, "[REDACTED]")
	}

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices || trimmed != "" {
		return &EmhttpdError{
			StatusCode: resp.StatusCode,
			Body:       trimmed,
		}
	}

	logger.Debug("Emhttp: POST /update successful (fields=%s)", strings.Join(keys, ","))
	return nil
}

// EmhttpdPostUpdate submits form-encoded values to emhttpd using the default
// package-level EmhttpdSocket and VarIniPath.
func EmhttpdPostUpdate(ctx context.Context, values url.Values) error {
	return NewEmhttpdClient(EmhttpdSocket, VarIniPath).PostUpdate(ctx, values)
}

func isEmhttpdDisconnectError(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED)
}

// EmhttpdSocket is the path to the emhttpd Unix domain socket.
// The socket provides an HTTP interface to the Unraid emhttpd daemon
// for array management operations (start, stop, parity check, etc.).
var EmhttpdSocket = "/var/run/emhttpd.socket"

// ProcMdcmd is the path to the /proc/mdcmd interface.
// Writing commands directly to this proc file is the most efficient way
// to issue md (array) commands, as it bypasses shell execution entirely.
var ProcMdcmd = "/proc/mdcmd"

// VarIniPath is the path to var.ini for reading the CSRF token.
var VarIniPath = "/var/local/emhttp/var.ini"

// emhttpdClient is a reusable HTTP client configured for Unix socket communication.
var emhttpdClient *http.Client

func init() {
	emhttpdClient = &http.Client{
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return net.DialTimeout("unix", EmhttpdSocket, 10*time.Second)
			},
		},
		Timeout: 30 * time.Second,
	}
}

// MdcmdWrite writes a command directly to /proc/mdcmd, bypassing shell execution.
// This is equivalent to what the mdcmd shell script does: echo "$*" > /proc/mdcmd
// Returns nil on success, or an error if the write fails.
func MdcmdWrite(args ...string) error {
	command := strings.Join(args, " ") + "\n"

	// #nosec G304 - ProcMdcmd is a controlled path to /proc/mdcmd
	f, err := os.OpenFile(ProcMdcmd, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("failed to open %s: %w", ProcMdcmd, err)
	}
	defer func() { _ = f.Close() }()

	if _, err := f.WriteString(command); err != nil {
		return fmt.Errorf("failed to write command to %s: %w", ProcMdcmd, err)
	}

	logger.Debug("Emhttp: Wrote command to %s: %s", ProcMdcmd, strings.TrimSpace(command))
	return nil
}

// EmhttpdRequest sends an HTTP request to the emhttpd daemon via its Unix socket.
// It reads the CSRF token from var.ini and includes it in the request.
// The params map contains the command parameters (e.g., {"cmdStart": "Start"}).
func EmhttpdRequest(params map[string]string) error {
	// Read CSRF token from var.ini
	csrfToken, err := readCSRFToken()
	if err != nil {
		return fmt.Errorf("failed to read CSRF token: %w", err)
	}

	// Build query parameters
	values := url.Values{}
	values.Set("csrf_token", csrfToken)
	for k, v := range params {
		values.Set(k, v)
	}

	reqURL := fmt.Sprintf("http://localhost/update.htm?%s", values.Encode())

	resp, err := emhttpdClient.Get(reqURL)
	if err != nil {
		return fmt.Errorf("emhttpd socket request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Drain and discard response body
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("emhttpd returned status %d", resp.StatusCode)
	}

	logger.Debug("Emhttp: Socket request successful: %v", params)
	return nil
}

// readCSRFToken reads the CSRF token from VarIniPath.
// The token is stored as: csrf_token="HEXSTRING"
func readCSRFToken() (string, error) {
	return readCSRFTokenFrom(VarIniPath)
}

func readCSRFTokenFrom(path string) (string, error) {
	// #nosec G304 - path is a controlled var.ini path
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("failed to read var.ini: %w", err)
	}

	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(line, "csrf_token="); ok {
			token := strings.Trim(after, `"`)
			if token != "" {
				return token, nil
			}
		}
	}

	return "", errors.New("csrf_token not found in var.ini")
}

// ReadStartState reads the current array state from var.ini.
// Returns the value of mdState (e.g. "STARTED", "STOPPED") or an empty string if unavailable.
func ReadStartState() string {
	// #nosec G304 - VarIniPath is a controlled constant path
	data, err := os.ReadFile(VarIniPath)
	if err != nil {
		return ""
	}

	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(line, "mdState="); ok {
			state := strings.Trim(after, `"`)
			return state
		}
	}
	return ""
}

// IsArrayStopped reports whether the array is stopped, using the webGUI's rule:
// fsState is exactly "Stopped". mdState is not enough, because a stopped array
// can also report NEW_ARRAY, RECON_DISK, DISABLE_DISK or ERROR:* there. A STARTED
// md driver is never stopped, even if fsState lags behind. fsState is nil when
// var.ini has no such key; only then must mdState be STOPPED.
func IsArrayStopped(fsState *string, mdState string) bool {
	if fsState != nil {
		return *fsState == "Stopped" && mdState != "STARTED"
	}
	return mdState == "STOPPED"
}

// IsEmhttpdAvailable checks if the emhttpd socket is available.
func IsEmhttpdAvailable() bool {
	info, err := os.Stat(EmhttpdSocket)
	if err != nil {
		return false
	}
	return info.Mode().Type() == os.ModeSocket
}

// IsProcMdcmdAvailable checks if /proc/mdcmd is available for direct writes.
func IsProcMdcmdAvailable() bool {
	_, err := os.Stat(ProcMdcmd)
	return err == nil
}
