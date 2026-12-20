package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/security"
	"github.com/tis24dev/proxsave/internal/storage"
	"github.com/tis24dev/proxsave/internal/types"
	"github.com/tis24dev/proxsave/internal/ui/theme"
)

// resolveHeld is safefs.ResolveHeldDir; a seam so a test can make the resolution finish late.
var resolveHeld = safefs.ResolveHeldDir

// fsIoTimeoutDuration converts the configured FS_IO_TIMEOUT into a per-operation
// duration for safefs. A non-positive value (the explicit FS_IO_TIMEOUT=0 opt-out)
// yields 0, which safefs treats as unbounded; the config default is 30s.
func fsIoTimeoutDuration(cfg *config.Config) time.Duration {
	if cfg == nil || cfg.FsIoTimeoutSeconds <= 0 {
		return 0
	}
	return time.Duration(cfg.FsIoTimeoutSeconds) * time.Second
}

// applyBackupPermissions applies ownership and basic directory permissions to
// backup and log paths when SET_BACKUP_PERMISSIONS=true is configured.
//
// This is a best-effort, Bash-compatible helper:
//   - It never creates users or groups (unlike the legacy Bash scripts).
//   - It only touches backup/log paths (not binaries/config files).
//   - Failures are logged as warnings but do not abort the backup.
func applyBackupPermissions(ctx context.Context, cfg *config.Config, logger *logging.Logger, dryRun bool) error {
	applyBackupPermissionsOutcome(ctx, cfg, logger, dryRun)
	return nil
}

// backupPermissionsOutcome is what the pass left undone. skipped names each backup path
// it could not set, one reason per WARNING it logged; documentedSkip is true when a path
// was left alone for a documented reason (no Unix ownership, missing directory). The
// install and upgrade footers read it: the pass returns no error, and the footer said
// "normalized correctly (including backup paths)" over every skip.
type backupPermissionsOutcome struct {
	skipped        []string
	documentedSkip bool
}

func applyBackupPermissionsOutcome(ctx context.Context, cfg *config.Config, logger *logging.Logger, dryRun bool) (outcome backupPermissionsOutcome) {
	backupUser := strings.TrimSpace(cfg.BackupUser)
	backupGroup := strings.TrimSpace(cfg.BackupGroup)
	if backupUser == "" || backupGroup == "" {
		logger.Warning("SET_BACKUP_PERMISSIONS=true but BACKUP_USER/BACKUP_GROUP are empty; skipping permission adjustments")
		outcome.skipped = append(outcome.skipped, "BACKUP_USER/BACKUP_GROUP are empty")
		return outcome
	}

	uid, gid, err := resolveUserGroupIDs(backupUser, backupGroup)
	if err != nil {
		// Log and skip rather than aborting
		logger.Warning("Failed to resolve BACKUP_USER/BACKUP_GROUP (%s:%s): %v", backupUser, backupGroup, err)
		outcome.skipped = append(outcome.skipped, "BACKUP_USER/BACKUP_GROUP cannot be resolved")
		return outcome
	}

	logger.Info("Applying backup permissions (SET_BACKUP_PERMISSIONS=true) for user:group %s:%s", backupUser, backupGroup)

	timeout := fsIoTimeoutDuration(cfg)

	// A disabled secondary keeps its configured paths, and walking them chowned a
	// directory the backup no longer uses (the Bash version gated this on the flag).
	secondaryPath, secondaryLogPath := cfg.ActiveSecondaryPaths()
	dirs := []struct{ name, path string }{
		{"BACKUP_PATH", strings.TrimSpace(cfg.BackupPath)},
		{"LOG_PATH", strings.TrimSpace(cfg.LogPath)},
		{"SECONDARY_PATH", strings.TrimSpace(secondaryPath)},
		{"SECONDARY_LOG_PATH", strings.TrimSpace(secondaryLogPath)},
	}

	// Bounded + dry-run-aware detector (parity with the security preflight): a
	// dead/stale mount must not wedge detection, and a dry run must not write the
	// ownership probe file. The probe proves the owner and file mode this pass applies.
	fsDetector := storage.NewFilesystemDetector(logger,
		storage.WithIOTimeout(timeout),
		storage.WithDryRun(dryRun),
		storage.WithProbeOwner(uid, gid, backup.SharedArtifactFilePerm),
	)

	for _, entry := range dirs {
		dir := strings.TrimSpace(entry.path)
		if dir == "" {
			continue
		}
		if strings.Contains(dir, ":") && !isLocalPath(dir) {
			logger.Info("Permissions: skipping remote cloud path (ownership unsupported): %s", dir)
			outcome.documentedSkip = true
			continue
		}
		applyPermissionsOnDir(ctx, logger, fsDetector, entry.name, dir, uid, gid, timeout, dryRun, &outcome)
	}
	return outcome
}

