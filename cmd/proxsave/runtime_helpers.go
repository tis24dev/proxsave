package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/orchestrator"
	"github.com/tis24dev/proxsave/internal/safeexec"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/serverbot"
	"github.com/tis24dev/proxsave/internal/storage"
	"github.com/tis24dev/proxsave/internal/types"
	"github.com/tis24dev/proxsave/internal/ui/theme"
)

type ExecInfo struct {
	ExecPath string
	ExecDir  string
	BaseDir  string
	HasBase  bool
}

// getExecInfo detects the running executable once per process.
var getExecInfo = sync.OnceValue(detectExecInfo)

func detectExecInfo() ExecInfo {
	candidates := collectExecPathCandidates()

	execPath := ""
	seen := map[string]struct{}{}
	for _, cand := range candidates {
		clean := filepath.Clean(strings.TrimSpace(cand))
		if clean == "" {
			continue
		}

		if resolved, err := filepath.EvalSymlinks(clean); err == nil && strings.TrimSpace(resolved) != "" {
			clean = resolved
		}
		clean = filepath.Clean(clean)

		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}

		if info, err := os.Stat(clean); err == nil && info.Mode().IsRegular() {
			if info.Mode().Perm()&0o111 == 0 {
				logging.Debug("Skipping %s: lacks executable permissions", clean)
				continue
			}
			execPath = clean
			break
		}
	}

	if execPath == "" {
		warnExecPathMissing()
		return ExecInfo{}
	}

	execDir := filepath.Dir(execPath)
	baseDir, hasBase := resolveBaseDirFromExecutablePath(execPath)

	return ExecInfo{
		ExecPath: execPath,
		ExecDir:  execDir,
		BaseDir:  baseDir,
		HasBase:  hasBase,
	}
}

func detectBaseDir() (string, bool) {
	info := getExecInfo()
	return info.BaseDir, info.HasBase
}

func detectedBaseDirOrFallback() (string, bool) {
	baseDir, found := detectBaseDir()
	if strings.TrimSpace(baseDir) == "" {
		return fallbackBaseDir(), false
	}
	return baseDir, found
}

