// Package backup contains collection, archive, manifest, and optimization helpers.
package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

// CollectionStats tracks statistics during backup collection
type CollectionStats struct {
	FilesProcessed int64
	FilesFailed    int64
	FilesNotFound  int64
	FilesSkipped   int64
	DirsCreated    int64
	BytesCollected int64
}

// FileSummary represents metadata about a sampled file
type FileSummary struct {
	RelativePath string    `json:"relative_path"`
	SizeBytes    int64     `json:"size_bytes"`
	SizeHuman    string    `json:"size_human"`
	ModTime      time.Time `json:"mod_time"`
}

// Collector handles backup data collection
type Collector struct {
	logger           *logging.Logger
	config           *CollectorConfig
	stats            *CollectionStats
	statsMu          sync.Mutex
	tempDir          string
	proxType         types.ProxmoxType
	dryRun           bool
	deps             CollectorDeps
	unprivilegedOnce sync.Once
	unprivilegedCtx  unprivilegedContainerContext
	// realStaging is tempDir with its symlinks resolved, stagingInfo its stat
	// (stagingRoot).
	realStagingOnce sync.Once
	realStaging     string
	stagingInfo     os.FileInfo

	// clusteredPVE records whether cluster mode was detected during PVE collection.
	clusteredPVE bool
	// standalonePVE is set only after consistent, healthy standalone observations.
	// Both topology fields are false when detection is uncertain.
	standalonePVE bool
	// pveRuntimeSkipLogged records that the PVE runtime commands skip under
	// SYSTEM_ROOT_PREFIX has been logged, so the run carries it once.
	pveRuntimeSkipLogged bool
	// stagingNoSpace is the first write into the working directory that failed for
	// lack of space; once set, the collection stops (NoteStagingWriteError).
	stagingSpaceMu sync.Mutex
	stagingNoSpace error

	// Manifest tracking for backup contents
	pbsManifest    map[string]ManifestEntry
	pveManifest    map[string]ManifestEntry
	systemManifest map[string]ManifestEntry
	// recordSystemManifest gates population of systemManifest to the system
	// collection phase; systemManifestDepth>0 means a directory walk is in
	// progress, so only the top-level target is recorded, not every nested file
	// (issue #59).
	recordSystemManifest bool
	systemManifestDepth  int
	// collectingCustomPaths is set while copying operator-supplied CUSTOM_BACKUP_PATHS,
	// during which the source walk prunes the staging workspace to avoid self-copy (#56).
	collectingCustomPaths bool

	// incomplete records a role whose collection aborted while the run carried on.
	// It exists only for the dual case, where the two halves are independent: losing
	// PBS is no reason to throw away the PVE payload that is already staged. Whatever
	// lands here is reported and written into the manifest, so a partial archive is
	// never mistaken for a whole one.
	incomplete []incompleteTarget
}

// incompleteTarget is one role that did not finish, and why.
type incompleteTarget struct {
	Target string `json:"target"`
	Reason string `json:"reason"`
}

var osSymlink = os.Symlink
var osReadlink = os.Readlink

// osOpen opens a copy source that statCopySource saw as a regular file: a swap to a
// symlink or a FIFO since then fails the open instead of following or blocking on it.
var osOpen = func(name string) (*os.File, error) {
	return safefs.OpenRegular(name, os.O_RDONLY, 0)
}
var osOpenFile = func(name string, flag int, perm os.FileMode) (io.WriteCloser, error) {
	return os.OpenFile(name, flag, perm)
}

func (c *Collector) incFilesProcessed() {
	atomic.AddInt64(&c.stats.FilesProcessed, 1)
}

func (c *Collector) incFilesFailed() {
	atomic.AddInt64(&c.stats.FilesFailed, 1)
}

func (c *Collector) incFilesNotFound() {
	atomic.AddInt64(&c.stats.FilesNotFound, 1)
}

func (c *Collector) incFilesSkipped() {
	atomic.AddInt64(&c.stats.FilesSkipped, 1)
}

func (c *Collector) incDirsCreated() {
	atomic.AddInt64(&c.stats.DirsCreated, 1)
}

func (c *Collector) addBytesCollected(delta int64) {
	if delta == 0 {
		return
	}
	atomic.AddInt64(&c.stats.BytesCollected, delta)
}

func (c *Collector) depLookPath(name string) (string, error) {
	if c.deps.LookPath != nil {
		return c.deps.LookPath(name)
	}
	return execLookPath(name)
}

func (c *Collector) depRunCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	if c.deps.RunCommand != nil {
		return c.deps.RunCommand(ctx, name, args...)
	}
	return runCommand(ctx, name, args...)
}

// depRunCommandCaptured runs a command with stdout and stderr kept apart. A Collector
// wired only with the merged-output hook falls back to it, reporting the merged text
// as stdout and no stderr.
//
// Any injected hook wins over the package-level runner: a caller that
// supplied a runner never wants a real command executed behind its back.
func (c *Collector) depRunCommandCaptured(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	if c.deps.RunCommandCaptured != nil {
		return c.deps.RunCommandCaptured(ctx, name, args...)
	}
	if c.deps.RunCommand != nil {
		out, err := c.deps.RunCommand(ctx, name, args...)
		return out, nil, err
	}
	return runCommandCaptured(ctx, name, args...)
}

type CommandSpec struct {
	Name string
	Args []string
}

func commandSpec(name string, args ...string) CommandSpec {
	return CommandSpec{Name: strings.TrimSpace(name), Args: append([]string(nil), args...)}
}

