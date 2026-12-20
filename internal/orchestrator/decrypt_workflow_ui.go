package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/input"
	"github.com/tis24dev/proxsave/internal/logging"
)

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func selectBackupCandidateWithUI(ctx context.Context, ui BackupSelectionUI, cfg *config.Config, logger *logging.Logger, screenTitle string, requireEncrypted bool) (*backupCandidate, error) {
	candidate, _, err := selectBackupCandidateScanned(ctx, ui, cfg, logger, screenTitle, requireEncrypted)
	return candidate, err
}

// selectBackupCandidateScanned is selectBackupCandidateWithUI that also returns the
// list the operator chose from, so the caller needs no second scan.
func selectBackupCandidateScanned(ctx context.Context, ui BackupSelectionUI, cfg *config.Config, logger *logging.Logger, screenTitle string, requireEncrypted bool) (candidate *backupCandidate, scanned []*backupCandidate, err error) {
	done := logging.DebugStart(logger, "select backup candidate (ui)", "requireEncrypted=%v", requireEncrypted)
	defer func() { done(err) }()

	if isNilInterface(ui) {
		return nil, nil, fmt.Errorf("backup selection UI not available")
	}

	pathOptions := buildDecryptPathOptions(cfg, logger)
	if len(pathOptions) == 0 {
		return nil, nil, fmt.Errorf("no backup paths configured in backup.env")
	}

	for {
		option, err := ui.SelectBackupSource(ctx, pathOptions)
		if err != nil {
			return nil, nil, err
		}

		logger.Info("Scanning %s for backups...", option.Path)

		var candidates []*backupCandidate
		scanErr := ui.RunTask(ctx, "Scanning backups", "Scanning backup source...", func(scanCtx context.Context, report ProgressReporter) error {
			if option.IsRclone {
				found, err := discoverRcloneBackups(scanCtx, cfg, option.Path, logger, report)
				if err != nil {
					return err
				}
				candidates = found
				return nil
			}

			if report != nil {
				report(fmt.Sprintf("Listing local path: %s", option.Path))
			}
			found, err := discoverBackupCandidatesWithin(logger, option.Path, fsIoTimeoutFromConfig(cfg))
			if err != nil {
				return err
			}
			candidates = found
			return nil
		})

		if scanErr != nil {
			logger.Warning("Failed to inspect %s: %v", option.Path, scanErr)
			if statusErr := ui.ShowStatusResult(ctx, screenTitle, HealthcheckSetupLevelWarn, "SCAN FAILED", fmt.Sprintf("Failed to inspect %s: %v", option.Path, scanErr)); statusErr != nil {
				return nil, nil, statusErr
			}
			if option.IsRclone {
				// For rclone remotes, persistent failures are unlikely to self-heal,
				// so remove the option to avoid a broken loop.
				pathOptions = removeDecryptPathOption(pathOptions, option)
				if len(pathOptions) == 0 {
					return nil, nil, ErrDecryptNoBackups
				}
			}
			continue
		}

		if len(candidates) == 0 {
			logger.Warning("No backups found in %s", option.Path)
			if statusErr := ui.ShowStatusResult(ctx, screenTitle, HealthcheckSetupLevelWarn, "NO BACKUPS FOUND", fmt.Sprintf("No backups found in %s.", option.Path)); statusErr != nil {
				return nil, nil, statusErr
			}
			pathOptions = removeDecryptPathOption(pathOptions, option)
			if len(pathOptions) == 0 {
				return nil, nil, ErrDecryptNoBackups
			}
			continue
		}

		if requireEncrypted {
			encrypted := filterEncryptedCandidates(candidates)
			if len(encrypted) == 0 {
				logger.Warning("No encrypted backups found in %s", option.Path)
				if statusErr := ui.ShowStatusResult(ctx, screenTitle, HealthcheckSetupLevelWarn, "NO ENCRYPTED BACKUPS", fmt.Sprintf("No encrypted backups found in %s.", option.Path)); statusErr != nil {
					return nil, nil, statusErr
				}
				pathOptions = removeDecryptPathOption(pathOptions, option)
				if len(pathOptions) == 0 {
					return nil, nil, ErrDecryptNoBackups
				}
				continue
			}
			candidates = encrypted
		}

		candidate, err = ui.SelectBackupCandidate(ctx, candidates)
		if err != nil {
			return nil, nil, err
		}
		return candidate, candidates, nil
	}
}