func resolveBaseDirFromExecutablePath(execPath string) (string, bool) {
	clean := filepath.Clean(strings.TrimSpace(execPath))
	if clean == "" || clean == "." {
		return fallbackBaseDir(), false
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && strings.TrimSpace(resolved) != "" {
		clean = filepath.Clean(resolved)
	}
	if baseDir, ok := baseDirFromStandardExecutableLayout(clean); ok {
		return baseDir, true
	}
	if baseDir, ok := baseDirFromInstallMarkers(filepath.Dir(clean)); ok {
		return baseDir, true
	}
	return fallbackBaseDir(), false
}

func baseDirFromStandardExecutableLayout(execPath string) (string, bool) {
	dir := filepath.Dir(execPath)
	if filepath.Base(dir) != "build" {
		return "", false
	}
	parent := filepath.Dir(dir)
	if parent == "" || parent == "." || parent == string(filepath.Separator) {
		return "", false
	}
	return parent, true
}

func baseDirFromInstallMarkers(startDir string) (string, bool) {
	dir := filepath.Clean(strings.TrimSpace(startDir))
	for dir != "" && dir != "." {
		for _, marker := range []string{"configs", "env", "script", "identity"} {
			if info, err := os.Stat(filepath.Join(dir, marker)); err == nil && info.IsDir() {
				return dir, true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", false
}

func fallbackBaseDir() string {
	if info, err := os.Stat("/opt/proxsave"); err == nil && info.IsDir() {
		return "/opt/proxsave"
	}
	if info, err := os.Stat("/opt/proxmox-backup"); err == nil && info.IsDir() {
		return "/opt/proxmox-backup"
	}
	return "/opt/proxsave"
}

func collectExecPathCandidates() []string {
	var candidates []string

	if path, err := os.Executable(); err == nil && strings.TrimSpace(path) != "" {
		candidates = append(candidates, path)
	} else if err != nil {
		logging.Debug("os.Executable failed: %v", err)
	}

	if resolved, err := filepath.EvalSymlinks("/proc/self/exe"); err == nil && strings.TrimSpace(resolved) != "" {
		candidates = append(candidates, resolved)
	} else if err != nil {
		logging.Debug("EvalSymlinks on /proc/self/exe failed: %v", err)
	}

	arg0 := strings.TrimSpace(os.Args[0])
	if arg0 != "" {
		if filepath.IsAbs(arg0) {
			candidates = append(candidates, arg0)
		} else if abs, err := filepath.Abs(arg0); err == nil {
			candidates = append(candidates, abs)
		} else {
			logging.Debug("Unable to convert argv[0] to absolute path: %v", err)
		}

		if found, err := exec.LookPath(arg0); err == nil && strings.TrimSpace(found) != "" {
			if abs, err := filepath.Abs(found); err == nil {
				candidates = append(candidates, abs)
			} else {
				candidates = append(candidates, found)
			}
		} else if err != nil {
			logging.Debug("exec.LookPath failed for %s: %v", arg0, err)
		}
	}

	return candidates
}

func warnExecPathMissing() {
	// The stderr copy keeps the word: that stream has no level column, so the
	// prefix is its only severity marker (same call as the JSON-mode stderr
	// lines in main_config_modes). The logger line drops it - its column says it.
	msg := "Unable to determine proxsave/proxmox-backup executable path; symlink and cron setup skipped"
	fmt.Fprintln(os.Stderr, "WARNING: "+msg)
	logging.Warning("%s", msg)
}

func checkInternetConnectivity(timeout time.Duration) error {
	type target struct{ network, addr string }
	targets := []target{
		{"tcp", "1.1.1.1:443"},
		{"tcp", "8.8.8.8:53"},
	}
	deadline := time.Now().Add(timeout)
	for _, t := range targets {
		d := net.Dialer{Timeout: time.Until(deadline)}
		if conn, err := d.Dial(t.network, t.addr); err == nil {
			_ = conn.Close()
			return nil
		}
	}
	return fmt.Errorf("no outbound connectivity (checked %d endpoints)", len(targets))
}

func formatBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(bytes)/float64(div), "KMGTPE"[exp])
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	if d < time.Hour {
		return fmt.Sprintf("%.1fm", d.Minutes())
	}
	return fmt.Sprintf("%.1fh", d.Hours())
}

func logServerIdentityValues(serverID, mac string) {
	serverID = strings.TrimSpace(serverID)
	mac = strings.TrimSpace(mac)
	if serverID != "" {
		logging.Info("Server ID: %s", serverID)
	}
	if mac != "" {
		logging.Info("Server MAC Address: %s", mac)
	}
}

// logMonitoringPortalLink is the display boundary for the portal line in the CLI/log
// epilogue. The Healthchecks section carries the values RAW on stats (captured this run
// or best-effort fetched); this sanitizes them once and prints at most one portal block,
// right after the Server MAC Address line so it lands at the very end of the run.
//
// Two states, and the magic-link WINS when both are present: it signs the operator in
// with one click, so it is strictly better than an address plus a password prompt.
//
//	link present -> "Healthchecks Portal: <single-use magic-link>"
//	otherwise    -> "Healthchecks Portal: <sign-in page>" + "Healthchecks Login: <identity>"
//
// The second state only exists once the server confirmed the operator has their own
// password, so the address is actionable rather than a dead end. Nothing is printed for a
// nil stats or when every value fails its gate. Never registers any of it as a log secret
// (it must stay visible).
func logMonitoringPortalLink(stats *orchestrator.BackupStats) {
	if stats == nil {
		return
	}
	if safe := serverbot.SanitizeLoginURL(stats.HealthcheckLink); safe != "" {
		logging.Info("Healthchecks Portal: %s", safe)
		return
	}
	portal := serverbot.SanitizeLoginURL(stats.HealthcheckPortalURL)
	if portal == "" {
		return
	}
	logging.Info("Healthchecks Portal: %s", portal)
	if login := serverbot.SanitizePortalLogin(stats.HealthcheckPortalLogin); login != "" {
		logging.Info("Healthchecks Login: %s", login)
	}
}

// runHostnameWaitDelay bounds how long the "hostname -f" probe below waits, after
// its own deadline has fired or the process has exited, for stdout to drain before
// the pipe is force-closed and Wait is released. It is the reaping half of the
// WithTimeout+WaitDelay pair, and without it the 2 second timeout below bounds
// nothing: CommandContext kills the direct child, but Output waits on the PIPE, and
// any grandchild that inherited stdout still holds it open. Measured at 20 seconds
// on a "hostname" that forks a sleeper and exits at once, where the context never
// even fires. This probe is the first statement of initializeRunLogFile, before the
// run log file exists, so a stall here is invisible on every single run.
//
// 3s mirrors orchestrator.defaultCommandWaitDelay and storage.cloudExecWaitDelay,
// so the worst case is 5 seconds rather than unbounded. A var, not a const, so a
// test can shrink it, matching the idiom in cloud_timeout_test.go.
var runHostnameWaitDelay = safeexec.CommandWaitDelay

func resolveHostname() string {
	if path, err := exec.LookPath("hostname"); err == nil {
		cmdCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		cmd, cmdErr := safeexec.TrustedCommandContext(cmdCtx, path, "-f")
		if cmdErr == nil {
			cmd.WaitDelay = runHostnameWaitDelay
			if out, err := cmd.Output(); err == nil {
				if fqdn := strings.TrimSpace(string(out)); fqdn != "" {
					return fqdn
				}
			}
		}
	}

	host, err := os.Hostname()
	if err != nil {
		return "unknown"
	}

	host = strings.TrimSpace(host)
	if host == "" {
		return "unknown"
	}
	return host
}

func validateFutureFeatures(cfg *config.Config) error {
	if cfg.SecondaryEnabled {
		if err := config.ValidateRequiredSecondaryPath(cfg.SecondaryPath); err != nil {
			return err
		}
		if err := config.ValidateOptionalSecondaryLogPath(cfg.SecondaryLogPath); err != nil {
			return err
		}
	}
	if cfg.CloudEnabled && cfg.CloudRemote == "" {
		logging.Warning("Cloud backup enabled but CLOUD_REMOTE is empty, disabling cloud storage for this run")
		cfg.CloudEnabled = false
		cfg.CloudStartupFailed = true
		cfg.CloudRemote = ""
		cfg.CloudLogPath = ""
	}
	if cfg.TelegramEnabled && cfg.TelegramBotType == "personal" {
		if cfg.TelegramBotToken == "" || cfg.TelegramChatID == "" {
			return fmt.Errorf("telegram personal mode enabled but TELEGRAM_BOT_TOKEN or TELEGRAM_CHAT_ID missing")
		}
	}
	if cfg.MetricsEnabled && cfg.MetricsPath == "" {
		return fmt.Errorf("metrics enabled but METRICS_PATH is empty")
	}
	return nil
}

// detectFilesystemInfo runs the backend's filesystem detection and returns its error
// as is: the caller decides what a failure means for that destination (fatal for the
// Primary, "not initialized" for an unreachable cloud or a secondary directory that
// cannot be created). The ownership consequence is printed by logStorageFilesystem.
func detectFilesystemInfo(ctx context.Context, backend storage.Storage, path string, logger *logging.Logger) (*storage.FilesystemInfo, error) {
	if backend == nil || !backend.IsEnabled() {
		return nil, nil
	}

	fsInfo, err := backend.DetectFilesystem(ctx)
	if err != nil {
		logger.Debug("%s filesystem detection failed: %v", backend.Name(), err)
		return nil, err
	}

	if !fsInfo.SupportsOwnership {
		logger.Debug("%s [%s] does not support ownership changes; chown/chmod will be skipped", path, fsInfo.Type)
	}

	return fsInfo, nil
}

func formatStorageLabel(path string, info *storage.FilesystemInfo) string {
	fsType := "unknown"
	if info != nil && info.Type != "" {
		fsType = string(info.Type)
	}
	return fmt.Sprintf("%s [%s]", path, fsType)
}

func formatDetailedFilesystemLabel(path string, info *storage.FilesystemInfo) string {
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" {
		return "disabled"
	}
	return fmt.Sprintf("%s -> Filesystem: %s", cleanPath, formatFilesystemDetail(info))
}

// formatFilesystemDetail is the value of the "  Filesystem:" fact line under a storage
// path: the type, whether it takes ownership, [network] when it is one, and the mount.
func formatFilesystemDetail(info *storage.FilesystemInfo) string {
	if info == nil {
		return "unknown (detection unavailable)"
	}

	ownership := "no ownership"
	if info.SupportsOwnership {
		ownership = "supports ownership"
	}

	network := ""
	if info.IsNetworkFS {
		network = " [network]"
	}

	mount := info.MountPoint
	mount = cmp.Or(mount, "unknown")

	link := ""
	if info.LinkTarget != "" {
		link = " [link to: " + info.LinkTarget + "]"
	}

	return fmt.Sprintf("%s (%s)%s [mount: %s]%s", info.Type, ownership, network, mount, link)
}

// logStoragePath opens a storage-init block: the path line, then the configuration
// under it. "The path is read first, then checked": what the run finds there follows.
// A GFS policy has no configuration line: its tiers are the facts the block closes on
// (formatStorageInitSummary), and the configured limits stay in DEBUG.
func logStoragePath(label, path string, cfg *config.Config, location storage.BackupLocation) {
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" {
		logging.Info("Path %s: disabled", label)
		return
	}
	logging.Info("Path %s: %s", label, cleanPath)
	if rc := storage.NewRetentionConfigFromConfig(cfg, location); rc.Policy == "gfs" {
		rc = storage.EffectiveGFSRetentionConfig(rc)
		logging.Debug("storage init: %s retention policy=gfs daily=%d weekly=%d monthly=%d yearly=%d",
			strings.ToLower(label), rc.Daily, rc.Weekly, rc.Monthly, rc.Yearly)
	}
	if line := formatRetentionPolicyLine(cfg, location); line != "" {
		logging.Info("%s", line)
	}
}

// formatRetentionPolicyLine is the configuration fact of a storage-init block, in the
// words step [6] uses for the same policy. It is empty for GFS, which prints none.
func formatRetentionPolicyLine(cfg *config.Config, location storage.BackupLocation) string {
	rc := storage.NewRetentionConfigFromConfig(cfg, location)
	if rc.Policy == "gfs" {
		return ""
	}
	return fmt.Sprintf("  Retention policy: simple (keep %d newest)", rc.MaxBackups)
}

