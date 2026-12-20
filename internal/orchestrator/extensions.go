package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tis24dev/proxsave/internal/block"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/health"
	"github.com/tis24dev/proxsave/internal/notify"
	"github.com/tis24dev/proxsave/internal/notifyfilter"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/storage"
	"github.com/tis24dev/proxsave/internal/types"
	"github.com/tis24dev/proxsave/internal/ui/theme"
)

// fsIoTimeout converts the configured FS_IO_TIMEOUT into a per-operation safefs
// budget. A non-positive value (the explicit FS_IO_TIMEOUT=0 opt-out, or an unset
// cfg) yields 0, which safefs treats as unbounded (legacy behaviour).
func (o *Orchestrator) fsIoTimeout() time.Duration {
	if o == nil || o.cfg == nil || o.cfg.FsIoTimeoutSeconds <= 0 {
		return 0
	}
	return time.Duration(o.cfg.FsIoTimeoutSeconds) * time.Second
}

// boundedCopyReplacing writes what r yields to dest, bounding the whole temp create +
// io.Copy + Sync + rename as a single unit via safefs so a dead/stale mount on dest cannot
// wedge the caller. dest is on a share another host can write, so the copy goes through a
// temp file renamed over dest (safefs.CopyReplacing), mode 0640. timeout<=0 means unbounded
// (FS_IO_TIMEOUT=0 opt-out). On timeout safefs abandons the worker goroutine (the kernel
// call is not cancelled; fds are reclaimed at process exit) and returns a
// *safefs.TimeoutError wrapping safefs.ErrTimeout. Intended for best-effort shipping of the
// (small) run log, not for completeness-critical restore copies.
func boundedCopyReplacing(ctx context.Context, fs FS, r io.Reader, dest string, timeout time.Duration) error {
	if timeout <= 0 {
		return safefs.CopyReplacing(fs, dest, r, 0o640)
	}
	_, err := safefs.Run(ctx, "logcopy", dest, timeout, func() (struct{}, error) {
		return struct{}{}, safefs.CopyReplacing(fs, dest, r, 0o640)
	})
	return err
}

// StorageTarget represents an external destination (e.g., secondary storage, cloud).
type StorageTarget interface {
	Sync(ctx context.Context, stats *BackupStats) error
}

// NotificationChannel represents a notification channel (e.g., Telegram, email).
type NotificationChannel interface {
	Name() string
	Notify(ctx context.Context, stats *BackupStats) error
}

// RegisterStorageTarget adds a destination to run after the backup.
func (o *Orchestrator) RegisterStorageTarget(target StorageTarget) {
	if target == nil {
		return
	}
	o.storageTargets = append(o.storageTargets, target)
}

// RegisterBackupBlock adds a destination block (the PBS storage) to run as a step of
// its own after the path block. A block is never critical: it cannot stop the run.
func (o *Orchestrator) RegisterBackupBlock(b block.Backup) {
	if b == nil {
		return
	}
	o.backupBlocks = append(o.backupBlocks, b)
}

// RegisterNotificationChannel adds a notification channel to run after the backup.
func (o *Orchestrator) RegisterNotificationChannel(channel NotificationChannel) {
	if channel == nil {
		return
	}
	o.notificationChannels = append(o.notificationChannels, channel)
}

// reportingOnlyChannel marks the dispatch-table entries that NOTIFY_ON must never filter,
// because they are not notification channels: they implement NotificationChannel to get a
// slot in the ordered dispatch, but they send nothing outward. Healthchecks is one (see
// healthcheck_section.go) -- it renders the Phase-7 section and captures the portal
// magic-link onto stats.HealthcheckLink, both of which are reporting, not delivery, and
// both of which the R3 ordering contract depends on.
//
// A marker interface rather than a Name() allowlist: Name() is operator-visible display
// text on a slice that does not enforce uniqueness, so a second channel answering
// "Healthchecks" would inherit the exemption and send on the runs the operator silenced.
// The method is unexported, so only this package can claim the exemption, and claiming it
// is a deliberate act -- a future Tier-2 entry has to opt in rather than be forgotten.
type reportingOnlyChannel interface {
	reportingOnly()
}

func notifyOnExempt(ch NotificationChannel) bool {
	_, ok := ch.(reportingOnlyChannel)
	return ok
}

// notifyOutcome classifies a run for NOTIFY_ON filtering. Deliberately not a bare
// StatusFromExitCode(stats.ExitCode): DispatchEarlyErrorNotification assembles its own
// stats and ExitCode is an int nothing validates, so an early-init failure that ever
// carried 0 would classify as a success and be suppressed -- the one outcome nobody
// configures NOTIFY_ON to hide. Failed/ErrorCount are set on that path and are the
// authoritative signal. A nil stats is unclassifiable and therefore delivers.
func notifyOutcome(stats *BackupStats) notify.NotificationStatus {
	if stats == nil {
		return notify.StatusFailure
	}
	if stats.Failed || stats.ErrorCount > 0 {
		return notify.StatusFailure
	}
	return notify.StatusFromExitCode(stats.ExitCode)
}

