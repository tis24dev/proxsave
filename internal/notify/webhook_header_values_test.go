package notify

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tis24dev/proxsave/internal/config"
	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/types"
)

// A custom header carries a credential whatever its name (Cookie, X-Password, ...): the
// DEBUG lines name the header and never print its value, not even a prefix of it.
func TestWebhookDebugLinesNeverPrintCustomHeaderValues(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	headers := map[string]string{
		"Cookie":         "session=CookieValue123456",
		"X-Password":     "PlainPassw0rdValue",
		"X-Custom-Token": "TokenValueLongEnough99",
		"X-Short":        "abc",
	}
	cfg := config.WebhookConfig{
		Enabled: true, DefaultFormat: "generic", Timeout: 30, MaxRetries: 0, RetryDelay: 1,
		Endpoints: []config.WebhookEndpoint{{
			Name: "ops", URL: server.URL, Format: "generic", Method: "POST",
			Headers: headers, Auth: config.WebhookAuth{Type: "none"},
		}},
	}
	var out bytes.Buffer
	logger := logging.New(types.LogLevelDebug, false)
	logger.SetOutput(&out)
	notifier, err := NewWebhookNotifier(&cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	if err := notifier.sendToEndpoint(context.Background(), cfg.Endpoints[0], createTestNotificationData()); err != nil {
		t.Fatalf("send: %v", err)
	}
	log := out.String()
	for name, value := range headers {
		if !strings.Contains(log, name) {
			t.Errorf("header name %q is not in the DEBUG lines", name)
		}
		for _, leak := range []string{value, value[:min(4, len(value))] + "***"} {
			if strings.Contains(log, leak) {
				t.Errorf("value of %s leaks as %q:\n%s", name, leak, log)
			}
		}
	}
	if !strings.Contains(log, "Content-Type") {
		t.Errorf("the final header list lost the non-custom headers:\n%s", log)
	}
}
