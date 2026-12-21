package logging

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/types"
)

func newFileLogger(t *testing.T) (*Logger, *bytes.Buffer, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "run.log")
	var out bytes.Buffer
	l := New(types.LogLevelDebug, false)
	l.SetOutput(&out)
	if err := l.OpenLogFile(path); err != nil {
		t.Fatal(err)
	}
	return l, &out, path
}

func readLines(t *testing.T, l *Logger, path string) []string {
	t.Helper()
	_ = l.CloseLogFile()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// A value with a line feed must stay inside its own record: no second physical line,
// no forged record, and the counters equal what the file shows.
func TestRecordIsOnePhysicalLine(t *testing.T) {
	l, out, path := newFileLogger(t)
	forged := "host.x\n[2026-01-01 00:00:00] ERROR    forged"
	l.Warning("named %s not rotated", forged)
	l.Info("crlf %s", "a\r\nb\rc\nd")
	lines := readLines(t, l, path)
	if len(lines) != 2 {
		t.Fatalf("file has %d lines, want 2: %q", len(lines), lines)
	}
	if !strings.HasSuffix(lines[0], "named host.x | [2026-01-01 00:00:00] ERROR    forged not rotated") {
		t.Fatalf("line 0 = %q", lines[0])
	}
	if !strings.HasSuffix(lines[1], "crlf a | b | c | d") {
		t.Fatalf("line 1 = %q", lines[1])
	}
	if got := strings.Count(out.String(), "\n"); got != 2 {
		t.Fatalf("console has %d lines, want 2: %q", got, out.String())
	}
	if l.ErrorCount() != 0 || l.WarningCount() != 1 {
		t.Fatalf("counters err=%d warn=%d", l.ErrorCount(), l.WarningCount())
	}
	for _, issue := range l.IssueLines() {
		if strings.ContainsAny(issue, "\r\n") {
			t.Fatalf("issue line has a line break: %q", issue)
		}
	}
}

func TestRecordLeadingTrailingAndBlankBreaks(t *testing.T) {
	l, _, path := newFileLogger(t)
	l.Info("\n\nstart\n\n\nmid\r\n\r\nend\n\n")
	l.Info("")
	lines := readLines(t, l, path)
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
	if !strings.HasSuffix(lines[0], "INFO     start | mid | end") {
		t.Fatalf("line 0 = %q", lines[0])
	}
	if !strings.HasSuffix(lines[1], "INFO     ") {
		t.Fatalf("empty message line = %q", lines[1])
	}
}

func TestRecordStripsTerminalControls(t *testing.T) {
	l, out, path := newFileLogger(t)
	nasty := "a\x1b[31mred\x1b[0m\x1b]0;title\x07\x1bPdcs\x1b\\b\x00\x07\x7f\u009b\u202eevil\u200b\u2066x\tkeep"
	l.Warning("name %s", nasty)
	lines := readLines(t, l, path)
	want := "name aredbevilx\tkeep"
	if !strings.HasSuffix(lines[0], want) {
		t.Fatalf("file line = %q, want suffix %q", lines[0], want)
	}
	if strings.ContainsAny(out.String(), "\x1b\x07\x00\x7f\u009b\u202e") {
		t.Fatalf("console kept a control: %q", out.String())
	}
}

func TestRecordKeepsOwnColoursAndSymbols(t *testing.T) {
	var out bytes.Buffer
	l := New(types.LogLevelInfo, true)
	l.SetOutput(&out)
	l.Info("✓ done ⚠ careful")
	if !strings.Contains(out.String(), "\033[32mINFO    \033[0m ✓ done ⚠ careful\n") {
		t.Fatalf("console = %q", out.String())
	}
}

func TestRecordSecretWithLineFeedStillMasked(t *testing.T) {
	l, out, path := newFileLogger(t)
	l.RegisterSecret("line1-secret\nline2-secret")
	l.Info("leak %s end", "line1-secret\nline2-secret")
	lines := readLines(t, l, path)
	if strings.Contains(lines[0], "line1-secret") || strings.Contains(lines[0], "line2-secret") ||
		strings.Contains(out.String(), "line2-secret") {
		t.Fatalf("secret leaked: file %q console %q", lines[0], out.String())
	}
}

func TestAppendRawIsOneLine(t *testing.T) {
	l, _, path := newFileLogger(t)
	var mirror bytes.Buffer
	l.SetMirror(&mirror)
	l.AppendRaw("banner\n[2026-01-01 00:00:00] ERROR    forged\x1b[2J")
	lines := readLines(t, l, path)
	if len(lines) != 1 || !strings.HasSuffix(lines[0], "banner | [2026-01-01 00:00:00] ERROR    forged") {
		t.Fatalf("lines = %q", lines)
	}
	if strings.Count(mirror.String(), "\n") != 1 || strings.Contains(mirror.String(), "\x1b[2J") {
		t.Fatalf("mirror = %q", mirror.String())
	}
}

func TestMirrorOfEmitIsOneLine(t *testing.T) {
	var out, mirror bytes.Buffer
	l := New(types.LogLevelInfo, false)
	l.SetOutput(&out)
	l.SetMirror(&mirror)
	l.Info("x\ny\x1b[2J")
	if mirror.String() != out.String() || strings.Count(mirror.String(), "\n") != 1 || strings.Contains(mirror.String(), "\x1b") {
		t.Fatalf("mirror %q console %q", mirror.String(), out.String())
	}
}

func TestFormatConsoleLogLineIsOneLine(t *testing.T) {
	got := FormatConsoleLogLine("ts", types.LogLevelWarning, "a\nb\x1b[2J", false)
	if got != "[ts] WARNING  a | b\n" {
		t.Fatalf("got %q", got)
	}
}

func TestBootstrapFlushIsOneLine(t *testing.T) {
	b := NewBootstrapLogger()
	b.SetConsoleQuiet(true)
	b.Warning("w %s", "a\n[ts] ERROR    forged")
	b.Println("raw\nsecond")
	l, _, path := newFileLogger(t)
	b.Flush(l)
	lines := readLines(t, l, path)
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
	if l.ErrorCount() != 0 {
		t.Fatalf("forged error counted")
	}
}

func BenchmarkEmitFile100k(b *testing.B) {
	path := filepath.Join(b.TempDir(), "run.log")
	l := New(types.LogLevelInfo, false)
	l.SetOutput(&bytes.Buffer{})
	if err := l.OpenLogFile(path); err != nil {
		b.Fatal(err)
	}
	defer l.CloseLogFile()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range 100000 {
			l.Info("backup file %d stored in /var/backups/pve/dump-%d.tar.zst ok", j, j)
		}
	}
}

