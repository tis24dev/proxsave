// Package main contains the proxsave command entrypoint.
package main

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tis24dev/proxsave/internal/block"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/health"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/notify"
	"github.com/tis24dev/proxsave/internal/notifyfilter"
	"github.com/tis24dev/proxsave/internal/orchestrator"
)

func initializeBackupNotifications(opts backupModeOptions, orch *orchestrator.Orchestrator) {
	logger := opts.logger

	// Register notifier secrets so they are scrubbed from every log line
	// (defense-in-depth on top of the per-notifier source redaction).
	registerNotificationSecrets(logger, opts.cfg)

	logging.Step("Initializing notification channels")
	notifyDone := logging.DebugStart(logger, "notifications init", "")
	initializeEmailNotification(opts, orch)
	initializeTelegramNotification(opts, orch)
	initializeGotifyNotification(opts, orch)
	initializeWebhookNotification(opts, orch)
	section := initializeHealthcheckSection(opts, orch)
	logNotifyFilterInit(opts, orch, section)
	notifyDone(nil)

	fmt.Println()
}

// registerNotificationSecrets registers the notifier credentials with the logger
// so they are masked out of any log line. The public Cloudflare relay
// worker token / HMAC secret are intentionally NOT registered (documented
// shared anti-abuse credentials, not confidential).
func registerNotificationSecrets(logger *logging.Logger, cfg *config.Config) {
	if logger == nil || cfg == nil {
		return
	}
	logger.RegisterSecret(cfg.TelegramBotToken)
	logger.RegisterSecret(cfg.TelegramNotifySecret)
	logger.RegisterSecret(cfg.GotifyToken)
	registerURLComponentSecrets(logger, cfg.GotifyServerURL)
	if cfg.WebhookEnabled {
		for _, ep := range cfg.BuildWebhookConfig().Endpoints {
			logger.RegisterSecret(ep.URL)
			registerURLComponentSecrets(logger, ep.URL)
			logger.RegisterSecret(ep.Auth.Token)
			logger.RegisterSecret(ep.Auth.Secret)
			logger.RegisterSecret(ep.Auth.Pass)
			// A custom header value is a credential whatever the header is called, but
			// only what looks like one is registered ("ProxSave" or "production" must stay
			// readable): what follows a known auth scheme always, a plain value when it
			// looks like a credential.
			for _, value := range ep.Headers {
				if rest := afterAuthScheme(value); rest != "" {
					logger.RegisterSecret(rest)
				}
				if looksLikeCredential(value) {
					logger.RegisterSecret(value)
				}
			}
		}
	}
}

// authSchemes are the credential schemes a header value may start with.
var authSchemes = []string{"bearer", "basic", "token", "digest", "apikey"}

// afterAuthScheme returns what follows a leading auth scheme and a space in v
// (case-insensitive), or "" when v does not start with one.
func afterAuthScheme(v string) string {
	v = strings.TrimSpace(v)
	scheme, rest, ok := strings.Cut(v, " ")
	if !ok || !slices.Contains(authSchemes, strings.ToLower(scheme)) {
		return ""
	}
	return strings.TrimSpace(rest)
}

// looksLikeCredential reports whether a path segment, query value, user name or header
// value is shaped like a token: at least 15 characters (a Gotify app token), with both
// letters and digits.
// Ordinary words ("backup", "storage", "ProxSave") are not, so they stay readable in the
// log lines that happen to contain them.
func looksLikeCredential(s string) bool {
	if utf8.RuneCountInString(s) < 15 {
		return false
	}
	var letter, digit bool
	for _, r := range s {
		switch {
		case unicode.IsLetter(r):
			letter = true
		case unicode.IsDigit(r):
			digit = true
		}
	}
	return letter && digit
}

// registerURLComponentSecrets registers the parts of a webhook or Gotify URL that can be
// the credential, each as a whole value: the password of the user info always, and every
// path segment, query value and user name that looks like a credential. The whole URL
// (registered by the caller) only matches the text as configured, not as an error
// re-serializes it.
func registerURLComponentSecrets(logger *logging.Logger, rawURL string) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return
	}
	register := func(v string) {
		if looksLikeCredential(v) {
			logger.RegisterSecret(v)
		}
	}
	if u.User != nil {
		register(u.User.Username())
		if password, ok := u.User.Password(); ok {
			logger.RegisterSecret(password)
		}
	}
	for seg := range strings.SplitSeq(u.Path, "/") {
		register(seg)
	}
	for seg := range strings.SplitSeq(u.EscapedPath(), "/") {
		register(seg)
	}
	for _, values := range u.Query() {
		for _, v := range values {
			register(v)
		}
	}
}