// applyPermissionsOnDir runs the pass on one configured directory. The directory is
// resolved from held descriptors (safefs.ResolveHeldDir) and everything after that, detection
// and the walk, goes through the held directory itself, so what happens to the names
// above it afterwards cannot redirect a chown or chmod. A path that goes through a
// symlink on a network or FUSE filesystem and ends outside that filesystem is a link its
// writers can plant: it is refused. A symlink in a local directory is the operator's own
// and is followed.
func applyPermissionsOnDir(ctx context.Context, logger *logging.Logger, fsDetector *storage.FilesystemDetector, name, dir string, uid, gid int, timeout time.Duration, dryRun bool, outcome *backupPermissionsOutcome) {
	// The configured root alone is resolved; symlinks inside it stay unfollowed.
	// A failure to resolve it is a failure to read it.
	held, err := safefs.Run(ctx, "resolve", dir, timeout, func() (*safefs.HeldDir, error) {
		return resolveHeld(dir)
	})
	if err != nil {
		switch {
		case errors.Is(err, safefs.ErrTimeout):
			logger.Warning("Permissions: stat of %s timed out after %s; skipping (dead/stale mount?)", dir, timeout)
			outcome.skipped = append(outcome.skipped, dir+" could not be read")
		case os.IsNotExist(err):
			logger.Skip("Permissions: directory does not exist: %s", dir)
			outcome.documentedSkip = true
		case errors.Is(err, safefs.ErrNotADirectory):
			logger.Skip("Permissions: path is not a directory, skipping: %s", dir)
			outcome.documentedSkip = true
		default:
			logger.Warning("Permissions: failed to stat %s (skipping): %v", dir, err)
			outcome.skipped = append(outcome.skipped, dir+" could not be read")
		}
		return
	}
	defer held.Close()

	if held.LeavesShare {
		logger.Debug("Permissions: %s goes through a symlink on a shared filesystem and resolves to %s, on another device than the directory that holds the link", dir, held.Real)
		logger.Info("  %s: symlink to %s, outside the share", name, held.Real)
		logger.Warning("%s %s permissions: not applied", theme.SymbolWarning, name)
		outcome.skipped = append(outcome.skipped, name+" is outside the share")
		return
	}
	if held.Real != dir {
		logger.Debug("Permissions: %s resolves to %s; detecting and walking the resolved directory", dir, held.Real)
	}

	heldPath := safefs.ProcFdPath(uintptr(held.Fd()))
	fsInfo, err := fsDetector.DetectFilesystem(ctx, heldPath)
	if err != nil {
		cause := strings.ReplaceAll(err.Error(), heldPath, dir)
		if errors.Is(err, safefs.ErrTimeout) {
			logger.Warning("Permissions: filesystem detection on %s timed out after %s; skipping chown/chmod (dead/stale mount?)", dir, timeout)
		} else {
			logger.Warning("Permissions: failed to detect filesystem for %s; skipping chown/chmod: %s", dir, cause)
		}
		outcome.skipped = append(outcome.skipped, "the filesystem of "+dir+" could not be detected")
		return
	}
	if fsInfo.Type.ShouldAutoExclude() || !fsInfo.SupportsOwnership {
		logger.Info("Permissions: skipping chown/chmod for %s (filesystem %s does not support Unix ownership)", dir, fsInfo.Type)
		outcome.documentedSkip = true
		return
	}

	// A dry run walks nothing, and its line keeps naming the configured path.
	display := held.Real
	var root *os.Root
	if dryRun {
		display = dir
	} else {
		root, err = safefs.Run(ctx, "openroot", dir, timeout, func() (*os.Root, error) { return os.OpenRoot(heldPath) })
		if errors.Is(err, fs.ErrPermission) {
			// A directory that cannot be read cannot be walked: as before, the directory
			// itself gets its owner and mode and its content counts as one entry not changed.
			logger.Debug("Permissions: cannot open %s to walk it: %s", display, strings.ReplaceAll(err.Error(), heldPath, display))
			applyHeldDirOnly(ctx, held, display, uid, gid, timeout, logger)
			logger.Warning("Failed to apply permissions on %s: %d entries could not be changed", dir, 1)
			outcome.skipped = append(outcome.skipped, dir+" could not be changed")
			return
		}
		if err != nil {
			logger.Warning("Failed to apply permissions on %s: %s", dir, strings.ReplaceAll(err.Error(), heldPath, dir))
			outcome.skipped = append(outcome.skipped, dir+" could not be changed")
			return
		}
		defer func() { _ = root.Close() }()
	}
	logger.Debug("Applying permissions on path: %s (uid=%d,gid=%d)", display, uid, gid)
	failed, err := applyDirOwnershipRecursive(ctx, root, display, uid, gid, timeout, dryRun, logger)
	switch {
	case err != nil:
		logger.Warning("Failed to apply permissions on %s: %v", dir, err)
		outcome.skipped = append(outcome.skipped, dir+" could not be changed")
	case failed > 0:
		logger.Warning("Failed to apply permissions on %s: %d entries could not be changed", dir, failed)
		outcome.skipped = append(outcome.skipped, dir+" could not be changed")
	}
}

