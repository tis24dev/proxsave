package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safeexec"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
	"github.com/tis24dev/proxsave/pkg/utils"
)

// cloudExecWaitDelay bounds how long defaultRunCommand waits, after ctx
// cancellation/deadline, for a SIGTERMed rclone to exit and its stdout/stderr
// pipes to drain before it is SIGKILLed, the pipes are force-closed and Wait is
// released with exec.ErrWaitDelay. It is the reaping half of the WithTimeout+WaitDelay pair: a
// rclone interruptibly stalled on the network (or one whose child holds the pipe
// open) would otherwise block Run's Wait forever. A var (not const) so
// tests can shrink it; 3s mirrors orchestrator.defaultCommandWaitDelay.
var cloudExecWaitDelay = 3 * time.Second

// cloudManagementTimeoutFloor bounds the deadline-less management/query rclone ops
// (List / Delete / countLogFiles, and the retention/stats paths that fan out through
// them) so a wedged rclone metadata call on a dead/stale remote cannot run forever:
// they run under the cancel-only run ctx, so without a floor a stall hangs the run.
// It is applied ONLY to management ops, never to the upload path; an upload with
// RCLONE_TIMEOUT_OPERATION=0 is deliberately unbounded and must stay so. This is the
// management ceiling only when RCLONE_TIMEOUT_OPERATION<=0; when it is >0,
// managementTimeout uses that value instead (so a tuned operation timeout also caps
// management ops). 300s mirrors the RCLONE_TIMEOUT_OPERATION default; a var (not
// const) so tests can shrink it.
var cloudManagementTimeoutFloor = 300 * time.Second

// CloudStorage implements the Storage interface for cloud storage using rclone
// All errors from cloud storage are NON-FATAL - they log warnings but don't abort the backup
// Uses comprehensible timeout names: CONNECTION (for remote check) and OPERATION (for upload/download)
const (
	cloudUploadModeSequential = "sequential"
	cloudUploadModeParallel   = "parallel"
	cloudRetryBackoffMax      = 30 * time.Second
)

var cloudRetryBackoffSchedule = [...]time.Duration{
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	16 * time.Second,
	cloudRetryBackoffMax,
}

type CloudStorage struct {
	config         *config.Config
	logger         *logging.Logger
	remote         string // rclone remote name (e.g. "gdrive")
	remotePrefix   string // combined path inside remote (base path from CLOUD_REMOTE + CLOUD_REMOTE_PATH)
	uploadMode     string
	parallelJobs   int
	parallelVerify bool
	verifyChecksum bool
	verifyDownload bool
	// flagSecrets are the RCLONE_FLAGS values, masked in the log (rcloneFlagSecrets).
	flagSecrets []string
	// runCommand runs one rclone call (defaultRunCommand); execCommand, when set,
	// replaces it with a test fake that answers on one stream, read as stdout.
	runCommand   func(ctx context.Context, name string, args ...string) (rcloneOutput, error)
	execCommand  func(ctx context.Context, name string, args ...string) ([]byte, error)
	lookPath     func(string) (string, error)
	waitForRetry func(context.Context, time.Duration) error
	sleep        func(time.Duration)
	lastRet      RetentionSummary
	// See the note on LocalStorage.scopeOwned: kept outside lastRet because that
	// struct is replaced wholesale on the delete paths.
	scopeOwned int
	scopeValid bool
	// See the note on LocalStorage.lastRetCompleted: no count in lastRet can say
	// whether a pass ran at all, so the answer is published beside them.
	lastRetCompleted bool
	// retTally counts what the last retention pass could not do (see LocalStorage).
	retTally retentionTally
	// storeIssues records what the last Store left undone around the backup.
	// activeStore is the same recorder while a Store runs and nil otherwise, so the
	// verify path reports into it only for the backup and keeps its own warnings
	// when UploadToRemotePath sends a log.
	storeIssues *storeIssueRecorder
	activeStore *storeIssueRecorder
	// writeTestOnly is set when the last accessibility check reached the remote by
	// the write test alone, because listing it is not permitted.
	writeTestOnly bool
	remoteFilesMu sync.RWMutex
	remoteFiles   map[string]struct{}
	// ownerCache holds, per archive, what its remote manifest says about its writer,
	// so each manifest is read (one "rclone cat") at most once per run and reused by
	// the init statistics, the init GFS listing, retention and the step [6]
	// statistics. Entries for archives the run uploads or deletes are dropped.
	ownerMu        sync.Mutex
	ownerCache     map[string]remoteOwner
	logPathMu      sync.Mutex
	logPathMissing bool
	// budgetNoted is set once the pass has said it stopped for its budget.
	budgetNoted bool
	// hostname is this machine's name, resolved once at construction: retention
	// only prunes backups this host owns.
	hostname string
	// hostAliases are the other names this machine answers to, built from the one
	// name this run's writer stamped into the archives it produced ("hostname -f",
	// so usually the FQDN). Empty on a machine with no domain, which leaves
	// retention as strict as it has always been.
	hostAliases []string
	// serverID is this host's own server identity. See LocalStorage.serverID: it can
	// only ever confirm a claim the hostname already makes ambiguously. Cloud is the
	// location most likely to be shared, because the shipped CLOUD_REMOTE_PATH
	// default is a root with no host component.
	serverID string
	// thisRunArchive is the base name of the archive the last Store was handed. See
	// LocalStorage.thisRunArchive.
	thisRunArchive string
	// localRoot and localDir are set instead of remote and remotePrefix when
	// CLOUD_REMOTE is a local directory (LocalCloudRemote): localRoot is CLOUD_REMOTE,
	// localDir the backup directory under it, CLOUD_REMOTE_PATH joined. Every rclone
	// reference is then a plain path, which rclone's local backend takes as is.
	localRoot string
	localDir  string
	// fsDetector detects the filesystem of the local directory (local form only), for
	// the storage summary; the uploads still go through rclone.
	fsDetector *FilesystemDetector
	// localFS is what the detection found for the local directory, and detectErr why
	// it fell back to an unknown filesystem. Owner and mode are set on the copies the
	// way the Secondary sets them, when localFS supports ownership.
	localFS   *FilesystemInfo
	detectErr error
	// notChecked is set when a dry run found the listing not permitted and skipped the
	// write test that would have checked the remote (a dry run writes nothing there).
	notChecked bool
}

func (c *CloudStorage) remoteLabel() string {
	if c.localDir != "" {
		return c.localDir
	}
	if c.remotePrefix != "" {
		return fmt.Sprintf("%s:%s", c.remote, c.remotePrefix)
	}
	return c.remote + ":"
}

func (c *CloudStorage) remoteBase() string {
	return c.remoteLabel()
}

// remoteRoot is what the accessibility check lists first: the remote root
// ("gdrive:"), or the CLOUD_REMOTE directory itself in the local form, created with
// the backup directory under it before the check lists anything.
func (c *CloudStorage) remoteRoot() string {
	if c.localRoot != "" {
		return c.localRoot
	}
	return strings.TrimSpace(c.remote) + ":"
}

func (c *CloudStorage) remotePathFor(name string) string {
	clean := path.Clean(name)
	if strings.HasPrefix(clean, "..") {
		clean = filepath.Base(clean)
	}
	if c.localDir != "" {
		return path.Join(c.localDir, clean)
	}
	if c.remotePrefix != "" {
		clean = path.Join(c.remotePrefix, clean)
	}
	return fmt.Sprintf("%s:%s", c.remote, clean)
}

// localFilesystemInfo detects the filesystem of a local CLOUD_REMOTE directory the
// way the Primary and the Secondary do (FilesystemDetector), for the storage summary;
// the uploads still go through rclone. A detection that fails leaves the type unknown,
// DEBUG only.
func (c *CloudStorage) localFilesystemInfo(ctx context.Context) *FilesystemInfo {
	detector := c.fsDetector
	if detector == nil {
		detector = NewFilesystemDetector(c.logger, WithIOTimeout(c.fsIoTimeout()), WithDryRun(c.config != nil && c.config.DryRun), BackupOwnerProbe(c.config))
	}
	c.detectErr = nil
	info, err := detector.DetectFilesystem(ctx, c.localDir)
	if err != nil || info == nil {
		// Like the Secondary: the copy still runs, without owner and mode. The storage
		// initialization prints the cause and the outcome (DetectionFailure).
		c.logger.Debug("Cloud storage: filesystem detection failed for %s, type unknown: %v", c.localDir, err)
		if err == nil {
			err = fmt.Errorf("filesystem detection returned nothing")
		}
		c.detectErr = err
		info = &FilesystemInfo{Path: c.localDir, Type: FilesystemUnknown, MountPoint: c.localDir}
	} else {
		c.logger.Debug("Cloud storage: %s is on %s (mount %s, ownership=%v)", c.localDir, info.Type, info.MountPoint, info.SupportsOwnership)
	}
	c.localFS = info
	return info
}

// ensureLocalDir creates the local CLOUD_REMOTE backup directory the way the Secondary
// creates its own: MkdirAll 0700, parents included, bounded by FS_IO_TIMEOUT. A failure
// is the fact "  Directory not created: <system error>" and a *DirectoryError.
func (c *CloudStorage) ensureLocalDir(ctx context.Context) error {
	c.logger.Debug("Cloud storage: ensuring the local directory %s (0700)", c.localDir)
	if err := safefs.MkdirAll(ctx, c.localDir, 0o700, c.fsIoTimeout()); err != nil {
		c.logger.Debug("Cloud Storage: setup - cannot create the local directory %s: %v", c.localDir, err)
		c.logger.Info("  Directory not created: %s", safefs.SystemErrorText(err))
		return &DirectoryError{Err: err}
	}
	return nil
}

// SetLocalLogMode gives a log rclone copied into a local CLOUD_REMOTE directory the mode
// the Secondary log copy creates (0640, owner unchanged), on a filesystem without
// ownership too: the chmod needs no ownership, and rclone's 0644 left the log readable
// by every user while the Secondary copy on the same mount was 0640. fsInfo is what the storage initialization detected for
// the CLOUD_REMOTE directory: it is reused, nothing is detected (or probed) again here.
// applied is false when there is nothing to set (the remote form, a remote destination,
// or no detection).
func (c *CloudStorage) SetLocalLogMode(ctx context.Context, logFile string, fsInfo *FilesystemInfo) (applied bool, err error) {
	if c == nil || c.localDir == "" || !filepath.IsAbs(logFile) {
		return false, nil
	}
	if fsInfo == nil {
		c.logger.Debug("Cloud log copy: mode of %s left as written (filesystem unknown at storage init)", logFile)
		return false, nil
	}
	c.logger.Debug("Cloud log copy: setting mode 0640 on %s (%s, detected at storage init)", logFile, fsInfo.Type)
	// Confined to the CLOUD_REMOTE directory: it can be a share other hosts write to, and a
	// symlink swapped in for the log or one of its parent directories must not redirect a
	// root chmod to another file. A log outside it is confined to its own directory.
	root := c.localModeRoot()
	if !pathWithin(filepath.Clean(logFile), root) {
		root = filepath.Dir(logFile)
	}
	if err := safefs.LchmodInRoot(ctx, root, logFile, 0o640, c.fsIoTimeout()); err != nil {
		c.logger.Debug("Cloud log copy: cannot set the mode of %s: %v", logFile, err)
		return false, err
	}
	return true, nil
}

// setLocalModesFromSource gives each file of the backup set copied to destFile the mode
// of the same file next to sourceFile, 0600 when that mode cannot be read, so a copy is
// never left at rclone's 0644. The chmod refuses a symlink and stays inside the CLOUD_REMOTE
// directory: the directory can be a share other hosts write to. A mode that cannot be set
// is reported as the ownership branch reports it (logPermissionsFailure, then
// StoreIssuePermissionsNotSet in issues).
func (c *CloudStorage) setLocalModesFromSource(ctx context.Context, sourceFile, destFile string, issues *storeIssueRecorder) {
	timeout := c.fsIoTimeout()
	for _, dest := range buildBackupCandidatePaths(destFile, true) {
		if _, err := safefs.Stat(ctx, dest, timeout); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				c.logger.Debug("Cloud Storage: permissions - cannot read %s, mode not set: %v", filepath.Base(dest), err)
			}
			continue
		}
		src := filepath.Join(filepath.Dir(sourceFile), filepath.Base(dest))
		mode := os.FileMode(0o600)
		if srcInfo, err := safefs.Stat(ctx, src, timeout); err == nil {
			mode = srcInfo.Mode().Perm()
		} else {
			c.logger.Debug("Cloud Storage: permissions - no source mode for %s, using %o: %v", filepath.Base(dest), mode, err)
		}
		c.logger.Debug("Cloud Storage: permissions - owner left as is for %s (filesystem without ownership), mode %o from the source", filepath.Base(dest), mode)
		if err := safefs.LchmodInRoot(ctx, c.localModeRoot(), dest, mode, timeout); err != nil {
			c.logger.Debug("Cloud Storage: permissions - cannot set the mode of %s: %v", filepath.Base(dest), err)
			logPermissionsFailure(c.logger, dest, err)
			issues.add(StoreIssuePermissionsNotSet)
		}
	}
}

// localModeRoot is the directory the local chmods are confined to: the CLOUD_REMOTE
// directory, or the backup directory for a store built without it.
func (c *CloudStorage) localModeRoot() string {
	if c.localRoot != "" {
		return c.localRoot
	}
	return c.localDir
}

// DetectionFailure is why the last detection of the local directory fell back to an
// unknown filesystem, nil when it did not (and always nil for the remote form).
func (c *CloudStorage) DetectionFailure() error {
	return c.detectErr
}

// NotCheckedInDryRun reports whether the last accessibility check was a dry run that
// found the listing not permitted and skipped the write test: the remote is used, not
// checked.
func (c *CloudStorage) NotCheckedInDryRun() bool {
	return c.notChecked
}

// setLocalPermissions gives the files of the backup set rclone copied into a local
// CLOUD_REMOTE directory the owner and mode the Secondary gives its copies
// (setBackupSetPermissions: 0600 root:root, or 0640 BACKUP_USER:BACKUP_GROUP with
// SET_BACKUP_PERMISSIONS). rclone writes them 0644. Nothing happens for the remote
// form. On a filesystem without ownership the owner is left alone but each file still
// takes its source file's mode, as the Secondary's copy does there: the 0644 left an
// archive, unencrypted by default, readable by every user of the share. A FAT-family
// filesystem has no Unix permissions: nothing is set there and nothing is reported.
func (c *CloudStorage) setLocalPermissions(ctx context.Context, sourceFile, destFile string, issues *storeIssueRecorder) {
	if c.localDir == "" || c.localFS == nil {
		return
	}
	if !c.localFS.SupportsOwnership {
		if c.localFS.Type.hasNoUnixModes() {
			c.logger.Debug("Cloud Storage: permissions - not set on the copies of %s (%s has no Unix permissions)", filepath.Base(destFile), c.localFS.Type)
			return
		}
		c.setLocalModesFromSource(ctx, sourceFile, destFile, issues)
		return
	}
	detector := c.fsDetector
	if detector == nil {
		detector = NewFilesystemDetector(c.logger, WithIOTimeout(c.fsIoTimeout()), WithDryRun(c.config != nil && c.config.DryRun), BackupOwnerProbe(c.config))
	}
	setBackupSetPermissions(ctx, c.config, c.logger, detector, c.localFS, destFile, func(path string, err error) {
		c.logger.Debug("Cloud Storage: permissions - failed to set them on %s: %v", filepath.Base(path), err)
		logPermissionsFailure(c.logger, path, err)
		issues.add(StoreIssuePermissionsNotSet)
	})
}

// backendLabel names the rclone backend in the filesystem type: the remote name, or
// "local" (rclone's own name for that backend) when CLOUD_REMOTE is a directory.
func (c *CloudStorage) backendLabel() string {
	if c.localDir != "" {
		return "local"
	}
	return c.remote
}

func (c *CloudStorage) buildRcloneArgs(subcommand string) []string {
	args := []string{"rclone", subcommand}
	if len(c.config.RcloneFlags) > 0 {
		args = append(args, c.config.RcloneFlags...)
	}
	return args
}

func validateRcloneArgs(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing rclone subcommand")
	}
	switch args[0] {
	// "cat" is read-only and is here for retention's manifest attribution
	// (remoteManifestOwner): it reads an archive's sidecar to learn which host and
	// which server identity own the backup before retention may delete it. It cannot create, overwrite or
	// remove anything, and the path it receives is built by remotePathFor, which
	// path.Clean's the name and joins it under the configured prefix.
	case "cat", "copyto", "delete", "deletefile", "hashsum", "ls", "lsf", "lsl", "mkdir", "touch":
	default:
		return fmt.Errorf("rclone subcommand not allowed: %s", args[0])
	}
	for _, arg := range args {
		if strings.TrimSpace(arg) == "" {
			return fmt.Errorf("rclone argument must not be empty")
		}
		for _, r := range arg {
			if r < 0x20 || r == 0x7f {
				return fmt.Errorf("rclone argument contains control characters")
			}
		}
	}
	return nil
}

func splitRemoteRef(ref string) (remoteName, relPath string) {
	parts := strings.SplitN(ref, ":", 2)
	if len(parts) < 2 {
		return ref, ""
	}
	return parts[0], parts[1]
}

func remoteDirRef(ref string) string {
	if isLocalRcloneRef(ref) {
		return path.Dir(strings.TrimSpace(ref))
	}
	remoteName, relPath := splitRemoteRef(ref)
	if relPath == "" {
		return remoteName + ":"
	}
	dir := path.Dir(relPath)
	if dir == "." || dir == "/" || dir == "" {
		return remoteName + ":"
	}
	return fmt.Sprintf("%s:%s", remoteName, dir)
}