func (o *Orchestrator) dispatchNotifications(ctx context.Context, stats *BackupStats) {
	if o == nil || o.logger == nil {
		return
	}

	// The whole notification subsystem (notifiers, adapter, serverbot client) shares
	// this one logger instance. Bracket the sequential dispatch so any error/critical
	// it logs is reclassified as a NOTIFY-ERR (display-error, warning-weight): a channel
	// outage stays warning, never escalates the run to error. One governed boundary
	// instead of patching each notifier's ~dozen error sites.
	o.logger.EnterNotifyErrorScope()
	defer o.logger.ExitNotifyErrorScope()

	type notifierEntry struct {
		name    string
		enabled bool
	}

	cfg := o.cfg

	// NOTIFY_ON: a global severity threshold layered on top of each channel's own
	// *_ENABLED flag. It decides DELIVERY only; the exit code, the log counts and the
	// Prometheus status gauge are all computed elsewhere and are untouched by it, so a
	// suppressed run still reports exactly what it reported before. The threshold applied
	// is the one decided for this run (notifyFilterDispatch), never the raw setting: below
	// always it needs a confirmed Healthchecks monitor, and an early-error dispatch, which
	// does not go through startNotificationGroup, notifies every outcome.
	policy := o.notifyFilterDispatch
	if !config.IsValidNotifyOn(policy) {
		policy = config.NotifyOnAlways
	}
	outcome := notifyOutcome(stats)
	if cfg != nil && cfg.NotifyOn != "" && !config.IsValidNotifyOn(cfg.NotifyOn) {
		// Mirrors the EMAIL_DELIVERY_METHOD handling below: the parser passes an
		// unrecognised value through and the point of use is where it gets named,
		// because that is where there is a logger the operator will read.
		o.logger.Warning("NOTIFY_ON=%q not recognized (allowed: always|warning|failure); delivering every outcome", cfg.NotifyOn)
	}
	if stats != nil {
		o.logger.Debug("notifications dispatch: run outcome=%s warnings=%d errors=%d", outcome, stats.WarningCount, stats.ErrorCount)
	}
	if notify.NotifyOnAllows(policy, outcome) {
		o.logger.Info("Notifications: sending...")
	} else {
		o.logger.Info("Notifications: skipped")
	}

	// If email notifications are disabled in configuration, reflect this explicitly
	// in the aggregated backup stats so that downstream channels (e.g. Telegram)
	// render the Email status as "disabled" (➖) instead of an optimistic default.
	if stats != nil && cfg != nil && !cfg.EmailEnabled {
		stats.EmailStatus = "disabled"
	}

	entries := []notifierEntry{
		{name: "Email", enabled: cfg != nil && cfg.EmailEnabled},
		{name: "Telegram", enabled: cfg != nil && cfg.TelegramEnabled},
		{name: "Gotify", enabled: cfg != nil && cfg.GotifyEnabled},
		{name: "Webhook", enabled: cfg != nil && cfg.WebhookEnabled},
		// R3 (Fase 1): Healthchecks stays LAST in this dispatch order; do not reorder it
		// without re-checking the magic-link capture + outcome semantics below.
		// Always-visible healthchecks status; LAST so the Telegram relay above has
		// already captured any portal magic-link onto stats.HealthcheckLink. Gated on
		// HEALTHCHECK_ENABLED (independent of Telegram). Same const as Name() so it is
		// dispatched exactly once.
		{name: healthchecksSectionName, enabled: cfg != nil && cfg.HealthcheckEnabled},
	}

	channelsByName := make(map[string]NotificationChannel, len(o.notificationChannels))
	for _, ch := range o.notificationChannels {
		if ch == nil {
			continue
		}
		name := strings.TrimSpace(ch.Name())
		if name == "" {
			continue
		}
		channelsByName[name] = ch
	}

	usedChannels := make(map[NotificationChannel]bool, len(o.notificationChannels))

	for _, entry := range entries {
		if !entry.enabled {
			o.logger.Skip("%s: disabled", entry.name)
			continue
		}

		channel, ok := channelsByName[entry.name]
		if !ok || channel == nil {
			if entry.name == "Email" && cfg != nil {
				method := strings.TrimSpace(cfg.EmailDeliveryMethod)
				method = cmp.Or(method, "relay")
				o.logger.Warning("%s: enabled but not initialized (EMAIL_DELIVERY_METHOD=%q; allowed: relay|sendmail|pmf)", entry.name, method)

				if stats != nil && strings.TrimSpace(stats.EmailStatus) == "" {
					stats.EmailStatus = "error"
				}
			} else {
				o.logger.Warning("%s: enabled but not initialized", entry.name)
			}
			// An enabled channel that failed to initialize sent nothing: record an "error"
			// outcome so its per-channel healthchecks sensor goes DOWN instead of silently
			// absent. The Healthchecks section entry is a reporting surface, not a notify
			// channel, so it never gets a per-channel result.
			if entry.name != healthchecksSectionName {
				setNotifyResult(stats, entry.name, "error")
			}
			continue
		}

		// Claimed before the NOTIFY_ON gate below, so a suppressed channel is not picked
		// up again by the remainder loop and skipped a second time.
		usedChannels[channel] = true

		// NOTIFY_ON is applied here, BELOW the initialization check above and not before
		// it. A channel that is enabled but failed to initialize is a broken configuration,
		// not a quiet run: it has to keep warning and keep recording "error" whatever the
		// threshold says. Gating earlier would hide a misconfigured notifier behind the
		// very setting the operator uses to stop reading successful runs, and would drop
		// the WARNING that promotes that run's exit code -- which NOTIFY_ON must not touch.
		if !notifyOnExempt(channel) && !notify.NotifyOnAllows(policy, outcome) {
			o.logger.Skip("%s: filtered", entry.name)
			// Record the suppression so stats.NotifyResults stays non-empty. An empty
			// map makes persistNotifyResults write {} and the daemon then bails on
			// len(nr.Results)==0, which would leave every per-channel sensor to go DOWN
			// on grace expiry after each quiet run. "filtered" is skipped without a ping,
			// like "disabled", but the daemon keeps the channel's row, so its last real
			// delivery stays visible (a daemon that predates it prunes it like "disabled").
			setNotifyResult(stats, entry.name, notifyResultFiltered)
			continue
		}

		_ = channel.Notify(ctx, stats) // Ignore errors - notifications are non-critical
	}

	// Dispatch any remaining channels (custom or future ones) that weren't part of the fixed list above.
	// NOTIFY_ON applies here too, under the same exemption: a channel is filtered because it
	// SENDS, and the operator asking for quiet successes means all of them, not just the four
	// the table happens to name today.
	for _, ch := range o.notificationChannels {
		if ch == nil || usedChannels[ch] {
			continue
		}
		name := strings.TrimSpace(ch.Name())
		if !notifyOnExempt(ch) && !notify.NotifyOnAllows(policy, outcome) {
			o.logger.Skip("%s: filtered", name)
			setNotifyResult(stats, name, notifyResultFiltered)
			continue
		}
		_ = ch.Notify(ctx, stats)
	}

	// Hand the per-channel outcomes to the daemon (Fase 2B): env-gated, so only the daemon's
	// supervised child (which has EnvRunID set) writes; a bare `proxsave --backup` no-ops.
	o.persistNotifyResults(stats)
}

