package orchestrator

import (
	"archive/tar"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func rpRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func rpMkdirs(t *testing.T, root string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func rpWrite(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func rpSelective(t *testing.T, archive, root string, cats []Category, strict bool) (string, error) {
	t.Helper()
	logger, _ := rpLogger()
	if strict {
		return extractSelectiveArchiveStrict(context.Background(), archive, root, cats, RestoreModeCustom, logger, true)
	}
	return extractSelectiveArchive(context.Background(), archive, root, cats, RestoreModeCustom, logger)
}

// Finding 11: a name that is admitted under a selected category by its raw spelling
// but written at its cleaned name.
func TestExtract_DotDotNameIsRefusedAndNothingIsWritten(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	archive := rpWriteTar(t, []rpEntry{
		rpDir("./etc/corosync/"),
		rpFile("./etc/corosync/ok.conf", "ok"),
		rpFile("./etc/corosync/../../var/x", "pwn"),
	})
	cat := rpCustomCategory("corosync", "./etc/corosync/")
	_, err := rpSelective(t, archive, root, []Category{cat}, true)
	if err == nil || !strings.Contains(err.Error(), "incomplete extraction") {
		t.Fatalf("err=%v; the staged path must fail closed on a refused entry", err)
	}
	if rpExists(filepath.Join(root, "var", "x")) {
		t.Fatal("the .. entry was written outside the selected category")
	}
	if !rpExists(filepath.Join(root, "etc", "corosync", "ok.conf")) {
		t.Fatal("the honest entry was not restored")
	}
}

func TestExtract_DotDotHardlinkTargetIsRefused(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	rpWrite(t, root, "etc/shadow", "secret")
	archive := rpWriteTar(t, []rpEntry{
		rpDir("./etc/corosync/"),
		rpHard("./etc/corosync/alias", "etc/corosync/../shadow"),
	})
	cat := rpCustomCategory("corosync", "./etc/corosync/")
	if _, err := rpSelective(t, archive, root, []Category{cat}, false); err != nil {
		t.Fatal(err)
	}
	if rpExists(filepath.Join(root, "etc", "corosync", "alias")) {
		t.Fatal("a hardlink to an out-of-category file was created")
	}
}

func TestExtract_SkipPolicyHoldsForEverySpellingOfAPath(t *testing.T) {
	rpUseRealFS(t)
	logger, _ := rpLogger()
	w := &restoreUIWorkflowRun{skipHostid: true}
	for _, name := range []string{"etc//hostid", "./etc/./hostid", "etc/./default/grub", "etc/default//grub.d/x"} {
		root := rpRoot(t)
		archive := rpWriteTar(t, []rpEntry{rpFile(name, "x"), rpFile("etc/hosts", "h")})
		if err := extractPlainArchive(context.Background(), archive, root, logger, w.skipSystemPathEntry); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if rpExists(filepath.Join(root, "etc", "hostid")) || rpExists(filepath.Join(root, "etc", "default")) {
			t.Fatalf("%q defeated the skip policy", name)
		}
		if !rpExists(filepath.Join(root, "etc", "hosts")) {
			t.Fatalf("%q: the honest entry was not restored", name)
		}
	}
}

func TestExtract_DotDotNameIsRefusedInFullRestoreToo(t *testing.T) {
	rpUseRealFS(t)
	logger, _ := rpLogger()
	root := rpRoot(t)
	archive := rpWriteTar(t, []rpEntry{rpDir("./etc/a/"), rpFile("./etc/a/../../out", "x"), rpFile("./etc/a/ok", "ok")})
	if err := extractPlainArchive(context.Background(), archive, root, logger, nil); err != nil {
		t.Fatal(err)
	}
	if rpExists(filepath.Join(root, "out")) {
		t.Fatal("the .. entry was written")
	}
	if !rpExists(filepath.Join(root, "etc", "a", "ok")) {
		t.Fatal("the honest entry was not restored")
	}
}

// Finding 10, with a real directory root: a link restored from the archive is a
// leaf, nothing is written through it.
func TestExtract_InRunSymlinkIsALeaf(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	rpMkdirs(t, root, "etc/cron.d")
	rpWrite(t, root, "etc/cron.d/shadow", "secret")
	if err := os.Chmod(filepath.Join(root, "etc", "cron.d"), 0o750); err != nil {
		t.Fatal(err)
	}
	archive := rpWriteTar(t, []rpEntry{
		rpDir("./etc/ssh/"),
		rpSym("./etc/ssh/link", filepath.Join(root, "etc", "cron.d")),
		rpFile("./etc/ssh/link/marker", "pwn"),
		rpDir("./etc/ssh/link/"),
		rpHard("./etc/ssh/alias", "etc/ssh/link/shadow"),
		rpHard("./etc/ssh/alias2", "etc/ssh/link"),
		rpFile("./etc/ssh/ok", "ok"),
	})
	cat := rpCustomCategory("ssh", "./etc/ssh/")
	_, err := rpSelective(t, archive, root, []Category{cat}, true)
	if err == nil || !strings.Contains(err.Error(), "incomplete extraction") {
		t.Fatalf("err=%v; want an incomplete extraction", err)
	}
	if rpExists(filepath.Join(root, "etc", "cron.d", "marker")) {
		t.Fatal("a file was written through the archive symlink")
	}
	if info, _ := os.Stat(filepath.Join(root, "etc", "cron.d")); info.Mode().Perm() != 0o750 {
		t.Fatalf("the directory behind the link was changed to %v", info.Mode().Perm())
	}
	if rpExists(filepath.Join(root, "etc", "ssh", "alias")) || rpExists(filepath.Join(root, "etc", "ssh", "alias2")) {
		t.Fatal("a hardlink through or to the archive symlink was created")
	}
	if fi, err := os.Lstat(filepath.Join(root, "etc", "ssh", "link")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the symlink itself must still be restored: %v", err)
	}
	if !rpExists(filepath.Join(root, "etc", "ssh", "ok")) {
		t.Fatal("the honest entry was not restored")
	}
}

// Finding 10 against the hard guards, destination "/".
func TestExtract_InRunSymlinkCannotReachTheGuardedPaths(t *testing.T) {
	fs := rpUseChrootFS(t)
	for _, d := range []string{"/etc/pve", "/etc/proxmox-backup"} {
		if err := fs.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	archive := rpWriteTarInto(t, fs, []rpEntry{
		rpDir("./etc/ssh/"),
		rpSym("./etc/ssh/pve", "/etc/pve"),
		rpFile("./etc/ssh/pve/v321.cfg", "pwn"),
		rpSym("./etc/ssh/pbs", "/etc/proxmox-backup"),
		rpFile("./etc/ssh/pbs/acl.cfg", "pwn"),
		rpFile("./etc/ssh/ok", "ok"),
	})
	cat := rpCustomCategory("ssh", "./etc/ssh/")
	if _, err := rpSelective(t, archive, "/", []Category{cat}, false); err != nil {
		t.Fatal(err)
	}
	if rpExists(filepath.Join(fs.Root, "etc", "pve", "v321.cfg")) || rpExists(filepath.Join(fs.Root, "etc", "proxmox-backup", "acl.cfg")) {
		t.Fatal("a guarded path was written through the archive symlink")
	}
	if !rpExists(filepath.Join(fs.Root, "etc", "ssh", "ok")) {
		t.Fatal("the honest entry was not restored")
	}
}

// A host symlink is not the archive's doing: the entry goes through it, but the
// guards judge the path it really reaches.
func TestExtract_HostSymlinkParentIsJudgedOnTheResolvedPath(t *testing.T) {
	fs := rpUseChrootFS(t)
	for _, d := range []string{"etc/ssh", "etc/pve", "etc/proxmox-backup"} {
		if err := fs.MkdirAll("/"+d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := fs.Symlink("/etc/pve", "/etc/ssh/pve"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Symlink("/etc/proxmox-backup", "/etc/ssh/pbs"); err != nil {
		t.Fatal(err)
	}
	archive := rpWriteTarInto(t, fs, []rpEntry{
		rpFile("./etc/ssh/pve/v.cfg", "pwn"),
		rpFile("./etc/ssh/pbs/user.cfg", "pwn"),
		rpFile("./etc/ssh/pbs/other.cfg", "honest"),
	})
	cat := rpCustomCategory("ssh", "./etc/ssh/")
	if _, err := rpSelective(t, archive, "/", []Category{cat}, false); err != nil {
		t.Fatal(err)
	}
	if rpExists(filepath.Join(fs.Root, "etc", "pve", "v.cfg")) {
		t.Fatal("/etc/pve was written through a host symlink")
	}
	if rpExists(filepath.Join(fs.Root, "etc", "proxmox-backup", "user.cfg")) {
		t.Fatal("the PBS raw-file guard was bypassed through a host symlink")
	}
	if !rpExists(filepath.Join(fs.Root, "etc", "proxmox-backup", "other.cfg")) {
		t.Fatal("an honest entry below a host symlink must still be restored")
	}
}

func TestExtract_SkipPolicyHoldsBehindAHostSymlink(t *testing.T) {
	rpUseRealFS(t)
	logger, _ := rpLogger()
	root := rpRoot(t)
	rpMkdirs(t, root, "etc")
	if err := os.Symlink(".", filepath.Join(root, "etc", "alias")); err != nil {
		t.Fatal(err)
	}
	w := &restoreUIWorkflowRun{skipHostid: true}
	archive := rpWriteTar(t, []rpEntry{rpFile("etc/alias/hostid", "x"), rpFile("etc/alias/hosts", "h")})
	if err := extractPlainArchive(context.Background(), archive, root, logger, w.skipSystemPathEntry); err != nil {
		t.Fatal(err)
	}
	if rpExists(filepath.Join(root, "etc", "hostid")) {
		t.Fatal("the hostid skip was bypassed through a host symlink")
	}
	if !rpExists(filepath.Join(root, "etc", "hosts")) {
		t.Fatal("an honest entry below a host symlink was not restored")
	}
}

func TestExtract_HardlinkCategoryIsJudgedOnTheResolvedTarget(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	rpMkdirs(t, root, "etc/cron.d", "etc/ssh")
	rpWrite(t, root, "etc/cron.d/shadow", "secret")
	if err := os.Symlink(filepath.Join(root, "etc", "cron.d"), filepath.Join(root, "etc", "ssh", "h")); err != nil {
		t.Fatal(err)
	}
	archive := rpWriteTar(t, []rpEntry{rpHard("./etc/ssh/alias", "etc/ssh/h/shadow")})
	cat := rpCustomCategory("ssh", "./etc/ssh/")
	if _, err := rpSelective(t, archive, root, []Category{cat}, false); err != nil {
		t.Fatal(err)
	}
	if rpExists(filepath.Join(root, "etc", "ssh", "alias")) {
		t.Fatal("a hardlink to an out-of-category file was created through a host symlink")
	}
}

func TestExtract_MergedUsrIsNotRefused(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	rpMkdirs(t, root, "usr/lib")
	if err := os.Symlink("usr/lib", filepath.Join(root, "lib")); err != nil {
		t.Fatal(err)
	}
	archive := rpWriteTar(t, []rpEntry{
		rpFile("./lib/x", "x"),
		rpHard("./lib/y", "lib/x"),
	})
	cat := rpCustomCategory("lib", "./lib/")
	if _, err := rpSelective(t, archive, root, []Category{cat}, true); err != nil {
		t.Fatalf("an honest entry below a host symlink was refused: %v", err)
	}
	for _, name := range []string{"x", "y"} {
		if !rpExists(filepath.Join(root, "usr", "lib", name)) {
			t.Fatalf("usr/lib/%s not restored", name)
		}
	}
}

func TestExtract_RefusalLinesAreTheExpectedOnes(t *testing.T) {
	rpUseRealFS(t)
	logger, buf := rpLogger()
	root := rpRoot(t)
	archive := rpWriteTar(t, []rpEntry{
		rpDir("./etc/ssh/"),
		rpFile("./etc/ssh/../../x", "x"),
		rpHard("./etc/ssh/h", "etc/ssh/../y"),
		rpSym("./etc/ssh/link", filepath.Join(root, "etc")),
		rpFile("./etc/ssh/link/m", "m"),
	})
	cat := rpCustomCategory("ssh", "./etc/ssh/")
	if _, err := extractSelectiveArchive(context.Background(), archive, root, []Category{cat}, RestoreModeCustom, logger); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"Failed to extract ./etc/ssh/../../x: illegal path: ./etc/ssh/../../x",
		"Failed to extract ./etc/ssh/h: illegal path: ./etc/ssh/h",
		"Failed to extract ./etc/ssh/link/m: ./etc/ssh/link is a symlink from this backup",
		"3 item(s) failed",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// A symlink replaced by a regular file of the same name is no longer a link to protect.
func TestExtract_NameReusedByAFileAfterASymlinkIsNotRefused(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	archive := rpWriteTar(t, []rpEntry{
		rpDir("./etc/ssh/"),
		rpSym("./etc/ssh/a", "b"),
		rpFile("./etc/ssh/a", "now a file"),
		rpFile("./etc/ssh/b", "b"),
	})
	cat := rpCustomCategory("ssh", "./etc/ssh/")
	if _, err := rpSelective(t, archive, root, []Category{cat}, true); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(filepath.Join(root, "etc", "ssh", "a"))
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("a should be the regular file: %v %v", fi, err)
	}
}

func TestExtract_ReadOnlySubsetRefusesDotDotToo(t *testing.T) {
	rpUseRealFS(t)
	logger, _ := rpLogger()
	archive := rpWriteTar(t, []rpEntry{
		rpFile("./etc/ssh/ok", "ok"),
		rpFile("./etc/ssh/../../var/lib/x", "pwn"),
	})
	rememberLegacyPVEPrefix(archive, "")
	dir, cleanup, err := extractArchiveSubset(context.Background(), logger, archive, []string{"etc/ssh/ok", "var/lib/x"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if rpExists(filepath.Join(dir, "var", "lib", "x")) {
		t.Fatal("the .. entry reached the subset directory")
	}
}

func TestPathMatchesCategory_CleansItsInput(t *testing.T) {
	cat := rpCustomCategory("ssh", "./etc/ssh/", "./etc/hosts")
	for name, want := range map[string]bool{
		"./etc/ssh/a":          true,
		"etc/ssh/a":            true,
		"./etc/ssh/":           true,
		"./etc/ssh":            true,
		"./etc/hosts":          true,
		"./etc//ssh/a":         true,
		"./etc/./ssh/a":        true,
		"./etc/other/../ssh/a": true,
		"/etc/ssh/a":           false,
		"./etc/other":          false,
		"./etc/hostsx":         false,
	} {
		if got := PathMatchesCategory(name, cat); got != want {
			t.Errorf("PathMatchesCategory(%q)=%v; want %v", name, got, want)
		}
	}
}

func TestNormalizeArchiveEntryPath_Cleans(t *testing.T) {
	for in, want := range map[string]string{
		"./etc/hostid":    "etc/hostid",
		"etc/hostid":      "etc/hostid",
		"/etc/hostid":     "etc/hostid",
		"etc//hostid":     "etc/hostid",
		"./etc/./hostid":  "etc/hostid",
		"etc/x/../hostid": "etc/hostid",
		"../etc/hostid":   "etc/hostid",
		"etc/zfs/":        "etc/zfs",
		"./":              "",
		"  ./etc/hostid ": "etc/hostid",
	} {
		if got := normalizeArchiveEntryPath(in); got != want {
			t.Errorf("normalizeArchiveEntryPath(%q)=%q; want %q", in, got, want)
		}
	}
}

// With every category selected the resolved-path check passes, so what refuses
// these entries is the symlink of the archive itself.
func TestExtract_HardlinkThroughOrToAnArchiveSymlinkIsRefusedEvenInsideSelectedCategories(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	rpMkdirs(t, root, "etc/cron.d")
	rpWrite(t, root, "etc/cron.d/shadow", "secret")
	archive := rpWriteTar(t, []rpEntry{
		rpDir("./etc/ssh/"),
		rpSym("./etc/ssh/dirlink", filepath.Join(root, "etc", "cron.d")),
		rpSym("./etc/ssh/filelink", filepath.Join(root, "etc", "cron.d", "shadow")),
		rpHard("./etc/ssh/through", "etc/ssh/dirlink/shadow"),
		rpHard("./etc/ssh/to", "etc/ssh/filelink"),
	})
	cats := []Category{rpCustomCategory("ssh", "./etc/ssh/"), rpCustomCategory("cron", "./etc/cron.d/")}
	if _, err := rpSelective(t, archive, root, cats, false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"through", "to"} {
		if rpExists(filepath.Join(root, "etc", "ssh", name)) {
			t.Fatalf("hardlink %s was created", name)
		}
	}
}

func TestExtract_HardlinkBehindAHostSymlinkIsAllowedWhenTheTargetIsSelected(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	rpMkdirs(t, root, "etc/cron.d", "etc/ssh")
	rpWrite(t, root, "etc/cron.d/shadow", "secret")
	if err := os.Symlink(filepath.Join(root, "etc", "cron.d"), filepath.Join(root, "etc", "ssh", "h")); err != nil {
		t.Fatal(err)
	}
	archive := rpWriteTar(t, []rpEntry{rpHard("./etc/ssh/alias", "etc/ssh/h/shadow")})
	cats := []Category{rpCustomCategory("ssh", "./etc/ssh/"), rpCustomCategory("cron", "./etc/cron.d/")}
	if _, err := rpSelective(t, archive, root, cats, true); err != nil {
		t.Fatal(err)
	}
	if !rpExists(filepath.Join(root, "etc", "ssh", "alias")) {
		t.Fatal("an honest hardlink whose resolved target is selected was refused")
	}
}

func TestExtract_HardlinkToANameThatWasASymlinkButIsAFileNowIsAllowed(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	archive := rpWriteTar(t, []rpEntry{
		rpDir("./etc/ssh/"),
		rpSym("./etc/ssh/a", "b"),
		rpFile("./etc/ssh/a", "now a file"),
		rpHard("./etc/ssh/alias", "etc/ssh/a"),
	})
	cat := rpCustomCategory("ssh", "./etc/ssh/")
	if _, err := rpSelective(t, archive, root, []Category{cat}, true); err != nil {
		t.Fatal(err)
	}
	if !rpExists(filepath.Join(root, "etc", "ssh", "alias")) {
		t.Fatal("the hardlink to the replaced name was refused")
	}
}

// Gap: the hardlink source is the path Link receives, with its last component
// followed. A host symlink inside the category must not carry the alias out of it.
func TestExtract_HardlinkSourceThatIsAHostSymlinkOutOfTheCategoryIsRefused(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	rpMkdirs(t, root, "etc/ssh", "etc/secret")
	rpWrite(t, root, "etc/secret/shadow", "secret")
	if err := os.Symlink(filepath.Join(root, "etc", "secret", "shadow"), filepath.Join(root, "etc", "ssh", "x")); err != nil {
		t.Fatal(err)
	}
	archive := rpWriteTar(t, []rpEntry{rpHard("./etc/ssh/alias", "etc/ssh/x")})
	cat := rpCustomCategory("ssh", "./etc/ssh/")
	if _, err := rpSelective(t, archive, root, []Category{cat}, false); err != nil {
		t.Fatal(err)
	}
	if rpExists(filepath.Join(root, "etc", "ssh", "alias")) {
		t.Fatal("the target of a host symlink outside the category was aliased")
	}
}

// Gap: a link this run creates behind a host alias is still a leaf under any name.
func TestExtract_WriteThroughALinkCreatedBehindAHostAliasIsRefused(t *testing.T) {
	for name, extract := range map[string]func(t *testing.T, archive, root string) error{
		"selective": func(t *testing.T, archive, root string) error {
			cats := []Category{rpCustomCategory("lib", "./usr/lib/", "./lib/")}
			_, err := rpSelective(t, archive, root, cats, false)
			return err
		},
		"plain": func(t *testing.T, archive, root string) error {
			logger, _ := rpLogger()
			return extractPlainArchive(context.Background(), archive, root, logger, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			rpUseRealFS(t)
			root := rpRoot(t)
			rpMkdirs(t, root, "usr/lib", "etc/cron.d")
			if err := os.Symlink("usr/lib", filepath.Join(root, "lib")); err != nil {
				t.Fatal(err)
			}
			archive := rpWriteTar(t, []rpEntry{
				rpSym("./usr/lib/x", filepath.Join(root, "etc", "cron.d")),
				rpFile("./lib/x/evil", "pwn"),
				rpDir("./lib/x/"),
				rpHard("./lib/alias", "lib/x"),
				rpFile("./lib/ok", "ok"),
			})
			if err := extract(t, archive, root); err != nil {
				t.Fatal(err)
			}
			if rpExists(filepath.Join(root, "etc", "cron.d", "evil")) {
				t.Fatal("a file was written through a link this run created")
			}
			if rpExists(filepath.Join(root, "usr", "lib", "alias")) {
				t.Fatal("a hardlink to a link this run created was made")
			}
			if !rpExists(filepath.Join(root, "usr", "lib", "ok")) {
				t.Fatal("the honest entry below the host alias was not restored")
			}
		})
	}
}

func TestExtract_RefusalNamesTheSymlinkAsStoredInTheArchive(t *testing.T) {
	rpUseRealFS(t)
	logger, buf := rpLogger()
	root := rpRoot(t)
	rpMkdirs(t, root, "usr/lib", "etc/cron.d")
	if err := os.Symlink("usr/lib", filepath.Join(root, "lib")); err != nil {
		t.Fatal(err)
	}
	archive := rpWriteTar(t, []rpEntry{
		rpSym("./usr/lib/x", filepath.Join(root, "etc", "cron.d")),
		rpFile("./lib/x/evil", "pwn"),
	})
	if err := extractPlainArchive(context.Background(), archive, root, logger, nil); err != nil {
		t.Fatal(err)
	}
	if want := "Failed to extract ./lib/x/evil: ./usr/lib/x is a symlink from this backup"; !strings.Contains(buf.String(), want) {
		t.Fatalf("missing %q in:\n%s", want, buf.String())
	}
}

// A host symlink is the operator's (a moved /var/lib/ceph): entries are written
// through it, restored and logged as such, even where it leads outside every category.
func TestExtract_CategoryPathThatIsAHostSymlinkIsWrittenThrough(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	rpMkdirs(t, root, "etc", "mnt/disk")
	if err := os.Symlink(filepath.Join(root, "mnt", "disk"), filepath.Join(root, "etc", "ceph")); err != nil {
		t.Fatal(err)
	}
	archive := rpWriteTar(t, []rpEntry{rpFile("./etc/ceph/a.conf", "a"), rpFile("./etc/ceph/b.conf", "b")})
	cat := rpCustomCategory("ceph", "./etc/ceph/")
	logPath, err := rpSelective(t, archive, root, []Category{cat}, true)
	if err != nil {
		t.Fatalf("an honest restore through a host symlink failed: %v", err)
	}
	for _, n := range []string{"a.conf", "b.conf"} {
		if !rpExists(filepath.Join(root, "mnt", "disk", n)) {
			t.Fatalf("%s did not land behind the host symlink", n)
		}
	}
	logData, _ := os.ReadFile(logPath)
	for _, want := range []string{"RESTORED: ./etc/ceph/a.conf\n", "Total files extracted: 2\n", "Total files failed: 0\n"} {
		if !strings.Contains(string(logData), want) {
			t.Fatalf("log lacks %q:\n%s", want, logData)
		}
	}
}

func TestExtract_PlainHardlinkInsideTheCategoryIsStillCreated(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	archive := rpWriteTar(t, []rpEntry{
		rpDir("./etc/ssh/"),
		rpFile("./etc/ssh/real", "r"),
		rpHard("./etc/ssh/alias", "etc/ssh/real"),
	})
	cat := rpCustomCategory("ssh", "./etc/ssh/")
	if _, err := rpSelective(t, archive, root, []Category{cat}, true); err != nil {
		t.Fatal(err)
	}
	a, err1 := os.Stat(filepath.Join(root, "etc", "ssh", "real"))
	b, err2 := os.Stat(filepath.Join(root, "etc", "ssh", "alias"))
	if err1 != nil || err2 != nil || !os.SameFile(a, b) {
		t.Fatalf("hardlink not created: %v %v", err1, err2)
	}
}

// The same leaf, reached by the other name: created through the host alias, written
// through the real directory.
func TestExtract_LinkCreatedThroughAHostAliasIsALeafUnderTheRealName(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	rpMkdirs(t, root, "usr/lib", "etc/cron.d")
	if err := os.Symlink("usr/lib", filepath.Join(root, "lib")); err != nil {
		t.Fatal(err)
	}
	archive := rpWriteTar(t, []rpEntry{
		rpSym("./lib/x", filepath.Join(root, "etc", "cron.d")),
		rpFile("./usr/lib/x/evil", "pwn"),
	})
	logger, _ := rpLogger()
	if err := extractPlainArchive(context.Background(), archive, root, logger, nil); err != nil {
		t.Fatal(err)
	}
	if rpExists(filepath.Join(root, "etc", "cron.d", "evil")) {
		t.Fatal("a file was written through a link this run created")
	}
}

// Review finding 1: an entry that writes nothing (a FIFO) must not make the run
// forget a symlink it created, nor drop the resolution cache.
func TestExtract_UnsupportedEntryDoesNotForgetATrackedSymlink(t *testing.T) {
	rpUseRealFS(t)
	root := rpRoot(t)
	rpMkdirs(t, root, "home/data", "root", "etc/cron.d")
	if err := os.Symlink(filepath.Join(root, "home", "data"), filepath.Join(root, "root", "data")); err != nil {
		t.Fatal(err)
	}
	archive := rpWriteTar(t, []rpEntry{
		rpSym("./home/data/x", filepath.Join(root, "etc", "cron.d")),
		{name: "./home/data/x", typ: tar.TypeFifo, mode: 0o644},
		rpFile("./root/data/x/evil", "pwn"),
	})
	cat := rpCustomCategory("user_data", "./home/", "./root/")
	if _, err := rpSelective(t, archive, root, []Category{cat}, false); err != nil {
		t.Fatal(err)
	}
	if rpExists(filepath.Join(root, "etc", "cron.d", "evil")) {
		t.Fatal("a file was written through a symlink the run had created and the FIFO had not replaced")
	}
}