// logStorageFilesystem prints what the detection found, and returns the problem the
// outcome has to name ("filesystem unknown") or "". detectErr is why the detection
// fell back to an unknown filesystem.
func logStorageFilesystem(info *storage.FilesystemInfo, detectErr error) string {
	if info == nil || detectErr != nil {
		cause := "unavailable"
		if detectErr != nil {
			cause = safefs.SystemErrorText(detectErr)
		}
		logging.Debug("storage init: filesystem detection failed: %v", detectErr)
		logging.Info("  Filesystem: unknown, detection failed: %s", cause)
		logging.Info("  Permissions: skipped, filesystem unknown")
		return "filesystem unknown"
	}
	logging.Info("  Filesystem: %s", formatFilesystemDetail(info))
	if !info.SupportsOwnership && info.Device != "cloud" {
		logging.Info("  Permissions: skipped, no ownership")
	}
	return ""
}

// logStorageNotInitialized closes the block of a destination the run cannot use: the
// cause when the caller has one to print, the "✗" outcome and the SKIP. causeLine is
// printed as is ("  Directory not created: ...", "  Invalid CLOUD_REMOTE: ...").
func logStorageNotInitialized(label, name, causeLine string) {
	if causeLine != "" {
		logging.Info("%s", causeLine)
	}
	logging.Warning("%s %s: not initialized", theme.SymbolError, name)
	logging.Skip("Path %s: disabled", label)
}

func fetchStorageStats(ctx context.Context, backend storage.Storage, logger *logging.Logger, label string) *storage.StorageStats {
	if ctx.Err() != nil || backend == nil || !backend.IsEnabled() {
		return nil
	}
	stats, err := backend.GetStats(ctx)
	if err != nil {
		logger.Debug("%s: unable to gather stats: %v", label, err)
		return nil
	}
	return stats
}

// formatStorageInitSummary builds the lines that close a storage-init block, below the
// path, the configuration and the filesystem lines, and returns whether its OUTCOME -
// the last line - is a WARNING. The level used to travel inside the string as a
// leading "⚠" that logStorageInitSummary read back with strings.HasPrefix, which made a
// glyph that reads as decoration load-bearing: deleting it downgraded the line to INFO
// in silence, dropping it from warningCount and from the exit-code promotion in
// applyIssueExitCode. It is a value now, and the string carries no severity of its
// own. The glyph STAYS on the line - it is part of how this screen reads - but nothing
// downstream depends on it.
//
// With stats the block closes on the count and the outcome:
//
//	  Backups: 3
//	✓ Secondary storage: initialized
//
// GFS lists the tiers under the count. Without stats the count is unknown and the
// outcome is "⚠ <Name>: initialized, statistics unavailable"; problems the caller
// found earlier in the block ("filesystem unknown") join the same outcome.
func formatStorageInitSummary(name string, cfg *config.Config, location storage.BackupLocation, stats *storage.StorageStats, backups []*types.BackupMetadata, problems ...string) (string, bool) {
	retentionConfig := storage.NewRetentionConfigFromConfig(cfg, location)
	if retentionConfig.Policy == "gfs" {
		retentionConfig = storage.EffectiveGFSRetentionConfig(retentionConfig)
	}

	var result string
	if stats == nil {
		result = "  Backups: unknown, statistics unavailable"
		problems = append(problems, "statistics unavailable")
	} else {
		result = fmt.Sprintf("  Backups: %d", stats.TotalBackups)
		if retentionConfig.Policy == "gfs" {
			result += formatGFSTierLines(retentionConfig, stats.TotalBackups, backups)
		}
	}

	if len(problems) > 0 {
		result += fmt.Sprintf("\n%s %s: initialized, %s", theme.SymbolWarning, name, strings.Join(problems, ", "))
		return result, true
	}
	result += fmt.Sprintf("\n%s %s: initialized", theme.SymbolSuccess, name)
	return result, false
}

// formatGFSTierLines are the GFS lines under "  Backups: <N>" of a storage-init block:
// one per tier and the estimate (which logStorageInitSummary keeps at DEBUG), or the
// single empty-tiers line when there is no backup. rc is the effective GFS policy.
func formatGFSTierLines(rc storage.RetentionConfig, total int, backups []*types.BackupMetadata) string {
	if total <= 0 || len(backups) == 0 {
		return fmt.Sprintf("\n  Daily: 0/%d, Weekly: 0/%d, Monthly: 0/%d, Yearly: 0/%d",
			rc.Daily, rc.Weekly, rc.Monthly, rc.Yearly)
	}
	classification := storage.ClassifyBackupsGFS(backups, rc)
	gfsStats := storage.GetRetentionStats(classification)
	kept := total - gfsStats[storage.CategoryDelete]
	result := fmt.Sprintf("\n  Daily: %d/%d", gfsStats[storage.CategoryDaily], rc.Daily)
	result += fmt.Sprintf("\n  Weekly: %d/%d", gfsStats[storage.CategoryWeekly], rc.Weekly)
	result += fmt.Sprintf("\n  Monthly: %d/%d", gfsStats[storage.CategoryMonthly], rc.Monthly)
	result += fmt.Sprintf("\n  Yearly: %d/%d", gfsStats[storage.CategoryYearly], rc.Yearly)
	result += fmt.Sprintf("\n  Kept (est.): %d, To delete (est.): %d", kept, gfsStats[storage.CategoryDelete])
	return result
}

// formatNotCheckedInitSummary closes the block of a cloud remote a dry run could not
// check (listing not permitted, write test skipped): the facts formatStorageInitSummary
// prints ("  Backups: ..."), then the outcome "⚠ <Name>: initialized, not checked" in
// place of its own. The outcome is always a WARNING.
func formatNotCheckedInitSummary(name string, cfg *config.Config, location storage.BackupLocation, stats *storage.StorageStats, backups []*types.BackupMetadata) (string, bool) {
	summary, _ := formatStorageInitSummary(name, cfg, location, stats, backups)
	facts := ""
	if i := strings.LastIndex(summary, "\n"); i >= 0 {
		facts = summary[:i+1]
	}
	return facts + fmt.Sprintf("%s %s: initialized, not checked", theme.SymbolWarning, name), true
}

// logStorageInitSummary prints a storage-init summary. warn selects the level of the
// OUTCOME - the last non-empty line - and nothing else: the fact lines above it are
// always Info, except the GFS estimate, which stays at Debug so it never reaches the
// run footer. See formatStorageInitSummary for why the level is a parameter and not a
// glyph read back out of the text.
func logStorageInitSummary(summary string, warn bool) {
	if summary == "" {
		return
	}
	lines := make([]string, 0, 8)
	for line := range strings.SplitSeq(summary, "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	for i, line := range lines {
		switch {
		case strings.Contains(line, "Kept (est.):"):
			logging.Debug("%s", line)
		case i == len(lines)-1 && warn:
			logging.Warning("%s", line)
		default:
			logging.Info("%s", line)
		}
	}
}

// cleanupGlobalProxmoxBackupEntrypoints performs a best-effort cleanup of any existing
// proxsave/proxmox-backup entrypoints on the system PATH, as well as the common global
// locations /usr/local/bin and /usr/bin, mirroring what an operator would manually
// inspect with:
//
//	type -a proxmox-backup
//	which proxmox-backup
//	ls -l /usr/local/bin/proxmox-backup /usr/bin/proxmox-backup
//
// It removes only SYMLINKS that do not resolve to the current Go binary, so the
// installer can recreate clean ones. A real (non-symlink) file is intentionally left
// in place (and logged): it may be a distro/package-managed binary — e.g. a packaged
// /usr/bin/proxsave — that the recreation step (which only writes
// /usr/local/bin/proxsave) never restores, so deleting it would permanently break the
// command.
// globalEntrypointDirs are the well-known directories always scanned for
// proxsave/proxmox-backup entrypoints (in addition to PATH). Declared as a var
// so tests can point it at temporary directories instead of the real system
// paths.
var globalEntrypointDirs = []string{"/usr/local/bin", "/usr/bin"}

