package backup

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func sparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func allocatedDuring(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestLoadManifestRefusesSparseFileBeforeAllocating(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.metadata")
	sparseFile(t, path, 128<<20)
	var err error
	alloc := allocatedDuring(func() { _, err = LoadManifest(path) })
	if err == nil {
		t.Fatal("LoadManifest accepted a 128 MiB sidecar")
	}
	if alloc > 4<<20 {
		t.Fatalf("LoadManifest allocated %d bytes for a refused file", alloc)
	}
}

func TestLoadManifestRefusesSymlinkedSidecar(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	if err := os.WriteFile(real, []byte(`{"hostname":"outside"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "x.metadata")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if m, err := LoadManifest(link); err == nil {
		t.Fatalf("LoadManifest followed a symlink: %+v", m)
	}
}

func TestLoadManifestRefusesFIFOWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.metadata")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	done := make(chan error, 1)
	go func() { _, err := LoadManifest(path); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("LoadManifest read a FIFO")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("LoadManifest blocked on a FIFO")
	}
}

func TestLoadManifestCapIsInclusive(t *testing.T) {
	dir := t.TempDir()
	body := func(n int) []byte {
		pad := strings.Repeat(" ", n-len(`{"hostname":"h"}`))
		return []byte(`{"hostname":"h"}` + pad)
	}
	ok := filepath.Join(dir, "ok.json")
	if err := os.WriteFile(ok, body(MaxManifestBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := LoadManifest(ok); err != nil || m.Hostname != "h" {
		t.Fatalf("a manifest of exactly the cap must load: %v %+v", err, m)
	}
	big := filepath.Join(dir, "big.json")
	if err := os.WriteFile(big, body(MaxManifestBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(big); err == nil {
		t.Fatal("a manifest above the cap must be refused")
	}
}

func TestLegacyChecksumFileIsCappedAndNotFollowed(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	cases := map[string]func(t *testing.T, sha string){
		"valid": func(t *testing.T, sha string) {
			if err := os.WriteFile(sha, []byte(sum+"  a.tar.zst\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"over cap": func(t *testing.T, sha string) {
			if err := os.WriteFile(sha, []byte(sum+strings.Repeat("\n", maxChecksumFileBytes)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"sparse": func(t *testing.T, sha string) { sparseFile(t, sha, 64<<20) },
		"symlink": func(t *testing.T, sha string) {
			real := sha + ".real"
			if err := os.WriteFile(real, []byte(sum), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, sha); err != nil {
				t.Fatal(err)
			}
		},
		"fifo": func(t *testing.T, sha string) {
			if err := syscall.Mkfifo(sha, 0o600); err != nil {
				t.Skip("mkfifo:", err)
			}
		},
	}
	for name, plant := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			archive := filepath.Join(dir, "h-backup-20260101-000000.tar.zst")
			if err := os.WriteFile(archive, []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(archive+".metadata", []byte("HOSTNAME=h\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			plant(t, archive+".sha256")
			done := make(chan *Manifest, 1)
			go func() {
				m, err := LoadManifest(archive + ".metadata")
				if err != nil {
					t.Error(err)
				}
				done <- m
			}()
			var m *Manifest
			select {
			case m = <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("blocked")
			}
			if m == nil || m.Hostname != "h" {
				t.Fatalf("legacy manifest lost: %+v", m)
			}
			if name == "valid" && m.SHA256 != sum {
				t.Fatalf("a genuine checksum file must still be read, got %q", m.SHA256)
			}
			if name != "valid" && m.SHA256 != "" {
				t.Fatalf("checksum file %q must be ignored, got %q", name, m.SHA256)
			}
		})
	}
}

func TestReadManifestErrorsNameTheCause(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.metadata")
	sparseFile(t, path, 2<<20)
	_, err := LoadManifest(path)
	if err == nil || !errors.Is(err, ErrManifestTooLarge) {
		t.Fatalf("want ErrManifestTooLarge, got %v", err)
	}
}
