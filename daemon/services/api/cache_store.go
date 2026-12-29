package api

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/platform"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/alerting"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/collectors"
)

// networkServicesCacheTTL controls how often network services status is refreshed.
const networkServicesCacheTTL = 30 * time.Second

// parityHistoryCacheTTL controls how often parity check history is refreshed from
// disk. Parity checks complete infrequently, so a longer TTL is appropriate.
const parityHistoryCacheTTL = 60 * time.Second

// Compile-time assertion: CacheStore satisfies alerting.DataProvider.
var _ alerting.DataProvider = (*CacheStore)(nil)

// CacheStore holds all collector cache fields using lock-free atomic pointers.
// It is embedded in Server and provides the pure cache getter methods required
// by the mcp.CacheProvider interface.
type CacheStore struct {
	psuCache             atomic.Pointer[dto.PSUStatus]
	systemCache          atomic.Pointer[dto.SystemInfo]
	arrayCache           atomic.Pointer[dto.ArrayStatus]
	disksCache           atomic.Pointer[[]dto.DiskInfo]
	sharesCache          atomic.Pointer[[]dto.ShareInfo]
	dockerCache          atomic.Pointer[[]dto.ContainerInfo]
	vmsCache             atomic.Pointer[[]dto.VMInfo]
	vmGuestCache         atomic.Pointer[[]*dto.VMGuestInfo]
	upsCache             atomic.Pointer[dto.UPSStatus]
	gpuCache             atomic.Pointer[[]*dto.GPUMetrics]
	networkCache         atomic.Pointer[[]dto.NetworkInfo]
	hardwareCache        atomic.Pointer[dto.HardwareInfo]
	registrationCache    atomic.Pointer[dto.Registration]
	notificationsCache   atomic.Pointer[dto.NotificationList]
	unassignedCache      atomic.Pointer[dto.UnassignedDeviceList]
	zfsPoolsCache        atomic.Pointer[[]dto.ZFSPool]
	zfsDatasetsCache     atomic.Pointer[[]dto.ZFSDataset]
	zfsSnapshotsCache    atomic.Pointer[[]dto.ZFSSnapshot]
	zfsARCStatsCache     atomic.Pointer[dto.ZFSARCStats]
	nutCache             atomic.Pointer[dto.NUTResponse]
	networkServicesCache atomic.Pointer[dto.NetworkServicesStatus]
	fanControlCache      atomic.Pointer[dto.FanControlStatus]
	tuningCache          atomic.Pointer[dto.TuningInfo]
	dockerUpdatesCache   atomic.Pointer[dto.ContainerUpdatesResult]
	dockerNetworksCache  atomic.Pointer[dto.DockerNetworkList]
	pluginUpdatesCache   atomic.Pointer[dto.PluginList]
	osUpdateCache        atomic.Pointer[dto.OSUpdateStatus]
	moverCache           atomic.Pointer[dto.MoverStatus]
	parityHistoryCache   atomic.Pointer[dto.ParityCheckHistory]

	storageTopologyCache atomic.Pointer[dto.StorageTopology]
	nicCache             atomic.Pointer[dto.NICList]

	// registry is the OS-resilience status registry (may be nil in tests).
	registry *platform.Registry

	// installs records each topic's last cache install, for refresh on read.
	installMu sync.Mutex
	installs  map[string]*cacheInstall

	// notificationsMu serializes notification cache writes so an in-flight
	// collector scan started before a mutation cannot overwrite a newer snapshot.
	notificationsMu sync.Mutex

	// networkServicesMu guards networkServicesGen and coordinates concurrent
	// lazy reads with explicit refreshes/invalidations so a stale read cannot
	// overwrite a newer snapshot.
	networkServicesMu        sync.Mutex
	networkServicesGen       uint64
	networkServicesCollector func() (*dto.NetworkServicesStatus, error)
}

// DegradedSubsystemCount reports how many data sources are not healthy. It
// satisfies the alerting DataProvider interface so the built-in
// subsystem_degraded rule can fire. Returns 0 when the registry is absent.
func (cs *CacheStore) DegradedSubsystemCount() int {
	if cs.registry == nil {
		return 0
	}
	return cs.registry.DegradedCount()
}

