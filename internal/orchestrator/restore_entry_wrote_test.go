package orchestrator

import (
	"archive/tar"
	"testing"
)

func TestExtractTarEntryFrom_ReportsWhetherItWrote(t *testing.T) {
	rpUseRealFS(t)
	logger, _ := rpLogger()
	root := rpRoot(t)
	wrote, err := extractTarEntryFrom(nil, &tar.Header{Name: "./fifo", Typeflag: tar.TypeFifo}, root, logger, "", nil)
	if err != nil || wrote {
		t.Fatalf("FIFO: wrote=%v err=%v; want no write", wrote, err)
	}
	wrote, err = extractTarEntryFrom(nil, &tar.Header{Name: "./d", Typeflag: tar.TypeDir, Mode: 0o755}, root, logger, "", nil)
	if err != nil || !wrote {
		t.Fatalf("dir: wrote=%v err=%v; want a write", wrote, err)
	}
}

func TestExtractTarEntryFrom_GuardSkipWritesNothing(t *testing.T) {
	fs := rpUseChrootFS(t)
	if err := fs.MkdirAll("/etc/pve", 0o755); err != nil {
		t.Fatal(err)
	}
	logger, _ := rpLogger()
	wrote, err := extractTarEntryFrom(nil, &tar.Header{Name: "./etc/pve/x", Typeflag: tar.TypeDir, Mode: 0o755}, "/", logger, "", nil)
	if err != nil || wrote {
		t.Fatalf("wrote=%v err=%v; a guarded entry writes nothing", wrote, err)
	}
}