func cleanupGlobalProxmoxBackupEntrypoints(execPath string, bootstrap *logging.BootstrapLogger) {
	execPath = strings.TrimSpace(execPath)
	if execPath == "" {
		// Without a known current binary we cannot tell our own entrypoint apart
		// from the ones to remove, and ensureGoSymlink cannot recreate a
		// replacement either. Removing here would leave the host with no working
		// proxsave/proxmox-backup command, so do nothing.
		logBootstrapWarning(bootstrap, "current executable path is unknown; skipping proxsave/proxmox-backup entrypoint cleanup to avoid removing a working entrypoint that cannot be recreated")
		return
	}

	pathEnv := os.Getenv("PATH")
	if strings.TrimSpace(pathEnv) == "" {
		// Empty PATH: skip PATH-based scanning but still clean the well-known
		// global directories below (filepath.SplitList("") yields no PATH entries).
		bootstrap.Info("PATH is empty; scanning only the well-known global directories")
	} else {
		bootstrap.Info("Scanning for existing proxsave/proxmox-backup commands on PATH before installation")
	}

	candidates := make([]string, 0, 16)
	names := []string{"proxsave", "proxmox-backup"}
	for _, dir := range filepath.SplitList(pathEnv) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		// A relative entry names a directory under wherever the installer was
		// started, not a global entrypoint location: cleaning it would remove a
		// symlink from the working directory. Go's own command lookup refuses
		// relative PATH entries for the same reason.
		if !filepath.IsAbs(dir) {
			logBootstrapDebug(bootstrap, "Skipping relative PATH entry %q: only absolute directories are scanned for proxsave/proxmox-backup entrypoints", dir)
			continue
		}
		for _, name := range names {
			candidates = append(candidates, filepath.Join(dir, name))
		}
	}

	// Ensure the common global directories are always considered, even if not in PATH.
	for _, dir := range globalEntrypointDirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		for _, name := range names {
			candidates = append(candidates, filepath.Join(dir, name))
		}
	}

	seen := map[string]struct{}{}
	removed := 0
	kept := 0

	for _, cand := range candidates {
		cand = filepath.Clean(strings.TrimSpace(cand))
		if cand == "" {
			continue
		}
		if _, ok := seen[cand]; ok {
			continue
		}
		seen[cand] = struct{}{}

		switch cleanupEntrypointCandidate(cand, execPath, bootstrap) {
		case entrypointKept:
			kept++
		case entrypointRemoved:
			removed++
		}
	}

	if removed == 0 && kept == 0 {
		bootstrap.Info("No existing proxsave/proxmox-backup entrypoints found on PATH or in /usr/local/bin,/usr/bin")
	} else {
		bootstrap.Info("Global proxsave/proxmox-backup entrypoint scan: removed=%d kept=%d", removed, kept)
	}
}

// entrypointOutcome is what cleanupEntrypointCandidate did with one candidate.
type entrypointOutcome int

const (
	// entrypointAbsent: nothing there, or its directory could not be opened.
	entrypointAbsent entrypointOutcome = iota
	entrypointKept
	entrypointRemoved
	// entrypointFailed: a stale symlink that could not be removed (warned).
	entrypointFailed
)

// cleanupEntrypointCandidate inspects one candidate entrypoint path and keeps or
// removes it. Every filesystem call goes through the candidate's directory opened
// as an os.Root, with the bare entry name: the directory comes from PATH, and the
// Lstat, Readlink and Remove all act on that one directory entry.
func cleanupEntrypointCandidate(cand, execPath string, bootstrap *logging.BootstrapLogger) entrypointOutcome {
	// os.OpenRoot opens its argument without O_DIRECTORY, so a PATH entry that is a FIFO
	// would block until a writer comes. The trailing "/." makes the kernel resolve the
	// entry as a directory first: anything else fails at once with ENOTDIR, as the plain
	// Lstat of "<entry>/<name>" did.
	root, err := os.OpenRoot(filepath.Dir(cand) + string(os.PathSeparator) + ".")
	if err != nil {
		return entrypointAbsent
	}
	defer func() { _ = root.Close() }()
	name := filepath.Base(cand)

	info, err := root.Lstat(name)
	if err != nil {
		return entrypointAbsent
	}

	// If this entry *is* the current Go executable, keep it.
	if execPath != "" {
		if cand == execPath {
			bootstrap.Info("Keeping proxsave/proxmox-backup entrypoint (current Go binary): %s", cand)
			return entrypointKept
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if target, err := root.Readlink(name); err == nil {
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(cand), target)
				}
				if resolved, err := filepath.EvalSymlinks(target); err == nil && resolved == execPath {
					bootstrap.Info("Keeping proxsave/proxmox-backup symlink pointing to Go binary: %s -> %s", cand, resolved)
					return entrypointKept
				}
			}
		}
	}

	// cand is an existing entrypoint that does not resolve to the current Go
	// binary. Only remove it if it is a SYMLINK (the form proxsave creates).
	// A real file may be a distro/package-managed binary (e.g. a packaged
	// /usr/bin/proxsave) that recreation never restores, so removing it would
	// permanently break the command — leave it in place and log it.
	if info.Mode()&os.ModeSymlink == 0 {
		logBootstrapInfo(bootstrap, "Leaving %s in place: not a symlink created by proxsave (a real/package-managed file is never removed)", cand)
		return entrypointKept
	}
	if err := root.Remove(name); err != nil {
		logBootstrapWarning(bootstrap, "Failed to remove existing proxsave/proxmox-backup symlink %s: %v", cand, entrypointRemoveError(cand, err))
		return entrypointFailed
	}
	bootstrap.Info("Removed existing proxsave/proxmox-backup symlink: %s", cand)
	return entrypointRemoved
}

// entrypointRemoveError reports a failed root.Remove the way os.Remove does: the
// os.Root error names only the bare entry, while the warning must name the full
// path of the entry that could not be removed.
func entrypointRemoveError(cand string, err error) error {
	if pathErr, ok := errors.AsType[*os.PathError](err); ok {
		return &os.PathError{Op: "remove", Path: cand, Err: pathErr.Err}
	}
	return err
}

func ensureGoSymlink(execPath string, bootstrap *logging.BootstrapLogger) {
	execPath = strings.TrimSpace(execPath)
	if execPath == "" {
		logBootstrapWarning(bootstrap, "Unable to update the proxsave entrypoint: executable path is unknown")
		return
	}

	installEntrypointSymlink(execPath, goEntrypointPath, bootstrap)
	// The legacy "proxmox-backup" command name is no longer a supported entrypoint:
	// drop its symlink instead of recreating it. proxsave is the only entrypoint.
	removeLegacyEntrypoint(filepath.Join(filepath.Dir(goEntrypointPath), "proxmox-backup"), bootstrap)
}

// goEntrypointPath is the proxsave command symlink ensureGoSymlink maintains, the
// daemonExecPath the unit and the crontab line invoke; the legacy proxmox-backup symlink
// sits beside it. A var (not const) so tests can point it at a temp dir: run as root, a
// test that reached it rewrote the host's own /usr/local/bin/proxsave.
var goEntrypointPath = daemonExecPath

