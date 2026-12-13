package lib

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

// maxTLSPathLen caps TLS file paths defensively. Filesystem paths are well under
// this on Unraid; the cap exists only to reject absurd input early.
const maxTLSPathLen = 4096

var (
	// Docker container IDs are either 12 or 64 hexadecimal characters
	containerIDShortRegex = regexp.MustCompile(`^[a-f0-9]{12}$`)
	containerIDFullRegex  = regexp.MustCompile(`^[a-f0-9]{64}$`)

	// VM names: alphanumeric, spaces, hyphens, underscores, dots (max 253 chars)
	// Based on common VM naming practices (allows spaces for user-friendly names)
	vmNameRegex = regexp.MustCompile(`^[a-zA-Z0-9 _.-]{1,253}$`)

	// Disk IDs: common Linux disk naming patterns
	// Examples: sda, sdb1, nvme0n1, nvme0n1p1, md0, loop0
	diskIDRegex = regexp.MustCompile(`^(sd[a-z]|nvme[0-9]+n[0-9]+|md[0-9]+|loop[0-9]+)(p?[0-9]+)?$`)

	// Share names: alphanumeric, hyphens, underscores (max 255 chars)
	// Must not contain path separators or parent directory references
	shareNameRegex = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,255}$`)

	// User script names: alphanumeric, hyphens, underscores, dots (max 255 chars)
	// Must not contain path separators or parent directory references
	userScriptNameRegex = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,255}$`)

	// Container references: either hex IDs (12/64 chars) or names (alphanumeric, hyphens, underscores, dots, slashes)
	containerNameRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

	// Service names: lowercase alphanumeric and hyphens
	serviceNameRegex = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

	// Snapshot names: alphanumeric, hyphens, underscores, dots (max 255 chars)
	snapshotNameRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

	// Fan IDs: alphanumeric, underscores, hyphens (max 100 chars)
	// e.g. "hwmon0_fan1", "it8721_fan2", "ipmi_fan3"
	fanIDRegex = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,99}$`)

	// hwmon temperature inputs look like /sys/class/hwmon/hwmon0/temp1_input
	hwmonSensorPathRegex = regexp.MustCompile(`^/sys/class/hwmon/hwmon[0-9]+/temp[0-9]+_input$`)
)

// ValidateContainerID validates a Docker container ID format
// Accepts both short (12 chars) and full (64 chars) hexadecimal IDs
func ValidateContainerID(id string) error {
	if id == "" {
		return errors.New("container ID cannot be empty")
	}

	// Convert to lowercase for validation
	id = strings.ToLower(id)

	// Check if it matches either short or full format
	if containerIDShortRegex.MatchString(id) || containerIDFullRegex.MatchString(id) {
		return nil
	}

	return errors.New("invalid container ID format: must be 12 or 64 hexadecimal characters")
}

// ValidateVMName validates a virtual machine name
// Allows alphanumeric characters, spaces, hyphens, underscores, and dots
// Maximum length: 253 characters (DNS hostname limit)
func ValidateVMName(name string) error {
	if name == "" {
		return errors.New("VM name cannot be empty")
	}

	if len(name) > 253 {
		return fmt.Errorf("VM name too long: maximum 253 characters, got %d", len(name))
	}

	if !vmNameRegex.MatchString(name) {
		return errors.New("invalid VM name format: must contain only alphanumeric characters, spaces, hyphens, underscores, and dots")
	}

	// Additional checks for common issues
	if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return errors.New("invalid VM name: cannot start or end with hyphen")
	}

	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") {
		return errors.New("invalid VM name: cannot start or end with dot")
	}

	return nil
}

// ValidateDiskID validates a disk identifier
// Supports common Linux disk naming patterns
func ValidateDiskID(id string) error {
	if id == "" {
		return errors.New("disk ID cannot be empty")
	}

	if !diskIDRegex.MatchString(id) {
		return errors.New("invalid disk ID format: must match Linux disk naming pattern (e.g., sda, nvme0n1, md0)")
	}

	return nil
}

// ValidateShareName validates an Unraid share name
// Prevents path traversal attacks by ensuring the name contains only safe characters
// and does not contain path separators or parent directory references
func ValidateShareName(name string) error {
	if name == "" {
		return errors.New("share name cannot be empty")
	}

	if len(name) > 255 {
		return fmt.Errorf("share name too long: maximum 255 characters, got %d", len(name))
	}

	// Check for parent directory references first (more specific check)
	if strings.Contains(name, "..") {
		return errors.New("invalid share name: cannot contain parent directory references")
	}

	// Check for path separators
	if strings.Contains(name, "/") || strings.Contains(name, "\\") {
		return errors.New("invalid share name: cannot contain path separators")
	}

	// Check for null bytes (CWE-158)
	if strings.Contains(name, "\x00") {
		return errors.New("invalid share name: cannot contain null bytes")
	}

	// Validate against regex pattern (alphanumeric, hyphens, underscores only)
	if !shareNameRegex.MatchString(name) {
		return errors.New("invalid share name format: must contain only alphanumeric characters, hyphens, and underscores")
	}

	// Additional checks for common issues
	if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return errors.New("invalid share name: cannot start or end with hyphen")
	}

	return nil
}

// ValidateNonEmpty validates that a string is not empty or whitespace-only
func ValidateNonEmpty(value, fieldName string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s cannot be empty", fieldName)
	}
	return nil
}

// ValidateMaxLength validates that a string does not exceed maximum length
func ValidateMaxLength(value, fieldName string, maxLength int) error {
	if len(value) > maxLength {
		return fmt.Errorf("%s too long: maximum %d characters, got %d", fieldName, maxLength, len(value))
	}
	return nil
}

// ValidateUserScriptName validates a user script name
// Prevents path traversal attacks by ensuring the name contains only safe characters
// and does not contain path separators or parent directory references
func ValidateUserScriptName(name string) error {
	if name == "" {
		return errors.New("user script name cannot be empty")
	}

	if len(name) > 255 {
		return fmt.Errorf("user script name too long: maximum 255 characters, got %d", len(name))
	}

	// Check for parent directory references first (more specific check)
	if strings.Contains(name, "..") {
		return errors.New("invalid user script name: cannot contain parent directory references")
	}

	// Check for path separators
	if strings.Contains(name, "/") || strings.Contains(name, "\\") {
		return errors.New("invalid user script name: cannot contain path separators")
	}

	// Check for absolute paths
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return errors.New("invalid user script name: cannot be an absolute path")
	}

	// Check for null bytes (CWE-158)
	if strings.Contains(name, "\x00") {
		return errors.New("invalid user script name: cannot contain null bytes")
	}

	// Validate against regex pattern (alphanumeric, hyphens, underscores, dots only)
	if !userScriptNameRegex.MatchString(name) {
		return errors.New("invalid user script name format: must contain only alphanumeric characters, hyphens, underscores, and dots")
	}

	// Additional checks for common issues
	if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return errors.New("invalid user script name: cannot start or end with hyphen")
	}

	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") {
		return errors.New("invalid user script name: cannot start or end with dot")
	}

	return nil
}

const (
	// MaxUserScriptArgCount caps the number of positional arguments passed to a user script.
	MaxUserScriptArgCount = 64
	// MaxUserScriptArgBytes caps the byte length of any single user script argument.
	MaxUserScriptArgBytes = 4096
	// MaxUserScriptTotalArgsBytes caps the total bytes across all positional arguments.
	MaxUserScriptTotalArgsBytes = 32768
)

// ValidateUserScriptArgs validates optional ordered positional arguments for
// user script execution without shell interpolation.
func ValidateUserScriptArgs(args []string) error {
	if len(args) > MaxUserScriptArgCount {
		return fmt.Errorf("too many user script arguments: %d exceeds maximum %d", len(args), MaxUserScriptArgCount)
	}

	totalBytes := 0
	for i, arg := range args {
		if len(arg) > MaxUserScriptArgBytes {
			return fmt.Errorf("user script argument[%d] too long: %d bytes exceeds maximum %d", i, len(arg), MaxUserScriptArgBytes)
		}
		if strings.ContainsRune(arg, '\x00') {
			return fmt.Errorf("user script argument[%d] cannot contain null bytes", i)
		}
		if !utf8.ValidString(arg) {
			return fmt.Errorf("user script argument[%d] must be valid UTF-8", i)
		}
		totalBytes += len(arg)
		if totalBytes > MaxUserScriptTotalArgsBytes {
			return fmt.Errorf("total user script argument bytes exceed maximum %d", MaxUserScriptTotalArgsBytes)
		}
	}

	return nil
}

// ValidateLogFilename validates a log filename
// Prevents path traversal attacks (CWE-22) by ensuring the filename contains only safe characters
// and does not contain path separators or parent directory references
func ValidateLogFilename(name string) error {
	if name == "" {
		return errors.New("log filename cannot be empty")
	}

	if len(name) > 255 {
		return errors.New("log filename too long: maximum 255 characters")
	}

	// Check for parent directory references (CWE-22 path traversal)
	if strings.Contains(name, "..") {
		return errors.New("invalid log filename: cannot contain parent directory references")
	}

	// Check for path separators (only allow forward slashes for plugin log paths like "plugin/file.log")
	if strings.Contains(name, "\\") {
		return errors.New("invalid log filename: cannot contain backslashes")
	}

	// Check for absolute paths
	if strings.HasPrefix(name, "/") {
		return errors.New("invalid log filename: cannot be an absolute path")
	}

	// Check for null bytes (CWE-158)
	if strings.Contains(name, "\x00") {
		return errors.New("invalid log filename: cannot contain null bytes")
	}

	return nil
}

// ValidateContainerRef validates a Docker container reference (ID or name).
// Accepts both short/full hex IDs and container names.
func ValidateContainerRef(ref string) error {
	if ref == "" {
		return errors.New("container reference cannot be empty")
	}

	if len(ref) > 255 {
		return errors.New("container reference too long: maximum 255 characters")
	}

	// Check for path traversal and injection
	if strings.Contains(ref, "..") || strings.Contains(ref, "/") || strings.Contains(ref, "\\") {
		return errors.New("invalid container reference: cannot contain path separators or directory traversal")
	}

	if strings.Contains(ref, "\x00") {
		return errors.New("invalid container reference: cannot contain null bytes")
	}

	// Accept hex IDs (12 or 64 chars)
	refLower := strings.ToLower(ref)
	if containerIDShortRegex.MatchString(refLower) || containerIDFullRegex.MatchString(refLower) {
		return nil
	}

	// Accept container names
	if containerNameRegex.MatchString(ref) {
		return nil
	}

	return errors.New("invalid container reference: must be a 12/64 hex ID or a valid container name")
}

// ValidateDockerNetworkRef validates a Docker network reference (12/64 hex ID or network name).
func ValidateDockerNetworkRef(ref string) error {
	if ref == "" {
		return errors.New("network reference cannot be empty")
	}

	if len(ref) > 128 {
		return errors.New("network reference too long: maximum 128 characters")
	}

	if strings.Contains(ref, "..") || strings.Contains(ref, "/") || strings.Contains(ref, "\\") {
		return errors.New("invalid network reference: cannot contain path separators or directory traversal")
	}

	if strings.Contains(ref, "\x00") || strings.ContainsAny(ref, " \t\r\n") {
		return errors.New("invalid network reference: cannot contain null bytes or whitespace")
	}

	refLower := strings.ToLower(ref)
	if containerIDShortRegex.MatchString(refLower) || containerIDFullRegex.MatchString(refLower) {
		return nil
	}

	if containerNameRegex.MatchString(ref) {
		return nil
	}

	return errors.New("invalid network reference: must be a 12/64 hex ID or a valid Docker network name")
}

// ValidateServiceName validates an Unraid service name.
func ValidateServiceName(name string) error {
	if name == "" {
		return errors.New("service name cannot be empty")
	}

	nameLower := strings.ToLower(name)
	if !serviceNameRegex.MatchString(nameLower) {
		return errors.New("invalid service name format: must be lowercase alphanumeric with hyphens")
	}

	return nil
}

// ValidateSnapshotName validates a VM snapshot name.
func ValidateSnapshotName(name string) error {
	if name == "" {
		return errors.New("snapshot name cannot be empty")
	}

	if strings.Contains(name, "..") || strings.Contains(name, "/") || strings.Contains(name, "\\") {
		return errors.New("invalid snapshot name: cannot contain path separators or directory traversal")
	}

	// Check for null bytes (CWE-158)
	if strings.Contains(name, "\x00") {
		return errors.New("invalid snapshot name: cannot contain null bytes")
	}

	if !snapshotNameRegex.MatchString(name) {
		return errors.New("invalid snapshot name format: must start with alphanumeric and contain only alphanumeric, hyphens, underscores, and dots")
	}

	return nil
}

// ValidateFanID validates a fan device identifier.
func ValidateFanID(id string) error {
	if id == "" {
		return errors.New("fan ID cannot be empty")
	}

	if strings.Contains(id, "..") || strings.Contains(id, "/") || strings.Contains(id, "\\") {
		return errors.New("invalid fan ID: cannot contain path separators or directory traversal")
	}

	if strings.Contains(id, "\x00") {
		return errors.New("invalid fan ID: cannot contain null bytes")
	}

	if !fanIDRegex.MatchString(id) {
		return errors.New("invalid fan ID format: must start with alphanumeric and contain only alphanumeric, hyphens, and underscores (max 100)")
	}

	return nil
}

// ValidatePWMPercent validates a PWM percentage value (0-100).
func ValidatePWMPercent(pct int) error {
	if pct < 0 || pct > 100 {
		return fmt.Errorf("PWM percent must be between 0 and 100, got %d", pct)
	}
	return nil
}

// ValidateFanControlMode validates a fan control mode string.
func ValidateFanControlMode(mode string) error {
	switch mode {
	case "automatic", "manual":
		return nil
	default:
		return fmt.Errorf("invalid fan control mode %q: must be 'automatic' or 'manual'", mode)
	}
}

// ValidateCPUGovernor validates a CPU scaling governor name against the set of
// governors actually supported by the running kernel.
func ValidateCPUGovernor(governor string) error {
	if governor == "" {
		return errors.New("governor cannot be empty")
	}

	available, err := ReadAvailableGovernors()
	if err != nil {
		return fmt.Errorf("cannot determine available governors: %w", err)
	}

	for _, g := range available {
		if g == governor {
			return nil
		}
	}
	return fmt.Errorf("invalid governor %q: available governors are %v", governor, available)
}

// hostnameRegex allows RFC-952/1123 hostnames: labels of alphanumerics and hyphens
// separated by dots, each label at most 63 chars, total at most 253 chars.
var hostnameRegex = regexp.MustCompile(`^(?i)[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// ValidateHostOrIP validates that a string is a valid hostname or IP address.
// It rejects empty strings, strings starting with '-' (flag injection), and
// values that are not valid IPs or RFC-1123 hostnames.
func ValidateHostOrIP(host string) error {
	if host == "" {
		return errors.New("host cannot be empty")
	}
	if strings.HasPrefix(host, "-") {
		return fmt.Errorf("invalid host %q: must not start with a hyphen", host)
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	if len(host) > 253 {
		return fmt.Errorf("invalid host %q: exceeds 253 characters", host)
	}
	if !hostnameRegex.MatchString(host) {
		return fmt.Errorf("invalid host %q: must be a valid hostname or IP address", host)
	}
	return nil
}

// ValidateBindAddress validates an IP address for the HTTP server to bind to.
// The address must parse as an IP and either be unspecified (0.0.0.0 / ::) or
// be assigned to a local interface, so a typo or stale address is caught
// before the listener fails with a less obvious error. Loopback addresses are
// rejected: integrations (e.g. Home Assistant) must be able to reach the
// agent over the network.
func ValidateBindAddress(addr string) error {
	ip := net.ParseIP(addr)
	if ip == nil {
		return fmt.Errorf("invalid bind address %q: must be an IP address", addr)
	}
	if ip.IsUnspecified() {
		return nil
	}
	if ip.IsLoopback() {
		return fmt.Errorf("bind address %q is a loopback address: integrations must be able to reach the agent (use a LAN IP, or leave empty for all interfaces)", addr)
	}
	ifaceAddrs, err := net.InterfaceAddrs()
	if err != nil {
		// Cannot enumerate interfaces — accept the address and let the
		// listener surface any bind error.
		return nil
	}
	for _, a := range ifaceAddrs {
		if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.Equal(ip) {
			return nil
		}
	}
	return fmt.Errorf("bind address %q is not assigned to any local interface", addr)
}

// ValidateAPIToken validates the optional bearer token used for HTTP
// authentication. An empty token is valid and means authentication is disabled.
//
// A non-empty token is rejected when it is whitespace-only, carries leading or
// trailing whitespace, or contains control characters. Each would otherwise
// fail confusingly rather than loudly: the middleware trims the configured
// token, so a whitespace-only value would silently disable authentication on a
// server the operator believes is protected and a padded value would silently
// authenticate a different credential than the one configured, and a control
// character cannot appear in an HTTP header value, so no client could ever
// present a matching credential.
func ValidateAPIToken(token string) error {
	if token == "" {
		return nil
	}
	if strings.TrimSpace(token) == "" {
		return errors.New("api token is whitespace-only (leave it empty to disable authentication)")
	}
	if strings.TrimSpace(token) != token {
		return errors.New("api token has leading or trailing whitespace (the server trims it, so the effective token would not be the one configured)")
	}
	for _, r := range token {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("api token contains a control character (0x%02x)", r)
		}
	}
	return nil
}

// mcpConnectSecretRegex allows URL-safe base64/hex/slug characters only so the
// secret can be embedded in a single URL path segment (/mcp/<secret>) without
// percent-encoding, query-string ambiguity, or path traversal.
var mcpConnectSecretRegex = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ValidateMCPConnectSecret validates the optional MCP connect secret used for
// the /mcp/<secret> onboarding URL. An empty secret is valid and means the
// secret-path connect URL is disabled. When non-empty, the secret must be
// 32 to 256 characters long and contain only URL-safe characters ([A-Za-z0-9_-]).
func ValidateMCPConnectSecret(secret string) error {
	if secret == "" {
		return nil
	}
	if strings.TrimSpace(secret) != secret {
		return errors.New("mcp connect secret has leading or trailing whitespace")
	}
	if len(secret) < 32 {
		return fmt.Errorf("mcp connect secret must be at least 32 characters long (got %d)", len(secret))
	}
	if len(secret) > 256 {
		return fmt.Errorf("mcp connect secret exceeds maximum length of 256 characters (got %d)", len(secret))
	}
	if !mcpConnectSecretRegex.MatchString(secret) {
		return errors.New("mcp connect secret must contain only URL-safe alphanumeric characters, hyphens, and underscores ([A-Za-z0-9_-])")
	}
	return nil
}

// ValidateTLSConfig validates the optional HTTPS certificate/key configuration.
// TLS is treated as enabled only when both paths are supplied; supplying just
// one is a misconfiguration. Each path is checked defensively and the pair must
// form a loadable X.509 key pair, so a bad cert is caught before the listener
// starts. An empty pair (TLS disabled) is valid and returns nil.
func ValidateTLSConfig(certFile, keyFile string) error {
	if certFile == "" && keyFile == "" {
		return nil // TLS disabled — plain HTTP
	}
	if certFile == "" || keyFile == "" {
		return errors.New("TLS requires both a certificate and a key file (set tls_cert_file and tls_key_file together)")
	}
	if err := validateTLSPath(certFile, "TLS certificate file"); err != nil {
		return err
	}
	if err := validateTLSPath(keyFile, "TLS key file"); err != nil {
		return err
	}
	if _, err := tls.LoadX509KeyPair(certFile, keyFile); err != nil {
		return fmt.Errorf("loading TLS key pair: %w", err)
	}
	return nil
}

// validateTLSPath applies the standard path guard sequence used across the
// validators: non-empty, length cap, null-byte (CWE-158), path traversal
// (CWE-22), and an absolute-path requirement.
func validateTLSPath(path, field string) error {
	if path == "" {
		return fmt.Errorf("%s cannot be empty", field)
	}
	if len(path) > maxTLSPathLen {
		return fmt.Errorf("%s exceeds maximum length of %d characters", field, maxTLSPathLen)
	}
	if strings.ContainsRune(path, 0) {
		return fmt.Errorf("%s cannot contain null bytes", field) // CWE-158
	}
	// Reject a literal ".." path segment (CWE-22) without rejecting legitimate
	// names that merely contain dots, e.g. /boot/certs/archive..old/cert.pem.
	for _, seg := range strings.Split(filepath.ToSlash(path), "/") {
		if seg == ".." {
			return fmt.Errorf("%s cannot contain path traversal sequences", field) // CWE-22
		}
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s must be an absolute path", field)
	}
	return nil
}

// ValidateFanTempSource validates a fan curve temperature source.
func ValidateFanTempSource(src dto.FanTempSource) error {
	switch src.Type {
	case dto.FanTempSourceHwmon:
		if err := validateHwmonSensorPath(src.SensorPath); err != nil {
			return err
		}
	case dto.FanTempSourceDrives:
		if len(src.DriveIDs) == 0 {
			return errors.New("drives source requires at least one drive ID")
		}
		for i, driveID := range src.DriveIDs {
			id := strings.TrimSpace(driveID)
			if id == "" {
				return fmt.Errorf("drive_ids[%d] cannot be empty", i)
			}
			if strings.Contains(id, "..") || strings.Contains(id, "/") || strings.Contains(id, "\\") || strings.Contains(id, "\x00") {
				return fmt.Errorf("invalid drive_ids[%d]: %q", i, driveID)
			}
		}
	default:
		return fmt.Errorf("invalid temperature source type: %q", src.Type)
	}
	// Fallback is optional, but if set it must be a valid hwmon path.
	if src.FallbackSensorPath != "" {
		if err := validateHwmonSensorPath(src.FallbackSensorPath); err != nil {
			return err
		}
	}
	return nil
}

// validateHwmonSensorPath ensures a sysfs path is under /sys/class/hwmon and
// free of directory traversal.
// This is a string-level guard: symlinks are resolved by the kernel at open
// time, so callers must still open the path with appropriate (read-only) access.
func validateHwmonSensorPath(path string) error {
	if path == "" {
		return errors.New("hwmon sensor path cannot be empty")
	}
	if len(path) > 4096 {
		return errors.New("hwmon sensor path too long")
	}
	if strings.Contains(path, "..") || strings.Contains(path, "\x00") {
		return errors.New("invalid hwmon sensor path: traversal or null byte")
	}
	if !hwmonSensorPathRegex.MatchString(path) {
		return errors.New("hwmon sensor path must match /sys/class/hwmon/hwmonN/tempM_input")
	}
	return nil
}

// ValidateRemoteShareSource validates an Unassigned Devices remote-share source
// identifier as accepted by the rc.unassigned mount/umount commands. Valid forms
// are SMB ("//server/share") and NFS ("server:/export"). The value is passed to
// the mount script as a separate argument (never through a shell), so the checks
// here guard against malformed input and flag injection rather than shell
// metacharacters.
func ValidateRemoteShareSource(source string) error {
	if source == "" {
		return errors.New("remote share source cannot be empty")
	}
	if len(source) > 4096 {
		return fmt.Errorf("invalid remote share source: exceeds 4096 characters")
	}
	if strings.ContainsAny(source, "\x00\n\r") {
		return errors.New("invalid remote share source: must not contain control characters")
	}
	if strings.HasPrefix(source, "-") {
		return fmt.Errorf("invalid remote share source %q: must not start with a hyphen", source)
	}
	// Reject path-traversal segments. Note: shell metacharacters are NOT
	// rejected here because the source is always passed to the mount script as a
	// discrete exec argument (never via a shell), and characters such as '$' are
	// legitimate in SMB share names (e.g. hidden "share$").
	if strings.Contains(source, "..") {
		return fmt.Errorf("invalid remote share source %q: must not contain '..'", source)
	}

	switch {
	case strings.HasPrefix(source, "//"):
		// SMB: //server/share — both server and share must be present.
		rest := strings.TrimPrefix(source, "//")
		server, share, ok := strings.Cut(rest, "/")
		if !ok || server == "" || share == "" {
			return fmt.Errorf("invalid SMB remote share source %q: expected //server/share", source)
		}
	case strings.Contains(source, ":/"):
		// NFS: server:/export — both server and a rooted export must be present.
		server, export, _ := strings.Cut(source, ":/")
		if server == "" || export == "" {
			return fmt.Errorf("invalid NFS remote share source %q: expected server:/export", source)
		}
	default:
		return fmt.Errorf("invalid remote share source %q: must be an SMB (//server/share) or NFS (server:/export) source", source)
	}
	return nil
}

// ValidateNotificationImportance validates an Unraid notification importance
// level. "normal" is the stock notify script's own level for informational
// notifications (and what the alert dispatcher sends for info-severity events);
// "info" is the agent's own equivalent, and remains the REST default.
func ValidateNotificationImportance(importance string) error {
	switch importance {
	case "alert", "warning", "normal", "info":
		return nil
	default:
		return fmt.Errorf("invalid importance level: %s (must be alert, warning, normal, or info)", importance)
	}
}

// ValidateToolPolicyValue validates that a policy string is one of the supported values:
// "default", "hidden", "read_only", "allow", "ask".
// Delegates to domain.ValidateToolPolicyValue as the canonical source of truth.
func ValidateToolPolicyValue(val string) error {
	return domain.ValidateToolPolicyValue(val)
}

// Maximum lengths for process-list query filters.
const (
	MaxProcessFilterLen = 512
	MaxProcessUserLen   = 128
)

// ValidateProcessQuery validates server-side filtering, sorting, and pagination
// inputs for process listing endpoints and MCP tools.
func ValidateProcessQuery(sortBy, name, command, user string, pid *int, offset, limit int) error {
	if offset < 0 {
		return fmt.Errorf("offset must be non-negative, got %d", offset)
	}
	if limit < 0 {
		return fmt.Errorf("limit must be non-negative, got %d", limit)
	}
	if pid != nil && *pid <= 0 {
		return fmt.Errorf("pid must be a positive integer, got %d", *pid)
	}
	if err := ValidateMaxLength(name, "name", MaxProcessFilterLen); err != nil {
		return err
	}
	if err := ValidateMaxLength(command, "command", MaxProcessFilterLen); err != nil {
		return err
	}
	if err := ValidateMaxLength(user, "user", MaxProcessUserLen); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(sortBy)) {
	case "", "cpu", "memory", "pid", "name":
		return nil
	default:
		return fmt.Errorf("invalid sort_by %q: must be cpu, memory, pid, or name", sortBy)
	}
}
