package lib

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestValidateHostOrIP(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
		errMsg  string
	}{
		// Valid hostnames
		{name: "simple hostname", input: "localhost", wantErr: false},
		{name: "hostname with hyphen", input: "my-server", wantErr: false},
		{name: "FQDN", input: "server.example.com", wantErr: false},
		{name: "multi-label FQDN", input: "a.b.c.example.org", wantErr: false},
		{name: "hostname with numbers", input: "server01", wantErr: false},
		{name: "single letter", input: "a", wantErr: false},
		// Valid IPs
		{name: "IPv4 loopback", input: "127.0.0.1", wantErr: false},
		{name: "IPv4 address", input: "192.168.1.100", wantErr: false},
		{name: "IPv6 loopback", input: "::1", wantErr: false},
		{name: "IPv6 full", input: "2001:db8::1", wantErr: false},
		// Invalid: empty
		{name: "empty string", input: "", wantErr: true, errMsg: "cannot be empty"},
		// Invalid: flag injection via leading hyphen
		{name: "leading hyphen", input: "-n", wantErr: true, errMsg: "must not start with a hyphen"},
		{name: "leading double hyphen", input: "--verbose", wantErr: true, errMsg: "must not start with a hyphen"},
		// Invalid: whitespace
		{name: "space only", input: " ", wantErr: true},
		{name: "embedded space", input: "my server", wantErr: true},
		{name: "tab character", input: "host\tname", wantErr: true},
		// Invalid: special / shell characters
		{name: "semicolon injection", input: "host;rm -rf /", wantErr: true},
		{name: "backtick injection", input: "host`cmd`", wantErr: true},
		{name: "dollar sign", input: "host$VAR", wantErr: true},
		{name: "ampersand", input: "host&cmd", wantErr: true},
		{name: "pipe", input: "host|cmd", wantErr: true},
		// Invalid: null byte
		{name: "null byte", input: "host\x00name", wantErr: true},
		// Invalid: length
		{name: "exceeds 253 chars", input: strings.Repeat("a", 254), wantErr: true, errMsg: "exceeds 253"},
		// Edge: labels ending with a hyphen are rejected by the RFC-1123 hostname regex.
		{name: "label ending hyphen", input: "host-", wantErr: true},
		// Edge: a trailing dot makes an otherwise valid label not match the regex.
		{name: "trailing dot", input: "host.", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateHostOrIP(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateHostOrIP(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
				t.Errorf("ValidateHostOrIP(%q) error = %q, want to contain %q", tt.input, err.Error(), tt.errMsg)
			}
		})
	}
}

func TestValidateRemoteShareSource(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
		errMsg  string
	}{
		// Valid SMB / NFS sources
		{name: "smb source", input: "//192.168.1.100/backup", wantErr: false},
		{name: "smb nested share", input: "//tower/media/movies", wantErr: false},
		{name: "smb hostname", input: "//nas.local/data", wantErr: false},
		{name: "nfs source", input: "192.168.1.50:/export/media", wantErr: false},
		{name: "nfs hostname", input: "nas:/srv/share", wantErr: false},
		{name: "smb share with space", input: "//server/Media Library", wantErr: false},
		// SMB hidden/admin shares legitimately contain '$' — must be accepted.
		{name: "smb hidden share", input: "//server/share$", wantErr: false},
		// Invalid: structure
		{name: "empty", input: "", wantErr: true, errMsg: "cannot be empty"},
		{name: "blank whitespace", input: "   ", wantErr: true, errMsg: "SMB"},
		{name: "smb missing share", input: "//server", wantErr: true, errMsg: "SMB"},
		{name: "smb empty share", input: "//server/", wantErr: true, errMsg: "SMB"},
		{name: "smb only slashes", input: "//", wantErr: true, errMsg: "SMB"},
		{name: "nfs missing export", input: ":/export", wantErr: true, errMsg: "NFS"},
		{name: "plain path", input: "/mnt/user/backup", wantErr: true, errMsg: "SMB"},
		{name: "bare hostname", input: "justahost", wantErr: true, errMsg: "SMB"},
		// Invalid: injection / traversal / control
		{name: "leading hyphen", input: "-rf", wantErr: true, errMsg: "must not start with a hyphen"},
		{name: "null byte", input: "//server/share\x00", wantErr: true, errMsg: "control characters"},
		{name: "newline", input: "//server/share\nrm", wantErr: true, errMsg: "control characters"},
		{name: "path traversal smb", input: "//server/../share", wantErr: true, errMsg: ".."},
		{name: "path traversal nfs", input: "nas:/../export", wantErr: true, errMsg: ".."},
		{name: "too long", input: "//s/" + strings.Repeat("a", 4096), wantErr: true, errMsg: "exceeds 4096"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRemoteShareSource(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateRemoteShareSource(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
				t.Errorf("ValidateRemoteShareSource(%q) error = %q, want to contain %q", tt.input, err.Error(), tt.errMsg)
			}
		})
	}
}

func TestValidateContainerID(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid short ID lowercase",
			id:      "bbb57ffa3c50",
			wantErr: false,
		},
		{
			name:    "valid short ID uppercase",
			id:      "BBB57FFA3C50",
			wantErr: false,
		},
		{
			name:    "valid full ID",
			id:      "bbb57ffa3c50a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6",
			wantErr: false,
		},
		{
			name:    "empty ID",
			id:      "",
			wantErr: true,
			errMsg:  "cannot be empty",
		},
		{
			name:    "too short",
			id:      "bbb57ffa3c5",
			wantErr: true,
			errMsg:  "invalid container ID format",
		},
		{
			name:    "too long (not 64)",
			id:      "bbb57ffa3c50a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f8a9b0c1d2e3f4a5b6c7",
			wantErr: true,
			errMsg:  "invalid container ID format",
		},
		{
			name:    "contains non-hex characters",
			id:      "bbb57ffa3cXY",
			wantErr: true,
			errMsg:  "invalid container ID format",
		},
		{
			name:    "contains special characters",
			id:      "bbb57ffa-3c50",
			wantErr: true,
			errMsg:  "invalid container ID format",
		},
		{
			name:    "SQL injection attempt",
			id:      "'; DROP TABLE--",
			wantErr: true,
			errMsg:  "invalid container ID format",
		},
		{
			name:    "command injection attempt",
			id:      "abc123; rm -rf /",
			wantErr: true,
			errMsg:  "invalid container ID format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateContainerID(tt.id)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateContainerID() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
				t.Errorf("ValidateContainerID() error = %v, want error containing %q", err, tt.errMsg)
			}
		})
	}
}

