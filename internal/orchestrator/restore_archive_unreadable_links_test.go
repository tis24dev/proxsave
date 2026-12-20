package orchestrator

import (
	"archive/tar"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A directory of the stage the extraction cannot list holds a link that leaves the
// stage: it cannot be judged, so a strict extraction must fail closed.
func TestExtractStrict_UnreadableDirectoryWithEscapingLinkFailsClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	rpUseRealFS(t)
	stage := filepath.Join(rpRoot(t), "stage")
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(stage, "etc/locked"), 0o700) })
	archive := rpWriteTar(t, []rpEntry{
		rpDir("./etc/"),
		rpDir("./etc/open/"),
		rpSym("./etc/open/ok", "../hosts"),
		rpSym("./etc/open/esc", "b2/../../../secret"),
		rpSym("./etc/open/b2", "."),
		{name: "./etc/locked/", typ: tar.TypeDir, mode: 0o300},
		rpSym("./etc/locked/l", "b/../../../secret"),
		rpSym("./etc/locked/b", "."),
	})
	logger, buf := rpLogger()
	err := extractArchiveNative(context.Background(), restoreArchiveOptions{
		archivePath:             archive,
		destRoot:                stage,
		logger:                  logger,
		mode:                    RestoreModeFull,
		failOnPartialExtraction: true,
	})
	if err == nil {
		t.Fatalf("strict extraction succeeded with a directory it could not judge\n%s", buf.String())
	}
	if strings.Contains(buf.String(), "before creation") {
		t.Fatalf("the fixture link was refused at creation, so the revalidation was not what failed:\n%s", buf.String())
	}
	if !strings.Contains(err.Error(), "2 entr(ies) failed") {
		t.Fatalf("err=%v; want the unjudged directory and the escaping link counted as failed", err)
	}
	want := "WARNING  Failed to judge the links below " + filepath.Join(stage, "etc/locked") + ": permission denied\n"
	if !strings.Contains(buf.String(), want) {
		t.Fatalf("missing the exact line %q in:\n%s", want, buf.String())
	}
	if _, lerr := os.Lstat(filepath.Join(stage, "etc/open/esc")); !os.IsNotExist(lerr) {
		t.Fatalf("a link leading outside the stage under a readable directory was left: %v", lerr)
	}
	if _, lerr := os.Lstat(filepath.Join(stage, "etc/open/ok")); lerr != nil {
		t.Fatalf("the readable part of the tree was not kept: %v", lerr)
	}
}

// symlinksBelow reports the directories it could not read and keeps walking.
func TestSymlinksBelow_ReturnsLinksAndOneErrorPerUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	rpUseRealFS(t)
	root := t.TempDir()
	for _, d := range []string{"a/locked", "b", "c/inner/locked2"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range []string{"a/l1", "b/l2", "c/inner/l3"} {
		if err := os.Symlink("x", filepath.Join(root, l)); err != nil {
			t.Fatal(err)
		}
	}
	locked := []string{filepath.Join(root, "a/locked"), filepath.Join(root, "c/inner/locked2")}
	for _, d := range locked {
		if err := os.Chmod(d, 0o300); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(d, 0o700) })
	}
	links, errs := symlinksBelow(root)
	if len(links) != 3 {
		t.Fatalf("links=%v; want the 3 readable ones", links)
	}
	if len(errs) != len(locked) {
		t.Fatalf("errs=%v; want one per unreadable directory", errs)
	}
	for i, d := range locked {
		var pe *fs.PathError
		if !errors.As(errs[i], &pe) || pe.Path != d {
			t.Errorf("errs[%d]=%v; want a PathError for %s", i, errs[i], d)
		}
	}
}
