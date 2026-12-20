package whatsnew

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// testLoc is the Location the tests use: LOG_PATH and BASE_DIR both on the temp dir, no
// timeout, so StatePath(base) is the flag and base/identity/ the old location.
func testLoc(base string) Location {
	return Location{LogPath: base, BaseDir: base}
}

// TestMarkSeenRoundTrip: MarkSeen then LoadState returns the persisted version with
// present=true and a nil error.
func TestMarkSeenRoundTrip(t *testing.T) {
	base := t.TempDir()
	if err := MarkSeen(testLoc(base), "0.30.0"); err != nil {
		t.Fatalf("MarkSeen: %v", err)
	}
	st, present, err := LoadState(testLoc(base))
	if err != nil {
		t.Fatalf("LoadState: unexpected error %v", err)
	}
	if !present {
		t.Fatalf("LoadState present = false, want true after MarkSeen")
	}
	if st.LastSeenNotesVersion != "0.30.0" {
		t.Fatalf("LastSeenNotesVersion = %q, want %q", st.LastSeenNotesVersion, "0.30.0")
	}
}

// TestMarkSeenMkdirAllAndModes: with no LOG_PATH dir yet, MarkSeen creates it and writes
// the file at StatePath; the file mode is 0600 and the dir mode is 0755, the mode the run
// creates LOG_PATH with and the security check expects.
func TestMarkSeenMkdirAllAndModes(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "log")
	loc := Location{LogPath: logPath, BaseDir: t.TempDir()}
	// Sanity: LOG_PATH must not exist yet.
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("LOG_PATH should not exist before MarkSeen, stat err = %v", err)
	}
	if err := MarkSeen(loc, "0.30.0"); err != nil {
		t.Fatalf("MarkSeen: %v", err)
	}

	fi, err := os.Stat(StatePath(logPath))
	if err != nil {
		t.Fatalf("stat flag file: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Fatalf("flag file mode = %o, want 0600", got)
	}
	di, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("stat LOG_PATH: %v", err)
	}
	if got := di.Mode().Perm(); got != 0o755 {
		t.Fatalf("LOG_PATH mode = %o, want 0755", got)
	}
}

// TestLoadStateMissingFile: an untouched base has no file -> zero State, present=false,
// nil error.
func TestLoadStateMissingFile(t *testing.T) {
	base := t.TempDir()
	st, present, err := LoadState(testLoc(base))
	if err != nil {
		t.Fatalf("LoadState on missing file: unexpected error %v", err)
	}
	if present {
		t.Fatalf("present = true on missing file, want false")
	}
	if st.LastSeenNotesVersion != "" {
		t.Fatalf("State should be zero on missing file, got %+v", st)
	}
}

// TestLoadStateEmptyFile: a zero-byte flag file is treated exactly like a missing file.
func TestLoadStateEmptyFile(t *testing.T) {
	base := t.TempDir()
	path := StatePath(base)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir LOG_PATH: %v", err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("write empty flag file: %v", err)
	}
	st, present, err := LoadState(testLoc(base))
	if err != nil {
		t.Fatalf("LoadState on empty file: unexpected error %v", err)
	}
	if present {
		t.Fatalf("present = true on empty file, want false")
	}
	if st.LastSeenNotesVersion != "" {
		t.Fatalf("State should be zero on empty file, got %+v", st)
	}
}

// TestLoadStateMalformedJSON: garbage content surfaces as an ErrStateParse error, and
// the returned State is the zero value with present=false.
func TestLoadStateMalformedJSON(t *testing.T) {
	base := t.TempDir()
	path := StatePath(base)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir LOG_PATH: %v", err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write bad flag file: %v", err)
	}
	st, present, err := LoadState(testLoc(base))
	if err == nil {
		t.Fatalf("LoadState on bad JSON should error")
	}
	if !errors.Is(err, ErrStateParse) {
		t.Fatalf("error = %v, want errors.Is ErrStateParse", err)
	}
	if present {
		t.Fatalf("present = true on bad JSON, want false")
	}
	if st.LastSeenNotesVersion != "" {
		t.Fatalf("State should be zero on bad JSON, got %+v", st)
	}
}