// removeLegacyEntrypoint deletes the legacy "proxmox-backup" command symlink at
// dest. It only removes a symlink (the form proxsave always created); a real file
// is intentionally left in place so an unrelated file (e.g. an operator's own
// script) is never deleted. Proxmox Backup Server ships its tools as
// proxmox-backup-client/-proxy/-manager under /usr/sbin and /usr/bin, never a bare
// "proxmox-backup" symlink in /usr/local/bin, so PBS is unaffected.
// installEntrypointSymlink points dest at execPath as a symlink, replacing any
// existing file/symlink ATOMICALLY: it creates the new symlink at a temp path in
// the same directory and renames it over dest. A bare remove-then-symlink would
// leave the host with NO entrypoint if the symlink step failed after the remove
// succeeded; the atomic rename never leaves dest missing.
func installEntrypointSymlink(execPath, dest string, bootstrap *logging.BootstrapLogger) {
	if info, err := os.Lstat(dest); err == nil {
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			if resolved, err := filepath.EvalSymlinks(dest); err == nil && resolved == execPath {
				logBootstrapInfo(bootstrap, "Keeping existing symlink %s -> %s", dest, resolved)
				return
			}
		case info.Mode().IsRegular():
			// A real (non-symlink) file occupies the entrypoint path: it may be an
			// operator wrapper or a packaged binary, which the cleanup scan also
			// refuses to delete. Back it up before replacing it with the proxsave
			// symlink so it is never lost silently (INSTALL-SYMLINK-001). If the
			// backup fails, refuse to replace it rather than clobber it.
			backup, err := backupRealFile(dest)
			if err != nil {
				logBootstrapWarning(bootstrap, "Not replacing real file %s: failed to back it up: %v", dest, err)
				return
			}
			logBootstrapWarning(bootstrap, "Backed up existing real file %s to %s before installing the proxsave symlink", dest, backup)
		}
	} else if !os.IsNotExist(err) {
		logBootstrapWarning(bootstrap, "Unable to inspect %s: %v", dest, err)
		return
	}

	tmp := dest + ".proxsave-new"
	_ = os.Remove(tmp) // clear any leftover from a previous interrupted run
	if err := os.Symlink(execPath, tmp); err != nil {
		logBootstrapWarning(bootstrap, "Failed to create symlink %s -> %s: %v", dest, execPath, err)
		return
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		logBootstrapWarning(bootstrap, "Failed to install symlink %s -> %s: %v", dest, execPath, err)
		return
	}
	logBootstrapInfo(bootstrap, "Created symlink: %s -> %s", dest, execPath)
}

// backupRealFile copies the regular file at path to "<path>.bak", preserving its
// permission bits, and returns the backup path. It is used before proxsave
// replaces a real operator/package file at an entrypoint path with its symlink, so
// the original is never lost (INSTALL-SYMLINK-001).
func backupRealFile(path string) (string, error) {
	backup := path + ".bak"
	// Resolve the source and its ".bak" sibling through os.Root on their shared
	// directory so the variable path provably cannot escape it (gosec G304
	// containment); the entrypoint path is admin-controlled, but the structural
	// fix is preferred over a #nosec.
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()

	src, err := root.Open(filepath.Base(path))
	if err != nil {
		return "", err
	}
	defer func() { _ = src.Close() }()

	info, err := src.Stat()
	if err != nil {
		return "", err
	}

	dst, err := root.OpenFile(filepath.Base(backup), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return "", err
	}
	return backup, dst.Close()
}

func removeLegacyEntrypoint(dest string, bootstrap *logging.BootstrapLogger) {
	info, err := os.Lstat(dest)
	if err != nil {
		if !os.IsNotExist(err) {
			logBootstrapWarning(bootstrap, "Unable to inspect legacy entrypoint %s: %v", dest, err)
		}
		return
	}
	if info.Mode()&os.ModeSymlink == 0 {
		logBootstrapInfo(bootstrap, "Leaving %s in place: not a symlink created by proxsave", dest)
		return
	}
	if err := os.Remove(dest); err != nil {
		logBootstrapWarning(bootstrap, "Failed to remove legacy entrypoint %s: %v", dest, err)
		return
	}
	logBootstrapInfo(bootstrap, "Removed legacy 'proxmox-backup' entrypoint: %s", dest)
}

// migrateLegacyCronEntries rewrites the root crontab with a single proxsave entry at cronSchedule
// and returns that entry with ok=true once crontab accepted the table; "" and false when it gave
// up (each early return logs its WARNING) or the write failed.
func migrateLegacyCronEntries(ctx context.Context, baseDir, execPath string, bootstrap *logging.BootstrapLogger, cronSchedule, configPath string) (written string, ok bool) {
	execPath = strings.TrimSpace(execPath)
	if execPath == "" {
		logBootstrapWarning(bootstrap, "Unable to update cron entry: executable path is unknown")
		return "", false
	}

	newCommandToken := goEntrypointPath
	if _, err := os.Stat(newCommandToken); err != nil {
		// proxsave symlink missing: fall back to the known Go binary (execPath),
		// not the legacy proxmox-backup symlink beside it — that path may resolve to an unrelated
		// PBS binary and we must never schedule that as root in cron.
		fallback := strings.TrimSpace(execPath)
		if fallback == "" {
			logBootstrapWarning(bootstrap, "Unable to locate Go binary for cron migration")
			return "", false
		}
		logBootstrapInfo(bootstrap, "proxsave symlink not found; falling back to %s for cron entries", fallback)
		newCommandToken = fallback
	}

	readCron := func() (string, error) {
		cmd, err := safeexec.CommandContext(ctx, "crontab", "-l")
		if err != nil {
			return "", err
		}
		safeexec.ApplyWaitDelay(cmd)
		output, err := cmd.CombinedOutput()
		if err != nil {
			lower := strings.ToLower(string(output))
			if strings.Contains(lower, "no crontab for") {
				return "", nil
			}
			return "", fmt.Errorf("crontab -l failed: %w: %s", err, strings.TrimSpace(string(output)))
		}
		return string(output), nil
	}

	writeCron := func(content string) error {
		cmd, err := safeexec.CommandContext(ctx, "crontab", "-")
		if err != nil {
			return err
		}
		// DELIBERATELY NOT safeexec.ApplyWaitDelay, unlike readCron above. See the note on
		// crontabWriteLines in daemon_setup.go for the measurements. This writer establishes
		// the cron fallback that replaces the daemon on install and on --daemon-remove. Both
		// callers read the written line back and keep the daemon when it is not there, so a
		// bound that killed a working descendant here would no longer strand the host
		// unscheduled, but it would abandon a revert or an install whose write may well have
		// landed.
		cmd.Stdin = strings.NewReader(content)
		output, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("crontab update failed: %w: %s", err, strings.TrimSpace(string(output)))
		}
		return nil
	}

	current, err := readCron()
	if err != nil {
		logBootstrapWarning(bootstrap, "Unable to inspect existing cron entries: %v", err)
		return "", false
	}

	normalized := strings.ReplaceAll(current, "\r\n", "\n")
	lines := []string{}
	if strings.TrimSpace(normalized) != "" {
		lines = strings.Split(strings.TrimRight(normalized, "\n"), "\n")
	}

	// proxsave is the canonical entrypoint; the legacy "proxmox-backup" name is
	// intentionally NOT treated as a current target, so a cron still pointing at it
	// is migrated to proxsave below while keeping the operator's schedule.
	correctPaths := []string{strings.TrimSpace(newCommandToken)}
	if execPath != "" && execPath != newCommandToken {
		correctPaths = append(correctPaths, execPath)
	}

	schedule := strings.TrimSpace(cronSchedule)
	schedule = cmp.Or(schedule, "0 2 * * *")

	// (Re)install resets proxsave's schedule to the chosen one: every
	// proxsave-managed entry is dropped and a single fresh entry is written at the
	// chosen schedule, while unrelated operator cron lines are preserved. Upgrades
	// no longer call this, so it only runs on install (CRON-INSTALL-002 /
	// CRON-MIXED-001).
	updatedLines := buildReinstallCronLines(lines, baseDir, correctPaths, schedule, newCommandToken+cronConfigArgs(baseDir, configPath), bootstrap)

	newCron := strings.Join(updatedLines, "\n") + "\n"
	if err := writeCron(newCron); err != nil {
		logBootstrapWarning(bootstrap, "Failed to update cron entries: %v", err)
		return "", false
	}

	logBootstrapDebug(bootstrap, "Reinstalled proxsave cron entry at schedule %s: %s", schedule, newCommandToken)
	return updatedLines[len(updatedLines)-1], true
}