func TestValidateVMName(t *testing.T) {
	tests := []struct {
		name    string
		vmName  string
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid simple name",
			vmName:  "windows10",
			wantErr: false,
		},
		{
			name:    "valid name with hyphen",
			vmName:  "ubuntu-server",
			wantErr: false,
		},
		{
			name:    "valid name with underscore",
			vmName:  "debian_vm",
			wantErr: false,
		},
		{
			name:    "valid name with dot",
			vmName:  "vm.test",
			wantErr: false,
		},
		{
			name:    "valid complex name",
			vmName:  "prod-web-server_01.domain",
			wantErr: false,
		},
		{
			name:    "empty name",
			vmName:  "",
			wantErr: true,
			errMsg:  "cannot be empty",
		},
		{
			name:    "name too long",
			vmName:  strings.Repeat("a", 254),
			wantErr: true,
			errMsg:  "too long",
		},
		{
			name:    "starts with hyphen",
			vmName:  "-invalid",
			wantErr: true,
			errMsg:  "cannot start or end with hyphen",
		},
		{
			name:    "ends with hyphen",
			vmName:  "invalid-",
			wantErr: true,
			errMsg:  "cannot start or end with hyphen",
		},
		{
			name:    "starts with dot",
			vmName:  ".invalid",
			wantErr: true,
			errMsg:  "cannot start or end with dot",
		},
		{
			name:    "ends with dot",
			vmName:  "invalid.",
			wantErr: true,
			errMsg:  "cannot start or end with dot",
		},
		{
			name:    "contains spaces",
			vmName:  "valid name with spaces",
			wantErr: false,
			errMsg:  "",
		},
		{
			name:    "contains special characters",
			vmName:  "invalid@name",
			wantErr: true,
			errMsg:  "invalid VM name format",
		},
		{
			name:    "command injection attempt",
			vmName:  "vm; rm -rf /",
			wantErr: true,
			errMsg:  "invalid VM name format",
		},
		{
			name:    "path traversal attempt",
			vmName:  "../../../etc/passwd",
			wantErr: true,
			errMsg:  "invalid VM name format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateVMName(tt.vmName)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateVMName() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
				t.Errorf("ValidateVMName() error = %v, want error containing %q", err, tt.errMsg)
			}
		})
	}
}

func TestValidateDiskID(t *testing.T) {
	tests := []struct {
		name    string
		diskID  string
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid sda",
			diskID:  "sda",
			wantErr: false,
		},
		{
			name:    "valid sdb1",
			diskID:  "sdb1",
			wantErr: false,
		},
		{
			name:    "valid nvme0n1",
			diskID:  "nvme0n1",
			wantErr: false,
		},
		{
			name:    "valid nvme0n1p1",
			diskID:  "nvme0n1p1",
			wantErr: false,
		},
		{
			name:    "valid md0",
			diskID:  "md0",
			wantErr: false,
		},
		{
			name:    "valid loop0",
			diskID:  "loop0",
			wantErr: false,
		},
		{
			name:    "empty ID",
			diskID:  "",
			wantErr: true,
			errMsg:  "cannot be empty",
		},
		{
			name:    "invalid format",
			diskID:  "invalid",
			wantErr: true,
			errMsg:  "invalid disk ID format",
		},
		{
			name:    "command injection attempt",
			diskID:  "sda; rm -rf /",
			wantErr: true,
			errMsg:  "invalid disk ID format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateDiskID(tt.diskID)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateDiskID() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err != nil && tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
				t.Errorf("ValidateDiskID() error = %v, want error containing %q", err, tt.errMsg)
			}
		})
	}
}

func TestValidateShareName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid share name lowercase",
			input:   "appdata",
			wantErr: false,
		},
		{
			name:    "valid share name uppercase",
			input:   "MEDIA",
			wantErr: false,
		},
		{
			name:    "valid share name mixed case",
			input:   "MyShare",
			wantErr: false,
		},
		{
			name:    "valid share name with underscore",
			input:   "app_data",
			wantErr: false,
		},
		{
			name:    "valid share name with hyphen",
			input:   "app-data",
			wantErr: false,
		},
		{
			name:    "valid share name with numbers",
			input:   "share123",
			wantErr: false,
		},
		{
			name:    "empty share name",
			input:   "",
			wantErr: true,
			errMsg:  "cannot be empty",
		},
		{
			name:    "path traversal with ../",
			input:   "../etc/passwd",
			wantErr: true,
			errMsg:  "cannot contain parent directory references",
		},
		{
			name:    "path traversal with ..",
			input:   "..",
			wantErr: true,
			errMsg:  "cannot contain parent directory references",
		},
		{
			name:    "absolute path",
			input:   "/etc/passwd",
			wantErr: true,
			errMsg:  "cannot contain path separators",
		},
		{
			name:    "forward slash in name",
			input:   "app/data",
			wantErr: true,
			errMsg:  "cannot contain path separators",
		},
		{
			name:    "backslash in name",
			input:   "app\\data",
			wantErr: true,
			errMsg:  "cannot contain path separators",
		},
		{
			name:    "starts with hyphen",
			input:   "-appdata",
			wantErr: true,
			errMsg:  "cannot start or end with hyphen",
		},
		{
			name:    "ends with hyphen",
			input:   "appdata-",
			wantErr: true,
			errMsg:  "cannot start or end with hyphen",
		},
		{
			name:    "contains special characters",
			input:   "app@data",
			wantErr: true,
			errMsg:  "invalid share name format",
		},
		{
			name:    "contains spaces",
			input:   "app data",
			wantErr: true,
			errMsg:  "invalid share name format",
		},
		{
			name:    "too long (256 chars)",
			input:   strings.Repeat("a", 256),
			wantErr: true,
			errMsg:  "too long",
		},
		{
			name:    "max length (255 chars)",
			input:   strings.Repeat("a", 255),
			wantErr: false,
		},
		{
			name:    "SQL injection attempt",
			input:   "'; DROP TABLE shares--",
			wantErr: true,
			errMsg:  "invalid share name format",
		},
		{
			name:    "command injection attempt",
			input:   "share; rm -rf /",
			wantErr: true,
			errMsg:  "cannot contain path separators", // Contains "/" which is caught first
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateShareName(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateShareName() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
				t.Errorf("ValidateShareName() error = %v, expected to contain %q", err, tt.errMsg)
			}
		})
	}
}