func ensureWritablePathWithUI(ctx context.Context, ui DecryptWorkflowUI, targetPath, description string) (string, error) {
	if isNilInterface(ui) {
		return "", fmt.Errorf("decrypt workflow UI not available")
	}

	current := filepath.Clean(targetPath)
	failure := ""

	for {
		if _, err := restoreFS.Stat(current); errors.Is(err, os.ErrNotExist) {
			return current, nil
		} else if err != nil && !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("stat %s: %w", current, err)
		}

		decision, newPath, err := ui.ResolveExistingPath(ctx, current, description, failure)
		if err != nil {
			return "", err
		}

		switch decision {
		case PathDecisionOverwrite:
			if err := restoreFS.Remove(current); err != nil {
				failure = fmt.Sprintf("Failed to remove existing %s: %v", description, err)
				continue
			}
			return current, nil
		case PathDecisionNewPath:
			trimmed := strings.TrimSpace(newPath)
			if trimmed == "" {
				failure = fmt.Sprintf("New %s path cannot be empty", description)
				continue
			}
			current = filepath.Clean(trimmed)
			failure = ""
		default:
			return "", ErrDecryptAborted
		}
	}
}

func decryptArchiveWithSecretPrompt(ctx context.Context, encryptedPath, outputPath, displayName string, prompt func(ctx context.Context, displayName, previousError string) (string, error), extraSalts []string) error {
	promptError := ""
	for {
		secret, err := prompt(ctx, displayName, promptError)
		if err != nil {
			if errors.Is(err, ErrDecryptAborted) || errors.Is(err, input.ErrInputAborted) {
				return ErrDecryptAborted
			}
			return err
		}

		secret = strings.TrimSpace(secret)
		if secret == "" {
			resetString(&secret)
			promptError = "Input cannot be empty."
			continue
		}

		identities, err := parseIdentityInputWithSalts(secret, extraSalts)
		resetString(&secret)
		if err != nil {
			promptError = "Invalid key or passphrase."
			continue
		}

		if err := decryptWithIdentity(encryptedPath, outputPath, identities...); err != nil {
			var noMatch *age.NoIdentityMatchError
			if errors.Is(err, age.ErrIncorrectIdentity) || errors.As(err, &noMatch) {
				promptError = "Provided key or passphrase does not match this archive."
				continue
			}
			return err
		}
		return nil
	}
}

func preparePlainBundleWithUI(ctx context.Context, cand *backupCandidate, version string, logger *logging.Logger, ui interface {
	PromptDecryptSecret(ctx context.Context, displayName, previousError string) (string, error)
}, timeout time.Duration) (bundle *preparedBundle, err error) {
	if cand == nil || cand.Manifest == nil {
		return nil, fmt.Errorf("invalid backup candidate")
	}
	if isNilInterface(ui) {
		return nil, fmt.Errorf("decrypt workflow UI not available")
	}

	done := logging.DebugStart(logger, "prepare plain bundle (ui)", "source=%v rclone=%v", cand.Source, cand.IsRclone)
	defer func() { done(err) }()
	extraSalts := manifestPassphraseSalts(cand.Manifest)
	return preparePlainBundleCommon(ctx, cand, version, logger, func(ctx context.Context, encryptedPath, outputPath, displayName string) error {
		return decryptArchiveWithSecretPrompt(ctx, encryptedPath, outputPath, displayName, ui.PromptDecryptSecret, extraSalts)
	}, timeout)
}

