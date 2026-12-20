package checks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/ui/theme"
)

// createTestFile is a small indirection used by permission checks to allow tests to
// inject controlled failures (e.g., EIO) without depending on specific filesystem
// behavior. name is a directory plus a CreateTemp pattern: the default creates an
// exclusive random file there, so a symlink another host planted on a share at a
// predictable probe name is never opened.
var createTestFile = func(name string) (*os.File, error) {
	return os.CreateTemp(filepath.Dir(name), filepath.Base(name))
}
var closeTestFile = func(f *os.File) error { return f.Close() }

var (
	osStat      = os.Stat
	osLstat     = os.Lstat
	osRemove    = os.Remove
	osOpenFile  = os.OpenFile
	osMkdirAll  = os.MkdirAll
	osWriteFile = os.WriteFile
	osSymlink   = os.Symlink
	syncFile    = func(f *os.File) error { return f.Sync() }
	killFunc    = syscall.Kill

	// tempRootPath is the runtime path used by CheckTempDirectory.
	// It is a variable to allow tests to use a safe, isolated temporary directory.
	tempRootPath = filepath.Join("/tmp", "proxsave")
)

// Checker performs pre-backup validation checks
type Checker struct {
	logger *logging.Logger
	config *CheckerConfig

	// lockAcquired is true only after THIS checker successfully created the lock
	// file. ReleaseLock is a no-op unless this flag is set, so a checker that did
	// not win the lock (another backup held it, or a deferred release fired after
	// an early error before acquisition) never deletes the holder's lock file.
	lockAcquired bool
	// lockPath records the exact path of the lock file this checker created.
	lockPath string

	// pbs is the PBS storage in the two disk-space checks; nil when it is disabled.
	pbs *pbsDiskSpace
}

// pbsDiskSpace is the PBS storage as the disk-space checks see it: its free space is
// asked to the server at the moment of each check. available is nil when the storage
// was not initialized at startup: it is left out of both checks.
type pbsDiskSpace struct {
	storage   string
	minGB     float64
	available func() (float64, string)
}

// SetPBS adds the PBS storage to the two disk-space checks. available returns the free
// space of the datastore's filesystem in GB, or the short cause of the server when it
// could not be read; nil means the storage was not initialized at startup.
func (c *Checker) SetPBS(storage string, minGB float64, available func() (float64, string)) {
	if c == nil {
		return
	}
	c.pbs = &pbsDiskSpace{storage: storage, minGB: minGB, available: available}
}

// checkPBSDiskSpace is the PBS entry of a disk-space check: the server is asked now.
// required is what this check needs; rule, when set, explains how it was computed. It
// returns whether the block ended with a warning.
func (c *Checker) checkPBSDiskSpace(required float64, rule string) bool {
	p := c.pbs
	if p == nil || p.minGB <= 0 {
		return false
	}
	if p.available == nil {
		c.logger.Debug("pbs disk space: skipped, storage not initialized")
		return false
	}
	c.logger.Debug("Checking disk space on PBS: storage %s", p.storage)
	availableGB, cause := p.available()
	if cause != "" {
		c.logger.Debug("PBS disk space check failed (storage %s): %s", p.storage, cause)
		c.logger.Info("PBS disk space: %s", p.storage)
		c.logger.Info("  PBS server: %s", cause)
		c.logger.Warning("%s PBS disk space: not checked", theme.SymbolWarning)
		return true
	}
	c.logger.Debug("PBS: %.2f GB available, %.2f GB required", availableGB, required)
	if availableGB >= required {
		return false
	}
	c.logger.Info("PBS disk space: %s", p.storage)
	c.logger.Info("  Available: %.2f GB", availableGB)
	c.logger.Info("  Required: %.2f GB", required)
	if rule != "" {
		c.logger.Info("  Rule: %s", rule)
	}
	c.logger.Warning("%s PBS disk space: insufficient, upload may fail", theme.SymbolWarning)
	return true
}

// DisableCloud globally disables cloud-related checks for this checker.
// It is used when the Go pipeline determines that cloud storage is unavailable
// and should be treated as disabled for the rest of the run.
func (c *Checker) DisableCloud() {
	if c == nil || c.config == nil {
		return
	}
	c.config.CloudEnabled = false
	c.config.CloudPath = ""
}

// DisableSecondary is DisableCloud for the secondary destination: the storage
// initialization could not create its backend, so the run treats it as disabled.
func (c *Checker) DisableSecondary() {
	if c == nil || c.config == nil {
		return
	}
	c.config.SecondaryEnabled = false
	c.config.SecondaryPath = ""
}

