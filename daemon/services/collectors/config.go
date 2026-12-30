package collectors

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// errShareConfigNotFound means a share has no .cfg file, so Unraid's
// defaults apply to it.
var errShareConfigNotFound = errors.New("share config not found")

// ConfigCollector collects configuration data
type ConfigCollector struct {
	// bootConfigDir overrides the Unraid boot config directory. Empty means
	// the production default (/boot/config); tests point it at a fixture dir.
	bootConfigDir string
	// chmodFn overrides (*os.File).Chmod in tests to simulate FAT32 errors.
	chmodFn func(*os.File, os.FileMode) error
	// syncFileFn overrides (*os.File).Sync in tests to verify chmod/sync ordering.
	syncFileFn func(*os.File) error
	// syncDirFn overrides parent directory fsync in tests to simulate unsupported filesystems.
	syncDirFn func(string) error
}

// NewConfigCollector creates a new config collector
func NewConfigCollector() *ConfigCollector {
	return &ConfigCollector{}
}

// NewConfigCollectorWithDir creates a config collector rooted at dir instead of
// the production /boot/config directory. An empty dir falls back to /boot/config.
func NewConfigCollectorWithDir(dir string) *ConfigCollector {
	return &ConfigCollector{bootConfigDir: dir}
}

// bootConfigPath resolves a file under the boot config directory, honouring an
// override set by tests and defaulting to /boot/config in production.
func (c *ConfigCollector) bootConfigPath(name string) string {
	dir := c.bootConfigDir
	if dir == "" {
		dir = "/boot/config"
	}
	return filepath.Join(dir, name)
}

// GetShareConfig reads share configuration from /boot/config/shares/{name}.cfg
func (c *ConfigCollector) GetShareConfig(shareName string) (*dto.ShareConfig, error) {
	// Validate share name to prevent path traversal
	if err := validateShareName(shareName); err != nil {
		return nil, err
	}

	configPath := c.bootConfigPath(filepath.Join("shares", shareName+".cfg"))
	logger.Debug("Config: Reading share config from %s", configPath)

	// #nosec G304 - Path is validated by validateShareName() to prevent path traversal
	file, err := os.Open(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", errShareConfigNotFound, shareName)
		}
		return nil, fmt.Errorf("failed to open share config: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			logger.Debug("Error closing share config file: %v", err)
		}
	}()

	config := &dto.ShareConfig{
		Name:      shareName,
		Timestamp: time.Now(),
	}

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		value := strings.Trim(strings.TrimSpace(parts[1]), `"`)

		switch key {
		case "shareComment":
			config.Comment = value
		case "shareAllocator":
			config.Allocator = value
		case "shareFloor":
			config.Floor = value
		case "shareSplitLevel":
			config.SplitLevel = value
		case "shareInclude":
			if value != "" {
				config.IncludeDisks = strings.Split(value, ",")
			}
		case "shareExclude":
			if value != "" {
				config.ExcludeDisks = strings.Split(value, ",")
			}
		case "shareUseCache":
			config.UseCache = value
		case "shareExport":
			config.Export = value
		case "shareExportNFS":
			config.ExportNFS = value
		case "shareSecurity":
			config.Security = value
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading share config: %w", err)
	}

	return config, nil
}

// GetNetworkConfig reads network configuration from /boot/config/network.cfg
func (c *ConfigCollector) GetNetworkConfig(interfaceName string) (*dto.NetworkConfig, error) {
	configPath := c.bootConfigPath("network.cfg")
	logger.Debug("Config: Reading network config from %s", configPath)

	file, err := os.Open(configPath) // #nosec G304 -- path is the internal boot config dir, not user input
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("network config not found")
		}
		return nil, fmt.Errorf("failed to open network config: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			logger.Debug("Error closing network config file: %v", err)
		}
	}()

	return parseNetworkConfig(file, interfaceName)
}