// TestLoadStateNonSemverVersion: a syntactically valid JSON flag whose stored version is
// not valid semver (a garbage string, or an empty version via a bare {}) is treated as
// corrupt -- ErrStateParse, present=false, zero State -- so a writer self-heals it instead
// of the feature silencing forever. MarkSeen only ever writes a non-empty semver, so this
// never rejects a flag the app itself produced.
func TestLoadStateNonSemverVersion(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"garbage version", `{"last_seen_notes_version":"garbage"}`},
		{"empty version object", `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			path := StatePath(base)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatalf("mkdir LOG_PATH: %v", err)
			}
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write flag: %v", err)
			}
			st, present, err := LoadState(testLoc(base))
			if err == nil {
				t.Fatalf("LoadState on %s should error", tc.name)
			}
			if !errors.Is(err, ErrStateParse) {
				t.Fatalf("error = %v, want errors.Is ErrStateParse", err)
			}
			if present {
				t.Fatalf("present = true on %s, want false", tc.name)
			}
			if st.LastSeenNotesVersion != "" {
				t.Fatalf("State should be zero on %s, got %+v", tc.name, st)
			}
		})
	}
}

// TestMarkSeenRejectsNonSemver: MarkSeen refuses a non-semver (or empty) version and writes
// no file, so the write side never produces a flag LoadState would reject as corrupt.
func TestMarkSeenRejectsNonSemver(t *testing.T) {
	for _, v := range []string{"garbage", "", "pr-v0.30.0-beta5-dev.8+gsha.dirty"} {
		t.Run(v, func(t *testing.T) {
			base := t.TempDir()
			if err := MarkSeen(testLoc(base), v); err == nil {
				t.Fatalf("MarkSeen(%q) err = nil, want non-nil (refuse non-semver)", v)
			}
			if _, err := os.Stat(StatePath(base)); !os.IsNotExist(err) {
				t.Fatalf("MarkSeen(%q) wrote a flag; stat err = %v, want not-exist", v, err)
			}
		})
	}
}

// TestMarkSeenSelfHealsCorruptFile (STATE-06 self-heal SEAM): pre-write garbage at
// StatePath, then MarkSeen succeeds, quarantines the garbage to StatePath+".corrupt",
// and the primary file is valid JSON holding the new version.
func TestMarkSeenSelfHealsCorruptFile(t *testing.T) {
	base := t.TempDir()
	path := StatePath(base)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir LOG_PATH: %v", err)
	}
	if err := os.WriteFile(path, []byte("{garbage bytes"), 0o600); err != nil {
		t.Fatalf("write garbage flag file: %v", err)
	}

	if err := MarkSeen(testLoc(base), "0.30.0"); err != nil {
		t.Fatalf("MarkSeen over corrupt file: %v", err)
	}

	// Garbage was quarantined.
	quarantine := path + ".corrupt"
	if _, err := os.Stat(quarantine); err != nil {
		t.Fatalf("corrupt bytes should be quarantined to %s, stat err = %v", quarantine, err)
	}
	qb, err := os.ReadFile(quarantine)
	if err != nil {
		t.Fatalf("read quarantine: %v", err)
	}
	if string(qb) != "{garbage bytes" {
		t.Fatalf("quarantine content = %q, want the original garbage", string(qb))
	}

	// Primary file is valid JSON holding the new version.
	pb, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read primary flag file: %v", err)
	}
	var st State
	if err := json.Unmarshal(pb, &st); err != nil {
		t.Fatalf("primary file should be valid JSON, got %q (err %v)", string(pb), err)
	}
	if st.LastSeenNotesVersion != "0.30.0" {
		t.Fatalf("primary version = %q, want %q", st.LastSeenNotesVersion, "0.30.0")
	}

	// And LoadState now reads it cleanly.
	got, present, err := LoadState(testLoc(base))
	if err != nil || !present || got.LastSeenNotesVersion != "0.30.0" {
		t.Fatalf("post-heal LoadState = (%+v, %v, %v), want the new version present", got, present, err)
	}
}

// TestStatePathShape pins the file location the installer seed, the dashboard and the run
// nudge all depend on (LOG_PATH), and the old one the first read moves it from (identity/).
func TestStatePathShape(t *testing.T) {
	if got, want := StatePath("/opt/proxsave/log"), "/opt/proxsave/log/.whatsnew_seen.json"; got != want {
		t.Fatalf("StatePath = %q, want %q", got, want)
	}
	if got, want := LegacyStatePath("/opt/proxsave"), "/opt/proxsave/identity/.whatsnew_seen.json"; got != want {
		t.Fatalf("LegacyStatePath = %q, want %q", got, want)
	}
}

// TestMarkSeenLeavesNoTmp: the write goes through a ".tmp" sibling renamed into place,
// so LOG_PATH must hold no leftover temp afterwards.
func TestMarkSeenLeavesNoTmp(t *testing.T) {
	base := t.TempDir()
	if err := MarkSeen(testLoc(base), "0.30.0"); err != nil {
		t.Fatalf("MarkSeen: %v", err)
	}
	dir := filepath.Dir(StatePath(base))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read LOG_PATH: %v", err)
	}
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".tmp" {
			t.Fatalf("leftover temp file after atomic write: %s", e.Name())
		}
	}
}

// TestMarkSeenDoesNotFollowPlantedTmpSymlink: LOG_PATH may be on a share another host
// writes. A symlink planted at the old fixed temp name must not be written through.
func TestMarkSeenDoesNotFollowPlantedTmpSymlink(t *testing.T) {
	base := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, StatePath(base)+".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := MarkSeen(testLoc(base), "0.30.0"); err != nil {
		t.Fatalf("MarkSeen: %v", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("the file the planted link names was changed: %q", b)
	}
	fi, err := os.Lstat(StatePath(base))
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("flag is %v, %v; want a regular 0600 file", fi, err)
	}
}