func remoteBaseName(ref string) string {
	if isLocalRcloneRef(ref) {
		trimmed := strings.Trim(strings.TrimSpace(ref), "/")
		if trimmed == "" {
			return ""
		}
		return path.Base(trimmed)
	}
	_, relPath := splitRemoteRef(ref)
	if relPath == "" {
		return ""
	}
	trimmed := strings.Trim(relPath, "/")
	if trimmed == "" {
		return ""
	}
	return path.Base(trimmed)
}

// cloudRetryWait is the backoff wait every new CloudStorage starts with. It is a seam
// so a test in another package, which builds the backend through NewCloudStorage, can
// make the retries immediate (SetCloudRetryWaitForTest).
var (
	cloudRetryWaitMu sync.RWMutex
	cloudRetryWait   = waitForRetryContext
)

func currentCloudRetryWait() func(context.Context, time.Duration) error {
	cloudRetryWaitMu.RLock()
	defer cloudRetryWaitMu.RUnlock()
	return cloudRetryWait
}

// SetCloudRetryWaitForTest replaces the backoff wait of the CloudStorage instances
// created after it and returns a restore function. Test seam only, like
// safefs.SetOsStatForTest.
func SetCloudRetryWaitForTest(fn func(context.Context, time.Duration) error) (restore func()) {
	cloudRetryWaitMu.Lock()
	prev := cloudRetryWait
	cloudRetryWait = fn
	cloudRetryWaitMu.Unlock()
	return func() {
		cloudRetryWaitMu.Lock()
		cloudRetryWait = prev
		cloudRetryWaitMu.Unlock()
	}
}

// Bound exponential retry delays so large attempt counts stay safe and predictable.
func cloudRetryBackoff(attempt int) time.Duration {
	if attempt <= 0 {
		return 0
	}

	index := attempt - 1
	if index >= len(cloudRetryBackoffSchedule) {
		return cloudRetryBackoffSchedule[len(cloudRetryBackoffSchedule)-1]
	}
	return cloudRetryBackoffSchedule[index]
}

func waitForRetryContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// NewCloudStorage creates a new cloud storage instance.
//
// writtenHostname is the name this run's writer stamps into the archives it
// produces (resolveHostname in package main, which prefers "hostname -f"). It is
// what lets retention recognise its own FQDN-named archives while os.Hostname only
// reports the kernel short name. Pass "" when the caller never runs retention: that
// is safe but strict, and archives written under any other spelling of this
// machine's name stop being rotated.
func NewCloudStorage(cfg *config.Config, logger *logging.Logger, writtenHostname string) (*CloudStorage, error) {
	// Normalize CloudRemote and CloudRemotePath into:
	//   - remote: rclone remote name (e.g. "gdrive")
	//   - remotePrefix: full path inside the remote where backups live
	//     (base path from CLOUD_REMOTE plus optional CLOUD_REMOTE_PATH)
	//   - or, when CLOUD_REMOTE is a local directory (LocalCloudRemote), localRoot
	//     and localDir: the directory and the backup directory under it
	rawRemote := strings.TrimSpace(cfg.CloudRemote)
	userPrefix := strings.Trim(strings.TrimSpace(cfg.CloudRemotePath), "/")
	var remoteName, combinedPrefix, localRoot, localDir string
	var fsDetector *FilesystemDetector
	if root, ok := LocalCloudRemote(rawRemote); ok {
		if err := validateLocalCloudRemote(root); err != nil {
			return nil, fmt.Errorf("invalid CLOUD_REMOTE: %w", err)
		}
		if err := safeexec.ValidateRemoteRelativePath(userPrefix, "CLOUD_REMOTE_PATH"); err != nil {
			return nil, err
		}
		localRoot = root
		localDir, _ = LocalCloudRemoteDir(rawRemote, cfg.CloudRemotePath)
		fsDetector = NewFilesystemDetector(logger, WithIOTimeout(fsIoTimeout(cfg)), WithDryRun(cfg.DryRun), BackupOwnerProbe(cfg))
	} else {
		var basePath string
		remoteName, basePath = splitRemoteRef(rawRemote)
		remoteName = strings.TrimSpace(remoteName)
		if err := safeexec.ValidateRcloneRemoteName(remoteName); err != nil {
			return nil, fmt.Errorf("invalid CLOUD_REMOTE: %w", err)
		}
		basePath = strings.Trim(strings.TrimSpace(basePath), "/")
		if err := safeexec.ValidateRemoteRelativePath(basePath, "CLOUD_REMOTE path"); err != nil {
			return nil, err
		}
		if err := safeexec.ValidateRemoteRelativePath(userPrefix, "CLOUD_REMOTE_PATH"); err != nil {
			return nil, err
		}
		combinedPrefix = strings.Trim(path.Join(basePath, userPrefix), "/")
	}

	mode := strings.ToLower(strings.TrimSpace(cfg.CloudUploadMode))
	if mode != cloudUploadModeParallel {
		mode = cloudUploadModeSequential
	}
	parallelJobs := cfg.CloudParallelJobs
	if parallelJobs <= 0 {
		parallelJobs = 1
	}
	host := resolveRetentionHostname()
	serverID := types.NormalizeServerID(cfg.ServerID)
	logRetentionServerIdentity(logger, "Cloud storage", serverID)
	flagSecrets := rcloneFlagSecrets(cfg.RcloneFlags)
	if logger != nil {
		for _, secret := range flagSecrets {
			logger.RegisterSecret(secret)
		}
	}
	return &CloudStorage{
		config:         cfg,
		logger:         logger,
		hostname:       host,
		hostAliases:    retentionHostAliases(host, []string{writtenHostname}),
		serverID:       serverID,
		remote:         remoteName,
		remotePrefix:   combinedPrefix,
		localRoot:      localRoot,
		localDir:       localDir,
		fsDetector:     fsDetector,
		uploadMode:     mode,
		parallelJobs:   parallelJobs,
		parallelVerify: cfg.CloudParallelVerify,
		verifyChecksum: cfg.CloudVerifyChecksum,
		verifyDownload: cfg.CloudVerifyDownload,
		flagSecrets:    flagSecrets,
		runCommand:     defaultRunCommand,
		lookPath:       exec.LookPath,
		waitForRetry:   currentCloudRetryWait(),
		sleep:          time.Sleep,
	}, nil
}

// rcloneFlagSecrets lists what NewCloudStorage masks in every later log line: a flag in
// RCLONE_FLAGS may carry a backend credential, and the rclone argv is logged at DEBUG,
// and echoed by rclone itself into its stderr (so into errors) when the flags hold -vv.
// A value is the text after '=' in a --flag=value token, or any token that is not a
// --flag, so "--webdav-pass -x..." is covered too. rclone echoes its argv with %q, so a
// value holding a quote, a backslash or a control byte is listed in that form as well.
// The logger skips values under 6 characters, so the shipped flags (--checkers=4,
// --stats=0, ...) stay readable.
func rcloneFlagSecrets(flags []string) []string {
	var secrets []string
	for _, tok := range flags {
		value := tok
		if strings.HasPrefix(tok, "--") {
			var ok bool
			if _, value, ok = strings.Cut(tok, "="); !ok {
				continue
			}
		}
		secrets = append(secrets, value)
		if quoted := strconv.Quote(value); quoted[1:len(quoted)-1] != value {
			secrets = append(secrets, quoted[1:len(quoted)-1])
		}
	}
	return secrets
}

// Name returns the storage backend name
func (c *CloudStorage) Name() string {
	return "Cloud Storage (rclone)"
}

// Location returns the backup location type
func (c *CloudStorage) Location() BackupLocation {
	return LocationCloud
}

// IsEnabled returns true if cloud storage is configured
func (c *CloudStorage) IsEnabled() bool {
	return c.config.CloudEnabled && (c.remote != "" || c.localDir != "")
}

// IsCritical returns false because cloud storage is non-critical
// Failures in cloud storage should NOT abort the backup
func (c *CloudStorage) IsCritical() bool {
	return false
}

// DetectFilesystem checks if rclone is available and the remote is accessible
func (c *CloudStorage) DetectFilesystem(ctx context.Context) (info *FilesystemInfo, err error) {
	done := logging.DebugStart(c.logger, "cloud detect filesystem", "remote=%s", c.remoteLabel())
	defer func() { done(err) }()
	// The check opens its own line under "Path Cloud"; what it finds is the fact
	// under it. The consequence is not repeated here: initializeCloudStorage
	// (cmd/proxsave/backup_storage.go) closes a failed check with the
	// "✗ Cloud storage: not initialized" outcome and the "Path Cloud: disabled" SKIP.
	c.logger.Debug("Cloud remote check: remote=%s timeout=%ds", c.remoteLabel(), c.config.RcloneTimeoutConnection)
	c.logger.Info("Checking cloud remote accessibility...")
	c.writeTestOnly = false
	c.notChecked = false

	// Check if rclone is available
	logging.DebugStep(c.logger, "cloud detect filesystem", "checking rclone availability")
	if !c.hasRclone() {
		c.logger.Info("  rclone: not found in PATH")
		return nil, &StorageError{
			Location:    LocationCloud,
			Operation:   "detect_filesystem",
			Path:        c.remoteLabel(),
			Err:         fmt.Errorf("rclone command not found in PATH"),
			IsCritical:  false,
			Recoverable: true,
		}
	}

	// A dry run creates no destination directory: a local one that is missing stops
	// here, like the Secondary's.
	if c.localDir != "" && dryRunMissingDirectory(ctx, c.logger, c.config, c.localDir) {
		c.logger.Info("  Directory: missing, not created in dry run")
		return nil, &StorageError{
			Location:    LocationCloud,
			Operation:   "detect_filesystem",
			Path:        c.localDir,
			Err:         &DirectoryMissingError{Path: c.localDir},
			IsCritical:  false,
			Recoverable: true,
		}
	}

	// A local directory is created the way the Secondary's is, once and before anything
	// lists or writes there: MkdirAll 0700, parents included (rclone mkdir would make
	// them 0755). A failure is not retried, like the Secondary's.
	if c.localDir != "" {
		if err := c.ensureLocalDir(ctx); err != nil {
			return nil, &StorageError{
				Location:    LocationCloud,
				Operation:   "detect_filesystem",
				Path:        c.localDir,
				Err:         err,
				IsCritical:  false,
				Recoverable: true,
			}
		}
	}

	// Check if remote is configured and accessible
	// Use CONNECTION timeout for this check (short timeout)
	logging.DebugStep(c.logger, "cloud detect filesystem", "checking remote accessibility")
	if err := c.checkRemoteAccessible(ctx); err != nil {
		var rcErr *remoteCheckError
		if errors.As(err, &rcErr) {
			switch rcErr.kind {
			case remoteErrorTimeout:
				c.logger.Debug("Cloud remote %s did not respond within %ds: %v",
					c.remoteLabel(), c.config.RcloneTimeoutConnection, rcErr)
				c.logger.Debug("HINT: Consider increasing RCLONE_TIMEOUT_CONNECTION for slow remotes")
			case remoteErrorAuth:
				c.logger.Debug("Cloud remote %s authentication/config failed: %v", c.remoteLabel(), rcErr)
				c.logger.Debug("HINT: Check your rclone configuration with: rclone config show %s", c.remote)
			case remoteErrorPath:
				c.logger.Debug("Cloud remote path %s is not accessible: %v", c.remoteLabel(), rcErr)
				c.logger.Debug("HINT: Verify CLOUD_REMOTE_PATH or create the path using: rclone mkdir %s", c.remoteLabel())
			case remoteErrorNetwork:
				c.logger.Debug("Cloud remote %s is not reachable: %v", c.remoteLabel(), rcErr)
				c.logger.Debug("HINT: Check network connection, DNS and firewall rules")
			default:
				c.logger.Debug("Cloud remote %s is not accessible: %v", c.remoteLabel(), rcErr)
				c.logger.Debug("HINT: Check your rclone configuration and network connectivity")
			}
		} else {
			c.logger.Debug("Cloud remote %s is not accessible: %v", c.remoteLabel(), err)
			c.logger.Debug("HINT: Check your rclone configuration with: rclone config show %s", c.remote)
		}
		c.logger.Debug("Cloud backup will be skipped")
		// A dry run found the backup directory missing and created nothing; a check that
		// timed out stays a timeout.
		var missingErr *DirectoryMissingError
		if errors.As(err, &missingErr) && (rcErr == nil || rcErr.kind != remoteErrorTimeout) {
			c.logger.Info("  Directory: missing, not created in dry run")
		} else {
			c.logger.Info("  %s", capitalizeFirst(ErrorCause(err)))
		}

		return nil, &StorageError{
			Location:    LocationCloud,
			Operation:   "check_remote",
			Path:        c.remoteLabel(),
			Err:         fmt.Errorf("remote not accessible: %w", err),
			IsCritical:  false,
			Recoverable: true,
		}
	}

	c.logger.Debug("Cloud remote %s is accessible (write test only=%v)", c.remoteLabel(), c.writeTestOnly)
	switch {
	case c.notChecked:
		c.logger.Info("  Listing not permitted, write test skipped in dry run")
	case c.writeTestOnly:
		c.logger.Info("  Accessible by write test only, listing not permitted")
	default:
		c.logger.Info("  Accessible")
	}
	logging.DebugStep(c.logger, "cloud detect filesystem", "remote accessible")

	if c.localDir != "" {
		return c.localFilesystemInfo(ctx), nil
	}

	// Return minimal filesystem info (cloud doesn't have a real filesystem type)
	return &FilesystemInfo{
		Path:              c.remoteLabel(),
		Type:              FilesystemType("rclone-" + c.backendLabel()),
		SupportsOwnership: false,
		IsNetworkFS:       true,
		MountPoint:        c.remoteLabel(),
		Device:            "cloud",
	}, nil
}

// hasRclone checks if rclone command is available
func (c *CloudStorage) hasRclone() bool {
	lookPath := c.lookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	_, err := lookPath("rclone")
	return err == nil
}

type remoteErrorKind string

const (
	remoteErrorTimeout remoteErrorKind = "timeout"
	remoteErrorAuth    remoteErrorKind = "auth"
	remoteErrorPath    remoteErrorKind = "path"
	remoteErrorNetwork remoteErrorKind = "network"
	remoteErrorOther   remoteErrorKind = "other"
)

type remoteCheckError struct {
	kind remoteErrorKind
	msg  string
	err  error
	// short is the cause a fact line prints: rclone's last line, or the timeout.
	short string
}

func (e *remoteCheckError) Error() string {
	if e == nil {
		return ""
	}
	if e.err != nil {
		return fmt.Sprintf("%s: %v", e.msg, e.err)
	}
	return e.msg
}

