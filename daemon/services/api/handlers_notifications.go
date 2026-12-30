package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"github.com/tinkerologie/unraid-management-agent/daemon/constants"
	"github.com/tinkerologie/unraid-management-agent/daemon/domain"
	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/lib"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

// RefreshNotificationsCache installs a fresh NotificationList snapshot into the
// server cache (using the precomputed post-mutation snapshot when provided, or
// reading from disk when called without one) and publishes it to the Hub so
// WebSocket clients receive immediate updates.
func (s *Server) RefreshNotificationsCache(snapshots ...*dto.NotificationList) *dto.NotificationList {
	var list *dto.NotificationList
	if len(snapshots) > 0 && snapshots[0] != nil {
		list = snapshots[0]
	} else {
		list = controllers.CollectNotificationList()
	}

	s.notificationsPublishMu.Lock()
	defer s.notificationsPublishMu.Unlock()

	if s.StoreNotificationsCache(list) {
		s.markInstalled(constants.TopicNotificationsUpdate.Name, list.Timestamp)
		if s.ctx != nil && s.ctx.Hub != nil {
			domain.Publish(s.ctx.Hub, constants.TopicNotificationsUpdate, list)
		}
	}
	return s.GetNotificationsCache()
}

// handleNotifications godoc
//
//	@Summary		Get all notifications
//	@Description	Read all notifications with overview counts, optionally filtered by importance ("normal" and "info" are normalized equivalently)
//	@Tags			Notifications
//	@Produce		json
//	@Param			importance	query		string					false	"Filter by importance level (alert, warning, info, normal)"
//	@Success		200			{object}	dto.NotificationList	"Notifications with overview"
//	@Router			/notifications [get]
func (s *Server) handleNotifications(w http.ResponseWriter, r *http.Request) {
	cached := s.GetNotificationsCache()

	if cached == nil {
		respondJSON(w, http.StatusOK, &dto.NotificationList{
			Overview: dto.NotificationOverview{
				Unread:  dto.NotificationCounts{},
				Archive: dto.NotificationCounts{},
			},
			Notifications: []dto.Notification{},
			Timestamp:     time.Now(),
		})
		return
	}

	// Filter by importance if specified without mutating the shared cached NotificationList.
	importance := r.URL.Query().Get("importance")
	if importance != "" {
		want := lib.NormalizeNotificationImportance(importance)
		filtered := []dto.Notification{}
		for _, n := range cached.Notifications {
			if lib.NormalizeNotificationImportance(n.Importance) == want {
				filtered = append(filtered, n)
			}
		}
		respondJSON(w, http.StatusOK, &dto.NotificationList{
			Overview:      cached.Overview,
			Notifications: filtered,
			Timestamp:     cached.Timestamp,
		})
		return
	}

	respondJSON(w, http.StatusOK, cached)
}

// handleNotificationsUnread godoc
//
//	@Summary		Get unread notifications
//	@Description	Read only unread notifications
//	@Tags			Notifications
//	@Produce		json
//	@Success		200	{object}	map[string]interface{}	"Unread notifications with count"
//	@Router			/notifications/unread [get]
func (s *Server) handleNotificationsUnread(w http.ResponseWriter, _ *http.Request) {
	notificationList := s.GetNotificationsCache()

	if notificationList == nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"notifications": []dto.Notification{},
			"count":         0,
		})
		return
	}

	unread := []dto.Notification{}
	for _, n := range notificationList.Notifications {
		if n.Type == "unread" {
			unread = append(unread, n)
		}
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"notifications": unread,
		"count":         len(unread),
	})
}

// handleNotificationsArchive godoc
//
//	@Summary		Get archived notifications
//	@Description	Read only archived notifications
//	@Tags			Notifications
//	@Produce		json
//	@Success		200	{object}	map[string]interface{}	"Archived notifications with count"
//	@Router			/notifications/archive [get]
func (s *Server) handleNotificationsArchive(w http.ResponseWriter, _ *http.Request) {
	notificationList := s.GetNotificationsCache()

	if notificationList == nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"notifications": []dto.Notification{},
			"count":         0,
		})
		return
	}

	archived := []dto.Notification{}
	for _, n := range notificationList.Notifications {
		if n.Type == "archive" {
			archived = append(archived, n)
		}
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"notifications": archived,
		"count":         len(archived),
	})
}