// persistNotifyResults writes the per-channel notify outcomes to the handoff file the daemon
// reads after the child exits, to ping one healthchecks check per channel. Best-effort and
// env-gated on EnvRunID (set only by the daemon on its child), so a non-daemon run leaves no
// stray file. Writes an empty results object when nothing was recorded so the daemon can tell
// "child ran, nothing to report" from "child crashed" (a missing/stale file).
func (o *Orchestrator) persistNotifyResults(stats *BackupStats) {
	if o.cfg == nil || strings.TrimSpace(o.cfg.BaseDir) == "" || stats == nil {
		return
	}
	rid := strings.TrimSpace(os.Getenv(health.EnvRunID))
	if rid == "" {
		return
	}
	if err := health.WriteNotifyResults(o.cfg.BaseDir, rid, time.Now().Unix(), stats.NotifyResults); err != nil {
		o.logger.Debug("notify results handoff write failed: %v", err)
	}
}

// startNotificationGroup is the notification boundary. Keep the issue snapshot
// immediately adjacent to dispatchNotifications; no logging belongs between them.
func (o *Orchestrator) startNotificationGroup(ctx context.Context, stats *BackupStats) {
	if o == nil {
		return
	}
	// The threshold is decided (and, when the relay's answer expired, re-read) BEFORE the issue
	// snapshot: its DEBUG lines must not fall between the snapshot and the dispatch. Phase [7]
	// states only the outcome, after the refresh's DEBUG evidence (the relay read or the reuse);
	// the details are in the initialization block. It is an INFO even when not applied: a
	// WARNING here would raise the run's exit code.
	d := notifyfilter.Decision{Requested: notifyfilter.Negotiated(o.cfg), Effective: config.NotifyOnAlways}
	if o.notifyFilterRefresh != nil {
		d = o.notifyFilterRefresh(ctx)
	} else if o.logger != nil {
		o.logger.Debug("notifications dispatch: no init decision requested=%s fallback=%s", d.Requested, d.Effective)
	}
	o.notifyFilterDispatch = d.Effective
	if o.logger != nil {
		o.logger.Info("%s", d.Outcome())
	}
	o.snapshotPreNotificationIssues(stats)
	applyIssueExitCode(stats)
	o.dispatchNotifications(ctx, stats)
}

func (o *Orchestrator) snapshotPreNotificationIssues(stats *BackupStats) {
	o.refreshLogIssuesFromFile(stats, true)
}