func (e *remoteCheckError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// checkRemoteAccessible checks if the rclone remote is accessible
// Uses RCLONE_TIMEOUT_CONNECTION (short timeout for connection check)
func (c *CloudStorage) checkRemoteAccessible(ctx context.Context) error {
	// Create a context with connection timeout for the whole check
	timeoutSeconds := c.config.RcloneTimeoutConnection
	if timeoutSeconds <= 0 {
		timeoutSeconds = 30
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	defer cancel()

	const maxAttempts = 3

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if timeoutCtx.Err() != nil {
			break
		}

		err := c.checkRemoteOnce(timeoutCtx)
		if err == nil {
			return nil
		}

		lastErr = err

		if err := ctx.Err(); err != nil {
			return err
		}

		// If the context timed out, wrap as timeout error
		if timeoutCtx.Err() == context.DeadlineExceeded {
			return &remoteCheckError{
				kind:  remoteErrorTimeout,
				msg:   fmt.Sprintf("connection timeout (%ds) - remote did not respond in time", timeoutSeconds),
				err:   err,
				short: fmt.Sprintf("timed out after %ds", timeoutSeconds),
			}
		}

		if attempt < maxAttempts {
			// Keep retry delays bounded and avoid shift/multiplication overflow.
			waitTime := cloudRetryBackoff(attempt)
			c.logger.Debug("Cloud remote check attempt %d/%d failed: %v (retrying in %v)",
				attempt, maxAttempts, err, waitTime)
			if err := c.callWaitForRetry(timeoutCtx, waitTime); err != nil {
				if parentErr := ctx.Err(); parentErr != nil {
					return parentErr
				}
				if errors.Is(err, context.DeadlineExceeded) {
					return &remoteCheckError{
						kind:  remoteErrorTimeout,
						msg:   fmt.Sprintf("connection timeout (%ds) - remote did not respond in time", timeoutSeconds),
						err:   err,
						short: fmt.Sprintf("timed out after %ds", timeoutSeconds),
					}
				}
				return err
			}
		}
	}

	if lastErr == nil {
		return &remoteCheckError{
			kind: remoteErrorOther,
			msg:  "cloud remote check failed for unknown reasons",
			err:  nil,
		}
	}

	return lastErr
}

func (c *CloudStorage) checkRemoteOnce(ctx context.Context) error {
	remoteRoot := c.remoteRoot()
	if strings.TrimSpace(remoteRoot) == ":" {
		return &remoteCheckError{
			kind: remoteErrorOther,
			msg:  "rclone remote name is empty",
			err:  nil,
		}
	}

	remoteBase := c.remoteBase()

	// A dry run is read-only on the remote: it always checks by listing, and never
	// writes there (no mkdir, no write test).
	dryRun := c.config.DryRun

	// If user explicitly enabled write healthcheck, skip list check entirely
	if c.config.CloudWriteHealthCheck && !dryRun {
		c.logger.Debug("CLOUD_WRITE_HEALTHCHECK=true, using write test only")
		return c.tryWriteTest(ctx)
	}
	if c.config.CloudWriteHealthCheck {
		c.logger.Debug("DRY RUN: CLOUD_WRITE_HEALTHCHECK=true ignored, checking by listing (no write test)")
	}

	// PHASE 1: Try list-based check (default, faster)
	listErr := c.tryListCheck(ctx, remoteRoot, remoteBase)
	if listErr == nil {
		return nil // Success via list check
	}

	// PHASE 2: Analyze error to determine if fallback is appropriate
	var rcErr *remoteCheckError
	if !errors.As(listErr, &rcErr) {
		return listErr // Unknown error type, can't fallback
	}

	if dryRun && rcErr.kind == remoteErrorAuth && !strings.Contains(rcErr.msg, "write check") {
		// Only a write test could check this remote, and a dry run writes nothing.
		c.logger.Debug("DRY RUN: listing not permitted, write test skipped: %v", rcErr)
		c.notChecked = true
		return nil
	}

	if !c.shouldFallbackToWriteTest(rcErr, ctx) {
		return listErr // Error type doesn't benefit from fallback
	}

	// PHASE 3: Attempt write test fallback
	c.logger.Debug("List check failed with permission issue, attempting write test fallback...")
	writeErr := c.tryWriteTest(ctx)
	if writeErr == nil {
		c.logger.Debug("Cloud Storage: listing - remote reachable by write test only, list permissions unavailable")
		c.writeTestOnly = true
		c.logger.Debug("HINT: Consider setting CLOUD_WRITE_HEALTHCHECK=true for faster connectivity checks")
		return nil // Success via fallback
	}

	// PHASE 4: Both methods failed - return original list error
	c.logger.Debug("Write test fallback also failed: %v", writeErr)
	return listErr
}

// tryListCheck performs list-based connectivity check using rclone lsf
func (c *CloudStorage) tryListCheck(ctx context.Context, remoteRoot, remoteBase string) error {
	// Step 1: check remote root (remote:)
	argsRoot := c.buildRcloneArgs("lsf")
	argsRoot = append(argsRoot, remoteRoot, "--max-depth", "1")
	c.logger.Debug("Running (remote root check): %s", strings.Join(argsRoot, " "))

	output, err := c.exec(ctx, argsRoot[0], argsRoot[1:]...)
	if err != nil {
		return classifyRemoteError("remote", remoteRoot, err, output.transcript())
	}

	// Step 2: check specific path (remote:path) if configured
	if remoteBase != remoteRoot {
		// Ensure backup path exists (mkdir is idempotent). A local directory was
		// already created by DetectFilesystem (ensureLocalDir); a dry run creates
		// nothing on the remote.
		if c.localDir == "" && !c.config.DryRun {
			argsMkdir := c.buildRcloneArgs("mkdir")
			argsMkdir = append(argsMkdir, remoteBase)
			c.logger.Debug("Running (remote path ensure): %s", strings.Join(argsMkdir, " "))

			output, err = c.exec(ctx, argsMkdir[0], argsMkdir[1:]...)
			if err != nil {
				return classifyRemoteError("path", remoteBase, err, output.transcript())
			}
		}

		// Verify backup path accessibility with a listing
		argsPath := c.buildRcloneArgs("lsf")
		argsPath = append(argsPath, remoteBase, "--max-depth", "1")
		c.logger.Debug("Running (remote path check): %s", strings.Join(argsPath, " "))

		output, err = c.exec(ctx, argsPath[0], argsPath[1:]...)
		if err != nil {
			checkErr := classifyRemoteError("path", remoteBase, err, output.transcript())
			var rcErr *remoteCheckError
			if c.config.DryRun && c.localDir == "" && errors.As(checkErr, &rcErr) && rcErr.kind == remoteErrorPath {
				// The backup directory does not exist and a dry run does not create it.
				c.logger.Debug("DRY RUN: %s is missing and is not created: %v", remoteBase, checkErr)
				return &DirectoryMissingError{Path: remoteBase}
			}
			return checkErr
		}
	}

	return nil
}

// tryWriteTest performs write-based connectivity check using rclone touch/deletefile
func (c *CloudStorage) tryWriteTest(ctx context.Context) error {
	testName := fmt.Sprintf(".pbs-backup-healthcheck-%d", time.Now().UnixNano())
	testRemote := c.remotePathFor(testName)

	// Try to create the test file
	argsTouch := c.buildRcloneArgs("touch")
	argsTouch = append(argsTouch, testRemote)
	c.logger.Debug("Running (remote write test): %s", strings.Join(argsTouch, " "))
	output, err := c.exec(ctx, argsTouch[0], argsTouch[1:]...)
	if err != nil {
		return classifyRemoteError("write", testRemote, err, output.transcript())
	}

	// Try to delete the test file (cleanup)
	// Don't fail the check if cleanup fails - write succeeded which is what matters
	argsDelete := c.buildRcloneArgs("deletefile")
	argsDelete = append(argsDelete, testRemote)
	c.logger.Debug("Running (remote write cleanup): %s", strings.Join(argsDelete, " "))
	_, err = c.exec(ctx, argsDelete[0], argsDelete[1:]...)
	if err != nil {
		c.logger.Debug("write test file cleanup failed (may lack delete permissions): %v", err)
		// Don't return error - write succeeded which confirms write access
	}

	return nil
}

// shouldFallbackToWriteTest determines if automatic fallback to write test is appropriate
func (c *CloudStorage) shouldFallbackToWriteTest(err *remoteCheckError, ctx context.Context) bool {
	// Only fallback for authentication/permission errors
	if err.kind != remoteErrorAuth {
		return false
	}

	// Don't fallback if the error is from write test itself (prevent infinite loop)
	if strings.Contains(err.msg, "write check") || strings.Contains(err.msg, "cleanup check") {
		return false
	}

	// Check if there's enough time left in the context for fallback
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining < 5*time.Second {
			c.logger.Debug("Skipping fallback: insufficient time remaining (%v)", remaining)
			return false
		}
	}

	return true
}

func classifyRemoteError(stage, target string, err error, output []byte) error {
	text := strings.ToLower(strings.TrimSpace(string(output)))
	kind := detectRemoteErrorKind(text)

	// Clean rclone output to avoid "ERROR :" patterns confusing the log parser
	cleanOutput := cleanRcloneOutput(string(output))

	msg := fmt.Sprintf("Cloud storage error: rclone %s check failed for %s", stage, target)
	if cleanOutput != "" {
		msg = fmt.Sprintf("%s - %s", msg, cleanOutput) // Use " - " instead of ":" to avoid log parser issues
	}

	return &remoteCheckError{
		kind:  kind,
		msg:   msg,
		err:   err,
		short: rcloneCause(string(output), err),
	}
}

func detectRemoteErrorKind(text string) remoteErrorKind {
	// Try to classify based on typical rclone/network messages
	switch {
	case containsAny(text,
		"directory not found",
		"file not found",
		"couldn't find root",
		"path not found"):
		return remoteErrorPath
	case containsAny(text,
		"failed to create file system",
		"couldn't find configuration section",
		"not found in config file",
		"error reading section",
		"401 unauthorized",
		"403 forbidden",
		"access denied",
		"permission denied"):
		return remoteErrorAuth
	case containsAny(text,
		"dial tcp",
		"connection refused",
		"network is unreachable",
		"host is down",
		"no such host"):
		return remoteErrorNetwork
	default:
		return remoteErrorOther
	}
}

func containsAny(text string, substrings ...string) bool {
	for _, s := range substrings {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}

// cleanRcloneOutput removes timestamps and "ERROR :" prefixes from rclone output
// to produce cleaner error messages for logging and email notifications.
// Example: "2025/01/11 10:00:00 ERROR : remote:path: directory not found"
// becomes: "directory not found"
func cleanRcloneOutput(output string) string {
	output = strings.TrimSpace(output)
	if output == "" {
		return ""
	}

	// Remove rclone timestamp and ERROR prefix pattern: "YYYY/MM/DD HH:MM:SS ERROR : path: "
	if idx := strings.Index(output, "ERROR : "); idx != -1 {
		output = output[idx+8:] // Skip "ERROR : "
		// Skip the path part (until next ": ")
		if idx2 := strings.Index(output, ": "); idx2 != -1 {
			output = output[idx2+2:]
		}
	}

	return strings.TrimSpace(output)
}

// Store uploads a backup file to cloud storage using rclone
func (c *CloudStorage) Store(ctx context.Context, backupFile string, metadata *types.BackupMetadata) (err error) {
	done := logging.DebugStart(c.logger, "cloud store", "file=%s", filepath.Base(backupFile))
	defer func() { done(err) }()
	c.thisRunArchive = filepath.Base(backupFile)
	c.logger.Debug("Cloud storage: preparing to upload %s", filepath.Base(backupFile))
	// Check context
	if err := ctx.Err(); err != nil {
		c.logger.Debug("Cloud storage: store aborted due to context cancellation")
		return err
	}

	issues := &storeIssueRecorder{}
	c.storeIssues, c.activeStore = issues, issues
	defer func() { c.activeStore = nil }()

	// Verify source file exists. Bound the stat with FS_IO_TIMEOUT: this runs
	// before uploadCtx/rclone, so a dead/stale BACKUP_PATH mount must not wedge
	// Store in an uninterruptible (D-state) syscall here.
	stat, err := safefs.Stat(ctx, backupFile, c.fsIoTimeout())
	if err != nil {
		// This stat is bounded against a dead/stale BACKUP_PATH mount, so a failure
		// here is as likely to be a timeout as a missing file, and the error names
		// the path either way. Calling it "not found" told the operator the archive
		// was gone when the mount was simply not answering.
		c.logger.Debug("Cloud Storage: upload - failed to read the backup: %v", err)
		c.logger.Info("  Source file not accessible: %s", safefs.SystemErrorText(err))
		return &StorageError{
			Location:    LocationCloud,
			Operation:   "store",
			Path:        backupFile,
			Err:         fmt.Errorf("source file could not be read: %w", err),
			IsCritical:  false,
			Recoverable: false,
		}
	}

	primaryFile := backupFile
	primaryStat := stat
	if c.config.BundleAssociatedFiles {
		// When bundling is enabled, callers may pass either the raw archive path
		// or the bundle path itself. Only switch to the bundle when a distinct
		// canonical bundle exists alongside the raw archive.
		bundleFile := bundlePathFor(backupFile)
		if bundleFile != backupFile {
			bundleStat, err := safefs.Stat(ctx, bundleFile, c.fsIoTimeout())
			if err == nil {
				primaryFile = bundleFile
				primaryStat = bundleStat
			} else if !errors.Is(err, os.ErrNotExist) {
				// primaryFile stays on the raw archive, so the upload below carries the
				// standalone file. Saying only that the stat failed left the operator to
				// work that out from the next line's filename.
				c.logger.Debug("Cloud Storage: upload - bundle unreadable, sending the standalone archive: %v", err)
				c.logger.Info("  Bundle unreadable: %s", safefs.SystemErrorText(err))
				issues.add(StoreIssueBundleNotSent)
			}
		}
	}

	// Like the Secondary at step [6]: the local directory is (re)created before the copy.
	if c.localDir != "" {
		if err := c.ensureLocalDir(ctx); err != nil {
			return &StorageError{
				Location:    LocationCloud,
				Operation:   "store",
				Path:        c.localDir,
				Err:         err,
				IsCritical:  false,
				Recoverable: true,
			}
		}
	}

	filename := filepath.Base(primaryFile)
	remoteFile := c.remotePathFor(filename)
	// The run is about to write this archive and its manifest: what an earlier read
	// cached about it is no longer the remote's.
	c.forgetOwners(filename, filepath.Base(backupFile))
	logging.DebugStep(c.logger, "cloud store", "source size=%s remote=%s", utils.FormatBytes(primaryStat.Size()), c.remoteLabel())

	c.logger.Debug("Uploading backup to cloud storage: %s (%s) -> %s (timeout: %ds)",
		filename,
		utils.FormatBytes(primaryStat.Size()),
		c.remoteLabel(),
		c.config.RcloneTimeoutOperation)
	c.logger.Debug("Cloud storage: upload retries=%d threads=%d bwlimit=%s",
		c.config.RcloneRetries, c.config.RcloneTransfers, c.config.RcloneBandwidthLimit)

	// Do NOT pre-bound all tasks under one shared RcloneTimeoutOperation budget: that
	// let a slow copy consume the budget and starve the post-upload verify, failing a
	// good object (F08-03). Each runUploadTask now owns an independent copy budget AND
	// a fresh verify budget derived from the raw run ctx. The run ctx still bounds
	// shutdown (cancel-only), and RcloneTimeoutOperation=0 stays unbounded per task.
	uploadCtx := ctx

	tasks := make([]uploadTask, 0, 4)
	tasks = append(tasks, uploadTask{
		local:  primaryFile,
		remote: remoteFile,
		verify: true,
	})
	if !c.config.BundleAssociatedFiles {
		associatedFiles := []string{
			backupFile + ".sha256",
			// .manifest.json is the authoritative metadata; upload it so a raw cloud
			// backup stays discoverable even if the legacy .metadata alias (written
			// best-effort) is missing (PS-BH-002).
			backupFile + ".manifest.json",
			backupFile + ".metadata",
			backupFile + ".metadata.sha256",
		}

		for _, srcFile := range associatedFiles {
			fi, err := safefs.Lstat(ctx, srcFile, c.fsIoTimeout())
			if err == nil && !fi.Mode().IsRegular() {
				// BACKUP_PATH may be on a share another host writes: a sidecar replaced by a
				// symlink is not uploaded in the place of the sidecar.
				c.logger.Debug("Cloud Storage: upload - skipping sidecar %s: not a regular file", filepath.Base(srcFile))
				continue
			}
			if err != nil {
				// A dead mount must not wedge the store, so a timeout still skips the sidecar,
				// but a TIMEOUT is not a MISSING file: surface it so a silently-dropped sidecar
				// is visible instead of looking absent (F08-08).
				if sidecarStatWarrantsWarning(err) {
					// The error names the file and says it timed out, so the line says
					// neither again. "skipping" is the whole point: the sidecar does not
					// go up.
					c.logger.Debug("Cloud Storage: upload - skipping sidecar: %v", err)
					c.logger.Info("  Sidecar skipped: %s unreadable after %s", filepath.Base(srcFile), safefs.WholeSeconds(statTimeout(err, c.fsIoTimeout())))
					issues.add(StoreIssueSidecarNotSaved)
				}
				continue // Skip if missing or unreachable
			}

			tasks = append(tasks, uploadTask{
				local:  srcFile,
				remote: c.remotePathFor(filepath.Base(srcFile)),
				verify: c.parallelVerify,
			})
		}
	}

	logging.DebugStep(c.logger, "cloud store", "upload tasks=%d mode=%s", len(tasks), c.uploadMode)
	primaryFailed, err := c.uploadTasks(uploadCtx, tasks)
	if err != nil {
		op := "upload_associated"
		target := "associated files"
		if primaryFailed {
			op = "upload"
			target = "primary backup"
			c.logger.Debug("Cloud Storage: upload - backup not saved to %s", c.remoteLabel())
		}
		// The fact line carries the short cause; the caller closes the block with the
		// outcome, and the full chain stays in DEBUG.
		c.logger.Debug("Cloud Storage: upload - failed to send the %s: %v", target, err)
		var verifyErr *verificationError
		switch {
		case primaryFailed && errors.As(err, &verifyErr):
			// The copy went through; what failed is the check of it.
			c.logger.Info("  Verification failed: %s", ErrorCause(verifyErr.err))
		case primaryFailed && AttemptsReported(err):
			// The attempt lines above carry the cause; the outcome follows them directly.
		case primaryFailed:
			c.logger.Info("  Upload failed: %s", uploadPrimaryCause(err))
		default:
			c.logger.Info("  Sidecar failed: %s", uploadFailureFact(err))
		}
		if !primaryFailed && c.localDir != "" {
			// The archive is in the local directory: like the Secondary, the sidecar
			// failure comes first, then owner and mode of what was copied.
			issues.add(StoreIssueSidecarNotSaved)
			c.setLocalPermissions(ctx, backupFile, remoteFile, issues)
		}
		if primaryFailed && !errors.As(err, &verifyErr) && c.localDir == "" {
			c.removeFailedUpload(ctx, filename, remoteFile)
		}
		return &StorageError{
			Location:     LocationCloud,
			Operation:    op,
			Path:         backupFile,
			Err:          err,
			IsCritical:   false,
			Recoverable:  true,
			PrimarySaved: !primaryFailed,
		}
	}

	c.logger.Debug("Cloud storage: upload and verification completed for %s", filename)
	c.logger.Debug("✓ Cloud Storage: File uploaded")
	c.setLocalPermissions(ctx, backupFile, remoteFile, issues)

	if count := c.countBackups(ctx); count >= 0 {
		c.logger.Debug("Cloud storage: current backups detected after upload: %d", count)
	} else {
		c.logger.Debug("Cloud storage: unable to count backups after upload (see previous log for details)")
	}

	return nil
}

// removeFailedUpload deletes what a failed copy of the primary left at its final name.
// rclone before 1.63 (the Debian package on PVE 8 and 9) writes local, sftp, ftp and
// pcloud uploads in place, so a copy stopped midway leaves a truncated object there;
// the listing counts every bundle as verified, and retention would keep it and delete
// a good backup in its place. rclone 1.63 and later write to "<name>.<hash>.partial"
// and remove it on SIGTERM, so there is usually nothing to delete. A copy that went
// through and failed only its verification keeps its object: it may be good. Only a
// real remote needs this: with CLOUD_REMOTE a local directory the upload writes a temp
// and renames it, so a failed copy leaves nothing at the final name, and a file already
// there is not this copy's to delete. The run ctx may be the one that stopped the
// copy, so the delete is bounded by RCLONE_TIMEOUT_CONNECTION instead.
func (c *CloudStorage) removeFailedUpload(ctx context.Context, filename, remoteFile string) {
	timeoutSeconds := c.config.RcloneTimeoutConnection
	if timeoutSeconds <= 0 {
		timeoutSeconds = 30
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(timeoutSeconds)*time.Second)
	defer cancel()

	args := c.buildRcloneArgs("deletefile")
	args = append(args, remoteFile)
	// Not the argv: RCLONE_FLAGS may carry secrets.
	c.logger.Debug("Cloud Storage: upload - deleting what the failed copy left at %s", filename)
	output, err := c.exec(ctx, args[0], args[1:]...)
	if err != nil {
		msg := strings.TrimSpace(string(output.transcript()))
		if isRcloneObjectNotFound(msg) {
			c.logger.Debug("Cloud Storage: upload - the failed copy left nothing at %s", filename)
			return
		}
		c.logger.Debug("Cloud Storage: upload - could not delete what the failed copy left at %s: %s", filename, rcloneFailureDetail(msg, err))
		return
	}
	c.logger.Debug("Cloud Storage: upload - deleted what the failed copy left at %s", filename)
	c.removeRemoteSnapshotEntry(filename)
}

// statTimeout is the duration a timed-out stat waited, for the fact line: the one the
// error carries, the configured bound otherwise.
func statTimeout(err error, fallback time.Duration) time.Duration {
	var te *safefs.TimeoutError
	if errors.As(err, &te) && te != nil && te.Timeout > 0 {
		return te.Timeout
	}
	return fallback
}

// uploadPrimaryCause is the short cause of the failed primary upload. The file is not
// repeated: the block is about that one archive.
func uploadPrimaryCause(err error) string {
	var taskErr *uploadTaskError
	if errors.As(err, &taskErr) && taskErr != nil {
		return ErrorCause(taskErr.err)
	}
	return ErrorCause(err)
}

// uploadFailureFact renders a failed upload task as "<file>: <short cause>".
func uploadFailureFact(err error) string {
	var taskErr *uploadTaskError
	if errors.As(err, &taskErr) && taskErr != nil {
		return taskErr.file + ": " + ErrorCause(taskErr.err)
	}
	return ErrorCause(err)
}

// LastStoreIssues implements StoreReporter.
func (c *CloudStorage) LastStoreIssues() []StoreIssue {
	return c.storeIssues.list()
}

// sidecarStatWarrantsWarning reports whether a Stat error on an associated (sidecar) file
// should be surfaced as a warning rather than silently skipped. A stalled-mount TIMEOUT is
// warned (a silently dropped sidecar would otherwise look merely absent); a genuinely missing
// file (os.ErrNotExist) or any other error stays a silent skip (F08-08).
func sidecarStatWarrantsWarning(err error) bool {
	return errors.Is(err, safefs.ErrTimeout)
}

func (c *CloudStorage) countBackups(ctx context.Context) int {
	backups, err := c.List(ctx)
	if err != nil {
		c.logger.Debug("Cloud storage: failed to list backups for recount: %v", err)
		return -1
	}
	return len(backups)
}

// uploadWithRetry uploads a file with automatic retry on failure
func (c *CloudStorage) uploadWithRetry(ctx context.Context, localFile, remoteFile string) error {
	var lastErr error

	// Guarantee at least one upload attempt. RCLONE_RETRIES is read with a default
	// of 3 but never clamped, so a misconfigured RCLONE_RETRIES<=0 would otherwise
	// skip the loop entirely, never call rclone, and return a bogus
	// "upload failed after 0 attempts: <nil>" while silently uploading nothing.
	retries := max(c.config.RcloneRetries, 1)

	attemptsMade := 0
	// reported marks a failure that comes after at least one "  Attempt <i>/<n>
	// failed" fact: every attempt failed, the operation timeout ended them, or the run
	// was cancelled during the backoff. The caller then prints no cause of its own.
	reported := func(err error) error {
		if retries > 1 && attemptsMade > 0 {
			c.logger.Debug("Cloud Storage: upload - %d of %d attempts ran and failed for %s: %v",
				attemptsMade, retries, filepath.Base(localFile), err)
			return &attemptsReportedError{err: err}
		}
		return err
	}
	for attempt := 1; attempt <= retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return reported(err)
		}

		if attempt > 1 {
			c.logger.Debug("Upload retry attempt %d/%d for %s",
				attempt,
				retries,
				filepath.Base(localFile))
		}

		attemptsMade++
		err := c.rcloneCopy(ctx, localFile, remoteFile)
		if err == nil {
			return nil
		}

		lastErr = err

		// Check if error is due to timeout
		// A failed attempt is a fact under "Storing backup..." (or the log copy), never
		// a WARNING: an attempt that fails and the next one that succeeds leave the
		// backup saved, and the outcome line says so. With a single attempt the
		// "Upload failed" fact carries the cause; with several, the attempt lines do.
		if ctx.Err() == context.DeadlineExceeded {
			c.logger.Debug("Cloud Storage: upload - attempt %d/%d failed, operation timeout (%ds exceeded): %v",
				attempt,
				retries,
				c.config.RcloneTimeoutOperation, err)
			if retries > 1 {
				c.logger.Info("  Attempt %d/%d failed: timed out after %ds", attempt, retries, c.config.RcloneTimeoutOperation)
			}
		} else {
			c.logger.Debug("Cloud Storage: upload - attempt %d/%d failed: %v",
				attempt,
				retries,
				err)
			if retries > 1 {
				c.logger.Info("  Attempt %d/%d failed: %s", attempt, retries, ErrorCause(err))
			}
		}

		// Don't retry if we've run out of time
		if ctx.Err() != nil {
			break
		}

		// Keep retry delays bounded and avoid shift/multiplication overflow.
		if attempt < retries {
			waitTime := cloudRetryBackoff(attempt)
			c.logger.Debug("Waiting %v before retry...", waitTime)
			if err := c.callWaitForRetry(ctx, waitTime); err != nil {
				return reported(err)
			}
		}
	}

	var failed error
	if ctx.Err() == context.DeadlineExceeded {
		// The text is what the error has always said; the fact line shows the short
		// cause ("  Upload failed: timed out after 300s", "  Copy failed: ...").
		short := "timed out"
		if c.config.RcloneTimeoutOperation > 0 {
			short = fmt.Sprintf("timed out after %ds", c.config.RcloneTimeoutOperation)
		}
		failed = &rcloneCommandError{
			msg: fmt.Sprintf("upload failed: operation timeout (%ds exceeded) after %d attempts",
				c.config.RcloneTimeoutOperation,
				attemptsMade),
			short: short,
		}
	} else {
		failed = fmt.Errorf("upload failed after %d attempts: %w",
			attemptsMade,
			lastErr)
	}
	return reported(failed)
}