func (s CommandSpec) validate() error {
	if s.Name == "" {
		return fmt.Errorf("empty command")
	}
	if strings.ContainsAny(s.Name, `/\`) {
		return fmt.Errorf("command name must not contain path separators: %s", s.Name)
	}
	for _, arg := range s.Args {
		for _, r := range arg {
			if r == 0 {
				return fmt.Errorf("command argument contains NUL byte")
			}
		}
	}
	return nil
}

func (s CommandSpec) String() string {
	if len(s.Args) == 0 {
		return s.Name
	}
	return s.Name + " " + strings.Join(s.Args, " ")
}

func (c *Collector) depStat(path string) (os.FileInfo, error) {
	if c.deps.Stat != nil {
		return c.deps.Stat(path)
	}
	return statFunc(path)
}

func (c *Collector) depLstat(path string) (os.FileInfo, error) {
	if c.deps.Lstat != nil {
		return c.deps.Lstat(path)
	}
	return os.Lstat(path)
}

// systemPath resolves an absolute system path under an optional test prefix.
// When SystemRootPrefix is empty or "/", it returns the original path.
func (c *Collector) systemPath(path string) string {
	prefix := c.config.SystemRootPrefix
	if prefix == "" || prefix == string(filepath.Separator) {
		return path
	}
	trimmed := strings.TrimPrefix(path, string(filepath.Separator))
	return filepath.Join(prefix, trimmed)
}

// CollectorConfig holds configuration for backup collection
type CollectorConfig struct {
	// PVE-specific collection options
	BackupVMConfigs         bool
	BackupClusterConfig     bool
	BackupPVEFirewall       bool
	BackupVZDumpConfig      bool
	BackupPVEACL            bool
	BackupPVEJobs           bool
	BackupPVESchedules      bool
	BackupPVEReplication    bool
	BackupPVEBackupFiles    bool
	BackupSmallPVEBackups   bool
	MaxPVEBackupSizeBytes   int64
	PVEBackupIncludePattern string
	BackupCephConfig        bool
	CephConfigPath          string
	PveshTimeoutSeconds     int
	FsIoTimeoutSeconds      int

	// PBS-specific collection options
	BackupDatastoreConfigs     bool
	BackupPBSS3Endpoints       bool
	BackupPBSNodeConfig        bool
	BackupPBSAcmeAccounts      bool
	BackupPBSAcmePlugins       bool
	BackupPBSMetricServers     bool
	BackupPBSTrafficControl    bool
	BackupPBSNotifications     bool
	BackupPBSNotificationsPriv bool
	BackupUserConfigs          bool
	BackupRemoteConfigs        bool
	BackupSyncJobs             bool
	BackupVerificationJobs     bool
	BackupTapeConfigs          bool
	BackupPBSNetworkConfig     bool
	BackupPruneSchedules       bool
	BackupPxarFiles            bool

	// System collection options
	BackupNetworkConfigs    bool
	BackupAptSources        bool
	BackupCronJobs          bool
	BackupSystemdServices   bool
	BackupSSLCerts          bool
	BackupSysctlConfig      bool
	BackupKernelModules     bool
	BackupFirewallRules     bool
	BackupInstalledPackages bool
	BackupScriptDir         bool
	BackupCriticalFiles     bool
	BackupSSHKeys           bool
	BackupZFSConfig         bool
	BackupRootHome          bool
	BackupScriptRepository  bool
	BackupConfigFile        bool
	SystemRootPrefix        string
	HostBackupMode          bool

	// PXAR scanning tuning
	PxarDatastoreConcurrency int
	PxarFileIncludePatterns  []string
	PxarFileExcludePatterns  []string

	// Exclude patterns (glob patterns to skip)
	ExcludePatterns []string

	CustomBackupPaths []string
	BackupBlacklist   []string

	// Paths and overrides
	ScriptRepositoryPath string
	ConfigFilePath       string
	PVEConfigPath        string
	PVEClusterPath       string
	CorosyncConfigPath   string
	VzdumpConfigPath     string
	PBSConfigPath        string
	PBSDatastorePaths    []string
}

var defaultExcludePatterns = []string{
	"**/node_modules/**",
	"**/.vscode/**",
	"**/.cursor*",
	"**/.cursor-server*",
}

// Validate checks if the collector configuration is valid
func (c *CollectorConfig) Validate() error {
	if err := c.validateExcludePatterns(); err != nil {
		return err
	}

	// The system recipe always collects a baseline (kernel/hardware report info
	// plus the /home user directories) regardless of the per-category toggles, so
	// there is no "at least one option enabled" precondition to enforce here.
	c.normalizePxarConcurrency()
	if c.MaxPVEBackupSizeBytes < 0 {
		return fmt.Errorf("MAX_PVE_BACKUP_SIZE must be >= 0")
	}
	c.normalizeCommandTimeouts()
	if c.SystemRootPrefix != "" && !filepath.IsAbs(c.SystemRootPrefix) {
		return fmt.Errorf("system root prefix must be an absolute path")
	}
	if c.SystemRootPrefix != "" {
		info, err := statFunc(filepath.Clean(c.SystemRootPrefix))
		if err != nil {
			return fmt.Errorf("system root prefix %q not accessible: %w", c.SystemRootPrefix, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("system root prefix %q is not a directory", c.SystemRootPrefix)
		}
	}

	return nil
}

func (c *CollectorConfig) validateExcludePatterns() error {
	for i, pattern := range c.ExcludePatterns {
		if pattern == "" {
			return fmt.Errorf("exclude pattern at index %d is empty", i)
		}
		if _, err := filepath.Match(pattern, "test"); err != nil {
			return fmt.Errorf("invalid glob pattern at index %d: %s (error: %w)", i, pattern, err)
		}
	}
	return nil
}

func (c *CollectorConfig) normalizePxarConcurrency() {
	if c.PxarDatastoreConcurrency <= 0 {
		c.PxarDatastoreConcurrency = 3
	}
}

func (c *CollectorConfig) normalizeCommandTimeouts() {
	if c.PveshTimeoutSeconds < 0 {
		c.PveshTimeoutSeconds = 15
	}
	if c.FsIoTimeoutSeconds < 0 {
		c.FsIoTimeoutSeconds = 30
	}
}

// NewCollectorWithDeps creates a collector with explicit dependency overrides.
func NewCollectorWithDeps(logger *logging.Logger, config *CollectorConfig, tempDir string, proxType types.ProxmoxType, dryRun bool, deps CollectorDeps) *Collector {
	return &Collector{
		logger:   logger,
		config:   config,
		stats:    &CollectionStats{},
		tempDir:  tempDir,
		proxType: proxType,
		dryRun:   dryRun,
		deps:     deps,
	}
}

// GetDefaultCollectorConfig returns default collection configuration
func GetDefaultCollectorConfig() *CollectorConfig {
	return &CollectorConfig{
		// PVE-specific (all enabled by default)
		BackupVMConfigs:         true,
		BackupClusterConfig:     true,
		BackupPVEFirewall:       true,
		BackupVZDumpConfig:      true,
		BackupPVEACL:            true,
		BackupPVEJobs:           true,
		BackupPVESchedules:      true,
		BackupPVEReplication:    true,
		BackupPVEBackupFiles:    true,
		BackupSmallPVEBackups:   false,
		MaxPVEBackupSizeBytes:   0,
		PVEBackupIncludePattern: "",
		BackupCephConfig:        true,
		CephConfigPath:          "/etc/ceph",
		PveshTimeoutSeconds:     15,
		FsIoTimeoutSeconds:      30,

		// PBS-specific (all enabled by default)
		BackupDatastoreConfigs:     true,
		BackupPBSS3Endpoints:       true,
		BackupPBSNodeConfig:        true,
		BackupPBSAcmeAccounts:      true,
		BackupPBSAcmePlugins:       true,
		BackupPBSMetricServers:     true,
		BackupPBSTrafficControl:    true,
		BackupPBSNotifications:     true,
		BackupPBSNotificationsPriv: true,
		BackupUserConfigs:          true,
		BackupRemoteConfigs:        true,
		BackupSyncJobs:             true,
		BackupVerificationJobs:     true,
		BackupTapeConfigs:          true,
		BackupPBSNetworkConfig:     true,
		BackupPruneSchedules:       true,
		BackupPxarFiles:            true,

		// System collection (all enabled by default)
		BackupNetworkConfigs:    true,
		BackupAptSources:        true,
		BackupCronJobs:          true,
		BackupSystemdServices:   true,
		BackupSSLCerts:          true,
		BackupSysctlConfig:      true,
		BackupKernelModules:     true,
		BackupFirewallRules:     true,
		BackupInstalledPackages: true,
		BackupScriptDir:         true,
		BackupCriticalFiles:     true,
		BackupSSHKeys:           true,
		BackupZFSConfig:         true,
		BackupRootHome:          true,
		BackupScriptRepository:  false,
		BackupConfigFile:        true,
		SystemRootPrefix:        "",

		PxarDatastoreConcurrency: 3,
		PxarFileIncludePatterns:  nil,
		PxarFileExcludePatterns:  nil,

		ExcludePatterns:    append([]string(nil), defaultExcludePatterns...),
		CustomBackupPaths:  []string{},
		BackupBlacklist:    []string{},
		PVEConfigPath:      "/etc/pve",
		PVEClusterPath:     "/var/lib/pve-cluster",
		CorosyncConfigPath: "/etc/pve/corosync.conf",
		VzdumpConfigPath:   "/etc/vzdump.conf",
		PBSConfigPath:      "/etc/proxmox-backup",
		PBSDatastorePaths:  []string{},
	}
}

// CollectAll performs full backup collection based on Proxmox type
func (c *Collector) CollectAll(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	c.logger.Info("Starting backup collection for %s", c.proxType)
	c.logger.Debug("Collector dry-run=%v tempDir=%s", c.dryRun, c.tempDir)

	// roleErr is held rather than returned on the spot. The common system payload
	// below is independent of which hypervisor this is, and returning here skipped it:
	// a run that lost its PBS half also lost the network, storage-stack and hardware
	// snapshot it had nothing to do with (issue #315).
	var roleErr error
	switch c.proxType {
	case types.ProxmoxVE:
		c.logger.Debug("Invoking PVE-specific collectors (configs, jobs, schedules, storage metadata)")
		if err := c.CollectPVEConfigs(ctx); err != nil {
			roleErr = fmt.Errorf("PVE collection failed: %w", err)
		} else {
			c.logger.Debug("PVE-specific collection completed")
		}
	case types.ProxmoxBS:
		c.logger.Debug("Invoking PBS-specific collectors (datastores, users, namespaces, pxar metadata)")
		if err := c.CollectPBSConfigs(ctx); err != nil {
			roleErr = fmt.Errorf("PBS collection failed: %w", err)
		} else {
			c.logger.Debug("PBS-specific collection completed")
		}
	case types.ProxmoxDual:
		c.logger.Debug("Invoking dual-role collectors (PVE + PBS recipes, shared system/common once)")
		if err := c.CollectDualConfigs(ctx); err != nil {
			roleErr = fmt.Errorf("dual collection failed: %w", err)
		} else if targets := c.IncompleteTargets(); len(targets) > 0 {
			c.logger.Debug("Dual-role collection finished without %s", strings.Join(targets, ", "))
		} else {
			c.logger.Debug("Dual-role collection completed")
		}
	case types.ProxmoxUnknown:
		c.logger.Warning("Unknown Proxmox type, collecting generic system info only")
		c.logger.Debug("Skipping hypervisor-specific collection because type is unknown")
	}

	// Collect common system information (always collect)
	if err := ctx.Err(); err != nil {
		// A cancelled context ends the run, but not at the cost of what already went
		// wrong: returning the bare context error here dropped roleErr, so a log said
		// "context canceled" where the phase that actually died was named one line
		// earlier. Join keeps both reachable through errors.Is.
		if roleErr != nil {
			return errors.Join(roleErr, err)
		}
		return err
	}
	// A full working directory ends the collection wherever it happened: the system
	// recipe below turns its own errors into a warning, and past that point every write
	// fails the same way.
	if err := c.StagingNoSpaceErr(); err != nil {
		return errors.Join(roleErr, err)
	}
	c.logger.Debug("Collecting baseline system information (network/system files, commands, hardware data)")
	if err := c.CollectSystemInfo(ctx); err != nil {
		if spaceErr := c.StagingNoSpaceErr(); spaceErr != nil {
			return errors.Join(roleErr, spaceErr)
		}
		c.logger.Warning("System info collection had warnings: %v", err)
	}
	if err := c.StagingNoSpaceErr(); err != nil {
		return errors.Join(roleErr, err)
	}
	c.logger.Debug("Baseline system information collected successfully")

	if roleErr != nil {
		return roleErr
	}

	stats := c.GetStats()
	c.logger.Debug("Collection completed: %d files, %d failed, %d dirs created",
		stats.FilesProcessed, stats.FilesFailed, stats.DirsCreated)

	return nil
}

// NOTE: CollectPVEConfigs, CollectPBSConfigs, and CollectSystemInfo are now in separate files:
// - collector_pve.go
// - collector_pbs.go
// - collector_system.go

// Helper functions

func FindExcludeMatch(patterns []string, path, tempDir, systemRootPrefix string) (bool, string) {
	if len(patterns) == 0 {
		return false, ""
	}

	candidates := uniqueCandidates(path, tempDir, systemRootPrefix)
	if len(candidates) == 0 {
		return false, ""
	}

	for _, pattern := range patterns {
		for _, candidate := range candidates {
			if matchesGlob(pattern, candidate) {
				return true, pattern
			}
		}
	}
	return false, ""
}

func (c *Collector) shouldExclude(path string) bool {
	if c == nil || c.config == nil {
		return false
	}
	excluded, pattern := FindExcludeMatch(c.config.ExcludePatterns, path, c.tempDir, c.config.SystemRootPrefix)
	if excluded {
		c.logger.Debug("Excluding %s (matches pattern %s)", path, pattern)
	}
	return excluded
}

func (c *Collector) withTemporaryExcludes(extra []string, fn func() error) error {
	if fn == nil {
		return nil
	}
	if c == nil || c.config == nil || len(extra) == 0 {
		return fn()
	}

	seen := make(map[string]struct{}, len(extra))
	normalized := make([]string, 0, len(extra))
	for _, pattern := range extra {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		if _, ok := seen[pattern]; ok {
			continue
		}
		seen[pattern] = struct{}{}
		normalized = append(normalized, pattern)
	}
	if len(normalized) == 0 {
		return fn()
	}

	original := append([]string(nil), c.config.ExcludePatterns...)
	c.config.ExcludePatterns = append(c.config.ExcludePatterns, normalized...)
	defer func() { c.config.ExcludePatterns = original }()

	return fn()
}

// uniqueCandidates returns the forms of path the exclusion patterns are matched
// against. Patterns name host paths, so a path inside the staging tree tempDir is
// judged by the host path it stands for and its name only: matched by where the
// staging tree lives (/tmp/proxsave/...), '/tmp/**' or '**/proxsave/**' dropped every
// staged file.
func uniqueCandidates(path, tempDir, systemRootPrefix string) []string {
	base := filepath.Base(path)
	if tempDir != "" {
		if relTemp, err := filepath.Rel(tempDir, path); err == nil && relTemp != "." && relTemp != "" && relTemp != ".." && !strings.HasPrefix(relTemp, ".."+string(filepath.Separator)) {
			return []string{base, relTemp, filepath.Join(string(filepath.Separator), relTemp)}
		}
	}
	candidates := []string{path}
	if base != "" && base != "." && base != string(filepath.Separator) {
		candidates = append(candidates, base)
	}

	if rel, err := filepath.Rel("/", path); err == nil {
		if rel != "." && rel != "" {
			candidates = append(candidates, rel)
		}
	}

	if systemRootPrefix != "" && systemRootPrefix != string(filepath.Separator) {
		prefix := filepath.Clean(systemRootPrefix)
		clean := filepath.Clean(path)
		if clean == prefix || strings.HasPrefix(clean, prefix+string(filepath.Separator)) {
			if relPrefix, err := filepath.Rel(prefix, clean); err == nil {
				if relPrefix != "." && relPrefix != "" && relPrefix != ".." && !strings.HasPrefix(relPrefix, ".."+string(filepath.Separator)) {
					candidates = append(candidates, filepath.Join(string(filepath.Separator), relPrefix))
				}
			}
		}
	}

	seen := make(map[string]struct{}, len(candidates))
	unique := make([]string, 0, len(candidates))
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if _, ok := seen[cand]; ok {
			continue
		}
		seen[cand] = struct{}{}
		unique = append(unique, cand)
	}
	return unique
}

func matchesGlob(pattern, candidate string) bool {
	normalizedPattern := filepath.ToSlash(pattern)
	normalizedCandidate := filepath.ToSlash(candidate)

	if matched, err := filepath.Match(normalizedPattern, normalizedCandidate); err == nil && matched {
		return true
	}

	if strings.Contains(normalizedPattern, "**") {
		regexPattern := globToRegex(normalizedPattern)
		matched, err := regexp.MatchString(regexPattern, normalizedCandidate)
		if err == nil && matched {
			return true
		}
	}

	return false
}

func globToRegex(pattern string) string {
	var builder strings.Builder
	builder.WriteString("^")

	runes := []rune(pattern)
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '*':
			if i+1 < len(runes) && runes[i+1] == '*' {
				builder.WriteString(".*")
				i++
			} else {
				builder.WriteString("[^/]*")
			}
		case '?':
			builder.WriteString("[^/]")
		case '[':
			builder.WriteByte('[')
			j := i + 1
			if j < len(runes) && (runes[j] == '!' || runes[j] == '^') {
				builder.WriteByte('^')
				j++
			}
			for ; j < len(runes) && runes[j] != ']'; j++ {
				switch runes[j] {
				case '\\':
					builder.WriteString("\\\\")
				default:
					builder.WriteRune(runes[j])
				}
			}
			if j >= len(runes) {
				builder.WriteString("\\[")
			} else {
				builder.WriteByte(']')
				i = j
			}
		case '\\':
			builder.WriteString("\\\\")
		default:
			builder.WriteString(regexp.QuoteMeta(string(runes[i])))
		}
	}

	builder.WriteString("$")
	return builder.String()
}

func (c *Collector) ensureDir(path string) error {
	if c.dryRun {
		c.logger.Debug("[DRY RUN] Would create directory: %s", path)
		return nil
	}

	created := false
	if _, err := os.Stat(path); os.IsNotExist(err) {
		created = true
	}

	if err := os.MkdirAll(path, 0750); err != nil {
		c.NoteStagingWriteError(err)
		return err
	}
	if created {
		c.incDirsCreated()
	}
	return nil
}

// fsIoTimeout is the FS_IO_TIMEOUT bound of the collector's probes of storage
// paths; zero means unbounded.
func (c *Collector) fsIoTimeout() time.Duration {
	if c.config != nil && c.config.FsIoTimeoutSeconds > 0 {
		return time.Duration(c.config.FsIoTimeoutSeconds) * time.Second
	}
	return 0
}

// boundedCommandContext bounds a command that touches storage paths by timeout;
// zero leaves ctx as it is.
func (c *Collector) boundedCommandContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func preservedMode(mode os.FileMode) os.FileMode {
	return mode & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
}

// applyMetadata sets owner, mode and times of a staged directory by path, so a
// directory that is, or sits under, a staged symlink leaving the staging tree is left alone.
func (c *Collector) applyMetadata(dest string, info os.FileInfo) {
	if info == nil {
		return
	}
	if link, ok := c.stagedSymlinkAncestor(dest); ok {
		c.logger.Debug("Skipping metadata of %s: it is under %s, a symlink in the backup", dest, link)
		return
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if ok {
		if err := os.Chown(dest, int(stat.Uid), int(stat.Gid)); err != nil {
			c.logger.Debug("Failed to chown %s: %v", dest, err)
		}
	}

	if err := os.Chmod(dest, preservedMode(info.Mode())); err != nil {
		c.logger.Debug("Failed to chmod %s: %v", dest, err)
	}

	if ok {
		// ProxSave is built and released only for linux/amd64, where these
		// Timespec fields are int64; 32-bit syscall widths are unsupported.
		atime := time.Unix(stat.Atim.Sec, stat.Atim.Nsec)
		mtime := time.Unix(stat.Mtim.Sec, stat.Mtim.Nsec)
		if err := os.Chtimes(dest, atime, mtime); err != nil {
			c.logger.Debug("Failed to set timestamps on %s: %v", dest, err)
		}
	}
}

// applyMetadataHeld sets owner, mode and times through the open descriptor of the file that
// was written, so nothing a name resolves to later can receive them. The order keeps
// setuid and setgid: chown clears them, chmod puts them back.
func (c *Collector) applyMetadataHeld(f *os.File, dest string, info os.FileInfo) {
	if info == nil {
		return
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if ok {
		if err := f.Chown(int(stat.Uid), int(stat.Gid)); err != nil {
			c.logger.Debug("Failed to chown %s: %v", dest, err)
		}
	}

	if err := f.Chmod(preservedMode(info.Mode())); err != nil {
		c.logger.Debug("Failed to chmod %s: %v", dest, err)
	}

	if ok {
		// ProxSave is built and released only for linux/amd64, where these
		// Timespec fields are int64; 32-bit syscall widths are unsupported.
		atime := time.Unix(stat.Atim.Sec, stat.Atim.Nsec)
		mtime := time.Unix(stat.Mtim.Sec, stat.Mtim.Nsec)
		if err := safefs.ChtimesHeld(f, dest, atime, mtime); err != nil {
			c.logger.Debug("Failed to set timestamps on %s: %v", dest, err)
		}
	}
}

func lstatOrNil(path string) os.FileInfo {
	info, err := os.Lstat(path)
	if err != nil {
		return nil
	}
	return info
}

func (c *Collector) applyDirectoryMetadataFromSource(srcDir, destDir string) {
	if c.tempDir == "" {
		return
	}

	rel, err := filepath.Rel(c.tempDir, destDir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return
	}

	c.applyMetadata(destDir, lstatOrNil(srcDir))
}

func (c *Collector) applySymlinkOwnership(dest string, info os.FileInfo) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	if err := os.Lchown(dest, int(stat.Uid), int(stat.Gid)); err != nil {
		c.logger.Debug("Failed to lchown symlink %s: %v", dest, err)
	}
}

// recordSystemManifestEntry records a system collection target into the manifest
// (issue #59). It is a no-op outside the system collection phase and inside
// directory walks, so the manifest lists collection targets rather than every
// nested file (no bloat). pveManifestKey computes a tempDir-relative key.
func (c *Collector) recordSystemManifestEntry(dest string, entry ManifestEntry) {
	if !c.recordSystemManifest || c.systemManifestDepth != 0 || c.systemManifest == nil {
		return
	}
	c.systemManifest[pveManifestKey(c.tempDir, dest)] = entry
}

func manifestEntryFromResult(err error, size int64) ManifestEntry {
	if err != nil {
		return ManifestEntry{Status: StatusFailed, Error: err.Error()}
	}
	return ManifestEntry{Status: StatusCollected, Size: size}
}

func (c *Collector) safeCopyFile(ctx context.Context, src, dest, description string) error {
	return c.safeCopyFileUpTo(ctx, src, dest, description, -1)
}

// safeCopyFileUpTo is safeCopyFile reading at most admitted bytes of a regular file (the
// size the caller admitted it at); a negative admitted is no limit.
func (c *Collector) safeCopyFileUpTo(ctx context.Context, src, dest, description string, admitted int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	c.logger.Debug("Collecting %s: %s -> %s", description, src, dest)

	if c.isWithinStagingDir(src) {
		c.logger.Debug("Skipping file %s: inside the staging workspace (#56)", src)
		return nil
	}

	info, found, err := c.statCopySource(src, description)
	if err != nil {
		c.recordSystemManifestEntry(dest, ManifestEntry{Status: StatusFailed, Error: err.Error()})
		return err
	}
	if !found {
		c.recordSystemManifestEntry(dest, ManifestEntry{Status: StatusNotFound})
		return nil
	}

	if c.shouldSkipCopy(src, dest) {
		c.recordSystemManifestEntry(dest, ManifestEntry{Status: StatusSkipped})
		return nil
	}

	if c.dryRun {
		c.logger.Debug("[DRY RUN] Would copy file: %s -> %s", src, dest)
		c.incFilesProcessed()
		c.recordSystemManifestEntry(dest, ManifestEntry{Status: StatusCollected})
		return nil
	}

	if info.Mode()&os.ModeSymlink != 0 {
		err := c.copySymlinkFile(src, dest, info)
		c.recordSystemManifestEntry(dest, manifestEntryFromResult(err, 0))
		return err
	}

	if !info.Mode().IsRegular() {
		c.logger.Debug("Skipping non-regular file: %s", src)
		c.recordSystemManifestEntry(dest, ManifestEntry{Status: StatusSkipped})
		return nil
	}

	err = c.copyRegularFile(ctx, src, dest, description, info, admitted)
	c.recordSystemManifestEntry(dest, manifestEntryFromResult(err, info.Size()))
	return err
}

func (c *Collector) statCopySource(src, description string) (os.FileInfo, bool, error) {
	info, err := os.Lstat(src)
	if err != nil {
		if os.IsNotExist(err) {
			c.logger.Debug("%s not found: %s (skipping)", description, src)
			return nil, false, nil
		}
		c.incFilesFailed()
		return nil, false, fmt.Errorf("failed to stat %s: %w", src, err)
	}
	return info, true, nil
}

func (c *Collector) shouldSkipCopy(src, dest string) bool {
	if c.shouldExclude(src) || c.shouldExclude(dest) {
		c.incFilesSkipped()
		return true
	}
	return false
}

func (c *Collector) copySymlinkFile(src, dest string, info os.FileInfo) error {
	target, err := osReadlink(src)
	if err != nil {
		c.incFilesFailed()
		return fmt.Errorf("symlink read failed - path: %s: %w", src, err)
	}

	if err := c.prepareCopyDestination(src, dest); err != nil {
		c.incFilesFailed()
		return err
	}

	if err := c.removeExistingSymlinkDestination(dest); err != nil {
		c.incFilesFailed()
		return err
	}

	if err := osSymlink(target, dest); err != nil {
		c.incFilesFailed()
		return fmt.Errorf("symlink creation failed - source: %s - target: %s - absolute: %v: %w",
			src, target, filepath.IsAbs(target), err)
	}

	c.applySymlinkOwnership(dest, info)
	c.incFilesProcessed()
	c.logger.Debug("Successfully copied symlink %s -> %s", dest, target)
	return nil
}

// stagedSymlinkAncestor returns, as a host path, the first directory between the
// staging tree and dir that the staging tree holds as a symlink leading out of it:
// its target, resolved the way the kernel follows it (a chain of links included), is
// outside the staging tree: /opt/app -> /data/app, or a relative link climbing above
// it or pointing at such a link. A copy below it would follow the link into the live
// host, where it truncated the file it was reading and gave its directory the
// symlink's mode. A link that resolves inside the staging tree is followed as before.
func (c *Collector) stagedSymlinkAncestor(dir string) (string, bool) {
	if c.tempDir == "" {
		return "", false
	}
	rel, err := filepath.Rel(c.tempDir, dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", false
	}
	realTemp, err := filepath.EvalSymlinks(c.tempDir)
	if err != nil {
		return "", false
	}
	cur := c.tempDir
	for part := range strings.SplitSeq(rel, string(os.PathSeparator)) {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return "", false
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		link := "/" + strings.TrimPrefix(cur, c.tempDir+string(os.PathSeparator))
		resolved, err := filepath.EvalSymlinks(cur)
		if err != nil {
			// A dangling or looping link: nothing below it can be written safely.
			return link, true
		}
		if r, err := filepath.Rel(realTemp, resolved); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(os.PathSeparator)) {
			return link, true
		}
	}
	return "", false
}

func (c *Collector) prepareCopyDestination(src, dest string) error {
	if link, ok := c.stagedSymlinkAncestor(filepath.Dir(dest)); ok {
		return fmt.Errorf("it is under %s, a symlink in the backup", link)
	}
	if err := c.ensureDir(filepath.Dir(dest)); err != nil {
		return err
	}
	c.applyDirectoryMetadataFromSource(filepath.Dir(src), filepath.Dir(dest))
	return nil
}

func (c *Collector) removeExistingSymlinkDestination(dest string) error {
	if _, err := os.Lstat(dest); err == nil {
		if err := os.Remove(dest); err != nil {
			return fmt.Errorf("file replacement failed - path: %s: %w", dest, err)
		}
	}
	return nil
}

func (c *Collector) copyRegularFile(ctx context.Context, src, dest, description string, info os.FileInfo, admitted int64) (err error) {
	if err := c.prepareCopyDestination(src, dest); err != nil {
		c.incFilesFailed()
		return err
	}

	// The open may wait for a lease to break: bounded by FS_IO_TIMEOUT and by ctx.
	open := osOpen // read here: an abandoned worker must not read the variable later
	srcFile, err := safefs.Run(ctx, "open copy source", src, c.fsIoTimeout(), func() (*os.File, error) {
		return open(src)
	})
	if err != nil {
		c.incFilesFailed()
		return fmt.Errorf("failed to open %s: %w", src, err)
	}
	defer closeIntoErr(&err, srcFile, "close source file")

	var reader io.Reader = srcFile
	if admitted >= 0 {
		reader = &admittedReader{r: srcFile, left: admitted, src: src}
	}
	written, err := c.copyRegularFileContents(reader, src, dest, info)
	if err != nil {
		c.incFilesFailed()
		c.NoteStagingWriteError(err)
		return err
	}

	c.incFilesProcessed()
	c.addBytesCollected(int64(written))
	c.logger.Debug("Successfully collected %s: %s", description, src)

	return nil
}

// copyRegularFileContents copies src into dest and applies info's owner, mode and times
// to the open file before closing it. A symlink, FIFO or socket at dest is removed first
// and dest is opened with O_NOFOLLOW, so nothing is written through an existing leaf.
// A failed copy removes dest (it would be archived as the real file, truncated), and a
// failure on the dest side comes back as a stagingWriteError, so the caller can tell a
// full working directory from an unreadable source.
func (c *Collector) copyRegularFileContents(srcFile io.Reader, src, dest string, info os.FileInfo) (int64, error) {
	if leaf, err := os.Lstat(dest); err == nil && leaf.Mode()&(os.ModeSymlink|os.ModeNamedPipe|os.ModeSocket) != 0 {
		if err := os.Remove(dest); err != nil {
			return 0, &stagingWriteError{fmt.Errorf("file replacement failed - path: %s: %w", dest, err)}
		}
	}
	destFile, err := osOpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		// Nothing was created or truncated: whatever sits at dest is not ours to remove.
		return 0, &stagingWriteError{fmt.Errorf("failed to create %s: %w", dest, err)}
	}

	dst := &writeErrRecorder{w: destFile}
	written, err := io.Copy(dst, srcFile)
	if err == nil {
		if held, ok := destFile.(*os.File); ok {
			c.applyMetadataHeld(held, dest, info)
		}
	}
	closeErr := destFile.Close()
	if err != nil {
		_ = os.Remove(dest)
		if dst.err != nil {
			return 0, &stagingWriteError{fmt.Errorf("failed to copy %s: %w", src, err)}
		}
		return 0, fmt.Errorf("failed to copy %s: %w", src, err)
	}
	if closeErr != nil {
		_ = os.Remove(dest)
		return 0, &stagingWriteError{fmt.Errorf("failed to close %s: %w", dest, closeErr)}
	}
	return written, nil
}

// errGrewPastAdmitted is the cause of a copy stopped because the source held more than the
// size it was admitted at.
var errGrewPastAdmitted = errors.New("grew past the size it was admitted at")

// admittedReader reads at most left bytes and fails, instead of ending quietly, when the
// source holds more.
type admittedReader struct {
	r    io.Reader
	left int64
	src  string
}

func (a *admittedReader) Read(p []byte) (int, error) {
	if a.left <= 0 {
		var one [1]byte
		n, err := a.r.Read(one[:])
		if n > 0 {
			return 0, fmt.Errorf("%s %w", a.src, errGrewPastAdmitted)
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > a.left {
		p = p[:a.left]
	}
	n, err := a.r.Read(p)
	a.left -= int64(n)
	return n, err
}

// writeErrRecorder remembers the error of the destination side of an io.Copy, which
// returns read and write errors alike.
type writeErrRecorder struct {
	w   io.Writer
	err error
}

func (r *writeErrRecorder) Write(p []byte) (int, error) {
	n, err := r.w.Write(p)
	if err != nil && r.err == nil {
		r.err = err
	}
	return n, err
}

// isWithinStagingDir reports whether path is the staging tempDir or lives under
// it. The source walk must never descend into the destination staging tree, or a
// broad CUSTOM_BACKUP_PATHS entry (e.g. "/", "/tmp", "/tmp/proxsave") would copy
// the growing archive into itself, recursing and ballooning the backup (#56).
//
// path is compared as written and with its symlinks resolved: /alias/run/etc with
// /alias pointing at the staging tree's parent names a directory inside it under a
// path that has nothing in common with tempDir, and the archive's own files were
// copied into it again. It runs for every source and for every file the copy walk
// hands to safeCopyFile, so under CUSTOM_BACKUP_PATHS each copied file costs one
// EvalSymlinks: that is what skips a symlink file outside the staging tree whose target
// is inside it. The walk checks each directory with isWithinStagingDirAsText and
// isStagingDirInfo before descending.
func (c *Collector) isWithinStagingDir(path string) bool {
	if c.isWithinStagingDirAsText(path) {
		return true
	}
	if !c.collectingCustomPaths || c.tempDir == "" {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	return err == nil && c.isWithinStagingDirAsText(resolved)
}

// isWithinStagingDirAsText compares path as written with the lexical and the resolved
// staging root. The resolved root as well: under a symlinked /tmp a source reached
// through the link's target (CUSTOM_BACKUP_PATHS=/var/tmp) never matched the lexical
// one, and the staging tree was copied into itself.
func (c *Collector) isWithinStagingDirAsText(path string) bool {
	if !c.collectingCustomPaths || c.tempDir == "" {
		return false
	}
	clean := filepath.Clean(path)
	for _, root := range []string{filepath.Clean(c.tempDir), c.stagingRoot()} {
		if clean == root || strings.HasPrefix(clean, root+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// stagingRoot is the staging tempDir with its symlinks resolved, computed once: a
// resolved path (a symlink's target, or one under a symlinked /tmp) is compared with
// it. The lexical tempDir stands in when it cannot be resolved.
func (c *Collector) stagingRoot() string {
	c.realStagingOnce.Do(func() {
		if c.tempDir == "" {
			return
		}
		c.realStaging = filepath.Clean(c.tempDir)
		if real, err := filepath.EvalSymlinks(c.tempDir); err == nil {
			c.realStaging = real
		}
		if info, err := os.Stat(c.tempDir); err == nil {
			c.stagingInfo = info
		}
	})
	return c.realStaging
}

// isStagingDirInfo reports whether a directory met while copying CUSTOM_BACKUP_PATHS
// is the staging tree itself, whatever path reached it: through a symlink in the
// middle of the source path (/scratch/proxsave with /scratch -> /tmp), /proc/self/root
// or a bind mount, the path text has nothing in common with tempDir and
// isWithinStagingDir cannot see it, so the staging tree was copied into itself until
// the path length limit.
func (c *Collector) isStagingDirInfo(info os.FileInfo) bool {
	if !c.collectingCustomPaths || info == nil || !info.IsDir() || c.tempDir == "" {
		return false
	}
	c.stagingRoot()
	return c.stagingInfo != nil && os.SameFile(info, c.stagingInfo)
}

func (c *Collector) safeCopyDir(ctx context.Context, src, dest, description string) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	c.logger.Debug("Collecting directory %s: %s -> %s", description, src, dest)

	if c.isWithinStagingDir(src) {
		c.logger.Debug("Skipping directory %s: inside the staging workspace (would copy the archive into itself)", src)
		return nil
	}

	if c.shouldExclude(src) || c.shouldExclude(dest) {
		c.logger.Debug("Skipping directory %s due to exclusion pattern", src)
		c.incFilesSkipped()
		c.recordSystemManifestEntry(dest, ManifestEntry{Status: StatusSkipped})
		return nil
	}

	if _, err := os.Stat(src); os.IsNotExist(err) {
		c.logger.Debug("%s not found: %s (skipping)", description, src)
		c.recordSystemManifestEntry(dest, ManifestEntry{Status: StatusNotFound})
		return nil
	}

	if c.dryRun {
		c.logger.Debug("[DRY RUN] Would copy directory: %s -> %s", src, dest)
		c.recordSystemManifestEntry(dest, ManifestEntry{Status: StatusCollected})
		return nil
	}

	if link, ok := c.stagedSymlinkAncestor(dest); ok {
		err := fmt.Errorf("it is under %s, a symlink in the backup", link)
		c.recordSystemManifestEntry(dest, ManifestEntry{Status: StatusFailed, Error: err.Error()})
		return err
	}

	// Suppress per-file recording during the walk so the manifest stays at target
	// granularity (#59), then record the directory's FINAL status from the actual
	// outcome below. Recording StatusCollected up front would misreport a directory
	// whose ensureDir/walk later fails as successfully collected.
	failedCount := 0
	c.systemManifestDepth++
	walkErr := func() error {
		// Ensure destination exists
		if err := c.ensureDir(dest); err != nil {
			return err
		}

		// Walk source directory
		return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
			if errCtx := ctx.Err(); errCtx != nil {
				return errCtx
			}

			if err != nil {
				// An entry listed by its directory and gone before its lstat (on
				// /etc/pve, HA and vzdump write through temp siblings that live for
				// milliseconds) stopped the whole copy, and for /etc/pve the backup.
				// It is skipped; any other failure still ends the copy.
				if errors.Is(err, os.ErrNotExist) && path != src {
					c.logger.Debug("Collecting directory %s: %s vanished during the copy, skipped", description, path)
					return nil
				}
				return err
			}

			// Never descend into the staging workspace: a broad source (e.g. a custom
			// path of "/" or "/tmp") would otherwise copy the in-progress archive into
			// itself (#56).
			if c.isWithinStagingDirAsText(path) || c.isStagingDirInfo(info) {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}

			// Calculate relative path and destination path for archive matching.
			relPath, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			destPath := filepath.Join(dest, relPath)

			// Check if this path should be excluded
			if c.shouldExclude(path) || c.shouldExclude(destPath) {
				// If it's a directory, skip it entirely
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}

			if info.IsDir() {
				if err := c.ensureDir(destPath); err != nil {
					return err
				}
				c.applyMetadata(destPath, info)
				return nil
			}

			if err := c.safeCopyFile(ctx, path, destPath, filepath.Base(path)); err != nil {
				// A cancelled context is a hard abort; any other per-file error is
				// logged and skipped so one unreadable file does not abort the whole
				// directory. safeCopyFile already counted it in FilesFailed, so do not
				// re-increment here; failedCount drives the directory-level partial.
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				if spaceErr := c.StagingNoSpaceErr(); spaceErr != nil {
					return spaceErr
				}
				if isStagingWriteError(err) {
					c.logger.Warning("Skipping file %s in %s: could not write it to the working directory: %v", path, description, err)
				} else {
					c.logger.Warning("Skipping unreadable file %s in %s: %v", path, description, err)
				}
				failedCount++
				return nil
			}
			return nil
		})
	}()
	c.systemManifestDepth--

	if walkErr != nil {
		c.logger.Warning("Failed to copy directory %s: %v", description, walkErr)
		c.recordSystemManifestEntry(dest, ManifestEntry{Status: StatusFailed, Error: walkErr.Error()})
		return walkErr
	}
	if failedCount > 0 {
		c.recordSystemManifestEntry(dest, ManifestEntry{
			Status: StatusFailed,
			Error:  fmt.Sprintf("%d file(s) could not be collected", failedCount),
		})
		c.logger.Warning("Directory %s collected with %d unreadable file(s)", description, failedCount)
	} else {
		c.recordSystemManifestEntry(dest, ManifestEntry{Status: StatusCollected})
	}

	c.logger.Debug("Successfully collected %s: %s", description, src)
	return nil
}

type commandRunClassification int

const (
	commandRunSucceeded commandRunClassification = iota
	commandRunSkipped
	commandRunNonCriticalFailure
	commandRunDowngradedToSkip
	commandRunCriticalFailure
)

type commandRunOptions struct {
	output                string
	description           string
	caller                string
	critical              bool
	logCollection         bool
	handleSystemctlStatus bool
	debugNonCritical      bool
}

type commandRunResult struct {
	// output is stdout alone; stderr never reaches the collected artifact.
	output         []byte
	classification commandRunClassification
	exitCode       int
	outputSummary  string
	contextInfo    unprivilegedContainerContext
}

// mergeCommandStreams builds the text used for diagnostics. Artifacts keep stdout alone,
// but a failing command usually explains itself on stderr, so summaries need both.
func mergeCommandStreams(stdout, stderr []byte) string {
	if len(stderr) == 0 {
		return string(stdout)
	}
	if len(stdout) == 0 {
		return string(stderr)
	}
	var buf bytes.Buffer
	buf.Write(stdout)
	if stdout[len(stdout)-1] != '\n' {
		buf.WriteByte('\n')
	}
	buf.Write(stderr)
	return buf.String()
}

func (c *Collector) runAndClassifyCommand(ctx context.Context, spec CommandSpec, opts commandRunOptions) (commandRunResult, error) {
	result := commandRunResult{classification: commandRunSkipped, exitCode: -1}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := spec.validate(); err != nil {
		return result, err
	}

	if opts.output != "" && c.shouldExclude(opts.output) {
		c.logger.Debug("Skipping %s: output %s excluded by pattern", opts.description, opts.output)
		c.incFilesSkipped()
		return result, nil
	}

	cmdString := spec.String()
	if opts.logCollection {
		c.logger.Debug("Collecting %s via command: %s > %s", opts.description, cmdString, opts.output)
	}

	if _, err := c.depLookPath(spec.Name); err != nil {
		if opts.critical {
			c.incFilesFailed()
			result.classification = commandRunCriticalFailure
			return result, fmt.Errorf("critical command not available: %s", spec.Name)
		}
		c.logger.Debug("Command not available: %s (skipping %s)", spec.Name, opts.description)
		return result, nil
	}

	if c.dryRun {
		c.logger.Debug("[DRY RUN] Would execute command: %s > %s", cmdString, opts.output)
		return result, nil
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if spec.Name == "pvesh" && c.config != nil && c.config.PveshTimeoutSeconds > 0 {
		runCtx, cancel = context.WithTimeout(ctx, time.Duration(c.config.PveshTimeoutSeconds)*time.Second)
	}
	if cancel != nil {
		defer cancel()
	}

	out, stderr, err := c.depRunCommandCaptured(runCtx, spec.Name, spec.Args...)
	result.output = out
	if err != nil {
		// Failure handling reads both streams: exit reasons, privilege hints and the
		// systemctl markers matched below are printed on stderr. Merging happens here
		// and not before the check so a successful command never pays for a full copy
		// of its (potentially large) stdout.
		combined := mergeCommandStreams(out, stderr)
		if isContextCancellationError(runCtx, err) {
			if isNonCriticalPveshDeadline(ctx, runCtx, spec, opts.critical) {
				result.classification = commandRunNonCriticalFailure
				result.outputSummary = summarizeCommandOutputText(combined)
				timeoutSeconds := 0
				if c.config != nil {
					timeoutSeconds = c.config.PveshTimeoutSeconds
				}
				if opts.debugNonCritical {
					c.logger.Debug("Skipping %s: command `%s` timed out after %d seconds. Non-critical; backup continues. Output: %s",
						opts.description, cmdString, timeoutSeconds, result.outputSummary)
				} else {
					c.logger.Warning("Skipping %s: command `%s` timed out after %d seconds. Non-critical; backup continues. Output: %s",
						opts.description, cmdString, timeoutSeconds, result.outputSummary)
				}
				return result, nil
			}
			return result, err
		}
		result.outputSummary = summarizeCommandOutputText(combined)
		if opts.critical {
			c.incFilesFailed()
			result.classification = commandRunCriticalFailure
			return result, fmt.Errorf("critical command `%s` failed for %s: %w (output: %s)", cmdString, opts.description, err, result.outputSummary)
		}
		exitCode := -1
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			exitCode = exitErr.ExitCode()
		}
		outputText := strings.TrimSpace(combined)
		result.exitCode = exitCode
		result.outputSummary = summarizeCommandOutputText(outputText)
		result.classification = commandRunNonCriticalFailure

		c.logger.Debug("Non-critical command failed (%s): description=%q cmd=%q exitCode=%d err=%v", opts.caller, opts.description, cmdString, exitCode, err)
		c.logger.Debug("Non-critical command output summary (%s): %s", opts.caller, result.outputSummary)

		ctxInfo := c.depDetectUnprivilegedContainer()
		result.contextInfo = ctxInfo
		c.logger.Debug("Privilege context evaluation: detected=%t details=%q", ctxInfo.Detected, strings.TrimSpace(ctxInfo.Details))

		reason := ""
		if ctxInfo.Detected {
			c.logger.Debug("Privilege-sensitive allowlist: command=%q allowlisted=%t", spec.Name, isPrivilegeSensitiveCommand(spec.Name))
			match := privilegeSensitiveFailureMatch(spec.Name, exitCode, outputText)
			reason = match.Reason
			c.logger.Debug("Privilege-sensitive classification: command=%q matched=%t match=%q reason=%q", spec.Name, reason != "", match.Match, reason)
		} else {
			c.logger.Debug("Privilege-sensitive downgrade not considered: limited-privilege context not detected (command=%q)", spec.Name)
		}

		if ctxInfo.Detected && reason != "" {
			result.classification = commandRunDowngradedToSkip
			c.logger.Debug("Downgrading WARNING->SKIP: description=%q cmd=%q exitCode=%d", opts.description, cmdString, exitCode)

			c.logger.Skip("Skipping %s: %s (Expected with limited privileges).", opts.description, reason)
			c.logger.Debug("SKIP context (privilege-sensitive): description=%q cmd=%q exitCode=%d err=%v contextDetails=%q", opts.description, cmdString, exitCode, err, strings.TrimSpace(ctxInfo.Details))
			c.logger.Debug("SKIP output summary for %s: %s", opts.description, result.outputSummary)
			return result, nil
		}

		if ctxInfo.Detected {
			if opts.handleSystemctlStatus {
				c.logger.Debug("No privilege-sensitive downgrade applied: command=%q did not match known patterns; continuing with standard handling", spec.Name)
			} else {
				c.logger.Debug("No privilege-sensitive downgrade applied: command=%q did not match known patterns; emitting WARNING", spec.Name)
			}
		}

		if opts.handleSystemctlStatus && spec.Name == "systemctl" && len(spec.Args) >= 2 && spec.Args[0] == "status" {
			unit := spec.Args[len(spec.Args)-1]
			if exitCode == 4 || strings.Contains(outputText, "could not be found") {
				c.logger.Warning("Skipping %s: %s.service not found (not installed?). Set BACKUP_FIREWALL_RULES=false to disable.",
					opts.description,
					unit,
				)
				return result, nil
			}
			if strings.Contains(outputText, "Failed to connect to system scope bus") || strings.Contains(outputText, "System has not been booted with systemd") {
				c.logger.Warning("Skipping %s: systemd is not available/accessible in this environment. Non-critical; backup continues. Output: %s",
					opts.description,
					result.outputSummary,
				)
				return result, nil
			}
		}

		if opts.handleSystemctlStatus {
			c.logger.Warning("Skipping %s: command `%s` failed (%v). Non-critical; backup continues. Output: %s",
				opts.description,
				cmdString,
				err,
				result.outputSummary,
			)
		} else if opts.debugNonCritical {
			c.logger.Debug("Skipping %s: command `%s` failed (%v). Non-critical; backup continues. Output: %s",
				opts.description,
				cmdString,
				err,
				result.outputSummary,
			)
		} else {
			c.logger.Warning("Skipping %s: command `%s` failed (%v). Non-critical; backup continues. Ensure the required CLI is available and has proper permissions. Output: %s",
				opts.description,
				cmdString,
				err,
				result.outputSummary,
			)
		}
		return result, nil
	}

	if len(bytes.TrimSpace(stderr)) > 0 {
		// The command succeeded, so its stdout is the artifact; stderr is only noise
		// worth keeping for troubleshooting (e.g. smartctl failures reported by
		// `proxmox-backup-manager disk list`).
		c.logger.Debug("Command `%s` wrote to stderr while succeeding (%s): %s",
			cmdString, opts.description, summarizeCommandOutputText(string(stderr)))
	}

	result.classification = commandRunSucceeded
	return result, nil
}

func isNonCriticalPveshDeadline(parentCtx, runCtx context.Context, spec CommandSpec, critical bool) bool {
	if parentCtx == nil || runCtx == nil {
		return false
	}
	return spec.Name == "pvesh" &&
		!critical &&
		parentCtx.Err() == nil &&
		errors.Is(runCtx.Err(), context.DeadlineExceeded)
}

func (c *Collector) safeCmdOutput(ctx context.Context, spec CommandSpec, output, description string, critical bool) error {
	result, err := c.runAndClassifyCommand(ctx, spec, commandRunOptions{
		output:        output,
		description:   description,
		caller:        "safeCmdOutput",
		critical:      critical,
		logCollection: true,
	})
	if err != nil {
		return err
	}
	if result.classification != commandRunSucceeded {
		return nil
	}

	if err := c.writeReportFile(output, result.output); err != nil {
		return err
	}

	c.logger.Debug("Successfully collected %s via command: %s", description, spec.String())
	return nil
}

func (c *Collector) safeCmdOutputBestEffort(ctx context.Context, spec CommandSpec, output, description string) error {
	result, err := c.runAndClassifyCommand(ctx, spec, commandRunOptions{
		output:           output,
		description:      description,
		caller:           "safeCmdOutputBestEffort",
		logCollection:    true,
		debugNonCritical: true,
	})
	if err != nil {
		return err
	}
	if result.classification != commandRunSucceeded {
		return nil
	}

	if err := c.writeReportFile(output, result.output); err != nil {
		return err
	}

	c.logger.Debug("Successfully collected %s via command: %s", description, spec.String())
	return nil
}

func summarizeCommandOutputText(text string) string {
	const maxLen = 2048
	output := strings.TrimSpace(text)
	if output == "" {
		return "(no stdout/stderr)"
	}
	output = strings.ReplaceAll(output, "\n", " | ")
	runes := []rune(output)
	if len(runes) > maxLen {
		runes = append(runes[:maxLen], '…')
	}
	return string(runes)
}

func sanitizeFilename(name string) string {
	if name == "" {
		return "entry"
	}
	replacer := strings.NewReplacer(
		"/", "_",
		"\\", "_",
		"@", "_",
		":", "_",
	)
	clean := replacer.Replace(name)
	clean = strings.ReplaceAll(clean, "..", "_")
	if clean == "" {
		clean = "entry"
	}
	return clean
}

func collectorPathKey(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "entry"
	}

	safe := sanitizeFilename(trimmed)
	if safe == trimmed {
		return safe
	}

	sum := sha256.Sum256([]byte(trimmed))
	return fmt.Sprintf("%s_%s", safe, hex.EncodeToString(sum[:4]))
}

// GetStats returns current collection statistics
func (c *Collector) GetStats() *CollectionStats {
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	snapshot := *c.stats
	return &snapshot
}

// IsClusteredPVE returns true if the current PVE collection detected a cluster.
func (c *Collector) IsClusteredPVE() bool {
	return c.clusteredPVE
}

func (c *Collector) writeReportFile(path string, data []byte) error {
	if c.shouldExclude(path) {
		c.logger.Debug("Skipping report file %s due to exclusion pattern", path)
		c.incFilesSkipped()
		return nil
	}

	if c.dryRun {
		c.logger.Debug("[DRY RUN] Would write report file: %s (%d bytes)", path, len(data))
		return nil
	}

	// Report names can embed system-derived entity names (PVE/PBS node, datastore).
	// Resolve the target relative to the collector staging root and confine the
	// write within it through os.Root, so a "../" or symlinked path component cannot
	// land the file outside tempDir (gosec G703 path-traversal containment).
	rel, err := c.reportRelPath(path)
	if err != nil {
		c.incFilesFailed()
		return err
	}

	if err := c.ensureDir(filepath.Dir(path)); err != nil {
		c.incFilesFailed()
		return fmt.Errorf("failed to create report directory: %w", err)
	}

	root, err := os.OpenRoot(c.tempDir)
	if err != nil {
		c.incFilesFailed()
		return fmt.Errorf("failed to open collector root: %w", err)
	}
	defer func() { _ = root.Close() }()

	if err := writeFileInRoot(root, rel, data, 0o640); err != nil {
		c.incFilesFailed()
		c.NoteStagingWriteError(err)
		return &stagingWriteError{fmt.Errorf("failed to write report %s: %w", path, err)}
	}

	c.incFilesProcessed()
	c.addBytesCollected(int64(len(data)))
	c.logger.Debug("Successfully wrote report file: %s", path)
	return nil
}

// writeFileInRoot is os.Root.WriteFile that removes the file when the write fails after
// it was opened: a report cut short would otherwise go into the archive truncated. A
// failed open created nothing, so it removes nothing.
func writeFileInRoot(root *os.Root, name string, data []byte, perm os.FileMode) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = root.Remove(name)
	}
	return err
}

// reportRelPath validates that path lies within the collector staging root
// (c.tempDir) and returns it relative to that root, for use with os.Root.
func (c *Collector) reportRelPath(path string) (string, error) {
	rel, err := filepath.Rel(c.tempDir, path)
	if err != nil {
		return "", fmt.Errorf("resolve report path %s: %w", path, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("report path escapes collector root: %s", path)
	}
	return rel, nil
}

func (c *Collector) captureCommandOutput(ctx context.Context, spec CommandSpec, output, description string, critical bool) ([]byte, error) {
	result, err := c.runAndClassifyCommand(ctx, spec, commandRunOptions{
		output:                output,
		description:           description,
		caller:                "captureCommandOutput",
		critical:              critical,
		handleSystemctlStatus: true,
	})
	if err != nil {
		return nil, err
	}
	if result.classification != commandRunSucceeded {
		return nil, nil
	}

	if err := c.writeReportFile(output, result.output); err != nil {
		return nil, err
	}

	return result.output, nil
}

func (c *Collector) collectCommandMulti(ctx context.Context, spec CommandSpec, output, description string, critical bool, mirrors ...string) error {
	if output == "" {
		return fmt.Errorf("primary output path cannot be empty for %s", description)
	}

	data, err := c.captureCommandOutput(ctx, spec, output, description, critical)
	if err != nil {
		return err
	}
	if data == nil {
		return nil
	}

	for _, mirror := range mirrors {
		if mirror == "" {
			continue
		}
		if err := c.writeReportFile(mirror, data); err != nil {
			return err
		}
	}

	return nil
}

func (c *Collector) collectCommandOptional(ctx context.Context, spec CommandSpec, output, description string, mirrors ...string) {
	if output == "" {
		c.logger.Debug("Optional command %s skipped: no primary output path", description)
		return
	}

	data, err := c.captureCommandOutput(ctx, spec, output, description, false)
	if err != nil {
		c.logger.Debug("Optional command %s skipped: %v", description, err)
		return
	}
	if len(data) == 0 {
		return
	}

	for _, mirror := range mirrors {
		if mirror == "" {
			continue
		}
		if err := c.writeReportFile(mirror, data); err != nil {
			c.logger.Debug("Failed to mirror %s to %s: %v", description, mirror, err)
		}
	}
}

func matchAnyPattern(patterns []string, name, relative string) bool {
	if len(patterns) == 0 {
		return true
	}
	normalizedRel := filepath.ToSlash(relative)
	for _, pattern := range patterns {
		p := filepath.ToSlash(pattern)
		if ok, _ := filepath.Match(p, normalizedRel); ok {
			return true
		}
		if ok, _ := filepath.Match(p, filepath.ToSlash(name)); ok {
			return true
		}
	}
	return false
}