// CheckerConfig holds configuration for pre-backup checks
type CheckerConfig struct {
	BackupPath          string
	LogPath             string
	SecondaryPath       string
	SecondaryEnabled    bool
	CloudPath           string
	CloudEnabled        bool
	MinDiskPrimaryGB    float64
	MinDiskSecondaryGB  float64
	MinDiskCloudGB      float64
	SafetyFactor        float64 // Multiplier for estimated size (e.g., 1.5 = 50% buffer)
	FsIoTimeout         time.Duration
	LockDirPath         string
	LockFilePath        string
	MaxLockAge          time.Duration
	SkipPermissionCheck bool
	DryRun              bool
}

// Validate checks if the checker configuration is valid
func (c *CheckerConfig) Validate() error {
	if c.BackupPath == "" {
		return fmt.Errorf("backup path cannot be empty")
	}
	if c.LogPath == "" {
		return fmt.Errorf("log path cannot be empty")
	}
	c.LockDirPath = cmp.Or(c.LockDirPath, c.BackupPath)
	if c.MinDiskPrimaryGB < 0 {
		return fmt.Errorf("primary minimum disk space cannot be negative")
	}
	if c.MinDiskSecondaryGB < 0 {
		return fmt.Errorf("secondary minimum disk space cannot be negative")
	}
	if c.MinDiskCloudGB < 0 {
		return fmt.Errorf("cloud minimum disk space cannot be negative")
	}
	if c.SafetyFactor < 1.0 {
		return fmt.Errorf("safety factor must be >= 1.0, got %.2f", c.SafetyFactor)
	}
	if c.FsIoTimeout < 0 {
		return fmt.Errorf("filesystem I/O timeout must be >= 0")
	}
	if c.MaxLockAge <= 0 {
		return fmt.Errorf("max lock age must be positive")
	}
	return nil
}

// CheckResult holds the result of a validation check
type CheckResult struct {
	Name    string
	Passed  bool
	Message string
	Error   error
	Code    string
}

// NewChecker creates a new pre-backup checker
func NewChecker(logger *logging.Logger, config *CheckerConfig) *Checker {
	return &Checker{
		logger: logger,
		config: config,
	}
}

// ShouldSkipPermissionCheck returns true if permission checks should be skipped
func (c *Checker) ShouldSkipPermissionCheck() bool {
	return c.config.SkipPermissionCheck
}

// RunAllChecks performs all pre-backup validation checks
// Order is important: directories must exist before we can check disk space,
// permissions, or create lock files in those directories
func (c *Checker) RunAllChecks(ctx context.Context) ([]CheckResult, error) {
	c.logger.Debug("Running pre-backup validation checks")

	var results []CheckResult

	// 1. Check directories FIRST - they must exist for all other checks
	dirResult := c.CheckDirectories()
	results = append(results, dirResult)
	if !dirResult.Passed {
		return results, fmt.Errorf("directory check failed: %s", dirResult.Message)
	}

	// 1.5. Check temp directory - verify /tmp/proxsave is usable
	tempDirResult := c.CheckTempDirectory()
	results = append(results, tempDirResult)
	if !tempDirResult.Passed {
		return results, fmt.Errorf("temp directory check failed: %s", tempDirResult.Message)
	}

	// 2. Check disk space - now that we know directories exist
	diskResult := c.CheckDiskSpace()
	results = append(results, diskResult)
	if !diskResult.Passed {
		return results, fmt.Errorf("disk space check failed: %s", diskResult.Message)
	}

	// 3. Check permissions - verify we can write to directories
	if !c.config.SkipPermissionCheck {
		permResult := c.CheckPermissions()
		results = append(results, permResult)
		if !permResult.Passed {
			return results, fmt.Errorf("permissions check failed: %s", permResult.Message)
		}
	}

	// 4. Check lock file LAST - only after all other prerequisites are met
	// This prevents creating lock files in non-existent or unwritable directories
	lockResult := c.CheckLockFile()
	results = append(results, lockResult)
	if !lockResult.Passed {
		return results, fmt.Errorf("lock file check failed: %s", lockResult.Message)
	}

	c.logger.Debug("All pre-backup checks passed")
	return results, nil
}