// parseNetworkConfig parses an Unraid network.cfg stream and returns the config
// for the named interface. The file is sectioned by [iface] headers; only the
// matching section is read. Returns an error if the interface is not present.
func parseNetworkConfig(r io.Reader, interfaceName string) (*dto.NetworkConfig, error) {
	config := &dto.NetworkConfig{
		Interface: interfaceName,
		Timestamp: time.Now(),
	}

	scanner := bufio.NewScanner(r)
	inSection := false
	currentInterface := ""

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Check for section header
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			currentInterface = strings.Trim(line, "[]")
			inSection = (currentInterface == interfaceName)
			continue
		}

		if !inSection {
			continue
		}

		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		value := strings.Trim(strings.TrimSpace(parts[1]), `"`)

		switch key {
		case "TYPE":
			config.Type = value
		case "IPADDR":
			config.IPAddress = value
		case "NETMASK":
			config.Netmask = value
		case "GATEWAY":
			config.Gateway = value
		case "BONDING_MODE":
			config.BondingMode = value
		case "BONDING_SLAVES":
			if value != "" {
				config.BondSlaves = strings.Split(value, " ")
			}
		case "BRIDGE_MEMBERS":
			if value != "" {
				config.BridgeMembers = strings.Split(value, " ")
			}
		case "VLAN_ID":
			if vlanID, err := strconv.Atoi(value); err == nil {
				config.VLANID = vlanID
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading network config: %w", err)
	}

	if config.Type == "" {
		return nil, fmt.Errorf("interface not found: %s", interfaceName)
	}

	return config, nil
}

// GetSystemSettings reads system settings from /boot/config/ident.cfg
func (c *ConfigCollector) GetSystemSettings() (*dto.SystemSettings, error) {
	configPath := c.bootConfigPath("ident.cfg")
	logger.Debug("Config: Reading system settings from %s", configPath)

	file, err := os.Open(configPath) // #nosec G304 -- path is the internal boot config dir, not user input
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("system config not found")
		}
		return nil, fmt.Errorf("failed to open system config: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			logger.Debug("Error closing system config file: %v", err)
		}
	}()

	return parseSystemSettings(file)
}

// parseSystemSettings parses an Unraid ident.cfg stream into system settings.
func parseSystemSettings(r io.Reader) (*dto.SystemSettings, error) {
	settings := &dto.SystemSettings{
		Timestamp: time.Now(),
	}

	var sysModel, legacyModel, timeZone, legacyTimeZone string

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		value := strings.Trim(strings.TrimSpace(parts[1]), `"`)

		switch key {
		case "NAME":
			settings.ServerName = value
		case "COMMENT":
			settings.Description = value
		case "SYS_MODEL":
			sysModel = value
		case "MODEL":
			legacyModel = value
		case "timeZone":
			timeZone = value
		case "TIMEZONE":
			legacyTimeZone = value
		case "DATE_FORMAT":
			settings.DateFormat = value
		case "TIME_FORMAT":
			settings.TimeFormat = value
		case "SECURITY":
			settings.SecurityMode = value
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading system config: %w", err)
	}

	if sysModel != "" {
		settings.Model = sysModel
	} else {
		settings.Model = legacyModel
	}
	if timeZone != "" {
		settings.Timezone = timeZone
	} else {
		settings.Timezone = legacyTimeZone
	}

	return settings, nil
}

// GetDockerSettings reads Docker settings from /boot/config/docker.cfg
func (c *ConfigCollector) GetDockerSettings() (*dto.DockerSettings, error) {
	configPath := c.bootConfigPath("docker.cfg")
	logger.Debug("Config: Reading Docker settings from %s", configPath)

	file, err := os.Open(configPath) // #nosec G304 -- path is the internal boot config dir, not user input
	if err != nil {
		if os.IsNotExist(err) {
			return &dto.DockerSettings{
				Enabled:   false,
				Timestamp: time.Now(),
			}, nil
		}
		return nil, fmt.Errorf("failed to open Docker config: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			logger.Debug("Error closing Docker config file: %v", err)
		}
	}()

	return parseDockerSettings(file)
}

