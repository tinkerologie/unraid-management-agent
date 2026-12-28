package controllers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/plugininventory"
)

// PluginUpdateAllResult holds the outcome of UpdateAllPlugins: either a newly
// launched async batch operation (Started == true) or a synchronous summary of
// skipped plugins (Started == false) when zero plugins are eligible.
type PluginUpdateAllResult struct {
	Started   bool
	Operation dto.PluginOperation
	Skipped   []dto.PluginOperationItem
}

// UpdateAllPlugins inspects the live installed plugin inventory, skips
// protected, incompatible, and validation-failed plugins with recorded reasons,
// and sequentially updates all eligible plugins with update_available status in
// a single tracked asynchronous operation. When zero plugins are eligible, no
// background operation is started and Started is false.
func (s *PluginLifecycleService) UpdateAllPlugins(ctx context.Context) (PluginUpdateAllResult, error) {
	if err := s.checkAvailableForMutation(); err != nil {
		return PluginUpdateAllResult{}, err
	}

	installed, err := s.resolver.ResolveInstalled(ctx)
	if err != nil {
		return PluginUpdateAllResult{}, fmt.Errorf("inspect installed plugins: %w", err)
	}

	eligible, skipped := classifyBatchUpdateTargets(installed)
	if len(eligible) == 0 {
		return PluginUpdateAllResult{
			Started: false,
			Skipped: skipped,
		}, nil
	}

	initial := dto.PluginOperation{
		Action:  dto.PluginOperationActionUpdateAll,
		Results: skipped,
	}

	op, err := s.startOperation(initial, func(opCtx context.Context, handle *operationHandle) {
		s.runBatchUpdates(opCtx, handle)
	})
	if err != nil {
		return PluginUpdateAllResult{}, err
	}

	return PluginUpdateAllResult{
		Started:   true,
		Operation: op,
		Skipped:   skipped,
	}, nil
}

func (s *PluginLifecycleService) runBatchUpdates(
	opCtx context.Context,
	handle *operationHandle,
) {
	// Re-inspect live inventory after acquiring pluginCheckSlot so any candidate
	// changes (such as a concurrent check marking an update incompatible or
	// validation_failed) are honored before invoking the native updater.
	freshInstalled, err := s.resolver.ResolveInstalled(opCtx)
	if err != nil {
		if errors.Is(opCtx.Err(), context.Canceled) {
			handle.SetOutcome(dto.PluginOperationStatusCancelled, "operation cancelled")
			return
		}
		handle.SetOutcome(dto.PluginOperationStatusFailed, fmt.Sprintf("inspect installed plugins: %v", err))
		return
	}
	freshEligible, freshSkipped := classifyBatchUpdateTargets(freshInstalled)
	handle.SetResults(freshSkipped)
	if len(freshEligible) == 0 {
		handle.SetOutcome(dto.PluginOperationStatusSucceeded, "")
		return
	}

	failedNames := make([]string, 0)
	for _, item := range freshEligible {
		if opCtx.Err() != nil {
			handle.SetOutcome(dto.PluginOperationStatusCancelled, "operation cancelled")
			return
		}
		handle.RecordAffectedLink(item.Link)
		err := handle.RunCommand(opCtx, "update", item.Link)
		if err != nil {
			if errors.Is(opCtx.Err(), context.Canceled) {
				handle.AddResult(dto.PluginOperationItem{
					Name:            item.Info.Name,
					Filename:        item.Link,
					Status:          dto.PluginBatchItemStatusCancelled,
					PreviousVersion: item.Info.Version,
					TargetVersion:   item.Info.LatestVersion,
					Reason:          "operation cancelled while update was in progress",
				})
				handle.SetOutcome(dto.PluginOperationStatusCancelled, "operation cancelled")
				return
			}
			errMsg := err.Error()
			if errors.Is(err, context.DeadlineExceeded) {
				errMsg = fmt.Sprintf("plugin update timed out after %v", s.commandTimeout)
			}
			failedNames = append(failedNames, item.Info.Name)
			handle.AddResult(dto.PluginOperationItem{
				Name:            item.Info.Name,
				Filename:        item.Link,
				Status:          dto.PluginBatchItemStatusFailed,
				PreviousVersion: item.Info.Version,
				TargetVersion:   item.Info.LatestVersion,
				Error:           errMsg,
			})
			continue
		}
		handle.AddResult(dto.PluginOperationItem{
			Name:            item.Info.Name,
			Filename:        item.Link,
			Status:          dto.PluginBatchItemStatusSucceeded,
			PreviousVersion: item.Info.Version,
			TargetVersion:   item.Info.LatestVersion,
		})
	}

	if len(failedNames) > 0 {
		handle.SetOutcome(
			dto.PluginOperationStatusFailed,
			fmt.Sprintf("%d of %d plugin updates failed (%s)", len(failedNames), len(freshEligible), strings.Join(failedNames, ", ")),
		)
		return
	}
	handle.SetOutcome(dto.PluginOperationStatusSucceeded, "")
}

func (s *PluginLifecycleService) checkAvailableForMutation() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return ErrServiceClosed
	}
	s.pruneExpiredLocked(s.now())
	if s.activeOpID != "" {
		return &OperationInProgressError{ActiveOperationID: s.activeOpID}
	}
	return nil
}

func classifyBatchUpdateTargets(installed []plugininventory.InstalledPlugin) ([]plugininventory.InstalledPlugin, []dto.PluginOperationItem) {
	eligible := make([]plugininventory.InstalledPlugin, 0)
	skipped := make([]dto.PluginOperationItem, 0)

	for _, item := range installed {
		switch item.Info.UpdateStatus {
		case pluginUpdateStatusAvailable:
			if isProtectedInstalledPlugin(item) {
				skipped = append(skipped, newSkippedBatchItem(item, protectedBatchSkipReason(item)))
				continue
			}
			if !pluginCheckFilename.MatchString(item.Link) {
				skipped = append(skipped, newSkippedBatchItem(item, fmt.Sprintf("invalid runtime plugin filename %q", item.Link)))
				continue
			}
			eligible = append(eligible, item)
		case pluginUpdateStatusIncompatible:
			reason := "update is incompatible with the installed Unraid OS version"
			if isProtectedInstalledPlugin(item) {
				reason = protectedBatchSkipReason(item)
			}
			skipped = append(skipped, newSkippedBatchItem(item, reason))
		case pluginUpdateStatusValidationFailed:
			reason := "candidate plugin manifest failed validation"
			if msg := strings.TrimSpace(item.Info.ValidationMessage); msg != "" {
				reason = fmt.Sprintf("candidate plugin manifest failed validation: %s", msg)
			}
			if isProtectedInstalledPlugin(item) {
				reason = protectedBatchSkipReason(item)
			}
			skipped = append(skipped, newSkippedBatchItem(item, reason))
		}
	}

	return eligible, skipped
}

func protectedBatchSkipReason(item plugininventory.InstalledPlugin) string {
	return fmt.Sprintf("protected plugin %q must be updated through Unraid's native Plugin Manager", item.Info.Name)
}

func newSkippedBatchItem(item plugininventory.InstalledPlugin, reason string) dto.PluginOperationItem {
	return dto.PluginOperationItem{
		Name:            item.Info.Name,
		Filename:        item.Link,
		Status:          dto.PluginBatchItemStatusSkipped,
		PreviousVersion: item.Info.Version,
		TargetVersion:   item.Info.LatestVersion,
		Reason:          reason,
	}
}