// dropLegacyBashCronLines removes crontab lines whose command is the old Bash
// backup script (<root>/script/proxmox-backup.sh) under a known proxsave install
// root. It is deliberately narrow: it matches the cron command token by exact
// path (not a substring) and only the ".sh" script — so Proxmox Backup Server
// components (proxmox-backup, proxmox-backup-proxy, proxmox-backup-client, none of
// which end in .sh), comments, and lines that merely pass the path as an argument
// are never removed.
func dropLegacyBashCronLines(lines []string, baseDir string, bootstrap *logging.BootstrapLogger) []string {
	roots := []string{strings.TrimSpace(baseDir), "/opt/proxmox-backup", "/opt/proxsave"}
	legacyScripts := make(map[string]struct{}, len(roots))
	for _, root := range roots {
		if root == "" {
			continue
		}
		legacyScripts[filepath.Join(root, "script", "proxmox-backup.sh")] = struct{}{}
	}

	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		token := strings.Trim(cronCommandToken(line), "\"'")
		if _, isLegacy := legacyScripts[token]; isLegacy {
			logBootstrapInfo(bootstrap, "Removing legacy Bash backup cron entry: %s", token)
			continue
		}
		kept = append(kept, line)
	}
	return kept
}

// filterCronLines returns the crontab with every proxsave/proxmox-backup entry
// that points to an outdated binary removed. Blank lines, comments, unrelated
// operator jobs and any entry already targeting a canonical path are preserved.
// The previous schedule is not remembered: a (re)install rewrites the proxsave
// schedule from config (SCHEDULER_TIME) afterwards.
func filterCronLines(lines []string, correctPaths []string) []string {
	updatedLines := make([]string, 0, len(lines))

	containsCorrectPath := func(line string) bool {
		// Match the cron command token exactly, not as a substring: otherwise a
		// line like "... /bin/echo /usr/local/bin/proxsave" (proxsave as an
		// argument) or "/usr/local/bin/proxsavex" (prefix-sharing) would be mistaken
		// for the current proxsave entry.
		cmd := strings.Trim(cronCommandToken(line), "\"'")
		if cmd == "" {
			return false
		}
		for _, p := range correctPaths {
			if p != "" && cmd == p {
				return true
			}
		}
		return false
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			updatedLines = append(updatedLines, line)
			continue
		}
		if containsCorrectPath(line) {
			updatedLines = append(updatedLines, line)
			continue
		}
		if containsBinaryReference(line) {
			// Drop proxsave/proxmox-backup entries that point to an outdated binary.
			continue
		}
		updatedLines = append(updatedLines, line)
	}

	return updatedLines
}

// dropCanonicalCronLines removes every cron line whose command token already
// targets one of the canonical proxsave paths, so a (re)install can rewrite the
// schedule from scratch instead of preserving the previous one.
func dropCanonicalCronLines(lines, correctPaths []string) []string {
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		token := strings.Trim(cronCommandToken(line), "\"'")
		// Drop any proxsave/proxmox-backup cron line by command-token basename, not
		// only the exact canonical path, so a non-canonical or hand-edited entry is
		// removed too and the "removed" log is truthful (F10-04). The correctPaths
		// exact match is kept as a belt-and-suspenders for an unusual token.
		drop := commandTokenMatchesTarget(token)
		if !drop && token != "" {
			for _, p := range correctPaths {
				if p != "" && token == p {
					drop = true
					break
				}
			}
		}
		if drop {
			continue
		}
		kept = append(kept, line)
	}
	return kept
}

// repointLegacyCronLines repoints any cron line whose command token is exactly the
// legacy /usr/local/bin/proxmox-backup symlink to the canonical /usr/local/bin/proxsave
// entrypoint, preserving the schedule and args. Every other line is byte-preserved. Used
// on upgrade BEFORE the legacy symlink is removed so no cron line is left orphaned (F10-03).
func repointLegacyCronLines(lines []string) ([]string, bool) {
	legacy := filepath.Join(filepath.Dir(goEntrypointPath), "proxmox-backup")
	canonical := goEntrypointPath
	out := make([]string, len(lines))
	changed := false
	for i, line := range lines {
		tok := cronCommandToken(line)
		if strings.Trim(tok, "\"'") == legacy {
			// Replace the legacy path inside the command field itself, not its first
			// occurrence on the line. A leading assignment is stepped over by
			// cronCommandToken, so "TAG=/usr/local/bin/proxmox-backup.old
			// /usr/local/bin/proxmox-backup --backup" reaches this branch with the legacy
			// path appearing first inside TAG: replacing the first occurrence rewrote TAG
			// and left the command on the symlink removed right after. The command field
			// is located by cronFieldOffset: a schedule field is never a path, and an
			// assignment contains '=' while the token does not, so no preceding field can
			// equal it. Schedule, assignments, whitespace and arguments are byte-preserved.
			//
			// The assignment form is NOT repointed. The guard above is exact equality, so
			// "BIN=/usr/local/bin/proxmox-backup $BIN --backup" fails it and the line is
			// left alone: cronCommandWord answers with the whole assignment WORD for that
			// shape, never with the path inside it. That line keeps pointing at the legacy
			// symlink, which the upgrade removes right after this repoint, so it is left
			// orphaned.
			if at := cronFieldOffset(line, tok); at >= 0 {
				out[i] = line[:at] + strings.Replace(tok, legacy, canonical, 1) + line[at+len(tok):]
				changed = true
				continue
			}
		}
		out[i] = line
	}
	return out, changed
}

// cronFieldOffset returns the byte offset in line of the first whitespace-separated
// field equal to word, splitting exactly as strings.Fields does (unicode.IsSpace), or -1
// when no field equals it. It lets a caller edit one field in place while every other
// byte of the line, whitespace included, stays as it was.
func cronFieldOffset(line, word string) int {
	if word == "" {
		return -1
	}
	start := -1
	for i, r := range line {
		if unicode.IsSpace(r) {
			if start >= 0 && line[start:i] == word {
				return start
			}
			start = -1
			continue
		}
		if start < 0 {
			start = i
		}
	}
	if start >= 0 && line[start:] == word {
		return start
	}
	return -1
}