// ---------- Pointer-type getters (direct Load) ----------

// GetSystemCache returns cached system information.
func (c *CacheStore) GetSystemCache() *dto.SystemInfo {
	return c.systemCache.Load()
}

// GetArrayCache returns cached array status.
func (c *CacheStore) GetArrayCache() *dto.ArrayStatus {
	return c.arrayCache.Load()
}

// GetUPSCache returns cached UPS status.
func (c *CacheStore) GetUPSCache() *dto.UPSStatus {
	return c.upsCache.Load()
}

// GetHardwareCache returns cached hardware information.
func (c *CacheStore) GetHardwareCache() *dto.HardwareInfo {
	return c.hardwareCache.Load()
}

// GetRegistrationCache returns cached registration information.
func (c *CacheStore) GetRegistrationCache() *dto.Registration {
	return c.registrationCache.Load()
}

// GetNotificationsCache returns cached notifications.
func (c *CacheStore) GetNotificationsCache() *dto.NotificationList {
	return c.notificationsCache.Load()
}

// StoreNotificationsCache installs list into notificationsCache unless a newer
// snapshot (by Timestamp) or the exact same snapshot pointer is already cached.
// Returns true only when notificationsCache was updated.
func (c *CacheStore) StoreNotificationsCache(list *dto.NotificationList) bool {
	if list == nil {
		return false
	}
	c.notificationsMu.Lock()
	defer c.notificationsMu.Unlock()
	cur := c.notificationsCache.Load()
	if cur == list {
		return false
	}
	if cur != nil && !cur.Timestamp.IsZero() && !list.Timestamp.IsZero() && list.Timestamp.Before(cur.Timestamp) {
		return false
	}
	c.notificationsCache.Store(list)
	return true
}

// GetZFSARCStatsCache returns cached ZFS ARC statistics.
func (c *CacheStore) GetZFSARCStatsCache() *dto.ZFSARCStats {
	return c.zfsARCStatsCache.Load()
}

// GetUnassignedCache returns cached unassigned devices information.
func (c *CacheStore) GetUnassignedCache() *dto.UnassignedDeviceList {
	return c.unassignedCache.Load()
}

// GetNUTCache returns cached NUT (Network UPS Tools) information.
func (c *CacheStore) GetNUTCache() *dto.NUTResponse {
	return c.nutCache.Load()
}

// GetFanControlCache returns cached fan control status.
func (c *CacheStore) GetFanControlCache() *dto.FanControlStatus {
	return c.fanControlCache.Load()
}

// GetTuningCache returns cached system tuning information.
func (c *CacheStore) GetTuningCache() *dto.TuningInfo {
	return c.tuningCache.Load()
}

// ---------- Slice-type getters (dereference atomic pointer) ----------

// GetDisksCache returns cached disk information.
func (c *CacheStore) GetDisksCache() []dto.DiskInfo {
	if v := c.disksCache.Load(); v != nil {
		return *v
	}
	return nil
}

// GetSharesCache returns cached share information.
func (c *CacheStore) GetSharesCache() []dto.ShareInfo {
	if v := c.sharesCache.Load(); v != nil {
		return *v
	}
	return nil
}

// GetDockerCache returns cached Docker container information with update status
// merged in from the docker_update collector's cache. The raw stored slice is
// never mutated — a shallow copy is returned with update fields overlaid.
func (c *CacheStore) GetDockerCache() []dto.ContainerInfo {
	v := c.dockerCache.Load()
	if v == nil {
		return nil
	}

	updates := map[string]dto.ContainerUpdateInfo{}
	var checkedAt *time.Time
	if u := c.dockerUpdatesCache.Load(); u != nil {
		for i := range u.Containers {
			updates[u.Containers[i].ContainerID] = u.Containers[i]
		}
		if !u.Timestamp.IsZero() {
			t := u.Timestamp
			// checkedAt is a single immutable copy; sharing the pointer across containers is safe.
			checkedAt = &t
		}
	}

	out := make([]dto.ContainerInfo, len(*v))
	for i, ci := range *v {
		if info, ok := updates[ci.ID]; ok {
			status := info.Status()
			ci.UpdateStatus = status
			if status != dto.UpdateStatusUnknown {
				avail := info.UpdateAvailable
				ci.UpdateAvailable = &avail
			} else {
				ci.UpdateAvailable = nil
			}
			ci.UpdateChecked = checkedAt
		} else {
			ci.UpdateStatus = dto.UpdateStatusUnknown
			ci.UpdateAvailable = nil
			ci.UpdateChecked = nil
		}
		out[i] = ci
	}
	return out
}