// applyHeldDirOnly gives the held directory the owner and the 0750 mode the walk gives a
// directory, for a directory the walk could not open. A failure is DEBUG, as in the walk.
func applyHeldDirOnly(ctx context.Context, held *safefs.HeldDir, display string, uid, gid int, timeout time.Duration, logger *logging.Logger) {
	if _, err := safefs.Run(ctx, "lchown", display, timeout, func() (struct{}, error) {
		return struct{}{}, safefs.ChownHeld(held.File, display, uid, gid)
	}); err != nil {
		logger.Debug("chown failed on %s: %v", display, err)
	}
	if _, err := safefs.Run(ctx, "chmod", display, timeout, func() (struct{}, error) {
		return struct{}{}, safefs.ChmodHeld(held.File, display, 0o750)
	}); err != nil {
		logger.Debug("chmod failed on %s: %v", display, err)
	}
}

func resolveUserGroupIDs(userName, groupName string) (int, int, error) {
	u, err := user.Lookup(userName)
	if err != nil {
		return 0, 0, fmt.Errorf("cannot lookup user %s: %w", userName, err)
	}
	g, err := user.LookupGroup(groupName)
	if err != nil {
		return 0, 0, fmt.Errorf("cannot lookup group %s: %w", groupName, err)
	}

	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid uid for user %s: %w", userName, err)
	}
	gid, err := strconv.Atoi(g.Gid)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid gid for group %s: %w", groupName, err)
	}
	return uid, gid, nil
}

// applyDirOwnershipRecursive walks a directory tree and applies chown to all
// entries, a conservative chmod (0750) on directories, and chmod 0640
// (backup.SharedArtifactFilePerm) on the files of a backup set
// (storage.IsBackupSetFile), so BACKUP_GROUP can read the backups earlier runs
// left. Every other file keeps its mode. This matches the intent of the Bash
// version but avoids touching unrelated system paths.
//
// The walk goes through an *os.Root on the directory (safefs.WalkRootBounded), and each
// chown and chmod is done through that root on a root-relative name, so an entry swapped
// for a symlink during the walk cannot move a root chown or chmod outside the tree.
// The directory reads themselves are bounded
// by FS_IO_TIMEOUT (filepath.WalkDir's internal readdir/lstat would otherwise
// block forever in an uninterruptible syscall on a dead/stale mount). In dry-run
// it mutates nothing, matching the read-only dry-run security preflight.
//
// An entry whose chown or chmod failed does not stop the walk; failed is the count of
// such entries. err is the error that stopped the walk itself (a cancelled context).
// rootChmod is the chmod of a walked entry, through the walk's root. A seam so a test can
// make one entry fail: an unprivileged owner can chmod anything it owns.
// It opens the final component without following a symlink and checks it is the type the
// walk saw (a directory, or a regular file).
var rootChmod = func(root *os.Root, rel string, mode os.FileMode, wantDir bool) error {
	return safefs.ChmodNoFollowIn(root, rel, mode, wantDir)
}

