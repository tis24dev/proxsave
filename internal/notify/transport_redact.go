package notify

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tis24dev/proxsave/internal/logging"
)

// redactTransportError renders a failed round-trip for a log line or a returned error:
// the *url.Error URL is dropped (net/http re-serializes it, so a mask keyed on the
// configured text misses it, and a webhook path or a query value is the credential),
// then the known secrets are masked out of what remains.
func redactTransportError(err error, secrets ...string) string {
	return logging.RedactSecrets(logging.RedactURLError(err).Error(), secrets...)
}

// maxNotifyRedirects is net/http's own limit on a redirect chain.
const maxNotifyRedirects = 10

// guardNotifyRedirect is the CheckRedirect of the senders whose URL carries the
// credential. It refuses a hop from https to http, which would send the request, and
// the credential the next hop may repeat, in clear, and a hop to another host when the
// URL the operator configured has user info. Every other redirect is followed as before.
func guardNotifyRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxNotifyRedirects {
		return fmt.Errorf("stopped after %d redirects", maxNotifyRedirects)
	}
	prev := via[len(via)-1]
	if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return errors.New("redirect from https to http refused")
	}
	if first := via[0]; first.URL.User != nil && !strings.EqualFold(first.URL.Hostname(), req.URL.Hostname()) {
		return errors.New("redirect to another host refused: the URL has credentials")
	}
	return nil
}
