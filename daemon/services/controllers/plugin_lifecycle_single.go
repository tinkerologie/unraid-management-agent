package controllers

import (
	"context"
	"errors"
	"fmt"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/plugininventory"
)

// resolveSinglePluginTarget validates a caller-supplied plugin name, enforces
// protected-plugin guardrails both before and after live inventory lookup, and
// verifies that the resolved runtime symlink is a safe .plg filename.
func (s *PluginLifecycleService) resolveSinglePluginTarget(ctx context.Context, name string) (plugininventory.InstalledPlugin, error) {
	if err := lib.ValidatePluginTargetName(name); err != nil {
		return plugininventory.InstalledPlugin{}, fmt.Errorf("%w: %w", ErrInvalidPluginName, err)
	}
	if lib.IsProtectedPluginName(name) {
		return plugininventory.InstalledPlugin{}, fmt.Errorf("%w: %q cannot be modified through the Management Agent; use Unraid's native Plugin Manager", ErrProtectedPlugin, name)
	}

	installed, found, err := s.resolver.LookupInstalled(ctx, name)
	if err != nil {
		return plugininventory.InstalledPlugin{}, fmt.Errorf("inspect installed plugins: %w", err)
	}
	if !found {
		return plugininventory.InstalledPlugin{}, fmt.Errorf("%w: %q is not installed", ErrPluginNotFound, name)
	}

	if isProtectedInstalledPlugin(installed) {
		return plugininventory.InstalledPlugin{}, fmt.Errorf("%w: %q cannot be modified through the Management Agent; use Unraid's native Plugin Manager", ErrProtectedPlugin, installed.Info.Name)
	}
	if !pluginCheckFilename.MatchString(installed.Link) {
		return plugininventory.InstalledPlugin{}, fmt.Errorf("%w: resolved runtime plugin symlink %q is not a valid .plg filename", ErrInvalidPluginName, installed.Link)
	}
	return installed, nil
}

// reverifySinglePluginTargetByLink re-checks a previously resolved runtime .plg
// symlink under pluginCheckSlot by exact link match so another plugin whose
// manifest name happens to equal the symlink filename cannot be substituted.
func (s *PluginLifecycleService) reverifySinglePluginTargetByLink(ctx context.Context, link string) (plugininventory.InstalledPlugin, error) {
	if !pluginCheckFilename.MatchString(link) {
		return plugininventory.InstalledPlugin{}, fmt.Errorf("%w: resolved runtime plugin symlink %q is not a valid .plg filename", ErrInvalidPluginName, link)
	}
	if lib.IsProtectedPluginName(link) {
		return plugininventory.InstalledPlugin{}, fmt.Errorf("%w: %q cannot be modified through the Management Agent; use Unraid's native Plugin Manager", ErrProtectedPlugin, link)
	}

	installed, found, err := s.resolver.LookupInstalledByLink(ctx, link)
	if err != nil {
		return plugininventory.InstalledPlugin{}, fmt.Errorf("inspect installed plugins: %w", err)
	}
	if !found {
		return plugininventory.InstalledPlugin{}, fmt.Errorf("%w: %q is not installed", ErrPluginNotFound, link)
	}
	if isProtectedInstalledPlugin(installed) {
		return plugininventory.InstalledPlugin{}, fmt.Errorf("%w: %q cannot be modified through the Management Agent; use Unraid's native Plugin Manager", ErrProtectedPlugin, installed.Info.Name)
	}
	return installed, nil
}

func validateSinglePluginUpdateEligibility(installed plugininventory.InstalledPlugin, force bool) error {
	if force {
		return nil
	}
	switch installed.Info.UpdateStatus {
	case pluginUpdateStatusIncompatible, pluginUpdateStatusValidationFailed:
		detail := ""
		if installed.Info.ValidationMessage != "" {
			detail = fmt.Sprintf(" (%s)", installed.Info.ValidationMessage)
		}
		return fmt.Errorf("%w: %q has status %q%s (pass force=true to override)", ErrPluginUpdateBlocked, installed.Info.Name, installed.Info.UpdateStatus, detail)
	default:
		return nil
	}
}