func (o *Orchestrator) refreshLogIssuesFromFile(stats *BackupStats, includeCategories bool) {
	if stats == nil {
		return
	}
	// Without a logger there is nothing to check the file against: the file decides, as
	// it always did.
	if o.logger == nil {
		if strings.TrimSpace(stats.LogFilePath) == "" {
			return
		}
		categories, errorCount, warningCount, notifyCount := ParseLogCounts(stats.LogFilePath, 0)
		o.storeLogIssues(stats, includeCategories, categories, errorCount, warningCount, notifyCount)
		return
	}

	// No cap: the notifications list every problem; the chat webhooks keep their own
	// short list (webhook_payloads.go).
	var (
		categories                            []notify.LogCategory
		errorCount, warningCount, notifyCount int
		err                                   error
		path                                  = strings.TrimSpace(stats.LogFilePath)
		runInfo                               = o.logger.RunLogFileInfo()
	)
	if path == "" {
		err = errors.New("no run log file")
	} else {
		categories, errorCount, warningCount, notifyCount, err = parseRunLogCounts(path, runInfo, 0)
	}
	if err != nil {
		// The file is missing, never opened for this run, or is not the file of this run
		// (replaced during it): it cannot speak for the run, and reading zeros from it
		// would exit 0 over printed WARNINGs. The logger's own counters decide.
		o.logger.Debug("Run log not usable as the file of this run (%v): counts taken from the logger", err)
		errorCount = int(o.logger.ErrorCount())
		warningCount = int(o.logger.WarningCount())
		notifyCount = int(o.logger.NotifyCount())
		categories, _, _, _ = countLogLines(func(each func(string)) {
			for _, line := range o.logger.IssueLines() {
				each(line)
			}
		}, 0)
		o.storeLogIssues(stats, includeCategories, categories, errorCount, warningCount, notifyCount)
		return
	}
	// A file that lost lines (write errors, timeouts, a disabled sink) undercounts: the
	// exit code and the healthchecks ping then read a clean run. Take the higher of the
	// file's counts and the logger's own.
	if o.logger.FileIncomplete() {
		o.logger.Debug("Run log incomplete: counts file errors=%d warnings=%d notify=%d, logger errors=%d warnings=%d notify=%d",
			errorCount, warningCount, notifyCount, o.logger.ErrorCount(), o.logger.WarningCount(), o.logger.NotifyCount())
		errorCount = max(errorCount, int(o.logger.ErrorCount()))
		warningCount = max(warningCount, int(o.logger.WarningCount()))
		notifyCount = max(notifyCount, int(o.logger.NotifyCount()))
	}
	o.storeLogIssues(stats, includeCategories, categories, errorCount, warningCount, notifyCount)
}

func (o *Orchestrator) storeLogIssues(stats *BackupStats, includeCategories bool, categories []notify.LogCategory, errorCount, warningCount, notifyCount int) {
	stats.ErrorCount = errorCount
	stats.WarningCount = warningCount
	stats.NotifyCount = notifyCount
	if includeCategories {
		stats.LogCategories = categories
	} else {
		stats.LogCategories = nil
	}
}

func applyIssueExitCode(stats *BackupStats) {
	if stats == nil {
		return
	}

	if stats.ErrorCount > 0 {
		if stats.ExitCode == types.ExitSuccess.Int() || stats.ExitCode == types.ExitGenericError.Int() {
			stats.ExitCode = types.ExitBackupError.Int()
		}
		return
	}

	// Warnings and notify (notification/communication) issues are warning-weight:
	// they promote a clean run to the generic exit code but never to backup error.
	// The error branch above already returned for real errors, so a notify issue can
	// never mask one.
	if (stats.WarningCount > 0 || stats.NotifyCount > 0) && stats.ExitCode == types.ExitSuccess.Int() {
		stats.ExitCode = types.ExitGenericError.Int()
	}
}

// DispatchEarlyErrorNotification sends notifications for errors that occurred before backup started
// This creates a minimal BackupStats with error information for notification purposes
func (o *Orchestrator) DispatchEarlyErrorNotification(ctx context.Context, earlyErr *EarlyErrorState) *BackupStats {
	if o == nil || o.logger == nil || earlyErr == nil || !earlyErr.HasError() {
		return nil
	}

	o.logger.Info("Sending notifications for early error: %s phase", earlyErr.Phase)

	// Get hostname
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
		o.logger.Warning("Failed to get hostname: %v", err)
	}

	// Create minimal stats with error information
	stats := &BackupStats{
		Hostname:     hostname,
		Timestamp:    earlyErr.Timestamp,
		StartTime:    earlyErr.Timestamp,
		EndTime:      earlyErr.Timestamp,
		Failed:       true, // an early-init failure IS a failed run (status=error)
		ExitCode:     earlyErr.ExitCode.Int(),
		ErrorCount:   1,
		WarningCount: 0,
		LocalStatus:  "error",
	}

	phaseLabel := describeEarlyErrorPhase(earlyErr.Phase)
	errorMessage := ""
	if earlyErr.Error != nil {
		errorMessage = earlyErr.Error.Error()
	}
	if phaseLabel != "" && errorMessage != "" {
		stats.LocalStatusSummary = fmt.Sprintf("%s: %s", phaseLabel, errorMessage)
	} else if errorMessage != "" {
		stats.LocalStatusSummary = errorMessage
	} else {
		stats.LocalStatusSummary = "Initialization error"
	}

	// Try to populate version info from orchestrator
	if o.version != "" {
		stats.Version = o.version
		stats.ScriptVersion = o.version
	}
	if o.envInfo != nil {
		stats.ProxmoxType = o.envInfo.Type
		stats.ProxmoxTargets = append([]string(nil), o.envInfo.Type.Targets()...)
		stats.ProxmoxVersion = o.envInfo.Version
		stats.PVEVersion = o.envInfo.PVEVersion
		stats.PBSVersion = o.envInfo.PBSVersion
	}
	if o.proxmoxVersion != "" {
		stats.ProxmoxVersion = o.proxmoxVersion
	}
	stats.ServerID = strings.TrimSpace(o.serverID)
	stats.ServerMAC = strings.TrimSpace(o.serverMAC)

	// Set log file path if logger has one
	if logPath := o.logger.GetLogFilePath(); logPath != "" {
		stats.LogFilePath = logPath
	}

	// Export a Prometheus "fail" metric (status=error) so textfile-based alerting
	// fires on early-init failures too; otherwise the textfile keeps the last
	// successful run's metrics. Self-gated by MetricsEnabled && !dryRun.
	if o.shouldExportBackupMetrics(stats) {
		o.ensureBackupStatsTiming(stats)
		o.exportPrometheusBackupMetrics(stats)
	}

	// Honor dry-run like the normal finalize path: never send real notifications.
	if o.dryRun {
		o.logger.Info("[DRY RUN] Would send early-error notification: %s", stats.LocalStatusSummary)
		return stats
	}

	// Dispatch notifications with minimal stats. Early errors are already
	// represented in stats and may not be present in the log file yet.
	o.dispatchNotifications(ctx, stats)

	return stats
}

