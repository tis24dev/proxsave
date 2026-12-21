package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

// LocalStorage implements the Storage interface for local filesystem storage
type LocalStorage struct {
	config *config.Config
	logger *logging.Logger
	// reads stops the manifest reads of this location after the first abandoned one.
	reads readGate
	// hostname is this machine's name, resolved once at construction: retention
	// only prunes backups this host owns.
	hostname string
	// hostAliases are the other names this machine answers to, built from the one
	// name this run's writer stamped into the archives it produced ("hostname -f",
	// so usually the FQDN). Empty on a machine with no domain, which leaves
	// retention as strict as it has always been.
	hostAliases []string
	// serverID is this host's own server identity, read once from the config the
	// constructor is handed. It is the ADDITIONAL ownership signal: it can confirm
	// that an archive naming a spelling this host no longer resolves is this
	// machine's own work, and it can do nothing else. Empty when this host does not
	// know its identity, which leaves retention exactly as strict as it was before
	// the field existed.
	serverID   string
	basePath   string
	fsDetector *FilesystemDetector
	fsInfo     *FilesystemInfo
	lastRet    RetentionSummary
	// thisRunArchive is the base name of the archive the last Store was handed: the
	// archive this run created, which retention must not take for this host's
	// previous backup here (retentionSharedIdentity). "" until a Store runs.
	thisRunArchive string
	// scopeOwned and scopeValid sit beside lastRet rather than inside it because
	// lastRet is assigned as a whole struct literal on four separate delete paths.
	// A field added to that struct would be silently zeroed by any of them, which is
	// the exact class of failure this count exists to stop (discussion #292).
	scopeOwned int
	scopeValid bool
	// lastRetCompleted is the answer to "has a pass run and finished", which no
	// count in lastRet can give: a healthy pass with nothing to delete publishes the
	// same zeros a backend that has never run reports. It sits out here for the same
	// reason scopeValid does, and it is published from the same deferred closure, so
	// it can never describe a different pass from the numbers beside it.
	lastRetCompleted bool
	// retTally counts what the last retention pass could not do. It sits beside lastRet
	// for the reason scopeOwned does, and is reset with it.
	retTally retentionTally
	// storeIssues records what the last Store left undone around the backup.
	storeIssues *storeIssueRecorder
	// lastNoMetadata names the archives the last List described from their file name
	// alone; retention prints them as facts.
	lastNoMetadata []string
}

// NewLocalStorage creates a new local storage instance.
//
// writtenHostname is the name this run's writer stamps into the archives it
// produces (resolveHostname in package main, which prefers "hostname -f"). It is
// what lets retention recognise its own FQDN-named archives while os.Hostname only
// reports the kernel short name. Pass "" when the caller never runs retention: that
// is safe but strict, and archives written under any other spelling of this
// machine's name stop being rotated.
func NewLocalStorage(cfg *config.Config, logger *logging.Logger, writtenHostname string) (*LocalStorage, error) {
	host := resolveRetentionHostname()
	serverID := types.NormalizeServerID(cfg.ServerID)
	logRetentionServerIdentity(logger, "Local storage", serverID)
	return &LocalStorage{
		config:      cfg,
		logger:      logger,
		hostname:    host,
		hostAliases: retentionHostAliases(host, []string{writtenHostname}),
		serverID:    serverID,
		basePath:    cfg.BackupPath,
		fsDetector:  NewFilesystemDetector(logger, WithIOTimeout(fsIoTimeout(cfg)), WithDryRun(cfg.DryRun), BackupOwnerProbe(cfg)),
	}, nil
}

// Name returns the storage backend name
func (l *LocalStorage) Name() string {
	return "Local Storage"
}

// Location returns the backup location type
func (l *LocalStorage) Location() BackupLocation {
	return LocationPrimary
}

// IsEnabled returns true if local storage is configured
func (l *LocalStorage) IsEnabled() bool {
	return l.basePath != ""
}

// IsCritical returns true because local storage is critical
func (l *LocalStorage) IsCritical() bool {
	return true
}