func TestOneLineRecordUnterminatedStringSequenceKeepsTheText(t *testing.T) {
	for in, want := range map[string]string{
		"cannot read \x1b]0;name: permission denied": "cannot read 0;name: permission denied",
		"\x1b]0;name only":                           "0;name only",
		"x \x1bPdcs rest of line":                    "x dcs rest of line",
		"x \u009dtitle rest":                         "x title rest",
		"x \x1b]0;title\x07 after":                   "x  after",
		"x \x1b]0;title\x1b\\ after":                 "x  after",
		"x \x1b[31mred\x1b[0m after":                 "x red after",
		"cannot read \x1b]0;a\nsecond line stays":    "cannot read 0;a | second line stays",
	} {
		if got := oneLineRecord(in); got != want {
			t.Errorf("oneLineRecord(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOneLineRecordNoSeparatorAfterAColon(t *testing.T) {
	for in, want := range map[string]string{
		"output:\nline 1\nline 2": "output: line 1 | line 2",
		"output:\r\nline 1":       "output: line 1",
		"a\nb:\nc":                "a | b: c",
		"plain\nlines":            "plain | lines",
		"`zpool import` output:\npool: a\n  state: X": "`zpool import` output: pool: a |   state: X",
	} {
		if got := oneLineRecord(in); got != want {
			t.Errorf("oneLineRecord(%q) = %q, want %q", in, got, want)
		}
	}
}

// The mask runs again after the sanitizer: a control or zero-width character inside a
// secret, or a line break inside one registered with a line feed, does not hide it.
func TestSecretMaskedAfterSanitizing(t *testing.T) {
	l, out, path := newFileLogger(t)
	l.RegisterSecret("hunter2secret")
	l.RegisterSecret("line1-secret\nline2-secret")
	l.Info("a %s b", "hunter2\x1b[0msecret")
	l.Info("a %s b", "hunter2\u200bsecret")
	l.Info("a %s b", "line1-secret\r\nline2-secret")
	l.AppendRaw("raw hunter2\u200bsecret")
	l.AppendRaw("plain hunter2secret")
	lines := readLines(t, l, path)
	for _, s := range append(lines, out.String()) {
		if strings.Contains(s, "hunter2") || strings.Contains(s, "line2-secret") || strings.Contains(s, "line1-secret") {
			t.Fatalf("secret visible: %q", s)
		}
	}
}

// The second masking pass can put a line break back: the mask of a registered secret keeps
// its last characters, and a secret whose last four characters hold a line feed finds its
// URL-encoded form only once the sanitizer has removed a zero-width character from the
// message. The record must stay one physical line after that last pass, in Log and in
// AppendRaw.
func TestSecondMaskPassKeepsTheRecordOneLine(t *testing.T) {
	l, out, path := newFileLogger(t)
	l.RegisterSecret("abcdefg\nXYZ")
	l.Info("token %s end", "abcdefg%0A\u200bXYZ")
	l.AppendRaw("raw abcdefg%0A\u200bXYZ end")
	lines := readLines(t, l, path)
	if len(lines) != 2 {
		t.Fatalf("file has %d lines, want 2: %q", len(lines), lines)
	}
	if got := strings.Count(out.String(), "\n"); got != 1 {
		t.Fatalf("console has %d lines, want 1: %q", got, out.String())
	}
	for _, s := range lines {
		if strings.Contains(s, "abcdefg") {
			t.Fatalf("secret visible: %q", s)
		}
	}
}

func TestBootstrapConsoleLinesAreOneLine(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stdout
	os.Stdout = w
	b := NewBootstrapLogger()
	b.Println("a\n[ts] ERROR    forged\x1b[2J")
	b.Printf("c\n%s", "d\x1b[2J")
	os.Stdout = prev
	_ = w.Close()
	data, _ := io.ReadAll(r)
	got := string(data)
	if strings.Count(got, "\n") != 2 || strings.Contains(got, "\x1b") {
		t.Fatalf("console = %q", got)
	}
}

// A byte that is not UTF-8 (a Windows-1252 file name) must not be read as a C1 control and
// take the reason after it away.
func TestOneLineRecord_InvalidUTF8KeepsTheRest(t *testing.T) {
	for _, b := range []byte{0x80, 0x90, 0x98, 0x9b, 0x9d, 0x9e, 0x9f, 0xff} {
		got := oneLineRecord("cannot read x" + string([]byte{b}) + ".txt: permission denied")
		if got != "cannot read x\uFFFD.txt: permission denied" {
			t.Errorf("byte %#x: %q", b, got)
		}
	}
}