// dispatchNotificationsAndLogs runs the notification phase and log-file management.
// It is used both on success and on error paths, so notifications still go out
// and the log is always closed/rotated.
func (o *Orchestrator) dispatchNotificationsAndLogs(ctx context.Context, stats *BackupStats) {
	if o == nil || o.logger == nil {
		return
	}

	// The SKIP lines of the disabled storage tiers close step [6]
	// (logDisabledStorageTargets), grouped with the storage operations.

	// Phase 2: Notifications (non-critical - failures don't abort backup)
	// Notification errors are logged but never propagated
	fmt.Println()
	o.logStep(8, "Notifications - dispatching channels")
	o.startNotificationGroup(ctx, stats)
}

func (o *Orchestrator) syncStorageTargets(ctx context.Context, stats *BackupStats) error {
	if o == nil {
		return nil
	}
	// Phase 1: Storage operations (critical - failures abort backup)
	for _, target := range o.storageTargets {
		if err := target.Sync(ctx, stats); err != nil {
			return &BackupError{
				Phase: "storage",
				Err:   fmt.Errorf("storage target failed: %w", err),
				Code:  types.ExitStorageError,
			}
		}
	}
	return nil
}

// FinalizeAfterRun dispatches notifications (when applicable) and ensures the log
// file is closed/copied to the configured destinations. Safe to call multiple times.
func (o *Orchestrator) FinalizeAfterRun(ctx context.Context, stats *BackupStats) {
	if o == nil {
		return
	}

	if !o.dryRun && stats != nil {
		o.dispatchNotificationsAndLogs(ctx, stats)
	}

	o.FinalizeAndCloseLog(ctx)
}

// FinalizeAndCloseLog closes the active log file (if any) and copies it to
// secondary/cloud storage destinations.
func (o *Orchestrator) FinalizeAndCloseLog(ctx context.Context) {
	if o == nil || o.logger == nil {
		return
	}

	logFilePath := o.logger.GetLogFilePath()
	if logFilePath == "" {
		o.logger.Debug("No log file to close (logging to stdout only)")
		return
	}

	fmt.Println()
	o.logStep(9, "Log file management")
	o.logger.Info("Closing log file: %s", logFilePath)
	if err := o.logger.CloseLogFile(); err != nil {
		o.logger.Warning("Failed to close log file: %v", err)
		return
	}
	o.logger.Debug("Log file closed successfully")

	// Copy log to secondary and cloud storage
	if err := o.dispatchLogFile(ctx, logFilePath); err != nil {
		o.logger.Warning("Log file dispatch failed: %v", err)
	}
}