func TestValidateNonEmpty(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		fieldName string
		wantErr   bool
	}{
		{
			name:      "valid non-empty",
			value:     "test",
			fieldName: "field",
			wantErr:   false,
		},
		{
			name:      "empty string",
			value:     "",
			fieldName: "field",
			wantErr:   true,
		},
		{
			name:      "whitespace only",
			value:     "   ",
			fieldName: "field",
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateNonEmpty(tt.value, tt.fieldName)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateNonEmpty() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidateMaxLength(t *testing.T) {
	tests := []struct {
		name      string
		value     string
		fieldName string
		maxLength int
		wantErr   bool
	}{
		{
			name:      "within limit",
			value:     "test",
			fieldName: "field",
			maxLength: 10,
			wantErr:   false,
		},
		{
			name:      "at limit",
			value:     "test",
			fieldName: "field",
			maxLength: 4,
			wantErr:   false,
		},
		{
			name:      "exceeds limit",
			value:     "test",
			fieldName: "field",
			maxLength: 3,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateMaxLength(tt.value, tt.fieldName, tt.maxLength)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateMaxLength() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidateUserScriptName(t *testing.T) {
	tests := []struct {
		name    string
		script  string
		wantErr bool
		errMsg  string
	}{
		{
			name:    "valid simple name",
			script:  "my_script",
			wantErr: false,
		},
		{
			name:    "valid name with hyphen",
			script:  "my-script",
			wantErr: false,
		},
		{
			name:    "valid name with underscore",
			script:  "my_script_v2",
			wantErr: false,
		},
		{
			name:    "valid name with dot",
			script:  "backup.sh",
			wantErr: false,
		},
		{
			name:    "valid alphanumeric",
			script:  "script123",
			wantErr: false,
		},
		{
			name:    "empty name",
			script:  "",
			wantErr: true,
			errMsg:  "cannot be empty",
		},
		{
			name:    "too long",
			script:  strings.Repeat("a", 256),
			wantErr: true,
			errMsg:  "too long",
		},
		{
			name:    "path traversal with ../",
			script:  "../etc/passwd",
			wantErr: true,
			errMsg:  "cannot contain parent directory references",
		},
		{
			name:    "path traversal with ..",
			script:  "script..evil",
			wantErr: true,
			errMsg:  "cannot contain parent directory references",
		},
		{
			name:    "forward slash",
			script:  "path/to/script",
			wantErr: true,
			errMsg:  "cannot contain path separators",
		},
		{
			name:    "backslash",
			script:  "path\\to\\script",
			wantErr: true,
			errMsg:  "cannot contain path separators",
		},
		{
			name:    "starts with hyphen",
			script:  "-script",
			wantErr: true,
			errMsg:  "cannot start or end with hyphen",
		},
		{
			name:    "ends with hyphen",
			script:  "script-",
			wantErr: true,
			errMsg:  "cannot start or end with hyphen",
		},
		{
			name:    "starts with dot",
			script:  ".hidden",
			wantErr: true,
			errMsg:  "cannot start or end with dot",
		},
		{
			name:    "ends with dot",
			script:  "script.",
			wantErr: true,
			errMsg:  "cannot start or end with dot",
		},
		{
			name:    "contains spaces",
			script:  "my script",
			wantErr: true,
			errMsg:  "invalid user script name format",
		},
		{
			name:    "command injection attempt",
			script:  "script;rm -rf",
			wantErr: true,
			errMsg:  "invalid user script name format",
		},
		{
			name:    "SQL injection attempt",
			script:  "script' OR '1'='1",
			wantErr: true,
			errMsg:  "invalid user script name format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateUserScriptName(tt.script)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateUserScriptName() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && tt.errMsg != "" && err != nil {
				if !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("ValidateUserScriptName() error = %v, want error containing %q", err, tt.errMsg)
				}
			}
		})
	}
}

func TestValidateFanTempSource(t *testing.T) {
	tests := []struct {
		name    string
		src     dto.FanTempSource
		wantErr bool
	}{
		{"hwmon ok", dto.FanTempSource{Type: dto.FanTempSourceHwmon, SensorPath: "/sys/class/hwmon/hwmon0/temp1_input"}, false},
		{"drives ok", dto.FanTempSource{Type: dto.FanTempSourceDrives, DriveIDs: []string{"disk1"}, FallbackSensorPath: "/sys/class/hwmon/hwmon0/temp1_input"}, false},
		{"bad type", dto.FanTempSource{Type: "bogus"}, true},
		{"drives empty list", dto.FanTempSource{Type: dto.FanTempSourceDrives}, true},
		{"path traversal", dto.FanTempSource{Type: dto.FanTempSourceHwmon, SensorPath: "/sys/class/hwmon/../../etc/passwd"}, true},
		{"path outside hwmon", dto.FanTempSource{Type: dto.FanTempSourceHwmon, SensorPath: "/etc/passwd"}, true},
		{"bad fallback path", dto.FanTempSource{Type: dto.FanTempSourceDrives, DriveIDs: []string{"disk1"}, FallbackSensorPath: "/etc/shadow"}, true},
		{"path too long", dto.FanTempSource{Type: dto.FanTempSourceHwmon, SensorPath: "/sys/class/hwmon/" + strings.Repeat("a", 5000)}, true},
		{"null byte in path", dto.FanTempSource{Type: dto.FanTempSourceHwmon, SensorPath: "/sys/class/hwmon/hwmon0/temp1_input\x00"}, true},
		{"non-input hwmon path", dto.FanTempSource{Type: dto.FanTempSourceHwmon, SensorPath: "/sys/class/hwmon/hwmon0/name"}, true},
		{"empty drive id", dto.FanTempSource{Type: dto.FanTempSourceDrives, DriveIDs: []string{"disk1", ""}}, true},
		{"drive id with slash", dto.FanTempSource{Type: dto.FanTempSourceDrives, DriveIDs: []string{"../etc"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateFanTempSource(tt.src)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateFanTempSource(%+v) err=%v wantErr=%v", tt.src, err, tt.wantErr)
			}
		})
	}
}

func TestValidateLogFilename(t *testing.T) {
	tests := []struct {
		name     string
		filename string
		wantErr  bool
	}{
		{
			name:     "valid simple filename",
			filename: "syslog",
			wantErr:  false,
		},
		{
			name:     "valid filename with extension",
			filename: "app.log",
			wantErr:  false,
		},
		{
			name:     "valid plugin log path",
			filename: "plugin/my-plugin.log",
			wantErr:  false,
		},
		{
			name:     "valid nested path",
			filename: "logs/2024/01/app.log",
			wantErr:  false,
		},
		{
			name:     "empty filename",
			filename: "",
			wantErr:  true,
		},
		{
			name:     "too long",
			filename: strings.Repeat("a", 256),
			wantErr:  true,
		},
		{
			name:     "path traversal with ../",
			filename: "../etc/passwd",
			wantErr:  true,
		},
		{
			name:     "path traversal with ..",
			filename: "logs/../etc/passwd",
			wantErr:  true,
		},
		{
			name:     "backslash",
			filename: "path\\to\\file",
			wantErr:  true,
		},
		{
			name:     "absolute path",
			filename: "/var/log/syslog",
			wantErr:  true,
		},
		{
			name:     "null byte injection",
			filename: "file\x00.log",
			wantErr:  true,
		},
		{
			name:     "valid with numbers",
			filename: "log123.txt",
			wantErr:  false,
		},
		{
			name:     "valid with hyphen",
			filename: "my-log-file.log",
			wantErr:  false,
		},
		{
			name:     "valid with underscore",
			filename: "my_log_file.log",
			wantErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateLogFilename(tt.filename)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateLogFilename(%q) error = %v, wantErr %v", tt.filename, err, tt.wantErr)
			}
		})
	}
}

