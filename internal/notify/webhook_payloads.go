package notify

import (
	"fmt"
	"strings"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
)

// buildDiscordPayload builds a Discord-formatted webhook payload with embeds
func buildDiscordPayload(data *NotificationData, logger *logging.Logger) (map[string]any, error) {
	logger.Debug("buildDiscordPayload() starting...")

	// Determine embed color based on status
	var color int
	switch data.Status {
	case StatusSuccess:
		color = 3066993 // Green
		logger.Debug("Status: success, color: %d (green)", color)
	case StatusWarning:
		color = 16753920 // Orange
		logger.Debug("Status: warning, color: %d (orange)", color)
	case StatusFailure:
		color = 15158332 // Red
		logger.Debug("Status: failure, color: %d (red)", color)
	default:
		color = 9807270 // Gray
		logger.Debug("Status: unknown, color: %d (gray)", color)
	}

	// Build title with emoji
	statusEmoji := GetStatusEmoji(data.Status)
	proxmoxType := strings.ToUpper(data.ProxmoxType.String())
	title := fmt.Sprintf("%s %s Backup Report", statusEmoji, proxmoxType)
	logger.Debug("Title: %s", title)

	// Build description
	description := fmt.Sprintf("Backup completed with status: **%s** on %s",
		data.Status.String(), escDiscord(data.Hostname))
	logger.Debug("Description: %s", description)

	// Build fields array
	fields := []map[string]any{}

	// Status and basic info
	fields = append(fields,
		map[string]any{
			"name":   "Hostname",
			"value":  escDiscord(data.Hostname),
			"inline": true,
		},
		map[string]any{
			"name":   "Status",
			"value":  fmt.Sprintf("%s %s", statusEmoji, data.Status.String()),
			"inline": true,
		},
		map[string]any{
			"name":   "Date",
			"value":  data.BackupDate.Format("2006-01-02 15:04:05"),
			"inline": true,
		},
	)

	// Backup metrics
	fields = append(fields,
		map[string]any{
			"name":   "Duration",
			"value":  FormatDuration(data.BackupDuration),
			"inline": true,
		},
		map[string]any{
			"name":   "Size",
			"value":  escDiscord(data.BackupSizeHR),
			"inline": true,
		},
		map[string]any{
			"name":   "Compression",
			"value":  fmt.Sprintf("%s (%.2f%%)", escDiscord(data.CompressionType), data.CompressionRatio),
			"inline": true,
		},
	)

	// Storage status
	localStorage := fmt.Sprintf("%s %s", GetStorageEmoji(data.LocalStatus), escDiscord(data.LocalStatusSummary))
	fields = append(fields, map[string]any{
		"name":   "Local Storage",
		"value":  localStorage,
		"inline": true,
	})

	if data.SecondaryEnabled {
		secondaryStorage := fmt.Sprintf("%s %s", GetStorageEmoji(data.SecondaryStatus), escDiscord(data.SecondaryStatusSummary))
		fields = append(fields, map[string]any{
			"name":   "Secondary Storage",
			"value":  secondaryStorage,
			"inline": true,
		})
	}

	if data.CloudEnabled {
		cloudStorage := fmt.Sprintf("%s %s", GetStorageEmoji(data.CloudStatus), escDiscord(data.CloudStatusSummary))
		fields = append(fields, map[string]any{
			"name":   "Cloud Storage",
			"value":  cloudStorage,
			"inline": true,
		})
	}

	if data.PBSEnabled {
		pbsStorage := fmt.Sprintf("%s %s", GetStorageEmoji(data.PBSStatus), escDiscord(data.PBSStatusSummary))
		fields = append(fields, map[string]any{
			"name":   "PBS Storage",
			"value":  pbsStorage,
			"inline": true,
		})
	}

	// Issues summary
	issuesSummary := fmt.Sprintf("Errors: %d, Warnings: %d", data.ErrorCount, data.WarningCount)
	fields = append(fields, map[string]any{
		"name":   "Issues",
		"value":  issuesSummary,
		"inline": false,
	})

	// Optional update information
	if data.NewVersionAvailable && strings.TrimSpace(data.LatestVersion) != "" {
		updateText := fmt.Sprintf("New version available: %s (current: %s)", escDiscord(data.LatestVersion), escDiscord(strings.TrimSpace(data.CurrentVersion)))
		fields = append(fields, map[string]any{
			"name":   "Update",
			"value":  updateText,
			"inline": false,
		})
	}

	logger.Debug("Built %d fields for Discord embed", len(fields))

	// Build embed
	embed := map[string]any{
		"title":       title,
		"description": description,
		"color":       color,
		"fields":      fields,
		"footer": map[string]any{
			"text": fmt.Sprintf("ProxSave v%s • Exit Code: %d", data.ScriptVersion, data.ExitCode),
		},
		"timestamp": data.BackupDate.Format("2006-01-02T15:04:05Z07:00"),
	}

	// Add log categories if present
	if len(data.LogCategories) > 0 {
		logger.Debug("Adding %d log categories to embed", len(data.LogCategories))
		var categoriesText strings.Builder
		categoriesText.WriteString("```\n")
		for i, cat := range data.LogCategories {
			if i >= 5 { // Limit to first 5 categories
				fmt.Fprintf(&categoriesText, "... and %d more\n", len(data.LogCategories)-5)
				break
			}
			fmt.Fprintf(&categoriesText, "[%s] %s (count: %d)\n", escDiscordFence(cat.Type), escDiscordFence(cat.Label), cat.Count)
		}
		categoriesText.WriteString("```")

		// Insert after issues field
		fields = append(fields, map[string]any{
			"name":   "Top Issues",
			"value":  categoriesText.String(),
			"inline": false,
		})
		embed["fields"] = fields
	}

	payload := map[string]any{
		"embeds": []any{embed},
	}

	logger.Debug("Discord payload built successfully with 1 embed and %d fields", len(fields))
	return payload, nil
}

