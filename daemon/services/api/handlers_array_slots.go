package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/gorilla/mux"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// requireArraySlotCredential enforces strict verified-bearer authentication on
// array slot assignment endpoints: read-only mode and unauthenticated callers
// (including when ALLOW_UNAUTHENTICATED_WRITES=true) are rejected with 403
// Forbidden and Cache-Control: no-store.
func (s *Server) requireArraySlotCredential(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if s.ctx != nil && s.ctx.ReadOnly {
		respondWithError(w, http.StatusForbidden, "Array slot assignment is disabled in read-only mode")
		return false
	}
	if !hasVerifiedCredential(r.Context()) {
		respondWithError(w, http.StatusForbidden, "Array slot assignment requires a verified bearer API token")
		return false
	}
	return true
}

// handleAssignArraySlot godoc
//
//	@Summary		Assign an assignable disk to an array slot
//	@Description	Assign a physical drive from live devs.ini to a canonical Data or Parity array slot (e.g. disk1, parity, parity2) via emhttpd while the array is STOPPED. Requires a verified bearer API token even when ALLOW_UNAUTHENTICATED_WRITES is enabled.
//	@Tags			Array
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			slot	path		string							true	"Canonical Unraid array slot name (e.g. disk1, parity, parity2)"
//	@Param			request	body		dto.ArraySlotAssignRequest		true	"Array slot assignment payload"
//	@Success		200		{object}	dto.ArraySlotAssignmentResponse	"Verified array slot assignment"
//	@Failure		400		{object}	dto.Response					"Invalid request payload, slot name, or disk_id not present in live devs.ini"
//	@Failure		401		{object}	dto.Response					"Unauthorized"
//	@Failure		403		{object}	dto.Response					"Verified bearer API token required or read-only mode active"
//	@Failure		404		{object}	dto.Response					"Canonical array slot not found in disks.ini"
//	@Failure		409		{object}	dto.Response					"Array is not STOPPED, slot is non-array (Flash/Boot/Cache), slot is occupied without force=true, or Parity slot requires allow_parity=true"
//	@Failure		413		{object}	dto.Response					"Request body too large"
//	@Failure		502		{object}	dto.Response					"emhttpd rejected or failed to confirm slot assignment"
//	@Failure		503		{object}	dto.Response					"var.ini, disks.ini, devs.ini, or emhttpd socket unavailable"
//	@Router			/array/slots/{slot} [put]
func (s *Server) handleAssignArraySlot(w http.ResponseWriter, r *http.Request) {
	if !s.requireArraySlotCredential(w, r) {
		return
	}

	slot := mux.Vars(r)["slot"]
	logger.Info("API: Assigning disk to array slot %q", slot)

	var req dto.ArraySlotAssignRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	resp, err := s.GetArraySlotController().AssignSlot(r.Context(), slot, &req)
	if err != nil {
		respondArraySlotError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, resp)
}

// handleUnassignArraySlot godoc
//
//	@Summary		Unassign a disk from an array slot
//	@Description	Clear a canonical Data or Parity array slot (e.g. disk1, parity, parity2) via emhttpd while the array is STOPPED. Requires a verified bearer API token even when ALLOW_UNAUTHENTICATED_WRITES is enabled.
//	@Tags			Array
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			slot	path		string							true	"Canonical Unraid array slot name (e.g. disk1, parity, parity2)"
//	@Param			request	body		dto.ArraySlotUnassignRequest	false	"Optional unassign options (allow_parity required for Parity slots)"
//	@Success		200		{object}	dto.ArraySlotAssignmentResponse	"Verified cleared array slot"
//	@Failure		400		{object}	dto.Response					"Invalid request payload or slot name"
//	@Failure		401		{object}	dto.Response					"Unauthorized"
//	@Failure		403		{object}	dto.Response					"Verified bearer API token required or read-only mode active"
//	@Failure		404		{object}	dto.Response					"Canonical array slot not found in disks.ini"
//	@Failure		409		{object}	dto.Response					"Array is not STOPPED, slot is non-array (Flash/Boot/Cache), or Parity slot requires allow_parity=true"
//	@Failure		413		{object}	dto.Response					"Request body too large"
//	@Failure		502		{object}	dto.Response					"emhttpd rejected or failed to confirm slot unassignment"
//	@Failure		503		{object}	dto.Response					"var.ini, disks.ini, or emhttpd socket unavailable"
//	@Router			/array/slots/{slot} [delete]
func (s *Server) handleUnassignArraySlot(w http.ResponseWriter, r *http.Request) {
	if !s.requireArraySlotCredential(w, r) {
		return
	}

	slot := mux.Vars(r)["slot"]
	logger.Info("API: Unassigning array slot %q", slot)

	var req dto.ArraySlotUnassignRequest
	if !decodeOptionalStrictJSON(w, r, &req) {
		return
	}

	resp, err := s.GetArraySlotController().UnassignSlot(r.Context(), slot, &req)
	if err != nil {
		respondArraySlotError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, resp)
}

func decodeOptionalStrictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r == nil || r.Body == nil {
		return true
	}

	limited := http.MaxBytesReader(w, r.Body, maxStrictJSONBodyBytes)
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			respondJSON(w, http.StatusRequestEntityTooLarge, dto.Response{
				Success:   false,
				Message:   fmt.Sprintf("Request body too large: exceeds %d bytes", maxBytesErr.Limit),
				Timestamp: time.Now(),
			})
			return false
		}
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   fmt.Sprintf("Invalid request body: %v", err),
			Timestamp: time.Now(),
		})
		return false
	}

	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			respondJSON(w, http.StatusRequestEntityTooLarge, dto.Response{
				Success:   false,
				Message:   fmt.Sprintf("Request body too large: exceeds %d bytes", maxBytesErr.Limit),
				Timestamp: time.Now(),
			})
			return false
		}
		respondJSON(w, http.StatusBadRequest, dto.Response{
			Success:   false,
			Message:   "Invalid request body: unexpected trailing data",
			Timestamp: time.Now(),
		})
		return false
	}

	return true
}

func respondArraySlotError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, controllers.ErrInvalidRequest):
		respondWithError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, controllers.ErrNotFound):
		respondWithError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, controllers.ErrConflict):
		respondWithError(w, http.StatusConflict, err.Error())
	case errors.Is(err, controllers.ErrUnavailable):
		respondWithError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, controllers.ErrUpstream):
		respondWithError(w, http.StatusBadGateway, err.Error())
	default:
		logger.Error("API: Array slot operation failed: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Internal array slot error")
	}
}