func initializeEmailNotification(opts backupModeOptions, orch *orchestrator.Orchestrator) {
	cfg := opts.cfg
	logger := opts.logger
	if !cfg.EmailEnabled {
		logging.DebugStep(logger, "notifications init", "email disabled")
		logging.Skip("Email: disabled")
		return
	}

	logging.DebugStep(logger, "notifications init", "email enabled")
	emailConfig := notify.EmailConfig{
		Enabled:          true,
		DeliveryMethod:   notify.EmailDeliveryMethod(cfg.EmailDeliveryMethod),
		FallbackSendmail: cfg.EmailFallbackSendmail,
		Recipient:        cfg.EmailRecipient,
		From:             cfg.EmailFrom,
		CloudRelayConfig: notify.CloudRelayConfig{
			WorkerURL:   cfg.CloudflareWorkerURL,
			WorkerToken: notify.DefaultCloudRelayConfig.WorkerToken,
			HMACSecret:  notify.DefaultCloudRelayConfig.HMACSecret,
			Timeout:     cfg.WorkerTimeout,
			MaxRetries:  cfg.WorkerMaxRetries,
			RetryDelay:  cfg.WorkerRetryDelay,
		},
	}
	emailNotifier, err := notify.NewEmailNotifier(emailConfig, opts.envInfo.Type, logger)
	if err != nil {
		logging.Warning("Failed to initialize Email notifier: %v", err)
		return
	}
	emailAdapter := orchestrator.NewNotificationAdapter(emailNotifier, logger)
	orch.RegisterNotificationChannel(emailAdapter)
	logging.Info("✓ Email initialized (mode: %s)", cfg.EmailDeliveryMethod)
}

// initializeHealthcheckSection verifies the healthchecks config at run start and
// registers the Phase-7 section, EXACTLY like the other notification channels: it prints
// a real init line (SKIP when disabled, a report that disables the section on a config or
// daemon problem, or a "✓ initialized" when usable) instead of being silent. This is a
// CONFIG-only check (no network); the REAL transmission state is reported later by the
// Phase-7 section from the daemon status file. Registering only when usable keeps a
// disabled/broken section out of the dispatch, and the Phase-7 entries loop renders the
// matching "disabled" / "enabled but not initialized" line just as it does for the others.
//
// That problem report is a WARNING on BOTH engines, and it costs the run the same exit code
// on both. reportHealthchecksUnusable only adds the ENGINE to the reason, because "the daemon
// is not there" reads differently on a host that was never meant to have one.
// initializeHealthcheckSection returns how the section ended (notifyfilter.Section*),
// which the NOTIFY_ON decision reads right after it.
func initializeHealthcheckSection(opts backupModeOptions, orch *orchestrator.Orchestrator) string {
	cfg := opts.cfg
	logger := opts.logger
	if cfg == nil || !cfg.HealthcheckEnabled {
		logging.DebugStep(logger, "notifications init", "healthchecks disabled")
		logging.Skip("Healthchecks: disabled")
		return notifyfilter.SectionDisabled
	}
	// Verify config, then that the monitoring daemon (the ONLY pinger) is actually alive -
	// a valid config is worthless if the daemon is down. On ANY problem, switch the
	// channel to disabled EXACTLY like checkTelegramServerStatus does for a failed
	// centralized handshake (main_identity.go): so the whole flow treats it as disabled.
	// reportHealthchecksUnusable warns either way and names the engine in the reason when the
	// host is on cron. Both probes still RUN in cron mode: their verdict is what fills in that
	// reason, and a cron host that really does have a live daemon returns no problem here at
	// all and initializes normally.
	if problem := healthcheckConfigProblem(cfg); problem != "" {
		reportHealthchecksUnusable(cfg, logger, problem)
		return notifyfilter.SectionDisabled
	}
	if problem := healthcheckDaemonProblem(opts.ctx, cfg, logger); problem != "" {
		reportHealthchecksUnusable(cfg, logger, problem)
		return notifyfilter.SectionNotTransmitting
	}
	logging.DebugStep(logger, "notifications init", "healthchecks enabled (mode=%s, daemon up)", cfg.HealthcheckMode)
	orch.RegisterNotificationChannel(orchestrator.NewHealthchecksChannel(cfg, logger))
	logging.Info("✓ Healthchecks initialized (mode: %s)", cfg.HealthcheckMode)
	if cfg.HealthcheckMode == config.HealthcheckModeSelf && !selfMonitorConfirmed(cfg, logger) {
		return notifyfilter.SectionSelfUnconfirmed
	}
	return notifyfilter.SectionInitialized
}

