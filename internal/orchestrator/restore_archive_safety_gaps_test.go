package orchestrator

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The legacy prefix is remapped before the ancestor check: ./host/etc/corosync/evil
// is written at etc/corosync/evil, below the canonical symlink ./etc/corosync.
func TestAnalyzeRestoreArchive_RemapDecidesWhichSymlinkAnEntryIsBelow(t *testing.T) {
	rpUseRealFS(t)
	logger, buf := rpLogger()
	archive := rpWriteTar(t, []rpEntry{
		rpFile("./var/lib/proxsave-info/backup_metadata.txt", "BACKUP_TYPE=pve\nHOSTNAME=h\n"),
		rpSym("./etc/corosync", "/tmp"),
		rpFile("./host/etc/corosync/evil", "x"),
		rpFile("./host/etc/pve/storage.cfg", "x"),
	})
	_, _, err := AnalyzeRestoreArchive(archive, logger)
	if !errors.Is(err, errUnsafeRestoreArchive) {
		t.Fatalf("err=%v; want errUnsafeRestoreArchive\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "  ./host/etc/corosync/evil: inside ./etc/corosync, a symlink from this backup") {
		t.Fatalf("missing the line in:\n%s", buf.String())
	}
}

func TestAnalyzeRestoreArchive_SymlinkNameIsQuotedInTheLine(t *testing.T) {
	out, _ := analyzeForTest(t, []rpEntry{
		rpSym("./etc/l\x1b[31mk", "/tmp"),
		rpFile("./etc/l\x1b[31mk/f", "x"),
	})
	if strings.Contains(out, "\x1b[31m") {
		t.Fatalf("a raw control sequence reached the log:\n%q", out)
	}
	if !strings.Contains(out, `inside "./etc/l\x1b[31mk", a symlink from this backup`) {
		t.Fatalf("symlink name not quoted in:\n%s", out)
	}
}

func TestDisplayRestoreEntryName(t *testing.T) {
	for in, want := range map[string]string{
		"./etc/hosts":   "./etc/hosts",
		"./etc/é/ü":     "./etc/é/ü",
		"a\xffb":        `"a\xffb"`,
		"a\nb":          `"a\nb"`,
		"a\x1b[2Jb":     `"a\x1b[2Jb"`,
		"tab\tseparate": `"tab\tseparate"`,
	} {
		if got := displayRestoreEntryName(in); got != want {
			t.Errorf("displayRestoreEntryName(%q)=%s; want %s", in, got, want)
		}
	}
}

func TestRestoreEntryCleanName(t *testing.T) {
	for in, want := range map[string]string{
		" ./etc/a/b ": "etc/a/b",
		"/etc//a/./b": "etc/a/b",
		"etc/a/":      "etc/a",
		"./":          "",
		"  ":          "",
	} {
		if got := restoreEntryCleanName(in); got != want {
			t.Errorf("restoreEntryCleanName(%q)=%q; want %q", in, got, want)
		}
	}
}

// The hop limit is a boundary: the limit itself resolves, one more is refused.
func TestResolve_SymlinkHopLimitBoundary(t *testing.T) {
	build := func(n int) (root string) {
		root = rpRoot(t)
		if err := os.MkdirAll(filepath.Join(root, "dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		prev := "dir"
		for i := 1; i <= n; i++ {
			name := "h" + string(rune('a'+i/26)) + string(rune('a'+i%26))
			if err := os.Symlink(prev, filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
			prev = name
		}
		if err := os.Symlink(prev, filepath.Join(root, "head")); err != nil {
			t.Fatal(err)
		}
		return root
	}
	root := build(maxPathSecuritySymlinkHops - 1) // head plus these = the limit
	if _, err := resolvePathWithinRootFS(osFS{}, root, filepath.Join(root, "head")); err != nil {
		t.Fatalf("%d hops must resolve: %v", maxPathSecuritySymlinkHops, err)
	}
	root = build(maxPathSecuritySymlinkHops)
	if _, err := resolvePathWithinRootFS(osFS{}, root, filepath.Join(root, "head")); !isPathSecurityError(err) {
		t.Fatalf("%d hops err=%v; want a security error", maxPathSecuritySymlinkHops+1, err)
	}
}
