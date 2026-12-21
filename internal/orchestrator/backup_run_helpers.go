// Package orchestrator coordinates backup, restore, decrypt, and notification workflows.
package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"filippo.io/age"
	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/metrics"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

func (o *Orchestrator) shouldExportBackupMetrics(stats *BackupStats) bool {
	return stats != nil && o.cfg != nil && o.cfg.MetricsEnabled && !o.dryRun
}

func (o *Orchestrator) ensureBackupStatsTiming(stats *BackupStats) {
	if stats.EndTime.IsZero() {
		stats.EndTime = o.now()
	}
	if stats.Duration == 0 && !stats.StartTime.IsZero() {
		stats.Duration = stats.EndTime.Sub(stats.StartTime)
	}
}

func backupMetricsExitCode(stats *BackupStats, runErr error) int {
	if runErr == nil {
		if stats.ExitCode == 0 {
			return types.ExitSuccess.Int()
		}
		return stats.ExitCode
	}

	if backupErr, ok := errors.AsType[*BackupError](runErr); ok {
		return backupErr.Code.Int()
	}
	return types.ExitGenericError.Int()
}

func (o *Orchestrator) exportPrometheusBackupMetrics(stats *BackupStats) {
	m := stats.toPrometheusMetrics()
	if m == nil {
		return
	}
	// Secondary and cloud lines follow backup.env. A destination that is on there and
	// failed at startup is switched off for the run with a count never read (-1): its
	// line stays, at 0, like PBS below.
	m.SecEnabled = o.cfg.SecondaryEnabled
	if o.cfg.SecondaryStartupFailed {
		m.SecEnabled = true
		m.SecBackups = 0
	}
	m.CloudEnabled = o.cfg.CloudEnabled
	if o.cfg.CloudStartupFailed {
		m.CloudEnabled = true
		m.CloudBackups = 0
	}
	// The PBS line follows PBS_TARGET_ENABLED, not the PBS outcome: an early error has
	// no outcome and still reports 0, as does a PBS block that never got a count.
	if o.cfg.PBSTargetEnabled {
		m.PBSEnabled = true
		if r := stats.PBSTarget; r != nil && r.Backups > 0 {
			m.PBSBackups = r.Backups
		}
	}

	exporter := metrics.NewPrometheusExporter(o.cfg.MetricsPath, o.logger)
	if err := exporter.Export(m); err != nil {
		o.logger.Warning("Failed to export Prometheus metrics: %v", err)
	}
}

func (o *Orchestrator) parseFailedBackupLogCounts(stats *BackupStats) {
	if stats.LogFilePath == "" {
		o.logger.Debug("No log file path specified, error/warning counts come from the logger (failure path)")
	} else {
		o.logger.Debug("Parsing log file for error/warning counts after failure: %s", stats.LogFilePath)
	}
	o.refreshLogIssuesFromFile(stats, false)
	if stats.ErrorCount > 0 || stats.WarningCount > 0 {
		o.logger.Debug("Found %d errors and %d warnings in log file (failure path)", stats.ErrorCount, stats.WarningCount)
	}
}

func backupFailureExitCode(runErr error) int {
	if backupErr, ok := errors.AsType[*BackupError](runErr); ok {
		return backupErr.Code.Int()
	}
	return types.ExitBackupError.Int()
}

func (o *Orchestrator) buildBackupCollectorConfig() *backup.CollectorConfig {
	collectorConfig := backup.GetDefaultCollectorConfig()
	collectorConfig.ExcludePatterns = append([]string(nil), o.excludePatterns...)
	if o.cfg == nil {
		return collectorConfig
	}

	applyCollectorOverrides(collectorConfig, o.cfg)
	if len(o.cfg.BackupBlacklist) > 0 {
		collectorConfig.ExcludePatterns = append(collectorConfig.ExcludePatterns, o.cfg.BackupBlacklist...)
	}
	return collectorConfig
}

func (o *Orchestrator) runBackupCollector(run *backupRunContext, workspace *backupWorkspace, collectorConfig *backup.CollectorConfig) (*backup.Collector, error) {
	collector := backup.NewCollectorWithDeps(o.logger, collectorConfig, workspace.tempDir, run.proxmoxType, o.dryRun, o.collectorDeps())
	o.logger.Debug("Starting collector run (type=%s)", run.proxmoxType)
	if err := collector.CollectAll(run.ctx); err != nil {
		return nil, err
	}
	return collector, nil
}