// buildSlackPayload builds a Slack-formatted webhook payload with blocks
func buildSlackPayload(data *NotificationData, logger *logging.Logger) (map[string]any, error) {
	logger.Debug("buildSlackPayload() starting...")

	statusEmoji := GetStatusEmoji(data.Status)
	proxmoxType := strings.ToUpper(data.ProxmoxType.String())
	headerText := fmt.Sprintf("%s %s Backup Report", statusEmoji, proxmoxType)
	logger.Debug("Header text: %s", headerText)

	blocks := []any{}

	// Header block
	blocks = append(blocks, map[string]any{
		"type": "header",
		"text": map[string]any{
			"type": "plain_text",
			"text": headerText,
		},
	})

	// Status section
	blocks = append(blocks, map[string]any{
		"type": "section",
		"fields": []any{
			map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("*Hostname:*\n%s", escSlack(data.Hostname)),
			},
			map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("*Status:*\n%s %s", statusEmoji, data.Status.String()),
			},
			map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("*Date:*\n%s", data.BackupDate.Format("2006-01-02 15:04:05")),
			},
			map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("*Duration:*\n%s", FormatDuration(data.BackupDuration)),
			},
		},
	})

	// Divider
	blocks = append(blocks, map[string]any{
		"type": "divider",
	})

	// Backup details section
	blocks = append(blocks, map[string]any{
		"type": "section",
		"fields": []any{
			map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("*Size:*\n%s", escSlack(data.BackupSizeHR)),
			},
			map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("*Compression:*\n%s (%.2f%%)", escSlack(data.CompressionType), data.CompressionRatio),
			},
			map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("*Files:*\n%d included", data.FilesIncluded),
			},
			map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("*Exit Code:*\n%d", data.ExitCode),
			},
		},
	})

	// Divider
	blocks = append(blocks, map[string]any{
		"type": "divider",
	})

	// Storage section
	storageFields := []any{
		map[string]any{
			"type": "mrkdwn",
			"text": fmt.Sprintf("*Local Storage:*\n%s %s", GetStorageEmoji(data.LocalStatus), escSlack(data.LocalStatusSummary)),
		},
	}

	if data.SecondaryEnabled {
		storageFields = append(storageFields, map[string]any{
			"type": "mrkdwn",
			"text": fmt.Sprintf("*Secondary Storage:*\n%s %s", GetStorageEmoji(data.SecondaryStatus), escSlack(data.SecondaryStatusSummary)),
		})
	}

	if data.CloudEnabled {
		storageFields = append(storageFields, map[string]any{
			"type": "mrkdwn",
			"text": fmt.Sprintf("*Cloud Storage:*\n%s %s", GetStorageEmoji(data.CloudStatus), escSlack(data.CloudStatusSummary)),
		})
	}

	if data.PBSEnabled {
		storageFields = append(storageFields, map[string]any{
			"type": "mrkdwn",
			"text": fmt.Sprintf("*PBS Storage:*\n%s %s", GetStorageEmoji(data.PBSStatus), escSlack(data.PBSStatusSummary)),
		})
	}

	blocks = append(blocks, map[string]any{
		"type":   "section",
		"fields": storageFields,
	})

	// Issues section
	if data.ErrorCount > 0 || data.WarningCount > 0 {
		blocks = append(blocks, map[string]any{
			"type": "divider",
		})

		var issuesText strings.Builder
		fmt.Fprintf(&issuesText, "*Errors:* %d | *Warnings:* %d", data.ErrorCount, data.WarningCount)

		if len(data.LogCategories) > 0 {
			issuesText.WriteString("\n\n*Top Issues:*\n")
			for i, cat := range data.LogCategories {
				if i >= 5 { // Limit to first 5
					fmt.Fprintf(&issuesText, "_... and %d more_\n", len(data.LogCategories)-5)
					break
				}
				fmt.Fprintf(&issuesText, "• [%s] %s (×%d)\n", escSlack(cat.Type), escSlack(cat.Label), cat.Count)
			}
		}

		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{
				"type": "mrkdwn",
				"text": issuesText.String(),
			},
		})
	}

	// Optional update section
	if data.NewVersionAvailable && strings.TrimSpace(data.LatestVersion) != "" {
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("*Update:*\nNew version available: %s (current: %s)", escSlack(data.LatestVersion), escSlack(strings.TrimSpace(data.CurrentVersion))),
			},
		})
	}

	// Footer context
	blocks = append(blocks, map[string]any{
		"type": "context",
		"elements": []any{
			map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("ProxSave v%s", escSlack(data.ScriptVersion)),
			},
		},
	})

	payload := map[string]any{
		"blocks": blocks,
	}

	logger.Debug("Slack payload built successfully with %d blocks", len(blocks))
	return payload, nil
}