// handleNotificationsOverview godoc
//
//	@Summary		Get notification counts
//	@Description	Read only the notification overview counts
//	@Tags			Notifications
//	@Produce		json
//	@Success		200	{object}	dto.NotificationOverview	"Notification counts by category"
//	@Router			/notifications/overview [get]
func (s *Server) handleNotificationsOverview(w http.ResponseWriter, _ *http.Request) {
	notificationList := s.GetNotificationsCache()

	if notificationList == nil {
		respondJSON(w, http.StatusOK, dto.NotificationOverview{
			Unread:  dto.NotificationCounts{},
			Archive: dto.NotificationCounts{},
		})
		return
	}

	respondJSON(w, http.StatusOK, notificationList.Overview)
}

// handleNotificationsWarningsAndAlerts godoc
//
//	@Summary		Get deduplicated unread warnings and alerts
//	@Description	Read deduplicated unread warning and alert notifications ordered newest-first
//	@Tags			Notifications
//	@Produce		json
//	@Param			limit	query		int								false	"Maximum notifications to return (1-200, default 50)"
//	@Success		200		{object}	dto.WarningsAndAlertsResponse	"Deduplicated unread warnings and alerts"
//	@Failure		400		{object}	dto.Response					"Invalid limit parameter"
//	@Router			/notifications/warnings-and-alerts [get]
func (s *Server) handleNotificationsWarningsAndAlerts(w http.ResponseWriter, r *http.Request) {
	limit := controllers.DefaultWarningsAndAlertsLimit
	if r.URL.Query().Has("limit") {
		raw := r.URL.Query().Get("limit")
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 || parsed > controllers.MaxWarningsAndAlertsLimit {
			respondWithError(w, http.StatusBadRequest, fmt.Sprintf(
				"Invalid limit parameter: must be an integer between 1 and %d",
				controllers.MaxWarningsAndAlertsLimit,
			))
			return
		}
		limit = parsed
	}

	cached := s.GetNotificationsCache()
	if cached == nil {
		respondJSON(w, http.StatusOK, dto.WarningsAndAlertsResponse{
			Notifications: []dto.Notification{},
			Count:         0,
			TotalUnique:   0,
			Timestamp:     time.Now(),
		})
		return
	}

	items, totalUnique := controllers.FilterWarningsAndAlerts(cached.Notifications, limit)
	ts := cached.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	respondJSON(w, http.StatusOK, dto.WarningsAndAlertsResponse{
		Notifications: items,
		Count:         len(items),
		TotalUnique:   totalUnique,
		Timestamp:     ts,
	})
}

// handleNotificationByID godoc
//
//	@Summary		Get notification by ID
//	@Description	Read a specific notification by its ID
//	@Tags			Notifications
//	@Produce		json
//	@Param			id	path		string				true	"Notification ID"
//	@Success		200	{object}	dto.Notification	"Notification details"
//	@Failure		404	{object}	dto.Response		"Notification not found"
//	@Router			/notifications/{id} [get]
func (s *Server) handleNotificationByID(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	notificationList := s.GetNotificationsCache()

	if notificationList == nil {
		respondWithError(w, http.StatusNotFound, "Notification not found")
		return
	}

	for _, n := range notificationList.Notifications {
		if n.ID == id {
			respondJSON(w, http.StatusOK, n)
			return
		}
	}

	respondWithError(w, http.StatusNotFound, "Notification not found")
}

// handleCreateNotification godoc
//
//	@Summary		Create notification
//	@Description	Create a new system notification, optionally deduplicating against live unread notifications when if_unique is true
//	@Tags			Notifications
//	@Accept			json
//	@Produce		json
//	@Param			notification	body		dto.NotificationCreateRequest	true	"Notification data"
//	@Success		201				{object}	dto.NotificationCreateResponse	"Notification created"
//	@Success		200				{object}	dto.NotificationCreateResponse	"Duplicate unread notification suppressed (if_unique=true)"
//	@Failure		400				{object}	dto.Response					"Invalid request"
//	@Failure		403				{object}	map[string]string				"Network write lock active"
//	@Failure		413				{object}	dto.Response					"Request body too large"
//	@Failure		500				{object}	dto.Response					"Failed to create notification"
//	@Router			/notifications [post]
func (s *Server) handleCreateNotification(w http.ResponseWriter, r *http.Request) {
	var req dto.NotificationCreateRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	if strings.TrimSpace(req.Title) == "" {
		respondWithError(w, http.StatusBadRequest, "Title is required")
		return
	}

	if req.Importance == "" {
		req.Importance = "info"
	}

	res, err := controllers.CreateNotificationWithOptions(
		req.Title,
		req.Subject,
		req.Description,
		req.Importance,
		req.Link,
		req.IfUnique,
	)
	if err != nil {
		if errors.Is(err, controllers.ErrInvalidNotificationInput) {
			respondWithError(w, http.StatusBadRequest, err.Error())
			return
		}
		logger.Error("API: Failed to create notification: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to create notification")
		return
	}

	if res.Created {
		s.RefreshNotificationsCache(res.Snapshot)
		respondJSON(w, http.StatusCreated, res)
		return
	}

	respondJSON(w, http.StatusOK, res)
}