// DetectFilesystem detects the filesystem type for the backup path
func (l *LocalStorage) DetectFilesystem(ctx context.Context) (info *FilesystemInfo, err error) {
	done := logging.DebugStart(l.logger, "local detect filesystem", "path=%s", l.basePath)
	defer func() { done(err) }()
	// Ensure directory exists (bounded: basePath may be a dead/stale mount).
	if err := safefs.MkdirAll(ctx, l.basePath, 0700, fsIoTimeout(l.config)); err != nil {
		return nil, &StorageError{
			Location:   LocationPrimary,
			Operation:  "detect_filesystem",
			Path:       l.basePath,
			Err:        err,
			IsCritical: true,
		}
	}

	fsInfo, err := l.fsDetector.DetectFilesystem(ctx, l.basePath)
	if err != nil {
		return nil, &StorageError{
			Location:   LocationPrimary,
			Operation:  "detect_filesystem",
			Path:       l.basePath,
			Err:        err,
			IsCritical: true,
		}
	}

	l.fsInfo = fsInfo
	return fsInfo, nil
}

// Store stores a backup file to local storage
// For local storage, this mainly involves setting proper permissions
func (l *LocalStorage) Store(ctx context.Context, backupFile string, metadata *types.BackupMetadata) (err error) {
	done := logging.DebugStart(l.logger, "local store", "file=%s", filepath.Base(backupFile))
	defer func() { done(err) }()
	l.thisRunArchive = filepath.Base(backupFile)
	l.logger.Debug("Local storage: preparing to store %s", filepath.Base(backupFile))
	// Check context
	if err := ctx.Err(); err != nil {
		l.logger.Debug("Local storage: store aborted due to context cancellation")
		return err
	}

	issues := &storeIssueRecorder{}
	l.storeIssues = issues

	// Verify file exists (bounded against a dead/stale mount).
	if _, err := safefs.Stat(ctx, backupFile, fsIoTimeout(l.config)); err != nil {
		// Bounded against a dead/stale mount: see the twin in cloud.go. The fact says
		// what the stat returned without the path; the caller closes the block with
		// the outcome, and the error that travels keeps the full chain.
		l.logger.Debug("Local storage: source file %s could not be read: %v", backupFile, err)
		l.logger.Info("  Backup file not accessible: %s", safefs.SystemErrorText(err))
		return &StorageError{
			Location:   LocationPrimary,
			Operation:  "store",
			Path:       backupFile,
			Err:        fmt.Errorf("backup file could not be read: %w", err),
			IsCritical: true,
		}
	}

	// Set owner and mode on every file of the backup set (not critical on failure).
	l.logger.Debug("Local storage: setting ownership/permissions on %s", filepath.Base(backupFile))
	if l.SetsBackupPermissions() {
		mode, owner, group := backupFileOwnershipLabel(l.config, l.logger)
		l.logger.Info("  Permissions: %s %s:%s", mode, owner, group)
	}
	setBackupSetPermissions(ctx, l.config, l.logger, l.fsDetector, l.fsInfo, backupFile, func(path string, err error) {
		l.logger.Debug("Local Storage: permissions - failed to set them on %s: %v", path, err)
		logPermissionsFailure(l.logger, path, err)
		issues.add(StoreIssuePermissionsNotSet)
	})

	l.logger.Debug("Backup stored successfully in local storage: %s", backupFile)

	if count := l.countBackups(ctx); count >= 0 {
		l.logger.Debug("Local storage: current backups detected after archive creation: %d", count)
	} else {
		l.logger.Debug("Local storage: unable to count backups after archive creation (see previous log for details)")
	}

	return nil
}

// SetsBackupPermissions reports whether Store applies owner and mode to the backup
// set: it does not on a filesystem without ownership support, where
// FilesystemDetector.SetPermissions skips chown and chmod.
func (l *LocalStorage) SetsBackupPermissions() bool {
	return l.fsInfo == nil || l.fsInfo.SupportsOwnership
}

// LastStoreIssues implements StoreReporter.
func (l *LocalStorage) LastStoreIssues() []StoreIssue {
	return l.storeIssues.list()
}

func (l *LocalStorage) countBackups(ctx context.Context) int {
	backups, err := l.List(ctx)
	if err != nil {
		l.logger.Debug("Local storage: failed to list backups for recount: %v", err)
		return -1
	}
	return len(backups)
}

