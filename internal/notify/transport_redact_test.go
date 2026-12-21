package notify

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

func webhookForURL(t *testing.T, rawURL string) (*WebhookNotifier, config.WebhookEndpoint, *bytes.Buffer) {
	t.Helper()
	cfg := config.WebhookConfig{
		Enabled: true, DefaultFormat: "generic", Timeout: 5, MaxRetries: 0, RetryDelay: 1,
		Endpoints: []config.WebhookEndpoint{{
			Name: "ops", URL: rawURL, Format: "generic", Method: "POST",
			Auth: config.WebhookAuth{Type: "none"},
		}},
	}
	var out bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&out)
	n, err := NewWebhookNotifier(&cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	return n, cfg.Endpoints[0], &out
}

// The transport error carries the request URL as net/http re-serialized it (scheme
// lower-cased, password hidden), so a mask keyed on the configured text missed it and a
// path token reached the WARNING and the returned error.
func TestWebhookTransportErrorNeverCarriesTheURL(t *testing.T) {
	for _, raw := range []string{
		"HTTP://127.0.0.1:1/api/webhooks/123/PathTokenValue999",
		"http://user:Passw0rdValue1@127.0.0.1:1/api/webhooks/123/PathTokenValue999?k=QueryValue777",
	} {
		n, ep, out := webhookForURL(t, raw)
		err := n.sendToEndpoint(context.Background(), ep, createTestNotificationData())
		if err == nil {
			t.Fatalf("%s: nil error", raw)
		}
		for _, leak := range []string{"PathTokenValue999", "QueryValue777", "Passw0rdValue1", "/api/webhooks"} {
			if strings.Contains(out.String(), leak) || strings.Contains(err.Error(), leak) {
				t.Errorf("%s: %q leaked\nlog: %s\nerr: %v", raw, leak, out.String(), err)
			}
		}
	}
}

func TestGotifyTransportErrorNeverCarriesTheURL(t *testing.T) {
	var out bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&out)
	g, err := NewGotifyNotifier(GotifyConfig{Enabled: true, ServerURL: "HTTP://127.0.0.1:1/sub/PathTokenValue999", Token: "GotifyToken12345"}, logger)
	if err != nil {
		t.Fatal(err)
	}
	res, err := g.Send(context.Background(), createTestNotificationData())
	if err != nil {
		t.Fatal(err)
	}
	if res.Success || res.Error == nil {
		t.Fatalf("expected a failure: %+v", res)
	}
	for _, leak := range []string{"PathTokenValue999", "GotifyToken12345", "/sub/"} {
		if strings.Contains(out.String(), leak) || strings.Contains(res.Error.Error(), leak) {
			t.Errorf("%q leaked\nlog: %s\nerr: %v", leak, out.String(), res.Error)
		}
	}
}

func TestWebhookRefusesRedirectFromHTTPSToHTTP(t *testing.T) {
	var hits int
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer secure.Close()
	n, ep, out := webhookForURL(t, secure.URL+"/hook/PathTokenValue999")
	n.client.Transport = secure.Client().Transport
	err := n.sendToEndpoint(context.Background(), ep, createTestNotificationData())
	if err == nil || hits != 0 {
		t.Fatalf("err=%v hits=%d, want a refused redirect and no request to the http target", err, hits)
	}
	if strings.Contains(out.String(), "PathTokenValue999") || strings.Contains(err.Error(), "PathTokenValue999") {
		t.Fatalf("token leaked: %v / %s", err, out.String())
	}
}

func TestWebhookRefusesRedirectToAnotherHostWithUserInfo(t *testing.T) {
	var hits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	// "localhost" and "127.0.0.1" are two hosts for the redirect rule.
	raw := "http://user:Passw0rdValue1@localhost:" + strings.Split(origin.URL, ":")[2]
	n, ep, _ := webhookForURL(t, raw)
	err := n.sendToEndpoint(context.Background(), ep, createTestNotificationData())
	if err == nil || hits != 0 {
		t.Fatalf("err=%v hits=%d, want a refused redirect", err, hits)
	}
}

// What works today keeps working: a redirect to the same host, and an https one that
// stays on https.
func TestWebhookStillFollowsHonestRedirects(t *testing.T) {
	var hits int
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new", http.StatusTemporaryRedirect)
			return
		}
		hits++
	}))
	defer origin.Close()
	n, ep, _ := webhookForURL(t, origin.URL+"/old")
	if err := n.sendToEndpoint(context.Background(), ep, createTestNotificationData()); err != nil || hits != 1 {
		t.Fatalf("err=%v hits=%d", err, hits)
	}

	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new", http.StatusPermanentRedirect)
			return
		}
		hits++
	}))
	defer secure.Close()
	n2, ep2, _ := webhookForURL(t, secure.URL+"/old")
	n2.client.Transport = secure.Client().Transport
	n2.client.Timeout = 5 * time.Second
	if err := n2.sendToEndpoint(context.Background(), ep2, createTestNotificationData()); err != nil || hits != 2 {
		t.Fatalf("https: err=%v hits=%d", err, hits)
	}
}

func TestGotifyRefusesRedirectToAnotherHostWithUserInfo(t *testing.T) {
	var hits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	var out bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&out)
	g, err := NewGotifyNotifier(GotifyConfig{Enabled: true, ServerURL: "http://user:Passw0rdValue1@localhost:" + strings.Split(origin.URL, ":")[2], Token: "GotifyToken12345"}, logger)
	if err != nil {
		t.Fatal(err)
	}
	res, err := g.Send(context.Background(), createTestNotificationData())
	if err != nil {
		t.Fatal(err)
	}
	if res.Success || hits != 0 {
		t.Fatalf("success=%v hits=%d, want a refused redirect", res.Success, hits)
	}
}

func TestWebhookInvalidURLErrorDoesNotCarryTheURL(t *testing.T) {
	n, ep, out := webhookForURL(t, "http://%zz/hook/PathTokenValue999")
	err := n.sendToEndpoint(context.Background(), ep, createTestNotificationData())
	if err == nil {
		t.Fatal("nil error")
	}
	if strings.Contains(out.String(), "PathTokenValue999") || strings.Contains(err.Error(), "PathTokenValue999") {
		t.Fatalf("token leaked: %v / %s", err, out.String())
	}
}
