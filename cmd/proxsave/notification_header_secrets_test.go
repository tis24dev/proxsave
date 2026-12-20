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
		"WEBHOOK_OPS_URL=https://someuser:UrlPassw0rd99@hooks.example.invalid/api/webhooks/123/PathTokenSegment987?token=QueryValue123456\n"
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
	logger.Info("a %s b %s c %s", "/api/webhooks/123/PathTokenSegment987", "QueryValue123456", "UrlPassw0rd99")
	got := out.String()
	for _, leak := range []string{"PathTokenSegment987", "QueryValue123456", "UrlPassw0rd99"} {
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
	for _, leak := range []string{"BearerTokenValue99", "dXNlcjpwYXNzd29yZA=="} {
		if strings.Contains(got, leak) {
			t.Fatalf("%q leaked: %s", leak, got)
		}
	}
	if !strings.Contains(got, "scheme Bearer and Basic in production") {
		t.Fatalf("generic words were masked: %s", got)
	}
}

// Only what looks like a credential becomes a log secret: ordinary paths, query values,
// user names and header values stay readable in every other line, while the token of a
// Slack, Discord, Teams, Telegram or Gotify shaped URL is masked.
func TestRegisterNotificationSecretsOnlyCredentialLookingParts(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), "backup.env")
	content := "WEBHOOK_ENABLED=true\nWEBHOOK_ENDPOINTS=plain,slack,discord,teams,tele\n" +
		"WEBHOOK_PLAIN_URL=https://nas.lan/backup?target=storage\n" +
		"WEBHOOK_PLAIN_HEADERS=X-App:ProxSave,X-Env:production\n" +
		"WEBHOOK_SLACK_URL=https://hooks.slack.com/services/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i\n" +
		"WEBHOOK_DISCORD_URL=https://discord.com/api/webhooks/123456789012345678/DiscordTokenAbc123Def456Ghi789Jkl012Mno345\n" +
		"WEBHOOK_TEAMS_URL=https://example.webhook.office.com/webhookb2/aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb@cccccccc-4444-5555-6666-dddddddddddd/IncomingWebhook/TeamsToken0123456789abcdef/eeeeeeee-7777-8888-9999-ffffffffffff\n" +
		"WEBHOOK_TELE_URL=https://api.telegram.org/bot123456789:AAEhBP0av18F-teleTokenValue_abc/sendMessage\n" +
		"GOTIFY_SERVER_URL=https://gotify.lan/message?token=GotifyQueryTok123456789\n"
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
	logger.Info("ordinary: /opt/proxsave/backup/pve1 Local storage ProxSave production nas.lan")
	logger.Info("tokens: SlackTokenAbc123Def456Ghi DiscordTokenAbc123Def456Ghi789Jkl012Mno345 TeamsToken0123456789abcdef bot123456789:AAEhBP0av18F-teleTokenValue_abc GotifyQueryTok123456789")
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if !strings.HasSuffix(lines[0], "ordinary: /opt/proxsave/backup/pve1 Local storage ProxSave production nas.lan") {
		t.Fatalf("ordinary words were masked: %s", lines[0])
	}
	for _, leak := range []string{"SlackTokenAbc123", "DiscordTokenAbc123", "TeamsToken0123456789", "teleTokenValue", "GotifyQueryTok"} {
		if strings.Contains(lines[1], leak) {
			t.Fatalf("%q leaked: %s", leak, lines[1])
		}
	}
}

func TestLooksLikeCredential(t *testing.T) {
	for v, want := range map[string]bool{
		"": false, "backup": false, "storage": false, "ProxSave": false, "production": false,
		"abcdefghijklmnopq": false, "12345678901234567": false, "abc123": false,
		"Ab1Cd2Ef3Gh4Ij5": true, "Ab1Cd2Ef3Gh4Ij": false, "abcdefgh12345678": true, "SlackTokenAbc123Def456": true,
	} {
		if got := looksLikeCredential(v); got != want {
			t.Errorf("looksLikeCredential(%q) = %v, want %v", v, got, want)
		}
	}
}