// selfMonitorConfirmed reports whether, in self mode, the operator's own monitor is
// known to receive: a backup check is configured and the last heartbeat reached it.
// NOTIFY_ON filters the other channels only then (docs/HEALTHCHECKS.md): a fresh
// heartbeat that failed (TxUnreachable: the monitor is down, or the check was
// deleted) or never had a URL (TxNotProvisioned) used to count as transmitting, and
// the run that knew the monitor was down was itself filtered.
//
// The backup check counts only as the URL the daemon pings (HealthcheckSelfPingURL):
// an ID without a ping endpoint resolves to none, and no backup ping was ever sent.
// A last backup ping answered HTTP 404 means the check does not exist on the monitor.
func selfMonitorConfirmed(cfg *config.Config, logger *logging.Logger) bool {
	if strings.TrimSpace(cfg.HealthcheckSelfPingURL(cfg.HealthcheckBackupURL, cfg.HealthcheckBackupID)) == "" {
		logging.DebugStep(logger, "notifications init", "self monitor unconfirmed: no backup check ping URL, NOTIFY_ON not applied")
		return false
	}
	st, err := health.LoadStatus(cfg.BaseDir)
	if err != nil {
		logging.DebugStep(logger, "notifications init", "self monitor unconfirmed: status unreadable (%v), NOTIFY_ON not applied", err)
		return false
	}
	d := health.Diagnose(st, cfg.HealthcheckHeartbeatInterval, time.Now())
	if d.State == health.TxUnreachable || d.State == health.TxNotProvisioned {
		logging.DebugStep(logger, "notifications init", "self monitor unconfirmed: heartbeat state=%s, NOTIFY_ON not applied", d.State)
		return false
	}
	if d.BackupCheckMissing() {
		logging.DebugStep(logger, "notifications init", "self monitor unconfirmed: the last backup ping got HTTP 404 (no such check), NOTIFY_ON not applied")
		return false
	}
	return true
}

// disableHealthchecks switches the section to disabled with a reason, mirroring
// checkTelegramServerStatus (cmd/proxsave/main_identity.go): a WARNING naming the
// problem, a clean "Healthchecks: disabled" SKIP, and flipping cfg.HealthcheckEnabled so
// the downstream Phase-7 dispatch entries loop renders "Healthchecks: disabled" instead
// of "enabled but not initialized". cfg is the same pointer the dispatcher reads.
func disableHealthchecks(cfg *config.Config, logger *logging.Logger, reason string) {
	logging.DebugStep(logger, "notifications init", "healthchecks disabled: %s", reason)
	logging.Warning("Healthchecks: %s", reason)
	logging.Skip("Healthchecks: disabled")
	cfg.HealthcheckEnabled = false
}

