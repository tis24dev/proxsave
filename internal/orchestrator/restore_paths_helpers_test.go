package orchestrator

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

// rpEntry is one tar entry of a hand-built test archive.
type rpEntry struct {
	name string
	typ  byte
	link string
	body string
	mode int64
}

func rpDir(name string) rpEntry { return rpEntry{name: name, typ: tar.TypeDir, mode: 0o755} }
func rpFile(name, body string) rpEntry {
	return rpEntry{name: name, typ: tar.TypeReg, body: body, mode: 0o644}
}
func rpSym(name, target string) rpEntry {
	return rpEntry{name: name, typ: tar.TypeSymlink, link: target, mode: 0o777}
}
func rpHard(name, target string) rpEntry {
	return rpEntry{name: name, typ: tar.TypeLink, link: target, mode: 0o644}
}

// rpTarBytes serializes entries without sanitizing any name.
func rpTarBytes(t *testing.T, entries []rpEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Unix(1764720000, 0)
	for _, e := range entries {
		h := &tar.Header{
			Name:     e.name,
			Typeflag: e.typ,
			Linkname: e.link,
			Mode:     e.mode,
			ModTime:  now,
			Uid:      os.Getuid(),
			Gid:      os.Getgid(),
		}
		if e.typ == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("write header %q: %v", e.name, err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("write body %q: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	return buf.Bytes()
}

func rpWriteTar(t *testing.T, entries []rpEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backup.tar")
	if err := os.WriteFile(path, rpTarBytes(t, entries), 0o600); err != nil {
		t.Fatalf("write tar: %v", err)
	}
	return path
}

// rpUseRealFS points the restore at the real filesystem for one test, with a private run directory.
func rpUseRealFS(t *testing.T) {
	t.Helper()
	prevFS := restoreFS
	restoreFS = osFS{}
	restoreRunDirMu.Lock()
	prevBase, prevPath := restoreRunBaseDir, restoreRunDirPath
	restoreRunBaseDir = filepath.Join(t.TempDir(), "restore-run")
	restoreRunDirPath = ""
	restoreRunDirMu.Unlock()
	t.Cleanup(func() {
		restoreFS = prevFS
		restoreRunDirMu.Lock()
		restoreRunBaseDir, restoreRunDirPath = prevBase, prevPath
		restoreRunDirMu.Unlock()
	})
}

// rpLogger returns a debug logger writing into the returned buffer.
func rpLogger() (*logging.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&buf)
	return logger, &buf
}

func rpCategory(t *testing.T, id string) Category {
	t.Helper()
	for _, c := range GetAllCategories() {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("category %s not found", id)
	return Category{}
}

// rpCustomCategory is a category made of the given paths, for tests that need a
// precise selection.
func rpCustomCategory(id string, paths ...string) Category {
	return Category{ID: id, Name: id, Paths: paths}
}

func rpExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func rpLines(out string) []string {
	var lines []string
	for l := range strings.SplitSeq(out, "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// rpHonestSource builds a source tree shaped like a real backup: absolute and
// relative symlinks outside the category, nothing below a symlink, no "..".
func rpHonestSource(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	mk := func(p string, perm os.FileMode) {
		if err := os.MkdirAll(filepath.Join(src, p), perm); err != nil {
			t.Fatal(err)
		}
	}
	wr := func(p, body string, perm os.FileMode) {
		if err := os.WriteFile(filepath.Join(src, p), []byte(body), perm); err != nil {
			t.Fatal(err)
		}
	}
	ln := func(target, p string) {
		if err := os.Symlink(target, filepath.Join(src, p)); err != nil {
			t.Fatal(err)
		}
	}
	mk("etc/ssh", 0o755)
	mk("etc/ssl/certs", 0o755)
	mk("etc/cron.d", 0o755)
	mk("etc/pve", 0o755)
	mk("etc/network", 0o755)
	wr("etc/hosts", "127.0.0.1 localhost\n", 0o644)
	wr("etc/ssh/sshd_config", "Port 22\n", 0o600)
	wr("etc/cron.d/job", "* * * * * root true\n", 0o644)
	wr("etc/network/interfaces", "auto lo\n", 0o644)
	ln("/usr/share/ca-certificates/x.crt", "etc/ssl/certs/x.pem")
	ln("../ssh/sshd_config", "etc/ssl/certs/rel")
	ln("/etc/hosts", "etc/hosts.link")
	ln("sshd_config", "etc/ssh/sshd_config.lnk")
	return src
}

// rpChromootFS is a FakeFS that behaves like a chroot for symlinks: an absolute
// target is stored under the fake root and read back as the logical path, so the
// kernel never follows a test link out of the sandbox.
type rpChrootFS struct{ *FakeFS }

func (c rpChrootFS) Symlink(oldname, newname string) error {
	if filepath.IsAbs(oldname) {
		oldname = c.onDisk(oldname)
	}
	return os.Symlink(oldname, c.onDisk(newname))
}

func (c rpChrootFS) Readlink(p string) (string, error) {
	target, err := os.Readlink(c.onDisk(p))
	if err != nil {
		return "", err
	}
	root := filepath.Clean(c.Root)
	if target == root {
		return "/", nil
	}
	if strings.HasPrefix(target, root+string(filepath.Separator)) {
		return strings.TrimPrefix(target, root), nil
	}
	return target, nil
}

// rpUseChrootFS makes "/" a sandbox for the restore and returns it.
func rpUseChrootFS(t *testing.T) rpChrootFS {
	t.Helper()
	rpUseRealFS(t)
	fake := NewFakeFS()
	t.Cleanup(func() { _ = os.RemoveAll(fake.Root) })
	c := rpChrootFS{FakeFS: fake}
	restoreFS = c
	return c
}

// rpSnapshot lists every path under root with its type, mode and link target.
func rpSnapshot(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == "." {
			return nil
		}
		line := fmt.Sprintf("%s %v", rel, info.Mode())
		if info.Mode()&os.ModeSymlink != 0 {
			target, _ := os.Readlink(p)
			line += " -> " + target
		} else if info.Mode().IsRegular() {
			data, _ := os.ReadFile(p)
			line += fmt.Sprintf(" %q", data)
		}
		out = append(out, line)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

// rpWriteTarInto stores a hand-built archive inside the sandbox and returns its logical path.
func rpWriteTarInto(t *testing.T, fs rpChrootFS, entries []rpEntry) string {
	t.Helper()
	if err := fs.WriteFile("/backup.tar", rpTarBytes(t, entries), 0o600); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	return "/backup.tar"
}