// CheckDiskSpace verifies sufficient disk space is available
func (c *Checker) CheckDiskSpace() CheckResult {
	result := CheckResult{
		Name:   "Disk Space",
		Passed: false,
	}
	paths := []struct {
		label    string
		path     string
		enabled  bool
		min      float64
		critical bool
	}{
		{"Primary", c.config.BackupPath, true, c.config.MinDiskPrimaryGB, true},
		{"Secondary", c.config.SecondaryPath, c.config.SecondaryEnabled, c.config.MinDiskSecondaryGB, false},
		{"Cloud", c.config.CloudPath, c.config.CloudEnabled, c.config.MinDiskCloudGB, false},
	}

	var warned []string

	for _, entry := range paths {
		if !entry.enabled || entry.path == "" || entry.min <= 0 {
			continue
		}
		c.logger.Debug("Checking disk space on %s: %s", entry.label, entry.path)
		if entry.critical {
			if err := c.checkSingleDisk(entry.label, entry.path, entry.min); err != nil {
				result.Error = err
				result.Message = err.Error()
				c.logger.Error("%s", result.Message)
				return result
			}
			continue
		}

		// A copy destination below its threshold does not stop the backup: the block
		// says where, how much there is and how much is needed, then the outcome.
		availableGB, err := c.diskSpaceGB(entry.path)
		if err != nil {
			c.logDiskNotChecked(entry.label, entry.path, err)
			warned = append(warned, entry.label)
			continue
		}
		c.logger.Debug("%s: %.2f GB available, %.2f GB required", entry.label, availableGB, entry.min)
		if availableGB < entry.min {
			c.logDiskInsufficient(entry.label, entry.path, availableGB, entry.min, "")
			warned = append(warned, entry.label)
		}
	}
	if c.pbs != nil && c.checkPBSDiskSpace(c.pbs.minGB, "") {
		warned = append(warned, "PBS")
	}

	result.Passed = true
	if len(warned) > 0 {
		c.logger.Debug("Disk space: primary OK, warnings on %s", strings.Join(warned, ", "))
		c.logger.Info("Disk space warnings: %s", strings.Join(warned, ", "))
		result.Message = "Primary disk space OK"
	} else {
		result.Message = "Sufficient disk space on all configured destinations"
	}
	c.logger.Debug("%s", result.Message)
	return result
}

// logDiskInsufficient prints the block of a copy destination below its threshold. rule,
// when set, explains how the requirement was computed.
func (c *Checker) logDiskInsufficient(label, path string, availableGB, requiredGB float64, rule string) {
	c.logger.Info("%s disk space: %s", label, path)
	c.logger.Info("  Available: %.2f GB", availableGB)
	c.logger.Info("  Required: %.2f GB", requiredGB)
	if rule != "" {
		c.logger.Info("  Rule: %s", rule)
	}
	c.logger.Warning("%s %s disk space: insufficient, copy may fail", theme.SymbolWarning, label)
}

// logDiskNotChecked prints the block of a copy destination whose free space could not
// be read (statfs failed or timed out on a dead mount). The full error stays in DEBUG.
func (c *Checker) logDiskNotChecked(label, path string, err error) {
	c.logger.Debug("%s disk space check failed (%s): %v", label, path, err)
	c.logger.Info("%s disk space: %s", label, path)
	c.logger.Info("  Mount: %s", safefs.SystemErrorText(err))
	c.logger.Warning("%s %s disk space: not checked", theme.SymbolWarning, label)
}

type lockFileMetadata struct {
	PID            int
	Host           string
	Timestamp      string
	StartTime      uint64
	StartTimeKnown bool
}

func parseLockFileMetadata(content []byte) lockFileMetadata {
	meta := lockFileMetadata{}
	for line := range strings.SplitSeq(string(content), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "pid="):
			if pid, err := strconv.Atoi(strings.TrimPrefix(line, "pid=")); err == nil && pid > 0 {
				meta.PID = pid
			}
		case strings.HasPrefix(line, "host="):
			meta.Host = strings.TrimSpace(strings.TrimPrefix(line, "host="))
		case strings.HasPrefix(line, "time="):
			meta.Timestamp = strings.TrimSpace(strings.TrimPrefix(line, "time="))
		case strings.HasPrefix(line, "starttime="):
			if v, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "starttime=")), 10, 64); err == nil {
				meta.StartTime = v
				meta.StartTimeKnown = true
			}
		}
	}
	return meta
}

// lockOwnerReused reports whether the alive pid recorded in meta is provably a
// DIFFERENT process than the one that wrote the lock (its start-time no longer
// matches). It returns false when reuse cannot be proven (an old-format lock with
// no recorded start-time, or an unreadable current start-time), so a live lock is
// never wrongly removed.
func lockOwnerReused(meta lockFileMetadata) bool {
	if !meta.StartTimeKnown {
		return false
	}
	cur, ok := procStartTimeFunc(meta.PID)
	if !ok {
		return false
	}
	return cur != meta.StartTime
}

func sameHost(a, b string) bool {
	a = strings.ToLower(strings.TrimSpace(a))
	b = strings.ToLower(strings.TrimSpace(b))
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	short := func(s string) string {
		if idx := strings.IndexByte(s, '.'); idx > 0 {
			return s[:idx]
		}
		return s
	}
	return short(a) == short(b)
}

// CheckLockFile checks for stale lock files and creates a new lock
// CheckCodeBackupInProgress marks a lock-file check that failed because another
// backup is actively running. It is a benign concurrency skip, not a real
// failure, so callers can treat it differently (no failure notification).
const CheckCodeBackupInProgress = "BACKUP_IN_PROGRESS"