// attemptsReportedError is an upload whose attempts that ran all failed and were each
// printed as an "  Attempt <i>/<n> failed" fact. Its text is the error it wraps,
// unchanged.
type attemptsReportedError struct {
	err error
}

func (e *attemptsReportedError) Error() string { return e.err.Error() }

func (e *attemptsReportedError) Unwrap() error { return e.err }

// AttemptsReported reports whether err is an upload whose failed attempts are already
// on screen, one "  Attempt <i>/<n> failed" fact each (RCLONE_RETRIES > 1): all of them
// failed, or the operation timeout or a cancelled run ended them early. The caller then
// closes the block with its outcome and no "failed" fact: the cause is on the attempt
// lines. With a single attempt there is no attempt line, and the caller's fact carries
// the cause.
func AttemptsReported(err error) bool {
	var reported *attemptsReportedError
	return errors.As(err, &reported)
}

type uploadTask struct {
	local  string
	remote string
	verify bool
}

func (c *CloudStorage) uploadTasks(ctx context.Context, tasks []uploadTask) (bool, error) {
	if len(tasks) == 0 {
		return false, nil
	}

	first := tasks[0]
	if err := c.runUploadTask(ctx, first); err != nil {
		return true, c.wrapUploadError(first.local, err)
	}

	remaining := tasks[1:]
	if len(remaining) == 0 {
		return false, nil
	}

	if !c.shouldUseParallelUpload() {
		return c.uploadTasksSequential(ctx, remaining)
	}

	return c.uploadTasksParallel(ctx, remaining)
}

func (c *CloudStorage) shouldUseParallelUpload() bool {
	return c.uploadMode == cloudUploadModeParallel && c.parallelJobs > 1
}

func (c *CloudStorage) runUploadTask(parentCtx context.Context, task uploadTask) error {
	// Copy gets its own budget. Guard >0 so RCLONE_TIMEOUT_OPERATION=0 stays unbounded
	// rather than collapsing to an already-expired WithTimeout(parentCtx, 0).
	copyCtx := parentCtx
	if c.config.RcloneTimeoutOperation > 0 {
		var cancel context.CancelFunc
		copyCtx, cancel = context.WithTimeout(parentCtx, time.Duration(c.config.RcloneTimeoutOperation)*time.Second)
		defer cancel()
	}

	if err := c.uploadWithRetry(copyCtx, task.local, task.remote); err != nil {
		return err
	}

	if !task.verify {
		return nil
	}

	// Verify gets its OWN fresh budget from parentCtx, a sibling of copyCtx rather than
	// a child of the copy-consumed ctx, so a large/slow copy that used its whole budget
	// cannot starve the verify of a good, fully-uploaded object (F08-03). A verify that
	// still exhausts this fresh budget stays a real failure (no size-only degrade).
	verifyCtx := parentCtx
	if c.config.RcloneTimeoutOperation > 0 {
		var cancel context.CancelFunc
		verifyCtx, cancel = context.WithTimeout(parentCtx, time.Duration(c.config.RcloneTimeoutOperation)*time.Second)
		defer cancel()
	}

	ok, err := c.VerifyUpload(verifyCtx, task.local, task.remote)
	if err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("verification failed")
		}
		return &verificationError{err: err}
	}

	return nil
}

// verificationError is a copy that succeeded and whose verification failed (size or
// checksum mismatch, verify error). Its text is the error it wraps, unchanged; the
// primary upload shows it as "  Verification failed: <cause>".
type verificationError struct {
	err error
}

func (e *verificationError) Error() string { return e.err.Error() }

func (e *verificationError) Unwrap() error { return e.err }

// VerificationFailed reports whether err is a copy that succeeded and whose
// verification failed: the caller shows "  Verification failed: <cause>".
func VerificationFailed(err error) bool {
	var verifyErr *verificationError
	return errors.As(err, &verifyErr)
}

func (c *CloudStorage) uploadTasksSequential(ctx context.Context, tasks []uploadTask) (bool, error) {
	for _, task := range tasks {
		if err := c.runUploadTask(ctx, task); err != nil {
			return false, c.wrapUploadError(task.local, err)
		}
	}
	return false, nil
}

func (c *CloudStorage) uploadTasksParallel(ctx context.Context, tasks []uploadTask) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, len(tasks))
	var wg sync.WaitGroup
	sem := make(chan struct{}, c.parallelJobs)

	for _, task := range tasks {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()

			if err := c.runUploadTask(ctx, task); err != nil {
				select {
				case errCh <- c.wrapUploadError(task.local, err):
				default:
				}
				cancel()
			}
		})
	}

	wg.Wait()
	close(errCh)
	if err, ok := <-errCh; ok {
		return false, err
	}
	return false, nil
}

func (c *CloudStorage) wrapUploadError(localPath string, err error) error {
	return &uploadTaskError{file: filepath.Base(localPath), err: err}
}

// uploadTaskError is a failed upload task: the file it was sending and why. Its text
// is "<file>: <cause>", what wrapUploadError has always returned.
type uploadTaskError struct {
	file string
	err  error
}

func (e *uploadTaskError) Error() string { return e.file + ": " + e.err.Error() }

func (e *uploadTaskError) Unwrap() error { return e.err }

// UploadToRemotePath uploads an arbitrary file to the provided remote path using
// the same retry and verification logic used for backups.
func (c *CloudStorage) UploadToRemotePath(ctx context.Context, localFile, remoteFile string, verify bool) error {
	// Like Store, the verify path reports a checksum it could not compute as a fact
	// and an issue (LastStoreIssues) instead of a WARNING of its own: the log copy at
	// step [8] closes with "Log copied to cloud, checksum not verified".
	issues := &storeIssueRecorder{}
	c.storeIssues, c.activeStore = issues, issues
	defer func() { c.activeStore = nil }()
	// Copy and verify each get an INDEPENDENT RcloneTimeoutOperation budget derived
	// from the run ctx (cancel-only, no deadline: the cloud log dispatch passes it), so
	// a stalled rclone or dead mount cannot hang shutdown AND a slow copy cannot starve
	// the verify of a good object (F08-03). Guarded >0 to avoid an already-expired
	// WithTimeout(ctx, 0); RCLONE_TIMEOUT_OPERATION=0 stays unbounded.
	copyCtx := ctx
	if c.config.RcloneTimeoutOperation > 0 {
		var cancel context.CancelFunc
		copyCtx, cancel = context.WithTimeout(ctx, time.Duration(c.config.RcloneTimeoutOperation)*time.Second)
		defer cancel()
	}
	if err := c.uploadWithRetry(copyCtx, localFile, remoteFile); err != nil {
		return err
	}
	if !verify {
		return nil
	}
	verifyCtx := ctx
	if c.config.RcloneTimeoutOperation > 0 {
		var cancel context.CancelFunc
		verifyCtx, cancel = context.WithTimeout(ctx, time.Duration(c.config.RcloneTimeoutOperation)*time.Second)
		defer cancel()
	}
	if ok, err := c.VerifyUpload(verifyCtx, localFile, remoteFile); err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("verification failed")
		}
		return &verificationError{err: err}
	}
	return nil
}

// buildRcloneUploadArgs assembles the argv for the headless rclone copy of a
// single file (subcommand, configured flags, source and destination). proxsave
// rclone runs are always headless (daemon/cron, no TTY), so --progress/--stats
// are deliberately omitted: they yield nothing useful and accumulate stats
// output in memory over multi-hour uploads that then bloats the error messages
// built from the captured output.
func (c *CloudStorage) buildRcloneUploadArgs(localFile, remoteFile string) []string {
	return c.buildRcloneUploadArgsWith(localFile, remoteFile, nil)
}

// buildRcloneUploadArgsWith is buildRcloneUploadArgs with last, flags that come after
// everything configured, so that they win.
func (c *CloudStorage) buildRcloneUploadArgsWith(localFile, remoteFile string, last []string) []string {
	args := c.buildRcloneArgs("copyto")

	// Add bandwidth limit if configured
	if c.config.RcloneBandwidthLimit != "" {
		args = append(args, "--bwlimit", c.config.RcloneBandwidthLimit)
	}

	// Add parallel transfers
	if c.config.RcloneTransfers > 0 {
		args = append(args, "--transfers", fmt.Sprintf("%d", c.config.RcloneTransfers))
	}

	args = append(args, last...)

	// Add source and destination
	args = append(args, localFile, remoteFile)

	return args
}

// truncateRcloneOutput bounds captured rclone output to its last maxTail bytes
// before it is folded into an error message, so a long headless upload cannot
// carry a multi-megabyte blob into the returned error.
func truncateRcloneOutput(out []byte) []byte {
	const maxTail = 4 << 10
	if len(out) <= maxTail {
		return out
	}
	return append([]byte("...(truncated)...\n"), out[len(out)-maxTail:]...)
}

// localUploadFlags go after RCLONE_FLAGS in the local form, so they win. rclone 1.60.1
// retries a failed transfer under the same name and writes through a symlink the share's
// writer plants there; with one attempt every retry is ProxSave's own, under a new random
// name. rclone would also set the time by name, so ProxSave does it through a descriptor.
var localUploadFlags = []string{"--retries", "1", "--low-level-retries", "1", "--local-no-set-modtime"}

// localUploadFlagsFor adds --metadata=false when flags (RCLONE_FLAGS) turn metadata on:
// rclone would set mode, owner and time by name. Only then, because the flag does not exist
// before rclone 1.59.
func localUploadFlagsFor(flags []string) []string {
	for _, f := range flags {
		name, _, _ := strings.Cut(f, "=")
		short := strings.HasPrefix(name, "-") && !strings.HasPrefix(name, "--") && strings.Contains(name, "M")
		if name == "--metadata" || short {
			return append(slices.Clone(localUploadFlags), "--metadata=false")
		}
	}
	return localUploadFlags
}

// uploadChtimes is the seam over safefs.ChtimesHeld.
var uploadChtimes = safefs.ChtimesHeld