// List returns all backups in local storage
func (l *LocalStorage) List(ctx context.Context) (backups []*types.BackupMetadata, err error) {
	done := logging.DebugStart(l.logger, "local list", "path=%s", l.basePath)
	defer func() { done(err) }()
	l.lastNoMetadata = nil
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// An earlier listing of this location abandoned a stat: the same path would park one more
	// worker on the shared limiter, so nothing is read or statted again, the directory included.
	if stopped := l.reads.listingStopped(); stopped != nil {
		return nil, stopped
	}

	// Find all backup files (legacy "proxmox-backup-*.tar.*" or new "*-backup-*.tar*")
	globPatterns := []string{
		"proxmox-backup-*.tar.*", // Legacy Bash naming
		"*-backup-*.tar*",        // Go pipeline naming (+ bundle)
	}

	timeout := fsIoTimeout(l.config)
	var matches []string
	seen := make(map[string]struct{})
	for _, pattern := range globPatterns {
		patternMatches, err := safefs.Run(ctx, "local-glob", l.basePath, timeout, func() ([]string, error) {
			return globBackupNames(l.basePath, pattern)
		})
		if err != nil {
			listErr := &StorageError{
				Location:   LocationPrimary,
				Operation:  "list",
				Path:       l.basePath,
				Err:        err,
				IsCritical: true,
			}
			// An abandoned glob parks a worker like an abandoned stat: not run again.
			if safefs.IsAbandoned(err) {
				l.reads.noteListing(listErr)
			}
			return nil, listErr
		}
		for _, match := range patternMatches {
			if _, ok := seen[match]; ok {
				continue
			}
			seen[match] = struct{}{}
			matches = append(matches, match)
		}
	}

	backups = nil

	// Filter and parse backup files
	for _, match := range matches {
		// Skip associated sidecars (checksum/metadata/manifest); shared predicate.
		if isBackupSidecar(match) {
			continue
		}
		// Skip in-flight temp copies (.tmp-...) and partial archives (<name>.partial).
		if isBackupTempArtifact(match) {
			continue
		}

		// A FIFO, a device or a socket under a backup name (or a symlink to one) is
		// planted: never listed and never opened.
		info, statErr := safefs.Stat(ctx, match, timeout)
		if safefs.IsAbandoned(statErr) {
			// A stat abandoned by its bound parks a worker on the shared limiter: the
			// listing stops here, as the secondary one does, and the location is not read again.
			// The manifest gate is not touched: a stat of the listing is not a manifest read.
			l.reads.noteListing(statErr)
			return nil, statErr
		}
		if statErr == nil && plantedBackupName(info.Mode()) {
			l.logger.Debug("Local storage: %s is a FIFO, device or socket, not listed as a backup", filepath.Base(match))
			continue
		}

		// When bundling is enabled, skip standalone files that have a corresponding bundle
		if l.config != nil && l.config.BundleAssociatedFiles {
			if !strings.HasSuffix(match, ".bundle.tar") {
				// This is a standalone file, check if bundle exists
				bundlePath := match + ".bundle.tar"
				_, err := safefs.Stat(ctx, bundlePath, timeout)
				if safefs.IsAbandoned(err) {
					// The same bound as the archive stat above: the listing stops here.
					l.reads.noteListing(err)
					return nil, err
				}
				if err == nil {
					// Bundle exists, skip the standalone file
					l.logger.Debug("Skipping standalone file %s (bundle exists at %s)",
						filepath.Base(match), filepath.Base(bundlePath))
					continue
				}
			}
		}

		l.logger.Debug("Local storage: processing candidate %s (BundleAssociatedFiles=%v)",
			match, l.config != nil && l.config.BundleAssociatedFiles)

		// Parse metadata if available
		metadata, err := l.loadMetadata(ctx, match)
		if err != nil {
			// A stat of the listing abandoned inside the metadata load is not an unusable
			// manifest: it stops the listing and leaves the manifest gate as it was.
			if stopped := l.reads.listingStopped(); stopped != nil {
				return nil, stopped
			}
		}
		if errors.Is(err, errReadsStopped) {
			// Not inspected is not "no metadata": a filename and an mtime must not stand
			// in for a manifest this run chose not to read, or retention judges on them.
			l.logger.Debug("Local Storage: listing - %s not inspected, the metadata reads of this location were stopped: %v", filepath.Base(match), err)
			return nil, err
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			// The manifest (the sidecar, or the entry inside a bundle) is there and could not
			// be used (EACCES, EIO, a parse error, a read that timed out): the name and the
			// mtime do not stand in for what it says, as for a missing one.
			manifestPath := match + ".metadata"
			if strings.HasSuffix(match, ".bundle.tar") {
				manifestPath = match
			}
			unusable := unusableManifest(manifestPath, err)
			var detail *manifestUnusableError
			if errors.As(unusable, &detail) && detail.detail != "" {
				l.logger.Debug("Local Storage: listing - %s: %s", filepath.Base(match), detail.detail)
			}
			l.logger.Debug("Local Storage: listing - %s not inspected: %v", filepath.Base(match), unusable)
			return nil, unusable
		}
		if err != nil {
			l.logger.Debug("Local Storage: listing - .metadata missing for %s, using the filename metadata: %v", filepath.Base(match), err)
			l.lastNoMetadata = append(l.lastNoMetadata, filepath.Base(match))
			// Create minimal metadata from filename
			metadata = &types.BackupMetadata{
				BackupFile: match,
			}
			if stat, statErr := safefs.Stat(ctx, match, timeout); statErr == nil {
				metadata.Timestamp = stat.ModTime()
				metadata.Size = stat.Size()
			} else if safefs.IsAbandoned(statErr) {
				// Same bound as the archive stat above: the listing stops here.
				l.reads.noteListing(statErr)
				return nil, statErr
			} else {
				l.logger.Debug("Failed to stat %s after metadata load failure: %v", match, statErr)
			}
		}

		verified, sidecarErr := backupHasCompletionSidecar(ctx, match, timeout)
		if sidecarErr != nil {
			l.reads.noteListing(sidecarErr)
			return nil, sidecarErr
		}
		metadata.Verified = verified
		backups = append(backups, metadata)
	}

	// Sort by timestamp (newest first)
	sort.Slice(backups, func(i, j int) bool {
		return backups[i].Timestamp.After(backups[j].Timestamp)
	})

	return backups, nil
}

