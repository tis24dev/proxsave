package storage

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
	"github.com/tis24dev/proxsave/pkg/utils"
)

// SecondaryStorage implements the Storage interface for secondary (remote) filesystem storage
// This is typically a network mount (NFS/CIFS) or another local path
// All errors from secondary storage are NON-FATAL - they log warnings but don't abort the backup
type SecondaryStorage struct {
	config *config.Config
	logger *logging.Logger
	// hostname is this machine's name, resolved once at construction: retention
	// only prunes backups this host owns.
	hostname string
	// hostAliases are the other names this machine answers to, built from the one
	// name this run's writer stamped into the archives it produced ("hostname -f",
	// so usually the FQDN). Empty on a machine with no domain, which leaves
	// retention as strict as it has always been.
	hostAliases []string
	// serverID is this host's own server identity. See LocalStorage.serverID: it can
	// only ever confirm a claim the hostname already makes ambiguously.
	serverID   string
	basePath   string
	fsDetector *FilesystemDetector
	fsInfo     *FilesystemInfo
	// reads stops the manifest reads of this location after the first abandoned one.
	reads   readGate
	lastRet RetentionSummary
	// thisRunArchive is the base name of the archive the last Store was handed. See
	// LocalStorage.thisRunArchive.
	thisRunArchive string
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
	storeIssues *storeIssueRecorder
	// lastListGap is what the last List could not see; retention prints it as a fact.
	lastListGap listingGap
	// detectErr is why the last DetectFilesystem fell back to an unknown filesystem.
	detectErr error
}

// NewSecondaryStorage creates a new secondary storage instance.
//
// writtenHostname is the name this run's writer stamps into the archives it
// produces (resolveHostname in package main, which prefers "hostname -f"). It is
// what lets retention recognise its own FQDN-named archives while os.Hostname only
// reports the kernel short name. Pass "" when the caller never runs retention: that
// is safe but strict, and archives written under any other spelling of this
// machine's name stop being rotated.
func NewSecondaryStorage(cfg *config.Config, logger *logging.Logger, writtenHostname string) (*SecondaryStorage, error) {
	host := resolveRetentionHostname()
	serverID := types.NormalizeServerID(cfg.ServerID)
	logRetentionServerIdentity(logger, "Secondary storage", serverID)
	return &SecondaryStorage{
		config:      cfg,
		logger:      logger,
		hostname:    host,
		hostAliases: retentionHostAliases(host, []string{writtenHostname}),
		serverID:    serverID,
		basePath:    cfg.SecondaryPath,
		fsDetector:  NewFilesystemDetector(logger, WithIOTimeout(fsIoTimeout(cfg)), WithDryRun(cfg.DryRun), BackupOwnerProbe(cfg)),
	}, nil
}

// Name returns the storage backend name
func (s *SecondaryStorage) Name() string {
	return "Secondary Storage"
}

// Location returns the backup location type
func (s *SecondaryStorage) Location() BackupLocation {
	return LocationSecondary
}

// IsEnabled returns true if secondary storage is configured
func (s *SecondaryStorage) IsEnabled() bool {
	return s.config.SecondaryEnabled && s.basePath != ""
}

// IsCritical returns false because secondary storage is non-critical
// Failures in secondary storage should NOT abort the backup
func (s *SecondaryStorage) IsCritical() bool {
	return false
}

// DetectFilesystem detects the filesystem type for the secondary path
func (s *SecondaryStorage) DetectFilesystem(ctx context.Context) (info *FilesystemInfo, err error) {
	done := logging.DebugStart(s.logger, "secondary detect filesystem", "path=%s", s.basePath)
	defer func() { done(err) }()
	// Ensure directory exists (bounded: secondary is typically an NFS/CIFS mount).
	// A dry run creates no destination directory: a missing one stops here.
	s.detectErr = nil
	if dryRunMissingDirectory(ctx, s.logger, s.config, s.basePath) {
		return nil, &StorageError{
			Location:    LocationSecondary,
			Operation:   "detect_filesystem",
			Path:        s.basePath,
			Err:         &DirectoryMissingError{Path: s.basePath},
			IsCritical:  false,
			Recoverable: true,
		}
	}
	if err := safefs.MkdirAll(ctx, s.basePath, 0700, fsIoTimeout(s.config)); err != nil {
		// Non-critical: the storage initialization prints "  Directory not created"
		// and disables the destination for the run.
		s.logger.Debug("Secondary Storage: setup - cannot create the backup directory %s: %v", s.basePath, err)
		return nil, &StorageError{
			Location:    LocationSecondary,
			Operation:   "detect_filesystem",
			Path:        s.basePath,
			Err:         &DirectoryError{Err: err},
			IsCritical:  false,
			Recoverable: true,
		}
	}

	fsInfo, err := s.fsDetector.DetectFilesystem(ctx, s.basePath)
	if err != nil {
		// Non-critical: the copy still runs, without ownership and permission
		// hardening. The storage initialization prints the cause and the outcome
		// (DetectionFailure).
		s.logger.Debug("Secondary Storage: setup - failed to detect the filesystem type, copying without permission hardening: %v", err)
		s.detectErr = err
		// Create minimal fsInfo with unknown type
		fsInfo = &FilesystemInfo{
			Path:              s.basePath,
			Type:              FilesystemUnknown,
			SupportsOwnership: false,
		}
	}

	s.fsInfo = fsInfo
	return fsInfo, nil
}

