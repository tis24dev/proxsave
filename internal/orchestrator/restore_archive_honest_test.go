package orchestrator

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/backup"
	"github.com/tis24dev/proxsave/internal/types"
)

var rpDateLine = regexp.MustCompile(`(?m)^Date: .*$`)

// An archive made by the real archiver must restore the same way before and after
// the path checks: same tree, modes, links, counts and log file. The destination is
// "/" of a sandbox, where symlinks with absolute targets are legitimate.
func TestExtract_HonestArchiveRestoresIdentically(t *testing.T) {
	logger, _ := rpLogger()
	src := rpHonestSource(t)
	archive := filepath.Join(t.TempDir(), "honest.tar")
	archiver := backup.NewArchiver(logger, &backup.ArchiverConfig{Compression: types.CompressionNone})
	if err := archiver.CreateArchive(context.Background(), src, archive); err != nil {
		t.Fatalf("CreateArchive: %v", err)
	}
	data, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}

	snapshot := func(fs rpChrootFS) string {
		var keep []string
		for _, line := range rpSnapshot(t, fs.Root) {
			if strings.HasPrefix(line, "tmp") || strings.HasPrefix(line, "honest.tar") {
				continue
			}
			keep = append(keep, strings.ReplaceAll(line, fs.Root, ""))
		}
		return strings.Join(keep, "\n")
	}

	fullFS := rpUseChrootFS(t)
	if err := fullFS.WriteFile("/honest.tar", data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := extractPlainArchive(context.Background(), "/honest.tar", "/", logger, nil); err != nil {
		t.Fatalf("full restore: %v", err)
	}
	gotFull := snapshot(fullFS)

	selFS := rpUseChrootFS(t)
	if err := selFS.WriteFile("/honest.tar", data, 0o600); err != nil {
		t.Fatal(err)
	}
	cats := []Category{rpCustomCategory("ssh", "./etc/ssh/"), rpCustomCategory("ssl", "./etc/ssl/", "./etc/hosts")}
	logPath, err := rpSelective(t, "/honest.tar", "/", cats, true)
	if err != nil {
		t.Fatalf("selective restore: %v", err)
	}
	gotSel := snapshot(selFS)
	logData, err := selFS.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	gotLog := rpDateLine.ReplaceAllString(string(logData), "Date: X")
	gotLog = strings.TrimRight(regexp.MustCompile(`Archive: .*`).ReplaceAllString(gotLog, "Archive: X"), "\n")

	t.Logf("FULL\n%s", gotFull)
	t.Logf("SEL\n%s", gotSel)
	t.Logf("LOG\n%s", gotLog)
	if gotFull != honestFullWant {
		t.Fatalf("full restore differs:\n%s", gotFull)
	}
	if gotSel != honestSelWant {
		t.Fatalf("selective restore differs:\n%s", gotSel)
	}
	if gotLog != honestLogWant {
		t.Fatalf("restore log differs:\n%s", gotLog)
	}
}

