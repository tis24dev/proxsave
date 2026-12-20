package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/tis24dev/proxsave/internal/config"
)

// shareFixture stands a local directory in for a network share. The stubs are what the
// real checks answer on an NFS or CIFS mount: dirIsShared is the fstatfs magic number of
// the directory that holds a symlink, dirDevice is its st_dev. A directory under the
// share is "shared" and on device 1, anything else is local and on device 2.
type shareFixture struct {
	base    string // resolved temp dir
	share   string // the "share"
	outside string // a local directory holding the victim tree
}

func newShareFixture(t *testing.T) *shareFixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &shareFixture{base: base, share: filepath.Join(base, "share"), outside: filepath.Join(base, "outside")}
	for _, d := range []string{f.share, f.outside, filepath.Join(f.share, "real")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The victim tree: a mode the pass would change, and a setuid file it would clear.
	if err := os.WriteFile(filepath.Join(f.outside, "pve1-backup-20261001-010101.tar.xz"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	suid := filepath.Join(f.outside, "suid")
	if err := os.WriteFile(suid, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(suid, 0o755|os.ModeSetuid); err != nil {
		t.Fatal(err)
	}

	under := func(fd int) bool {
		p, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
		return err == nil && (p == f.share || strings.HasPrefix(p, f.share+"/"))
	}
	prevShared, prevDev := dirIsShared, dirDevice
	t.Cleanup(func() { dirIsShared, dirDevice = prevShared, prevDev })
	dirIsShared = func(fd int) (bool, error) { return under(fd), nil }
	dirDevice = func(fd int) (uint64, error) {
		if under(fd) {
			return 1, nil
		}
		return 2, nil
	}
	return f
}

func (f *shareFixture) requireVictimUntouched(t *testing.T) {
	t.Helper()
	for p, want := range map[string]os.FileMode{
		f.outside: 0o755,
		filepath.Join(f.outside, "pve1-backup-20261001-010101.tar.xz"): 0o600,
		filepath.Join(f.outside, "suid"):                               0o755 | os.ModeSetuid,
	} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode() & (os.ModePerm | os.ModeSetuid); got != want {
			t.Errorf("victim %s: mode %v, want %v", p, got, want)
		}
	}
}

func (f *shareFixture) run(t *testing.T, secondaryPath string) (backupPermissionsOutcome, string) {
	t.Helper()
	usr, grp := currentUserGroup(t)
	cfg := &config.Config{BackupUser: usr, BackupGroup: grp, SecondaryEnabled: true, SecondaryPath: secondaryPath, FsIoTimeoutSeconds: 30}
	logger, buf := bufLogger()
	return applyBackupPermissionsOutcome(context.Background(), cfg, logger, false), buf.String()
}

func requireRefused(t *testing.T, f *shareFixture, outcome backupPermissionsOutcome, out, resolved string) {
	t.Helper()
	if want := []string{"SECONDARY_PATH is outside the share"}; fmt.Sprint(outcome.skipped) != fmt.Sprint(want) {
		t.Errorf("skipped = %q, want %q\n%s", outcome.skipped, want, out)
	}
	for _, want := range []string{
		"INFO       SECONDARY_PATH: symlink to " + resolved + ", outside the share\n",
		"WARNING  ⚠ SECONDARY_PATH permissions: not applied\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	f.requireVictimUntouched(t)
}

func TestPermissionsRefuseALinkPlantedInTheShare(t *testing.T) {
	// final component: <share>/planted -> <outside>
	t.Run("final component", func(t *testing.T) {
		f := newShareFixture(t)
		if err := os.Symlink(f.outside, filepath.Join(f.share, "planted")); err != nil {
			t.Fatal(err)
		}
		outcome, out := f.run(t, filepath.Join(f.share, "planted"))
		requireRefused(t, f, outcome, out, f.outside)
	})
	// intermediate component, relative target: <share>/up -> ../outside, path <share>/up/sub
	t.Run("intermediate relative", func(t *testing.T) {
		f := newShareFixture(t)
		if err := os.Mkdir(filepath.Join(f.outside, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../outside", filepath.Join(f.share, "up")); err != nil {
			t.Fatal(err)
		}
		outcome, out := f.run(t, filepath.Join(f.share, "up", "sub"))
		requireRefused(t, f, outcome, out, filepath.Join(f.outside, "sub"))
	})
	// the operator's own local link into the share leads to a planted link behind it
	t.Run("operator link to a planted link", func(t *testing.T) {
		f := newShareFixture(t)
		if err := os.Symlink(f.outside, filepath.Join(f.share, "planted")); err != nil {
			t.Fatal(err)
		}
		operator := filepath.Join(f.base, "secondary")
		if err := os.Symlink(filepath.Join(f.share, "planted"), operator); err != nil {
			t.Fatal(err)
		}
		outcome, out := f.run(t, operator)
		requireRefused(t, f, outcome, out, f.outside)
	})
}

func TestPermissionsFollowTheOperatorsOwnLinksAndTheRealShareDirectory(t *testing.T) {
	cases := map[string]func(f *shareFixture, t *testing.T) string{
		"real directory": func(f *shareFixture, t *testing.T) string { return filepath.Join(f.share, "real") },
		"operator absolute link": func(f *shareFixture, t *testing.T) string {
			link := filepath.Join(f.base, "abs")
			if err := os.Symlink(filepath.Join(f.share, "real"), link); err != nil {
				t.Fatal(err)
			}
			return link
		},
		"operator relative link": func(f *shareFixture, t *testing.T) string {
			link := filepath.Join(f.base, "rel")
			if err := os.Symlink("share/real", link); err != nil {
				t.Fatal(err)
			}
			return link
		},
		"link inside the share to another directory of the share": func(f *shareFixture, t *testing.T) string {
			link := filepath.Join(f.share, "inside")
			if err := os.Symlink("real", link); err != nil {
				t.Fatal(err)
			}
			return link
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			f := newShareFixture(t)
			path := mk(f, t)
			file := filepath.Join(f.share, "real", "pve1-backup-20261001-010101.tar.xz")
			if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			outcome, out := f.run(t, path)
			if len(outcome.skipped) != 0 || outcome.documentedSkip {
				t.Fatalf("outcome %+v, want nothing skipped:\n%s", outcome, out)
			}
			if fi, err := os.Stat(file); err != nil || fi.Mode().Perm() != 0o640 {
				t.Errorf("backup file mode %v (%v), want 0640", fi.Mode().Perm(), err)
			}
			if fi, _ := os.Stat(filepath.Join(f.share, "real")); fi.Mode().Perm() != 0o750 {
				t.Errorf("directory mode %o, want 0750", fi.Mode().Perm())
			}
			f.requireVictimUntouched(t)
		})
	}
}

// ".." after a symlink is physical: the parent of the directory the link leads to, not
// of the directory that holds the link.
func TestPermissionsParentOfALinkTargetIsPhysical(t *testing.T) {
	f := newShareFixture(t)
	deepDir := filepath.Join(f.share, "deep", "dir")
	for _, d := range []string{deepDir, filepath.Join(f.share, "deep", "other"), filepath.Join(f.share, "links", "other")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(deepDir, filepath.Join(f.share, "links", "s")); err != nil {
		t.Fatal(err)
	}
	operator := filepath.Join(f.base, "secondary")
	if err := os.Symlink(f.share+"/links/s/../other", operator); err != nil {
		t.Fatal(err)
	}
	outcome, out := f.run(t, operator)
	if len(outcome.skipped) != 0 {
		t.Fatalf("outcome %+v:\n%s", outcome, out)
	}
	for dir, want := range map[string]os.FileMode{
		filepath.Join(f.share, "deep", "other"):  0o750,
		filepath.Join(f.share, "links", "other"): 0o755,
	} {
		if fi, _ := os.Stat(dir); fi.Mode().Perm() != want {
			t.Errorf("%s mode %o, want %o (the physical parent is deep/, not links/)", dir, fi.Mode().Perm(), want)
		}
	}
}

func TestPermissionsLinkLoopsStop(t *testing.T) {
	f := newShareFixture(t)
	a, b := filepath.Join(f.base, "a"), filepath.Join(f.base, "b")
	if err := os.Symlink(b, a); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(a, b); err != nil {
		t.Fatal(err)
	}
	outcome, out := f.run(t, a)
	if len(outcome.skipped) != 1 {
		t.Fatalf("outcome %+v:\n%s", outcome, out)
	}
}

var _ = syscall.S_ISUID

// An entry swapped for a symlink that stays inside the root between the directory read and
// the chmod must not have its target chmodded: the chmod opens the final component without
// following, and the entry counts as failed.
func TestWalkChmodDoesNotFollowAnInRootSymlinkSwappedInAfterTheRead(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	name := "pve1-backup-20261001-010101.tar.xz"
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	prev := rootChmod
	t.Cleanup(func() { rootChmod = prev })
	rootChmod = func(root *os.Root, rel string, mode os.FileMode, wantDir bool) error {
		if rel == name { // the swap, after ReadDir saw a regular file
			if err := os.Remove(file); err != nil {
				t.Error(err)
			}
			if err := os.Symlink("target", file); err != nil {
				t.Error(err)
			}
		}
		return prev(root, rel, mode, wantDir)
	}

	failed, err := applyDirOwnershipRecursive(context.Background(), openTestRoot(t, dir), dir, os.Getuid(), os.Getgid(), 0, false, permWalkTestLogger())
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o644 {
		t.Errorf("the link's target was chmodded: mode %o, want 0644", fi.Mode().Perm())
	}
	if failed != 1 {
		t.Errorf("failed = %d, want the swapped entry counted once", failed)
	}
}
