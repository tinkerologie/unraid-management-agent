package controllers

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
)

// MaxBatchUpdateContainers is the maximum number of container references accepted
// in a single selective batch update request.
const MaxBatchUpdateContainers = 100

// ValidateBatchUpdateContainerRefs validates a selective batch container update list.
// It requires between 1 and MaxBatchUpdateContainers references, validates each entry
// with lib.ValidateContainerRef, and returns a deduplicated slice preserving first-seen order.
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
// recorded in the returned ContainerBulkUpdateResult without aborting remaining containers.
func (dc *DockerController) UpdateContainers(ctx context.Context, refs []string, force bool) (*dto.ContainerBulkUpdateResult, error) {
	uniqueRefs, err := ValidateBatchUpdateContainerRefs(refs)
	if err != nil {
		return nil, err
	}

	logger.Info("Updating %d selected containers (force=%v)", len(uniqueRefs), force)

	result := &dto.ContainerBulkUpdateResult{
		Results:   make([]dto.ContainerUpdateResult, 0, len(uniqueRefs)),
		Timestamp: time.Now(),
	}

	for _, ref := range uniqueRefs {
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
			if lib.ValidateContainerID(ref) == nil {
				failure.ContainerID = shortID(ref)
			} else {
				failure.ContainerName = ref
			}
			result.Results = append(result.Results, failure)
			result.Failed++
			continue
		}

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