// The three spellings an archive gives a path select, skip and restore alike.
func TestExtract_HonestNameSpellingsBehaveAsBefore(t *testing.T) {
	rpUseRealFS(t)
	logger, _ := rpLogger()
	root := rpRoot(t)
	archive := rpWriteTar(t, []rpEntry{
		rpDir("./etc/ssh/"),
		rpFile("./etc/ssh/a", "a"),
		rpFile("etc/ssh/b", "b"),
		rpFile("/etc/ssh/c", "c"),
		rpFile("./etc/other", "o"),
	})
	logPath, err := rpSelective(t, archive, root, []Category{rpCustomCategory("ssh", "./etc/ssh/")}, false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, name := range []string{"a", "b", "c"} {
		if rpExists(filepath.Join(root, "etc", "ssh", name)) {
			got = append(got, name)
		}
	}
	if strings.Join(got, ",") != honestSpellingsSelective {
		t.Fatalf("selective restored %v; want %s", got, honestSpellingsSelective)
	}
	logData, _ := os.ReadFile(logPath)
	for _, line := range []string{
		"RESTORED: ./etc/ssh/",
		"RESTORED: ./etc/ssh/a",
		"RESTORED: etc/ssh/b",
		"SKIPPED: ./etc/other (does not match any selected category)",
	} {
		if !strings.Contains(string(logData), line+"\n") {
			t.Fatalf("log lacks %q:\n%s", line, logData)
		}
	}
	t.Logf("SPELLINGS LOG\n%s", logData)

	full := rpRoot(t)
	if err := extractPlainArchive(context.Background(), archive, full, logger, nil); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b", "c"} {
		if !rpExists(filepath.Join(full, "etc", "ssh", name)) {
			t.Fatalf("full restore lacks %s", name)
		}
	}

	w := &restoreUIWorkflowRun{skipHostid: true}
	skipRoot := rpRoot(t)
	hostid := rpWriteTar(t, []rpEntry{rpFile("./etc/hostid", "1"), rpFile("etc/hostid", "2"), rpFile("/etc/hostid", "3"), rpFile("etc/hosts", "h")})
	if err := extractPlainArchive(context.Background(), hostid, skipRoot, logger, w.skipSystemPathEntry); err != nil {
		t.Fatal(err)
	}
	if rpExists(filepath.Join(skipRoot, "etc", "hostid")) || !rpExists(filepath.Join(skipRoot, "etc", "hosts")) {
		t.Fatal("the skip policy changed for the honest spellings")
	}
}

const (
	honestFullWant = `etc drwxr-xr-x
etc/cron.d drwxr-xr-x
etc/cron.d/job -rw-r--r-- "* * * * * root true\n"
etc/hosts -rw-r--r-- "127.0.0.1 localhost\n"
etc/hosts.link Lrwxrwxrwx -> /etc/hosts
etc/network drwxr-xr-x
etc/network/interfaces -rw-r--r-- "auto lo\n"
etc/ssh drwxr-xr-x
etc/ssh/sshd_config -rw------- "Port 22\n"
etc/ssh/sshd_config.lnk Lrwxrwxrwx -> sshd_config
etc/ssl drwxr-xr-x
etc/ssl/certs drwxr-xr-x
etc/ssl/certs/rel Lrwxrwxrwx -> ../ssh/sshd_config
etc/ssl/certs/x.pem Lrwxrwxrwx -> /usr/share/ca-certificates/x.crt`
	honestSelWant = `etc drwxr-xr-x
etc/hosts -rw-r--r-- "127.0.0.1 localhost\n"
etc/ssh drwxr-xr-x
etc/ssh/sshd_config -rw------- "Port 22\n"
etc/ssh/sshd_config.lnk Lrwxrwxrwx -> sshd_config
etc/ssl drwxr-xr-x
etc/ssl/certs drwxr-xr-x
etc/ssl/certs/rel Lrwxrwxrwx -> ../ssh/sshd_config
etc/ssl/certs/x.pem Lrwxrwxrwx -> /usr/share/ca-certificates/x.crt`
	honestLogWant = `=== PROXMOX RESTORE LOG ===
Date: X
Mode: CUSTOM selection
Selected categories: 2 categories
  - ssh (ssh)
  - ssl (ssl)
Archive: X

=== FILES RESTORED ===
RESTORED: ./etc/hosts
RESTORED: ./etc/ssh
RESTORED: ./etc/ssh/sshd_config
RESTORED: ./etc/ssh/sshd_config.lnk
RESTORED: ./etc/ssl
RESTORED: ./etc/ssl/certs
RESTORED: ./etc/ssl/certs/rel
RESTORED: ./etc/ssl/certs/x.pem

=== FILES SKIPPED ===
SKIPPED: ./etc (does not match any selected category)
SKIPPED: ./etc/cron.d (does not match any selected category)
SKIPPED: ./etc/cron.d/job (does not match any selected category)
SKIPPED: ./etc/hosts.link (does not match any selected category)
SKIPPED: ./etc/network (does not match any selected category)
SKIPPED: ./etc/network/interfaces (does not match any selected category)
SKIPPED: ./etc/pve (does not match any selected category)

=== SUMMARY ===
Total files extracted: 8
Total files skipped: 7
Total files failed: 0
Total files in archive: 15`
	honestSpellingsSelective = "a,b"
)