// handleArchiveNotification godoc
//
//	@Summary		Archive notification
//	@Description	Archive a specific notification by ID
//	@Tags			Notifications
//	@Produce		json
//	@Param			id	path		string				true	"Notification ID"
//	@Success		200	{object}	map[string]string	"Notification archived"
//	@Failure		400	{object}	dto.Response		"Invalid notification ID"
//	@Failure		403	{object}	map[string]string	"Network write lock active"
//	@Failure		500	{object}	dto.Response		"Failed to archive"
//	@Router			/notifications/{id}/archive [post]
func (s *Server) handleArchiveNotification(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	snapshot, err := controllers.ArchiveNotificationWithSnapshot(id)
	if err != nil {
		if errors.Is(err, controllers.ErrInvalidNotificationInput) {
			respondWithError(w, http.StatusBadRequest, err.Error())
			return
		}
		logger.Error("API: Failed to archive notification %q: %v", id, err)
		respondWithError(w, http.StatusInternalServerError, "Failed to archive notification")
		return
	}

	s.RefreshNotificationsCache(snapshot)
	respondJSON(w, http.StatusOK, map[string]string{"message": "Notification archived successfully"})
}

// handleUnarchiveNotification godoc
//
//	@Summary		Unarchive notification
//	@Description	Unarchive a specific notification by ID
//	@Tags			Notifications
//	@Produce		json
//	@Param			id	path		string				true	"Notification ID"
//	@Success		200	{object}	map[string]string	"Notification unarchived"
//	@Failure		400	{object}	dto.Response		"Invalid notification ID"
//	@Failure		403	{object}	map[string]string	"Network write lock active"
//	@Failure		409	{object}	dto.Response		"Unread notification already exists"
//	@Failure		500	{object}	dto.Response		"Failed to unarchive"
//	@Router			/notifications/{id}/unarchive [post]
func (s *Server) handleUnarchiveNotification(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	snapshot, err := controllers.UnarchiveNotificationWithSnapshot(id)
	if err != nil {
		if errors.Is(err, controllers.ErrInvalidNotificationInput) {
			respondWithError(w, http.StatusBadRequest, err.Error())
			return
		}
		if errors.Is(err, controllers.ErrConflict) {
			respondWithError(w, http.StatusConflict, err.Error())
			return
		}
		logger.Error("API: Failed to unarchive notification %q: %v", id, err)
		respondWithError(w, http.StatusInternalServerError, "Failed to unarchive notification")
		return
	}

	s.RefreshNotificationsCache(snapshot)
	respondJSON(w, http.StatusOK, map[string]string{"message": "Notification unarchived successfully"})
}

// handleDeleteNotification godoc
//
//	@Summary		Delete notification
//	@Description	Delete a specific notification by ID
//	@Tags			Notifications
//	@Produce		json
//	@Param			id			path		string				true	"Notification ID"
//	@Param			archived	query		boolean				false	"Whether notification is archived"
//	@Success		200			{object}	map[string]string	"Notification deleted"
//	@Failure		400			{object}	dto.Response		"Invalid notification ID"
//	@Failure		403			{object}	map[string]string	"Network write lock active"
//	@Failure		500			{object}	dto.Response		"Failed to delete"
//	@Router			/notifications/{id} [delete]
func (s *Server) handleDeleteNotification(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	id := vars["id"]

	// Check if notification is in archive
	isArchived := r.URL.Query().Get("archived") == "true"

	snapshot, err := controllers.DeleteNotificationWithSnapshot(id, isArchived)
	if err != nil {
		if errors.Is(err, controllers.ErrInvalidNotificationInput) {
			respondWithError(w, http.StatusBadRequest, err.Error())
			return
		}
		logger.Error("API: Failed to delete notification %q: %v", id, err)
		respondWithError(w, http.StatusInternalServerError, "Failed to delete notification")
		return
	}

	s.RefreshNotificationsCache(snapshot)
	respondJSON(w, http.StatusOK, map[string]string{"message": "Notification deleted successfully"})
}