// Store copies a backup file to secondary storage using an atomic Go-based copy
func (s *SecondaryStorage) Store(ctx context.Context, backupFile string, metadata *types.BackupMetadata) (err error) {
	done := logging.DebugStart(s.logger, "secondary store", "file=%s", filepath.Base(backupFile))
	defer func() { done(err) }()
	s.thisRunArchive = filepath.Base(backupFile)
	s.logger.Debug("Secondary storage: preparing to store %s", filepath.Base(backupFile))
	// Check context
	if err := ctx.Err(); err != nil {
		s.logger.Debug("Secondary storage: store aborted due to context cancellation")
		return err
	}

	issues := &storeIssueRecorder{}
	s.storeIssues = issues

	bundleEnabled := s.config != nil && s.config.BundleAssociatedFiles
	sourceFile := backupFile
	if bundleEnabled {
		sourceFile = bundlePathFor(sourceFile)
	}

	// Verify source file exists (bounded against a dead/stale mount).
	if _, err := safefs.Stat(ctx, sourceFile, fsIoTimeout(s.config)); err != nil {
		// Bounded against a dead/stale mount: see the twin in cloud.go. A failure is
		// as likely to be a timeout as a missing file, and the error names the path.
		s.logger.Debug("Secondary Storage: copy - failed to read the backup: %v", err)
		s.logger.Info("  Source file not accessible: %s", safefs.SystemErrorText(err))
		return &StorageError{
			Location:    LocationSecondary,
			Operation:   "store",
			Path:        sourceFile,
			Err:         fmt.Errorf("source file could not be read: %w", err),
			IsCritical:  false,
			Recoverable: false,
		}
	}

	// Ensure destination directory exists (bounded against a dead/stale mount).
	if err := safefs.MkdirAll(ctx, s.basePath, 0700, fsIoTimeout(s.config)); err != nil {
		s.logger.Debug("Secondary storage: failed to create destination folder %s", s.basePath)
		s.logger.Debug("Secondary Storage: copy - failed to create the destination directory %s: %v", s.basePath, err)
		s.logger.Info("  Directory not created: %s", safefs.SystemErrorText(err))
		return &StorageError{
			Location:    LocationSecondary,
			Operation:   "store",
			Path:        s.basePath,
			Err:         fmt.Errorf("failed to create destination directory: %w", err),
			IsCritical:  false,
			Recoverable: true,
		}
	}

	// Determine destination filename
	destFile := filepath.Join(s.basePath, filepath.Base(sourceFile))

	s.logger.Debug("Secondary Storage: Start copy...")
	s.logger.Debug("Copying backup to secondary storage: %s -> %s", filepath.Base(sourceFile), s.basePath)

	// Without ownership the mode copyFile mirrors from the source is the one each copy keeps:
	// a copy whose mode could not be set is reported below, where the ownership branch
	// reports its own.
	type modeFailure struct {
		path string
		err  error
	}
	var modeFailures []modeFailure
	modeFailed := func(path string, err error) { modeFailures = append(modeFailures, modeFailure{path, err}) }

	if err := s.copyFile(ctx, sourceFile, destFile, modeFailed); err != nil {
		s.logger.Debug("Secondary Storage: copy - failed for %s: %v", filepath.Base(sourceFile), err)
		s.logger.Info("  Copy failed: %s", safefs.SystemErrorText(err))
		return &StorageError{
			Location:    LocationSecondary,
			Operation:   "store",
			Path:        sourceFile,
			Err:         fmt.Errorf("copy failed: %w", err),
			IsCritical:  false,
			Recoverable: true,
		}
	}

	// Copy associated files if not bundled
	if !bundleEnabled {
		associatedFiles := []string{
			backupFile + ".sha256",
			backupFile + ".metadata",
			backupFile + ".metadata.sha256",
		}
		failedAssoc := make([]string, 0)

		for _, srcFile := range associatedFiles {
			// Lstat, not Stat: a sidecar that is not a regular file (a symlink another
			// host planted on the share) is not copied.
			if fi, err := safefs.Lstat(ctx, srcFile, fsIoTimeout(s.config)); err != nil {
				continue // Skip if doesn't exist
			} else if !fi.Mode().IsRegular() {
				s.logger.Debug("Secondary Storage: copy - skipping sidecar %s: not a regular file", filepath.Base(srcFile))
				continue
			}

			destAssocFile := filepath.Join(s.basePath, filepath.Base(srcFile))
			if err := s.copyFile(ctx, srcFile, destAssocFile, modeFailed); err != nil {
				s.logger.Debug("Secondary Storage: copy - failed for an associated file: %v", err)
				s.logger.Info("  Sidecar failed: %s: %s", filepath.Base(srcFile), safefs.SystemErrorText(err))
				issues.add(StoreIssueSidecarNotSaved)
				failedAssoc = append(failedAssoc, filepath.Base(srcFile))
				// Continue with other files
			}
		}

		if len(failedAssoc) > 0 {
			s.logger.Debug("Secondary Storage: copy - %d associated file(s) failed: %s",
				len(failedAssoc), strings.Join(failedAssoc, ", "))
		}
	}

	// Set owner and mode on every copied file of the backup set (best effort)
	if s.fsInfo != nil && s.fsInfo.SupportsOwnership {
		setBackupSetPermissions(ctx, s.config, s.logger, s.fsDetector, s.fsInfo, destFile, func(path string, err error) {
			s.logger.Debug("Secondary Storage: permissions - failed to set them on %s: %v",
				filepath.Base(path), err)
			logPermissionsFailure(s.logger, path, err)
			issues.add(StoreIssuePermissionsNotSet)
		})
	} else if s.fsInfo != nil {
		for _, f := range modeFailures {
			logPermissionsFailure(s.logger, f.path, f.err)
			issues.add(StoreIssuePermissionsNotSet)
		}
	}

	s.logger.Debug("✓ Secondary Storage: File copied")

	if count := s.countBackups(ctx); count >= 0 {
		s.logger.Debug("Secondary storage: current backups detected after copy: %d", count)
	} else {
		s.logger.Debug("Secondary storage: unable to count backups after copy (see previous log for details)")
	}

	return nil
}