func (c *Checker) CheckLockFile() CheckResult {
	result := CheckResult{
		Name:   "Lock File",
		Passed: false,
	}

	lockPath := c.config.LockFilePath
	if lockPath == "" {
		lockPath = filepath.Join(c.config.LockDirPath, ".backup.lock")
	}
	c.logger.Debug("Lock file path: %s", lockPath)

	info, statErr := osStat(lockPath)
	if statErr != nil && !os.IsNotExist(statErr) {
		result.Error = fmt.Errorf("failed to stat lock file: %w", statErr)
		result.Message = result.Error.Error()
		return result
	}

	// Check if lock file exists
	if statErr == nil {
		age := time.Since(info.ModTime())

		formatInProgress := func(age time.Duration, meta lockFileMetadata) string {
			result.Code = CheckCodeBackupInProgress
			parts := []string{fmt.Sprintf("lock age: %v", age)}
			if meta.PID > 0 {
				parts = append(parts, fmt.Sprintf("pid=%d", meta.PID))
			}
			if meta.Host != "" {
				parts = append(parts, fmt.Sprintf("host=%s", meta.Host))
			}
			if meta.Timestamp != "" {
				parts = append(parts, fmt.Sprintf("time=%s", meta.Timestamp))
			}
			return "Another backup is in progress (" + strings.Join(parts, ", ") + ")"
		}

		var meta lockFileMetadata
		if content, rerr := readLockFileContent(lockPath); rerr == nil {
			meta = parseLockFileMetadata(content)
		} else {
			c.logger.Debug("Failed to read lock file %s: %v", lockPath, rerr)
		}

		hostname, _ := os.Hostname()
		if meta.PID > 0 && sameHost(meta.Host, hostname) {
			// Only perform PID liveness checks when the lock host matches the current host.
			// This avoids false positives/negatives when the lock file resides on shared storage.
			killErr := killFunc(meta.PID, 0)
			if killErr == nil || errors.Is(killErr, syscall.EPERM) {
				// pid alive on this host. Confirm it is still the SAME process that
				// wrote the lock; a reused pid (start-time changed) means the lock is
				// stale and must not block a new backup.
				if lockOwnerReused(meta) {
					c.logger.Warning("Removing stale lock file (pid %d reused, age: %v)", meta.PID, age)
					if err := osRemove(lockPath); err != nil {
						result.Error = fmt.Errorf("failed to remove stale lock: %w", err)
						result.Message = result.Error.Error()
						return result
					}
					// fall through to create a fresh lock below
				} else {
					result.Message = formatInProgress(age, meta)
					// Debug, not Error: the caller's logResult already renders this
					// exact fact as the one red "✗ Lock File (BACKUP_IN_PROGRESS)"
					// line; a second bare ERROR recapped errors=2 for one skip.
					c.logger.Debug("%s", result.Message)
					return result
				}
			} else if errors.Is(killErr, syscall.ESRCH) {
				c.logger.Warning("Removing stale lock file (pid %d not running, age: %v)", meta.PID, age)
				if err := osRemove(lockPath); err != nil {
					result.Error = fmt.Errorf("failed to remove stale lock: %w", err)
					result.Message = result.Error.Error()
					return result
				}
			} else {
				// Unexpected error: fall back to age-based detection.
				c.logger.Debug("Lock file liveness check failed (pid=%d): %v", meta.PID, killErr)
				if age > c.config.MaxLockAge {
					c.logger.Warning("Removing stale lock file (age: %v)", age)
					if err := osRemove(lockPath); err != nil {
						result.Error = fmt.Errorf("failed to remove stale lock: %w", err)
						result.Message = result.Error.Error()
						return result
					}
				} else {
					result.Message = formatInProgress(age, meta)
					c.logger.Debug("%s", result.Message) // see the Debug note above
					return result
				}
			}
		} else if age > c.config.MaxLockAge {
			// Stale lock file, remove it
			c.logger.Warning("Removing stale lock file (age: %v)", age)
			if err := osRemove(lockPath); err != nil {
				result.Error = fmt.Errorf("failed to remove stale lock: %w", err)
				result.Message = result.Error.Error()
				return result
			}
		} else {
			result.Message = formatInProgress(age, meta)
			c.logger.Debug("%s", result.Message) // see the Debug note above
			return result
		}
	}

	// Create new lock file atomically
	if !c.config.DryRun {
		c.logger.Debug("Creating lock file with PID %d", os.Getpid())
		f, err := osOpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
		if err != nil {
			if os.IsExist(err) {
				// Lost the atomic O_EXCL create race: another backup created the lock
				// between the stat above and this create. Set the in-progress code so
				// callers treat it as a benign concurrency skip, exactly like the
				// stat-found-a-live-lock path above; otherwise this race path raises a
				// spurious failure notification.
				result.Code = CheckCodeBackupInProgress
				result.Message = "Another backup acquired the lock"
				c.logger.Debug("%s", result.Message) // see the Debug note above
				return result
			}
			result.Error = fmt.Errorf("failed to create lock file: %w", err)
			result.Message = result.Error.Error()
			return result
		}

		hostname, _ := os.Hostname()
		lockContent := fmt.Sprintf("pid=%d\nhost=%s\ntime=%s\n", os.Getpid(), hostname, time.Now().Format(time.RFC3339))
		if st, ok := procStartTimeFunc(os.Getpid()); ok {
			lockContent += fmt.Sprintf("starttime=%d\n", st)
		}
		if _, err := f.WriteString(lockContent); err != nil {
			if closeErr := f.Close(); closeErr != nil {
				c.logger.Warning("Failed to close lock file %s: %v", lockPath, closeErr)
			}
			c.removePartialLockFile(lockPath)
			result.Error = fmt.Errorf("failed to write lock file: %w", err)
			result.Message = result.Error.Error()
			return result
		}
		if err := syncFile(f); err != nil {
			c.logger.Warning("Failed to sync lock file %s: %v", lockPath, err)
		}
		if err := f.Close(); err != nil {
			c.removePartialLockFile(lockPath)
			result.Error = fmt.Errorf("failed to close lock file: %w", err)
			result.Message = result.Error.Error()
			return result
		}

		// Record ownership: only now does this checker truly hold the lock, so a
		// later ReleaseLock is allowed to remove it.
		c.lockAcquired = true
		c.lockPath = lockPath
	} else {
		c.logger.Info("[DRY RUN] Would create lock file: %s", lockPath)
	}

	result.Passed = true
	result.Message = "Lock file acquired successfully"
	c.logger.Debug("%s", result.Message)
	return result
}

