package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tinkerologie/unraid-management-agent/daemon/dto"
	"github.com/tinkerologie/unraid-management-agent/daemon/logger"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/api"
	"github.com/tinkerologie/unraid-management-agent/daemon/services/controllers"
)

type getWarningsAndAlertsArgs struct {
	Limit *int `json:"limit,omitempty" jsonschema:"Maximum number of deduplicated unread warnings and alerts to return (1-200, default 50)"`
}

type createNotificationArgs struct {
	Title       string `json:"title" jsonschema:"Notification title / event name (required)"`
	Subject     string `json:"subject,omitempty" jsonschema:"Notification subject line"`
	Description string `json:"description,omitempty" jsonschema:"Notification description body"`
	Importance  string `json:"importance" jsonschema:"Notification importance level: alert, warning, info, or normal (required)"`
	Link        string `json:"link,omitempty" jsonschema:"Optional Unraid WebGUI link path (e.g. /Dashboard)"`
	IfUnique    bool   `json:"if_unique,omitempty" jsonschema:"When true, suppress creation if an equivalent unread notification already exists"`
	Confirm     bool   `json:"confirm,omitempty" jsonschema:"Required when the MCP tool access policy is set to ask"`
}

type archiveNotificationsArgs struct {
	IDs        []string `json:"ids,omitempty" jsonschema:"List of 1-200 notification IDs (.notify filenames) to archive. Mutually exclusive with all=true."`
	All        bool     `json:"all,omitempty" jsonschema:"Set true to archive all unread notifications (optionally filtered by importance). Mutually exclusive with ids; requires confirm=true."`
	Importance string   `json:"importance,omitempty" jsonschema:"Optional importance filter when all=true (alert, warning, info, or normal)"`
	Confirm    bool     `json:"confirm,omitempty" jsonschema:"Required when all=true or when tool policy is ask (must be true unless tool policy is allow)"`
}

type unarchiveNotificationsArgs struct {
	IDs        []string `json:"ids,omitempty" jsonschema:"List of 1-200 notification IDs (.notify filenames) to unarchive. Mutually exclusive with all=true."`
	All        bool     `json:"all,omitempty" jsonschema:"Set true to unarchive all archived notifications (optionally filtered by importance), skipping IDs still present in unread. Mutually exclusive with ids; requires confirm=true."`
	Importance string   `json:"importance,omitempty" jsonschema:"Optional importance filter when all=true (alert, warning, info, or normal)"`
	Confirm    bool     `json:"confirm,omitempty" jsonschema:"Required when all=true or when tool policy is ask (must be true unless tool policy is allow)"`
}

type deleteArchivedNotificationsArgs struct {
	Confirm bool `json:"confirm,omitempty" jsonschema:"Required to execute this destructive purge (must be true unless tool policy is allow)"`
}

func notificationToolError(msg string) (*mcp.CallToolResult, any, error) {
	res := textResult(msg)
	res.IsError = true
	return res, nil, nil
}

func (s *Server) refreshNotificationsCache() {
	if apiServer, ok := s.cacheProvider.(*api.Server); ok {
		apiServer.RefreshNotificationsCache()
	}
}

