package controllers

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

const (
	defaultSSHPort    = 22
	defaultHTTPPort   = 80
	defaultHTTPSPort  = 443
	defaultTelnetPort = 23
)

type managementAccessBaseline struct {
	startPage  string
	useSSL     string
	port       string
	portSSL    string
	useTelnet  string
	portTelnet string
	useUPNP    string
	localTLD   string

	httpPort   int
	httpsPort  int
	telnetPort int
}

// GetSSHSettings returns the server's persistent SSH enabled state, configured
// port (defaulting to 22 if unset), and live sshd daemon running status.
func (c *SystemSettingsController) GetSSHSettings(_ context.Context) (*dto.SSHSettings, error) {
	return c.readSSHSettings()
}

// UpdateSSHSettings validates and applies a partial persistent update to SSH
// configuration via emhttpd (changePorts=Apply), preserving all existing
// Management Access baseline fields verbatim.
func (c *SystemSettingsController) UpdateSSHSettings(ctx context.Context, req *dto.SSHSettingsUpdateRequest) (*dto.SSHSettings, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req == nil || (req.Enabled == nil && req.Port == nil) {
		return nil, fmt.Errorf("%w: at least one field (enabled or port) must be provided", ErrInvalidRequest)
	}
	if req.Port != nil {
		if err := lib.ValidatePort(*req.Port); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
	}

	c.mu.Lock()
	var onUpdated func()

	updated, err := func() (*dto.SSHSettings, error) {
		defer func() {
			onUpdated = c.onSettingsUpdated
			c.mu.Unlock()
		}()
		if c.identCfgPath != "" {
			unlockIdent := lib.LockConfigFilePath(c.identCfgPath)
			defer unlockIdent()
		}

		varIni, err := c.readVarIni()
		if err != nil {
			return nil, fmt.Errorf("%w: failed to read runtime state (var.ini): %v", ErrUnavailable, err)
		}

		baseline, err := extractManagementAccessBaseline(varIni)
		if err != nil {
			return nil, err
		}

		identCfg, _ := c.readIdentCfg()
		currentEnabled, currentPort := sshConfigFromMaps(varIni, identCfg)

		effectiveEnabled := currentEnabled
		if req.Enabled != nil {
			effectiveEnabled = *req.Enabled
		}

		effectivePort := currentPort
		if req.Port != nil {
			effectivePort = *req.Port
		}
		if err := lib.ValidatePort(effectivePort); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}

		if effectiveEnabled {
			if err := checkSSHPortCollision(effectivePort, baseline, c.agentPort); err != nil {
				return nil, err
			}
			// A running sshd may itself be the listener on the configured port, even while USE_SSH is "no".
			ownPort := effectivePort == currentPort && (currentEnabled || c.isProcessRunning("sshd"))
			if !ownPort && c.portListening(effectivePort) {
				return nil, fmt.Errorf("%w: SSH port %d is already in use by another service", ErrConflict, effectivePort)
			}
		}

		useSSHValue := "no"
		if effectiveEnabled {
			useSSHValue = "yes"
		}

		form := url.Values{}
		form.Set("changePorts", "Apply")
		form.Set("START_PAGE", baseline.startPage)
		form.Set("USE_SSL", baseline.useSSL)
		form.Set("PORT", baseline.port)
		form.Set("PORTSSL", baseline.portSSL)
		form.Set("USE_TELNET", baseline.useTelnet)
		form.Set("PORTTELNET", baseline.portTelnet)
		form.Set("USE_UPNP", baseline.useUPNP)
		form.Set("LOCAL_TLD", baseline.localTLD)
		form.Set("USE_SSH", useSSHValue)
		form.Set("PORTSSH", strconv.Itoa(effectivePort))

		postErr := c.emhttpd.PostUpdate(ctx, form)
		if postErr != nil {
			if errors.Is(postErr, lib.ErrEmhttpdUnavailable) {
				return nil, fmt.Errorf("%w: %v", ErrUnavailable, postErr)
			}
			var emhttpdErr *lib.EmhttpdError
			if errors.As(postErr, &emhttpdErr) {
				return nil, fmt.Errorf("%w: %v", ErrUpstream, postErr)
			}
			if errors.Is(postErr, lib.ErrEmhttpdDisconnected) {
				confirmed, pollErr := c.pollVarIni(ctx, func(v map[string]string) bool {
					return varIniMatchesSSHSettings(v, effectiveEnabled, effectivePort)
				})
				if pollErr != nil {
					return nil, fmt.Errorf("%w: emhttpd disconnected and verification failed: %v", ErrUpstream, pollErr)
				}
				if !confirmed {
					return nil, fmt.Errorf("%w: emhttpd disconnected during SSH update and runtime state did not confirm requested settings", ErrUpstream)
				}
				logger.Info("SystemSettings: SSH update confirmed in var.ini after emhttpd socket disconnect")
			} else {
				return nil, fmt.Errorf("%w: %v", ErrUpstream, postErr)
			}
		} else {
			confirmed, pollErr := c.pollVarIni(ctx, func(v map[string]string) bool {
				return varIniMatchesSSHSettings(v, effectiveEnabled, effectivePort)
			})
			if pollErr != nil {
				return nil, fmt.Errorf("%w: %v", ErrUpstream, pollErr)
			}
			if !confirmed {
				return nil, fmt.Errorf("%w: emhttpd did not confirm SSH settings update in var.ini", ErrUpstream)
			}
		}

		return c.readSSHSettings()
	}()

	if err != nil {
		return nil, err
	}
	if onUpdated != nil {
		onUpdated()
	}
	return updated, nil
}

