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