func (c *Checker) removePartialLockFile(lockPath string) {
	if err := osRemove(lockPath); err != nil && !os.IsNotExist(err) {
		c.logger.Warning("Failed to remove partial lock file %s: %v", lockPath, err)
	}
}

// removeProbe removes one permission probe file.
func (c *Checker) removeProbe(path string) {
	if err := osRemove(path); err != nil {
		c.logger.Warning("Failed to remove test file %s: %v", path, err)
	}
}

// CheckPermissions verifies write permissions on required directories
func (c *Checker) CheckPermissions() CheckResult {
	result := CheckResult{
		Name:   "Permissions",
		Passed: false,
		Code:   "PERMISSION_CHECK",
	}

	dirs := []string{c.config.BackupPath, c.config.LogPath}

	const maxAttempts = 3
	const retryDelay = 100 * time.Millisecond

	for _, dir := range dirs {
		c.logger.Debug("Checking permissions: %s", dir)
		// Check if directory is writable
		testFile := filepath.Join(dir, ".permission_test_*")

		if c.config.DryRun {
			c.logger.Debug("[DRY RUN] Would test write permission in: %s", dir)
			continue
		}

		var lastErr error

		for attempt := 1; attempt <= maxAttempts; attempt++ {
			f, err := createTestFile(testFile)
			if err == nil {
				// Every attempt has a probe of its own: remove it whatever the close says.
				probe := f.Name()
				closeErr := closeTestFile(f)
				c.removeProbe(probe)
				if closeErr != nil {
					lastErr = closeErr
					if errors.Is(closeErr, syscall.EIO) && attempt < maxAttempts {
						c.logger.Warning("I/O error while closing permission test file in %s (attempt %d/%d), will retry: %v",
							dir, attempt, maxAttempts, closeErr)
						time.Sleep(retryDelay)
						continue
					}
				} else {
					lastErr = nil
				}
				break
			}

			lastErr = err

			// Treat filesystem I/O errors as potentially transient and retry
			if errors.Is(err, syscall.EIO) && attempt < maxAttempts {
				c.logger.Warning("I/O error while testing write in %s (attempt %d/%d), will retry: %v",
					dir, attempt, maxAttempts, err)
				time.Sleep(retryDelay)
				continue
			}

			// For non-transient errors or after exhausting retries, stop retrying
			break
		}

		if lastErr != nil {
			err := lastErr
			var reason string
			code := "PERMISSION_CHECK_FAILED"

			switch {
			case errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM):
				reason = "no write permission"
				code = "PERMISSION_DENIED"
			case errors.Is(err, syscall.EROFS):
				reason = "filesystem is read-only"
				code = "FS_READONLY"
			case errors.Is(err, syscall.EIO):
				reason = "filesystem I/O error while testing write"
				code = "FS_IO_ERROR"
			default:
				reason = "failed to test write permission"
			}

			result.Code = code
			result.Error = fmt.Errorf("%s in %s: %w", reason, dir, err)
			result.Message = result.Error.Error()
			c.logger.Error("%s", result.Message)
			return result
		}

		c.logger.Debug("Directory writable: %s", dir)
	}

	result.Passed = true
	result.Message = "All directories are writable"
	c.logger.Debug("%s", result.Message)
	return result
}