// repointLegacyCronEntries reads the crontab, repoints legacy proxmox-backup entries, and
// writes back only if something changed. Best-effort: a crontab read/write failure logs and
// continues (a cosmetic repoint must never fail the upgrade).
func repointLegacyCronEntries(ctx context.Context, bootstrap *logging.BootstrapLogger) {
	lines, err := crontabReadLines(ctx)
	if err != nil {
		logBootstrapDebug(bootstrap, "upgrade: read crontab for repoint failed: %v", err)
		return
	}
	repointed, changed := repointLegacyCronLines(lines)
	if !changed {
		return
	}
	if err := crontabWriteLines(ctx, repointed); err != nil {
		logBootstrapWarning(bootstrap, "upgrade: failed to repoint legacy cron entrypoint: %v", err)
		return
	}
	logBootstrapInfo(bootstrap, "upgrade: repointed legacy proxmox-backup cron entry to the proxsave entrypoint")
}

// buildReinstallCronLines computes the crontab for a (re)install: it drops the
// legacy Bash cron entry, every outdated proxsave/proxmox-backup binary entry and
// any entry already targeting the canonical path, then appends a single fresh
// entry at the chosen schedule. Unrelated operator lines, comments and blanks are
// preserved. This deliberately resets proxsave's schedule to the chosen one
// (CRON-INSTALL-002) and removes stale/duplicate entries (CRON-MIXED-001).
func buildReinstallCronLines(lines []string, baseDir string, correctPaths []string, schedule, command string, bootstrap *logging.BootstrapLogger) []string {
	lines = dropLegacyBashCronLines(lines, baseDir, bootstrap)
	updated := filterCronLines(lines, correctPaths)
	updated = dropCanonicalCronLines(updated, correctPaths)
	// --backup pins the non-interactive behavior: even if a scheduler ever
	// allocates a pty, the run can never land on the interactive dashboard.
	token, configArgs, _ := strings.Cut(command, " ")
	if configArgs != "" {
		configArgs = " " + configArgs
	}
	return append(updated, fmt.Sprintf("%s %s --backup%s", schedule, token, configArgs))
}

// cronConfigArgs returns the arguments that pin the cron run to configPath when it is
// not the default BASE_DIR/configs/backup.env: no environment variable names the
// config, so without them the cron run read the default file, not the one the
// daemon or the install used. Empty for the default, so that line is unchanged.
func cronConfigArgs(baseDir, configPath string) string {
	configPath = strings.TrimSpace(configPath)
	if configPath == "" || filepath.Clean(configPath) == filepath.Join(baseDir, "configs", "backup.env") {
		return ""
	}
	// cron turns an unescaped '%' into a newline and feeds the rest to stdin, quotes or
	// not (crontab(5)): the shell then got "--config '/a" and stopped on an unterminated
	// quote, so no backup ran. cron drops the backslash of "\%" and the shell sees '%'
	// (measured with cron 3.0pl1-197).
	return " --config " + strings.ReplaceAll(cronShellQuote(filepath.Clean(configPath)), "%", `\%`)
}

// cronShellQuote quotes a path for the shell cron runs the line with, when it needs it.
func cronShellQuote(path string) string {
	if !strings.ContainsAny(path, " \t'\"\\$`;&|<>()*?[]#~%") {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

func logBootstrapWarning(bootstrap *logging.BootstrapLogger, format string, args ...any) {
	if bootstrap != nil {
		bootstrap.Warning(format, args...)
		return
	}
	logging.Warning(format, args...)
}

func logBootstrapInfo(bootstrap *logging.BootstrapLogger, format string, args ...any) {
	if bootstrap != nil {
		bootstrap.Info(format, args...)
		return
	}
	logging.Info(format, args...)
}

func logBootstrapDebug(bootstrap *logging.BootstrapLogger, format string, args ...any) {
	if bootstrap != nil {
		bootstrap.Debug(format, args...)
		return
	}
	logging.Debug(format, args...)
}

// containsBinaryReference reports whether the cron line's COMMAND is a
// proxsave/proxmox-backup binary (matched by the command-token basename). It
// deliberately does not scan the rest of the line: a binary path that merely
// appears as an argument (e.g. "cp /usr/local/bin/proxsave /backup/") belongs to a
// different command and must not be treated as a proxsave entry to remove.
func containsBinaryReference(line string) bool {
	return commandTokenMatchesTarget(cronCommandToken(line))
}

func cronCommandToken(line string) string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return ""
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return ""
	}

	first := fields[0]
	if looksLikeEnvAssignment(first) {
		return ""
	}

	if strings.HasPrefix(first, "@") {
		return cronCommandWordAt(fields, 1)
	}
	return cronCommandWordAt(fields, 5)
}

// cronCommandWordAt is the command word of a crontab line whose command starts at
// field n: 5 in the user format (1 after an @nickname), 6 in the system format (2), one
// later for its USER field. Both extractors go through it: the system one took the field
// as it was, so "root TZ=UTC /usr/local/bin/proxsave" in /etc/cron.d was invisible to the
// duplicate-schedule checks while the same job in the root crontab was seen.
func cronCommandWordAt(fields []string, n int) string {
	if len(fields) <= n {
		return ""
	}
	return cronCommandWord(fields[n:])
}

// cronCommandWord picks the token to judge out of the words that follow the schedule.
// cron accepts VAR=value in front of a job's command (TZ=, PATH=, LANG=): the shell runs
// it as an assignment for that job only. It does not move the job's hour - cron(8) fires
// every job in its own single timezone, from /etc/timezone - but it hides the command
// behind it. Without this the whole line was invisible - to the detector, to the
// removal, and to the schedule adoption alike.
//
// It is deliberately ADDITIVE, because four of this function's callers WRITE the root
// crontab and a token invented here is a line ProxSave deletes. Every line that answers
// something today keeps answering exactly that; the only new answers are for lines whose
// real COMMAND is the one we were looking for:
//
//   - the first word is not an assignment: unchanged, it is the command;
//   - the first word is an assignment whose value names the binary
//     ("BIN=/usr/local/bin/proxsave $BIN --backup"): kept as the answer. That line really
//     does run ProxSave and is removed as ours today; reporting "$BIN" instead would
//     leave it in place and add a second entry beside it, which is #298 itself;
//   - otherwise the assignments are stepped over and the command behind them answers.
//
// The step-over stops at the first assignment this parser cannot lex whole, and the line
// then answers what it answers today. strings.Fields splits on the space inside
// "MSG=hello\ proxsave /usr/bin/rsync", so the word after the assignment is the second
// half of a VALUE and not a command at all: promoting it would name that job "proxsave"
// and delete an operator's rsync entry.
func cronCommandWord(words []string) string {
	if !looksLikeEnvAssignment(words[0]) {
		return words[0]
	}
	if commandTokenMatchesTarget(words[0]) {
		return words[0]
	}
	i := 0
	for i < len(words) && looksLikeEnvAssignment(words[i]) {
		if !cronAssignmentIsWhole(words[i]) {
			return words[0]
		}
		i++
	}
	if i == len(words) {
		// Assignments and nothing else. cron would run no command, and there is no word
		// here that is one.
		return words[0]
	}
	return words[i]
}

// cronAssignmentIsWhole reports whether an assignment word carries its whole value, so
// the word after it is the next WORD of the line rather than the rest of that value.
// It answers no for the two ways a value reaches past a space: a trailing backslash
// escaping it, and a quote left open. Nothing here interprets the value - the question is
// only whether the line can be split at all.
func cronAssignmentIsWhole(word string) bool {
	inSingle, inDouble, escaped := false, false, false
	for _, r := range word {
		if escaped {
			escaped = false
			continue
		}
		switch {
		case r == '\\' && !inSingle:
			escaped = true
		case r == '\'' && !inDouble:
			inSingle = !inSingle
		case r == '"' && !inSingle:
			inDouble = !inDouble
		}
	}
	return !escaped && !inSingle && !inDouble
}

