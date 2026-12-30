package controllers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// MaxBatchUpdateContainers is the maximum number of container references accepted
// in a single selective batch update request.
const MaxBatchUpdateContainers = 100

// batchUpdateInspectTimeout bounds each pre-update ContainerInspect call in
// UpdateContainers so a stalled inspect cannot hang the entire batch; tests may
// shorten it.
var batchUpdateInspectTimeout = 10 * time.Second

// ValidateBatchUpdateContainerRefs validates a selective batch container update list.
// It requires between 1 and MaxBatchUpdateContainers references, validates each entry
// with lib.ValidateContainerRef, and returns a deduplicated slice preserving exact
// string casing and first-seen order. Alias deduplication across case-variant hex IDs
// and ID/name pairs is performed in UpdateContainers after Docker resolves each ref.
func ValidateBatchUpdateContainerRefs(refs []string) ([]string, error) {
	if len(refs) == 0 {
		return nil, &DockerUpdateError{
			Stage:         "validate",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: fmt.Sprintf("containers list must contain between 1 and %d container references", MaxBatchUpdateContainers),
			Err:           fmt.Errorf("containers list cannot be empty"),
		}
	}
	if len(refs) > MaxBatchUpdateContainers {
		return nil, &DockerUpdateError{
			Stage:         "validate",
			StatusCode:    http.StatusBadRequest,
			PublicMessage: fmt.Sprintf("containers list exceeds maximum of %d references (got %d)", MaxBatchUpdateContainers, len(refs)),
			Err:           fmt.Errorf("containers list has %d entries, max %d", len(refs), MaxBatchUpdateContainers),
		}
	}

	seen := make(map[string]struct{}, len(refs))
	unique := make([]string, 0, len(refs))
	for i, ref := range refs {
		if err := lib.ValidateContainerRef(ref); err != nil {
			return nil, &DockerUpdateError{
				Stage:         "validate",
				StatusCode:    http.StatusBadRequest,
				PublicMessage: fmt.Sprintf("invalid container reference at index %d: %s", i, err.Error()),
				Err:           fmt.Errorf("invalid container reference at index %d: %w", i, err),
			}
		}
		if _, exists := seen[ref]; exists {
			continue
		}
		seen[ref] = struct{}{}
		unique = append(unique, ref)
	}

	return unique, nil
}