// loadMetadata loads metadata for a backup file
func (l *LocalStorage) loadMetadata(ctx context.Context, backupFile string) (*types.BackupMetadata, error) {
	isBundle := strings.HasSuffix(backupFile, ".bundle.tar")
	l.logger.Debug("Local storage: loadMetadata for %s (isBundle=%v)", backupFile, isBundle)

	timeout := fsIoTimeout(l.config)

	if !l.reads.open() {
		return nil, errReadsStopped
	}

	// If file IS a bundle → read metadata from INSIDE the bundle. Bounded as a unit
	// so a dead/stale mount cannot wedge the open or the bundle (tar) read.
	if isBundle {
		l.logger.Debug("Local storage: reading metadata from inside bundle %s", backupFile)
		metadata, err := safefs.Run(ctx, "local-bundle-meta", backupFile, timeout, func() (*types.BackupMetadata, error) {
			return l.loadMetadataFromBundle(ctx, backupFile)
		})
		if l.reads.listingStopped() == nil {
			l.reads.note(err)
		}
		return metadata, err
	}

	// If file is NOT a bundle → read metadata from OUTSIDE (sidecar .metadata file)
	metadataFile := backupFile + ".metadata"
	l.logger.Debug("Local storage: looking for sidecar metadata %s", metadataFile)
	if _, err := safefs.Stat(ctx, metadataFile, timeout); err != nil {
		l.reads.note(err)
		l.logger.Debug("Local storage: sidecar metadata %s missing/inaccessible: %v", metadataFile, err)
		return nil, err
	}

	manifest, err := safefs.Run(ctx, "local-loadmanifest", metadataFile, timeout, func() (*backup.Manifest, error) {
		return loadSidecarManifest(metadataFile)
	})
	l.reads.note(err)
	if err != nil {
		return nil, err
	}

	metadata := &types.BackupMetadata{
		BackupFile:  backupFile,
		Timestamp:   manifest.CreatedAt,
		Size:        manifest.ArchiveSize,
		Checksum:    manifest.SHA256,
		Hostname:    manifest.Hostname,
		ServerID:    manifest.ServerID,
		ProxmoxType: types.ProxmoxType(manifest.ProxmoxType),
		Compression: types.CompressionType(manifest.CompressionType),
		Version:     manifest.ScriptVersion,
	}

	if metadata.Timestamp.IsZero() || metadata.Size == 0 {
		stat, statErr := safefs.Stat(ctx, backupFile, timeout)
		if safefs.IsAbandoned(statErr) {
			// A stat of the listing, not a manifest read: the manifest gate stays open.
			l.reads.noteListing(statErr)
			return nil, statErr
		}
		if statErr == nil {
			if metadata.Timestamp.IsZero() {
				metadata.Timestamp = stat.ModTime()
			}
			if metadata.Size == 0 {
				metadata.Size = stat.Size()
			}
		}
	}

	return metadata, nil
}

