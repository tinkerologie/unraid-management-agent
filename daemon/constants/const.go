// Package constants provides shared constants and configuration values for the Unraid Management Agent.
package constants

import "time"

// DockerUpdateAttemptLabel identifies a container created during an Agent update.
const DockerUpdateAttemptLabel = "io.tinkerologie.uma.update-attempt"

const (
	// VarIni is the path to the Unraid var.ini configuration file.
	VarIni        = "/var/local/emhttp/var.ini"
	MoverBin      = "/usr/local/sbin/mover"
	MoverPID      = "/var/run/mover.pid"
	MoverProgress = "/usr/local/emhttp/state/mover.ini"
	// DisksIni is the path to the Unraid disks.ini configuration file.
	DisksIni = "/var/local/emhttp/disks.ini"
	// DevsIni is the path to the Unraid devs.ini assignable disks file.
	DevsIni = "/var/local/emhttp/devs.ini"
	// SharesIni is the path to the Unraid shares.ini configuration file.
	SharesIni = "/var/local/emhttp/shares.ini"
	// NetworkIni is the path to the Unraid network.ini configuration file.
	NetworkIni = "/var/local/emhttp/network.ini"
	// NginxIni is the path to the Unraid nginx.ini configuration file.
	NginxIni = "/var/local/emhttp/nginx.ini"

	// BootDir is the mount point of the Unraid USB flash boot device.
	BootDir = "/boot"
	// MntDir is the root mount point for persistent array, pool, and user-share storage.
	MntDir = "/mnt"

	// DiskCfg is the path to the disk configuration file (boot config).
	DiskCfg = "/boot/config/disk.cfg"
	// DockerCfg is the path to the Docker configuration file.
	DockerCfg = "/boot/config/docker.cfg"
	// DomainCfg is the path to the VM Manager configuration file.
	DomainCfg = "/boot/config/domain.cfg"
	// ShareCfg is the path to the global share configuration file.
	ShareCfg = "/boot/config/share.cfg"
	// IdentCfg is the path to the server identity configuration file.
	IdentCfg = "/boot/config/ident.cfg"
	// VFIOPciCfg is the path to Unraid's VFIO PCI passthrough binding configuration file.
	VFIOPciCfg = "/boot/config/vfio-pci.cfg"
	// SharesConfigDir is the directory containing per-share configuration files.
	SharesConfigDir = "/boot/config/shares"
	// PluginsConfigDir is the directory containing plugin files.
	PluginsConfigDir = "/boot/config/plugins"
	// PluginsRuntimeDir contains links to plugin manifests registered at runtime.
	PluginsRuntimeDir = "/var/log/plugins"
	// UnraidVersionFile records the installed release.
	UnraidVersionFile = "/etc/unraid-version"
	// PluginsTempDir is the directory containing downloaded plugin updates.
	PluginsTempDir = "/tmp/plugins"

	// DockerIconRAMDir is Docker Manager's RAM cache of <container>-icon.png files.
	DockerIconRAMDir = "/usr/local/emhttp/state/plugins/dynamix.docker.manager/images"
	// DockerIconPersistentDir is Docker Manager's persistent icon cache.
	DockerIconPersistentDir = "/var/lib/docker/unraid/images"
	// DockerAutostartFile is Unraid's Docker autostart order and wait-delay list.
	DockerAutostartFile = "/var/lib/docker/unraid-autostart"
	// DockerUserTemplatesDir holds the native my-<container>.xml user templates.
	DockerUserTemplatesDir = "/boot/config/plugins/dockerMan/templates-user"
	// VMTemplateImagesDir holds VM Manager's built-in OS icons.
	VMTemplateImagesDir = "/usr/local/emhttp/plugins/dynamix.vm.manager/templates/images"
	// VMUserTemplateImagesDir holds custom uploaded VM icons.
	VMUserTemplateImagesDir = "/boot/config/plugins/dynamix.vm.manager/templates/images"

	// DynamixCfg is the path to the dynamix plugin configuration (contains temp thresholds).
	DynamixCfg = "/boot/config/plugins/dynamix/dynamix.cfg"
	// DynamixDefaultCfg holds the stock dynamix settings that DynamixCfg overrides.
	DynamixDefaultCfg = "/usr/local/emhttp/plugins/dynamix/default.cfg"
	// TimezonesKeyPath is the path to Unraid's selectable timezone table (IANA|Display Label).
	TimezonesKeyPath = "/usr/local/emhttp/plugins/dynamix/include/timezones.key"
	// ResetTZScript is Unraid's best-effort timezone watcher reset script.
	ResetTZScript = "/usr/local/emhttp/plugins/dynamix/include/ResetTZ.php"
	// ParityCheckCron is the path to the parity check schedule cron file.
	ParityCheckCron = "/boot/config/plugins/dynamix/parity-check.cron"
	// ParityChecksLog is the path to the parity check history log.
	ParityChecksLog = "/boot/config/parity-checks.log"

	// ProcCPUInfo is the path to the /proc/cpuinfo file.
	ProcCPUInfo = "/proc/cpuinfo"
	// ProcMemInfo is the path to the /proc/meminfo file.
	ProcMemInfo = "/proc/meminfo"
	// ProcUptime is the path to the /proc/uptime file.
	ProcUptime = "/proc/uptime"
	// ProcStat is the path to the /proc/stat file.
	ProcStat = "/proc/stat"
	// ProcMdstat is the md driver's live status, including mdState on Unraid.
	ProcMdstat = "/proc/mdstat"
	// ProcNetTCP is the path to the IPv4 TCP socket table.
	ProcNetTCP = "/proc/net/tcp"
	// ProcNetTCP6 is the path to the IPv6 TCP socket table.
	ProcNetTCP6 = "/proc/net/tcp6"
	// InetdConf is the path to the inetd configuration, which starts the FTP server.
	InetdConf = "/etc/inetd.conf"
	// SysHwmon is the path to the /sys/class/hwmon directory.
	SysHwmon = "/sys/class/hwmon"
	// SysPowercap is the path to the /sys/class/powercap directory (Intel RAPL).
	SysPowercap = "/sys/class/powercap"

	// SensorsBin is the path to the sensors binary.
	SensorsBin = "/usr/bin/sensors"
	// SmartctlBin is the path to the smartctl binary.
	SmartctlBin = "/usr/sbin/smartctl"
	// DockerBin is the path to the docker binary.
	DockerBin = "/usr/bin/docker"
	// VirshBin is the path to the virsh binary.
	VirshBin = "/usr/bin/virsh"
	// MdcmdBin is the path to the mdcmd binary.
	MdcmdBin = "/usr/local/sbin/mdcmd"
	// ApcaccessBin is the path to the apcaccess binary.
	ApcaccessBin = "/sbin/apcaccess"
	// UpscBin is the path to the upsc binary.
	UpscBin = "/usr/bin/upsc"
	// UpscmdBin is the path to the upscmd binary (NUT commands).
	UpscmdBin = "/usr/bin/upscmd"
	// NvidiaSMIBin is the path to the nvidia-smi binary.
	NvidiaSMIBin = "/usr/bin/nvidia-smi"
	// ZpoolBin is the path to the zpool binary.
	ZpoolBin = "/usr/sbin/zpool"
	// ZfsBin is the path to the zfs binary.
	ZfsBin = "/usr/sbin/zfs"
	// PluginBin is the path to the Unraid plugin management binary.
	PluginBin = "/usr/local/sbin/plugin"
	// PHPBin is the path to the PHP CLI binary used to run Dynamix scripts.
	PHPBin = "/usr/bin/php"
	// VirtCloneBin is the path to the virt-clone binary.
	VirtCloneBin = "/usr/bin/virt-clone"
	// RcUnassignedBin is the Unassigned Devices plugin control script used to
	// mount and unmount SMB/NFS remote shares by source.
	RcUnassignedBin = "/usr/local/sbin/rc.unassigned"

	// UnassignedSambaMountCfg is the Unassigned Devices SMB/NFS remote-share
	// configuration file (INI keyed by share source).
	UnassignedSambaMountCfg = "/boot/config/plugins/unassigned.devices/samba_mount.cfg"

	// ProcSPLARCStats is the path to the ZFS ARC statistics file.
	ProcSPLARCStats = "/proc/spl/kstat/zfs/arcstats"
	// SysZFSArcMax is the path to the configurable zfs_arc_max module parameter.
	SysZFSArcMax = "/sys/module/zfs/parameters/zfs_arc_max"

	// NutPidFile is the path to the NUT UPS monitor PID file.
	NutPidFile = "/var/run/nut/upsmon.pid"
	// NutUpsdPidFile is the path to the NUT UPS daemon PID file.
	NutUpsdPidFile = "/var/run/nut/upsd.pid"
	// NutRunPidFile is the alternate /run path to the NUT UPS monitor PID file.
	NutRunPidFile = "/run/nut/upsmon.pid"
	// NutRunUpsdPidFile is the alternate /run path to the NUT UPS daemon PID file.
	NutRunUpsdPidFile = "/run/nut/upsd.pid"
	// NutConfigDir is the path to the NUT configuration directory.
	NutConfigDir = "/etc/nut"
	// NutPluginCfg is the path to the NUT-DW plugin configuration file.
	NutPluginCfg = "/boot/config/plugins/nut-dw/nut-dw.cfg"
	// NutPluginDir is the path to the NUT-DW plugin directory.
	NutPluginDir = "/usr/local/emhttp/plugins/nut-dw"
	// Nut3PluginCfg is the path to the NUT3 plugin configuration file.
	Nut3PluginCfg = "/boot/config/plugins/nut3/nut3.cfg"
	// Nut3PluginDir is the path to the NUT3 plugin directory.
	Nut3PluginDir = "/usr/local/emhttp/plugins/nut3"
	// NutGenericPluginCfg is the path to the generic NUT plugin configuration file.
	NutGenericPluginCfg = "/boot/config/plugins/nut/nut.cfg"
	// NutGenericPluginDir is the path to the generic NUT plugin directory.
	NutGenericPluginDir = "/usr/local/emhttp/plugins/nut"
	// ApcPidFile is the path to the APC UPS daemon PID file.
	ApcPidFile = "/var/run/apcupsd.pid"
	// ApcupsdPluginCfg is Unraid's UPS settings file (SERVICE="enable" when the
	// built-in apcupsd is turned on).
	ApcupsdPluginCfg = "/boot/config/plugins/dynamix.apcupsd/dynamix.apcupsd.cfg"
	// ApcupsdConfPath is the path to the native apcupsd daemon configuration file.
	ApcupsdConfPath = "/etc/apcupsd/apcupsd.conf"
	// ApcupsdRcScript is the path to Unraid's apcupsd init script.
	ApcupsdRcScript = "/etc/rc.d/rc.apcupsd"
	// Rc6ShutdownScript is the path to Unraid's shutdown script patched for UPS killpower.
	Rc6ShutdownScript = "/etc/rc.d/rc.6"

	// Collection intervals optimized for power efficiency (Issue #8)
	// Higher intervals reduce CPU wake-ups and allow deeper C-states

	// IntervalSystem is the collection interval for system metrics in seconds.
	// Increased from 5s to 15s - sensors command is CPU intensive
	IntervalSystem = 15
	// IntervalArray is the collection interval for array metrics in seconds.
	// Increased from 10s to 30s - array status rarely changes
	IntervalArray = 30
	// IntervalDisk is the collection interval for disk metrics in seconds.
	IntervalDisk = 30
	// IntervalDocker is the collection interval for Docker metrics in seconds.
	// Increased from 10s to 30s - docker stats is very CPU intensive with many containers
	IntervalDocker = 30
	// IntervalVM is the collection interval for VM metrics in seconds.
	// Increased from 10s to 30s - virsh commands spawn multiple processes
	IntervalVM = 30
	// IntervalUPS is the collection interval for UPS metrics in seconds.
	// Increased from 10s to 60s - UPS status rarely changes
	IntervalUPS = 60
	// IntervalGPU is the collection interval for GPU metrics in seconds.
	// Increased from 10s to 60s - intel_gpu_top is extremely CPU intensive
	IntervalGPU = 60
	// IntervalShares is the collection interval for share metrics in seconds.
	IntervalShares = 60
	// IntervalNetwork is the collection interval for network metrics in seconds.
	// Increased from 15s to 30s - network status rarely changes
	IntervalNetwork = 30
	// IntervalHardware is the collection interval for hardware metrics in seconds.
	IntervalHardware = 300
	// IntervalZFS is the collection interval for ZFS metrics in seconds.
	IntervalZFS = 30
	// IntervalNotification is the collection interval for notification metrics in seconds.
	IntervalNotification = 30
	// IntervalRegistration is the collection interval for registration metrics in seconds.
	IntervalRegistration = 300
	// IntervalUnassigned is the collection interval for unassigned devices in seconds.
	IntervalUnassigned = 60
	// IntervalFanControl is the collection interval for fan control status in seconds.
	// Fan readings only; the fan curve engine runs on its own PollInterval
	// (default 5s) and does not depend on this value.
	IntervalFanControl = 60
	// IntervalTuning is the collection interval for system tuning parameters in seconds.
	// Kernel parameters rarely change; 120s is sufficient.
	IntervalTuning = 120
	// IntervalDockerUpdate is the interval for checking container image updates in seconds.
	// Long by design: DistributionInspect hits the registry and Docker Hub rate-limits
	// anonymous manifest requests. Default 6 hours.
	IntervalDockerUpdate = 21600
	// IntervalDockerNetworks is the collection interval for Docker network listing in seconds.
	// Networks change rarely; 60s is a reasonable default.
	IntervalDockerNetworks = 60
	// IntervalPluginUpdate is the interval for checking plugin updates in seconds.
	// Long by design: plugin check runs a network request and parses temp files.
	// Default 1 hour.
	IntervalPluginUpdate = 3600
	// IntervalOSUpdate is the interval for checking OS update availability in seconds.
	// Long by design: the check reads local files only; daily is sufficient.
	IntervalOSUpdate = 86400
	// IntervalMover is the interval for collecting mover status in seconds.
	// 30 seconds balances responsiveness with low overhead (reads two local files).
	IntervalMover = 30
	// IntervalStorageTopology is the interval for collecting the SAS storage topology
	// (storcli + sg_ses) in seconds. Shelf hardware state changes rarely and storcli
	// talks to controller firmware, so the default is deliberately long.
	IntervalStorageTopology = 300
	// IntervalNIC is the interval for collecting network cards (hwmon temperatures
	// and optic diagnostics) in seconds. Sysfs reads plus one ioctl per port.
	IntervalNIC = 60
	// IntervalPSU is the passive PSU telemetry cadence in seconds.
	IntervalPSU = 60
	// IntervalAutoEnable is the interval, in seconds, at which a collector in
	// automatic mode is enabled once its hardware is detected (x4 in low
	// power mode).
	IntervalAutoEnable = 300

	// CapabilityRefreshInterval is how often hardware capabilities are re-checked.
	CapabilityRefreshInterval = 15 * time.Minute
	// CapabilityMinRefreshInterval rate-limits on-demand re-checks: a request
	// within this window of the last check returns the cached snapshot.
	CapabilityMinRefreshInterval = 30 * time.Second
	// CapabilityRefreshTimeout bounds one capability re-check.
	CapabilityRefreshTimeout = 10 * time.Second

	// PluginCheckTimeout bounds a whole plugin update check. Unraid 7.4+
	// downloads full candidate archives during `plugin check` (issue #397).
	PluginCheckTimeout = 3*time.Minute + 30*time.Second
	// PluginOperationTimeout bounds a single plugin lifecycle command
	// (`plugin install`, `plugin check`, or `plugin update`).
	PluginOperationTimeout = 5 * time.Minute
	// PluginRemoveTimeout bounds `plugin remove`, which must not be killed partway.
	PluginRemoveTimeout = 30 * time.Minute
	// PluginOperationMaxOutputLines caps retained output lines per plugin operation.
	PluginOperationMaxOutputLines = 500
	// PluginOperationMaxLineBytes caps retained byte length per output line.
	PluginOperationMaxLineBytes = 4096
	// PluginOperationMaxCompleted caps completed plugin operations kept in memory.
	PluginOperationMaxCompleted = 50
	// PluginOperationTTL is the in-memory retention window for completed operations.
	PluginOperationTTL = time.Hour

	// WSPingInterval is the WebSocket ping interval in seconds.
	WSPingInterval = 30
	// WSMaxClients is the maximum number of concurrent WebSocket clients.
	WSMaxClients = 10
	// WSBufferSize is the WebSocket message buffer size.
	WSBufferSize = 256

	// DiscoveryServiceType is the mDNS/DNS-SD service type advertised for
	// zeroconf auto-discovery (e.g. by the Home Assistant integration).
	// Integrations browse for "<DiscoveryServiceType>.<DiscoveryDomain>".
	DiscoveryServiceType = "_unraid-mgmt-agent._tcp"
	// DiscoveryDomain is the mDNS domain used for service registration.
	// "local." is the standard multicast DNS domain.
	DiscoveryDomain = "local."
)