// GetContainerUpdatesCache returns the cached container update result, or nil.
func (c *CacheStore) GetContainerUpdatesCache() *dto.ContainerUpdatesResult {
	return c.dockerUpdatesCache.Load()
}

// GetDockerNetworksCache returns the cached Docker network list, or nil.
func (c *CacheStore) GetDockerNetworksCache() *dto.DockerNetworkList {
	return c.dockerNetworksCache.Load()
}

// GetPluginUpdatesCache returns the cached plugin update list, or nil.
func (c *CacheStore) GetPluginUpdatesCache() *dto.PluginList {
	return c.pluginUpdatesCache.Load()
}

// GetOSUpdateCache returns the cached OS update status, or nil.
func (c *CacheStore) GetOSUpdateCache() *dto.OSUpdateStatus {
	return c.osUpdateCache.Load()
}

// SetOSUpdateCache sets the cached OS update status.
func (c *CacheStore) SetOSUpdateCache(status *dto.OSUpdateStatus) {
	c.osUpdateCache.Store(status)
}

// GetMoverCache returns the cached mover status, or nil.
func (c *CacheStore) GetMoverCache() *dto.MoverStatus {
	return c.moverCache.Load()
}

// GetStorageTopologyCache returns the cached storage topology, or nil.
func (c *CacheStore) GetStorageTopologyCache() *dto.StorageTopology {
	return c.storageTopologyCache.Load()
}

// GetNICCache returns the cached network cards, or nil.
func (c *CacheStore) GetNICCache() *dto.NICList {
	return c.nicCache.Load()
}

// GetVMsCache returns cached VM information.
func (c *CacheStore) GetVMsCache() []dto.VMInfo {
	if v := c.vmsCache.Load(); v != nil {
		return *v
	}
	return nil
}

// GetVMGuestCache returns cached data read through the QEMU guest agent.
func (c *CacheStore) GetVMGuestCache() []*dto.VMGuestInfo {
	if v := c.vmGuestCache.Load(); v != nil {
		return *v
	}
	return nil
}

// GetGPUCache returns cached GPU metrics.
func (c *CacheStore) GetGPUCache() []*dto.GPUMetrics {
	if v := c.gpuCache.Load(); v != nil {
		return *v
	}
	return nil
}

// GetNetworkCache returns cached network information.
func (c *CacheStore) GetNetworkCache() []dto.NetworkInfo {
	if v := c.networkCache.Load(); v != nil {
		return *v
	}
	return nil
}

// GetZFSPoolsCache returns cached ZFS pool information.
func (c *CacheStore) GetZFSPoolsCache() []dto.ZFSPool {
	if v := c.zfsPoolsCache.Load(); v != nil {
		return *v
	}
	return nil
}

// GetZFSDatasetsCache returns cached ZFS dataset information.
func (c *CacheStore) GetZFSDatasetsCache() []dto.ZFSDataset {
	if v := c.zfsDatasetsCache.Load(); v != nil {
		return *v
	}
	return nil
}

// GetZFSSnapshotsCache returns cached ZFS snapshot information.
func (c *CacheStore) GetZFSSnapshotsCache() []dto.ZFSSnapshot {
	if v := c.zfsSnapshotsCache.Load(); v != nil {
		return *v
	}
	return nil
}

// ---------- Non-collector caches ----------