func (c *SystemSettingsController) readSSHSettings() (*dto.SSHSettings, error) {
	varIni, varErr := c.readVarIni()
	identCfg, identErr := c.readIdentCfg()
	if varErr != nil && identErr != nil {
		return nil, fmt.Errorf("%w: failed to read runtime and boot SSH configuration", ErrUnavailable)
	}

	return c.sshSettingsFromMaps(varIni, identCfg), nil
}

func sshConfigFromMaps(varIni, identCfg map[string]string) (enabled bool, port int) {
	useSSHRaw := ""
	if v, ok := varIni["USE_SSH"]; ok {
		useSSHRaw = v
	} else {
		useSSHRaw = identCfg["USE_SSH"]
	}
	enabled = strings.EqualFold(useSSHRaw, "yes")

	port = defaultSSHPort
	portRaw := firstNonEmpty(varIni["PORTSSH"], identCfg["PORTSSH"])
	if parsed, err := strconv.Atoi(portRaw); err == nil && lib.ValidatePort(parsed) == nil {
		port = parsed
	}
	return enabled, port
}

func (c *SystemSettingsController) sshSettingsFromMaps(varIni, identCfg map[string]string) *dto.SSHSettings {
	enabled, port := sshConfigFromMaps(varIni, identCfg)
	return &dto.SSHSettings{
		Enabled:   enabled,
		Running:   c.isProcessRunning("sshd"),
		Port:      port,
		Timestamp: c.now().UTC(),
	}
}

func extractManagementAccessBaseline(varIni map[string]string) (*managementAccessBaseline, error) {
	requireNonEmpty := func(key string) (string, error) {
		val, ok := varIni[key]
		if !ok || strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("%w: required Management Access baseline key %s is missing or empty in var.ini", ErrUnavailable, key)
		}
		return val, nil
	}

	requireValidPort := func(key string) (string, int, error) {
		raw, err := requireNonEmpty(key)
		if err != nil {
			return "", 0, err
		}
		parsed, convErr := strconv.Atoi(raw)
		if convErr != nil || lib.ValidatePort(parsed) != nil {
			return "", 0, fmt.Errorf("%w: required Management Access baseline key %s has invalid port %q in var.ini", ErrUnavailable, key, raw)
		}
		return raw, parsed, nil
	}

	startPage, err := requireNonEmpty("START_PAGE")
	if err != nil {
		return nil, err
	}
	useSSL, err := requireNonEmpty("USE_SSL")
	if err != nil {
		return nil, err
	}
	portRaw, httpPort, err := requireValidPort("PORT")
	if err != nil {
		return nil, err
	}
	portSSLRaw, httpsPort, err := requireValidPort("PORTSSL")
	if err != nil {
		return nil, err
	}
	useTelnet, err := requireNonEmpty("USE_TELNET")
	if err != nil {
		return nil, err
	}
	portTelnetRaw, telnetPort, err := requireValidPort("PORTTELNET")
	if err != nil {
		return nil, err
	}
	useUPNP, err := requireNonEmpty("USE_UPNP")
	if err != nil {
		return nil, err
	}
	localTLD, ok := varIni["LOCAL_TLD"]
	if !ok {
		return nil, fmt.Errorf("%w: required Management Access baseline key LOCAL_TLD is missing in var.ini", ErrUnavailable)
	}

	return &managementAccessBaseline{
		startPage:  startPage,
		useSSL:     useSSL,
		port:       portRaw,
		portSSL:    portSSLRaw,
		useTelnet:  useTelnet,
		portTelnet: portTelnetRaw,
		useUPNP:    useUPNP,
		localTLD:   localTLD,
		httpPort:   httpPort,
		httpsPort:  httpsPort,
		telnetPort: telnetPort,
	}, nil
}

func checkSSHPortCollision(sshPort int, baseline *managementAccessBaseline, agentPort int) error {
	// Both web ports are reserved whatever USE_SSL says: nginx redirects from the HTTP port when
	// SSL is on, and the HTTPS port is needed as soon as SSL is turned on.
	httpPort := baseline.httpPort
	if httpPort == 0 {
		httpPort = defaultHTTPPort
	}
	if sshPort == httpPort {
		return fmt.Errorf("%w: SSH port %d collides with HTTP Management Access port", ErrConflict, sshPort)
	}

	httpsPort := baseline.httpsPort
	if httpsPort == 0 {
		httpsPort = defaultHTTPSPort
	}
	if sshPort == httpsPort {
		return fmt.Errorf("%w: SSH port %d collides with HTTPS Management Access port", ErrConflict, sshPort)
	}

	if strings.EqualFold(baseline.useTelnet, "yes") {
		telnetPort := baseline.telnetPort
		if telnetPort == 0 {
			telnetPort = defaultTelnetPort
		}
		if sshPort == telnetPort {
			return fmt.Errorf("%w: SSH port %d collides with active Telnet port", ErrConflict, sshPort)
		}
	}

	if agentPort > 0 && sshPort == agentPort {
		return fmt.Errorf("%w: SSH port %d collides with Management Agent listening port", ErrConflict, sshPort)
	}

	return nil
}

func varIniMatchesSSHSettings(varIni map[string]string, enabled bool, port int) bool {
	useSSHRaw, ok := varIni["USE_SSH"]
	if !ok {
		return false
	}
	if strings.EqualFold(useSSHRaw, "yes") != enabled {
		return false
	}
	portRaw, ok := varIni["PORTSSH"]
	if !ok || portRaw == "" {
		return false
	}
	parsedPort, err := strconv.Atoi(portRaw)
	return err == nil && parsedPort == port
}