// dispatchLogFile copies the log file to secondary and cloud storage
func (o *Orchestrator) dispatchLogFile(ctx context.Context, logFilePath string) error {
	if o.cfg == nil {
		return nil
	}

	fs := o.filesystem()
	logFileName := filepath.Base(logFilePath)
	o.logger.Info("Dispatching log file: %s", logFileName)

	// All log-dispatch FS ops are bounded by FS_IO_TIMEOUT so a dead/stale mount on
	// the source (LOG_PATH), the secondary destination (SecondaryLogPath), or the
	// cloud local source cannot wedge the finalize in an uninterruptible (D-state)
	// syscall. On timeout: warn and skip that destination (best-effort). Background
	// ctx (not the run ctx): the log must ship at shutdown even when the run was
	// cancelled (Ctrl+C); FS_IO_TIMEOUT alone bounds it.
	timeout := o.fsIoTimeout()

	// The log is opened once (see dispatchSource) and every destination reads that
	// descriptor, never the name again.
	src := newDispatchSource(fs, logFilePath, timeout)
	defer src.close()

	// Copy to secondary storage. Bound the dir-create and the copy: both the source
	// read (LOG_PATH) and the destination write (SecondaryLogPath) may be dead mounts.
	if o.cfg.SecondaryEnabled && o.cfg.SecondaryLogPath != "" {
		secondaryLogPath := filepath.Join(o.cfg.SecondaryLogPath, logFileName)
		o.logger.Debug("Copying log to secondary: %s", secondaryLogPath)
		o.logger.Info("Secondary: %s", secondaryLogPath)

		// Each failure is one fact line and the outcome; the full error and the path
		// it names stay in DEBUG. A dry run writes nothing: the Secondary copy has no
		// check that only reads, so it goes straight to the SKIP (no directory created).
		var srcErr, mkErr error
		if !o.dryRun {
			srcErr = src.open()
		}
		if !o.dryRun && !replaced(srcErr) {
			_, mkErr = safefs.Run(context.Background(), "logmkdir", o.cfg.SecondaryLogPath, timeout, func() (struct{}, error) {
				return struct{}{}, fs.MkdirAll(o.cfg.SecondaryLogPath, 0755)
			})
		}
		switch {
		case o.dryRun:
			o.logger.Debug("Log copy: dry run, %s not copied to %s (no directory created)", logFilePath, secondaryLogPath)
			o.logger.Skip("Log copy: dry run mode")
		case replaced(srcErr):
			o.logger.Debug("Secondary log copy: source log %s is not a regular file any more: %v", logFilePath, srcErr)
			o.logger.Info("%s", replacedSourceFact)
			o.logger.Warning("%s Log not copied to secondary", theme.SymbolWarning)
		case mkErr != nil && errors.Is(mkErr, safefs.ErrTimeout):
			o.logger.Debug("Secondary log copy: creating %s timed out after %s (dead/stale mount?): %v", o.cfg.SecondaryLogPath, timeout, mkErr)
			o.logger.Info("  Directory not created: timed out after %s", safefs.WholeSeconds(timeout))
			o.logger.Warning("%s Log not copied to secondary", theme.SymbolWarning)
		case mkErr != nil:
			o.logger.Debug("Secondary log copy: failed to create %s: %v", o.cfg.SecondaryLogPath, mkErr)
			o.logger.Info("  Directory not created: %s", safefs.SystemErrorText(mkErr))
			o.logger.Warning("%s Log not copied to secondary", theme.SymbolWarning)
		default:
			err := srcErr
			if err == nil {
				err = boundedCopyReplacing(context.Background(), fs, src.reader(), secondaryLogPath, timeout)
			}
			switch {
			case err == nil:
				o.logger.Info("%s Log copied to secondary", theme.SymbolSuccess)
			case errors.Is(err, safefs.ErrTimeout):
				o.logger.Debug("Secondary log copy: copy to %s timed out after %s (dead/stale mount?): %v", secondaryLogPath, timeout, err)
				o.logger.Info("  Copy failed: timed out after %s", safefs.WholeSeconds(timeout))
				o.logger.Warning("%s Log not copied to secondary", theme.SymbolWarning)
			default:
				o.logger.Debug("Secondary log copy: failed to copy to %s: %v", secondaryLogPath, err)
				o.logger.Info("  Copy failed: %s", safefs.SystemErrorText(err))
				o.logger.Warning("%s Log not copied to secondary", theme.SymbolWarning)
			}
		}
	}

	// Copy to cloud storage. rclone reads the LOCAL source log; a dead/stale LOG_PATH
	// mount can wedge that read in an uninterruptible syscall that rclone's own
	// --timeout (remote IO) and the deadline-less ctx do not bound. Probe the source
	// with a bounded stat first and skip the cloud copy if it is unreachable.
	if o.cfg.CloudEnabled {
		if cloudBase := strings.TrimSpace(o.cfg.CloudLogPath); cloudBase != "" {
			destination := buildCloudLogDestination(cloudBase, logFileName, o.cfg.CloudRemote)
			o.logger.Info("Cloud: %s", destination)

			// With CLOUD_REMOTE a local directory, a CLOUD_LOG_PATH that resolves
			// outside it is refused: nothing is copied there.
			// The source probe still runs: its result stays in DEBUG beside the refusal.
			cloudRoot, outside := storage.LocalCloudLogOutside(cloudBase, o.cfg.CloudRemote)
			probeErr := src.open()
			switch {
			case outside:
				o.logger.Debug("Cloud log copy: CLOUD_LOG_PATH %s resolves to %s, outside the CLOUD_REMOTE directory %s", cloudBase, destination, cloudRoot)
				if probeErr != nil {
					o.logger.Debug("Cloud log copy: source log %s not accessible either: %v", logFilePath, probeErr)
				} else {
					o.logger.Debug("Cloud log copy: source log %s is readable", logFilePath)
				}
				o.logger.Info("  CLOUD_LOG_PATH: outside %s", cloudRoot)
				if replaced(probeErr) {
					o.logger.Info("%s", replacedSourceFact)
				}
				o.logger.Warning("%s Log not copied to cloud", theme.SymbolWarning)
			case probeErr != nil && errors.Is(probeErr, safefs.ErrTimeout):
				o.logger.Debug("Cloud log copy: source log %s unreachable after %s (dead/stale mount?): %v", logFilePath, timeout, probeErr)
				o.logger.Info("  Source log not accessible: timed out after %s", safefs.WholeSeconds(timeout))
				o.logger.Warning("%s Log not copied to cloud", theme.SymbolWarning)
			case replaced(probeErr):
				o.logger.Debug("Cloud log copy: source log %s is not a regular file any more: %v", logFilePath, probeErr)
				o.logger.Info("%s", replacedSourceFact)
				o.logger.Warning("%s Log not copied to cloud", theme.SymbolWarning)
			case probeErr != nil:
				o.logger.Debug("Cloud log copy: cannot open source log %s: %v", logFilePath, probeErr)
				o.logger.Info("  Source log not accessible: %s", safefs.SystemErrorText(probeErr))
				o.logger.Warning("%s Log not copied to cloud", theme.SymbolWarning)
			case o.dryRun:
				// Every check above only reads; the copy is what a dry run leaves out.
				o.logger.Debug("Log copy: dry run, %s not copied to %s", logFilePath, destination)
				o.logger.Skip("Log copy: dry run mode")
			default:
				o.logger.Debug("Copying log to cloud: %s", destination)
				// Detach the upload from the (possibly cancelled) run ctx: like the
				// secondary copy above, the log must still ship at shutdown after a
				// Ctrl+C. UploadToRemotePath bounds a deadline-less ctx itself, so a
				// stalled rclone cannot hang here.
				upload := o.copyLogToCloud
				if o.copyLogToCloudFn != nil {
					upload = o.copyLogToCloudFn
				}
				// rclone takes a path: it gets a private local copy of the descriptor, never
				// the share's name.
				uploadPath, cleanup, copyErr := src.privateCopy()
				var permErr *logPermissionsError
				var err error
				if copyErr == nil {
					err = upload(context.Background(), uploadPath, destination)
				}
				cleanup()
				switch {
				case copyErr != nil:
					o.logger.Debug("Cloud log copy: private copy of %s failed: %v", logFilePath, copyErr)
					o.logger.Info("  Copy failed: %s", safefs.SystemErrorText(copyErr))
					o.logger.Warning("%s Log not copied to cloud", theme.SymbolWarning)
				case errors.As(err, &permErr):
					o.logger.Debug("Cloud log copy: %s uploaded, mode not set: %v", destination, permErr.err)
					o.logger.Info("  Permissions failed: %s: %s", filepath.Base(destination), safefs.SystemErrorText(permErr.err))
					if permErr.checksumNotVerified {
						o.logger.Warning("%s Log copied to cloud, checksum not verified, permissions not set", theme.SymbolWarning)
					} else {
						o.logger.Warning("%s Log copied to cloud, permissions not set", theme.SymbolWarning)
					}
				case errors.Is(err, errLogChecksumNotVerified):
					o.logger.Debug("Cloud log copy: %s uploaded, verified by size only", destination)
					o.logger.Warning("%s Log copied to cloud, checksum not verified", theme.SymbolWarning)
				case err != nil:
					o.logger.Debug("Cloud log copy: failed to upload to %s: %v", destination, err)
					switch {
					case storage.AttemptsReported(err):
						// With several attempts, each one is already a fact with its
						// cause ("  Attempt <i>/<n> failed: ..."): the outcome follows.
					case storage.VerificationFailed(err):
						// The copy went through; what failed is the check of it.
						o.logger.Info("  Verification failed: %s", storage.ErrorCause(err))
					default:
						o.logger.Info("  Copy failed: %s", storage.ErrorCause(err))
					}
					o.logger.Warning("%s Log not copied to cloud", theme.SymbolWarning)
				default:
					o.logger.Info("%s Log copied to cloud", theme.SymbolSuccess)
				}
			}
		}
	}

	o.dispatchLogToBlocks(src)
	return nil
}