// rootLchown is the chown of a walked entry, through the walk's root; a seam like rootChmod.
var rootLchown = func(root *os.Root, rel string, uid, gid int) error { return root.Lchown(rel, uid, gid) }

func applyDirOwnershipRecursive(ctx context.Context, root *os.Root, display string, uid, gid int, timeout time.Duration, dryRun bool, logger *logging.Logger) (failed int, err error) {
	if dryRun {
		logger.Info("DRY RUN: would recursively set ownership %d:%d, 0750 directory perms and 0640 backup file perms on %s", uid, gid, display)
		return 0, nil
	}

	logger.Debug("Walking directory tree for permissions: %s (uid=%d,gid=%d)", display, uid, gid)

	var failures walkFailures
	err = safefs.WalkRootBounded(ctx, root, display, timeout, func(rel string, d fs.DirEntry, walkErr error) error {
		return applyOwnershipWalkEntry(ctx, root, display, rel, d, walkErr, uid, gid, timeout, logger, &failures)
	})
	logger.Debug("Permission walk on %s finished: %d entries could not be changed, walk error: %v", display, failures.count, err)
	return failures.count, err
}

// walkFailures counts the walked entries that could not be changed, each once. The walk
// reports a directory it could not read right after visiting that directory, so a
// directory whose chmod failed and whose read then failed is the same entry, counted once.
type walkFailures struct {
	count    int
	lastPath string
}

func (f *walkFailures) add(path string) {
	if f.count > 0 && f.lastPath == path {
		return
	}
	f.count++
	f.lastPath = path
}

// applyOwnershipWalkEntry applies bounded ownership/permissions to a single walked
// entry. A traversal error (walkErr, including a per-directory ErrTimeout from the
// bounded walk) is logged and SKIPPED (return nil) rather than propagated:
// returning it would abort the walk, leaving every not-yet-visited entry with its
// old ownership. One unreadable/stale subtree must not block fixing the rest of
// the backup tree, but it was not changed either, so it is counted in failed like an
// entry whose chown or chmod failed. Each entry is counted once.
func applyOwnershipWalkEntry(ctx context.Context, root *os.Root, display, rel string, d fs.DirEntry, walkErr error, uid, gid int, timeout time.Duration, logger *logging.Logger, failed *walkFailures) error {
	path := filepath.Join(display, rel)
	if walkErr != nil {
		logger.Debug("permission walk: skipping %s, its subtree is not changed: %v", path, walkErr)
		failed.add(path)
		return nil
	}
	entryFailed := false
	defer func() {
		if entryFailed {
			failed.add(path)
		}
	}()

	// Lchown (not Chown): bounded, and never follows a symlink to chown a target
	// outside the backup tree (the walk itself never descends symlinks). For
	// regular files and directories it is identical to chown.
	if _, err := safefs.Run(ctx, "lchown", path, timeout, func() (struct{}, error) {
		return struct{}{}, rootLchown(root, rel, uid, gid)
	}); err != nil {
		// Do not stop on chown errors (including timeouts); log at debug level and count.
		logger.Debug("chown failed on %s: %v", path, err)
		entryFailed = true
	}

	if d != nil && d.IsDir() {
		// Directories must keep the execute bit to stay traversable, so gosec's G302
		// default ceiling (<=0600, which is appropriate for files) does not fit here.
		// 0750 = rwxr-x--- grants access to the owner and the backup group - both set
		// by the Lchown above to backupUser:backupGroup, which is the whole point of
		// SET_BACKUP_PERMISSIONS - while denying "others" entirely. Tightening to
		// <=0700 would silently remove backup-group access; <=0600 would make the
		// directory non-traversable. Routing the chmod through safefs.Lchmod (variable
		// mode) both bounds the call and structurally avoids the G302 finding.
		if _, err := safefs.Run(ctx, "chmod", path, timeout, func() (struct{}, error) {
			return struct{}{}, rootChmod(root, rel, 0o750, true)
		}); err != nil {
			logger.Debug("chmod failed on %s: %v", path, err)
			entryFailed = true
		}
		return nil
	}

	// A file of a backup set is opened to the backup group, which is what
	// SET_BACKUP_PERMISSIONS asks for; every other file (logs included) keeps its
	// mode. d.Type() carries no type bits only for a regular file, so a symlink
	// is never chmod-ed here.
	if d != nil && d.Type().IsRegular() && storage.IsBackupSetFile(d.Name()) {
		if _, err := safefs.Run(ctx, "chmod", path, timeout, func() (struct{}, error) {
			return struct{}{}, rootChmod(root, rel, backup.SharedArtifactFilePerm, false)
		}); err != nil {
			logger.Debug("chmod failed on %s: %v", path, err)
			entryFailed = true
		}
	}
	return nil
}