func (o *Orchestrator) applyBackupCollectionStats(stats *BackupStats, collStats *backup.CollectionStats, collector *backup.Collector) {
	stats.FilesCollected = int(collStats.FilesProcessed)
	stats.FilesFailed = int(collStats.FilesFailed)
	stats.FilesNotFound = int(collStats.FilesNotFound)
	stats.DirsCreated = int(collStats.DirsCreated)
	stats.BytesCollected = collStats.BytesCollected
	stats.FilesIncluded = int(collStats.FilesProcessed)
	stats.FilesMissing = int(collStats.FilesNotFound)
	stats.UncompressedSize = collStats.BytesCollected
	stats.IncompleteTargets = collector.IncompleteTargets()
	if stats.ProxmoxType.SupportsPVE() {
		stats.ClusterMode = standaloneClusterMode(collector)
	}
}

func standaloneClusterMode(collector *backup.Collector) string {
	if collector.IsClusteredPVE() {
		return "cluster"
	}
	return "standalone"
}

func (o *Orchestrator) writeBackupCollectionMetadata(tempDir, hostname string, stats *BackupStats, collector *backup.Collector) {
	// Surface metadata/manifest write failures as warnings (not debug) so the log
	// parser counts them: this drives WarningCount, the exit code and the
	// notification/Prometheus status, instead of silently leaving the run "clean"
	// while the embedded diagnostic metadata is incomplete (PS-BH-003). The backup
	// data itself is unaffected, so a warning (not an error) is the right severity.
	if err := o.writeBackupMetadata(tempDir, stats); err != nil {
		collector.NoteStagingWriteError(err)
		o.logger.Warning("Failed to write backup metadata: %v", err)
	}
	if err := collector.WriteManifest(hostname); err != nil {
		o.logger.Warning("Failed to write backup manifest: %v", err)
	}
}

func (o *Orchestrator) logBackupCollectionSummary(collStats *backup.CollectionStats) {
	o.logger.Info("Collection completed: %d files (%s), %d failed, %d dirs created",
		collStats.FilesProcessed,
		backup.FormatBytes(collStats.BytesCollected),
		collStats.FilesFailed,
		collStats.DirsCreated)
}

func (o *Orchestrator) applyBackupOptimizations(ctx context.Context, tempDir string, excludePatterns []string) (backup.OptimizationResult, error) {
	if !o.optimizationCfg.Enabled() {
		o.logger.Debug("Skipping optimization step (all features disabled)")
		return backup.OptimizationResult{}, nil
	}

	fmt.Println()
	o.logger.Step("Backup optimizations on collected data")
	optCfg := o.optimizationCfg
	optCfg.ExcludePatterns = excludePatterns
	res, err := backup.ApplyOptimizations(ctx, o.logger, tempDir, optCfg)
	if err != nil {
		// ApplyOptimizations only returns an error for an unsafe deduplication state
		// (a tree that would lose fidelity on restore); abort rather than ship it.
		// Benign prefilter issues are logged internally and do not surface here.
		return backup.OptimizationResult{}, fmt.Errorf("backup optimizations: %w", err)
	}
	return res, nil
}

func estimatedBackupSizeGB(bytesCollected int64) float64 {
	estimatedSizeGB := float64(bytesCollected) / (1024.0 * 1024.0 * 1024.0)
	if estimatedSizeGB < 0.001 {
		return 0.001
	}
	return estimatedSizeGB
}

func backupDiskValidationError(message string, diskErr error) error {
	errMsg := message
	if errMsg == "" && diskErr != nil {
		errMsg = diskErr.Error()
	}
	errMsg = cmp.Or(errMsg, "insufficient disk space")
	if diskErr == nil {
		diskErr = errors.New(errMsg)
	}
	return &BackupError{
		Phase: "disk",
		Err:   fmt.Errorf("disk space validation failed: %w", diskErr),
		Code:  types.ExitDiskSpaceError,
	}
}

func (o *Orchestrator) buildBackupArchiverConfig(run *backupRunContext, ageRecipients []age.Recipient) *backup.ArchiverConfig {
	return BuildArchiverConfig(
		o.compressionType,
		run.normalizedLevel,
		o.compressionThreads,
		o.compressionMode,
		o.dryRun,
		o.cfg != nil && o.cfg.EncryptArchive,
		ageRecipients,
		run.collectorConfig.ExcludePatterns,
	)
}