// CheckDirectories verifies required directories exist
func (c *Checker) CheckDirectories() CheckResult {
	result := CheckResult{
		Name:   "Directories",
		Passed: false,
	}

	dirs := make(map[string]struct{})

	addDir := func(path string) {
		cleaned := filepath.Clean(path)
		if cleaned == "" || cleaned == "." || cleaned == "/" {
			return
		}
		dirs[cleaned] = struct{}{}
	}

	addDir(c.config.BackupPath)
	addDir(c.config.LogPath)
	addDir(c.config.LockDirPath)

	lockPath := c.config.LockFilePath
	if lockPath == "" {
		lockPath = filepath.Join(c.config.LockDirPath, ".backup.lock")
	}
	addDir(filepath.Dir(lockPath))

	for dir := range dirs {
		c.logger.Debug("Checking directory: %s", dir)
		info, err := osStat(dir)
		if err == nil {
			if !info.IsDir() {
				result.Error = fmt.Errorf("required path is not a directory: %s", dir)
				result.Message = result.Error.Error()
				c.logger.Error("%s", result.Message)
				return result
			}
			c.logger.Debug("Directory exists: %s", dir)
			continue
		}

		if !os.IsNotExist(err) {
			result.Error = fmt.Errorf("failed to stat directory %s: %w", dir, err)
			result.Message = result.Error.Error()
			c.logger.Error("%s", result.Message)
			return result
		}

		if c.config.DryRun {
			c.logger.Info("[DRY RUN] Would create directory: %s", dir)
			continue
		}

		if err := osMkdirAll(dir, 0755); err != nil {
			result.Error = fmt.Errorf("failed to create directory %s: %w", dir, err)
			result.Message = result.Error.Error()
			c.logger.Error("%s", result.Message)
			return result
		}
		c.logger.Info("Created missing directory: %s", dir)
	}

	result.Passed = true
	result.Message = "All required directories exist"
	c.logger.Debug("%s", result.Message)
	return result
}

// CheckTempDirectory verifies /tmp/proxsave exists, is writable, and supports symlinks
func (c *Checker) CheckTempDirectory() CheckResult {
	result := CheckResult{
		Name:   "Temp Directory",
		Passed: false,
	}

	tempRoot := tempRootPath
	c.logger.Debug("Checking temp directory: %s", tempRoot)

	info, err := osStat(tempRoot)
	if err != nil {
		if !os.IsNotExist(err) {
			result.Code = "STAT_FAILED"
			result.Error = fmt.Errorf("temp directory check failed - path: %s: %w", tempRoot, err)
			result.Message = result.Error.Error()
			return result
		}

		// Directory doesn't exist - create it
		c.logger.Debug("Temp directory not found, creating: %s", tempRoot)
		if err := osMkdirAll(tempRoot, 0o755); err != nil {
			result.Code = "CREATE_FAILED"
			result.Error = fmt.Errorf("temp directory creation failed - path: %s: %w", tempRoot, err)
			result.Message = result.Error.Error()
			return result
		}
		c.logger.Debug("Temp directory created: %s", tempRoot)

		info, err = osStat(tempRoot)
		if err != nil {
			result.Code = "VERIFY_FAILED"
			result.Error = fmt.Errorf("temp directory verification failed - path: %s: %w", tempRoot, err)
			result.Message = result.Error.Error()
			return result
		}
	} else {
		c.logger.Debug("Temp directory exists: %s", tempRoot)
	}

	// osStat follows symlinks, so a pre-created /tmp/proxsave pointing at an
	// attacker-controlled directory would otherwise pass. Reject a symlinked root
	// (issue #54).
	if linfo, lerr := osLstat(tempRoot); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		result.Code = "SYMLINK_REJECTED"
		result.Error = fmt.Errorf("temp path is a symlink - path: %s", tempRoot)
		result.Message = result.Error.Error()
		return result
	}

	if !info.IsDir() {
		result.Code = "NOT_DIRECTORY"
		result.Error = fmt.Errorf("temp path is not a directory - path: %s", tempRoot)
		result.Message = result.Error.Error()
		return result
	}

	// Test write permission
	c.logger.Debug("Testing write permission: %s", tempRoot)
	testFile := filepath.Join(tempRoot, ".proxsave-permission-test")
	if err := osWriteFile(testFile, []byte("test"), 0o600); err != nil {
		result.Code = "NOT_WRITABLE"
		result.Error = fmt.Errorf("temp directory not writable - path: %s: %w", tempRoot, err)
		result.Message = result.Error.Error()
		return result
	}
	defer func() { _ = osRemove(testFile) }()

	// Test symlink support
	c.logger.Debug("Testing symlink support: %s", tempRoot)
	testSymlink := filepath.Join(tempRoot, ".proxsave-symlink-test")
	if err := osSymlink(testFile, testSymlink); err != nil {
		result.Code = "NO_SYMLINK_SUPPORT"
		result.Error = fmt.Errorf("temp directory does not support symlinks - path: %s: %w", tempRoot, err)
		result.Message = result.Error.Error()
		return result
	}
	defer func() { _ = osRemove(testSymlink) }()
	if err := osRemove(testSymlink); err != nil && !os.IsNotExist(err) {
		c.logger.Warning("Failed to remove temp symlink test %s: %v", testSymlink, err)
	}

	result.Passed = true
	result.Message = fmt.Sprintf("%s writable with symlink support", tempRoot)
	return result
}

