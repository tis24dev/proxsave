// Package orchestrator coordinates backup, restore, decrypt, and related workflows.
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/input"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
	"github.com/tis24dev/proxsave/internal/ui/components"
)

var prepareRestoreBundleFunc = prepareRestoreBundleWithUI
var analyzeRestoreArchiveFunc = AnalyzeRestoreArchive

func fallbackRestoreDecisionInfoFromManifest(manifest *backup.Manifest) *RestoreDecisionInfo {
	info := &RestoreDecisionInfo{Source: RestoreDecisionSourceUnknown}
	if manifest == nil {
		return info
	}

	info.BackupType = DetectBackupType(manifest)
	info.ClusterPayload = strings.EqualFold(strings.TrimSpace(manifest.ClusterMode), "cluster")
	info.BackupHostname = strings.TrimSpace(manifest.Hostname)
	return info
}

func prepareRestoreBundleWithUI(ctx context.Context, cfg *config.Config, logger *logging.Logger, version string, ui RestoreWorkflowUI) (*backupCandidate, *preparedBundle, error) {
	candidate, scanned, err := selectBackupCandidateScanned(ctx, ui, cfg, logger, "Restore", false)
	if err != nil {
		return nil, nil, err
	}
	if err := confirmUnencryptedRestore(ctx, cfg, logger, ui, candidate, scanned); err != nil {
		return nil, nil, err
	}

	prepared, err := preparePlainBundleWithUI(ctx, candidate, version, logger, ui, fsIoTimeoutFromConfig(cfg))
	if err != nil {
		return nil, nil, err
	}
	return candidate, prepared, nil
}

// confirmUnencryptedRestore asks before anything of an unencrypted backup is staged,
// on a host that encrypts its backups or whose other backups of the same host are
// encrypted. The manifest, its checksums and the archive come from the same storage,
// so anyone who can write there can place a plain bundle of their own; the question
// is the only place the operator is told. One question at most.
func confirmUnencryptedRestore(ctx context.Context, cfg *config.Config, logger *logging.Logger, ui RestoreWorkflowUI, candidate *backupCandidate, scanned []*backupCandidate) error {
	manifest := candidateManifest(candidate)
	if manifest == nil || statusFromManifest(manifest) == "encrypted" {
		return nil
	}
	hostEncrypts := cfg != nil && cfg.EncryptArchive
	host := components.SanitizeLine(formatBackupCandidateHostname(candidate))
	peers := encryptedBackupsOfSameHost(candidate, scanned)
	logging.DebugStep(logger, "restore", "Selected backup is not encrypted: ENCRYPT_ARCHIVE=%v, encrypted backups of host %q in the scanned list=%d", hostEncrypts, host, peers)

	var firstLine string
	switch {
	case hostEncrypts:
		firstLine = "This host encrypts its backups. The selected one is not encrypted."
	case peers > 0:
		firstLine = fmt.Sprintf("Other backups of %s are encrypted. The selected one is not.", host)
	default:
		return nil
	}
	message := firstLine + "\nIt may predate encryption, or it may not come from this host."
	proceed, err := ui.ConfirmAction(ctx, "Unencrypted backup", message, "Restore anyway", "Cancel", 0, false)
	if err != nil {
		return err
	}
	if !proceed {
		logging.DebugStep(logger, "restore", "Unencrypted backup refused by the operator")
		return ErrRestoreAborted
	}
	logging.DebugStep(logger, "restore", "Unencrypted backup accepted by the operator")
	return nil
}

// encryptedBackupsOfSameHost counts the encrypted backups in the list whose host is
// the candidate's, by the repository's hostname rule: equal once spelling is
// normalised, no fold of a long name to its first label, and a missing name or the
// unresolved sentinel never names a host.
func encryptedBackupsOfSameHost(candidate *backupCandidate, scanned []*backupCandidate) int {
	want := sameHostKey(candidateManifest(candidate))
	if want == "" {
		return 0
	}
	n := 0
	for _, c := range scanned {
		m := candidateManifest(c)
		if m != nil && statusFromManifest(m) == "encrypted" && sameHostName(sameHostKey(m), want) {
			n++
		}
	}
	return n
}

// sameHostName reports whether two names can be one machine's: equal, or one of them
// the short form of the other. A needless question costs less than a missing one.
func sameHostName(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return a == b || strings.HasPrefix(a, b+".") && !strings.Contains(b, ".") || strings.HasPrefix(b, a+".") && !strings.Contains(a, ".")
}

// sameHostKey is the manifest's host name as the list shows it, normalized; the name
// comes from the storage, so invisible characters do not count.
func sameHostKey(m *backup.Manifest) string {
	if m == nil {
		return ""
	}
	key := types.NormalizeHostname(components.SanitizeLine(m.Hostname))
	if key == unresolvedRunHostname {
		return ""
	}
	return key
}

func runRestoreWorkflowWithUI(ctx context.Context, cfg *config.Config, logger *logging.Logger, version string, ui RestoreWorkflowUI, runHostname string) (err error) {
	ClearRestoreAbortInfo()
	if cfg == nil {
		return fmt.Errorf("configuration not available")
	}
	// Before the first prompt: the CLI entry reaches this line without having asked
	// anything, and every step below either asks or writes.
	if cfg.DryRun {
		return ErrRestoreDryRun
	}
	if ui == nil {
		return fmt.Errorf("restore UI not available")
	}
	if logger == nil {
		logger = logging.GetDefaultLogger()
	}

	done := logging.DebugStart(logger, "restore workflow (ui)", "version=%s", version)
	defer func() { done(err) }()
	defer func() { err = normalizeRestoreWorkflowUIError(ctx, logger, err) }()

	workflow := newRestoreUIWorkflowRun(ctx, cfg, logger, version, ui, runHostname)
	return workflow.run()
}

func normalizeRestoreWorkflowUIError(ctx context.Context, logger *logging.Logger, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, io.EOF) {
		logger.Warning("Restore input closed unexpectedly (EOF). This usually means the interactive UI lost access to stdin/TTY (e.g., SSH disconnect or non-interactive execution). Re-run with --restore --cli from an interactive shell.")
		return ErrRestoreAborted
	}
	if restoreWorkflowInputAborted(ctx, err) {
		return ErrRestoreAborted
	}
	return err
}

func restoreWorkflowInputAborted(ctx context.Context, err error) bool {
	return errors.Is(err, input.ErrInputAborted) ||
		errors.Is(err, ErrDecryptAborted) ||
		errors.Is(err, ErrAgeRecipientSetupAborted) ||
		errors.Is(err, context.Canceled) ||
		(ctx != nil && ctx.Err() != nil)
}
