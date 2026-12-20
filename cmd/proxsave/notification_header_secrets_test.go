package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

// A custom webhook header holds a credential whatever it is called: its whole value and
// each word of it are masked out of every log line.
func TestRegisterNotificationSecretsCoversCustomHeaderValues(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), "backup.env")
	content := "WEBHOOK_ENABLED=true\nWEBHOOK_ENDPOINTS=ops\nWEBHOOK_OPS_URL=https://hooks.example.invalid/x\n" +
		"WEBHOOK_OPS_HEADERS=Cookie:session=CookieValue123456,X-Auth:Bearer BearerTokenValue99\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfigWithBaseDir(envPath, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&out)
	registerNotificationSecrets(logger, cfg)
	logger.Info("cookie=%s token=%s", "session=CookieValue123456", "BearerTokenValue99")
	got := out.String()
	for _, leak := range []string{"CookieValue123456", "BearerTokenValue99"} {
		if strings.Contains(got, leak) {
			t.Fatalf("%q leaked: %s", leak, got)
		}
	}
}

// The credential of a chat webhook is often a path segment, a query value or the user
// info of its URL: each is registered whole, so no log line shows it however the URL is
// written in an error.
func TestRegisterNotificationSecretsCoversURLComponents(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), "backup.env")
	content := "WEBHOOK_ENABLED=true\nWEBHOOK_ENDPOINTS=ops\n" +
		"WEBHOOK_OPS_URL=https://someuser:UrlPassw0rd99@hooks.example.invalid/api/webhooks/123/PathTokenSegment987?token=QueryValue12345\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfigWithBaseDir(envPath, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&out)
	registerNotificationSecrets(logger, cfg)
	logger.Info("a %s b %s c %s d %s", "/api/webhooks/123/PathTokenSegment987", "QueryValue12345", "UrlPassw0rd99", "someuser")
	got := out.String()
	for _, leak := range []string{"PathTokenSegment987", "QueryValue12345", "UrlPassw0rd99", "someuser"} {
		if strings.Contains(got, leak) {
			t.Fatalf("%q leaked: %s", leak, got)
		}
	}
}

// Only the whole value and what follows a known auth scheme are secrets: a generic word of
// a value ("Bearer", "production") stays readable in every other log line.
func TestRegisterNotificationSecretsKeepsGenericWordsReadable(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), "backup.env")
	content := "WEBHOOK_ENABLED=true\nWEBHOOK_ENDPOINTS=ops\nWEBHOOK_OPS_URL=https://hooks.example.invalid/x\n" +
		"WEBHOOK_OPS_HEADERS=X-Auth:bearer BearerTokenValue99,X-Env:deploy production now,X-Basic:Basic dXNlcjpwYXNzd29yZA==\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfigWithBaseDir(envPath, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	logger := logging.New(types.LogLevelInfo, false)
	logger.SetOutput(&out)
	registerNotificationSecrets(logger, cfg)
	logger.Info("scheme Bearer and Basic in production, whole bearer BearerTokenValue99 and dXNlcjpwYXNzd29yZA== and deploy production now")
	got := out.String()
	for _, leak := range []string{"BearerTokenValue99", "dXNlcjpwYXNzd29yZA==", "deploy production now"} {
		if strings.Contains(got, leak) {
			t.Fatalf("%q leaked: %s", leak, got)
		}
	}
	if !strings.Contains(got, "scheme Bearer and Basic in production") {
		t.Fatalf("generic words were masked: %s", got)
	}
}