// runDecryptWorkflowWithUI drives the decrypt workflow through the given UI
// and returns the path of the produced bundle so callers can surface it
// after their UI releases the terminal.
func runDecryptWorkflowWithUI(ctx context.Context, cfg *config.Config, logger *logging.Logger, version string, ui DecryptWorkflowUI) (bundlePath string, err error) {
	if cfg == nil {
		return "", fmt.Errorf("configuration not available")
	}
	if logger == nil {
		logger = logging.GetDefaultLogger()
	}
	if isNilInterface(ui) {
		return "", fmt.Errorf("decrypt workflow UI not available")
	}
	done := logging.DebugStart(logger, "decrypt workflow (ui)", "version=%s", version)
	defer func() { done(err) }()
	defer func() {
		if err == nil {
			return
		}
		if errors.Is(err, input.ErrInputAborted) || errors.Is(err, context.Canceled) {
			err = ErrDecryptAborted
		}
	}()

	candidate, err := selectBackupCandidateWithUI(ctx, ui, cfg, logger, "Decrypt", true)
	if err != nil {
		return "", err
	}

	prepared, err := preparePlainBundleWithUI(ctx, candidate, version, logger, ui, fsIoTimeoutFromConfig(cfg))
	if err != nil {
		return "", err
	}
	defer prepared.Cleanup()

	defaultDir := "./decrypt"
	if strings.TrimSpace(cfg.BaseDir) != "" {
		defaultDir = filepath.Join(strings.TrimSpace(cfg.BaseDir), "decrypt")
	}
	destDir, err := ui.PromptDestinationDir(ctx, defaultDir)
	if err != nil {
		return "", err
	}

	return writeDecryptedBundle(ctx, ui, logger, prepared, destDir)
}

// writeDecryptedBundle writes the decrypted bundle into destDir: the archive, its
// .metadata and .sha256 are bundled in the temp work directory, and only the bundle is
// moved out. The bundle is the only file written in destDir, so it is the only one
// whose existing copy is asked about; asked about the archive too, Overwrite deleted a
// file the workflow never writes. A different path is created when missing.
func writeDecryptedBundle(ctx context.Context, ui DecryptWorkflowUI, logger *logging.Logger, prepared *preparedBundle, destDir string) (string, error) {
	if err := restoreFS.MkdirAll(destDir, 0o755); err != nil {
		return "", fmt.Errorf("create destination directory: %w", err)
	}
	destDir, _ = filepath.Abs(destDir)
	logger.Info("Destination directory: %s", destDir)

	destArchivePath := filepath.Join(destDir, filepath.Base(prepared.ArchivePath))
	tempArchivePath := prepared.ArchivePath

	manifestCopy := prepared.Manifest
	manifestCopy.ArchivePath = destArchivePath

	metadataPath := tempArchivePath + ".metadata"
	if err := backup.CreateManifest(ctx, logger, &manifestCopy, metadataPath); err != nil {
		return "", fmt.Errorf("write metadata: %w", err)
	}

	checksumPath := tempArchivePath + ".sha256"
	if err := restoreFS.WriteFile(checksumPath, fmt.Appendf(nil, "%s  %s\n", prepared.Checksum, filepath.Base(tempArchivePath)), 0o640); err != nil {
		return "", fmt.Errorf("write checksum file: %w", err)
	}

	logger.Info("Creating decrypted bundle...")
	o := &Orchestrator{logger: logger, fs: osFS{}}
	tempBundlePath, err := o.createBundle(ctx, tempArchivePath)
	if err != nil {
		return "", err
	}

	logicalBundlePath := destArchivePath + ".bundle.tar"
	targetBundlePath := strings.TrimSuffix(logicalBundlePath, ".bundle.tar") + ".decrypted.bundle.tar"
	targetBundlePath, err = ensureWritablePathWithUI(ctx, ui, targetBundlePath, "decrypted bundle")
	if err != nil {
		return "", err
	}

	if err := restoreFS.Remove(targetBundlePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Warning("Failed to remove existing bundle target: %v", err)
	}
	bundleDir := filepath.Dir(targetBundlePath)
	logger.Debug("Decrypt: bundle directory %s (created when missing)", bundleDir)
	if err := restoreFS.MkdirAll(bundleDir, 0o755); err != nil {
		return "", fmt.Errorf("create bundle directory: %w", err)
	}
	if err := moveFileSafe(tempBundlePath, targetBundlePath); err != nil {
		return "", fmt.Errorf("move decrypted bundle: %w", err)
	}

	logger.Info("Decrypted bundle created: %s", targetBundlePath)
	return targetBundlePath, nil
}