// ReleaseLock removes the lock file, but ONLY if this checker actually acquired
// it. A checker that never won the lock must not delete the shared lock file:
// doing so would remove the holder's lock and break mutual exclusion (e.g. a
// second backup that failed the "another backup is in progress" check, or a
// deferred release that fired after an early error before acquisition).
func (c *Checker) ReleaseLock() error {
	if c.config.DryRun {
		c.logger.Info("[DRY RUN] Would release lock file: %s", c.resolveLockPath())
		return nil
	}

	if !c.lockAcquired {
		c.logger.Debug("Lock not acquired by this checker; nothing to release")
		return nil
	}

	lockPath := c.lockPath
	if lockPath == "" {
		lockPath = c.resolveLockPath()
	}

	// Defense in depth: only remove the lock if we can still confirm it belongs to
	// this process. Guards against our lock having been reaped as stale and
	// re-created by another process, and against a tampered/unreadable lock: when
	// ownership cannot be confirmed we leave the file for the stale-age reaper
	// rather than risk deleting another process's lock.
	if !c.ownsLockFile(lockPath) {
		c.logger.Warning("Could not confirm ownership of lock file %s (pid=%d); leaving it in place", lockPath, os.Getpid())
		c.lockAcquired = false
		return nil
	}

	if err := osRemove(lockPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to release lock: %w", err)
	}

	c.lockAcquired = false
	c.logger.Debug("Lock file released: %s", lockPath)
	return nil
}

// resolveLockPath returns the configured lock file path, defaulting to
// <LockDirPath>/.backup.lock when no explicit path is set.
func (c *Checker) resolveLockPath() string {
	if c.config.LockFilePath != "" {
		return c.config.LockFilePath
	}
	return filepath.Join(c.config.LockDirPath, ".backup.lock")
}

// ownsLockFile reports whether the lock file at lockPath provably belongs to this
// process. ReleaseLock uses it as a defense-in-depth check before deleting the
// lock, so it FAILS CLOSED: it returns true only when the lock is already gone
// (removal is a harmless no-op) or its recorded pid/host match this process. On any
// other read/parse failure - permission, I/O, truncated or replaced content, an
// escaping symlink, or a lock with no parseable pid - ownership cannot be proven,
// so it returns false and the lock is left in place (it will be reaped later once
// it ages past MaxLockAge) rather than risk deleting a lock this process no longer
// owns.
func (c *Checker) ownsLockFile(lockPath string) bool {
	content, err := readLockFileContent(lockPath)
	if err != nil {
		if os.IsNotExist(err) {
			return true // already gone; removing it is a no-op
		}
		c.logger.Debug("Cannot verify lock ownership of %s: read failed: %v", lockPath, err)
		return false
	}

	meta := parseLockFileMetadata(content)
	if meta.PID == 0 {
		c.logger.Debug("Cannot verify lock ownership of %s: no pid recorded", lockPath)
		return false
	}

	hostname, _ := os.Hostname()
	return meta.PID == os.Getpid() && sameHost(meta.Host, hostname)
}

