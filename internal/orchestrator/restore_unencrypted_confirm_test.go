package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

type confirmCall struct {
	title, message, yes, no string
	timeout                 time.Duration
	defaultYes              bool
}

// pickUI chooses the candidate whose DisplayBase matches pick and records every
// confirmation and secret prompt.
type pickUI struct {
	*fakeRestoreWorkflowUI
	dir        string
	pick       string
	answer     bool
	confirms   []confirmCall
	secretAsks int
	listed     int
}

func (u *pickUI) SelectBackupSource(ctx context.Context, options []decryptPathOption) (decryptPathOption, error) {
	return options[0], nil
}

func (u *pickUI) SelectBackupCandidate(ctx context.Context, candidates []*backupCandidate) (*backupCandidate, error) {
	u.listed++
	for _, c := range candidates {
		if c.DisplayBase == u.pick {
			return c, nil
		}
	}
	return nil, errors.New("pick not in the list")
}

func (u *pickUI) PromptDecryptSecret(ctx context.Context, displayName, previousError string) (string, error) {
	u.secretAsks++
	return "secret", nil
}

func (u *pickUI) ConfirmAction(ctx context.Context, title, message, yesLabel, noLabel string, timeout time.Duration, defaultYes bool) (bool, error) {
	u.confirms = append(u.confirms, confirmCall{title, message, yesLabel, noLabel, timeout, defaultYes})
	return u.answer, nil
}