// blockLogUploader is a destination block that attaches the run log to what it saved
// in this run (the PBS storage: snapshot upload-log).
type blockLogUploader interface {
	Snapshot() string
	UploadLog(ctx context.Context, logPath string) *block.ServerCause
}

// dispatchLogToBlocks copies the log to the snapshot each destination block saved in
// this run. Like the other copies it runs on a background context: the log must still
// ship after a Ctrl+C; the client bounds its own calls (10 s to connect, 120 s for an
// answer).
func (o *Orchestrator) dispatchLogToBlocks(src *dispatchSource) {
	logFilePath := src.path
	for _, b := range o.backupBlocks {
		uploader, ok := b.(blockLogUploader)
		if !ok {
			continue
		}
		snapshot := uploader.Snapshot()
		if snapshot == "" {
			o.logger.Debug("PBS log copy: no snapshot saved in this run (dry_run=%v)", o.dryRun)
			o.logger.Info("PBS: no snapshot in this run")
			if o.dryRun {
				o.logger.Skip("Log copy: dry run mode")
			} else {
				o.logger.Info("%s Log not copied to PBS", theme.SymbolWarning)
			}
			continue
		}
		o.logger.Info("PBS: %s", snapshot)
		// The PBS client takes a path: it gets a private local copy of the descriptor.
		uploadPath, cleanup, copyErr := "", func() {}, src.open()
		if copyErr == nil {
			uploadPath, cleanup, copyErr = src.privateCopy()
		}
		if copyErr != nil {
			o.logger.Debug("PBS log copy: source log %s not readable for the upload: %v", logFilePath, copyErr)
			if replaced(copyErr) {
				o.logger.Info("%s", replacedSourceFact)
			} else {
				o.logger.Info("  Copy failed: %s", safefs.SystemErrorText(copyErr))
			}
			o.logger.Warning("%s Log not copied to PBS", theme.SymbolWarning)
			continue
		}
		cause := uploader.UploadLog(context.Background(), uploadPath)
		cleanup()
		if cause != nil {
			o.logger.Debug("PBS log copy: upload of %s to %s failed: %s", logFilePath, snapshot, cause.Text)
			for _, line := range cause.Facts() {
				o.logger.Info("%s", line)
			}
			o.logger.Warning("%s Log not copied to PBS", theme.SymbolWarning)
			continue
		}
		o.logger.Info("%s Log copied to PBS", theme.SymbolSuccess)
	}
}