// readLockFileContent reads the lock file at lockPath through an *os.Root on its
// directory, so the read is confined there at the syscall level: a symlink or `..`
// in the basename cannot escape the lock directory, and the path is no longer a
// raw variable sink (resolving the gosec G304 finding structurally rather than with
// a suppression). The lock file is always a single basename inside an existing lock
// directory, so opening the directory as a root is sufficient.
func readLockFileContent(lockPath string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(lockPath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(filepath.Base(lockPath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	return io.ReadAll(f)
}

// GetDefaultCheckerConfig returns a default checker configuration
func GetDefaultCheckerConfig(backupPath, logPath, lockDir string) *CheckerConfig {
	return &CheckerConfig{
		BackupPath:          backupPath,
		LogPath:             logPath,
		SecondaryPath:       "",
		SecondaryEnabled:    false,
		CloudPath:           "",
		CloudEnabled:        false,
		MinDiskPrimaryGB:    10.0,
		MinDiskSecondaryGB:  10.0,
		MinDiskCloudGB:      10.0,
		SafetyFactor:        1.5, // 50% buffer over estimated size
		FsIoTimeout:         30 * time.Second,
		LockDirPath:         lockDir,
		LockFilePath:        filepath.Join(lockDir, ".backup.lock"),
		MaxLockAge:          2 * time.Hour,
		SkipPermissionCheck: false,
		DryRun:              false,
	}
}

// CheckDiskSpaceForEstimate checks if there's enough space for an estimated backup size
func (c *Checker) CheckDiskSpaceForEstimate(estimatedSizeGB float64) CheckResult {
	result := CheckResult{
		Name:   "Disk Space (Estimated)",
		Passed: false,
	}

	paths := []struct {
		label    string
		path     string
		enabled  bool
		min      float64
		critical bool
	}{
		{"Primary", c.config.BackupPath, true, c.config.MinDiskPrimaryGB, true},
		{"Secondary", c.config.SecondaryPath, c.config.SecondaryEnabled, c.config.MinDiskSecondaryGB, false},
		{"Cloud", c.config.CloudPath, c.config.CloudEnabled, c.config.MinDiskCloudGB, false},
	}

	hasWarnings := false

	for _, entry := range paths {
		if !entry.enabled || entry.path == "" || entry.min <= 0 {
			continue
		}
		requiredGB := math.Max(entry.min, estimatedSizeGB*c.config.SafetyFactor)

		availableGB, err := c.diskSpaceGB(entry.path)
		if err != nil {
			errMsg := fmt.Sprintf("%s disk space check failed (%s): %v", entry.label, entry.path, err)
			wrappedErr := fmt.Errorf("%s disk space check failed (%s): %w", entry.label, entry.path, err)
			if entry.critical {
				result.Error = wrappedErr
				result.Message = errMsg
				return result
			}

			c.logDiskNotChecked(entry.label, entry.path, err)
			hasWarnings = true
			continue
		}
		if availableGB < requiredGB {
			msg := fmt.Sprintf("%s disk space insufficient on %s: %.2f GB available, %.2f GB required (max of %.2f GB min, %.2f GB estimated × %.1fx)",
				entry.label, entry.path, availableGB, requiredGB, entry.min, estimatedSizeGB, c.config.SafetyFactor)
			if entry.critical {
				result.Message = msg
				result.Error = fmt.Errorf("%s", msg)
				c.logger.Error("%s", result.Message)
				return result
			}

			c.logger.Debug("%s (non-blocking)", msg)
			rule := fmt.Sprintf("larger of %.2f GB minimum and %.2f GB collected x %.1f", entry.min, estimatedSizeGB, c.config.SafetyFactor)
			c.logDiskInsufficient(entry.label, entry.path, availableGB, requiredGB, rule)
			hasWarnings = true
		}
	}
	if p := c.pbs; p != nil {
		requiredGB := math.Max(p.minGB, estimatedSizeGB*c.config.SafetyFactor)
		rule := fmt.Sprintf("larger of %.2f GB minimum and %.2f GB collected x %.1f", p.minGB, estimatedSizeGB, c.config.SafetyFactor)
		if c.checkPBSDiskSpace(requiredGB, rule) {
			hasWarnings = true
		}
	}

	result.Passed = true
	if hasWarnings {
		result.Message = fmt.Sprintf("Primary has sufficient disk space for estimated %.2f GB (warnings on secondary/cloud)",
			estimatedSizeGB)
	} else {
		result.Message = fmt.Sprintf("Sufficient disk space for estimated %.2f GB (safety factor %.1fx) on all destinations",
			estimatedSizeGB, c.config.SafetyFactor)
	}
	c.logger.Debug("%s", result.Message)
	return result
}

func (c *Checker) checkSingleDisk(label, path string, minGB float64) error {
	availableGB, err := c.diskSpaceGB(path)
	if err != nil {
		return fmt.Errorf("%s disk space check failed (%s): %w", label, path, err)
	}
	c.logger.Debug("%s: %.2f GB available, %.2f GB required", label, availableGB, minGB)
	if availableGB < minGB {
		return fmt.Errorf("%s disk space insufficient on %s: %.2f GB available, %.2f GB required",
			label, path, availableGB, minGB)
	}
	return nil
}

func (c *Checker) diskSpaceGB(path string) (float64, error) {
	timeout := time.Duration(0)
	if c != nil && c.config != nil {
		timeout = c.config.FsIoTimeout
	}
	stat, err := safefs.Statfs(context.Background(), path, timeout)
	if err != nil {
		return 0, err
	}
	return float64(stat.Bavail) * float64(stat.Bsize) / (1024 * 1024 * 1024), nil
}
