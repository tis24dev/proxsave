package orchestrator

import (
	"archive/tar"
	"bytes"
	"context"
	"testing"
)

func runProcessEntries(t *testing.T, destRoot string, entries []rpEntry) (restoreExtractionStats, map[string]bool) {
	t.Helper()
	logger, _ := rpLogger()
	opts := restoreArchiveOptions{destRoot: destRoot, logger: logger, mode: RestoreModeFull}
	stats, set, err := processRestoreArchiveEntries(context.Background(), tar.NewReader(bytes.NewReader(rpTarBytes(t, entries))), opts, newRestoreExtractionLog(opts))
	if err != nil {
		t.Fatal(err)
	}
	return stats, set
}

// Review finding 4: an entry the /etc/pve or PBS guard skipped was never written, so
// dedup materialization must not treat it as extracted. Counts stay as before.
func TestProcessEntries_GuardSkippedEntryIsNotInTheExtractedSet(t *testing.T) {
	fs := rpUseChrootFS(t)
	for _, d := range []string{"/etc/pve", "/etc/proxmox-backup", "/etc/ssh"} {
		if err := fs.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stats, set := runProcessEntries(t, "/", []rpEntry{
		rpFile("./etc/pve/storage.cfg", "x"),
		rpFile("./etc/proxmox-backup/user.cfg", "x"),
		rpFile("./etc/ssh/ok", "ok"),
	})
	for _, name := range []string{"etc/pve/storage.cfg", "etc/proxmox-backup/user.cfg"} {
		if set[name] {
			t.Fatalf("%s entered extractedSet although the guard skipped it", name)
		}
	}
	if !set["etc/ssh/ok"] {
		t.Fatal("a written entry is missing from extractedSet")
	}
	if stats.filesExtracted != 3 || stats.filesFailed != 0 {
		t.Fatalf("counts changed: %+v", stats)
	}
}