// rcloneCopy executes rclone copy command. With CLOUD_REMOTE a local directory every
// upload goes to a random ".tmp-" name in the destination folder (a new name for every
// attempt). Once rclone is done the temp is opened without following links, must be a
// regular file, gets the source's time through the descriptor and is renamed over the
// final name: rclone writes through a symlink planted at the final name, a rename
// replaces it. Right before the rename, while the file is still held open, the name is
// looked at again and must still be the file that was opened (a swap in between is
// refused). The temp is removed when the upload, the check or the rename fails. A real
// remote gets the argv it always got.
func (c *CloudStorage) rcloneCopy(ctx context.Context, localFile, remoteFile string) error {
	if c.localDir == "" || !path.IsAbs(remoteFile) {
		return c.runRcloneCopy(ctx, localFile, remoteFile, remoteFile, nil)
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	temp := path.Join(path.Dir(remoteFile), ".tmp-"+hex.EncodeToString(rnd[:]))
	if err := c.runRcloneCopy(ctx, localFile, temp, remoteFile, localUploadFlagsFor(c.config.RcloneFlags)); err != nil {
		c.removeUploadTemp(ctx, temp)
		return err
	}
	if err := c.sealUploadTemp(ctx, localFile, temp); err != nil {
		c.removeUploadTemp(ctx, temp)
		c.logger.Debug("Cloud Storage: upload - the temp for %s was refused: %v", remoteFile, err)
		return &rcloneCommandError{
			msg:   fmt.Sprintf("rclone copy failed: %v", err),
			short: safefs.SystemErrorText(err),
			err:   err,
		}
	}
	if err := safefs.Rename(ctx, temp, remoteFile, c.uploadLimit()); err != nil {
		c.removeUploadTemp(ctx, temp)
		c.logger.Debug("Cloud Storage: upload - renaming the temp over %s failed: %v", remoteFile, err)
		return &rcloneCommandError{
			msg:   fmt.Sprintf("rclone copy failed: %v", err),
			short: safefs.SystemErrorText(err),
			err:   err,
		}
	}
	return nil
}

// uploadLimit is the time one upload may take (RCLONE_TIMEOUT_OPERATION, 0 = unbounded):
// the limit of everything that follows rclone's run, like the run itself.
func (c *CloudStorage) uploadLimit() time.Duration {
	return time.Duration(c.config.RcloneTimeoutOperation) * time.Second
}

// errReplacedBeforePublish is the cause of a temp whose name no longer names the file that
// was opened and checked: something replaced it before the rename.
var errReplacedBeforePublish = errors.New("replaced before it was published")

// inodeOf is the device and inode of fi for a DEBUG line, 0/0 when the platform has none.
func inodeOf(fi os.FileInfo) (dev, ino uint64) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		return uint64(st.Dev), uint64(st.Ino)
	}
	return 0, 0
}

// requireSealedName looks at the name of the temp once more, right before the rename and
// while sealUploadTemp still holds the file open (on FUSE or CIFS a name can get another
// inode number once nothing holds it), and requires it to still be the file sealUploadTemp
// opened: a regular file (cause "not a regular file") with the same device and inode
// (cause "replaced before it was published"). rcloneCopy removes the name in both refusals.
func (c *CloudStorage) requireSealedName(ctx context.Context, temp string, sealed os.FileInfo) error {
	now, err := safefs.Lstat(ctx, temp, c.uploadLimit())
	if err != nil {
		c.logger.Debug("Cloud Storage: upload - the name of %s could not be checked before the rename: %v", filepath.Base(temp), err)
		return err
	}
	if !now.Mode().IsRegular() {
		c.logger.Debug("Cloud Storage: upload - %s is no longer a regular file before the rename (mode %v)", filepath.Base(temp), now.Mode().Type())
		return &os.PathError{Op: "open", Path: temp, Err: safefs.ErrNotRegular}
	}
	if !os.SameFile(sealed, now) {
		sd, si := inodeOf(sealed)
		nd, ni := inodeOf(now)
		c.logger.Debug("Cloud Storage: upload - %s names inode %d/%d before the rename, the file that was opened is %d/%d",
			filepath.Base(temp), nd, ni, sd, si)
		return errReplacedBeforePublish
	}
	return nil
}

// sealUploadTemp opens the temp that rclone wrote without following a link, requires a
// regular file (cause "not a regular file"), gives it the time of the source through the
// descriptor and, while the file is still held open and right before the rename, checks
// that the name is still that file (requireSealedName). A refused time change is only a
// DEBUG fact. Every step is bounded by the upload's own limit.
func (c *CloudStorage) sealUploadTemp(ctx context.Context, localFile, temp string) error {
	limit := c.uploadLimit()
	f, err := safefs.Run(ctx, "open", temp, limit, func() (*os.File, error) {
		return safefs.OpenRegular(temp, os.O_RDONLY, 0)
	})
	if err != nil {
		return err
	}
	closeHeld := func() {
		_, _ = safefs.Run(ctx, "close", temp, limit, func() (struct{}, error) {
			return struct{}{}, f.Close()
		})
	}
	held, err := safefs.Run(ctx, "fstat", temp, limit, func() (os.FileInfo, error) {
		return f.Stat()
	})
	if err != nil {
		if !safefs.IsAbandoned(err) {
			closeHeld()
		}
		return err
	}
	src, err := safefs.Stat(ctx, localFile, limit)
	if err != nil {
		c.logger.Debug("Cloud Storage: upload - the source time of %s is unknown: %v", filepath.Base(localFile), err)
	} else if _, err := safefs.Run(ctx, "chtimes", temp, limit, func() (struct{}, error) {
		return struct{}{}, uploadChtimes(f, temp, src.ModTime(), src.ModTime())
	}); err != nil {
		c.logger.Debug("Cloud Storage: upload - unable to set the time of %s: %v", temp, err)
		if safefs.IsAbandoned(err) {
			// the worker may still use the descriptor: its finalizer closes it
			return c.requireSealedName(ctx, temp, held)
		}
	}
	nameErr := c.requireSealedName(ctx, temp, held)
	closeHeld()
	return nameErr
}

// removeUploadTemp removes the temp of a local-form upload, best effort and bounded, even
// when the upload's own context is already done.
func (c *CloudStorage) removeUploadTemp(ctx context.Context, temp string) {
	if err := safefs.Remove(context.WithoutCancel(ctx), temp, c.fsIoTimeout()); err != nil && !errors.Is(err, os.ErrNotExist) {
		c.logger.Debug("Cloud Storage: upload - could not remove the temp %s: %v", temp, err)
	}
}

// runRcloneCopy runs one rclone copyto of localFile to target. shown is the name the
// operator knows the destination by: the target's own name is replaced by it in the output.
func (c *CloudStorage) runRcloneCopy(ctx context.Context, localFile, target, shown string, last []string) error {
	args := c.buildRcloneUploadArgsWith(localFile, target, last)

	c.logger.Debug("Running: %s", strings.Join(args, " "))

	output, err := c.exec(ctx, args[0], args[1:]...)

	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("rclone operation timeout")
		}
		// Masked before the cut: the kept tail can start inside an RCLONE_FLAGS value
		// echoed by rclone -vv, and the logger would not recognise the rest of it.
		transcript := logging.RedactSecrets(string(output.transcript()), c.flagSecrets...)
		if target != shown {
			transcript = strings.ReplaceAll(transcript, target, shown)
		}
		return &rcloneCommandError{
			msg:   fmt.Sprintf("rclone copy failed: %v: %s", err, strings.TrimSpace(string(truncateRcloneOutput([]byte(transcript))))),
			short: rcloneCause(transcript, err),
			err:   err,
		}
	}

	return nil
}

// fsIoTimeout bounds the in-process LOCAL file syscalls the verify path performs
// (stat + checksum read) so a dead/stale local mount cannot wedge them in an
// uninterruptible read. Sourced from FS_IO_TIMEOUT; a non-positive value (the
// FS_IO_TIMEOUT=0 opt-out) yields 0, which safefs treats as unbounded.
func (c *CloudStorage) fsIoTimeout() time.Duration {
	if c == nil {
		return 0
	}
	return fsIoTimeout(c.config)
}

// VerifyUpload verifies that a file was successfully uploaded to cloud storage
// Uses two methods: primary (rclone lsl) and alternative (rclone ls + grep)
func (c *CloudStorage) VerifyUpload(ctx context.Context, localFile, remoteFile string) (ok bool, err error) {
	done := logging.DebugStart(c.logger, "cloud verify upload", "file=%s", filepath.Base(localFile))
	defer func() { done(err) }()
	// Get local file info (bounded: the local file may be on a dead/stale mount).
	localStat, err := safefs.Stat(ctx, localFile, c.fsIoTimeout())
	if err != nil {
		return false, fmt.Errorf("cannot stat local file: %w", err)
	}

	filename := remoteBaseName(remoteFile)
	logging.DebugStep(c.logger, "cloud verify upload", "method=%s expected=%s", c.config.RcloneVerifyMethod, utils.FormatBytes(localStat.Size()))

	// Step 1: existence + size verification (fast pre-check). Primary method by
	// default, alternative when configured.
	if c.config.RcloneVerifyMethod != "alternative" {
		ok, err = c.verifyPrimary(ctx, remoteFile, localStat.Size(), filename)
	} else {
		ok, err = c.verifyAlternative(ctx, remoteFile, localStat.Size(), filename)
	}
	if err != nil || !ok {
		return ok, err
	}

	// Step 2: SHA256 content verification (real integrity). Best-effort: when the
	// remote backend cannot produce a SHA256 hash, fall back to the size-only
	// verdict with a warning instead of failing a good upload.
	if !c.verifyChecksum {
		return true, nil
	}
	return c.verifyRemoteChecksum(ctx, localFile, remoteFile, filename)
}

// verifyRemoteChecksum compares the SHA256 of the just-uploaded local file with
// the SHA256 of the remote object as reported by rclone. The expected hash is
// computed fresh from the local file (which is the exact uploaded bytes -- raw
// archive, bundle, or sidecar), never from a pre-existing .sha256 sidecar or
// metadata.Checksum, because those record the inner-archive hash and would not
// match a bundle. It is best-effort: when the backend cannot provide a SHA256,
// it logs at debug (NOT warning, to avoid flipping a successful run's exit code)
// and keeps the (already-passed) size-only verdict.
func (c *CloudStorage) verifyRemoteChecksum(ctx context.Context, localFile, remoteFile, filename string) (bool, error) {
	// Ask the remote for its SHA256 first. Many object stores (S3, B2, Wasabi,
	// ...) cannot produce one; in that case there is no point reading and hashing
	// the whole local file, so we fall back to the (already-passed) size-only
	// verdict without paying for a full extra local read.
	remoteHash, ok, err := c.remoteSHA256(ctx, remoteFile, false)
	if err != nil {
		return false, err
	}
	if !ok && c.verifyDownload {
		remoteHash, ok, err = c.remoteSHA256(ctx, remoteFile, true)
		if err != nil {
			return false, err
		}
	}
	if !ok {
		// A backend without a native SHA256 is an expected capability limitation,
		// not an anomaly. Log at Debug (not Warning) so a fully successful upload
		// is not counted as a warning, which would flip the run's exit code to 1.
		c.logger.Debug("Cloud verify: remote backend has no SHA256 for %s; verified by size only (set CLOUD_VERIFY_DOWNLOAD=true to force download-and-hash)", filename)
		return true, nil
	}

	// Bound the local read per-chunk: GenerateChecksumBounded streams the whole local
	// file but resets its stall budget on every chunk, so a healthy archive that is
	// merely large (slow but steadily progressing) hashes to completion and is verified
	// by content. Only a genuinely stalled read (no progress for FS_IO_TIMEOUT, e.g. a
	// dead/stale mount whose uninterruptible read never returns) is abandoned. A stall
	// is treated like any other local-hash failure here: the size pre-check already
	// passed, so we keep the size-only verdict (best-effort) rather than fail a good
	// upload, but we surface it at Warning (see below) so it is not silent.
	localHash, err := backup.GenerateChecksumBounded(ctx, c.logger, localFile, c.fsIoTimeout())
	if err != nil {
		if ctx.Err() != nil {
			return false, err
		}
		// We hold the remote SHA256 but could not compute the local one, so the
		// object is kept on the (already-passed) size-only verdict rather than
		// failed: a local-read fault is no evidence the remote object is bad, the
		// upload already streamed those bytes, and cloud is non-critical. Unlike a
		// backend that simply has no SHA256 (an expected capability limit, Debug
		// above), this is an actionable anomaly (typically a dead/stale BACKUP_PATH
		// mount), so surface it at Warning: it must not be silently swallowed, and
		// the run's exit code should reflect that the requested checksum could not
		// actually run.
		if recorder := c.activeStore; recorder != nil {
			// Inside Store: a fact line, and the caller closes the block with
			// "backup saved, checksum not verified". The full chain stays in DEBUG.
			c.logger.Debug("Cloud Storage: verify - could not hash local %s, object kept on size-only verification: %v", filename, err)
			if errors.Is(err, safefs.ErrTimeout) {
				c.logger.Info("  Checksum failed: local file unreadable after %s", safefs.WholeSeconds(statTimeout(err, c.fsIoTimeout())))
			} else {
				c.logger.Info("  Checksum failed: %s", safefs.SystemErrorText(err))
			}
			recorder.add(StoreIssueChecksumNotVerified)
			return true, nil
		}
		if errors.Is(err, safefs.ErrTimeout) {
			c.logger.Warning("Cloud Storage: verify - hashing local %s stalled (dead/stale mount?), object kept on size-only verification, full checksum NOT performed, check the backup mount", filename)
			return true, nil
		}
		c.logger.Warning("Cloud Storage: verify - could not hash local %s, object kept on size-only verification, full checksum NOT performed: %v", filename, err)
		return true, nil
	}
	if remoteHash != localHash {
		return false, fmt.Errorf("checksum mismatch: local=%s remote=%s", localHash, remoteHash)
	}
	c.logger.Debug("Cloud verify: SHA256 match for %s", filename)
	return true, nil
}

// remoteSHA256 returns the SHA256 of the remote object via `rclone hashsum sha256`.
// ok=false (with nil error) means the backend could not provide a usable SHA256
// (blank/invalid hash, or an "unsupported hash type" error); the caller should
// fall back to size-only verification. When download is true, rclone streams the
// object back and hashes it locally (full egress cost) so even backends without a
// native SHA256 can be verified end to end.
func (c *CloudStorage) remoteSHA256(ctx context.Context, remoteFile string, download bool) (string, bool, error) {
	if c.config.RcloneTimeoutOperation > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(c.config.RcloneTimeoutOperation)*time.Second)
		defer cancel()
	}

	args := c.buildRcloneArgs("hashsum")
	args = append(args, "sha256")
	if download {
		args = append(args, "--download")
	}
	args = append(args, remoteFile)

	// Avoid logging the full argv: RcloneFlags may carry backend secrets.
	c.logger.Debug("Remote SHA256: file=%s download=%v", remoteBaseName(remoteFile), download)
	output, err := c.exec(ctx, args[0], args[1:]...)
	if err != nil {
		// rclone may report that the backend cannot produce the requested hash;
		// treat that as "no hash available" (size-only fallback) rather than a
		// transport error. Require the word "hash" so genuine transport/auth
		// failures (e.g. "tls: unsupported protocol version", "operation not
		// supported in this region") stay fatal instead of silently downgrading.
		transcript := strings.TrimSpace(string(output.transcript()))
		msg := strings.ToLower(transcript)
		if strings.Contains(msg, "hash") && (strings.Contains(msg, "not supported") || strings.Contains(msg, "unsupported")) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("rclone hashsum failed: %w: %s", err, transcript)
	}

	// Output format: "<hex-hash><spaces><path>", one line per object, on stdout. A
	// blank hash field (backend cannot hash) yields a single field and is skipped.
	want := remoteBaseName(remoteFile)
	for line := range strings.SplitSeq(string(output.stdout), "\n") {
		line = strings.TrimSpace(line)
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		// The hash is always the first field. The path is the rest of the line
		// after the whitespace that follows it, and rclone prints paths unquoted,
		// so a name containing spaces must be reconstructed from the line. Taking
		// the last Fields() token would yield only the trailing segment (e.g.
		// "spaces.tar" for "file with spaces.tar") and silently miss the match,
		// downgrading to size-only verification.
		remotePath := strings.TrimLeft(strings.TrimPrefix(line, fields[0]), " \t")
		// Match by basename so we never compare against a different object when
		// more than one line is returned.
		if want != "" && path.Base(remotePath) != want {
			continue
		}
		norm, nErr := backup.NormalizeChecksum(fields[0])
		if nErr != nil {
			continue // not a 64-hex token => backend gave no real hash
		}
		return norm, true, nil
	}
	return "", false, nil
}

// verifyPrimary uses 'rclone lsl' to verify upload (primary method)
func (c *CloudStorage) verifyPrimary(ctx context.Context, remoteFile string, expectedSize int64, filename string) (bool, error) {
	args := c.buildRcloneArgs("lsl")
	args = append(args, remoteFile)

	c.logger.Debug("Verification (primary): %s", strings.Join(args, " "))

	output, err := c.exec(ctx, args[0], args[1:]...)

	if err != nil {
		c.logger.Debug("Primary verification failed, trying alternative method: %v", err)
		return c.verifyAlternative(ctx, remoteFile, expectedSize, filename)
	}

	// Parse lsl output (stdout): size filename
	outputStr := strings.TrimSpace(string(output.stdout))
	if outputStr == "" {
		return false, fmt.Errorf("empty lsl output - file may not exist")
	}

	// lsl format: "SIZE DATE TIME FILENAME"
	fields := strings.Fields(outputStr)
	if len(fields) < 4 {
		return false, fmt.Errorf("unexpected lsl output format: %s", outputStr)
	}

	// First field should be size
	var remoteSize int64
	if _, err := fmt.Sscanf(fields[0], "%d", &remoteSize); err != nil {
		return false, fmt.Errorf("cannot parse remote file size: %w", err)
	}

	if remoteSize != expectedSize {
		return false, fmt.Errorf("size mismatch: local=%d remote=%d", expectedSize, remoteSize)
	}

	c.logger.Debug("Verification successful: %s (%s)", filename, utils.FormatBytes(remoteSize))
	return true, nil
}