func (l *LocalStorage) loadMetadataFromBundle(ctx context.Context, bundlePath string) (*types.BackupMetadata, error) {
	l.logger.Debug("Local storage: loadMetadataFromBundle called for %s", bundlePath)

	// One reader for both callers: manifestFromBundle owns the tar scan and the
	// confined open, this function only maps the result. The two used to be separate
	// copies and had already drifted (bundleSuffix here, the ".bundle.tar" literal
	// there).
	manifest, err := readBundleManifest(bundlePath)
	if err != nil {
		l.logger.Debug("Local storage: failed to read manifest from bundle %s: %v", bundlePath, err)
		return nil, err
	}

	metadata := &types.BackupMetadata{
		BackupFile:  bundlePath,
		Timestamp:   manifest.CreatedAt,
		Size:        manifest.ArchiveSize,
		Checksum:    manifest.SHA256,
		Hostname:    manifest.Hostname,
		ServerID:    manifest.ServerID,
		ProxmoxType: types.ProxmoxType(manifest.ProxmoxType),
		Compression: types.CompressionType(manifest.CompressionType),
		Version:     manifest.ScriptVersion,
	}

	// Bounded like every other filesystem access in this file. The caller already
	// wraps this whole function in safefs.Run, but that bound only frees the CALLER:
	// safefs abandons the worker rather than joining it, so a bare os.Stat on a stale
	// mount would leave a goroutine pinned on it for the process lifetime.
	if metadata.Timestamp.IsZero() || metadata.Size == 0 {
		stat, statErr := safefs.Stat(ctx, bundlePath, fsIoTimeout(l.config))
		if safefs.IsAbandoned(statErr) {
			// A stat of the listing, not a manifest read: the manifest gate stays open.
			l.reads.noteListing(statErr)
			return nil, statErr
		}
		if statErr == nil {
			if metadata.Timestamp.IsZero() {
				metadata.Timestamp = stat.ModTime()
			}
			if metadata.Size == 0 {
				metadata.Size = stat.Size()
			}
		}
	}

	return metadata, nil
}

// Delete removes a backup file and its associated files
func (l *LocalStorage) Delete(ctx context.Context, backupFile string) (err error) {
	done := logging.DebugStart(l.logger, "local delete", "file=%s", backupFile)
	defer func() { done(err) }()
	_, err = l.deleteBackupInternal(ctx, backupFile)
	return err
}

func (l *LocalStorage) deleteBackupInternal(ctx context.Context, backupFile string) (bool, error) {
	return l.retention().deleteBackup(ctx, backupFile)
}

// retention is this destination as the retention code it shares with the other
// folder-backed destination sees it (retention_fs.go): LOG_PATH is its log folder.
func (l *LocalStorage) retention() fsRetention {
	ret := fsRetention{
		logger:   l.logger,
		config:   l.config,
		basePath: l.basePath,
		hostname: l.hostname,
		aliases:  l.hostAliases,
		thisRun:  l.thisRunArchive,
		tally:    &l.retTally,
		lastRet:  &l.lastRet,
		text:     localRetentionText,
	}
	if l.config != nil {
		ret.logPath = l.config.LogPath
	}
	return ret
}