// reportHealthchecksUnusable switches the section off with a reason, WARNS, and adds the
// scheduler engine to that reason when the host is on cron.
//
// The SEVERITY is the same on both engines, and that is deliberate. A WARNING is counted off
// the log file and promotes a clean run to exit 1 (applyIssueExitCode,
// internal/orchestrator/extensions.go), which is the entire point of reporting it:
// HEALTHCHECK_ENABLED=true is a statement that the operator WANTS monitoring, and monitoring
// that silently does nothing is worth an exit code whichever scheduler is running.
//
// What the cron arm adds is the ENGINE, because the same reason means something else there.
// On the daemon engine the daemon IS the scheduler, so "daemon not installed" / "daemon not
// running" is a regression: the host believes it is monitored and is not. On the cron engine
// there is no daemon BY CONSTRUCTION. The two engines are mutually exclusive and every
// reconciler enforces it: reconcileSchedulerAfterInstall tears down a leftover unit whenever
// the mode is cron, and applyCronMode removes the unit on the way back. Only the resident
// daemon ever pings (docs/HEALTHCHECKS.md: "A host still on the cron scheduler reports
// nothing, no matter how the keys below are set"). So the reason names the engine: the key is
// on, and on this engine nothing will ever transmit, whatever the keys say.
//
// This is NOT issue #298 coming back. There the key was left at true by --daemon-remove
// ITSELF, so hosts that had never asked for monitoring warned and exited 1 on every
// successful backup. That loop is closed by the WRITER, not by muting anything here:
// applyCronMode now rolls HEALTHCHECK_ENABLED back on the way out. A host that reverted with
// an OLDER build still carries the stale true and nothing rewrites it for them, so they reach
// this line and see the warning; that is the price of not deciding a monitoring setting on
// evidence that cannot tell "the old revert left it" from "the operator wants it".
//
// A cron host whose daemon is genuinely alive never arrives here at all
// (healthcheckDaemonProblem returns "" and the channel registers as usual), so the one state
// where cron mode really is transmitting keeps its section. That state is not hypothetical:
// applyCronMode persists SCHEDULER_MODE=cron BEFORE it tears the unit down (F09-06), so a
// failed teardown leaves a live, transmitting daemon on a host whose config already reads
// cron.
//
// The cron arm requires a POSITIVE "cron" reading and never an unknown or empty
// SchedulerMode. config.normalizeSchedulerMode already collapses every unrecognised value to
// "cron" before a parsed config reaches here, so the only way to arrive with an empty mode is
// a hand-built Config. That host gets the plain reason without the engine clause, which is
// the right way round: the clause is a claim about how this host is scheduled, and nobody
// stated it.
//
// Both arms flip cfg.HealthcheckEnabled, unchanged from before: the Phase-7 entries loop
// (dispatchNotifications), the effective-state summary (logBackupNotificationSummary) and the
// standalone-run handoff (maybeHandoffManualBackup) all read that one flag, and cfg is the
// same pointer they see.
func reportHealthchecksUnusable(cfg *config.Config, logger *logging.Logger, reason string) {
	if cfg != nil && strings.EqualFold(strings.TrimSpace(cfg.SchedulerMode), "cron") {
		logging.DebugStep(logger, "notifications init", "healthchecks inert on the cron engine: %s", reason)
		// Two lines, like every other channel: the reason, then a bare "disabled". The reason
		// used to be stuffed into the SKIP itself, which left this the one entry in the
		// notification block reading "Healthchecks: disabled (cron mode: ...; daemon not
		// installed)" while Email, Telegram, Gotify and Webhook all read "<channel>: disabled".
		// Telegram sets the shape: "Telegram: 409 - Registration missing on the bot" followed by
		// "Telegram: disabled".
		//
		//
		// The level is WARNING, exactly like the daemon arm; see the doc comment above for why
		// this arm changes the wording and not the severity.
		logging.Warning("Healthchecks: %s (cron mode: only the resident daemon transmits)", reason)
		logging.Skip("Healthchecks: disabled")
		cfg.HealthcheckEnabled = false
		return
	}
	disableHealthchecks(cfg, logger, reason)
}

// healthcheckDaemonProblem verifies the monitoring daemon is actually alive by reading
// its persisted heartbeat (the daemon records its first beat immediately on startup, so
// a fresh beat proves it is running). Returns a specific reason when the daemon is not
// usable (unreadable status, not running, or down/stuck), or "" when it is up. It never
// transmits - it only inspects the local status file the daemon writes.
func healthcheckDaemonProblem(ctx context.Context, cfg *config.Config, logger *logging.Logger) string {
	// The status file answers "is it transmitting?"; systemd answers "does the process
	// exist and run?". Refine the heartbeat diagnosis with the systemd verdict so a
	// running-but-silent daemon (stale binary) is not misreported as "daemon not running".
	presence := daemonPresenceProbe(ctx)
	st, err := health.LoadStatus(cfg.BaseDir)
	if err != nil {
		if presence.Probed {
			d := health.RefineWithPresence(health.Diagnosis{State: health.TxNoHeartbeat}, presence)
			logging.DebugStep(logger, "notifications init",
				"healthchecks status unreadable, presence state=%s installed=%t active=%t", d.State, presence.Installed, presence.Active)
			return health.DaemonProblem(d)
		}
		logging.DebugStep(logger, "notifications init", "healthchecks status unreadable: %v", err)
		return "status file unreadable"
	}
	d := health.Diagnose(st, cfg.HealthcheckHeartbeatInterval, time.Now())
	d = health.RefineWithPresence(d, presence)
	// Shape-only debug, mirroring the Phase-7 section's diagnose line so the init verdict
	// and the run-time section can be cross-read at debug (no URL/secret, just state).
	logging.DebugStep(logger, "notifications init",
		"healthchecks daemon diagnose state=%s daemon_up=%t hb_age=%s installed=%t active=%t",
		d.State, d.DaemonUp, d.HbAge, presence.Installed, presence.Active)
	return health.DaemonProblem(d)
}