// registerNotificationTools registers the read/write notification parity MCP tools.
func (s *Server) registerNotificationTools() {
	addToolDirect(s, &mcp.Tool{
		Name:        "get_warnings_and_alerts",
		Description: "Get deduplicated unread warning and alert notifications ordered newest-first, with optional limit (1-200, default 50).",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args getWarningsAndAlertsArgs) (*mcp.CallToolResult, any, error) {
		limit := controllers.DefaultWarningsAndAlertsLimit
		if args.Limit != nil {
			if *args.Limit <= 0 || *args.Limit > controllers.MaxWarningsAndAlertsLimit {
				return notificationToolError(fmt.Sprintf(
					"Invalid limit parameter: must be an integer between 1 and %d",
					controllers.MaxWarningsAndAlertsLimit,
				))
			}
			limit = *args.Limit
		}

		cached := s.cacheProvider.GetNotificationsCache()
		if cached == nil {
			return jsonResult(dto.WarningsAndAlertsResponse{
				Notifications: []dto.Notification{},
				Count:         0,
				TotalUnique:   0,
				Timestamp:     time.Now(),
			})
		}

		items, totalUnique := controllers.FilterWarningsAndAlerts(cached.Notifications, limit)
		ts := cached.Timestamp
		if ts.IsZero() {
			ts = time.Now()
		}
		return jsonResult(dto.WarningsAndAlertsResponse{
			Notifications: items,
			Count:         len(items),
			TotalUnique:   totalUnique,
			Timestamp:     ts,
		})
	})

	addWriteTool(s, &mcp.Tool{
		Name:        "create_notification",
		Description: "Create a new Unraid system notification with required title and importance (alert, warning, info, or normal). Set if_unique=true to suppress duplicates matching an existing unread notification.",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args createNotificationArgs) (*mcp.CallToolResult, any, error) {
		if strings.TrimSpace(args.Title) == "" {
			return notificationToolError("Title is required")
		}
		if strings.TrimSpace(args.Importance) == "" {
			return notificationToolError("Importance is required (must be alert, warning, normal, or info)")
		}

		logger.Info("MCP: create_notification(importance=%s, if_unique=%v)", args.Importance, args.IfUnique)

		res, err := controllers.CreateNotificationWithOptions(
			args.Title,
			args.Subject,
			args.Description,
			args.Importance,
			args.Link,
			args.IfUnique,
		)
		if err != nil {
			logger.Error("MCP: create_notification failed: %v", err)
			return notificationToolError(fmt.Sprintf("Failed to create notification: %v", err))
		}
		if res.Created {
			s.refreshNotificationsCache()
		}
		return jsonResult(res)
	})

	addWriteTool(s, &mcp.Tool{
		Name: "archive_notifications",
		Description: "Archive unread notifications by an explicit list of ids (1-200 .notify filenames) OR all matching notifications (all=true with optional importance filter). " +
			"Specify either ids or all=true, not both. Requires confirm=true when all=true (unless tool policy is allow).",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args archiveNotificationsArgs) (*mcp.CallToolResult, any, error) {
		hasIDs := args.IDs != nil
		if hasIDs && args.All {
			return notificationToolError("Specify either 'ids' or 'all=true', not both")
		}
		if !hasIDs && !args.All {
			return notificationToolError("Specify either 'ids' (1-200 notification IDs) or 'all=true'")
		}

		if hasIDs {
			if strings.TrimSpace(args.Importance) != "" {
				return notificationToolError("'importance' filter is only supported when all=true")
			}
			logger.Info("MCP: archive_notifications(batch=%d)", len(args.IDs))
			res, err := controllers.ArchiveNotificationsBatch(args.IDs)
			if err != nil {
				logger.Error("MCP: archive_notifications batch failed: %v", err)
				return notificationToolError(fmt.Sprintf("Failed to archive notifications: %v", err))
			}
			s.refreshNotificationsCache()
			return jsonResult(res)
		}

		if !args.Confirm {
			return textResult("Archiving all notifications requires confirm=true. Set confirm=true to proceed."), nil, nil
		}

		importance := strings.TrimSpace(args.Importance)
		logger.Info("MCP: archive_notifications(all=true, importance=%q)", importance)
		res, err := controllers.ArchiveAllNotificationsFiltered(importance)
		if err != nil {
			logger.Error("MCP: archive_notifications all failed: %v", err)
			return notificationToolError(fmt.Sprintf("Failed to archive all notifications: %v", err))
		}
		s.refreshNotificationsCache()
		return jsonResult(res)
	})

	addWriteTool(s, &mcp.Tool{
		Name: "unarchive_notifications",
		Description: "Unarchive archived notifications by an explicit list of ids (1-200 .notify filenames) OR all matching notifications (all=true with optional importance filter), " +
			"skipping archive copies whose ID still exists in unread. Specify either ids or all=true, not both. Requires confirm=true when all=true (unless tool policy is allow).",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(false),
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args unarchiveNotificationsArgs) (*mcp.CallToolResult, any, error) {
		hasIDs := args.IDs != nil
		if hasIDs && args.All {
			return notificationToolError("Specify either 'ids' or 'all=true', not both")
		}
		if !hasIDs && !args.All {
			return notificationToolError("Specify either 'ids' (1-200 notification IDs) or 'all=true'")
		}

		if hasIDs {
			if strings.TrimSpace(args.Importance) != "" {
				return notificationToolError("'importance' filter is only supported when all=true")
			}
			logger.Info("MCP: unarchive_notifications(batch=%d)", len(args.IDs))
			res, err := controllers.UnarchiveNotificationsBatch(args.IDs)
			if err != nil {
				logger.Error("MCP: unarchive_notifications batch failed: %v", err)
				return notificationToolError(fmt.Sprintf("Failed to unarchive notifications: %v", err))
			}
			s.refreshNotificationsCache()
			return jsonResult(res)
		}

		if !args.Confirm {
			return textResult("Unarchiving all notifications requires confirm=true. Set confirm=true to proceed."), nil, nil
		}

		importance := strings.TrimSpace(args.Importance)
		logger.Info("MCP: unarchive_notifications(all=true, importance=%q)", importance)
		res, err := controllers.UnarchiveAllNotificationsFiltered(importance)
		if err != nil {
			logger.Error("MCP: unarchive_notifications all failed: %v", err)
			return notificationToolError(fmt.Sprintf("Failed to unarchive all notifications: %v", err))
		}
		s.refreshNotificationsCache()
		return jsonResult(res)
	})

	addWriteTool(s, &mcp.Tool{
		Name: "delete_archived_notifications",
		Description: "Permanently delete all archived .notify files while preserving the archive directory, subdirectories, and non-.notify files. " +
			"WARNING: This action cannot be undone. Requires confirm=true (unless tool policy is allow).",
		Annotations: &mcp.ToolAnnotations{
			DestructiveHint: new(true),
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args deleteArchivedNotificationsArgs) (*mcp.CallToolResult, any, error) {
		if !args.Confirm {
			return textResult("Deleting all archived notifications requires confirm=true. WARNING: This permanently removes all archived .notify files and cannot be undone."), nil, nil
		}

		logger.Info("MCP: delete_archived_notifications()")
		res, err := controllers.PurgeArchivedNotifications()
		if err != nil {
			logger.Error("MCP: delete_archived_notifications failed: %v", err)
			return notificationToolError(fmt.Sprintf("Failed to delete archived notifications: %v", err))
		}
		s.refreshNotificationsCache()
		return jsonResult(res)
	})
}