// buildTeamsPayload builds a Microsoft Teams-formatted webhook payload with Adaptive Cards
func buildTeamsPayload(data *NotificationData, logger *logging.Logger) (map[string]any, error) {
	logger.Debug("buildTeamsPayload() starting...")

	statusEmoji := GetStatusEmoji(data.Status)
	proxmoxType := strings.ToUpper(data.ProxmoxType.String())
	title := fmt.Sprintf("%s %s Backup Report", statusEmoji, proxmoxType)
	logger.Debug("Title: %s", title)

	// Determine theme color
	var themeColor string
	switch data.Status {
	case StatusSuccess:
		themeColor = "00FF00" // Green
	case StatusWarning:
		themeColor = "FFA500" // Orange
	case StatusFailure:
		themeColor = "FF0000" // Red
	default:
		themeColor = "808080" // Gray
	}
	logger.Debug("Theme color: #%s", themeColor)

	// Build facts for FactSet
	facts := []map[string]any{
		{"title": "Hostname", "value": escTeams(data.Hostname)},
		{"title": "Status", "value": fmt.Sprintf("%s %s", statusEmoji, data.Status.String())},
		{"title": "Date", "value": data.BackupDate.Format("2006-01-02 15:04:05")},
		{"title": "Duration", "value": FormatDuration(data.BackupDuration)},
		{"title": "Size", "value": escTeams(data.BackupSizeHR)},
		{"title": "Compression", "value": fmt.Sprintf("%s (level %d, ratio %.2f%%)",
			escTeams(data.CompressionType), data.CompressionLevel, data.CompressionRatio)},
		{"title": "Files Included", "value": fmt.Sprintf("%d", data.FilesIncluded)},
		{"title": "Local Storage", "value": fmt.Sprintf("%s %s", GetStorageEmoji(data.LocalStatus), escTeams(data.LocalStatusSummary))},
	}

	if data.SecondaryEnabled {
		facts = append(facts, map[string]any{
			"title": "Secondary Storage",
			"value": fmt.Sprintf("%s %s", GetStorageEmoji(data.SecondaryStatus), escTeams(data.SecondaryStatusSummary)),
		})
	}

	if data.CloudEnabled {
		facts = append(facts, map[string]any{
			"title": "Cloud Storage",
			"value": fmt.Sprintf("%s %s", GetStorageEmoji(data.CloudStatus), escTeams(data.CloudStatusSummary)),
		})
	}

	if data.PBSEnabled {
		facts = append(facts, map[string]any{
			"title": "PBS Storage",
			"value": fmt.Sprintf("%s %s", GetStorageEmoji(data.PBSStatus), escTeams(data.PBSStatusSummary)),
		})
	}

	facts = append(facts,
		map[string]any{"title": "Errors", "value": fmt.Sprintf("%d", data.ErrorCount)},
		map[string]any{"title": "Warnings", "value": fmt.Sprintf("%d", data.WarningCount)},
		map[string]any{"title": "Exit Code", "value": fmt.Sprintf("%d", data.ExitCode)},
	)

	// Optional update information
	if data.NewVersionAvailable && strings.TrimSpace(data.LatestVersion) != "" {
		facts = append(facts, map[string]any{
			"title": "Update",
			"value": fmt.Sprintf("New version available: %s (current: %s)", escTeams(data.LatestVersion), escTeams(strings.TrimSpace(data.CurrentVersion))),
		})
	}

	logger.Debug("Built %d facts for Teams FactSet", len(facts))

	// Build Adaptive Card body
	body := []any{
		map[string]any{
			"type":   "TextBlock",
			"text":   title,
			"weight": "bolder",
			"size":   "large",
		},
		map[string]any{
			"type":  "TextBlock",
			"text":  fmt.Sprintf("Backup completed with status: **%s** on %s", data.Status.String(), escTeams(data.Hostname)),
			"wrap":  true,
			"style": "default",
		},
		map[string]any{
			"type":  "FactSet",
			"facts": facts,
		},
	}

	// Add log categories if present
	if len(data.LogCategories) > 0 {
		logger.Debug("Adding %d log categories to Teams card", len(data.LogCategories))
		var categoriesText strings.Builder
		categoriesText.WriteString("**Top Issues:**\n\n")
		for i, cat := range data.LogCategories {
			if i >= 5 { // Limit to first 5
				fmt.Fprintf(&categoriesText, "_... and %d more_", len(data.LogCategories)-5)
				break
			}
			fmt.Fprintf(&categoriesText, "• [%s] %s (×%d)\n\n", escTeams(cat.Type), escTeams(cat.Label), cat.Count)
		}

		body = append(body, map[string]any{
			"type": "TextBlock",
			"text": categoriesText.String(),
			"wrap": true,
		})
	}

	// Build Adaptive Card
	adaptiveCard := map[string]any{
		"type":    "AdaptiveCard",
		"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
		"version": "1.5",
		"body":    body,
	}

	// Wrap in Teams message format
	payload := map[string]any{
		"type": "message",
		"attachments": []any{
			map[string]any{
				"contentType": "application/vnd.microsoft.card.adaptive",
				"content":     adaptiveCard,
			},
		},
		"themeColor": themeColor,
	}

	logger.Debug("Teams payload built successfully with Adaptive Card v1.5 and %d facts", len(facts))
	return payload, nil
}