// healthcheckConfigProblem returns a short reason when the healthcheck config is
// structurally unusable, or "" when it is fine. Config-only (mirrors how the other
// notifiers validate at init) - it never touches the network or the on-disk secret;
// runtime provisioning/transmission is the Phase-7 section's job (the daemon status file).
func healthcheckConfigProblem(cfg *config.Config) string {
	switch cfg.HealthcheckMode {
	case config.HealthcheckModeSelf:
		// Self mode needs a check to ping: a full alive URL, or an alive check id (the
		// ping endpoint defaults to a public host, so the id/URL is the discriminator).
		// The service-alive (heartbeat / dead-man) check is the mandatory one; a
		// backup-only self config has no liveness signal. Name it precisely so the
		// message is not mistaken for "no monitoring at all".
		if cfg.HealthcheckAliveURL == "" && cfg.HealthcheckAliveID == "" {
			return "no alive check configured"
		}
	default: // centralized
		if strings.TrimSpace(cfg.ServerID) == "" {
			return "no SERVER_ID"
		}
	}
	return ""
}

func initializeTelegramNotification(opts backupModeOptions, orch *orchestrator.Orchestrator) {
	cfg := opts.cfg
	logger := opts.logger
	if !cfg.TelegramEnabled {
		logging.DebugStep(logger, "notifications init", "telegram disabled")
		logging.Skip("Telegram: disabled")
		return
	}

	logging.DebugStep(logger, "notifications init", "telegram enabled (mode=%s)", cfg.TelegramBotType)
	telegramConfig := notify.TelegramConfig{
		Enabled:       true,
		Mode:          notify.TelegramMode(cfg.TelegramBotType),
		BotToken:      cfg.TelegramBotToken,
		ChatID:        cfg.TelegramChatID,
		ServerAPIHost: cfg.ServerAPIHost,
		ServerID:      cfg.ServerID,
		NotifySecret:  cfg.TelegramNotifySecret,
		BaseDir:       cfg.BaseDir,

		ConfirmDelivery: cfg.TelegramConfirmDelivery,
		ConfirmTimeout:  time.Duration(cfg.TelegramConfirmTimeoutS) * time.Second,
		ConfirmInterval: time.Duration(cfg.TelegramConfirmIntervalS) * time.Second,
	}
	telegramNotifier, err := notify.NewTelegramNotifier(telegramConfig, logger)
	if err != nil {
		logging.Warning("Failed to initialize Telegram notifier: %v", err)
		return
	}
	telegramAdapter := orchestrator.NewNotificationAdapter(telegramNotifier, logger)
	orch.RegisterNotificationChannel(telegramAdapter)
	logging.Info("✓ Telegram initialized (mode: %s)", cfg.TelegramBotType)
}

func initializeGotifyNotification(opts backupModeOptions, orch *orchestrator.Orchestrator) {
	cfg := opts.cfg
	logger := opts.logger
	if !cfg.GotifyEnabled {
		logging.DebugStep(logger, "notifications init", "gotify disabled")
		logging.Skip("Gotify: disabled")
		return
	}

	logging.DebugStep(logger, "notifications init", "gotify enabled")
	gotifyConfig := notify.GotifyConfig{
		Enabled:         true,
		ServerURL:       cfg.GotifyServerURL,
		Token:           cfg.GotifyToken,
		PrioritySuccess: cfg.GotifyPrioritySuccess,
		PriorityWarning: cfg.GotifyPriorityWarning,
		PriorityFailure: cfg.GotifyPriorityFailure,
	}
	gotifyNotifier, err := notify.NewGotifyNotifier(gotifyConfig, logger)
	if err != nil {
		logging.Warning("Failed to initialize Gotify notifier: %v", err)
		return
	}
	gotifyAdapter := orchestrator.NewNotificationAdapter(gotifyNotifier, logger)
	orch.RegisterNotificationChannel(gotifyAdapter)
	logging.Info("✓ Gotify initialized")
}