func TestValidateBindAddress(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
		errMsg  string
	}{
		// Unspecified addresses always pass (bind to all interfaces).
		{name: "IPv4 unspecified", input: "0.0.0.0", wantErr: false},
		{name: "IPv6 unspecified", input: "::", wantErr: false},
		// Loopback is rejected: integrations must be able to reach the agent.
		{name: "IPv4 loopback", input: "127.0.0.1", wantErr: true, errMsg: "loopback"},
		{name: "IPv4 loopback range", input: "127.0.0.53", wantErr: true, errMsg: "loopback"},
		{name: "IPv6 loopback", input: "::1", wantErr: true, errMsg: "loopback"},
		// Not an IP at all.
		{name: "empty string", input: "", wantErr: true, errMsg: "must be an IP address"},
		{name: "hostname", input: "myserver.local", wantErr: true, errMsg: "must be an IP address"},
		{name: "garbage", input: "not-an-ip", wantErr: true, errMsg: "must be an IP address"},
		{name: "flag injection", input: "-flag", wantErr: true, errMsg: "must be an IP address"},
		{name: "ip with port", input: "192.168.1.1:8043", wantErr: true, errMsg: "must be an IP address"},
		// Valid IP but never assigned locally (TEST-NET-1, RFC 5737).
		{name: "non-local IP", input: "192.0.2.55", wantErr: true, errMsg: "not assigned to any local interface"},
		// Security cases: malformed input must never pass.
		{name: "null byte", input: "127.0.0.1\x00", wantErr: true, errMsg: "must be an IP address"},
		{name: "excessively long input", input: strings.Repeat("1", 1000), wantErr: true, errMsg: "must be an IP address"},
		{name: "IPv4-mapped IPv6 loopback", input: "::ffff:127.0.0.1", wantErr: true, errMsg: "loopback"},
	}

	// Positive case: a real local non-loopback IP must validate. Discovered
	// dynamically because interface addresses differ per machine.
	t.Run("valid local non-loopback IP", func(t *testing.T) {
		ifaceAddrs, err := net.InterfaceAddrs()
		if err != nil {
			t.Skipf("cannot enumerate interfaces: %v", err)
		}
		for _, a := range ifaceAddrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP.IsLoopback() || ipNet.IP.IsUnspecified() {
				continue
			}
			if err := ValidateBindAddress(ipNet.IP.String()); err != nil {
				t.Errorf("ValidateBindAddress(%q) = %v, want nil", ipNet.IP, err)
			}
			return
		}
		t.Skip("no non-loopback local IP found")
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateBindAddress(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateBindAddress(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" && err != nil && !strings.Contains(err.Error(), tt.errMsg) {
				t.Errorf("ValidateBindAddress(%q) error = %q, want it to contain %q", tt.input, err, tt.errMsg)
			}
		})
	}
}

func TestValidateNotificationImportance(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "alert", input: "alert"},
		{name: "warning", input: "warning"},
		{name: "normal (stock informational level)", input: "normal"},
		{name: "info (agent equivalent)", input: "info"},
		{name: "unknown level", input: "debug", wantErr: true},
		{name: "empty", input: "", wantErr: true},
		{name: "wrong case", input: "Alert", wantErr: true},
		{name: "not trimmed", input: " normal ", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateNotificationImportance(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateNotificationImportance(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
				return
			}
			if tt.wantErr && !strings.Contains(err.Error(), "invalid importance level") {
				t.Errorf("ValidateNotificationImportance(%q) error = %q, want it to contain %q", tt.input, err, "invalid importance level")
			}
		})
	}
}

func TestNormalizeNotificationImportance(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "normal maps to info", input: "normal", want: "info"},
		{name: "info stays info", input: "info", want: "info"},
		{name: "warning stays warning", input: "warning", want: "warning"},
		{name: "alert stays alert", input: "alert", want: "alert"},
		{name: "trimmed and lowercased normal", input: "  Normal  ", want: "info"},
		{name: "empty stays empty", input: "", want: ""},
		{name: "unknown lowercased", input: "DEBUG", want: "debug"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeNotificationImportance(tt.input); got != tt.want {
				t.Errorf("NormalizeNotificationImportance(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestValidateMCPConnectSecret(t *testing.T) {
	tests := []struct {
		name    string
		secret  string
		wantErr bool
	}{
		{name: "empty secret is valid (disabled)", secret: "", wantErr: false},
		{name: "valid 64-char hex secret", secret: strings.Repeat("a1b2", 16), wantErr: false},
		{name: "valid URL-safe base64-like secret", secret: "mcp_secret-0123456789_ABCDEFGHIJKLMNOPQRSTUVWXYZ", wantErr: false},
		{name: "too short (<32 chars)", secret: "short_secret_123", wantErr: true},
		{name: "too long (>256 chars)", secret: strings.Repeat("a", 257), wantErr: true},
		{name: "leading/trailing whitespace", secret: " " + strings.Repeat("a", 32), wantErr: true},
		{name: "contains slash (path traversal)", secret: strings.Repeat("a", 16) + "/" + strings.Repeat("b", 16), wantErr: true},
		{name: "contains query char", secret: strings.Repeat("a", 16) + "?" + strings.Repeat("b", 16), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateMCPConnectSecret(tt.secret); (err != nil) != tt.wantErr {
				t.Errorf("ValidateMCPConnectSecret(%q) error = %v, wantErr %v", tt.secret, err, tt.wantErr)
			}
		})
	}
}

func TestValidatePluginInstallURL(t *testing.T) {
	tests := []struct {
		name    string
		rawURL  string
		wantErr bool
	}{
		{name: "valid github raw plg", rawURL: "https://raw.githubusercontent.com/org/repo/main/my-plugin.plg", wantErr: false},
		{name: "valid uppercase PLG suffix", rawURL: "https://example.com/plugins/Tool.PLG", wantErr: false},
		{name: "valid with port", rawURL: "https://plugins.example.com:8443/v1/my_plugin.plg", wantErr: false},
		{name: "valid public IPv4 literal", rawURL: "https://93.184.216.34/my-plugin.plg", wantErr: false},
		{name: "query string ref rejected", rawURL: "https://plugins.example.com:8443/v1/my_plugin.plg?ref=main", wantErr: true},
		{name: "query string protected basename bypass rejected", rawURL: "https://example.com/safe.plg?x=/unraid-management-agent.plg", wantErr: true},
		{name: "fragment basename bypass rejected", rawURL: "https://example.com/safe.plg#/existing.plg", wantErr: true},
		{name: "fragment rejected", rawURL: "https://example.com/safe.plg#frag", wantErr: true},
		{name: "bare query mark rejected", rawURL: "https://example.com/safe.plg?", wantErr: true},
		{name: "bare fragment hash rejected", rawURL: "https://example.com/safe.plg#", wantErr: true},
		{name: "empty URL", rawURL: "", wantErr: true},
		{name: "too long URL", rawURL: "https://example.com/" + strings.Repeat("a", 2040) + ".plg", wantErr: true},
		{name: "http scheme rejected", rawURL: "http://example.com/my-plugin.plg", wantErr: true},
		{name: "file scheme rejected", rawURL: "file:///boot/config/plugins/my-plugin.plg", wantErr: true},
		{name: "missing host", rawURL: "https:///my-plugin.plg", wantErr: true},
		{name: "non-plg extension", rawURL: "https://example.com/my-plugin.sh", wantErr: true},
		{name: "empty basename before .plg", rawURL: "https://example.com/.plg", wantErr: true},
		{name: "leading hyphen filename", rawURL: "https://example.com/-evil.plg", wantErr: true},
		{name: "embedded user credentials", rawURL: "https://user:pass@example.com/my-plugin.plg", wantErr: true}, // pragma: allowlist secret
		{name: "embedded username only", rawURL: "https://user@example.com/my-plugin.plg", wantErr: true},
		{name: "embedded whitespace", rawURL: "https://example.com/my plugin.plg", wantErr: true},
		{name: "embedded newline control char", rawURL: "https://example.com/my-plugin.plg\n", wantErr: true},
		{name: "embedded null byte", rawURL: "https://example.com/my-plugin\x00.plg", wantErr: true},
		{name: "path traversal segment", rawURL: "https://example.com/plugins/../secret.plg", wantErr: true},
		{name: "percent encoded traversal", rawURL: "https://example.com/plugins/%2e%2e/secret.plg", wantErr: true},
		{name: "backslash in path", rawURL: `https://example.com/plugins\my-plugin.plg`, wantErr: true},
		{name: "localhost rejected", rawURL: "https://localhost/my-plugin.plg", wantErr: true},
		{name: "subdomain of localhost rejected", rawURL: "https://api.localhost/my-plugin.plg", wantErr: true},
		{name: "localhost with trailing dot rejected", rawURL: "https://localhost./my-plugin.plg", wantErr: true},
		{name: "ipv4 loopback rejected", rawURL: "https://127.0.0.1/my-plugin.plg", wantErr: true},
		{name: "ipv4 loopback alternate rejected", rawURL: "https://127.0.1.5/my-plugin.plg", wantErr: true},
		{name: "ipv6 loopback rejected", rawURL: "https://[::1]/my-plugin.plg", wantErr: true},
		{name: "ipv4 link-local metadata rejected", rawURL: "https://169.254.169.254/latest.plg", wantErr: true},
		{name: "ipv6 link-local rejected", rawURL: "https://[fe80::1]/my-plugin.plg", wantErr: true},
		{name: "ipv4-mapped ipv6 loopback rejected", rawURL: "https://[::ffff:127.0.0.1]/my-plugin.plg", wantErr: true},
		{name: "ipv4-mapped ipv6 link-local rejected", rawURL: "https://[::ffff:169.254.169.254]/my-plugin.plg", wantErr: true},
		{name: "unspecified ipv4 rejected", rawURL: "https://0.0.0.0/my-plugin.plg", wantErr: true},
		{name: "this-network ipv4 0.0.0.0/8 rejected", rawURL: "https://0.1.2.3/test.plg", wantErr: true},
		{name: "ipv4-mapped ipv6 0.0.0.0/8 rejected", rawURL: "https://[::ffff:0.1.2.3]/test.plg", wantErr: true},
		{name: "unspecified ipv6 rejected", rawURL: "https://[::]/my-plugin.plg", wantErr: true},
		{name: "multicast rejected", rawURL: "https://224.0.0.1/my-plugin.plg", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePluginInstallURL(tt.rawURL)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidatePluginInstallURL(%q) error = %v, wantErr %v", tt.rawURL, err, tt.wantErr)
			}
		})
	}
}