// parseDockerSettings parses an Unraid docker.cfg stream into Docker settings.
func parseDockerSettings(r io.Reader) (*dto.DockerSettings, error) {
	settings := &dto.DockerSettings{
		Timestamp: time.Now(),
	}

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		value := strings.Trim(strings.TrimSpace(parts[1]), `"`)

		switch key {
		case "DOCKER_ENABLED":
			settings.Enabled = (value == "yes" || value == "true" || value == "1")
		case "DOCKER_IMAGE_FILE":
			settings.ImagePath = value
		case "DOCKER_DEFAULT_NETWORK":
			settings.DefaultNetwork = value
		case "DOCKER_CUSTOM_NETWORKS":
			if value != "" {
				settings.CustomNetworks = strings.Split(value, ",")
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading Docker config: %w", err)
	}

	return settings, nil
}

// GetVMSettings reads VM settings from /boot/config/domain.cfg
func (c *ConfigCollector) GetVMSettings() (*dto.VMSettings, error) {
	configPath := c.bootConfigPath("domain.cfg")
	logger.Debug("Config: Reading VM settings from %s", configPath)

	file, err := os.Open(configPath) // #nosec G304 -- path is the internal boot config dir, not user input
	if err != nil {
		if os.IsNotExist(err) {
			return &dto.VMSettings{
				Enabled:   false,
				Timestamp: time.Now(),
			}, nil
		}
		return nil, fmt.Errorf("failed to open VM config: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			logger.Debug("Error closing VM config file: %v", err)
		}
	}()

	return parseVMSettings(file)
}

// parseVMSettings parses an Unraid domain.cfg stream into VM settings.
func parseVMSettings(r io.Reader) (*dto.VMSettings, error) {
	settings := &dto.VMSettings{
		DefaultSettings: make(map[string]string),
		Timestamp:       time.Now(),
	}

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		value := strings.Trim(strings.TrimSpace(parts[1]), `"`)

		switch key {
		case "SERVICE":
			settings.Enabled = (value == "enable" || value == "enabled")
		case "PCI_DEVICES":
			if value != "" {
				settings.PCIDevices = strings.Split(value, ",")
			}
		case "USB_DEVICES":
			if value != "" {
				settings.USBDevices = strings.Split(value, ",")
			}
		default:
			// Store other settings in default settings map
			settings.DefaultSettings[key] = value
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading VM config: %w", err)
	}

	return settings, nil
}

// UpdateShareConfig patches share configuration in /boot/config/shares/{name}.cfg
// while preserving comments, blank lines, unknown keys, key order, and line endings.
func (c *ConfigCollector) UpdateShareConfig(config *dto.ShareConfig) error {
	if config == nil {
		return fmt.Errorf("%w: share config cannot be nil", ErrInvalidBootConfigValue)
	}

	// Validate share name to prevent path traversal
	if err := validateShareName(config.Name); err != nil {
		return err
	}

	var updates []bootConfigUpdate
	if config.Comment != "" {
		updates = append(updates, bootConfigUpdate{key: "shareComment", value: config.Comment})
	}
	if config.Allocator != "" {
		updates = append(updates, bootConfigUpdate{key: "shareAllocator", value: config.Allocator})
	}
	if config.Floor != "" {
		updates = append(updates, bootConfigUpdate{key: "shareFloor", value: config.Floor})
	}
	if config.SplitLevel != "" {
		updates = append(updates, bootConfigUpdate{key: "shareSplitLevel", value: config.SplitLevel})
	}
	if len(config.IncludeDisks) > 0 {
		for _, disk := range config.IncludeDisks {
			if disk == "" || strings.Contains(disk, ",") {
				return fmt.Errorf("%w: shareInclude contains empty or comma-delimited disk entry", ErrInvalidBootConfigValue)
			}
			if err := validateBootConfigValue("shareInclude", disk); err != nil {
				return err
			}
		}
		updates = append(updates, bootConfigUpdate{key: "shareInclude", value: strings.Join(config.IncludeDisks, ",")})
	}
	if len(config.ExcludeDisks) > 0 {
		for _, disk := range config.ExcludeDisks {
			if disk == "" || strings.Contains(disk, ",") {
				return fmt.Errorf("%w: shareExclude contains empty or comma-delimited disk entry", ErrInvalidBootConfigValue)
			}
			if err := validateBootConfigValue("shareExclude", disk); err != nil {
				return err
			}
		}
		updates = append(updates, bootConfigUpdate{key: "shareExclude", value: strings.Join(config.ExcludeDisks, ",")})
	}
	if config.UseCache != "" {
		updates = append(updates, bootConfigUpdate{key: "shareUseCache", value: config.UseCache})
	}
	if config.Export != "" {
		updates = append(updates, bootConfigUpdate{key: "shareExport", value: config.Export})
	}
	if config.ExportNFS != "" {
		updates = append(updates, bootConfigUpdate{key: "shareExportNFS", value: config.ExportNFS})
	}
	if config.Security != "" {
		updates = append(updates, bootConfigUpdate{key: "shareSecurity", value: config.Security})
	}

	configPath := c.bootConfigPath(filepath.Join("shares", config.Name+".cfg"))
	logger.Info("Config: Patching share config in %s", configPath)

	if err := c.patchBootConfigFile(configPath, updates, bootConfigPatchOptions{allowCreate: true}); err != nil {
		return err
	}

	logger.Info("Config: Share config updated successfully")
	return nil
}

// UpdateSystemSettings patches system settings in /boot/config/ident.cfg while
// preserving comments, blank lines, unknown keys, key order, and line endings.
func (c *ConfigCollector) UpdateSystemSettings(settings *dto.SystemSettings) error {
	if settings == nil {
		return fmt.Errorf("%w: system settings cannot be nil", ErrInvalidBootConfigValue)
	}

	var updates []bootConfigUpdate
	if settings.ServerName != "" {
		updates = append(updates, bootConfigUpdate{key: "NAME", value: settings.ServerName})
	}
	if settings.Description != "" {
		updates = append(updates, bootConfigUpdate{key: "COMMENT", value: settings.Description})
	}
	if settings.Model != "" {
		updates = append(updates, bootConfigUpdate{key: "SYS_MODEL", value: settings.Model, fallbackKey: "MODEL"})
	}
	if settings.Timezone != "" {
		// No fallbackKey: Unraid never reads TIMEZONE, so updating it in place would have no effect.
		updates = append(updates, bootConfigUpdate{key: "timeZone", value: settings.Timezone})
	}
	if settings.DateFormat != "" {
		updates = append(updates, bootConfigUpdate{key: "DATE_FORMAT", value: settings.DateFormat})
	}
	if settings.TimeFormat != "" {
		updates = append(updates, bootConfigUpdate{key: "TIME_FORMAT", value: settings.TimeFormat})
	}
	if settings.SecurityMode != "" {
		updates = append(updates, bootConfigUpdate{key: "SECURITY", value: settings.SecurityMode})
	}

	configPath := c.bootConfigPath("ident.cfg")
	logger.Info("Config: Patching system settings in %s", configPath)

	if err := c.patchBootConfigFile(configPath, updates, bootConfigPatchOptions{allowCreate: false}); err != nil {
		return err
	}

	logger.Info("Config: System settings updated successfully")
	return nil
}

// GetDiskSettings reads disk settings from /boot/config/disk.cfg
func (c *ConfigCollector) GetDiskSettings() (*dto.DiskSettings, error) {
	configPath := c.bootConfigPath("disk.cfg")
	logger.Debug("Config: Reading disk settings from %s", configPath)

	file, err := os.Open(configPath) // #nosec G304 -- path is the internal boot config dir, not user input
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("disk config not found")
		}
		return nil, fmt.Errorf("failed to open disk config: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			logger.Debug("Error closing disk config file: %v", err)
		}
	}()

	return parseDiskSettings(file)
}