func initializeWebhookNotification(opts backupModeOptions, orch *orchestrator.Orchestrator) {
	cfg := opts.cfg
	logger := opts.logger
	if !cfg.WebhookEnabled {
		logging.DebugStep(logger, "notifications init", "webhook disabled")
		logging.Skip("Webhook: disabled")
		return
	}

	logging.DebugStep(logger, "notifications init", "webhook enabled")
	logging.Debug("Initializing webhook notifier...")
	webhookConfig := cfg.BuildWebhookConfig()
	logging.Debug("Webhook config built: %d endpoints configured", len(webhookConfig.Endpoints))

	webhookNotifier, err := notify.NewWebhookNotifier(webhookConfig, logger)
	if err != nil {
		logging.Warning("Failed to initialize Webhook notifier: %v", err)
		return
	}
	logging.Debug("Creating webhook notification adapter...")
	webhookAdapter := orchestrator.NewNotificationAdapter(webhookNotifier, logger)

	logging.Debug("Registering webhook notification channel with orchestrator...")
	orch.RegisterNotificationChannel(webhookAdapter)
	logging.Info("✓ Webhook initialized (%d endpoint(s))", len(webhookConfig.Endpoints))
}

func logBackupRuntimeSummary(cfg *config.Config, logger *logging.Logger, storageState backupStorageState) {
	logBackupStorageSummary(cfg, storageState)
	logBackupLogSummary(cfg, storageState.pbs)
	logBackupNotificationSummary(cfg, logger)
}

func logBackupStorageSummary(cfg *config.Config, storageState backupStorageState) {
	logging.Info("Storage configuration:")
	logging.Info("  Primary: %s", formatStorageLabel(cfg.BackupPath, storageState.localFS))
	if cfg.SecondaryEnabled {
		logging.Info("  Secondary storage: %s", formatStorageLabel(cfg.SecondaryPath, storageState.secondaryFS))
	} else {
		logging.Skip("  Secondary storage: disabled")
	}
	if cfg.CloudEnabled {
		logging.Info("  Cloud storage: %s", formatStorageLabel(cfg.CloudRemote, storageState.cloudFS))
	} else {
		logging.Skip("  Cloud storage: disabled")
	}
	logPBSStorageSummary(cfg, storageState.pbs)
	fmt.Println()
}

func logBackupLogSummary(cfg *config.Config, pbs *block.PBS) {
	logging.Info("Log configuration:")
	logging.Info("  Primary: %s", cfg.LogPath)
	if cfg.SecondaryEnabled {
		if strings.TrimSpace(cfg.SecondaryLogPath) != "" {
			logging.Info("  Secondary: %s", cfg.SecondaryLogPath)
		} else {
			logging.Skip("  Secondary: disabled (log path not configured)")
		}
	} else {
		logging.Skip("  Secondary: disabled")
	}
	if cfg.CloudEnabled {
		if strings.TrimSpace(cfg.CloudLogPath) != "" {
			logging.Info("  Cloud: %s", cfg.CloudLogPath)
		} else {
			logging.Skip("  Cloud: disabled (log path not configured)")
		}
	} else {
		logging.Skip("  Cloud: disabled")
	}
	logPBSLogSummary(cfg, pbs)
	fmt.Println()
}

// logBackupNotificationSummary prints the EFFECTIVE per-channel state for THIS run, not
// the raw config: every flag has already absorbed the network-preflight, Telegram-handshake
// and Healthchecks-daemon flips, all of which run earlier on this same cfg pointer (proof:
// runNetworkPreflight and initializeServerIdentity precede runBackupMode, and
// initializeBackupNotifications precedes this summary). Healthchecks is listed so the set is
// not silently short a channel; Metrics has no runtime flip, so its effective value always
// equals the configured one.
func logBackupNotificationSummary(cfg *config.Config, logger *logging.Logger) {
	done := logging.DebugStart(logger, "notification summary", "effective post-flip state")
	logging.Info("Notification configuration:")
	logging.Info("  Telegram: %v", cfg.TelegramEnabled)
	logging.Info("  Email: %v", cfg.EmailEnabled)
	logging.Info("  Gotify: %v", cfg.GotifyEnabled)
	logging.Info("  Webhook: %v", cfg.WebhookEnabled)
	logging.Info("  Healthchecks: %v", cfg.HealthcheckEnabled)
	logging.Info("  Metrics: %v", cfg.MetricsEnabled)
	logging.DebugStep(logger, "notification summary",
		"telegram=%t email=%t gotify=%t webhook=%t healthchecks=%t metrics=%t",
		cfg.TelegramEnabled, cfg.EmailEnabled, cfg.GotifyEnabled, cfg.WebhookEnabled, cfg.HealthcheckEnabled, cfg.MetricsEnabled)
	done(nil)
	fmt.Println()
}