// parseOptionalBulkImportance extracts and validates an optional importance
// filter from either the ?importance= query parameter or an optional JSON body
// {"importance": "..."}. Rejects invalid importance values, malformed JSON,
// unknown fields, oversized bodies, or conflicting query vs body values.
func parseOptionalBulkImportance(w http.ResponseWriter, r *http.Request) (string, bool) {
	queryImp := r.URL.Query().Get("importance")
	if queryImp != "" {
		if err := lib.ValidateNotificationImportance(queryImp); err != nil {
			respondWithError(w, http.StatusBadRequest, err.Error())
			return "", false
		}
	}

	bodyImp := ""
	if r != nil && r.Body != nil {
		limited := http.MaxBytesReader(w, r.Body, maxStrictJSONBodyBytes)
		raw, err := io.ReadAll(limited)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				respondWithError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("Request body too large: exceeds %d bytes", maxBytesErr.Limit))
				return "", false
			}
			respondWithError(w, http.StatusBadRequest, "Failed to read request body")
			return "", false
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			var req dto.NotificationBulkFilterRequest
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				respondWithError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
				return "", false
			}
			var extra any
			if err := dec.Decode(&extra); err != io.EOF {
				respondWithError(w, http.StatusBadRequest, "Invalid request body: unexpected trailing data")
				return "", false
			}
			bodyImp = req.Importance
			if bodyImp != "" {
				if err := lib.ValidateNotificationImportance(bodyImp); err != nil {
					respondWithError(w, http.StatusBadRequest, err.Error())
					return "", false
				}
			}
		}
	}

	if queryImp != "" && bodyImp != "" {
		if lib.NormalizeNotificationImportance(queryImp) != lib.NormalizeNotificationImportance(bodyImp) {
			respondWithError(w, http.StatusBadRequest, "Conflicting importance values in query parameter and request body")
			return "", false
		}
		return queryImp, true
	}
	if queryImp != "" {
		return queryImp, true
	}
	return bodyImp, true
}

// handleArchiveAllNotifications godoc
//
//	@Summary		Archive all notifications
//	@Description	Archive all unread notifications, optionally filtered by importance ("normal" and "info" are normalized equivalently)
//	@Tags			Notifications
//	@Accept			json
//	@Produce		json
//	@Param			importance	query		string								false	"Filter by importance level (alert, warning, info, normal)"
//	@Param			filter		body		dto.NotificationBulkFilterRequest	false	"Optional importance filter"
//	@Success		200			{object}	dto.NotificationBulkResponse		"All matching notifications archived"
//	@Failure		400			{object}	dto.Response						"Invalid or conflicting importance filter"
//	@Failure		403			{object}	map[string]string					"Network write lock active"
//	@Failure		500			{object}	dto.Response						"Failed to archive notifications"
//	@Router			/notifications/archive/all [post]
func (s *Server) handleArchiveAllNotifications(w http.ResponseWriter, r *http.Request) {
	importance, ok := parseOptionalBulkImportance(w, r)
	if !ok {
		return
	}

	res, err := controllers.ArchiveAllNotificationsFiltered(importance)
	if err != nil {
		if errors.Is(err, controllers.ErrInvalidNotificationInput) {
			respondWithError(w, http.StatusBadRequest, err.Error())
			return
		}
		logger.Error("API: Failed to archive all notifications: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to archive all notifications")
		return
	}

	s.RefreshNotificationsCache(res.Snapshot)
	respondJSON(w, http.StatusOK, res)
}

// handleUnarchiveAllNotifications godoc
//
//	@Summary		Unarchive all notifications
//	@Description	Unarchive all archived notifications, optionally filtered by importance, skipping creation-time archive copies whose ID still exists in unread
//	@Tags			Notifications
//	@Accept			json
//	@Produce		json
//	@Param			importance	query		string								false	"Filter by importance level (alert, warning, info, normal)"
//	@Param			filter		body		dto.NotificationBulkFilterRequest	false	"Optional importance filter"
//	@Success		200			{object}	dto.NotificationBulkResponse		"All matching archived notifications processed"
//	@Failure		400			{object}	dto.Response						"Invalid or conflicting importance filter"
//	@Failure		403			{object}	map[string]string					"Network write lock active"
//	@Failure		500			{object}	dto.Response						"Failed to unarchive notifications"
//	@Router			/notifications/unarchive/all [post]
func (s *Server) handleUnarchiveAllNotifications(w http.ResponseWriter, r *http.Request) {
	importance, ok := parseOptionalBulkImportance(w, r)
	if !ok {
		return
	}

	res, err := controllers.UnarchiveAllNotificationsFiltered(importance)
	if err != nil {
		if errors.Is(err, controllers.ErrInvalidNotificationInput) {
			respondWithError(w, http.StatusBadRequest, err.Error())
			return
		}
		logger.Error("API: Failed to unarchive all notifications: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to unarchive all notifications")
		return
	}

	s.RefreshNotificationsCache(res.Snapshot)
	respondJSON(w, http.StatusOK, res)
}