// buildGenericPayload builds a generic JSON webhook payload
func buildGenericPayload(data *NotificationData, logger *logging.Logger) (map[string]any, error) {
	logger.Debug("buildGenericPayload() starting...")

	payload := map[string]any{
		// Status information
		"status":         data.Status.String(),
		"status_message": data.StatusMessage,
		"status_emoji":   GetStatusEmoji(data.Status),
		"exit_code":      data.ExitCode,

		// System information
		"hostname":       data.Hostname,
		"proxmox_type":   data.ProxmoxType.String(),
		"server_id":      data.ServerID,
		"server_mac":     data.ServerMAC,
		"script_version": data.ScriptVersion,
		"update": map[string]any{
			"new_version_available": data.NewVersionAvailable,
			"current_version":       strings.TrimSpace(data.CurrentVersion),
			"latest_version":        strings.TrimSpace(data.LatestVersion),
		},

		// Timestamp
		"timestamp":     data.BackupDate.Unix(),
		"timestamp_iso": data.BackupDate.Format("2006-01-02T15:04:05Z07:00"),

		// Backup metrics
		"backup": map[string]any{
			"file_name":        data.BackupFileName,
			"size_bytes":       data.BackupSize,
			"size_human":       data.BackupSizeHR,
			"duration_seconds": data.BackupDuration.Seconds(),
			"duration_human":   FormatDuration(data.BackupDuration),
			"files_included":   data.FilesIncluded,
			"files_missing":    data.FilesMissing,
		},

		// Compression details
		"compression": map[string]any{
			"type":  data.CompressionType,
			"level": data.CompressionLevel,
			"mode":  data.CompressionMode,
			"ratio": data.CompressionRatio,
		},

		// Storage status
		"storage": map[string]any{
			"local": map[string]any{
				"status":         data.LocalStatus,
				"status_summary": data.LocalStatusSummary,
				"emoji":          GetStorageEmoji(data.LocalStatus),
				"count":          countValue(data.LocalCount),
				"free":           data.LocalFree,
				"used":           data.LocalUsed,
				"percent":        data.LocalPercent,
				"percent_num":    data.LocalUsagePercent,
			},
		},

		// Issues summary
		"issues": map[string]any{
			"errors":   data.ErrorCount,
			"warnings": data.WarningCount,
			"total":    data.TotalIssues,
		},
	}

	storage, ok := payload["storage"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("internal error: storage payload malformed")
	}

	// Add secondary storage if enabled
	if data.SecondaryEnabled {
		storage["secondary"] = map[string]any{
			"status":         data.SecondaryStatus,
			"status_summary": data.SecondaryStatusSummary,
			"emoji":          GetStorageEmoji(data.SecondaryStatus),
			"count":          countValue(data.SecondaryCount),
			"free":           spaceValue(data.SecondaryFree, data.SecondaryFree),
			"used":           spaceValue(data.SecondaryFree, data.SecondaryUsed),
			"percent":        spaceValue(data.SecondaryFree, data.SecondaryPercent),
			"percent_num":    spaceValue(data.SecondaryFree, data.SecondaryUsagePercent),
		}
		logger.Debug("Secondary storage added to generic payload")
	}

	// Add cloud storage if enabled
	if data.CloudEnabled {
		storage["cloud"] = map[string]any{
			"status":         data.CloudStatus,
			"status_summary": data.CloudStatusSummary,
			"emoji":          GetStorageEmoji(data.CloudStatus),
			"count":          countValue(data.CloudCount),
		}
		logger.Debug("Cloud storage added to generic payload")
	}

	// Add PBS storage if enabled, with the keys of secondary
	if data.PBSEnabled {
		storage["pbs"] = map[string]any{
			"status":         data.PBSStatus,
			"status_summary": data.PBSStatusSummary,
			"emoji":          GetStorageEmoji(data.PBSStatus),
			"count":          countValue(data.PBSCount),
			"free":           spaceValue(data.PBSFree, data.PBSFree),
			"used":           spaceValue(data.PBSFree, data.PBSUsed),
			"percent":        spaceValue(data.PBSFree, data.PBSPercent),
			"percent_num":    spaceValue(data.PBSFree, data.PBSUsagePercent),
		}
		logger.Debug("PBS storage added to generic payload")
	}

	// Add log categories if present
	if len(data.LogCategories) > 0 {
		categories := make([]map[string]any, 0, len(data.LogCategories))
		for _, cat := range data.LogCategories {
			categories = append(categories, map[string]any{
				"type":    cat.Type,
				"label":   cat.Label,
				"count":   cat.Count,
				"example": cat.Example,
			})
		}
		payload["log_categories"] = categories
		logger.Debug("Added %d log categories to generic payload", len(categories))
	}

	logger.Debug("Generic payload built successfully with %d top-level keys", len(payload))
	return payload, nil
}

