package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// chain returns s -> ".", l1 -> "s/..", lK -> "l(K-1)/.." as archive entries under dir.
func rpChain(dir string, k int) []rpEntry {
	out := []rpEntry{rpSym(dir+"s", ".")}
	prev := "s"
	for i := 1; i <= k; i++ {
		name := "l" + string(rune('0'+i))
		out = append(out, rpSym(dir+name, prev+"/.."))
		prev = name
	}
	return out
}

func rpOnDiskChain(t *testing.T, dir string, k int) {
	t.Helper()
	if err := os.Symlink(".", filepath.Join(dir, "s")); err != nil {
		t.Fatal(err)
	}
	prev := "s"
	for i := 1; i <= k; i++ {
		name := "l" + string(rune('0'+i))
		if err := os.Symlink(prev+"/..", filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		prev = name
	}
}

func TestResolveRelativeToBase_AppliesDotDotWhereTheLinkReallyPoints(t *testing.T) {
	root := rpRoot(t)
	d := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	rpOnDiskChain(t, d, 3)
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	// s is d itself, so "s/.." is the parent of d, not d.
	got, err := resolvePathRelativeToBaseWithinRootFS(osFS{}, root, d, "s/..")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(canonicalRoot, "a"); got != want {
		t.Fatalf("s/.. resolved to %s; want %s", got, want)
	}

	// l2 is the root, so "l2/.." leaves it.
	if _, err := resolvePathRelativeToBaseWithinRootFS(osFS{}, root, d, "l2/.."); !isPathSecurityError(err) {
		t.Fatalf("l2/.. err=%v; want a security error", err)
	}
	// Control: the honest spelling of the same escape.
	if _, err := resolvePathRelativeToBaseWithinRootFS(osFS{}, root, d, "../../.."); !isPathSecurityError(err) {
		t.Fatalf("../../.. err=%v; want a security error", err)
	}
}

func TestResolvePathWithinRootFS_ChainThroughSymlinksNeverLeavesTheRoot(t *testing.T) {
	root := rpRoot(t)
	d := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	rpOnDiskChain(t, d, 3)

	// l3 points above the root: the target of an entry below it is outside.
	if _, err := resolvePathWithinRootFS(osFS{}, root, filepath.Join(d, "l3", "marker")); !isPathSecurityError(err) {
		t.Fatalf("err=%v; want a security error", err)
	}
	// l2 is the root itself: an entry below it is inside.
	got, err := resolvePathWithinRootFS(osFS{}, root, filepath.Join(d, "l2", "marker"))
	if err != nil {
		t.Fatalf("l2/marker: %v", err)
	}
	canonicalRoot, _ := filepath.EvalSymlinks(root)
	if want := filepath.Join(canonicalRoot, "marker"); got != want {
		t.Fatalf("l2/marker resolved to %s; want %s", got, want)
	}
}

// Decision 11: no symlink is refused for the form of its target. A ".." after a
// component that does not exist yet pops that component, as it always did.
func TestResolve_DotDotAfterAMissingComponentPopsIt(t *testing.T) {
	root := rpRoot(t)
	canonicalRoot, _ := filepath.EvalSymlinks(root)
	d := filepath.Join(canonicalRoot, "a")
	if err := os.MkdirAll(filepath.Join(d, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]string{
		"missing/../x":         filepath.Join(d, "x"),
		"missing/deeper/../..": d,
		"missing/../../x":      filepath.Join(canonicalRoot, "x"),
		"real/../x":            filepath.Join(d, "x"),
		"real/missing/../y":    filepath.Join(d, "real", "y"),
	} {
		got, err := resolvePathRelativeToBaseWithinRootFS(osFS{}, root, d, target)
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		if got != want {
			t.Fatalf("%s resolved to %s; want %s", target, got, want)
		}
	}
	// Popping out of the root is still an error, whatever is missing.
	for _, target := range []string{"missing/../../../x", "../../x"} {
		if _, err := resolvePathRelativeToBaseWithinRootFS(osFS{}, root, d, target); !isPathSecurityError(err) {
			t.Fatalf("%s: err=%v; want a security error", target, err)
		}
	}
}

func TestExtract_SymlinkWithDotDotAfterAMissingComponentIsRestored(t *testing.T) {
	fs := rpUseChrootFS(t)
	archive := rpWriteTarInto(t, fs, []rpEntry{
		rpSym("./etc/systemd/system/app.service", "/opt/app/current/../units/app.service"),
	})
	logger, _ := rpLogger()
	if err := extractPlainArchive(context.Background(), archive, "/", logger, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Readlink("/etc/systemd/system/app.service"); err != nil {
		t.Fatalf("the link was refused: %v", err)
	}
}

func TestResolve_AbsoluteSymlinkTargetWithDotDotIsWalkedPhysically(t *testing.T) {
	root := rpRoot(t)
	canonicalRoot, _ := filepath.EvalSymlinks(root)
	d := filepath.Join(canonicalRoot, "a")
	if err := os.MkdirAll(filepath.Join(d, "dir", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dir/sub", filepath.Join(d, "s")); err != nil {
		t.Fatal(err)
	}
	// /root/a/s/../x: s is a/dir/sub, so ".." is a/dir, not a.
	got, err := resolvePathRelativeToBaseWithinRootFS(osFS{}, root, d, filepath.Join(d, "s")+"/../x")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(d, "dir", "x"); got != want {
		t.Fatalf("resolved to %s; want %s", got, want)
	}
	// An absolute target whose ".." leaves the root is refused.
	if _, err := resolvePathRelativeToBaseWithinRootFS(osFS{}, root, d, canonicalRoot+"/a/../../x"); !isPathSecurityError(err) {
		t.Fatalf("err=%v; want a security error", err)
	}
}

func TestResolve_DotDotAtTheFilesystemRootStaysAtTheRoot(t *testing.T) {
	fs := rpUseChrootFS(t)
	if err := fs.MkdirAll("/etc", 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := resolvePathRelativeToBaseWithinRootFS(fs, "/", "/etc", "../../../x")
	if err != nil {
		t.Fatalf("a destination of / has nothing above it: %v", err)
	}
	if got != "/x" {
		t.Fatalf("resolved to %s; want /x", got)
	}
}

// The audit attack through the staged extraction: the chain of links climbs one
// level each; the link that would leave the stage is refused when it is created.
func TestExtractStaged_LinkChainCannotClimbOutOfTheStage(t *testing.T) {
	rpUseRealFS(t)
	fake := rpRoot(t)
	if err := os.MkdirAll(filepath.Join(fake, "etc", "cron.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(fake, "tmp", "proxsave", "restore-stage-1")
	entries := []rpEntry{rpDir("./etc/pve/firewall/")}
	entries = append(entries, rpChain("./etc/pve/firewall/", 6)...)
	archive := rpWriteTar(t, entries)
	cat := rpCategory(t, "pve_firewall")
	_, err := rpSelective(t, archive, stage, []Category{cat}, true)
	if err == nil {
		t.Fatal("the links that leave the stage must fail the staged extraction")
	}
	fw := filepath.Join(stage, "etc", "pve", "firewall")
	// Three levels up from etc/pve/firewall is the stage itself: l1..l3 stay inside.
	for _, name := range []string{"s", "l1", "l2", "l3"} {
		if fi, lerr := os.Lstat(filepath.Join(fw, name)); lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("honest link %s was not restored: %v", name, lerr)
		}
	}
	// l4 is the first link that leaves the stage. l5 and l6 name it, and judged on
	// what exists l4 is missing: they stay inside, and are revalidated at the end.
	if rpExists(filepath.Join(fw, "l4")) {
		t.Fatal("link l4 points outside the stage and must not exist")
	}
}

// The same chain already on disk (a previous run, a host): an entry written
// through it must be refused, not written outside the stage.
func TestExtractStaged_EntryBelowAnOutsideBoundLinkIsRefused(t *testing.T) {
	rpUseRealFS(t)
	fake := rpRoot(t)
	if err := os.MkdirAll(filepath.Join(fake, "etc", "cron.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(fake, "tmp", "proxsave", "restore-stage-2")
	fw := filepath.Join(stage, "etc", "pve", "firewall")
	if err := os.MkdirAll(fw, 0o755); err != nil {
		t.Fatal(err)
	}
	rpOnDiskChain(t, fw, 6)
	archive := rpWriteTar(t, []rpEntry{rpFile("./etc/pve/firewall/l6/etc/cron.d/marker", "pwn")})
	cat := rpCategory(t, "pve_firewall")
	_, err := rpSelective(t, archive, stage, []Category{cat}, true)
	if err == nil {
		t.Fatal("an entry that lands outside the stage must fail the staged extraction")
	}
	if rpExists(filepath.Join(fake, "etc", "cron.d", "marker")) {
		t.Fatal("the entry was written outside the stage")
	}
}

func TestExtractExportOnly_LinkChainCannotClimbOutOfTheExportRoot(t *testing.T) {
	rpUseRealFS(t)
	fake := rpRoot(t)
	export := filepath.Join(fake, "export")
	entries := []rpEntry{rpDir("./etc/proxmox-backup/")}
	entries = append(entries, rpChain("./etc/proxmox-backup/", 5)...)
	archive := rpWriteTar(t, entries)
	logger, _ := rpLogger()
	cat := rpCategory(t, "pbs_config")
	if _, err := extractSelectiveArchive(context.Background(), archive, export, []Category{cat}, RestoreModeCustom, logger); err != nil {
		t.Fatal(err)
	}
	// etc/proxmox-backup is two levels below the export root: l3 is outside.
	dir := filepath.Join(export, "etc", "proxmox-backup")
	if !rpExists(filepath.Join(dir, "l2")) {
		t.Fatal("l2 stays inside the export root and must be restored")
	}
	if rpExists(filepath.Join(dir, "l3")) {
		t.Fatal("link l3 points outside the export root and must not exist")
	}
}