func writeHostBackup(t *testing.T, dir, name, host, mode string, content []byte, created time.Time) {
	t.Helper()
	archive := filepath.Join(dir, name)
	if err := os.WriteFile(archive, content, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := checksumHexForBytes(content)
	raw, err := json.Marshal(&backup.Manifest{
		ArchivePath:    "/var/backups/" + name,
		ProxmoxType:    "pve",
		Hostname:       host,
		CreatedAt:      created,
		EncryptionMode: mode,
		SHA256:         sum,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive+".metadata", raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive+".sha256", []byte(sum+"  "+name+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

type backupSpec struct {
	name, host, mode string
}

func runPrepare(t *testing.T, encryptArchive bool, pick string, answer bool, specs ...backupSpec) (*pickUI, string, error) {
	t.Helper()
	orig := restoreFS
	restoreFS = osFS{}
	t.Cleanup(func() { restoreFS = orig })
	dir := t.TempDir()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, s := range specs {
		writeHostBackup(t, dir, s.name, s.host, s.mode, []byte("not an age file "+s.name), base.Add(time.Duration(i)*time.Hour))
	}
	var buf bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&buf)
	ui := &pickUI{fakeRestoreWorkflowUI: &fakeRestoreWorkflowUI{}, dir: dir, pick: pick, answer: answer}
	cfg := &config.Config{BackupPath: dir, EncryptArchive: encryptArchive}
	_, _, err := prepareRestoreBundleWithUI(context.Background(), cfg, logger, "vtest", ui)
	return ui, buf.String(), err
}

const (
	hostLine1 = "This host encrypts its backups. The selected one is not encrypted."
	hostLine2 = "It may predate encryption, or it may not come from this host."
)

func TestRestoreAsksBeforeStagingAnUnencryptedBackupOnAnEncryptingHost(t *testing.T) {
	ui, log, err := runPrepare(t, true, "plain.tar.xz", false, backupSpec{"plain.tar.xz", "pve1", "none"})
	if !errors.Is(err, ErrRestoreAborted) {
		t.Fatalf("err = %v, want ErrRestoreAborted", err)
	}
	if len(ui.confirms) != 1 {
		t.Fatalf("confirmations = %d, want 1", len(ui.confirms))
	}
	c := ui.confirms[0]
	if c.title != "Unencrypted backup" || c.yes != "Restore anyway" || c.no != "Cancel" || c.timeout != 0 || c.defaultYes {
		t.Fatalf("confirmation = %+v", c)
	}
	if c.message != hostLine1+"\n"+hostLine2 {
		t.Fatalf("message = %q", c.message)
	}
	if ui.secretAsks != 0 {
		t.Fatalf("secret prompts = %d, want 0", ui.secretAsks)
	}
	if !strings.Contains(log, "DEBUG") || !strings.Contains(log, "ENCRYPT_ARCHIVE") {
		t.Fatalf("no DEBUG evidence before the question:\n%s", log)
	}
}

func TestRestoreAnswerYesContinuesToStaging(t *testing.T) {
	ui, _, err := runPrepare(t, true, "plain.tar.xz", true, backupSpec{"plain.tar.xz", "pve1", "none"})
	if errors.Is(err, ErrRestoreAborted) {
		t.Fatalf("answer yes must not abort: %v", err)
	}
	if len(ui.confirms) != 1 {
		t.Fatalf("confirmations = %d, want 1", len(ui.confirms))
	}
}

func TestRestoreReinstalledHostAsksWhenSameHostHasEncryptedBackups(t *testing.T) {
	ui, _, err := runPrepare(t, false, "plain.tar.xz", false,
		backupSpec{"enc.tar.xz.age", "PVE1.", "age"},
		backupSpec{"plain.tar.xz", "pve1", "none"})
	if !errors.Is(err, ErrRestoreAborted) {
		t.Fatalf("err = %v, want ErrRestoreAborted", err)
	}
	if len(ui.confirms) != 1 {
		t.Fatalf("confirmations = %d, want 1", len(ui.confirms))
	}
	want := "Other backups of pve1 are encrypted. The selected one is not.\n" + hostLine2
	if ui.confirms[0].message != want {
		t.Fatalf("message = %q, want %q", ui.confirms[0].message, want)
	}
	if ui.listed != 1 {
		t.Fatalf("the list was scanned %d times, want 1", ui.listed)
	}
}

func TestRestoreReinstalledHostIgnoresEncryptedBackupsOfOtherHosts(t *testing.T) {
	ui, _, _ := runPrepare(t, false, "plain.tar.xz", false,
		backupSpec{"enc.tar.xz.age", "other", "age"},
		backupSpec{"plain.tar.xz", "pve1", "none"})
	if len(ui.confirms) != 0 {
		t.Fatalf("confirmations = %d, want 0", len(ui.confirms))
	}
}

func TestRestoreDoesNotMatchHostsWithoutAName(t *testing.T) {
	ui, _, _ := runPrepare(t, false, "plain.tar.xz", false,
		backupSpec{"enc.tar.xz.age", "", "age"},
		backupSpec{"plain.tar.xz", "", "none"})
	if len(ui.confirms) != 0 {
		t.Fatalf("confirmations = %d, want 0", len(ui.confirms))
	}
}

func TestRestoreHostNameIsScrubbedInTheQuestion(t *testing.T) {
	host := "pve\x1b[2Jx\x07"
	ui, _, _ := runPrepare(t, false, "plain.tar.xz", false,
		backupSpec{"enc.tar.xz.age", host, "age"},
		backupSpec{"plain.tar.xz", host, "none"})
	if len(ui.confirms) != 1 {
		t.Fatalf("confirmations = %d, want 1", len(ui.confirms))
	}
	for _, r := range ui.confirms[0].message {
		if r < 0x20 && r != '\n' || r == 0x7f {
			t.Fatalf("raw control character %q in %q", r, ui.confirms[0].message)
		}
	}
}

// Parity with the previous behaviour: no question, no change.
func TestRestoreEncryptedBackupAsksNothing(t *testing.T) {
	ui, _, _ := runPrepare(t, true, "enc.tar.xz.age", false, backupSpec{"enc.tar.xz.age", "pve1", "age"})
	if len(ui.confirms) != 0 {
		t.Fatalf("confirmations = %d, want 0", len(ui.confirms))
	}
	if ui.secretAsks == 0 {
		t.Fatalf("an encrypted backup must still reach the secret prompt")
	}
}

func TestRestorePlainHostWithoutEncryptedBackupsAsksNothing(t *testing.T) {
	ui, _, _ := runPrepare(t, false, "plain.tar.xz", false,
		backupSpec{"plain.tar.xz", "pve1", "none"},
		backupSpec{"plain2.tar.xz", "pve1", "none"})
	if len(ui.confirms) != 0 {
		t.Fatalf("confirmations = %d, want 0", len(ui.confirms))
	}
}

func TestRestoreConfirmErrorAndCancelAreNotMixedUp(t *testing.T) {
	// One question at most, even on an encrypting host that also lists encrypted peers.
	ui, _, _ := runPrepare(t, true, "plain.tar.xz", false,
		backupSpec{"enc.tar.xz.age", "pve1", "age"},
		backupSpec{"plain.tar.xz", "pve1", "none"})
	if len(ui.confirms) != 1 {
		t.Fatalf("confirmations = %d, want 1", len(ui.confirms))
	}
	if !strings.HasPrefix(ui.confirms[0].message, hostLine1) {
		t.Fatalf("an encrypting host must use the first text: %q", ui.confirms[0].message)
	}
}

// A manifest that claims age for a plaintext archive still fails at decryption.
func TestRestoreManifestClaimingAgeForPlaintextFailsAtDecryption(t *testing.T) {
	ui, _, err := runPrepare(t, true, "fake.tar.xz.age", true, backupSpec{"fake.tar.xz.age", "pve1", "age"})
	if err == nil {
		t.Fatal("a plaintext archive claiming age must fail")
	}
	if errors.Is(err, ErrRestoreAborted) {
		t.Fatalf("must fail at decryption, got %v", err)
	}
	if len(ui.confirms) != 0 {
		t.Fatalf("confirmations = %d, want 0", len(ui.confirms))
	}
}

func TestRestoreUnresolvedHostNameNeverMatches(t *testing.T) {
	ui, _, _ := runPrepare(t, false, "plain.tar.xz", false,
		backupSpec{"enc.tar.xz.age", "unknown", "age"},
		backupSpec{"plain.tar.xz", "unknown", "none"})
	if len(ui.confirms) != 0 {
		t.Fatalf("confirmations = %d, want 0", len(ui.confirms))
	}
}

// The name is compared as the list shows it, and a short name matches its long one: both
// are names one machine answers to, and the name comes from the storage.
func TestRestoreSameHostUnderAnotherSpellingAsks(t *testing.T) {
	for _, tc := range []struct {
		enc, plain string
		want       int
	}{
		{"pve1", "pve1\a", 1}, {"pve1", "pve1\u200b", 1}, {"pve1", "\x1b[0mpve1", 1},
		{"pve1", "pve1.home.arpa", 1}, {"pve1.home.arpa", "pve1", 1},
		{"pve1.a.lan", "pve1.b.lan", 0}, {"pve1", "pve10", 0}, {"unknown", "unknown.lan", 0},
	} {
		ui, _, _ := runPrepare(t, false, "plain.tar.xz", false,
			backupSpec{"enc.tar.xz.age", tc.enc, "age"},
			backupSpec{"plain.tar.xz", tc.plain, "none"})
		if len(ui.confirms) != tc.want {
			t.Errorf("encrypted %q, plain %q: %d questions, want %d", tc.enc, tc.plain, len(ui.confirms), tc.want)
		}
	}
}

// failingConfirmUI stands for a question that could not be asked.
type failingConfirmUI struct{ *fakeRestoreWorkflowUI }

func (failingConfirmUI) ConfirmAction(context.Context, string, string, string, string, time.Duration, bool) (bool, error) {
	return false, errAskFailed
}

var errAskFailed = errors.New("no terminal")

func TestRestoreQuestionThatFailsKeepsItsError(t *testing.T) {
	cand := &backupCandidate{Manifest: &backup.Manifest{Hostname: "pve1", EncryptionMode: "none"}}
	err := confirmUnencryptedRestore(context.Background(), &config.Config{EncryptArchive: true}, logging.New(types.LogLevelError, false), failingConfirmUI{&fakeRestoreWorkflowUI{}}, cand, nil)
	if !errors.Is(err, errAskFailed) {
		t.Fatalf("err = %v, want the error of the question", err)
	}
}