// verifyAlternative uses 'rclone ls | grep' to verify upload (alternative method)
func (c *CloudStorage) verifyAlternative(ctx context.Context, remoteFile string, expectedSize int64, filename string) (bool, error) {
	// List files in remote directory
	remoteDir := remoteDirRef(remoteFile)
	args := c.buildRcloneArgs("ls")
	args = append(args, remoteDir)

	c.logger.Debug("Verification (alternative): %s | grep %s", strings.Join(args, " "), filename)

	output, err := c.exec(ctx, args[0], args[1:]...)

	if err != nil {
		return false, fmt.Errorf("rclone ls failed: %w: %s", err, strings.TrimSpace(string(output.transcript())))
	}

	// Search for filename in the listing (stdout)
	lines := strings.SplitSeq(string(output.stdout), "\n")
	for line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		// ls format: "SIZE PATH". The path may contain spaces, so reconstruct it
		// from the line after the leading size token rather than reading the second
		// whitespace-delimited field (which would be only the first segment of a
		// spaced name and would never match, reporting the file as not found).
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		remoteName := strings.TrimLeft(strings.TrimPrefix(line, fields[0]), " \t")

		// Check if this is our file
		if remoteName != filename {
			continue
		}

		// Parse size
		var remoteSize int64
		if _, err := fmt.Sscanf(fields[0], "%d", &remoteSize); err != nil {
			continue
		}

		if remoteSize != expectedSize {
			return false, fmt.Errorf("size mismatch: local=%d remote=%d", expectedSize, remoteSize)
		}

		c.logger.Debug("Verification successful (alternative): %s (%s)", filename, utils.FormatBytes(remoteSize))
		return true, nil
	}

	return false, fmt.Errorf("file not found in rclone ls output")
}

type lslEntry struct {
	fields   []string
	filename string
}

// List returns all backups in cloud storage
func (c *CloudStorage) List(ctx context.Context) (backups []*types.BackupMetadata, err error) {
	done := logging.DebugStart(c.logger, "cloud list", "remote=%s", c.remoteLabel())
	defer func() { done(err) }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Floor the deadline-less run ctx so a wedged rclone lsl cannot hang forever.
	ctx, cancel := c.boundManagementCtx(ctx)
	defer cancel()

	// List files in remote, one level only. Uploads always write at depth 0 under
	// the configured prefix, so nothing of ours lives deeper, while a remote shared
	// with other ProxSave hosts has THEIR prefixes as subdirectories. Without the
	// cap, `lsl` recurses and those foreign archives enter this host's backup set -
	// where retention counts them toward the keep limit and deletes them as the
	// "oldest", irreversibly (the shipped RCLONE_FLAGS pass --drive-use-trash=false)
	// and with only a Debug line naming the file.
	//
	// This is the same boundary the local and secondary backends already have for
	// free: both list with filepath.Glob, whose `*` never crosses a separator, so
	// they only ever see their own directory. The connectivity probes above already
	// pass --max-depth 1 for the same reason.
	args := c.buildRcloneArgs("lsl")
	args = append(args, c.remoteBase(), "--max-depth", "1")

	logging.DebugStep(c.logger, "cloud list", "running rclone lsl")
	output, err := c.exec(ctx, args[0], args[1:]...)

	if err != nil {
		c.logger.Debug("Cloud storage - failed to list backups: %v", err)
		return nil, &StorageError{
			Location:    LocationCloud,
			Operation:   "list",
			Path:        c.remoteLabel(),
			Err:         &rcloneCommandError{msg: fmt.Sprintf("rclone lsl failed: %v", err), short: rcloneCause(string(output.transcript()), err), err: err},
			IsCritical:  false,
			Recoverable: true,
		}
	}

	entries := parseLslEntries(string(output.stdout))
	snapshot := buildSnapshot(entries)
	c.setRemoteSnapshot(snapshot)

	logging.DebugStep(c.logger, "cloud list", "entries=%d", len(entries))
	backups = c.buildBackupMetadata(entries, snapshot)
	logging.DebugStep(c.logger, "cloud list", "backups=%d", len(backups))

	// Sort by timestamp (newest first)
	sort.Slice(backups, func(i, j int) bool {
		return backups[i].Timestamp.After(backups[j].Timestamp)
	})

	return backups, nil
}

func parseLslEntries(output string) []lslEntry {
	lines := strings.Split(output, "\n")
	entries := make([]lslEntry, 0, len(lines))

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}

		filename := strings.Join(fields[3:], " ")
		filename = normalizeRemoteRelativePath(filename)
		if filename == "" {
			continue
		}

		entries = append(entries, lslEntry{
			fields:   fields,
			filename: filename,
		})
	}

	return entries
}

func buildSnapshot(entries []lslEntry) map[string]struct{} {
	snapshot := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		snapshot[entry.filename] = struct{}{}
	}
	return snapshot
}

func (c *CloudStorage) buildBackupMetadata(entries []lslEntry, snapshot map[string]struct{}) []*types.BackupMetadata {
	backups := make([]*types.BackupMetadata, 0, len(entries))

	for _, entry := range entries {
		filename := entry.filename

		if !c.isBackupEntry(filename, snapshot) {
			continue
		}

		size, ok := parseEntrySize(entry.fields[0])
		if !ok {
			c.logger.Debug("Cloud storage: skipping %s (cannot parse size from %q)", filename, entry.fields[0])
			continue
		}

		timestamp, ok := parseEntryTimestamp(entry.fields[1], entry.fields[2])
		if !ok {
			timeStr := entry.fields[1] + " " + entry.fields[2]
			c.logger.Debug("Cloud storage: skipping %s (cannot parse timestamp %q)", filename, timeStr)
			continue
		}

		backups = append(backups, &types.BackupMetadata{
			BackupFile: filename,
			Timestamp:  timestamp,
			Size:       size,
			Verified:   remoteBackupHasCompletionSidecar(filename, snapshot),
		})
	}

	return backups
}

// remoteBackupHasCompletionSidecar reports whether an authoritative completion
// sidecar (.manifest.json or .sha256) is present alongside the archive in the
// already-listed remote snapshot (no extra network call). A bundle is treated as
// verified because it is only produced after verify plus sidecars.
func remoteBackupHasCompletionSidecar(filename string, snapshot map[string]struct{}) bool {
	if strings.HasSuffix(filename, bundleSuffix) {
		return true
	}
	for _, suffix := range []string{".manifest.json", ".sha256"} {
		if _, ok := snapshot[filename+suffix]; ok {
			return true
		}
	}
	return false
}

func (c *CloudStorage) isBackupEntry(filename string, snapshot map[string]struct{}) bool {
	// Only include backup files (legacy `proxmox-backup-*` or Go `*-backup-*`)
	isNewName := strings.Contains(filename, "-backup-")
	isLegacy := strings.HasPrefix(filename, "proxmox-backup-")
	if !isLegacy && !isNewName {
		return false
	}

	if !strings.Contains(filename, ".tar") {
		return false
	}

	// Skip associated sidecars (checksum/metadata/manifest); shared with the
	// local/secondary List filters and the delete accounting via isBackupSidecar.
	if isBackupSidecar(filename) {
		return false
	}

	// Skip in-flight uploads: rclone 1.63 and later write local, sftp, ftp and pcloud
	// uploads to "<name>.<hash>.partial" and rename it at the end, so a transfer
	// stopped before the rename can leave one behind. Shared with the local/secondary
	// List filters.
	if isBackupTempArtifact(filename) {
		return false
	}

	// When bundling is enabled, skip standalone files that have a corresponding bundle
	if c.config != nil && c.config.BundleAssociatedFiles {
		if !strings.HasSuffix(filename, ".bundle.tar") {
			bundleFilename := filename + ".bundle.tar"
			if _, ok := snapshot[bundleFilename]; ok {
				c.logger.Debug("Skipping standalone file %s (bundle exists)", filename)
				return false
			}
		}
	}

	return true
}

func parseEntrySize(sizeField string) (int64, bool) {
	var size int64
	if _, err := fmt.Sscanf(sizeField, "%d", &size); err != nil {
		return 0, false
	}
	return size, true
}

func parseEntryTimestamp(dateField, timeField string) (time.Time, bool) {
	timeStr := dateField + " " + timeField
	timestamp, err := time.Parse("2006-01-02 15:04:05", timeStr)
	if err != nil {
		return time.Time{}, false
	}
	return timestamp, true
}

// Delete removes a backup file from cloud storage
func (c *CloudStorage) Delete(ctx context.Context, backupFile string) error {
	_, err := c.deleteBackupInternal(ctx, backupFile)
	return err
}

// rcloneFailureDetail merges rclone's own output with the exec error for a failed
// rclone call. rclone's stderr names the object and the reason, so it leads; the
// exec error is appended only when it says more than "exit status N". That "more"
// is the stop shape: a cancelled or stalled call gets its process stopped (SIGTERM,
// then SIGKILL after cmd.WaitDelay) and defaultRunCommand returns whatever rclone
// printed so far - typically a NOTICE - plus "signal: terminated" or "signal: killed".
// Printing the output alone presented that NOTICE as the failure cause and left the
// stop on no line.
func rcloneFailureDetail(msg string, err error) string {
	msg = stripRcloneTimestamps(msg)
	if err == nil {
		return msg
	}
	if msg == "" {
		return err.Error()
	}
	if strings.HasPrefix(err.Error(), "exit status ") {
		return msg
	}
	return err.Error() + ": " + msg
}

// stripRcloneTimestamps removes the "2026/09/02 01:00:00 " rclone prefixes from every
// line of its captured output before the text lands in a log message: the console line
// already prints the timestamp in its own column, so keeping rclone's says it twice.
func stripRcloneTimestamps(msg string) string {
	lines := strings.Split(msg, "\n")
	for i, line := range lines {
		lines[i] = rcloneTimestampPrefix.ReplaceAllString(line, "")
	}
	return strings.Join(lines, "\n")
}

var rcloneTimestampPrefix = regexp.MustCompile(`^\s*\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)? `)