// GetParityHistoryCache returns parity check history, refreshing from disk when
// the cache is stale (older than parityHistoryCacheTTL).
//
// Parity history is loaded on demand rather than by a periodic collector. The
// previous implementation returned an empty sentinel unconditionally, which made
// the get_parity_history MCP tool always report "no parity check history
// available" even when the log was populated (issue #114). It now reads the real
// parity-checks.log via the parity collector.
func (c *CacheStore) GetParityHistoryCache() *dto.ParityCheckHistory {
	if cached := c.parityHistoryCache.Load(); cached != nil {
		if time.Since(cached.Timestamp) < parityHistoryCacheTTL {
			return cached
		}
	}

	pc := collectors.NewParityCollector()
	history, err := pc.GetParityHistory()
	if err != nil {
		logger.Warning("CacheStore: failed to refresh parity history: %v", err)
		if stale := c.parityHistoryCache.Load(); stale != nil {
			return stale // return stale data if available
		}
		return &dto.ParityCheckHistory{Records: []dto.ParityCheckRecord{}}
	}

	c.parityHistoryCache.Store(history)
	return history
}

// GetNetworkServicesCache returns cached network services status,
// refreshing from disk if the cache is stale (older than networkServicesCacheTTL).
// Generation tracking prevents an in-flight stale read from overwriting a newer
// invalidation or refresh.
func (c *CacheStore) GetNetworkServicesCache() *dto.NetworkServicesStatus {
	if cached := c.networkServicesCache.Load(); cached != nil {
		if time.Since(cached.Timestamp) < networkServicesCacheTTL {
			return cached
		}
	}

	c.networkServicesMu.Lock()
	gen := c.networkServicesGen
	collector := c.networkServicesCollector
	c.networkServicesMu.Unlock()

	if collector == nil {
		collector = collectors.NewSettingsCollector().GetNetworkServicesStatus
	}

	status, err := collector()
	if err != nil {
		logger.Warning("CacheStore: failed to refresh network services: %v", err)
		return c.networkServicesCache.Load() // return stale data if available
	}

	c.networkServicesMu.Lock()
	defer c.networkServicesMu.Unlock()
	if c.networkServicesGen != gen {
		if newer := c.networkServicesCache.Load(); newer != nil {
			return newer
		}
		return status
	}
	if status != nil {
		c.networkServicesCache.Store(status)
	}
	return status
}

// SetNetworkServicesCache replaces the cached network services status snapshot.
func (c *CacheStore) SetNetworkServicesCache(status *dto.NetworkServicesStatus) {
	c.networkServicesMu.Lock()
	c.networkServicesGen++
	c.networkServicesCache.Store(status)
	c.networkServicesMu.Unlock()
}

// InvalidateNetworkServicesCache clears the cached network services status so
// the next read refreshes immediately.
func (c *CacheStore) InvalidateNetworkServicesCache() {
	c.networkServicesMu.Lock()
	c.networkServicesGen++
	c.networkServicesCache.Store(nil)
	c.networkServicesMu.Unlock()
}

// RefreshNetworkServicesCache invalidates any cached snapshot, runs fetch
// outside the lock, and stores the fresh snapshot only if no newer invalidation
// or update occurred concurrently.
func (c *CacheStore) RefreshNetworkServicesCache(fetch func() (*dto.NetworkServicesStatus, error)) {
	c.networkServicesMu.Lock()
	c.networkServicesGen++
	c.networkServicesCache.Store(nil)
	gen := c.networkServicesGen
	if fetch == nil {
		fetch = c.networkServicesCollector
	}
	c.networkServicesMu.Unlock()

	if fetch == nil {
		fetch = collectors.NewSettingsCollector().GetNetworkServicesStatus
	}

	status, err := fetch()
	if err != nil {
		logger.Warning("CacheStore: failed to refresh network services: %v", err)
		return
	}
	if status == nil {
		return
	}

	c.networkServicesMu.Lock()
	if c.networkServicesGen == gen {
		c.networkServicesCache.Store(status)
	}
	c.networkServicesMu.Unlock()
}