func TestValidatePluginInstallHostIPs(t *testing.T) {
	ctx := t.Context()

	t.Run("public IP resolution succeeds", func(t *testing.T) {
		lookup := func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		}
		if err := ValidatePluginInstallHostIPs(ctx, "https://example.com/my-plugin.plg", lookup); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("dns rebinding to loopback rejected", func(t *testing.T) {
		lookup := func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("127.0.0.1")}, nil
		}
		if err := ValidatePluginInstallHostIPs(ctx, "https://rebind.example.com/my-plugin.plg", lookup); err == nil {
			t.Fatal("expected DNS rebinding to loopback to be rejected")
		}
	})

	t.Run("dns rebinding to link-local rejected", func(t *testing.T) {
		lookup := func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("169.254.169.254")}, nil
		}
		if err := ValidatePluginInstallHostIPs(ctx, "https://meta.example.com/my-plugin.plg", lookup); err == nil {
			t.Fatal("expected DNS rebinding to link-local to be rejected")
		}
	})

	t.Run("dns rebinding to 0.0.0.0/8 rejected", func(t *testing.T) {
		lookup := func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("0.1.2.3")}, nil
		}
		if err := ValidatePluginInstallHostIPs(ctx, "https://zero.example.com/my-plugin.plg", lookup); err == nil {
			t.Fatal("expected DNS rebinding to 0.0.0.0/8 to be rejected")
		}
	})

	t.Run("dns lookup failure returns error", func(t *testing.T) {
		lookup := func(_ context.Context, _ string) ([]net.IP, error) {
			return nil, errors.New("no such host")
		}
		if err := ValidatePluginInstallHostIPs(ctx, "https://missing.example.invalid/my-plugin.plg", lookup); err == nil {
			t.Fatal("expected DNS lookup error to fail validation")
		}
	})

	t.Run("literal public IP skips dns lookup", func(t *testing.T) {
		called := false
		lookup := func(_ context.Context, _ string) ([]net.IP, error) {
			called = true
			return nil, errors.New("should not be called")
		}
		if err := ValidatePluginInstallHostIPs(ctx, "https://93.184.216.34/my-plugin.plg", lookup); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if called {
			t.Fatal("DNS lookup should not be called for literal IP")
		}
	})
}

func TestValidatePluginInstallIP(t *testing.T) {
	tests := []struct {
		name    string
		addr    netip.Addr
		wantErr bool
	}{
		{name: "public IPv4", addr: netip.MustParseAddr("93.184.216.34"), wantErr: false},
		{name: "public IPv6", addr: netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"), wantErr: false},
		{name: "invalid zero addr", addr: netip.Addr{}, wantErr: true},
		{name: "IPv4 loopback", addr: netip.MustParseAddr("127.0.0.1"), wantErr: true},
		{name: "IPv6 loopback", addr: netip.MustParseAddr("::1"), wantErr: true},
		{name: "0.0.0.0/8", addr: netip.MustParseAddr("0.1.2.3"), wantErr: true},
		{name: "unspecified IPv4", addr: netip.MustParseAddr("0.0.0.0"), wantErr: true},
		{name: "unspecified IPv6", addr: netip.MustParseAddr("::"), wantErr: true},
		{name: "IPv4 link-local", addr: netip.MustParseAddr("169.254.169.254"), wantErr: true},
		{name: "IPv6 link-local", addr: netip.MustParseAddr("fe80::1"), wantErr: true},
		{name: "IPv6 link-local with zone", addr: netip.MustParseAddr("fe80::1%eth0"), wantErr: true},
		{name: "IPv4 multicast", addr: netip.MustParseAddr("224.0.0.1"), wantErr: true},
		{name: "IPv6 multicast", addr: netip.MustParseAddr("ff02::1"), wantErr: true},
		{name: "IPv4-mapped IPv6 loopback", addr: netip.MustParseAddr("::ffff:127.0.0.1"), wantErr: true},
		{name: "IPv4-mapped IPv6 0.0.0.0/8", addr: netip.MustParseAddr("::ffff:0.1.2.3"), wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidatePluginInstallIP(tt.addr); (err != nil) != tt.wantErr {
				t.Errorf("ValidatePluginInstallIP(%q) error = %v, wantErr %v", tt.addr, err, tt.wantErr)
			}
		})
	}
}