func (c *CloudStorage) deleteBackupInternal(ctx context.Context, backupFile string) (logDeleted bool, err error) {
	done := logging.DebugStart(c.logger, "cloud delete", "file=%s", backupFile)
	defer func() { done(err) }()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Floor the deadline-less run ctx (covers the snapshot List, the deletefile
	// calls, and deleteAssociatedLog) so a wedged delete cannot hang the run.
	ctx, cancel := c.boundManagementCtx(ctx)
	defer cancel()

	c.ensureRemoteSnapshot(ctx)

	filename := strings.TrimSpace(backupFile)
	if filename == "" {
		return false, nil
	}
	baseName, _ := trimBundleSuffix(filename)

	c.logger.Debug("Deleting cloud backup: %s", backupFile)

	// Always include the bundle path so an orphan .bundle.tar (created while
	// bundling was enabled, then disabled) is cleaned up. A missing remote
	// object delete is tolerated, so this is behavior-preserving when no
	// bundle exists on the remote.
	candidateNames := buildBackupCandidatePaths(baseName, true)
	logging.DebugStep(c.logger, "cloud delete", "candidates=%d", len(candidateNames))
	relativeNames := make([]string, 0, len(candidateNames))
	for _, name := range candidateNames {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		relativeNames = append(relativeNames, name)
	}
	c.forgetOwners(append(relativeNames, filename)...)

	// The data files (the archive, the bundle) go first, the sidecars after them. A
	// data file that cannot be deleted stops the delete before any sidecar: that
	// backup keeps the .sha256 and .manifest.json the listing verifies it by
	// (remoteBackupHasCompletionSidecar), so it stays eligible and the next pass
	// retries it instead of skipping it for "no manifest".
	var dataNames, sidecarNames []string
	for _, rel := range relativeNames {
		if isBackupSidecar(rel) {
			sidecarNames = append(sidecarNames, rel)
		} else {
			dataNames = append(dataNames, rel)
		}
	}

	failedFiles := make([]string, 0)
	// remove deletes one remote file and reports whether it is gone.
	remove := func(ctx context.Context, rel string) bool {
		exists, snapshotReady := c.remoteFileExists(rel)
		if snapshotReady && !exists {
			c.logger.Debug("Cloud storage: skipping delete for %s (not present on remote snapshot)", rel)
			return true
		}

		f := c.remotePathFor(rel)
		args := c.buildRcloneArgs("deletefile")
		args = append(args, f)

		c.logger.Debug("Running: %s", strings.Join(args, " "))

		output, err := c.exec(ctx, args[0], args[1:]...)

		if err != nil {
			msg := strings.TrimSpace(string(output.transcript()))
			if isRcloneObjectNotFound(msg) {
				c.logger.Debug("Cloud storage: file already removed %s (%s)", filepath.Base(f), msg)
				c.removeRemoteSnapshotEntry(rel)
				return true
			}
			// rel, not filepath.Base(f): f is an rclone remote path ("remote:name"),
			// which holds no slash, so Base returns it whole.
			detail := rcloneFailureDetail(msg, err)
			c.logger.Debug("Cloud Storage: retention - failed to delete %s: %s", rel, detail)
			if retentionBudgetSpent(ctx) {
				// The pass budget ended this delete: the file is only postponed.
				c.logger.Debug("Cloud Storage: retention - %s postponed, the pass budget ended: %s", rel, detail)
			} else {
				logDeleteFailure(c.logger, rel, rcloneCause(msg, err))
			}
			// rel for the same reason as the line above: Base is a no-op on a remote
			// path, and the summary would name the same file differently from the
			// per-file line it sits under.
			failedFiles = append(failedFiles, rel)
			return false
		}
		c.logger.Debug("Cloud storage: deleted remote file %s", rel)
		c.removeRemoteSnapshotEntry(rel)
		return true
	}

	dataFailed := false // true if the backup data archive (not just a sidecar) failed to delete
	for _, rel := range dataNames {
		if !remove(ctx, rel) {
			dataFailed = true
		}
	}
	if dataFailed {
		c.logger.Debug("Cloud storage: keeping the sidecars of %s, the backup was not deleted", filepath.Base(backupFile))
	} else {
		var finish context.CancelFunc
		ctx, finish = c.finishContext(ctx)
		defer finish()
		for _, rel := range sidecarNames {
			remove(ctx, rel)
		}
	}

	// Best-effort: delete the associated log, but only once the backup's data file is
	// gone. A backup that could not be deleted keeps its log.
	if !dataFailed {
		logDeleted = c.deleteAssociatedLog(ctx, backupFile)
	} else {
		c.logger.Debug("Cloud storage: keeping the log of %s, the backup was not deleted", filepath.Base(backupFile))
	}

	if len(failedFiles) > 0 {
		if !dataFailed {
			// Only sidecars failed; the backup archive itself is gone. Surface a
			// sentinel error so retention counting still treats this as deleted.
			return logDeleted, fmt.Errorf("%w: %v", errBackupSidecarDeleteOnly, failedFiles)
		}
		return logDeleted, fmt.Errorf("failed to delete %d file(s): %v", len(failedFiles), failedFiles)
	}

	c.logger.Debug("Deleted cloud backup: %s", backupFile)
	return logDeleted, nil
}

// deleteAssociatedLog attempts to remove the cloud log file corresponding to a backup.
// It is best-effort and never returns an error to the caller.
func (c *CloudStorage) deleteAssociatedLog(ctx context.Context, backupFile string) bool {
	if c == nil || c.config == nil {
		return false
	}
	// No-op when called from deleteBackupInternal (ctx already floored); bounds
	// standalone callers on the deadline-less run ctx.
	ctx, cancel := c.boundManagementCtx(ctx)
	defer cancel()

	base := strings.TrimSpace(c.config.CloudLogPath)
	if base == "" {
		return false
	}
	if root, outside := LocalCloudLogOutside(base, c.localRoot); outside {
		// Refused at step [8] as well: nothing is copied there, nothing is cleaned.
		c.logger.Debug("Cloud logs: CLOUD_LOG_PATH %s resolves outside the CLOUD_REMOTE directory %s, log cleanup skipped", base, root)
		return false
	}
	host, ts, ok := extractLogKeyFromBackup(backupFile)
	if !ok {
		return false
	}

	logName := fmt.Sprintf("backup-%s-%s.log", host, ts)
	cloudPath := c.cloudLogPath(base, logName)
	if strings.TrimSpace(cloudPath) == "" {
		return false
	}

	if c.isCloudLogPathUnavailable() {
		c.logger.Debug("Cloud logs: skipping delete for %s (log path unavailable)", cloudPath)
		c.retTally.logsNotDeleted++
		return false
	}

	// `deletefile` is the single-object delete. The directory-oriented `delete` used
	// here before answered a merely-absent log with "directory not found" on
	// directory-listing backends - misread as the whole CLOUD_LOG_PATH being gone,
	// poisoning cleanup for every remaining backup - and with exit 0 on prefix
	// backends, counting a deletion that never happened. The absence of ONE log says
	// nothing about the base path, so every not-found wording lands in the benign
	// branch; the real path-missing detection stays with countLogFiles' lsf.
	args := c.buildRcloneArgs("deletefile")
	args = append(args, cloudPath)
	c.logger.Debug("Cloud logs: deleting log %s", cloudPath)
	output, err := c.exec(ctx, args[0], args[1:]...)
	if err != nil {
		msg := strings.TrimSpace(string(output.transcript()))
		if isRcloneObjectNotFound(msg) || isRcloneObjectNotFound(err.Error()) {
			c.logger.Debug("Cloud logs: log already removed %s (%s)", cloudPath, msg)
			return false
		}
		// Carrying the exec error alone left rclone's reason on a Debug line a
		// default install never prints; rcloneFailureDetail keeps the reason first.
		detail := rcloneFailureDetail(msg, err)
		c.logger.Debug("Cloud Storage: logs - failed to delete %s: %s", cloudPath, detail)
		c.logger.Info("  Log not deleted: %s: %s", logName, rcloneCause(msg, err))
		c.retTally.logsNotDeleted++
		return false
	}

	c.logger.Debug("Cloud logs: deleted log %s", cloudPath)
	return true
}

func (c *CloudStorage) countLogFiles(ctx context.Context, archives []*types.BackupMetadata) int {
	if c == nil || c.config == nil {
		return -1
	}
	ctx, cancel := c.boundManagementCtx(ctx)
	defer cancel()
	base := c.cloudLogBase(c.config.CloudLogPath)
	if base == "" {
		// No log folder: there is no count of logs, not a count of zero.
		return -1
	}
	if root, outside := LocalCloudLogOutside(c.config.CloudLogPath, c.localRoot); outside {
		c.logger.Debug("Cloud logs: %s is outside the CLOUD_REMOTE directory %s, log cleanup skipped", base, root)
		return -1
	}

	if c.isCloudLogPathUnavailable() {
		return -1
	}

	args := c.buildRcloneArgs("lsf")
	args = append(args, base, "--files-only")
	output, err := c.exec(ctx, args[0], args[1:]...)
	if err != nil {
		msg := strings.TrimSpace(string(output.transcript()))
		if isRcloneObjectNotFound(msg) || isRcloneObjectNotFound(err.Error()) {
			c.markCloudLogPathMissing(base, msg)
			return -1
		}
		if msg != "" {
			c.logger.Debug("Cloud logs: lsf output for %s: %s", base, msg)
		}
		c.logger.Debug("Cloud logs: failed to count log files at %s: %v", base, err)
		return -1
	}
	c.markCloudLogPathAvailable()

	var names []string
	for line := range strings.SplitSeq(string(output.stdout), "\n") {
		if name := strings.TrimSpace(line); name != "" && !strings.HasSuffix(name, "/") {
			names = append(names, name)
		}
	}
	return countOwnRunLogs(names, c.hostname, c.hostAliases, archives)
}

func (c *CloudStorage) cloudLogBase(basePath string) string {
	base := strings.TrimSpace(basePath)
	if base == "" {
		return ""
	}
	if c != nil {
		if dir, ok := LocalCloudLogDir(base, c.localRoot); ok {
			return dir
		}
	}
	if !strings.Contains(base, ":") && c != nil && strings.TrimSpace(c.remote) != "" {
		base = strings.TrimSpace(c.remote) + ":" + base
	}
	base = strings.TrimRight(base, "/")
	return base
}

// cloudLogPath builds the full cloud log path, mirroring buildCloudLogDestination logic.
// Supports both new style (/path) and legacy style (remote:/path).
// If basePath doesn't contain ":", uses c.remote as the remote name, or, when
// CLOUD_REMOTE is a local directory, puts the path inside it (LocalCloudLogDir).
func (c *CloudStorage) cloudLogPath(basePath, fileName string) string {
	base := strings.TrimSpace(basePath)
	if base == "" {
		return ""
	}
	if dir, ok := LocalCloudLogDir(base, c.localRoot); ok {
		return filepath.Join(dir, fileName)
	}
	// If basePath doesn't contain ":", prepend c.remote
	if !strings.Contains(base, ":") && c.remote != "" {
		base = c.remote + ":" + base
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

// ApplyRetention removes old backups according to retention policy
// Supports both simple (count-based) and GFS (time-distributed) policies
// Uses batched deletion to avoid API rate limits
func (c *CloudStorage) ApplyRetention(ctx context.Context, config RetentionConfig) (deleted int, err error) {
	done := logging.DebugStart(c.logger, "cloud retention", "policy=%s max=%d", config.Policy, config.MaxBackups)
	defer func() { done(err) }()

	// See LocalStorage.ApplyRetention for why this is declared before the first
	// return and why an unnamed host leaves it invalid.

	// lastRet is only assigned on the delete paths, so a pass that deletes nothing
	// used to leave the previous pass's BackupsDeleted standing beside a freshly
	// published scope: one struct, two different ages. Reset it here so every field
	// LastRetentionSummary returns describes THIS pass.
	// The same closure publishes whether the pass finished, taken from the named
	// err: see LocalStorage.ApplyRetention for why a reset alone cannot tell a
	// bailed pass from a healthy one with nothing to delete.
	// Reset together: the flag describes this struct, so leaving it set here made
	// the value report a COMPLETED pass beside counts this pass had just zeroed,
	// which is the one-struct-two-ages state the reset exists to prevent.
	c.lastRet, c.lastRetCompleted, c.retTally = RetentionSummary{}, false, retentionTally{}
	owned, scoped := 0, false
	defer func() {
		c.scopeOwned, c.scopeValid, c.lastRetCompleted = owned-deleted, scoped, err == nil
	}()

	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// List all backups
	c.logger.Debug("Cloud storage: listing backups for retention policy '%s'", config.Policy)
	logging.DebugStep(c.logger, "cloud retention", "listing backups")
	backups, err := c.List(ctx)
	if err != nil {
		c.logger.Debug("Cloud storage - failed to list backups for retention: %v", err)
		c.logger.Info("  List failed: %s", ErrorCause(err))
		return 0, &StorageError{
			Location:    LocationCloud,
			Operation:   "apply_retention",
			Path:        c.remoteLabel(),
			Err:         err,
			IsCritical:  false,
			Recoverable: true,
		}
	}

	c.logger.Debug("Cloud storage: current backups detected: %d", len(backups))

	// Attribute each candidate to its owning host (one manifest read per archive)
	// and drop everything this host does not own, BEFORE anything is counted toward
	// the keep limit or selected for deletion.
	if err := c.resolveRetentionOwners(ctx, backups); err != nil {
		// A manifest that cannot be attributed is not judged on its name: nothing is deleted.
		c.logger.Debug("Cloud storage - retention: could not read the owners of the backups: %v", err)
		c.logger.Info("  List failed: %s", ErrorCause(err))
		return 0, &StorageError{
			Location:    LocationCloud,
			Operation:   "apply_retention",
			Path:        c.remoteLabel(),
			Err:         err,
			IsCritical:  false,
			Recoverable: true,
		}
	}
	scope, err := applyRetentionHostScope("Cloud storage", retentionIdentity{hostname: c.hostname, aliases: c.hostAliases, serverID: c.serverID, thisRunArchive: c.thisRunArchive}, backups, c.logger)
	if err != nil {
		// See LocalStorage.ApplyRetention: a host that cannot name itself does not
		// start the pass.
		return 0, &StorageError{
			Location:    LocationCloud,
			Operation:   "apply_retention",
			Path:        c.remoteLabel(),
			Err:         err,
			IsCritical:  false,
			Recoverable: true,
		}
	}
	backups = scope.owned
	c.retTally.notRotated = scope.notRotated
	c.retTally.sharedWith = scope.sharedWith

	// Taken here rather than from a second listing: the attribution above costs one
	// rclone cat per archive, and cloud_retention_owner.go records that List stays
	// deliberately cheap for exactly that reason. Recomputing this count elsewhere
	// would mean paying it again. Only this host's own backups are counted.
	owned, scoped = len(backups), true

	if len(backups) == 0 {
		c.logger.Debug("Cloud storage: no backups to apply retention")
		return 0, nil
	}

	// The policy first decides what to delete, and prints what it prints, before any
	// budget starts: the plan is only a list.
	var plan *retentionPlan
	if config.Policy == "gfs" {
		plan = c.applyGFSRetention(backups, config)
	} else {
		plan = c.applySimpleRetention(backups, config.MaxBackups)
	}

	// The log count is made only when the deletion is reached, and keeps its own bound
	// as it had before the pass budget: counted inside the budget, a slow log listing
	// would use all of it and no archive would be deleted.
	initialLogs := -1
	if plan != nil {
		initialLogs = c.countLogFiles(ctx, plan.all)
	}

	// One budget for everything the pass deletes, archives, their logs and the orphan
	// logs alike (see retentionPassContext).
	passCtx, endPass := c.retentionPassContext(ctx)
	defer endPass()
	c.budgetNoted = false

	if plan != nil {
		deleted, err = c.deleteBatched(passCtx, plan.toDelete, plan.all, initialLogs)
		if err != nil {
			return deleted, err
		}
	}
	if err := c.pruneOrphanLogs(passCtx, backups); err != nil {
		return deleted, err
	}
	return deleted, nil
}

// errRetentionBudget is the cause of the context of a cloud retention pass whose budget
// ran out: a pass that stops for it is not an error, the rest is left for the next backup.
var errRetentionBudget = errors.New("retention pass budget used")

// retentionPassContext bounds the whole deletion work of one cloud retention pass by ONE
// budget of RCLONE_TIMEOUT_OPERATION. Before it, every archive got a fresh budget of its
// own (boundManagementCtx), so the pass lasted as long as the remote had entries to
// delete, with the backup lock held. 0 is no pass budget, as it is no upload limit.
// Under a run deadline (the daemon's MAX_RUN_DURATION) the earlier of the two wins, and
// only the budget running out is a stop that is not an error.
func (c *CloudStorage) retentionPassContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.config == nil || c.config.RcloneTimeoutOperation <= 0 {
		return ctx, func() {}
	}
	limit := time.Duration(c.config.RcloneTimeoutOperation) * time.Second
	return context.WithTimeoutCause(context.WithValue(ctx, retentionRunKey{}, ctx), limit, errRetentionBudget)
}

// retentionRunKey is where a pass context keeps the context of the run it was made from.
type retentionRunKey struct{}

// finishContext is for what goes with an archive already deleted, its sidecars and its
// log: no later pass looks for them, so they are not left when the pass budget ends. One
// more RCLONE_TIMEOUT_OPERATION covers them; the run's own deadline and cancel still hold.
func (c *CloudStorage) finishContext(ctx context.Context) (context.Context, context.CancelFunc) {
	run, ok := ctx.Value(retentionRunKey{}).(context.Context)
	if !ok {
		return ctx, func() {}
	}
	return context.WithTimeout(run, time.Duration(c.config.RcloneTimeoutOperation)*time.Second)
}

// retentionBudgetSpent reports whether ctx is done because the pass budget ran out (and
// not because the run was cancelled).
func retentionBudgetSpent(ctx context.Context) bool {
	return ctx.Err() != nil && errors.Is(context.Cause(ctx), errRetentionBudget)
}

// stopForBudget records that the pass stopped for its budget with remaining archives not
// attempted, and says so once. The archives count as not deleted, so the outcome line
// that follows reports "n of m".
func (c *CloudStorage) stopForBudget(remaining int) {
	c.retTally.notDeleted += remaining
	c.logger.Debug("Cloud storage: retention - the pass budget of %ds is used, %d archive(s) not attempted", c.config.RcloneTimeoutOperation, remaining)
	c.noteBudgetStop()
}

// noteBudgetStop prints the stop line, once per pass.
func (c *CloudStorage) noteBudgetStop() {
	if c.budgetNoted {
		return
	}
	c.budgetNoted = true
	c.logger.Info("  Deletion stopped after %ds, the rest at the next backup", c.config.RcloneTimeoutOperation)
}

// pruneOrphanLogs runs the orphan-log pass (log_orphans.go) on CLOUD_LOG_PATH once
// the archives are rotated, and folds what it did into this pass's summary. A
// CLOUD_LOG_PATH outside the CLOUD_REMOTE directory gets no copy and no cleanup
// (deleteAssociatedLog), so it keeps no logs this pass could report on. It decides on
// its own listing, which reads a missing folder as one with no log, rather than on
// the folder state countLogFiles keeps for the deletions that go with each archive.
// Every log in the cloud folder is a copy made at the end of a run, so none is held
// open and no open-file check applies.
func (c *CloudStorage) pruneOrphanLogs(ctx context.Context, backups []*types.BackupMetadata) error {
	if c.config == nil {
		return nil
	}
	base := c.cloudLogBase(c.config.CloudLogPath)
	if base == "" {
		return nil
	}
	if _, outside := LocalCloudLogOutside(c.config.CloudLogPath, c.localRoot); outside {
		return nil
	}
	c.retTally.hasLogPath = true
	res := pruneOrphanLogs(ctx, c.logger, orphanLogTarget{
		op:       "cloud orphan logs",
		where:    base,
		hostname: c.hostname,
		aliases:  c.hostAliases,
		list: func(ctx context.Context) ([]string, error) {
			return c.listLogNames(ctx, base)
		},
		remove: c.deleteLogObject,
	}, backups, c.retTally.removed)
	mergeOrphanLogs(&c.lastRet, &c.retTally, res)
	if retentionBudgetSpent(ctx) && (res.stopped != nil || res.notDeleted > 0) {
		// The budget of the pass ran out here: not an error, the rest is for the next backup.
		c.noteBudgetStop()
		return nil
	}
	return res.stopped
}

// listLogNames returns the file names in the cloud log folder. A folder rclone reports
// as not found holds no log: an empty list, not an error.
func (c *CloudStorage) listLogNames(ctx context.Context, base string) ([]string, error) {
	ctx, cancel := c.boundManagementCtx(ctx)
	defer cancel()
	args := c.buildRcloneArgs("lsf")
	args = append(args, base, "--files-only")
	output, err := c.exec(ctx, args[0], args[1:]...)
	if err != nil {
		msg := strings.TrimSpace(string(output.transcript()))
		if isRcloneObjectNotFound(msg) || isRcloneObjectNotFound(err.Error()) {
			c.logger.Debug("Cloud logs: %s not found, no log to list (%s)", base, msg)
			return nil, nil
		}
		return nil, &rcloneCommandError{msg: rcloneFailureDetail(msg, err), short: rcloneCause(msg, err), err: err}
	}
	var names []string
	for line := range strings.SplitSeq(string(output.stdout), "\n") {
		name := strings.TrimSpace(line)
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		names = append(names, name)
	}
	return names, nil
}

// deleteLogObject deletes one log from the cloud log folder with the single-object
// `deletefile` (see deleteAssociatedLog for why not `delete`). A log rclone reports
// as not found answers fs.ErrNotExist.
func (c *CloudStorage) deleteLogObject(ctx context.Context, name string) error {
	ctx, cancel := c.boundManagementCtx(ctx)
	defer cancel()
	cloudPath := c.cloudLogPath(c.config.CloudLogPath, name)
	if strings.TrimSpace(cloudPath) == "" {
		return fs.ErrNotExist
	}
	args := c.buildRcloneArgs("deletefile")
	args = append(args, cloudPath)
	output, err := c.exec(ctx, args[0], args[1:]...)
	if err != nil {
		msg := strings.TrimSpace(string(output.transcript()))
		if isRcloneObjectNotFound(msg) || isRcloneObjectNotFound(err.Error()) {
			return fs.ErrNotExist
		}
		return &rcloneCommandError{msg: rcloneFailureDetail(msg, err), short: rcloneCause(msg, err), err: err}
	}
	return nil
}

// retentionPlan is what a policy decided to delete (toDelete, oldest first, protected
// archives already left out) out of all, every backup the policy looked at.
type retentionPlan struct {
	toDelete []*types.BackupMetadata
	all      []*types.BackupMetadata
}

// withoutProtected drops from a plan the archives retention never deletes.
func (c *CloudStorage) withoutProtected(backups []*types.BackupMetadata) []*types.BackupMetadata {
	return withoutRetentionProtected(c.logger, "Cloud storage", backups, c.thisRunArchive, time.Now())
}

// applyGFSRetention applies GFS (Grandfather-Father-Son) retention policy and returns
// the plan; it is never nil.
func (c *CloudStorage) applyGFSRetention(backups []*types.BackupMetadata, config RetentionConfig) *retentionPlan {
	eligible, inert := partitionRetentionEligible(backups)
	c.retTally.skipped = logRetentionSkipped(c.logger, "Cloud Storage", inert)
	backups = eligible

	config = EffectiveGFSRetentionConfig(config)
	c.logger.Debug("Applying GFS retention policy (daily=%d, weekly=%d, monthly=%d, yearly=%d)",
		config.Daily, config.Weekly, config.Monthly, config.Yearly)

	// Classify backups according to GFS scheme
	classification := ClassifyBackupsGFS(backups, config)

	// Get statistics
	stats := GetRetentionStats(classification)
	kept := len(backups) - stats[CategoryDelete]
	c.logger.Debug("GFS classification -> daily: %d/%d, weekly: %d/%d, monthly: %d/%d, yearly: %d/%d, kept: %d, to_delete: %d",
		stats[CategoryDaily], config.Daily,
		stats[CategoryWeekly], config.Weekly,
		stats[CategoryMonthly], config.Monthly,
		stats[CategoryYearly], config.Yearly,
		kept,
		stats[CategoryDelete])

	// Collect backups marked for deletion
	toDelete := make([]*types.BackupMetadata, 0)
	for backup, category := range classification {
		if category == CategoryDelete {
			toDelete = append(toDelete, backup)
		}
	}

	// Ensure deterministic deletion order (sorted by filename)
	sort.Slice(toDelete, func(i, j int) bool {
		return toDelete[i].BackupFile < toDelete[j].BackupFile
	})

	// The plan: ApplyRetention deletes it in batches (to avoid API rate limits) once it
	// has counted the logs.
	return &retentionPlan{toDelete: c.withoutProtected(toDelete), all: backups}
}

// applySimpleRetention applies simple count-based retention policy and returns the
// plan, nil when there is nothing to delete.
func (c *CloudStorage) applySimpleRetention(backups []*types.BackupMetadata, maxBackups int) *retentionPlan {
	if maxBackups <= 0 {
		c.logger.Debug("Retention disabled for cloud storage (maxBackups = %d)", maxBackups)
		return nil
	}

	eligible, inert := partitionRetentionEligible(backups)
	c.retTally.skipped = logRetentionSkipped(c.logger, "Cloud Storage", inert)
	backups = eligible

	totalBackups := len(backups)
	if totalBackups <= maxBackups {
		c.logger.Debug("Cloud storage: %d backups (within retention limit of %d)", totalBackups, maxBackups)
		return nil
	}

	// Calculate how many to delete
	toDelete := totalBackups - maxBackups
	c.logger.Debug("Simple retention -> current: %d, limit: %d, to_delete: %d",
		totalBackups, maxBackups, toDelete)
	logRetentionScale(c.logger, totalBackups, maxBackups)

	// The expired backups, oldest first (the list is sorted newest first), as the
	// folder destinations delete them: a pass stopped midway has removed the oldest
	// and kept the newer ones.
	oldBackups := slices.Clone(backups[maxBackups:])
	slices.Reverse(oldBackups)

	// The plan: ApplyRetention deletes it in batches (to avoid API rate limits) once it
	// has counted the logs.
	return &retentionPlan{toDelete: c.withoutProtected(oldBackups), all: backups}
}

// deleteBatched deletes backups in batches to avoid API rate limits. all is every
// backup the policy looked at: its count is the total, and its archives name the
// logs counted as this destination's. backups is the plan, already without the archives
// retention protects. initialLogs is the count of logs, made by the caller before the
// pass budget started (-1 when there is none).
func (c *CloudStorage) deleteBatched(ctx context.Context, backups []*types.BackupMetadata, all []*types.BackupMetadata, initialLogs int) (int, error) {
	totalBackups := len(all)
	deleted := 0
	logsDeleted := 0
	c.retTally.planned = len(backups)
	batchSize := c.config.CloudBatchSize
	batchPause := time.Duration(c.config.CloudBatchPause) * time.Second

	for i, backup := range backups {
		if err := ctx.Err(); err != nil {
			if retentionBudgetSpent(ctx) {
				c.stopForBudget(len(backups) - i)
				break
			}
			return deleted, err
		}

		c.logger.Debug("Deleting old backup: %s (created: %s)",
			backup.BackupFile,
			backup.Timestamp.Format("2006-01-02 15:04:05"))

		logDeleted, err := c.deleteBackupInternal(ctx, backup.BackupFile)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil && err == ctxErr {
				// Cancelled before this backup was touched: stop as the check above
				// does, without counting it as not deleted.
				if retentionBudgetSpent(ctx) {
					c.stopForBudget(len(backups) - i)
					break
				}
				return deleted, ctxErr
			}
			if !errors.Is(err, errBackupSidecarDeleteOnly) {
				// The backup archive itself is still present; do not count it.
				c.logger.Debug("Cloud Storage: retention - left %s in place: %v", backup.BackupFile, err)
				c.retTally.notDeleted++
				continue
			}
			// The archive is gone, only sidecars remained: count it as deleted but
			// warn about the leftover associated files. The cause says which of the
			// two happened, so the line only names the backup.
			c.logger.Debug("Cloud Storage: retention - left files behind from %s: %v", backup.BackupFile, err)
			c.retTally.leftBehind++
		}

		deleted++
		c.retTally.removed = append(c.retTally.removed, backup.BackupFile)
		if logDeleted {
			logsDeleted++
		}

		// Pause after each batch to avoid API rate limits
		if batchSize > 0 && deleted%batchSize == 0 && i < len(backups)-1 {
			// The pause is part of the budget: it never runs past a deadline.
			pause := batchPause
			if deadline, ok := ctx.Deadline(); ok {
				pause = max(min(pause, time.Until(deadline)), 0)
			}
			c.logger.Debug("Batch of %d deletions completed, pausing for %v to avoid API rate limits",
				batchSize, pause)
			c.sleep(pause)
		}
	}

	remaining := max(totalBackups-deleted, 0)

	// The budget may have ended during the last deletion, with nothing left to attempt.
	if retentionBudgetSpent(ctx) {
		c.noteBudgetStop()
	}

	if logsRemaining, ok := computeRemaining(initialLogs, logsDeleted); ok {
		c.logger.Debug("Cloud storage retention applied: deleted %d backups (logs deleted: %d), %d backups remaining (%d logs remaining)",
			deleted, logsDeleted, remaining, logsRemaining)
		c.lastRet = RetentionSummary{
			BackupsDeleted:   deleted,
			BackupsRemaining: remaining,
			LogsDeleted:      logsDeleted,
			LogsRemaining:    logsRemaining,
			HasLogInfo:       true,
		}
	} else {
		c.logger.Debug("Cloud storage retention applied: deleted %d backups (logs deleted: %d), %d backups remaining",
			deleted, logsDeleted, remaining)
		c.lastRet = RetentionSummary{
			BackupsDeleted:   deleted,
			BackupsRemaining: remaining,
			LogsDeleted:      logsDeleted,
			HasLogInfo:       false,
		}
	}

	return deleted, nil
}

// LastRetentionSummary returns the latest retention summary.
// See RetentionReporter (storage.go) for what the value is worth and when.
func (c *CloudStorage) LastRetentionSummary() RetentionSummary {
	s := c.lastRet
	s.ScopeValid, s.Owned, s.PassCompleted = c.scopeValid, c.scopeOwned, c.lastRetCompleted
	c.retTally.apply(&s)
	return s
}

// GetStats returns storage statistics
func (c *CloudStorage) GetStats(ctx context.Context) (stats *StorageStats, err error) {
	done := logging.DebugStart(c.logger, "cloud stats", "remote=%s", c.remoteLabel())
	defer func() { done(err) }()
	logging.DebugStep(c.logger, "cloud stats", "listing backups")
	backups, err := c.List(ctx)
	if err != nil {
		c.logger.Debug("Cloud storage - failed to get stats: %v", err)
		return nil, err
	}

	// Only this host's backups are counted: the listing matches every hostname, and
	// List reads no manifest, so the owners are looked up as retention looks them up
	// (one rclone cat per archive, under the management budget).
	if err := c.resolveRetentionOwners(ctx, backups); err != nil {
		c.logger.Debug("Cloud storage - stats unavailable, the owners of the backups were not read: %v", err)
		return nil, err
	}
	stats = ownedStorageStats(backups, retentionIdentity{hostname: c.hostname, aliases: c.hostAliases, serverID: c.serverID})
	stats.FilesystemType = FilesystemType("rclone-" + c.backendLabel())
	logging.DebugStep(c.logger, "cloud stats", "backups=%d of %d listed, size=%s", stats.TotalBackups, stats.ListedBackups, utils.FormatBytes(stats.TotalSize))

	return stats, nil
}

func (c *CloudStorage) ensureRemoteSnapshot(ctx context.Context) {
	c.remoteFilesMu.RLock()
	hasSnapshot := c.remoteFiles != nil
	c.remoteFilesMu.RUnlock()
	if hasSnapshot {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := c.List(ctx); err != nil && c.logger != nil {
		c.logger.Debug("Cloud storage: unable to refresh remote snapshot: %v", err)
	}
}

func (c *CloudStorage) setRemoteSnapshot(entries map[string]struct{}) {
	c.remoteFilesMu.Lock()
	c.remoteFiles = entries
	c.remoteFilesMu.Unlock()
}

func (c *CloudStorage) remoteFileExists(name string) (exists bool, snapshotReady bool) {
	normalized := normalizeRemoteRelativePath(name)
	if normalized == "" {
		return false, false
	}
	c.remoteFilesMu.RLock()
	defer c.remoteFilesMu.RUnlock()
	if c.remoteFiles == nil {
		return true, false
	}
	_, ok := c.remoteFiles[normalized]
	return ok, true
}

func (c *CloudStorage) removeRemoteSnapshotEntry(name string) {
	normalized := normalizeRemoteRelativePath(name)
	if normalized == "" {
		return
	}
	c.remoteFilesMu.Lock()
	defer c.remoteFilesMu.Unlock()
	if c.remoteFiles != nil {
		delete(c.remoteFiles, normalized)
	}
}

func (c *CloudStorage) isCloudLogPathUnavailable() bool {
	c.logPathMu.Lock()
	defer c.logPathMu.Unlock()
	return c.logPathMissing
}

func (c *CloudStorage) markCloudLogPathMissing(base, msg string) {
	// Reached only from countLogFiles, at the start of a retention pass: the fact
	// sits under "Applying retention policy...", and every log the pass then cannot
	// delete counts toward "Logs deleted: 0 of <K>".
	c.logPathMu.Lock()
	alreadyMissing := c.logPathMissing
	if !alreadyMissing {
		c.logPathMissing = true
	}
	c.logPathMu.Unlock()
	if alreadyMissing || c.logger == nil {
		return
	}
	// The caller only reaches here when rclone's message both parses as object-not
	// -found AND names a directory, so quoting it on the warning repeated what the
	// line already said, in rclone's log format and under rclone's clock. It is kept
	// at Debug, where the exact wording is worth having.
	if message := strings.TrimSpace(msg); message != "" {
		c.logger.Debug("Cloud logs: rclone reported %q for %s", message, base)
	}
	c.logger.Debug("Cloud Storage: logs - %s does not exist, skipping the cleanup", base)
	c.logger.Info("  Log folder not found: %s", base)
}

func (c *CloudStorage) markCloudLogPathAvailable() {
	c.logPathMu.Lock()
	c.logPathMissing = false
	c.logPathMu.Unlock()
}

// managementTimeout is the per-op ceiling for deadline-less management/query rclone
// calls: the operator's RCLONE_TIMEOUT_OPERATION when positive, else the floor. It is
// never <=0, so it can never produce an already-expired WithTimeout.
func (c *CloudStorage) managementTimeout() time.Duration {
	if c != nil && c.config != nil && c.config.RcloneTimeoutOperation > 0 {
		return time.Duration(c.config.RcloneTimeoutOperation) * time.Second
	}
	return cloudManagementTimeoutFloor
}

// boundManagementCtx floors a DEADLINE-LESS ctx with managementTimeout so a wedged
// rclone metadata op cannot hang the run forever (issue #242). It NEVER shortens a
// ctx that already carries a deadline, so nested management calls share one budget
// and are not double-bounded. Apply it ONLY to management/query ops, never to the
// upload/verify path (an RCLONE_TIMEOUT_OPERATION=0 upload must stay unbounded).
func (c *CloudStorage) boundManagementCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.managementTimeout())
}