// resolveCloudPath normalizes a cloud path by prepending the remote name if not present.
// Supports both new style (/path) and legacy style (remote:/path). When CLOUD_REMOTE is
// a local directory, a path without ":" lives inside it (storage.LocalCloudLogDir).
func resolveCloudPath(path, cloudRemote string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if dir, ok := storage.LocalCloudLogDir(path, cloudRemote); ok {
		return dir
	}
	// If it already contains ":", it's a legacy full path - use as-is
	if strings.Contains(path, ":") {
		return path
	}
	// Otherwise, use CLOUD_REMOTE
	remote := strings.TrimSpace(cloudRemote)
	if remote == "" {
		return path // fallback, shouldn't happen
	}
	// Extract just the remote name (without any legacy path component)
	if idx := strings.Index(remote, ":"); idx != -1 {
		remote = remote[:idx]
	}
	// Keep the path as-is (including leading slash if present)
	return remote + ":" + path
}

// copyLogToCloud copies a log file to cloud storage using rclone
func (o *Orchestrator) copyLogToCloud(ctx context.Context, sourcePath, destPath string) error {
	// Normalize path using CLOUD_REMOTE if needed. With CLOUD_REMOTE a local directory
	// the destination dispatchLogFile hands over is already the full path inside it
	// (buildCloudLogDestination): resolving it again would join the directory twice.
	if _, local := storage.LocalCloudRemote(o.cfg.CloudRemote); !local {
		destPath = resolveCloudPath(destPath, o.cfg.CloudRemote)
		if !strings.Contains(destPath, ":") {
			return fmt.Errorf("CLOUD_LOG_PATH requires CLOUD_REMOTE to be set: %s", destPath)
		}
	}

	// No write-side hostname: this client only uploads a log file to an explicit
	// remote path and never runs retention, so it has no archives of its own to
	// recognise. It does pick up this host's server identity from cfg, because the
	// constructor reads it there, and that is inert for the same reason: the identity
	// is only ever consulted by ApplyRetention, which this client never calls.
	client, err := storage.NewCloudStorage(o.cfg, o.logger, "")
	if err != nil {
		return fmt.Errorf("failed to initialize cloud storage: %w", err)
	}

	if err := client.UploadToRemotePath(ctx, sourcePath, destPath, true); err != nil {
		return err
	}
	checksumNotVerified := false
	for _, issue := range client.LastStoreIssues() {
		if issue == storage.StoreIssueChecksumNotVerified {
			checksumNotVerified = true
		}
	}
	// rclone writes the log 0644. In a local CLOUD_REMOTE directory it gets the mode the
	// Secondary log copy creates (copyFile, 0640), owner unchanged; the log is there
	// either way.
	if _, err := client.SetLocalLogMode(ctx, destPath, o.cloudFilesystemInfo()); err != nil {
		return &logPermissionsError{err: err, checksumNotVerified: checksumNotVerified}
	}
	if checksumNotVerified {
		return errLogChecksumNotVerified
	}
	return nil
}

// cloudFilesystemInfo is what the storage initialization detected for the cloud
// destination (the registered cloud target's filesystem), nil without one.
func (o *Orchestrator) cloudFilesystemInfo() *storage.FilesystemInfo {
	for _, target := range o.storageTargets {
		if adapter, ok := target.(*StorageAdapter); ok && adapter.backend != nil && adapter.backend.Location() == storage.LocationCloud {
			return adapter.fsInfo
		}
	}
	return nil
}

// logPermissionsError is a log that reached a local CLOUD_REMOTE directory whose mode
// could not be set: dispatchLogFile prints "  Permissions failed: <log>: <cause>" and
// closes the copy with "Log copied to cloud, permissions not set".
type logPermissionsError struct {
	err                 error
	checksumNotVerified bool
}

func (e *logPermissionsError) Error() string {
	return "log copied, permissions not set: " + e.err.Error()
}

func (e *logPermissionsError) Unwrap() error { return e.err }

// errLogChecksumNotVerified is a log that reached the cloud verified by size only: the
// verify path printed the "  Checksum failed" fact, and dispatchLogFile closes the copy
// with "Log copied to cloud, checksum not verified" instead of a failure.
var errLogChecksumNotVerified = errors.New("log copied, checksum not verified")

func buildCloudLogDestination(basePath, fileName, cloudRemote string) string {
	// Normalize path using cloudRemote if basePath doesn't contain ":"
	base := resolveCloudPath(basePath, cloudRemote)
	if base == "" {
		return fileName
	}
	base = strings.TrimRight(base, "/")
	if strings.HasSuffix(base, ":") {
		return base + fileName
	}
	if strings.Contains(base, ":") {
		return base + "/" + fileName
	}
	return filepath.Join(base, fileName)
}

func describeEarlyErrorPhase(phase string) string {
	switch strings.ToLower(strings.TrimSpace(phase)) {
	case "encryption_setup":
		return "Encryption setup failed"
	case "checker_config":
		return "Checker configuration failed"
	case "storage_init":
		return "Storage initialization failed"
	case "pre_backup_checks":
		return "Pre-backup checks failed"
	default:
		if phase == "" {
			return "Initialization failed"
		}
		return fmt.Sprintf("%s failed", phase)
	}
}

// SetNotifyFilter hands the orchestrator the threshold decided at initialization and the refresh
// that decides it again before dispatch (cmd/proxsave notify_filter.go).
func (o *Orchestrator) SetNotifyFilter(refresh func(context.Context) notifyfilter.Decision) {
	if o != nil {
		o.notifyFilterRefresh = refresh
	}
}