// ApplyRetention removes old backups according to retention policy
// Supports both simple (count-based) and GFS (time-distributed) policies
func (l *LocalStorage) ApplyRetention(ctx context.Context, config RetentionConfig) (deleted int, err error) {
	done := logging.DebugStart(l.logger, "local retention", "policy=%s max=%d", config.Policy, config.MaxBackups)
	defer func() { done(err) }()

	// Publish what this host owns here, net of what this pass then deletes. Declared
	// before the first return so EVERY exit records something, including the two
	// error bails above the scope call, which leave it invalid and let the reporter
	// fall back to the unscoped total. The values are filled in once the listing has
	// been scoped, a few lines down.

	// lastRet is only assigned on the delete paths, so a pass that deletes nothing
	// used to leave the previous pass's BackupsDeleted standing beside a freshly
	// published scope: one struct, two different ages. Reset it here so every field
	// LastRetentionSummary returns describes THIS pass.
	//
	// The reset alone still leaves a reader unable to tell those zeros apart from a
	// healthy pass that had nothing to delete, so the same closure publishes whether
	// the pass finished, taken from the named err. A panic unwinds through it with
	// err still nil and would publish "completed"; that is true of the scope
	// publication beside it as well, and a panicking retention pass ends the run
	// (capturePanicExit, cmd/proxsave/main_lifecycle.go) with nobody left to read a
	// summary.
	// Reset together: the flag describes this struct, so leaving it set here made
	// the value report a COMPLETED pass beside counts this pass had just zeroed,
	// which is the one-struct-two-ages state the reset exists to prevent.
	l.lastRet, l.lastRetCompleted, l.retTally = RetentionSummary{}, false, retentionTally{}
	owned, scoped := 0, false
	defer func() {
		l.scopeOwned, l.scopeValid, l.lastRetCompleted = owned-deleted, scoped, err == nil
	}()

	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// List all backups
	l.logger.Debug("Local storage: listing backups for retention policy '%s'", config.Policy)
	backups, err := l.List(ctx)
	if err == nil && !l.reads.open() {
		// The manifest gate closed in this run: no candidate is judged on a filename or an
		// mtime standing in for a manifest that was not read, whatever List returned.
		err = errReadsStopped
	}
	if err != nil {
		// Not critical: a backup that could not be deleted is one backup too many,
		// never a backup lost. The run continues and the caller closes the block with
		// "Retention not applied".
		l.logger.Debug("Local storage: retention - could not list the backups: %v", err)
		l.logger.Info("  List failed: %s", ErrorCause(err))
		return 0, &StorageError{
			Location:    LocationPrimary,
			Operation:   "apply_retention",
			Path:        l.basePath,
			Err:         err,
			IsCritical:  false,
			Recoverable: true,
		}
	}
	id := retentionIdentity{hostname: l.hostname, aliases: l.hostAliases, serverID: l.serverID, thisRunArchive: l.thisRunArchive}
	l.retTally.noMetadata = logListingNoMetadata(l.logger, l.ownedNoMetadata(backups, id))

	// Drop anything this host does not own before counting or deleting: the
	// "*-backup-*" glob that produced this list matches every hostname, and the list
	// also carries other spellings of this host's own name.
	scope, err := applyRetentionHostScope("Local storage", id, backups, l.logger)
	if err != nil {
		// This machine cannot name itself, so no backup can be attributed to it: the
		// pass does not start and the caller closes the block with "Retention not
		// applied". The fact line was printed by applyRetentionHostScope.
		return 0, &StorageError{
			Location:    LocationPrimary,
			Operation:   "apply_retention",
			Path:        l.basePath,
			Err:         err,
			IsCritical:  false,
			Recoverable: true,
		}
	}
	backups = scope.owned
	l.retTally.notRotated = scope.notRotated
	l.retTally.sharedWith = scope.sharedWith

	// This is the only frame that knows the number: the listing above matches every
	// hostname, and GetStats reruns that same unscoped listing for its own count. The
	// steady state, "already within the limit", returns early a few lines down and
	// used to record nothing at all, so the healthy run was exactly the one where the
	// notification fell back to counting every host's archives (discussion #292).
	//
	// Only this host's own backups are counted (owned by name or adopted by server
	// identity), the same number the statistics print for this location.
	//
	// Left invalid when the host cannot name itself: the pass returned above, so
	// publishing 0 would print "0/7" beside a directory holding forty archives, which
	// is a worse lie than the one being fixed.
	owned, scoped = len(backups), true

	if len(backups) == 0 {
		l.logger.Debug("Local storage: no backups to apply retention")
		return 0, nil
	}

	// Apply appropriate retention policy
	if config.Policy == "gfs" {
		deleted, err = l.applyGFSRetention(ctx, backups, config)
	} else {
		deleted, err = l.applySimpleRetention(ctx, backups, config.MaxBackups)
	}
	if err != nil {
		return deleted, err
	}
	if err := l.pruneOrphanLogs(ctx, backups); err != nil {
		return deleted, err
	}
	return deleted, nil
}