// fixPermissionsAfterInstall runs a best-effort permission and ownership
// normalization after a successful --install / --install --cli run so that
// the environment starts in a consistent state.
//
// It reuses the existing security checks (with AutoFix enabled and
// ContinueOnSecurityIssues=true) and, if configured, applies backup
// permissions managed by SET_BACKUP_PERMISSIONS.
//
// It returns a status code (ok, warning, error, skipped) and a short
// human-readable message suitable for the install footer. Errors are
// always non-blocking for the install flow.
//
// logSink, when non-nil, receives the temporary logger's console output so a
// UI stream can display the security/backup-permission lines instead of raw
// stdout (used by the TUI finalization). The CLI passes nil (unchanged).
func fixPermissionsAfterInstall(ctx context.Context, configPath, baseDir string, bootstrap *logging.BootstrapLogger, logSink io.Writer) (string, string) {
	configPath = strings.TrimSpace(configPath)
	baseDir = strings.TrimSpace(baseDir)
	if configPath == "" {
		return "skipped", "permissions normalization skipped (configuration path unavailable)"
	}

	if baseDir == "" {
		baseDir, _ = detectedBaseDirOrFallback()
	}
	cfg, err := config.LoadConfigWithBaseDir(configPath, baseDir)
	if err != nil {
		if bootstrap != nil {
			bootstrap.Warning("Post-install: skipping permission fix, failed to load configuration: %v", err)
		}
		return "error", "unable to normalize permissions: failed to load configuration (see log)"
	}

	logger := logging.New(types.LogLevelInfo, cfg.UseColor)
	if logSink != nil {
		// Route this local logger's console output into the UI stream so its
		// lines appear in-graphics instead of corrupting the alternate screen.
		logger.SetOutput(logSink)
	}

	// Force-enable security checks in a safe, non-blocking way for install.
	cfg.SecurityCheckEnabled = true
	cfg.AutoFixPermissions = true
	cfg.ContinueOnSecurityIssues = true

	// Avoid running network/port/process-heavy checks during install.
	cfg.CheckNetworkSecurity = false
	cfg.CheckFirewall = false
	cfg.CheckOpenPorts = false

	if bootstrap != nil {
		bootstrap.Info("Finalizing installation: normalizing permissions and ownership")
	}

	execInfo := getExecInfo()
	execPath := execInfo.ExecPath

	status := "ok"
	message := "permissions and ownership normalized correctly"

	if _, secErr := security.Run(ctx, logger, cfg, configPath, execPath, nil); secErr != nil {
		if bootstrap != nil {
			bootstrap.Warning("Post-install: security permission checks reported errors (ignored): %v", secErr)
		}
		status = "error"
		message = "errors during security permission checks (non-blocking, see log)"
	}

	if cfg.SetBackupPermissions {
		if bootstrap != nil {
			bootstrap.Info("Finalizing installation: applying backup directory permissions")
		}
		// Install/upgrade finalization always mutates (dryRun=false); it exists to
		// leave the environment consistent and has no dry-run mode of its own. The
		// reasons go in the line itself: the TUI does not show the pass's WARNINGs.
		outcome := applyBackupPermissionsOutcome(ctx, cfg, logger, false)
		logger.Debug("Post-install: backup permissions skipped=%q documentedSkip=%v", outcome.skipped, outcome.documentedSkip)
		switch {
		case len(outcome.skipped) > 0:
			if status != "error" {
				status = "warning"
				message = "permissions and ownership normalized; backup paths skipped: " + strings.Join(outcome.skipped, "; ")
			}
		case status == "ok" && !outcome.documentedSkip:
			message = "permissions and ownership normalized correctly (including backup paths)"
		}
	}

	return status, message
}