// rcloneOutput is what one rclone call printed, the two streams kept apart. stdout is
// the data the callers parse (listings, sizes, hashes, file contents); stderr is
// rclone's own messages, NOTICE and ERROR lines, which are never data: a "NOTICE: Config
// file ... not found" printed before a listing was read as its first size or filename
// when the two were merged.
type rcloneOutput struct {
	stdout []byte
	stderr []byte
}

// transcript is everything rclone printed, stdout then stderr: the text a failed call
// is classified and reported with. rclone writes the reason on stderr and closes a
// failed command with it, so it stays the last line.
func (o rcloneOutput) transcript() []byte {
	if len(o.stderr) == 0 {
		return o.stdout
	}
	if len(o.stdout) == 0 {
		return o.stderr
	}
	text := make([]byte, 0, len(o.stdout)+1+len(o.stderr))
	text = append(text, o.stdout...)
	if o.stdout[len(o.stdout)-1] != '\n' {
		text = append(text, '\n')
	}
	return append(text, o.stderr...)
}

func (c *CloudStorage) exec(ctx context.Context, name string, args ...string) (rcloneOutput, error) {
	if name != "rclone" {
		return rcloneOutput{}, fmt.Errorf("cloud storage may only execute rclone, got %q", name)
	}
	if err := validateRcloneArgs(args); err != nil {
		return rcloneOutput{}, err
	}
	var (
		out rcloneOutput
		err error
	)
	switch {
	case c.execCommand != nil:
		var stdout []byte
		stdout, err = c.execCommand(ctx, name, args...)
		out = rcloneOutput{stdout: stdout}
	case c.runCommand != nil:
		out, err = c.runCommand(ctx, name, args...)
	default:
		out, err = defaultRunCommand(ctx, name, args...)
	}
	if err == nil && c.logger != nil {
		if notice := strings.TrimSpace(string(out.stderr)); notice != "" {
			subcommand := ""
			if len(args) > 0 {
				subcommand = args[0]
			}
			c.logger.Debug("rclone %s wrote to stderr while succeeding (not read as data): %s", subcommand, stripRcloneTimestamps(notice))
		}
	}
	return out, err
}

func (c *CloudStorage) callWaitForRetry(ctx context.Context, d time.Duration) error {
	if c.waitForRetry != nil {
		return c.waitForRetry(ctx, d)
	}
	return nil
}

func defaultRunCommand(ctx context.Context, name string, args ...string) (rcloneOutput, error) {
	return runCommandCapped(ctx, rcloneOutputCap(args), name, args...)
}

// rcloneOutputCap is the most stdout kept from the rclone call args: a manifest read
// ("rclone cat") is capped like every other manifest read, the others are not.
func rcloneOutputCap(args []string) int64 {
	if len(args) > 0 && args[0] == "cat" {
		return backup.MaxManifestBytes
	}
	return 0
}

// cappedBuffer keeps what it is given up to limit bytes. The first write past the cap is
// refused and stops the command, so a remote object that never ends is not read on.
type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int64
	overflow bool
	stop     context.CancelFunc
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if int64(b.buf.Len()+len(p)) > b.limit {
		b.overflow = true
		b.stop()
		return 0, safefs.ErrTooLarge
	}
	return b.buf.Write(p)
}

// runCommandCapped is defaultRunCommand with stdout limited to limit bytes (0: no
// limit). Past the limit rclone is stopped and the call fails with safefs.ErrTooLarge.
func runCommandCapped(ctx context.Context, limit int64, name string, args ...string) (rcloneOutput, error) {
	runCtx := ctx
	stop := context.CancelFunc(func() {})
	if limit > 0 {
		runCtx, stop = context.WithCancel(ctx)
		defer stop()
	}
	cmd, err := safeexec.CommandContext(runCtx, name, args...)
	if err != nil {
		return rcloneOutput{}, err
	}
	// Once ctx is cancelled/expired the process gets SIGTERM; WaitDelay then bounds
	// how long Wait blocks for it to exit / for orphaned pipes to drain before it is
	// SIGKILLed and they are force-closed. Unlike osCommandRunner.Run (deps.go) we deliberately do
	// NOT swallow exec.ErrWaitDelay to nil: a WaitDelay-killed rclone is an INCOMPLETE
	// upload/op, and rcloneCopy/uploadWithRetry/verify rely on a non-nil error to
	// retry or fail rather than record a phantom success. Run returns ErrWaitDelay as a
	// non-nil error, so we propagate it unchanged.
	cmd.WaitDelay = cloudExecWaitDelay
	// SIGTERM first, not the default SIGKILL: rclone 1.63 and later then remove the
	// "<name>.<hash>.partial" of an upload they did not finish, which a SIGKILL
	// leaves on the remote. One that does not exit within WaitDelay is SIGKILLed.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	var capped *cappedBuffer
	if limit > 0 {
		capped = &cappedBuffer{limit: limit, stop: stop}
		cmd.Stdout = capped
	} else {
		cmd.Stdout = &stdout
	}
	cmd.Stderr = &stderr
	err = cmd.Run()
	if capped != nil {
		stdout = capped.buf
		if capped.overflow {
			return rcloneOutput{stdout: stdout.Bytes(), stderr: stderr.Bytes()}, fmt.Errorf("rclone output %w (%d bytes)", safefs.ErrTooLarge, limit)
		}
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && ctx.Err() != nil && exitErr.ExitCode() == rcloneTerminatedExitCode {
		err = &rcloneTerminatedError{err: err}
	}
	return rcloneOutput{stdout: stdout.Bytes(), stderr: stderr.Bytes()}, err
}

// rcloneTerminatedExitCode is the status rclone exits with once it has handled the
// SIGTERM defaultRunCommand sends (128 + SIGTERM, measured with rclone 1.75.2): it
// cleans up and exits instead of dying by the signal.
const rcloneTerminatedExitCode = 128 + int(syscall.SIGTERM)

// rcloneTerminatedError is an rclone that exited after the SIGTERM a done ctx sent it.
// Its text is the one a process killed by SIGTERM has: as a plain "exit status 143"
// the cause helpers would skip it and show rclone's last line, typically a NOTICE,
// and the stop would appear on no line.
type rcloneTerminatedError struct {
	err error
}

func (e *rcloneTerminatedError) Error() string { return "signal: terminated" }

func (e *rcloneTerminatedError) Unwrap() error { return e.err }

func normalizeRemoteRelativePath(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || name == "." {
		return ""
	}
	clean := path.Clean(name)
	for strings.HasPrefix(clean, "./") {
		clean = strings.TrimPrefix(clean, "./")
	}
	clean = strings.TrimPrefix(clean, "/")
	if clean == "." || clean == "" {
		return ""
	}
	if strings.HasPrefix(clean, "..") {
		return filepath.Base(clean)
	}
	return clean
}

func isRcloneObjectNotFound(msg string) bool {
	if msg == "" {
		return false
	}
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "object not found") ||
		strings.Contains(lower, "file not found") ||
		strings.Contains(lower, "directory not found") ||
		strings.Contains(lower, "doesn't exist")
}