func TestValidatePluginTargetName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "simple stem", input: "community.applications", wantErr: false},
		{name: "plg filename", input: "fix.common.problems.plg", wantErr: false},
		{name: "manifest name with spaces", input: "Community Applications", wantErr: false},
		{name: "hyphens and underscores", input: "unassigned_devices-plus", wantErr: false},
		{name: "empty", input: "", wantErr: true},
		{name: "whitespace only", input: "   ", wantErr: true},
		{name: "too long", input: strings.Repeat("a", 256), wantErr: true},
		{name: "path traversal", input: "../etc/passwd", wantErr: true},
		{name: "double dot anywhere", input: "foo..bar", wantErr: true},
		{name: "forward slash", input: "dir/plugin.plg", wantErr: true},
		{name: "backslash", input: `dir\plugin.plg`, wantErr: true},
		{name: "null byte", input: "plugin\x00.plg", wantErr: true},
		{name: "leading hyphen flag injection", input: "-f", wantErr: true},
		{name: "leading dot", input: ".hidden.plg", wantErr: true},
		{name: "newline control char", input: "plugin\n.plg", wantErr: true},
		{name: "shell metachar semicolon", input: "plugin;id", wantErr: true},
		{name: "shell metachar pipe", input: "plugin|cat", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidatePluginTargetName(tt.input); (err != nil) != tt.wantErr {
				t.Errorf("ValidatePluginTargetName(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
		})
	}
}

func TestIsProtectedPluginName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{name: "unraid-management-agent", want: true},
		{name: "unraid-management-agent.plg", want: true},
		{name: "UNRAID-MANAGEMENT-AGENT.PLG", want: true},
		{name: "unRAIDServer", want: true},
		{name: "unRAIDServer.plg", want: true},
		{name: "unraidserver-", want: true},
		{name: "unRAIDServer-.plg", want: true},
		{name: "dynamix", want: true},
		{name: "dynamix.plg", want: true},
		{name: "DYNAMIX.PLG", want: true},
		{name: "dynamix.system.temp", want: false},
		{name: "dynamix.system.temp.plg", want: false},
		{name: "community.applications.plg", want: false},
		{name: "fix.common.problems", want: false},
		{name: "", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsProtectedPluginName(tt.name); got != tt.want {
				t.Errorf("IsProtectedPluginName(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestIsLocalDockerHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{"", true},
		{"   ", true},
		{"unix:///var/run/docker.sock", true},
		{"UNIX:///tmp/docker.sock", true},
		{"tcp://192.168.1.10:2375", false},
		{"http://127.0.0.1:2375", false},
		{"https://192.168.1.10:2376", false},
		{"ssh://root@unraid.local", false},
	}
	for _, tt := range tests {
		if got := IsLocalDockerHost(tt.host); got != tt.want {
			t.Errorf("IsLocalDockerHost(%q) = %v, want %v", tt.host, got, tt.want)
		}
	}
}

func TestValidateTimezone(t *testing.T) {
	tests := []struct {
		name    string
		tz      string
		wantErr bool
	}{
		// Valid cases
		{name: "UTC", tz: "UTC", wantErr: false},
		{name: "America/New_York", tz: "America/New_York", wantErr: false},
		{name: "nested IANA zone", tz: "America/Argentina/Buenos_Aires", wantErr: false},
		{name: "Etc GMT plus", tz: "Etc/GMT+5", wantErr: false},
		{name: "Etc GMT minus", tz: "Etc/GMT-10", wantErr: false},
		{name: "hyphenated zone", tz: "America/Port-au-Prince", wantErr: false},
		{name: "max length 128", tz: strings.Repeat("a", MaxTimezoneLength), wantErr: false},

		// Invalid and security cases
		{name: "empty", tz: "", wantErr: true},
		{name: "exceeds max length", tz: strings.Repeat("a", MaxTimezoneLength+1), wantErr: true},
		{name: "Local exact", tz: "Local", wantErr: true},
		{name: "local lowercase", tz: "local", wantErr: true},
		{name: "custom exact", tz: "custom", wantErr: true},
		{name: "CUSTOM uppercase", tz: "CUSTOM", wantErr: true},
		{name: "leading slash", tz: "/UTC", wantErr: true},
		{name: "trailing slash", tz: "UTC/", wantErr: true},
		{name: "double slash", tz: "America//New_York", wantErr: true},
		{name: "parent traversal", tz: "../etc/passwd", wantErr: true},
		{name: "interior traversal", tz: "America/../UTC", wantErr: true},
		{name: "single dot", tz: ".", wantErr: true},
		{name: "leading dot slash", tz: "./UTC", wantErr: true},
		{name: "interior dot segment", tz: "America/./New_York", wantErr: true},
		{name: "dot-prefixed segment", tz: "America/.New_York", wantErr: true},
		{name: "trailing space", tz: "America/New_York ", wantErr: true},
		{name: "leading space", tz: " UTC", wantErr: true},
		{name: "interior space", tz: "America/New York", wantErr: true},
		{name: "tab whitespace", tz: "America/\tNew_York", wantErr: true},
		{name: "null byte", tz: "UTC\x00", wantErr: true},
		{name: "newline CRLF injection", tz: "UTC\r\nUSE_SSH=no", wantErr: true},
		{name: "DEL control char", tz: "UTC\x7f", wantErr: true},
		{name: "double quote", tz: `America/"New_York"`, wantErr: true},
		{name: "single quote", tz: `America/'New_York'`, wantErr: true},
		{name: "backslash", tz: `America\New_York`, wantErr: true},
		{name: "shell semicolon", tz: "UTC;id", wantErr: true},
		{name: "shell pipe", tz: "UTC|cat", wantErr: true},
		{name: "shell subshell", tz: "UTC$(id)", wantErr: true},
		{name: "shell backtick", tz: "UTC`id`", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateTimezone(tt.tz)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateTimezone(%q) error = %v, wantErr %v", tt.tz, err, tt.wantErr)
			}
		})
	}
}