// ownedNoMetadata returns the names of the last List's archives without metadata that
// this host rotates. Another host's archive, or one nothing names, is never deleted
// here: named and counted, it repeated the WARNING and exit 1 on every run.
func (l *LocalStorage) ownedNoMetadata(backups []*types.BackupMetadata, id retentionIdentity) []string {
	if len(l.lastNoMetadata) == 0 {
		return nil
	}
	owned, _ := scopeRetentionToHost(backups, id)
	ownedNames := make(map[string]bool, len(owned))
	for _, b := range owned {
		ownedNames[filepath.Base(b.BackupFile)] = true
	}
	var names []string
	for _, name := range l.lastNoMetadata {
		if ownedNames[name] {
			names = append(names, name)
			continue
		}
		l.logger.Debug("Local storage: retention - %s has no metadata and is not this host's, left out of the count", name)
	}
	return names
}

// pruneOrphanLogs runs the orphan-log pass (log_orphans.go) on LOG_PATH once the
// archives are rotated, and folds what it did into this pass's summary.
func (l *LocalStorage) pruneOrphanLogs(ctx context.Context, backups []*types.BackupMetadata) error {
	return l.retention().pruneOrphanLogs(ctx, backups)
}

// applyGFSRetention applies GFS (Grandfather-Father-Son) retention policy
func (l *LocalStorage) applyGFSRetention(ctx context.Context, backups []*types.BackupMetadata, config RetentionConfig) (int, error) {
	return l.retention().applyGFS(ctx, backups, config)
}

// applySimpleRetention applies simple count-based retention policy
func (l *LocalStorage) applySimpleRetention(ctx context.Context, backups []*types.BackupMetadata, maxBackups int) (int, error) {
	return l.retention().applySimple(ctx, backups, maxBackups)
}

// LastRetentionSummary returns information about the latest retention run.
// See RetentionReporter (storage.go) for what the value is worth and when:
// PassCompleted is false until a pass has run and finished, and the counts beside
// it are zero while it is.
func (l *LocalStorage) LastRetentionSummary() RetentionSummary {
	s := l.lastRet
	s.ScopeValid, s.Owned, s.PassCompleted = l.scopeValid, l.scopeOwned, l.lastRetCompleted
	l.retTally.apply(&s)
	return s
}

// VerifyUpload is not applicable for local storage
func (l *LocalStorage) VerifyUpload(ctx context.Context, localFile, remoteFile string) (bool, error) {
	return true, nil
}

// GetStats returns storage statistics
func (l *LocalStorage) GetStats(ctx context.Context) (stats *StorageStats, err error) {
	done := logging.DebugStart(l.logger, "local stats", "path=%s", l.basePath)
	defer func() { done(err) }()
	backups, err := l.List(ctx)
	if err != nil {
		return nil, err
	}

	// Only this host's backups are counted: the listing matches every hostname.
	stats = ownedStorageStats(backups, retentionIdentity{hostname: l.hostname, aliases: l.hostAliases, serverID: l.serverID})
	l.logger.Debug("Local storage: stats - %d of %d listed backups are this host's", stats.TotalBackups, stats.ListedBackups)

	if l.fsInfo != nil {
		stats.FilesystemType = l.fsInfo.Type
	}

	// Get available/total space using statfs (bounded against a dead/stale mount).
	if stat, err := safefs.Statfs(ctx, l.basePath, fsIoTimeout(l.config)); err == nil {
		total, available, used := safefs.SpaceUsageFromStatfs(stat)
		stats.AvailableSpace = available
		stats.TotalSpace = total
		stats.UsedSpace = used
	}

	return stats, nil
}