// buildPushoverPayload builds a Pushover-formatted webhook payload.
// Pushover requires the application token and user/group key in the JSON body
// (not in headers); this builder reads them from endpoint.Auth.Token and
// endpoint.Auth.User and rejects requests where either is missing.
func buildPushoverPayload(endpoint config.WebhookEndpoint, data *NotificationData, logger *logging.Logger) (map[string]any, error) {
	logger.Debug("buildPushoverPayload() starting...")

	if endpoint.Auth.Token == "" {
		return nil, fmt.Errorf("pushover: AUTH_TOKEN (Pushover application token) is required")
	}
	if endpoint.Auth.User == "" {
		return nil, fmt.Errorf("pushover: AUTH_USER (Pushover user/group key) is required")
	}

	title := truncateRunes(fmt.Sprintf("%s Proxmox Backup: %s", GetStatusEmoji(data.Status), data.Hostname), 250)

	message := truncateRunes(fmt.Sprintf(
		"Status: %s\nDuration: %s\nSize: %s\nErrors: %d | Warnings: %d",
		data.StatusMessage,
		FormatDuration(data.BackupDuration),
		data.BackupSizeHR,
		data.ErrorCount,
		data.WarningCount,
	), 1024)

	payload := map[string]any{
		"token":    endpoint.Auth.Token,
		"user":     endpoint.Auth.User,
		"title":    title,
		"message":  message,
		"priority": endpoint.Priority,
	}

	logger.Debug("Pushover payload built (priority=%d, title_len=%d, message_len=%d)", endpoint.Priority, len([]rune(title)), len([]rune(message)))
	return payload, nil
}

// truncateRunes shortens s to at most max runes, suffixing with "…" when cut.
// Operates on runes (not bytes) so multibyte characters like emoji are not split.
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// escSlack makes a dynamic value literal text in Slack mrkdwn: & < > are the only
// characters Slack parses (<!channel>, <!here>, <url|text> links), and its own entities
// are the way to show them.
func escSlack(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// escDiscord makes a dynamic value literal text in an embed field or description: no
// masked link [text](url), no <...> mention or autolink. A backslash is escaped first so
// a value cannot cancel the escape of the next character.
func escDiscord(s string) string {
	return strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`, "<", `\<`).Replace(s)
}

// escDiscordFence makes a dynamic value safe inside a ``` fence, where a backslash
// escapes nothing: a backtick is shown as the look-alike U+02CB so the value can never
// close the fence and let the rest of the text render as markdown.
func escDiscordFence(s string) string {
	return strings.ReplaceAll(s, "`", "\u02cb")
}

// escTeams makes a dynamic value literal text in an Adaptive Card TextBlock or FactSet,
// which render a markdown subset: no [text](url) link.
func escTeams(s string) string {
	return strings.NewReplacer(`\`, `\\`, "[", `\[`, "]", `\]`).Replace(s)
}
