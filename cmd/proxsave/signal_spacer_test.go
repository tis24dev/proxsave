package main

import (
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
)

// The blank line before "Received signal" is the bootstrap's own spacer, not a line feed
// inside the record: the screen keeps it and the log record stays one line.
func TestSignalNoticeKeepsItsBlankLineAsASpacer(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stdout
	os.Stdout = w
	bootstrap := logging.NewBootstrapLogger()
	sigChan := make(chan os.Signal, 1)
	ctx, cancel := setupRunContextWithSignals(bootstrap, sigChan)
	defer cancel()
	sigChan <- syscall.SIGTERM
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("signal not handled")
	}
	time.Sleep(50 * time.Millisecond)
	os.Stdout = prev
	_ = w.Close()
	out, _ := io.ReadAll(r)
	got := string(out)
	if !strings.Contains(got, "\n\n[") && !strings.HasPrefix(got, "\n[") {
		t.Fatalf("no blank line before the record: %q", got)
	}
	before, _, found := strings.Cut(got, "Received signal")
	if !found || strings.Contains(before[strings.LastIndex(before, "["):], "\n") {
		t.Fatalf("record split: %q", got)
	}
}