func (o *Orchestrator) applyBackupArchiverStats(stats *BackupStats, archiver *backup.Archiver) {
	stats.Compression = archiver.ResolveCompression()
	stats.CompressionLevel = archiver.CompressionLevel()
	stats.CompressionMode = archiver.CompressionMode()
	stats.CompressionThreads = archiver.CompressionThreads()
}

func (o *Orchestrator) backupArchivePath(run *backupRunContext, archiver *backup.Archiver) string {
	archiveBasename := fmt.Sprintf("%s-backup-%s", run.hostname, run.timestamp)
	return filepath.Join(o.backupPath, archiveBasename+archiver.GetArchiveExtension())
}

func (o *Orchestrator) logResolvedBackupCompression(stats *BackupStats) {
	if stats.RequestedCompression != stats.Compression {
		o.logger.Info("Using %s compression (requested %s)", stats.Compression, stats.RequestedCompression)
	}
}

func createBackupArchiveFile(ctx context.Context, archiver *backup.Archiver, tempDir, archivePath string) error {
	if err := archiver.CreateArchive(ctx, tempDir, archivePath); err != nil {
		return backupArchiveCreationError(err)
	}
	return nil
}

// promoteBackupArchive atomically moves the fully verified partial archive onto
// its final path. Same-directory rename is atomic on a single filesystem, so a
// reader of the final path never sees a partially written archive.
func promoteBackupArchive(fs FS, partialPath, finalPath string) error {
	return fs.Rename(partialPath, finalPath)
}

// discardPartialArchive best-effort removes a partial archive left by a failed
// or cancelled backup so a truncated file never lingers on the backup path.
// Absent partial is a no-op.
func discardPartialArchive(fs FS, partialPath string) {
	_ = fs.RemoveAll(partialPath)
}

// clearDiscardedArchiveStats forgets what the stats recorded about a partial
// archive that was then discarded: its final name, its size and the figures
// derived from it, and its checksum. No file ever existed under that name, so the
// notifications, the dashboard and the metrics must report the run the way they
// report a run whose archive was never created (a compression failure).
func clearDiscardedArchiveStats(stats *BackupStats) {
	stats.ArchivePath = ""
	stats.ArchiveSize = 0
	stats.CompressedSize = 0
	stats.CompressionRatio = 0
	stats.CompressionRatioPercent = 0
	stats.CompressionSavingsPercent = 0
	stats.Checksum = ""
}

func backupArchiveCreationError(err error) error {
	phase := "archive"
	code := types.ExitArchiveError
	if _, ok := errors.AsType[*backup.CompressionError](err); ok {
		phase = "compression"
		code = types.ExitCompressionError
	}
	return &BackupError{Phase: phase, Err: err, Code: code}
}

func (o *Orchestrator) skipDryRunArtifactVerification(stats *BackupStats) error {
	fmt.Println()
	o.logStep(4, "Verification skipped (dry run mode)")
	stats.EndTime = o.now()
	return nil
}

func (o *Orchestrator) recordArchiveSize(stats *BackupStats, artifacts *backupArtifacts) {
	// The archive lives at the partial path until it is promoted after checksum,
	// so size the partial here. Sidecars still reference the final archivePath.
	size, err := artifacts.archiver.GetArchiveSize(artifacts.partialPath)
	if err != nil {
		o.logger.Warning("Failed to get archive size: %v", err)
		return
	}

	stats.ArchiveSize = size
	stats.CompressedSize = size
	stats.updateCompressionMetrics()
	o.logger.Debug("Archive created: %s (%s)", artifacts.archivePath, backup.FormatBytes(size))
}

func (o *Orchestrator) generateArchiveChecksum(ctx context.Context, archivePath string) (string, error) {
	// archivePath lives on BACKUP_PATH, which can be a dead/stale mount; bound the
	// hash with FS_IO_TIMEOUT so it cannot wedge in an uninterruptible read.
	checksum, err := backup.GenerateChecksumBounded(ctx, o.logger, archivePath, o.fsIoTimeout())
	if err != nil {
		return "", &BackupError{
			Phase: "verification",
			Err:   fmt.Errorf("checksum generation failed: %w", err),
			Code:  types.ExitVerificationError,
		}
	}
	return checksum, nil
}