// parseDiskSettings parses an Unraid disk.cfg stream into disk settings.
func parseDiskSettings(r io.Reader) (*dto.DiskSettings, error) {
	settings := &dto.DiskSettings{
		Timestamp: time.Now(),
	}

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		value := strings.Trim(strings.TrimSpace(parts[1]), `"`)

		switch key {
		case "spindownDelay":
			if delay, err := strconv.Atoi(value); err == nil {
				settings.SpindownDelay = delay
			}
		case "startArray":
			settings.StartArray = (value == "yes" || value == "true" || value == "1")
		case "spinupGroups":
			settings.SpinupGroups = (value == "yes" || value == "true" || value == "1")
		case "shutdownTimeout":
			if timeout, err := strconv.Atoi(value); err == nil {
				settings.ShutdownTimeout = timeout
			}
		case "defaultFsType":
			settings.DefaultFsType = value
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading disk config: %w", err)
	}

	return settings, nil
}

// validateShareName validates a share name to prevent path traversal attacks
// Share names should contain only safe characters and no path separators
func validateShareName(name string) error {
	if name == "" {
		return fmt.Errorf("share name cannot be empty")
	}

	if len(name) > 255 {
		return fmt.Errorf("share name too long: maximum 255 characters, got %d", len(name))
	}

	// Check for parent directory references first (most specific attack)
	if strings.Contains(name, "..") {
		return fmt.Errorf("invalid share name: parent directory references not allowed")
	}

	// Check for absolute paths
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return fmt.Errorf("invalid share name: absolute paths not allowed")
	}

	// Check for path separators (both Unix and Windows)
	if strings.Contains(name, "/") || strings.Contains(name, "\\") {
		return fmt.Errorf("invalid share name: path separators not allowed")
	}

	// Additional security: ensure the resolved path stays within the shares directory
	const sharesDir = "/boot/config/shares"
	cleanPath := filepath.Clean(filepath.Join(sharesDir, name+".cfg"))
	if !strings.HasPrefix(cleanPath, sharesDir) {
		return fmt.Errorf("invalid share name: path escapes shares directory")
	}

	return nil
}
