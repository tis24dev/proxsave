package health

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/serverbot"
)

// Existing fixtures answer with ping URLs on a made-up host while the server is a
// loopback test server, so the suite runs with the trust rule open; the tests of the rule
// close it again.
func init() {
	PingURLGate = func(raw, _ string) string { return raw }
}

func withStrictPingTrust(t *testing.T) {
	t.Helper()
	prev := PingURLGate
	PingURLGate = serverbot.TrustedPingURL
	t.Cleanup(func() { PingURLGate = prev })
}

func answerWith(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The two ping URLs and every check URL come from the bot server, an authenticated but
// lower-trust peer, and the daemon POSTs to them as root with a log tail: they must be
// https, free of user info and on the monitor's registrable domain, as the login URL is.
func TestCentralizedConfigRefusesUntrustedPingURLs(t *testing.T) {
	withStrictPingTrust(t)
	host := func(srv *httptest.Server) string { return strings.TrimPrefix(srv.URL, "http://") }
	good := func(srv *httptest.Server, p string) string { return "https://" + host(srv) + p }

	t.Run("good answer passes unchanged", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"alive_ping_url":"`+good(srv, "/ping/a")+`","backup_ping_url":"`+good(srv, "/ping/b")+`","checks":{"updates":"`+good(srv, "/ping/u")+`"}}`)
		}))
		defer srv.Close()
		cfg, err := FetchCentralizedConfig(context.Background(), srv.Client(), srv.URL, "1", "s", false)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.AliveURL != good(srv, "/ping/a") || cfg.BackupURL != good(srv, "/ping/b") || cfg.Checks["updates"] != good(srv, "/ping/u") {
			t.Fatalf("cfg = %+v", cfg)
		}
	})

	for name, body := range map[string]string{
		"alive over http":          `{"alive_ping_url":"http://x/ping/a","backup_ping_url":"https://x/ping/b"}`,
		"backup on a foreign host": `{"alive_ping_url":"https://x/ping/a","backup_ping_url":"https://evil.example/ping/b"}`,
		"alive with user info":     `{"alive_ping_url":"https://u:p@x/ping/a","backup_ping_url":"https://x/ping/b"}`,
		"backup empty":             `{"alive_ping_url":"https://x/ping/a","backup_ping_url":""}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := answerWith(t, body)
			// The URLs above name "x": make them the server's own host so only the
			// defect under test can refuse them.
			srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, strings.NewReplacer("://x/", "://"+host(srv)+"/", "@x/", "@"+host(srv)+"/").Replace(body))
			})
			cfg, err := FetchCentralizedConfig(context.Background(), srv.Client(), srv.URL, "1", "s", false)
			if err == nil || !strings.Contains(err.Error(), "incomplete response") {
				t.Fatalf("err = %v, want the incomplete answer; cfg=%+v", err, cfg)
			}
			if cfg.AliveURL != "" || cfg.BackupURL != "" {
				t.Fatalf("a refused answer left URLs behind: %+v", cfg)
			}
		})
	}

	t.Run("a bad check is dropped and the rest stays", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"alive_ping_url":"`+good(srv, "/ping/a")+`","backup_ping_url":"`+good(srv, "/ping/b")+`","checks":{"updates":"`+good(srv, "/ping/u")+`","notify-email":"http://evil.example/ping/e","notify-gotify":"https://evil.example/ping/g"}}`)
		}))
		defer srv.Close()
		cfg, err := FetchCentralizedConfig(context.Background(), srv.Client(), srv.URL, "1", "s", false)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Checks) != 1 || cfg.Checks["updates"] == "" {
			t.Fatalf("checks = %v, want only updates", cfg.Checks)
		}
	})
}

// The centralized ping client carries a log tail: a redirect to another host is not
// followed, a redirect inside the same host still is.
func TestCentralizedPingClientDoesNotLeaveTheHost(t *testing.T) {
	var elsewhere, same int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere++ }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ping/away":
			http.Redirect(w, r, target.URL+"/ping/x", http.StatusTemporaryRedirect)
		case "/ping/near":
			http.Redirect(w, r, "/ping/final", http.StatusTemporaryRedirect)
		default:
			same++
		}
	}))
	defer origin.Close()

	r := NewReporter(Config{Client: CentralizedPingClient(), AliveURL: origin.URL + "/ping/away"})
	if err := r.Heartbeat(context.Background()); err == nil && elsewhere > 0 {
		t.Fatalf("the redirect to another host was followed (hits=%d)", elsewhere)
	}
	if elsewhere != 0 {
		t.Fatalf("another host was reached %d times", elsewhere)
	}
	r2 := NewReporter(Config{Client: CentralizedPingClient(), AliveURL: origin.URL + "/ping/near"})
	if err := r2.Heartbeat(context.Background()); err != nil || same != 1 {
		t.Fatalf("same-host redirect: err=%v hits=%d", err, same)
	}
}

func TestCentralizedPingClientRefusesHTTPSToHTTP(t *testing.T) {
	var hits int
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Same host name and port as the redirect target is impossible, so point at the
		// plain server by the same address: the host check passes only if hosts are equal.
		http.Redirect(w, r, "http://"+r.Host+"/ping/x", http.StatusTemporaryRedirect)
	}))
	defer secure.Close()
	client := CentralizedPingClient()
	client.Transport = secure.Client().Transport
	r := NewReporter(Config{Client: client, AliveURL: secure.URL + "/ping/a"})
	_ = r.Heartbeat(context.Background())
	if hits != 0 {
		t.Fatalf("plain target reached %d times", hits)
	}
	// The guard itself, for a redirect on the same host.
	via := []*http.Request{{URL: mustParse(t, "https://hc.example/ping/a")}}
	if err := client.CheckRedirect(&http.Request{URL: mustParse(t, "http://hc.example/ping/a")}, via); err == nil {
		t.Fatal("https to http on the same host was allowed")
	}
	if err := client.CheckRedirect(&http.Request{URL: mustParse(t, "https://hc.example/ping/b")}, via); err != nil {
		t.Fatalf("same-host https redirect refused: %v", err)
	}
}

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