func TestValidateNTPServer(t *testing.T) {
	tests := []struct {
		name    string
		server  string
		wantErr bool
	}{
		// Valid cases
		{name: "standard hostname", server: "pool.ntp.org", wantErr: false},
		{name: "numbered pool", server: "0.us.pool.ntp.org", wantErr: false},
		{name: "hyphenated label", server: "ntp-1.internal.lan", wantErr: false},
		{name: "single label host", server: "ntpserver", wantErr: false},
		{name: "IPv4 address", server: "192.168.1.1", wantErr: false},
		{name: "IPv6 address", server: "2001:4860:4860::8888", wantErr: false},
		{name: "IPv6 loopback", server: "::1", wantErr: false},
		{name: "max length 40 chars", server: strings.Repeat("a", 36) + ".com", wantErr: false},

		// Invalid and security cases
		{name: "empty", server: "", wantErr: true},
		{name: "exceeds 40 chars", server: strings.Repeat("a", 37) + ".com", wantErr: true},
		{name: "leading space", server: " pool.ntp.org", wantErr: true},
		{name: "trailing space", server: "pool.ntp.org ", wantErr: true},
		{name: "interior space", server: "bad host.com", wantErr: true},
		{name: "tab char", server: "pool.ntp.org\t", wantErr: true},
		{name: "newline injection", server: "pool.ntp.org\nUSE_SSH=no", wantErr: true},
		{name: "CRLF injection", server: "pool.ntp.org\r\nUSE_SSH=no", wantErr: true},
		{name: "null byte", server: "pool.ntp.org\x00", wantErr: true},
		{name: "DEL control char", server: "pool.ntp.org\x7f", wantErr: true},
		{name: "double quote", server: `"pool.ntp.org"`, wantErr: true},
		{name: "single quote", server: `'pool.ntp.org'`, wantErr: true},
		{name: "backslash", server: `pool\ntp.org`, wantErr: true},
		{name: "shell semicolon", server: "pool.ntp.org;id", wantErr: true},
		{name: "shell pipe", server: "pool.ntp.org|cat", wantErr: true},
		{name: "shell dollar", server: "$(id).ntp.org", wantErr: true},
		{name: "non-ASCII character", server: "tîme.ntp.org", wantErr: true},
		{name: "IPv6 zone identifier", server: "fe80::1%eth0", wantErr: true},
		{name: "malformed IPv4", server: "999.999.999.999", wantErr: true},
		{name: "all-numeric label", server: "12345", wantErr: true},
		{name: "all-numeric final label", server: "ntp.12345", wantErr: true},
		{name: "leading dot", server: ".pool.ntp.org", wantErr: true},
		{name: "trailing dot", server: "pool.ntp.org.", wantErr: true},
		{name: "empty label", server: "pool..ntp.org", wantErr: true},
		{name: "leading hyphen", server: "-pool.ntp.org", wantErr: true},
		{name: "trailing hyphen", server: "pool-.ntp.org", wantErr: true},
		{name: "underscore in hostname", server: "pool_1.ntp.org", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateNTPServer(tt.server)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateNTPServer(%q) error = %v, wantErr %v", tt.server, err, tt.wantErr)
			}
		})
	}
}

func TestValidateManualDateTime(t *testing.T) {
	tests := []struct {
		name    string
		ts      string
		wantErr bool
	}{
		// Valid cases
		{name: "standard timestamp", ts: "2026-04-12 10:30:45", wantErr: false},
		{name: "leap day 2024", ts: "2024-02-29 23:59:59", wantErr: false},
		{name: "century leap day 2000", ts: "2000-02-29 00:00:00", wantErr: false},
		{name: "year start", ts: "2026-01-01 00:00:00", wantErr: false},

		// Invalid cases
		{name: "empty", ts: "", wantErr: true},
		{name: "ISO-8601 format", ts: "2026-04-12T10:30:45Z", wantErr: true},
		{name: "non-leap year Feb 29", ts: "2026-02-29 12:00:00", wantErr: true},
		{name: "century non-leap 1900 Feb 29", ts: "1900-02-29 12:00:00", wantErr: true},
		{name: "Feb 30", ts: "2026-02-30 10:00:00", wantErr: true},
		{name: "April 31", ts: "2026-04-31 10:00:00", wantErr: true},
		{name: "month 13", ts: "2026-13-01 10:00:00", wantErr: true},
		{name: "month 00", ts: "2026-00-01 10:00:00", wantErr: true},
		{name: "hour 24", ts: "2026-04-12 24:00:00", wantErr: true},
		{name: "minute 60", ts: "2026-04-12 10:60:00", wantErr: true},
		{name: "second 60", ts: "2026-04-12 10:00:60", wantErr: true},
		{name: "single digit month", ts: "2026-4-12 10:00:00", wantErr: true},
		{name: "trailing space", ts: "2026-04-12 10:00:00 ", wantErr: true},
		{name: "leading space", ts: " 2026-04-12 10:00:00", wantErr: true},
		{name: "newline injection", ts: "2026-04-12 10:00:00\n", wantErr: true},
		{name: "null byte injection", ts: "2026-04-12 10:00:00\x00", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := ValidateManualDateTime(tt.ts)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateManualDateTime(%q) error = %v, wantErr %v", tt.ts, err, tt.wantErr)
			}
			if !tt.wantErr && parsed.Format(ManualDateTimeLayout) != tt.ts {
				t.Errorf("parsed.Format() = %q, want %q", parsed.Format(ManualDateTimeLayout), tt.ts)
			}
		})
	}
}

func TestValidatePort(t *testing.T) {
	tests := []struct {
		name    string
		port    int
		wantErr bool
	}{
		{name: "min port 1", port: 1, wantErr: false},
		{name: "ssh port 22", port: 22, wantErr: false},
		{name: "http port 80", port: 80, wantErr: false},
		{name: "agent port 8043", port: 8043, wantErr: false},
		{name: "max port 65535", port: 65535, wantErr: false},
		{name: "zero port", port: 0, wantErr: true},
		{name: "negative port", port: -1, wantErr: true},
		{name: "large negative port", port: -65535, wantErr: true},
		{name: "port 65536", port: 65536, wantErr: true},
		{name: "port 100000", port: 100000, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePort(tt.port)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidatePort(%d) error = %v, wantErr %v", tt.port, err, tt.wantErr)
			}
		})
	}
}

func TestValidateArraySlotName(t *testing.T) {
	tests := []struct {
		name    string
		slot    string
		wantErr bool
	}{
		// Valid canonical slots
		{name: "data slot", slot: "disk1", wantErr: false},
		{name: "double digit data slot", slot: "disk28", wantErr: false},
		{name: "parity slot", slot: "parity", wantErr: false},
		{name: "parity2 slot", slot: "parity2", wantErr: false},
		{name: "underscore and hyphen", slot: "cache_pool-1", wantErr: false},
		{name: "max length 64", slot: strings.Repeat("a", MaxArraySlotNameLength), wantErr: false},

		// Invalid slots (security and bounds)
		{name: "empty", slot: "", wantErr: true},
		{name: "whitespace only", slot: "   ", wantErr: true},
		{name: "embedded space", slot: "disk 1", wantErr: true},
		{name: "overlong 65", slot: strings.Repeat("a", MaxArraySlotNameLength+1), wantErr: true},
		{name: "path traversal parent", slot: "../disk1", wantErr: true},
		{name: "double dot", slot: "..", wantErr: true},
		{name: "forward slash", slot: "disk1/evil", wantErr: true},
		{name: "backslash", slot: `disk1\evil`, wantErr: true},
		{name: "null byte", slot: "disk1\x00", wantErr: true},
		{name: "newline injection", slot: "disk1\n", wantErr: true},
		{name: "command injection semicolon", slot: "disk1;rm -rf /", wantErr: true},
		{name: "command injection subshell", slot: "$(id)", wantErr: true},
		{name: "command injection backtick", slot: "`id`", wantErr: true},
		{name: "dot character", slot: "disk.1", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateArraySlotName(tt.slot)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateArraySlotName(%q) error = %v, wantErr %v", tt.slot, err, tt.wantErr)
			}
		})
	}
}