// UpdateContainers sequentially updates a validated, deduplicated subset of containers
// using the existing single-container update orchestration. Per-container failures are
// recorded in the returned ContainerBulkUpdateResult without aborting remaining containers,
// while context cancellation/deadline expiration aborts the loop cleanly (returning any
// partial results recorded so callers can refresh Docker state) and canonical ID/name
// aliases for already-processed containers are skipped without double-updating.
func (dc *DockerController) UpdateContainers(ctx context.Context, refs []string, force bool) (*dto.ContainerBulkUpdateResult, error) {
	uniqueRefs, err := ValidateBatchUpdateContainerRefs(refs)
	if err != nil {
		return nil, err
	}

	if ctx == nil {
		ctx = context.Background()
	}

	logger.Info("Updating %d selected containers (force=%v)", len(uniqueRefs), force)

	result := &dto.ContainerBulkUpdateResult{
		Results:   make([]dto.ContainerUpdateResult, 0, len(uniqueRefs)),
		Timestamp: time.Now(),
	}

	partialResultOrNil := func() *dto.ContainerBulkUpdateResult {
		if len(result.Results) > 0 {
			return result
		}
		return nil
	}

	processedNames := make(map[string]struct{}, len(uniqueRefs))
	processedFullIDs := make(map[string]struct{}, len(uniqueRefs))
	processedShortIDs := make(map[string]struct{}, len(uniqueRefs))

	isRefProcessed := func(ref string) bool {
		if _, ok := processedNames[ref]; ok {
			return true
		}
		if _, ok := processedFullIDs[strings.ToLower(ref)]; ok {
			return true
		}
		if len(ref) == 12 && lib.ValidateContainerID(ref) == nil {
			if _, ok := processedShortIDs[strings.ToLower(ref)]; ok {
				return true
			}
		}
		return false
	}

	recordIdentity := func(fullID, name string) {
		if name != "" {
			processedNames[name] = struct{}{}
		}
		if fullID != "" {
			lower := strings.ToLower(fullID)
			if len(lower) > 12 {
				processedFullIDs[lower] = struct{}{}
			}
			if short := shortID(lower); short != "" {
				processedShortIDs[short] = struct{}{}
			}
		}
	}

	for _, ref := range uniqueRefs {
		if err := ctx.Err(); err != nil {
			return partialResultOrNil(), err
		}

		// Pre-resolve canonical container ID and name before recreation so later
		// aliases in the same batch (e.g. ["plex", "<old-id>"], ["<id>", "plex"],
		// or case-variant hex IDs resolving to the same container) do not update
		// or 404 on the same container a second time, while distinct containers
		// with hex-shaped case-sensitive names are preserved verbatim.
		var origFullID, origName string
		if initErr := dc.initClient(); initErr == nil {
			inspectCtx, cancelInspect := context.WithTimeout(ctx, batchUpdateInspectTimeout)
			inspectRes, inspectErr := dc.client.ContainerInspect(inspectCtx, ref, client.ContainerInspectOptions{})
			cancelInspect()
			if inspectErr == nil {
				origFullID = inspectRes.Container.ID
				origName = strings.TrimPrefix(inspectRes.Container.Name, "/")
				if origName != "" {
					if _, dupName := processedNames[origName]; dupName {
						logger.Debug("Docker: Skipping alias %q resolved to already-processed container %q", ref, origName)
						continue
					}
				}
				if origFullID != "" {
					if _, dupID := processedFullIDs[strings.ToLower(origFullID)]; dupID {
						logger.Debug("Docker: Skipping alias %q resolved to already-processed ID %q", ref, shortID(origFullID))
						continue
					}
				}
				recordIdentity(origFullID, origName)
			} else if ctxErr := ctx.Err(); ctxErr != nil {
				return partialResultOrNil(), ctxErr
			} else if errors.Is(inspectErr, context.DeadlineExceeded) {
				logger.Error("Docker: Timed out inspecting container %s before update: %v", ref, inspectErr)
				failure := dto.ContainerUpdateResult{
					Updated:   false,
					Recreated: false,
					Decision:  "failed",
					Message:   "Timed out inspecting container",
					Timestamp: time.Now(),
				}
				if lib.ValidateContainerID(ref) == nil {
					failure.ContainerID = shortID(ref)
				} else {
					failure.ContainerName = ref
				}
				result.Results = append(result.Results, failure)
				result.Failed++
				continue
			} else if errdefs.IsNotFound(inspectErr) && isRefProcessed(ref) {
				logger.Debug("Docker: Skipping duplicate container alias %q already processed in batch", ref)
				continue
			}
		}

		updateResult, err := dc.UpdateContainerWithOptions(ctx, ref, DockerUpdateOptions{
			Pull:     true,
			Recreate: force,
		})
		if err != nil {
			msg := PublicUpdateErrorMessage(err, "Failed to update container")
			logger.Error("Docker: Failed to update container %s: %v", ref, err)
			failure := dto.ContainerUpdateResult{
				Updated:   false,
				Recreated: false,
				Decision:  "failed",
				Message:   msg,
				Timestamp: time.Now(),
			}
			if origName != "" {
				failure.ContainerName = origName
			}
			if origFullID != "" {
				failure.ContainerID = shortID(origFullID)
			} else if failure.ContainerName == "" {
				if lib.ValidateContainerID(ref) == nil {
					failure.ContainerID = shortID(ref)
				} else {
					failure.ContainerName = ref
				}
			}
			result.Results = append(result.Results, failure)
			result.Failed++
			// The interrupted update may have touched the container, so report it.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return result, ctxErr
			}
			continue
		}

		recordIdentity(updateResult.ContainerID, updateResult.ContainerName)

		result.Results = append(result.Results, *updateResult)
		if updateResult.Updated || updateResult.Recreated {
			result.Succeeded++
		} else {
			result.Skipped++
		}
	}

	logger.Info("Selective batch update complete: %d succeeded, %d failed, %d skipped",
		result.Succeeded, result.Failed, result.Skipped)
	return result, nil
}