// countBackups lists current backups on secondary storage for logging/diagnostic purposes.
// LastStoreIssues implements StoreReporter.
func (s *SecondaryStorage) LastStoreIssues() []StoreIssue {
	return s.storeIssues.list()
}

// DetectionFailure is why the last DetectFilesystem fell back to an unknown
// filesystem, nil when it did not.
func (s *SecondaryStorage) DetectionFailure() error {
	return s.detectErr
}

func (s *SecondaryStorage) countBackups(ctx context.Context) int {
	backups, err := s.List(ctx)
	if err != nil {
		s.logger.Debug("Secondary storage: failed to list backups for recount: %v", err)
		return -1
	}
	return len(backups)
}

// secondaryStatTemp is the fstat of the temp file before the rename; a seam so a test can park it.
var secondaryStatTemp = func(f *os.File) (os.FileInfo, error) { return f.Stat() }

// secondaryLstatDest is the lstat of the destination after the rename; a seam so a test
// can make it fail.
var secondaryLstatDest = safefs.Lstat

// errDestinationReplaced is why a copy that was renamed into place is reported as failed:
// what sits at the destination is no longer the file this copy wrote.
var errDestinationReplaced = errors.New("destination was replaced during the copy")

// secondaryCloseSourceFile closes the read source after a copy. It is a seam so
// a test can prove that a close failure on the success path (after the
// destination has been durably renamed) is treated as best-effort read-side
// cleanup and never turns a committed copy into a reported failure.
var secondaryCloseSourceFile = func(f *os.File) error { return f.Close() }

// secondaryFchmod is the chmod copyFile mirrors the source mode with, on the open temp file;
// a seam so a test can make it fail or swap the temp name under it.
var secondaryFchmod = func(f *os.File, mode os.FileMode) error { return f.Chmod(mode) }

// secondaryWorkerHook runs first in the bounded workers that touch the temp descriptor
// ("chmod", "chtimes", "close"); a seam so a test can make a worker run late, after the
// caller gave up on it.
var secondaryWorkerHook = func(op string, f *os.File) {}

// secondaryOpenSource opens the source of a copy: no symlink is followed and only a
// regular file is accepted. A seam so a test can make the open hang like a dead mount.
var secondaryOpenSource = safefs.OpenRegular

// secondaryStatSource is the fstat of the opened source; a seam so a test can make it hang
// like a dead mount.
var secondaryStatSource = func(f *os.File) (os.FileInfo, error) { return f.Stat() }