// handleArchiveNotificationsBatch godoc
//
//	@Summary		Archive a batch of notifications
//	@Description	Validate all notification IDs upfront (1-200 items), deduplicate preserving order, and archive each unread notification continue-on-error
//	@Tags			Notifications
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.NotificationBatchRequest	true	"Notification IDs to archive"
//	@Success		200		{object}	dto.NotificationBatchResponse	"Batch archive results"
//	@Failure		400		{object}	dto.Response					"Invalid request or invalid notification ID"
//	@Failure		403		{object}	map[string]string				"Network write lock active"
//	@Failure		413		{object}	dto.Response					"Request body too large"
//	@Failure		500		{object}	dto.Response					"Failed to archive notification batch"
//	@Router			/notifications/archive/batch [post]
func (s *Server) handleArchiveNotificationsBatch(w http.ResponseWriter, r *http.Request) {
	var req dto.NotificationBatchRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	res, err := controllers.ArchiveNotificationsBatch(req.IDs)
	if err != nil {
		if errors.Is(err, controllers.ErrInvalidNotificationInput) {
			respondWithError(w, http.StatusBadRequest, err.Error())
			return
		}
		logger.Error("API: Failed to batch archive notifications: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to archive notification batch")
		return
	}

	s.RefreshNotificationsCache(res.Snapshot)
	respondJSON(w, http.StatusOK, res)
}

// handleUnarchiveNotificationsBatch godoc
//
//	@Summary		Unarchive a batch of notifications
//	@Description	Validate all notification IDs upfront (1-200 items), deduplicate preserving order, and unarchive each archived notification continue-on-error without overwriting existing unread files
//	@Tags			Notifications
//	@Accept			json
//	@Produce		json
//	@Param			request	body		dto.NotificationBatchRequest	true	"Notification IDs to unarchive"
//	@Success		200		{object}	dto.NotificationBatchResponse	"Batch unarchive results"
//	@Failure		400		{object}	dto.Response					"Invalid request or invalid notification ID"
//	@Failure		403		{object}	map[string]string				"Network write lock active"
//	@Failure		413		{object}	dto.Response					"Request body too large"
//	@Failure		500		{object}	dto.Response					"Failed to unarchive notification batch"
//	@Router			/notifications/unarchive/batch [post]
func (s *Server) handleUnarchiveNotificationsBatch(w http.ResponseWriter, r *http.Request) {
	var req dto.NotificationBatchRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}

	res, err := controllers.UnarchiveNotificationsBatch(req.IDs)
	if err != nil {
		if errors.Is(err, controllers.ErrInvalidNotificationInput) {
			respondWithError(w, http.StatusBadRequest, err.Error())
			return
		}
		logger.Error("API: Failed to batch unarchive notifications: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to unarchive notification batch")
		return
	}

	s.RefreshNotificationsCache(res.Snapshot)
	respondJSON(w, http.StatusOK, res)
}

// handlePurgeArchivedNotifications godoc
//
//	@Summary		Purge archived notifications
//	@Description	Delete all archived .notify files while preserving the archive directory, subdirectories, and non-.notify files
//	@Tags			Notifications
//	@Produce		json
//	@Success		200	{object}	dto.NotificationBulkResponse	"Archived notifications purged"
//	@Failure		403	{object}	map[string]string				"Network write lock active"
//	@Failure		500	{object}	dto.Response					"Failed to purge archived notifications"
//	@Router			/notifications/archive [delete]
func (s *Server) handlePurgeArchivedNotifications(w http.ResponseWriter, _ *http.Request) {
	res, err := controllers.PurgeArchivedNotifications()
	if err != nil {
		logger.Error("API: Failed to purge archived notifications: %v", err)
		respondWithError(w, http.StatusInternalServerError, "Failed to purge archived notifications")
		return
	}

	s.RefreshNotificationsCache(res.Snapshot)
	respondJSON(w, http.StatusOK, res)
}