func (o *Orchestrator) writeArchiveChecksum(workspace *backupWorkspace, artifacts *backupArtifacts, checksum string) error {
	checksumContent := fmt.Sprintf("%s  %s\n", checksum, filepath.Base(artifacts.archivePath))
	if err := safefs.WriteFileReplacing(workspace.fs, artifacts.checksumPath, []byte(checksumContent), backup.ArtifactFilePerm); err != nil {
		return fmt.Errorf("write checksum file %s: %w", artifacts.checksumPath, err)
	}
	o.logger.Debug("Checksum file written to %s", artifacts.checksumPath)
	return nil
}

func (o *Orchestrator) writeArchiveManifest(run *backupRunContext, artifacts *backupArtifacts, checksum string) error {
	manifestPath := artifacts.archivePath + ".manifest.json"
	// Backfill existing passphrase installs before the manifest salt is read, so
	// the read prefers the freshly co-located comment. Best-effort: it never
	// fails the backup (see backfillCoLocatedPassphraseSalt).
	o.backfillCoLocatedPassphraseSalt()
	manifest, err := o.newArchiveManifest(run.stats, artifacts.archivePath, checksum)
	if err != nil {
		// Fail closed: an unreadable or empty passphrase salt would drop the salt
		// from the manifest and leave a passphrase-derived archive permanently
		// undecryptable while the backup reports success.
		return &BackupError{
			Phase: "encryption",
			Err:   fmt.Errorf("resolve passphrase salt for manifest: %w", err),
			Code:  types.ExitEncryptionError,
		}
	}
	if err := backup.CreateManifest(run.ctx, o.logger, manifest, manifestPath); err != nil {
		return &BackupError{
			Phase: "verification",
			Err:   fmt.Errorf("manifest creation failed: %w", err),
			Code:  types.ExitVerificationError,
		}
	}
	run.stats.ManifestPath = manifestPath
	artifacts.manifestPath = manifestPath
	return nil
}

func (o *Orchestrator) newArchiveManifest(stats *BackupStats, archivePath, checksum string) (*backup.Manifest, error) {
	passphraseSalt, err := o.passphraseSaltForManifest()
	if err != nil {
		return nil, err
	}
	return &backup.Manifest{
		ArchivePath:       archivePath,
		ArchiveSize:       stats.ArchiveSize,
		SHA256:            checksum,
		CreatedAt:         stats.Timestamp,
		CompressionType:   string(stats.Compression),
		CompressionLevel:  stats.CompressionLevel,
		CompressionMode:   stats.CompressionMode,
		ProxmoxType:       string(stats.ProxmoxType),
		ProxmoxTargets:    append([]string(nil), stats.ProxmoxTargets...),
		IncompleteTargets: append([]string(nil), stats.IncompleteTargets...),
		ProxmoxVersion:    stats.ProxmoxVersion,
		PVEVersion:        stats.PVEVersion,
		PBSVersion:        stats.PBSVersion,
		Hostname:          stats.Hostname,
		// The one place the run's server identity reaches the archives. It is what
		// lets a later run recognise this archive as its own after the machine stops
		// resolving the name stamped beside it (discussion #292). Empty when this
		// host could not determine its identity, which is safe: retention then falls
		// back to the hostname rule alone, exactly as it behaved before the field
		// existed.
		ServerID:       strings.TrimSpace(stats.ServerID),
		ScriptVersion:  stats.ScriptVersion,
		EncryptionMode: o.archiveEncryptionMode(),
		ClusterMode:    stats.ClusterMode,
		PassphraseSalt: passphraseSalt,
	}, nil
}

func (o *Orchestrator) archiveEncryptionMode() string {
	if o.cfg != nil && o.cfg.EncryptArchive {
		return "age"
	}
	return "none"
}

func (o *Orchestrator) writeLegacyMetadataAlias(workspace *backupWorkspace, artifacts *backupArtifacts) {
	metadataAlias := artifacts.archivePath + ".metadata"
	// Byte-identical to the manifest, so it gets the manifest's mode, not copyFile's.
	if err := copyFileReplacing(workspace.fs, artifacts.manifestPath, metadataAlias, backup.ArtifactFilePerm); err != nil {
		o.logger.Warning("Failed to write legacy metadata file %s: %v", metadataAlias, err)
	} else {
		o.logger.Debug("Legacy metadata file written to %s", metadataAlias)
	}
}
