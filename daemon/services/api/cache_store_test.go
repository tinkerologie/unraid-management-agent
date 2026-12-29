package api

import (
	"testing"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
)

func TestGetDockerCacheMerge(t *testing.T) {
	var cs CacheStore
	containers := []dto.ContainerInfo{
		{ID: "abc123", Name: "plex"},
		{ID: "def456", Name: "sonarr"},
	}
	cs.dockerCache.Store(&containers)

	// No updates cache yet → all unknown, raw slice untouched.
	got := cs.GetDockerCache()
	for _, c := range got {
		if c.UpdateStatus != dto.UpdateStatusUnknown {
			t.Errorf("%s: status = %q, want unknown", c.Name, c.UpdateStatus)
		}
	}
	if containers[0].UpdateStatus != "" {
		t.Error("raw stored slice was mutated")
	}

	// Publish update result for plex only, with a non-zero Timestamp.
	cs.dockerUpdatesCache.Store(&dto.ContainerUpdatesResult{
		Containers: []dto.ContainerUpdateInfo{
			{ContainerID: "abc123", ContainerName: "plex", CurrentDigest: "sha256:a", LatestDigest: "sha256:b", UpdateAvailable: true},
		},
		TotalCount: 1, UpdatesAvailable: 1, Timestamp: time.Now(),
	})

	got = cs.GetDockerCache()
	byName := map[string]dto.ContainerInfo{}
	for _, c := range got {
		byName[c.Name] = c
	}
	if byName["plex"].UpdateStatus != dto.UpdateStatusAvailable {
		t.Errorf("plex status = %q, want update_available", byName["plex"].UpdateStatus)
	}
	if byName["plex"].UpdateAvailable == nil || !*byName["plex"].UpdateAvailable {
		t.Error("plex UpdateAvailable should be non-nil true")
	}
	if byName["plex"].UpdateChecked == nil {
		t.Error("plex UpdateChecked should be non-nil when Timestamp is set")
	}
	if byName["sonarr"].UpdateStatus != dto.UpdateStatusUnknown {
		t.Errorf("sonarr status = %q, want unknown", byName["sonarr"].UpdateStatus)
	}
	if byName["sonarr"].UpdateChecked != nil {
		t.Error("sonarr UpdateChecked should be nil for unmatched container")
	}
}

func TestNetworkServicesCache_StaleReadDoesNotOverwriteConcurrentRefresh(t *testing.T) {
	var cs CacheStore

	staleStarted := make(chan struct{})
	releaseStale := make(chan struct{})

	staleSnapshot := &dto.NetworkServicesStatus{
		SSH:       dto.NetworkServiceInfo{Name: "SSH", Enabled: true, Running: true, Port: 22},
		Timestamp: time.Now(),
	}
	freshSnapshot := &dto.NetworkServicesStatus{
		SSH:       dto.NetworkServiceInfo{Name: "SSH", Enabled: true, Running: true, Port: 2222},
		Timestamp: time.Now(),
	}

	cs.networkServicesCollector = func() (*dto.NetworkServicesStatus, error) {
		close(staleStarted)
		<-releaseStale
		return staleSnapshot, nil
	}

	readResultCh := make(chan *dto.NetworkServicesStatus, 1)
	go func() {
		readResultCh <- cs.GetNetworkServicesCache()
	}()

	// Wait until the earlier GetNetworkServicesCache call is mid-collection.
	<-staleStarted

	// Perform an explicit refresh while the stale read is still in flight.
	cs.RefreshNetworkServicesCache(func() (*dto.NetworkServicesStatus, error) {
		return freshSnapshot, nil
	})

	// Unblock the earlier stale read.
	close(releaseStale)
	gotFromStaleCall := <-readResultCh

	if gotFromStaleCall == nil || gotFromStaleCall.SSH.Port != 2222 {
		t.Fatalf("stale GetNetworkServicesCache returned %+v, want newer port 2222", gotFromStaleCall)
	}

	// Cache must still hold the fresh snapshot, never overwritten by the stale read.
	cached := cs.GetNetworkServicesCache()
	if cached == nil || cached.SSH.Port != 2222 {
		t.Fatalf("cached snapshot = %+v, want fresh port 2222", cached)
	}
}

func TestNetworkServicesCache_StaleReadDoesNotOverwriteConcurrentInvalidation(t *testing.T) {
	var cs CacheStore

	staleStarted := make(chan struct{})
	releaseStale := make(chan struct{})
	var callNum int

	cs.networkServicesCollector = func() (*dto.NetworkServicesStatus, error) {
		callNum++
		if callNum == 1 {
			close(staleStarted)
			<-releaseStale
			return &dto.NetworkServicesStatus{
				SSH:       dto.NetworkServiceInfo{Name: "SSH", Enabled: true, Running: true, Port: 22},
				Timestamp: time.Now(),
			}, nil
		}
		return &dto.NetworkServicesStatus{
			SSH:       dto.NetworkServiceInfo{Name: "SSH", Enabled: true, Running: true, Port: 2202},
			Timestamp: time.Now(),
		}, nil
	}

	done := make(chan *dto.NetworkServicesStatus, 1)
	go func() {
		done <- cs.GetNetworkServicesCache()
	}()

	<-staleStarted
	cs.InvalidateNetworkServicesCache()
	close(releaseStale)
	<-done

	// Stale read must NOT have populated the invalidated cache.
	if stored := cs.networkServicesCache.Load(); stored != nil {
		t.Fatalf("expected cache to remain invalidated (nil), got %+v", stored)
	}

	// Subsequent read triggers a fresh collection and populates port 2202.
	fresh := cs.GetNetworkServicesCache()
	if fresh == nil || fresh.SSH.Port != 2202 {
		t.Fatalf("fresh GetNetworkServicesCache = %+v, want port 2202", fresh)
	}
}

func TestNetworkServicesCache_StaleRefreshDoesNotOverwriteNewerSet(t *testing.T) {
	var cs CacheStore

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})

	newer := &dto.NetworkServicesStatus{
		SSH:       dto.NetworkServiceInfo{Name: "SSH", Enabled: false, Running: false, Port: 2299},
		Timestamp: time.Now(),
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		cs.RefreshNetworkServicesCache(func() (*dto.NetworkServicesStatus, error) {
			close(refreshStarted)
			<-releaseRefresh
			return &dto.NetworkServicesStatus{
				SSH:       dto.NetworkServiceInfo{Name: "SSH", Enabled: true, Running: true, Port: 22},
				Timestamp: time.Now(),
			}, nil
		})
	}()

	<-refreshStarted
	cs.SetNetworkServicesCache(newer)
	close(releaseRefresh)
	<-done

	cached := cs.GetNetworkServicesCache()
	if cached == nil || cached.SSH.Port != 2299 || cached.SSH.Enabled {
		t.Fatalf("cached snapshot = %+v, want newer snapshot (enabled=false port=2299)", cached)
	}
}
