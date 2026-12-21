package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/health"
)

// The daemon fixtures serve ping URLs from made-up hosts next to a loopback bot server,
// so this suite runs with the trust gate open. The gate itself is tested in
// internal/health and internal/serverbot.
func init() {
	health.PingURLGate = func(raw, _ string) string { return raw }
}

// The daemon's centralized reporter carries the log tail: it must not follow a redirect
// to another host (the cached backup.env URLs, used when the poll failed, included).
func TestCentralizedReporterDoesNotFollowACrossHostRedirect(t *testing.T) {
	var elsewhere int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere++ }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/ping/x", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	d := &daemon{cfg: &config.Config{HealthcheckEnabled: true, HealthcheckMode: config.HealthcheckModeCentralized,
		HealthcheckAliveURL: origin.URL + "/ping/a", HealthcheckBackupURL: origin.URL + "/ping/b"}}
	r := d.reporterFromPoll(configPoll{err: errors.New("poll failed")}, true)
	if r == nil {
		t.Fatal("no reporter")
	}
	_ = r.Heartbeat(context.Background())
	if elsewhere != 0 {
		t.Fatalf("the redirect to another host was followed (%d hits)", elsewhere)
	}
}