// copyFile copies a file using Go's io.Copy. modeFailed, when not nil, is told about a
// copy that was committed without the source mode (the chmod failed). On a FAT-family
// filesystem the source mode is not mirrored: there are no Unix permissions to set.
func (s *SecondaryStorage) copyFile(ctx context.Context, src, dest string, modeFailed func(path string, err error)) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}

	// Bound the leaf metadata/open/finalize syscalls AND the byte-transfer loop
	// (via safefs.CopyBounded below) so a dead/stale secondary mount cannot wedge
	// any of them in an uninterruptible syscall.
	to := fsIoTimeout(s.config)

	// The source is opened once, without following a symlink and only if it is a regular
	// file: BACKUP_PATH may be on a share another host writes, and a sidecar swapped for a
	// symlink must not have the file it names copied. Its mode and times are the
	// descriptor's own.
	sourceFile, err := safefs.Run(ctx, "secondary-open-src", src, to, func() (*os.File, error) {
		return secondaryOpenSource(src, os.O_RDONLY, 0)
	})
	if err != nil {
		return fmt.Errorf("failed to open source file %s: %w", src, err)
	}
	sourceInfo, err := safefs.Run(ctx, "stat", src, to, func() (os.FileInfo, error) {
		return secondaryStatSource(sourceFile)
	})
	if err != nil {
		if !safefs.IsAbandoned(err) { // an abandoned worker may still use the descriptor
			_, _ = safefs.Run(ctx, "secondary-close-src", src, to, func() (struct{}, error) {
				return struct{}{}, sourceFile.Close()
			})
		}
		return fmt.Errorf("failed to stat source file %s: %w", src, err)
	}
	defer func() {
		if sourceFile == nil { // abandoned copy worker may still hold this fd
			return
		}
		// Best-effort read-side cleanup: on the success path the destination has
		// already been durably renamed into place before this runs, so a failed or
		// timed-out close of the read-only source must NOT turn a committed copy
		// into a reported failure (that would drive misleading retries / duplicate
		// backups). On the error paths err is already set, so this never masks a
		// pre-commit failure either.
		if _, closeErr := safefs.Run(ctx, "secondary-close-src", src, to, func() (struct{}, error) {
			return struct{}{}, secondaryCloseSourceFile(sourceFile)
		}); closeErr != nil {
			s.logger.Debug("Secondary storage: failed to close source file %s: %v", src, closeErr)
		}
	}()

	destDir := filepath.Dir(dest)
	if err := safefs.MkdirAll(ctx, destDir, 0700, to); err != nil {
		return fmt.Errorf("failed to create destination directory %s: %w", destDir, err)
	}

	tempFile, err := safefs.CreateTemp(ctx, destDir, fmt.Sprintf(".tmp-%s-", filepath.Base(dest)), to)
	if err != nil {
		return fmt.Errorf("failed to create temporary file in %s: %w", destDir, err)
	}
	tempName := tempFile.Name()
	// The workers below read tf and tfName, which are never reassigned: the caller clears
	// tempFile and tempName once it abandons a worker, and the worker may still be running.
	tf, tfName := tempFile, tempName
	defer func() {
		if tempFile != nil {
			if _, closeErr := safefs.Run(ctx, "secondary-close-temp", tempName, to, func() (struct{}, error) {
				secondaryWorkerHook("close", tf)
				return struct{}{}, tf.Close()
			}); closeErr != nil && err == nil {
				err = fmt.Errorf("failed to close temporary file %s: %w", tempName, closeErr)
			}
		}
		if tempName != "" {
			if removeErr := safefs.Remove(ctx, tempName, to); removeErr != nil && err == nil && !os.IsNotExist(removeErr) {
				err = fmt.Errorf("failed to remove temporary file %s: %w", tempName, removeErr)
			}
		}
	}()

	start := time.Now()

	// Stream the bytes under a per-chunk stall budget so a mount dying mid-copy
	// cannot wedge Read/Write in an uninterruptible (D-state) syscall. The copy
	// bypasses the shared safefs limiter (it is sequential, so it self-throttles
	// to one in-flight worker and must not erode the slot budget the critical
	// paths rely on). On a stalled chunk the worker is abandoned and may still
	// hold these handles, so on abandonment we drop them and skip the closes.
	written, copyErr := safefs.CopyBounded(ctx, tempFile, sourceFile, 1024*1024, to, "secondary-copy", src)
	if copyErr != nil {
		if safefs.IsAbandoned(copyErr) {
			tempFile = nil
			sourceFile = nil
		}
		return fmt.Errorf("stream copy %s -> %s: %w", src, dest, copyErr)
	}

	if _, err := safefs.Run(ctx, "secondary-sync-temp", tempName, to, func() (struct{}, error) {
		return struct{}{}, tf.Sync()
	}); err != nil {
		return fmt.Errorf("failed to sync temporary file %s: %w", tempName, err)
	}

	// Mode and times go on the open descriptor, never on the temp's name: the share's writer
	// can swap the name for a symlink at any time.
	var modeErr error
	if s.fsInfo != nil && s.fsInfo.Type.hasNoUnixModes() {
		s.logger.Debug("Secondary storage: mode of %s not mirrored (%s has no Unix permissions)", filepath.Base(dest), s.fsInfo.Type)
	} else {
		_, modeErr = safefs.Run(ctx, "chmod", tempName, to, func() (struct{}, error) {
			secondaryWorkerHook("chmod", tf)
			return struct{}{}, secondaryFchmod(tf, sourceInfo.Mode())
		})
		if modeErr != nil {
			s.logger.Debug("Secondary storage: unable to mirror permissions on %s: %v", tempName, modeErr)
		}
	}
	_, timesErr := safefs.Run(ctx, "secondary-chtimes", tempName, to, func() (struct{}, error) {
		secondaryWorkerHook("chtimes", tf)
		return struct{}{}, safefs.ChtimesHeld(tf, tfName, sourceInfo.ModTime(), sourceInfo.ModTime())
	})
	if timesErr != nil {
		s.logger.Debug("Secondary storage: unable to mirror timestamps on %s: %v", tempName, timesErr)
	}
	// An abandoned worker may still use the descriptor (and /proc/self/fd/<n>): it is not
	// closed here. ChtimesHeld keeps it reachable until its syscall returns, and the
	// finalizer closes it after that.
	abandoned := safefs.IsAbandoned(modeErr) || safefs.IsAbandoned(timesErr)
	// The identity of the temp file, taken from its own descriptor: after the rename the
	// destination must still be this inode, not whatever the share's writer put there.
	tempInfo, statErr := safefs.Run(ctx, "secondary-stat-temp", tempName, to, func() (os.FileInfo, error) {
		return secondaryStatTemp(tf)
	})
	if statErr != nil {
		s.logger.Debug("Secondary storage: unable to stat the temporary file %s before the rename: %v", tempName, statErr)
		if abandoned || safefs.IsAbandoned(statErr) {
			tempFile = nil // an abandoned worker may still hold the descriptor
		}
		return statErr
	}
	if !abandoned {
		_, closeErr := safefs.Run(ctx, "secondary-close-temp", tempName, to, func() (struct{}, error) {
			secondaryWorkerHook("close", tf)
			return struct{}{}, tf.Close()
		})
		tempFile = nil
		if closeErr != nil {
			return fmt.Errorf("failed to close temporary file %s: %w", tempName, closeErr)
		}
	} else {
		tempFile = nil
	}

	if err := safefs.Rename(ctx, tempName, dest, to); err != nil {
		return fmt.Errorf("failed to finalize copy to %s: %w", dest, err)
	}
	tempName = ""
	// A rename moves whatever stood at the temp name, a symlink a writer of the share
	// swapped in included: the destination is only a copy if it is the regular file
	// whose descriptor this function wrote.
	destInfo, lstatErr := secondaryLstatDest(ctx, dest, to)
	if lstatErr != nil {
		s.logger.Debug("Secondary storage: unable to verify %s after the rename: %v", dest, lstatErr)
		if errors.Is(lstatErr, fs.ErrNotExist) {
			return errDestinationReplaced
		}
		// A timeout or any other failure: the copy cannot be confirmed, so it is not reported as done.
		return lstatErr
	}
	if !destInfo.Mode().IsRegular() || !os.SameFile(tempInfo, destInfo) {
		s.logger.Debug("Secondary storage: %s is not the file written to the temporary file (mode %v, same inode as the temporary file: %t)",
			dest, destInfo.Mode().Type(), os.SameFile(tempInfo, destInfo))
		return errDestinationReplaced
	}
	if modeErr != nil && modeFailed != nil {
		modeFailed(dest, modeErr)
	}

	elapsed := time.Since(start)
	var rateStr string
	if elapsed > 0 {
		rate := float64(written) / elapsed.Seconds()
		if rate < 0 {
			rate = 0
		}
		rateStr = fmt.Sprintf("%s/s", utils.FormatBytes(int64(rate)))
	} else {
		rateStr = "n/a"
	}
	s.logger.Debug("Copied %s (%s) to %s in %s (avg %s)", filepath.Base(src), utils.FormatBytes(written), dest, elapsed.Truncate(time.Millisecond), rateStr)
	return nil
}

