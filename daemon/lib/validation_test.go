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