func looksLikeEnvAssignment(token string) bool {
	idx := strings.Index(token, "=")
	if idx <= 0 {
		return false
	}
	key := token[:idx]
	for _, r := range key {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			return false
		}
	}
	return true
}

func commandTokenMatchesTarget(token string) bool {
	token = strings.Trim(token, "\"'")
	if token == "" {
		return false
	}
	base := filepath.Base(token)
	return base == "proxsave" || base == "proxmox-backup"
}

func fetchBackupList(ctx context.Context, backend storage.Storage) []*types.BackupMetadata {
	// Called through the interface, not through a runtime type assertion.
	// storage.Storage declares List and this parameter is already that type, so the
	// assertion that used to sit here could never fail, while its !ok branch returned
	// nil: any future rename or signature change on List would have degraded the
	// startup summary to "no backups found" with a clean build and no log line.
	//
	// The nil check is what that assertion did as a side effect. No caller passes nil
	// today, every one of the three bails on its constructor error first, but the
	// assertion used to absorb a nil interface and this call would panic on one.
	if backend == nil {
		return nil
	}
	backups, err := backend.List(ctx)
	if err != nil {
		return nil
	}
	return backups
}

func buildSignature() string {
	hash := executableHash()
	formattedTime := ""

	actualBuildTime := executableBuildTime()
	if !actualBuildTime.IsZero() {
		formattedTime = actualBuildTime.Local().Format(time.RFC3339)
	}

	var revision string
	modified := ""

	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = setting.Value
			case "vcs.modified":
				if setting.Value == "true" {
					modified = "*"
				}
			}
		}
		if revision != "" {
			shortRev := revision
			if len(shortRev) > 9 {
				shortRev = shortRev[:9]
			}
			sig := shortRev + modified
			if formattedTime != "" {
				sig = fmt.Sprintf("%s (%s)", sig, formattedTime)
			}
			if hash != "" {
				sig = fmt.Sprintf("%s hash=%s", sig, truncateHash(hash))
			}
			return sig
		}
	}

	if formattedTime != "" && hash != "" {
		return fmt.Sprintf("%s hash=%s", formattedTime, truncateHash(hash))
	}
	if formattedTime != "" {
		return formattedTime
	}
	if hash != "" {
		return fmt.Sprintf("hash=%s", truncateHash(hash))
	}
	return ""
}

func executableBuildTime() time.Time {
	if buildTime != "" {
		if t, err := time.Parse(time.RFC3339, buildTime); err == nil {
			return t
		}
	}

	info := getExecInfo()
	if info.ExecPath == "" {
		return time.Time{}
	}
	stat, err := os.Stat(info.ExecPath)
	if err != nil {
		return time.Time{}
	}
	return stat.ModTime()
}

func executableHash() string {
	info := getExecInfo()
	if info.ExecPath == "" {
		return ""
	}
	f, err := os.Open(info.ExecPath)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func truncateHash(hash string) string {
	if len(hash) <= 16 {
		return hash
	}
	return hash[:16]
}

func cleanupAfterRun(logger *logging.Logger) {
	patterns := []string{
		"/tmp/backup_status_update_*.lock",
		"/tmp/backup_*_*.lock",
	}

	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			logger.Debug("Cleanup glob error for %s: %v", pattern, err)
			continue
		}

		for _, match := range matches {
			info, err := os.Stat(match)
			if err != nil {
				continue
			}
			if info.Size() != 0 {
				continue
			}
			if err := os.Remove(match); err != nil {
				logger.Warning("Failed to remove orphaned lock file %s: %v", match, err)
			} else {
				logger.Debug("Removed orphaned lock file: %s", match)
			}
		}
	}
}

func addPathExclusion(excludes []string, path string) []string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return excludes
	}
	clean := filepath.Clean(trimmed)
	excludes = append(excludes, clean)
	excludes = append(excludes, filepath.ToSlash(filepath.Join(clean, "**")))
	return excludes
}

// dirCheckStat and dirCheckMkdirAll are the bounded operations of the directory
// checks; only tests replace them.
var (
	dirCheckStat     = safefs.Stat
	dirCheckMkdirAll = safefs.MkdirAll
)

// checkDirectory reports whether dirPath is a directory. A stat that does not answer
// within timeout (a dead NFS/CIFS mount) is reported and gives answered=false: an
// unbounded stat there blocked the run in the kernel before the lock and the storage
// initialization, which would have disabled the secondary and kept the backup going.
func checkDirectory(logger *logging.Logger, name, dirPath string, timeout time.Duration) (exists, answered bool) {
	info, err := dirCheckStat(context.Background(), dirPath, timeout)
	if errors.Is(err, safefs.ErrTimeout) {
		logger.Debug("Directory check: stat of %s timed out after %s", dirPath, timeout)
		logger.Warning("✗ %s not checked: %s did not answer within %s (dead/stale mount?)", name, dirPath, timeout)
		return false, false
	}
	return err == nil && info.IsDir(), true
}

// ensureDirectoryExists verifies that dirPath exists and attempts to create it when missing.
// All events are logged using the provided logger.
func ensureDirectoryExists(logger *logging.Logger, name, path string, timeout time.Duration) {
	if logger == nil {
		return
	}
	dirPath := strings.TrimSpace(path)
	if dirPath == "" {
		return
	}
	exists, answered := checkDirectory(logger, name, dirPath, timeout)
	if !answered {
		return
	}
	if exists {
		logger.Info("✓ %s exists: %s", name, dirPath)
		return
	}

	logger.Warning("✗ %s not found: %s", name, dirPath)
	if err := dirCheckMkdirAll(context.Background(), dirPath, defaultDirPerm, timeout); err != nil {
		logger.Warning("Failed to create %s: %v", dirPath, err)
		return
	}
	logger.Info("%s created: %s", name, dirPath)
}

// reportDirectoryDryRun is ensureDirectoryExists for a dry run, which creates no
// destination directory: a missing directory is reported with the line the checks use
// ("[DRY RUN] Would create directory: <path>") and left missing.
func reportDirectoryDryRun(logger *logging.Logger, name, path string, timeout time.Duration) {
	if logger == nil {
		return
	}
	dirPath := strings.TrimSpace(path)
	if dirPath == "" {
		return
	}
	exists, answered := checkDirectory(logger, name, dirPath, timeout)
	if !answered {
		return
	}
	if exists {
		logger.Info("✓ %s exists: %s", name, dirPath)
		return
	}
	logger.Warning("✗ %s not found: %s", name, dirPath)
	logger.Debug("DRY RUN: %s %s is missing and is not created", name, dirPath)
	logger.Info("[DRY RUN] Would create directory: %s", dirPath)
}

func isLocalPath(path string) bool {
	clean := strings.TrimSpace(path)
	if clean == "" {
		return false
	}
	if strings.Contains(clean, ":") && !strings.HasPrefix(clean, "/") {
		return false
	}
	return filepath.IsAbs(clean)
}

// extractRemoteName extracts the remote name from CLOUD_REMOTE.
// For "gdrive" returns "gdrive", for "gdrive:path" returns "gdrive".
func extractRemoteName(cloudRemote string) string {
	remote := strings.TrimSpace(cloudRemote)
	if remote == "" {
		return ""
	}
	if before, _, ok := strings.Cut(remote, ":"); ok {
		return before
	}
	return remote
}