// List returns all backups in secondary storage
func (s *SecondaryStorage) List(ctx context.Context) (backups []*types.BackupMetadata, err error) {
	done := logging.DebugStart(s.logger, "secondary list", "path=%s", s.basePath)
	defer func() { done(err) }()
	s.lastListGap = listingGap{}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// An earlier listing of this location abandoned a stat: the same path would park one more
	// worker on the shared limiter, so nothing is read or statted again, the directory included.
	if stopped := s.reads.listingStopped(); stopped != nil {
		return nil, stopped
	}

	// Find all backup files (legacy + Go naming)
	globPatterns := []string{
		"proxmox-backup-*.tar.*", // Legacy Bash naming
		"*-backup-*.tar*",        // Go pipeline naming (bundle included)
	}

	timeout := fsIoTimeout(s.config)
	var matches []string
	seen := make(map[string]struct{})
	for _, pattern := range globPatterns {
		patternMatches, err := safefs.Run(ctx, "secondary-glob", s.basePath, timeout, func() ([]string, error) {
			return globBackupNames(s.basePath, pattern)
		})
		if err != nil {
			s.logger.Debug("Secondary Storage: listing - failed: %v", err)
			listErr := &StorageError{
				Location:    LocationSecondary,
				Operation:   "list",
				Path:        s.basePath,
				Err:         err,
				IsCritical:  false,
				Recoverable: true,
			}
			// An abandoned glob parks a worker like an abandoned stat: not run again.
			if safefs.IsAbandoned(err) {
				s.reads.noteListing(listErr)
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

	// A stat that fails after the glob already matched the path is one of three very
	// different things, and the bare continue that used to be here treated them alike:
	// the entry left the slice, List returned a nil error, and nothing was written at
	// any level.
	//
	// Abandonment - the operator aborted, or the bound expired - is a property of the
	// run and not of any archive. It is reported once, by returning, because saying it
	// again for every match still to be stat'ed adds nothing and List runs at least
	// three times per backend per run.
	//
	// Gone since the glob ran is benign for a single archive: a backup deleted by hand
	// or by another run between two syscalls milliseconds apart. Debug, named. When it
	// is every archive AND the location itself has stopped answering, it is the dropped
	// mount, and that is reported after the loop.
	//
	// Anything else means the archive IS there and this run cannot see it. The list
	// then comes back SHORT with a nil error and every consumer believes it: retention
	// judges a subset, GetStats reports fewer archives than exist. The entry is still
	// skipped, because a size and a timestamp cannot be invented, but the count is
	// reported once after the loop.
	vanished := 0
	// unreadable holds one already-rendered entry per archive the listing lost, each
	// carrying its own cause, so no archive ever borrows another's. unreadableGap counts
	// them per bare cause, for the retention facts (one line per cause).
	var unreadable []string
	var unreadableGap listingGap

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

		// When bundling is enabled, skip standalone files that have a corresponding bundle
		if s.config != nil && s.config.BundleAssociatedFiles {
			if !strings.HasSuffix(match, ".bundle.tar") {
				// This is a standalone file, check if bundle exists
				bundlePath := match + ".bundle.tar"
				_, err := safefs.Stat(ctx, bundlePath, timeout)
				if safefs.IsAbandoned(err) {
					s.reads.noteListing(err)
					return nil, err
				}
				if err == nil {
					// Bundle exists, skip the standalone file
					s.logger.Debug("Skipping standalone file %s (bundle exists at %s)",
						filepath.Base(match), filepath.Base(bundlePath))
					continue
				}
			}
		}

		// Get file info (bounded against a dead/stale mount).
		stat, err := safefs.Stat(ctx, match, timeout)
		if err != nil {
			if safefs.IsAbandoned(err) {
				s.reads.noteListing(err)
				return nil, err
			}
			if os.IsNotExist(err) {
				vanished++
				s.logger.Debug("Secondary storage: %s vanished between the listing and its stat", filepath.Base(match))
				continue
			}
			unreadable = append(unreadable, fmt.Sprintf("%s: %s", listingFailureCause(err), filepath.Base(match)))
			unreadableGap.add(listingFailureCause(err), 1)
			continue
		}

		// A FIFO, a device or a socket under a backup name (or a symlink to one) is
		// planted: never listed and never opened.
		if plantedBackupName(stat.Mode()) {
			s.logger.Debug("Secondary storage: %s is a FIFO, device or socket, not listed as a backup", filepath.Base(match))
			continue
		}

		verified, sidecarErr := backupHasCompletionSidecar(ctx, match, timeout)
		if sidecarErr != nil {
			s.reads.noteListing(sidecarErr)
			return nil, sidecarErr
		}

		backups = append(backups, &types.BackupMetadata{
			BackupFile: match,
			Timestamp:  stat.ModTime(),
			Size:       stat.Size(),
			// Hostname is deliberately NOT resolved here: attributing a backup costs a
			// stat plus a manifest open and parse, and a bundle additionally a tar
			// scan. List also backs countBackups - which runs after every Store - and
			// GetStats, neither of which needs an owner, and the secondary location is
			// typically the slowest one (a NAS mount). ApplyRetention fills it in for
			// the entries it is about to judge, the same way the cloud backend does.
			Verified: verified,
		})
	}

	// Nothing readable came back out of a directory the glob had entries for. Probe
	// the location itself: a mount that dropped between the glob and the stats answers
	// for none of its paths, and that is the one report worth making, in place of the
	// per-archive noise. An empty directory never reaches here, because the glob found
	// nothing to skip.
	if skipped := vanished + len(unreadable); skipped > 0 {
		located := true
		if len(backups) == 0 {
			if _, statErr := safefs.Stat(ctx, s.basePath, timeout); statErr != nil {
				// An abandoned probe (cancel or bound expiry) is the run being
				// stopped, not the location answering for itself: return it, the
				// same way the per-archive loop above does, instead of reporting
				// a stopped location and handing retention an empty list.
				if safefs.IsAbandoned(statErr) {
					s.reads.noteListing(statErr)
					return nil, statErr
				}
				located = false
				s.logger.Debug("Secondary Storage: listing - location stopped answering, %d archive(s) not listed: %v",
					skipped, statErr)
				s.lastListGap = listingGap{}
				s.lastListGap.add(listingFailureCause(statErr), skipped)
			}
		}
		// The WARNING carries the datum - the count and the consequence - and stands
		// on its own at DEBUG_LEVEL=warning (internal/cli/args.go). The names moved to
		// DEBUG (2026-09-02, maintainer's call): on the faults this arm realistically
		// meets - EIO, ESTALE, EACCES on the mount - the cause is one and shared by
		// every archive, so per-name lines at a counting level would repeat one fault
		// N times. The names serve whoever digs, and the digger runs at debug; each
		// line carries the full subject so it stands alone on that screen.
		if located && len(unreadable) > 0 {
			for _, entry := range unreadable {
				s.logger.Debug("Secondary Storage: listing incomplete - %s", entry)
			}
			s.logger.Debug("Secondary Storage: listing incomplete, %d archive(s) could not be read - retention and the stats run on the rest.",
				len(unreadable))
			s.lastListGap = unreadableGap
		}
	}

	// Sort by timestamp (newest first)
	sort.Slice(backups, func(i, j int) bool {
		return backups[i].Timestamp.After(backups[j].Timestamp)
	})

	return backups, nil
}

// listingFailureCause reduces a stat error to the part two archives under the same
// fault have in common. A *fs.PathError prints the path it failed on, which is
// precisely what would make one broken mount look like N different causes.
func listingFailureCause(err error) string {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) && pathErr.Err != nil {
		return pathErr.Err.Error()
	}
	return err.Error()
}

// Delete removes a backup file and its associated files
func (s *SecondaryStorage) Delete(ctx context.Context, backupFile string) (err error) {
	done := logging.DebugStart(s.logger, "secondary delete", "file=%s", backupFile)
	defer func() { done(err) }()
	_, err = s.deleteBackupInternal(ctx, backupFile)
	return err
}

func (s *SecondaryStorage) deleteBackupInternal(ctx context.Context, backupFile string) (bool, error) {
	return s.retention().deleteBackup(ctx, backupFile)
}

// retention is this destination as the retention code it shares with the other
// folder-backed destination sees it (retention_fs.go): SECONDARY_LOG_PATH is its log folder.
func (s *SecondaryStorage) retention() fsRetention {
	ret := fsRetention{
		logger:   s.logger,
		config:   s.config,
		basePath: s.basePath,
		hostname: s.hostname,
		aliases:  s.hostAliases,
		thisRun:  s.thisRunArchive,
		tally:    &s.retTally,
		lastRet:  &s.lastRet,
		text:     secondaryRetentionText,
	}
	if s.config != nil {
		ret.logPath = s.config.SecondaryLogPath
	}
	return ret
}

// ApplyRetention removes old backups according to retention policy
// Supports both simple (count-based) and GFS (time-distributed) policies
func (s *SecondaryStorage) ApplyRetention(ctx context.Context, config RetentionConfig) (deleted int, err error) {
	done := logging.DebugStart(s.logger, "secondary retention", "policy=%s max=%d", config.Policy, config.MaxBackups)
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
	s.lastRet, s.lastRetCompleted, s.retTally = RetentionSummary{}, false, retentionTally{}
	owned, scoped := 0, false
	defer func() {
		s.scopeOwned, s.scopeValid, s.lastRetCompleted = owned-deleted, scoped, err == nil
	}()

	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// List all backups
	s.logger.Debug("Secondary storage: listing backups for retention policy '%s'", config.Policy)
	backups, err := s.List(ctx)
	if err != nil {
		s.logger.Debug("Secondary Storage: retention - could not list the backups: %v", err)
		s.logger.Info("  List failed: %s", ErrorCause(err))
		return 0, &StorageError{
			Location:    LocationSecondary,
			Operation:   "apply_retention",
			Path:        s.basePath,
			Err:         err,
			IsCritical:  false,
			Recoverable: true,
		}
	}
	s.retTally.notListed = logListingGap(s.logger, s.lastListGap)

	// Attribute each candidate to its owning host, then drop anything this host does
	// not own before counting or deleting. This matters most here: a shared NAS mount
	// is the documented secondary layout, so several hosts routinely write into the
	// same directory, and the "*-backup-*" glob that produced this list matches every
	// hostname.
	err = s.resolveRetentionOwners(ctx, backups)
	if err == nil && !s.reads.open() {
		// The manifest gate closed in this run: an owner taken from a filename because a
		// manifest was not read is not an owner, whatever the lookup returned.
		err = errReadsStopped
	}
	if err != nil {
		// Archives that were not inspected are not judged on their names: nothing is
		// deleted, as for a listing that failed.
		s.logger.Debug("Secondary Storage: retention - could not read the owners of the backups: %v", err)
		s.logger.Info("  List failed: %s", ErrorCause(err))
		return 0, &StorageError{
			Location:    LocationSecondary,
			Operation:   "apply_retention",
			Path:        s.basePath,
			Err:         err,
			IsCritical:  false,
			Recoverable: true,
		}
	}
	scope, err := applyRetentionHostScope("Secondary storage", retentionIdentity{hostname: s.hostname, aliases: s.hostAliases, serverID: s.serverID, thisRunArchive: s.thisRunArchive}, backups, s.logger)
	if err != nil {
		// See LocalStorage.ApplyRetention: a host that cannot name itself does not
		// start the pass.
		return 0, &StorageError{
			Location:    LocationSecondary,
			Operation:   "apply_retention",
			Path:        s.basePath,
			Err:         err,
			IsCritical:  false,
			Recoverable: true,
		}
	}
	backups = scope.owned
	s.retTally.notRotated = scope.notRotated
	s.retTally.sharedWith = scope.sharedWith

	// The shared NAS mount is the documented secondary layout, so this is the
	// location where the unscoped count was most often somebody else's
	// (discussion #292). Only this host's own backups are counted.
	owned, scoped = len(backups), true

	if len(backups) == 0 {
		s.logger.Debug("Secondary storage: no backups to apply retention")
		return 0, nil
	}

	// Apply appropriate retention policy
	if config.Policy == "gfs" {
		deleted, err = s.applyGFSRetention(ctx, backups, config)
	} else {
		deleted, err = s.applySimpleRetention(ctx, backups, config.MaxBackups)
	}
	if err != nil {
		return deleted, err
	}
	if err := s.pruneOrphanLogs(ctx, backups); err != nil {
		return deleted, err
	}
	return deleted, nil
}

// pruneOrphanLogs runs the orphan-log pass (log_orphans.go) on SECONDARY_LOG_PATH
// once the archives are rotated, and folds what it did into this pass's summary.
func (s *SecondaryStorage) pruneOrphanLogs(ctx context.Context, backups []*types.BackupMetadata) error {
	return s.retention().pruneOrphanLogs(ctx, backups)
}

// resolveRetentionOwners fills in each candidate's Hostname and ServerID from its
// manifest. It is the secondary twin of CloudStorage.resolveRetentionOwners and
// exists for the same reason: only retention needs to know who owns a backup, so
// only retention pays for finding out.
//
// It no longer skips an entry that already carries a Hostname. That guard was
// defensive while there was one field to resolve, since List() never fills it, but
// with two it becomes a half-resolution: a pre-filled name would leave the identity
// empty and silently disable the whole mechanism on this backend, with no other
// symptom. Both values are taken from ONE manifest read and each is written only
// where nothing was resolved yet, so the two facts can never come from two files.
//
// It returns the first error manifestOwnerFromLocalArchive returns (a manifest that could
// not be read or parsed, a read that timed out, or errReadsStopped once one did): the
// entries from there on were not inspected, and a caller that went on would judge them
// on their file names. Only a manifest that is truly missing leaves the name to decide.
func (s *SecondaryStorage) resolveRetentionOwners(ctx context.Context, backups []*types.BackupMetadata) error {
	timeout := fsIoTimeout(s.config)
	for _, b := range backups {
		if b == nil {
			continue
		}
		hostname, serverID, err := manifestOwnerFromLocalArchive(ctx, b.BackupFile, timeout, &s.reads)
		if err != nil {
			var unusable *manifestUnusableError
			if errors.As(err, &unusable) && unusable.detail != "" {
				s.logger.Debug("Secondary Storage: owner lookup - %s: %s", filepath.Base(b.BackupFile), unusable.detail)
			}
			s.logger.Debug("Secondary Storage: owner lookup - %s not inspected: %v", filepath.Base(b.BackupFile), err)
			return err
		}
		if strings.TrimSpace(b.Hostname) == "" {
			b.Hostname = hostname
		}
		if strings.TrimSpace(b.ServerID) == "" {
			b.ServerID = serverID
		}
	}
	return nil
}

// applyGFSRetention applies GFS (Grandfather-Father-Son) retention policy
func (s *SecondaryStorage) applyGFSRetention(ctx context.Context, backups []*types.BackupMetadata, config RetentionConfig) (int, error) {
	return s.retention().applyGFS(ctx, backups, config)
}

// applySimpleRetention applies simple count-based retention policy
func (s *SecondaryStorage) applySimpleRetention(ctx context.Context, backups []*types.BackupMetadata, maxBackups int) (int, error) {
	return s.retention().applySimple(ctx, backups, maxBackups)
}

// VerifyUpload is not applicable for secondary storage
func (s *SecondaryStorage) VerifyUpload(ctx context.Context, localFile, remoteFile string) (bool, error) {
	return true, nil
}

// LastRetentionSummary returns the latest retention summary.
// See RetentionReporter (storage.go) for what the value is worth and when.
func (s *SecondaryStorage) LastRetentionSummary() RetentionSummary {
	summary := s.lastRet
	summary.ScopeValid, summary.Owned, summary.PassCompleted = s.scopeValid, s.scopeOwned, s.lastRetCompleted
	s.retTally.apply(&summary)
	return summary
}

// GetStats returns storage statistics
func (s *SecondaryStorage) GetStats(ctx context.Context) (stats *StorageStats, err error) {
	done := logging.DebugStart(s.logger, "secondary stats", "path=%s", s.basePath)
	defer func() { done(err) }()
	backups, err := s.List(ctx)
	if err != nil {
		// List has already named the fault on every path that reaches it through the
		// glob; what this adds is that the location's figures are gone with it. On the
		// abandoned path (ctx checked at :382, before the glob) this is the only line.
		s.logger.Debug("Secondary Storage: stats - unavailable: %v", err)
		return nil, err
	}

	// Only this host's backups are counted: the listing matches every hostname, and
	// List reads no manifest, so the owners are looked up as retention looks them up.
	if err := s.resolveRetentionOwners(ctx, backups); err != nil {
		s.logger.Debug("Secondary Storage: stats - unavailable, the owners of the backups were not read: %v", err)
		return nil, err
	}
	stats = ownedStorageStats(backups, retentionIdentity{hostname: s.hostname, aliases: s.hostAliases, serverID: s.serverID})
	s.logger.Debug("Secondary Storage: stats - %d of %d listed backups are this host's", stats.TotalBackups, stats.ListedBackups)

	if s.fsInfo != nil {
		stats.FilesystemType = s.fsInfo.Type
	}

	// Get available/total space using statfs (bounded against a dead/stale mount).
	if stat, err := safefs.Statfs(ctx, s.basePath, fsIoTimeout(s.config)); err == nil {
		total, available, used := safefs.SpaceUsageFromStatfs(stat)
		stats.AvailableSpace = available
		stats.TotalSpace = total
		stats.UsedSpace = used
	}

	return stats, nil
}