// UpdatePlugin resolves an installed user plugin by manifest name, runtime .plg
// symlink filename, or symlink stem, enforces protected-plugin and update
// compatibility/validation guardrails, and launches an asynchronous update.
func (s *PluginLifecycleService) UpdatePlugin(ctx context.Context, name string, force bool) (dto.PluginOperation, error) {
	installed, err := s.resolveSinglePluginTarget(ctx, name)
	if err != nil {
		return dto.PluginOperation{}, err
	}

	if err := validateSinglePluginUpdateEligibility(installed, force); err != nil {
		return dto.PluginOperation{}, err
	}

	initial := dto.PluginOperation{
		Action:   dto.PluginOperationActionUpdate,
		Target:   installed.Info.Name,
		Filename: installed.Link,
		URL:      installed.Info.URL,
		Forced:   force,
	}

	return s.startOperation(initial, func(opCtx context.Context, handle *operationHandle) {
		// Re-verify the exact runtime link and eligibility under pluginCheckSlot so
		// a concurrent check or removal cannot make the pre-slot guard stale and an
		// unrelated plugin named after the link filename cannot be substituted.
		current, err := s.reverifySinglePluginTargetByLink(opCtx, installed.Link)
		if err != nil {
			if errors.Is(opCtx.Err(), context.Canceled) {
				handle.SetOutcome(dto.PluginOperationStatusCancelled, "operation cancelled")
				return
			}
			handle.SetOutcome(dto.PluginOperationStatusFailed, err.Error())
			return
		}
		if err := validateSinglePluginUpdateEligibility(current, force); err != nil {
			handle.SetOutcome(dto.PluginOperationStatusFailed, err.Error())
			return
		}
		s.runSinglePluginCommand(opCtx, handle, "update", current.Link)
	})
}

// RemovePlugin resolves an installed user plugin by manifest name, runtime .plg
// symlink filename, or symlink stem, enforces protected-plugin guardrails, and
// launches an asynchronous removal.
func (s *PluginLifecycleService) RemovePlugin(ctx context.Context, name string) (dto.PluginOperation, error) {
	installed, err := s.resolveSinglePluginTarget(ctx, name)
	if err != nil {
		return dto.PluginOperation{}, err
	}

	initial := dto.PluginOperation{
		Action:   dto.PluginOperationActionRemove,
		Target:   installed.Info.Name,
		Filename: installed.Link,
		URL:      installed.Info.URL,
	}

	return s.startOperation(initial, func(opCtx context.Context, handle *operationHandle) {
		current, err := s.reverifySinglePluginTargetByLink(opCtx, installed.Link)
		if err != nil {
			if errors.Is(opCtx.Err(), context.Canceled) {
				handle.SetOutcome(dto.PluginOperationStatusCancelled, "operation cancelled")
				return
			}
			handle.SetOutcome(dto.PluginOperationStatusFailed, err.Error())
			return
		}
		s.runSinglePluginCommand(opCtx, handle, "remove", current.Link)
	})
}

func (s *PluginLifecycleService) runSinglePluginCommand(opCtx context.Context, handle *operationHandle, subcommand, link string) {
	handle.RecordAffectedLink(link)
	err := handle.RunCommand(opCtx, subcommand, link)
	switch {
	case err == nil:
		handle.SetOutcome(dto.PluginOperationStatusSucceeded, "")
	case errors.Is(opCtx.Err(), context.Canceled):
		handle.SetOutcome(dto.PluginOperationStatusCancelled, "operation cancelled")
	case errors.Is(err, context.DeadlineExceeded):
		handle.SetOutcome(dto.PluginOperationStatusFailed, fmt.Sprintf("plugin %s timed out after %v", subcommand, s.commandTimeout))
	default:
		handle.SetOutcome(dto.PluginOperationStatusFailed, err.Error())
	}
}