func TestValidateArraySlotDiskID(t *testing.T) {
	tests := []struct {
		name    string
		diskID  string
		wantErr bool
	}{
		// Valid real-world Unraid devs.ini disk IDs
		{name: "wdc sata id", diskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1", wantErr: false},
		{name: "seagate sas id", diskID: "ST16000NM001G_ZHZ12345", wantErr: false},
		{name: "nvme with dot", diskID: "SPCC_M.2_PCIe_SSD_A240910N4M051200021", wantErr: false},
		{name: "max length 256", diskID: strings.Repeat("X", MaxArraySlotDiskIDLength), wantErr: false},

		// Invalid disk IDs (security and bounds)
		{name: "empty", diskID: "", wantErr: true},
		{name: "blank spaces", diskID: "   ", wantErr: true},
		{name: "leading whitespace", diskID: " WDC_WD120EFBX-68B0EN0_ASSIGN1", wantErr: true},
		{name: "trailing whitespace", diskID: "WDC_WD120EFBX-68B0EN0_ASSIGN1 ", wantErr: true},
		{name: "overlong 257", diskID: strings.Repeat("X", MaxArraySlotDiskIDLength+1), wantErr: true},
		{name: "path traversal", diskID: "../WDC_WD120", wantErr: true},
		{name: "double dot embedded", diskID: "WDC..WD120", wantErr: true},
		{name: "forward slash", diskID: "/dev/sdb", wantErr: true},
		{name: "backslash", diskID: `WDC\WD120`, wantErr: true},
		{name: "null byte", diskID: "WDC_WD120\x00", wantErr: true},
		{name: "newline", diskID: "WDC_WD120\n", wantErr: true},
		{name: "carriage return", diskID: "WDC_WD120\r", wantErr: true},
		{name: "tab control char", diskID: "WDC\tWD120", wantErr: true},
		{name: "del control char", diskID: "WDC_WD120\x7f", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateArraySlotDiskID(tt.diskID)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateArraySlotDiskID(%q) error = %v, wantErr %v", tt.diskID, err, tt.wantErr)
			}
		})
	}
}

func TestValidateFlashBackupCompressionLevel(t *testing.T) {
	tests := []struct {
		name    string
		level   int
		wantErr bool
		errMsg  string
	}{
		{name: "min store level 0", level: 0, wantErr: false},
		{name: "fast level 1", level: 1, wantErr: false},
		{name: "default level 6", level: 6, wantErr: false},
		{name: "max level 9", level: 9, wantErr: false},
		{name: "negative -1", level: -1, wantErr: true, errMsg: "between 0 and 9"},
		{name: "negative -100", level: -100, wantErr: true, errMsg: "between 0 and 9"},
		{name: "above max 10", level: 10, wantErr: true, errMsg: "between 0 and 9"},
		{name: "far above max 99", level: 99, wantErr: true, errMsg: "between 0 and 9"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateFlashBackupCompressionLevel(tt.level)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateFlashBackupCompressionLevel(%d) error = %v, wantErr %v", tt.level, err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
				t.Errorf("ValidateFlashBackupCompressionLevel(%d) error = %q, want substring %q", tt.level, err.Error(), tt.errMsg)
			}
		})
	}
}

func TestValidateFlashBackupDestinationPath(t *testing.T) {
	tests := []struct {
		name      string
		rawDest   string
		mountRoot string
		wantErr   bool
		errMsg    string
	}{
		// Valid paths
		{name: "valid user share", rawDest: "/mnt/user/backups/flash", mountRoot: "/mnt", wantErr: false},
		{name: "valid cache share with spaces", rawDest: "/mnt/cache/My Backups/flash_2026", mountRoot: "/mnt", wantErr: false},
		{name: "valid double dots inside filename", rawDest: "/mnt/user/archive..old/flash", mountRoot: "/mnt", wantErr: false},
		{name: "valid with empty mountRoot hint", rawDest: "/mnt/disks/usb-backup", mountRoot: "", wantErr: false},

		// Invalid: empty / whitespace
		{name: "empty path", rawDest: "", mountRoot: "/mnt", wantErr: true, errMsg: "destination_dir is required"},
		{name: "whitespace only", rawDest: "   \t  ", mountRoot: "/mnt", wantErr: true, errMsg: "destination_dir is required"},

		// Invalid: null byte and control characters / command injection
		{name: "null byte injection", rawDest: "/mnt/user/backups\x00", mountRoot: "/mnt", wantErr: true, errMsg: "null byte"},
		{name: "null byte with shell command", rawDest: "/mnt/user/backups\x00; rm -rf /", mountRoot: "/mnt", wantErr: true, errMsg: "null byte"},
		{name: "newline command injection", rawDest: "/mnt/user/backups\nrm -rf /", mountRoot: "/mnt", wantErr: true, errMsg: "control characters"},
		{name: "carriage return injection", rawDest: "/mnt/user/backups\r;id", mountRoot: "/mnt", wantErr: true, errMsg: "control characters"},
		{name: "tab control char", rawDest: "/mnt/user/backups\tdir", mountRoot: "/mnt", wantErr: true, errMsg: "control characters"},
		{name: "del control char", rawDest: "/mnt/user/backups\x7f", mountRoot: "/mnt", wantErr: true, errMsg: "control characters"},

		// Invalid: relative paths & relative command-injection payloads
		{name: "relative path with mountRoot", rawDest: "user/backups", mountRoot: "/mnt", wantErr: true, errMsg: "must be an absolute path under /mnt/"},
		{name: "relative path without mountRoot", rawDest: "user/backups", mountRoot: "", wantErr: true, errMsg: "must be an absolute path"},
		{name: "command injection semicolon", rawDest: "; rm -rf /", mountRoot: "/mnt", wantErr: true, errMsg: "must be an absolute path"},
		{name: "command injection subshell", rawDest: "$(id)", mountRoot: "/mnt", wantErr: true, errMsg: "must be an absolute path"},
		{name: "command injection backtick", rawDest: "`whoami`", mountRoot: "/mnt", wantErr: true, errMsg: "must be an absolute path"},

		// Invalid: path traversal (CWE-22)
		{name: "traversal out of mnt", rawDest: "/mnt/../etc", mountRoot: "/mnt", wantErr: true, errMsg: "path traversal segments"},
		{name: "traversal nested", rawDest: "/mnt/user/../user/backups", mountRoot: "/mnt", wantErr: true, errMsg: "path traversal segments"},
		{name: "trailing traversal", rawDest: "/mnt/user/..", mountRoot: "/mnt", wantErr: true, errMsg: "path traversal segments"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateFlashBackupDestinationPath(tt.rawDest, tt.mountRoot)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateFlashBackupDestinationPath(%q, %q) error = %v, wantErr %v", tt.rawDest, tt.mountRoot, err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
				t.Errorf("ValidateFlashBackupDestinationPath(%q, %q) error = %q, want substring %q", tt.rawDest, tt.mountRoot, err.Error(), tt.errMsg)
			}
		})
	}
}
