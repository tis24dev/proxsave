package health

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/serverbot"
)

// fetchTimeout bounds the centralized-config GET; the daemon retries with backoff.
const fetchTimeout = 5 * time.Second

var (
	// ErrHCAuth: the per-server secret was rejected (missing/stale). Definitive:
	// re-fetch will keep failing until the secret is re-provisioned.
	ErrHCAuth = errors.New("healthcheck config: auth rejected")
	// ErrHCUnknown: the server does not know this server_id (not registered).
	ErrHCUnknown = errors.New("healthcheck config: server unknown")
	// ErrHCNotReady: provisioning has not completed yet; retry later.
	ErrHCNotReady = errors.New("healthcheck config: provisioning not ready")
	// ErrHCDisabled: healthcheck provisioning is turned off on the server.
	ErrHCDisabled = errors.New("healthcheck config: disabled on server")
	// ErrHCParked: the server purged this host's row (its unused account was parked,
	// design 11.2). Definitive like ErrHCAuth: the stale relay secret must be cleared
	// so the next run re-provisions and the returning host is re-admitted.
	ErrHCParked = errors.New("healthcheck config: server parked")
)

// CentralizedConfig is the proxsave_server's answer for a client's two ping URLs.
// LoginURL is a fresh single-use portal magic-link, populated only when the caller
// requested it (includeLogin) AND the server minted one; otherwise it stays "".
type CentralizedConfig struct {
	Mode        string `json:"mode"`
	AliveURL    string `json:"alive_ping_url"`
	BackupURL   string `json:"backup_ping_url"`
	ProjectCode string `json:"project_code"`
	LoginURL    string `json:"login_url"`
	// NotifyPolicy is the relay's ack of a contract-1 poll (FetchCentralizedConfigPoll);
	// nil on a legacy poll or an older relay.
	NotifyPolicy *NotifyPolicyAck `json:"notify_policy,omitempty"`
	// Schedule is the relay's ack of the backup schedule frequency a poll sent
	// (FetchCentralizedConfigPoll); nil when the poll sent none or the relay never stored one.
	Schedule *ScheduleAck `json:"schedule,omitempty"`
	// PortalURL and PortalLogin are the state-INDEPENDENT portal facts: the plain
	// sign-in page and the identity that signs in there. The server derives both from
	// its own constants (no provisioning round-trip), so they ride every answer for a
	// provisioned host, including the daemon's plain poll. They are what replaces the
	// magic-link on screen once the operator has a password of their own. PortalLogin
	// is an EMAIL, not a URL: the portal authenticates by email address.
	PortalURL   string `json:"portal_url"`
	PortalLogin string `json:"portal_login"`
	// PasswordSet is the server's authoritative "the operator has set their own portal
	// password" answer. A POINTER so absent (the server could not confirm it: mint
	// failed, or this was a plain poll) is distinguishable from an explicit false. Never
	// infer it from an empty LoginURL: a failed mint looks identical and would tell a
	// password-less operator to sign in with a password they never chose.
	PasswordSet *bool `json:"password_set"`
	// LoginKind is LoginKindPortal when LoginURL is the portal's plain sign-in page rather than a
	// single-use magic-link: the relay sends it for a project the operator owns (an initial
	// email applied, or a project moved to an account of theirs). "" for a magic-link or an
	// older relay.
	LoginKind string `json:"login_kind,omitempty"`
	// AccountInitialEmail is the relay's answer to HEALTHCHECK_ACCOUNT_INITIAL_EMAIL on a poll
	// that sent it; nil otherwise or from an older relay.
	AccountInitialEmail *AccountInitialEmailAck `json:"account_initial_email,omitempty"`
	// Checks carries additive, OPTIONAL per-sensor ping URLs beyond the two frozen
	// alive/backup keys (Fase 1: {"updates":"<ping-url>"}). An old server omits it; the
	// completeness check below still requires only alive+backup, so a new client against
	// an old server simply resolves no updates URL. Omitted when empty.
	Checks map[string]string `json:"checks,omitempty"`
}

// Check-name vocabulary, shared by the Reporter url map, the Status.Records-derived
// sensor names, and the CentralizedConfig.Checks wire keys. The rule is: the wire/client
// key is the server hc slug with the leading "proxsave-" stripped once. alive/backup ride
// the FROZEN top-level alive_ping_url/backup_ping_url wire fields, NOT the Checks map, so
// their keys are internal-only (the url map and Has*URL accessors). updates + notify-<ch>
// travel inside Checks.
const (
	CheckKeyAlive        = "alive"
	CheckKeyBackup       = "backup"
	CheckKeyUpdates      = "updates"
	CheckKeyNotifyPrefix = "notify-" // per-notification-channel check key prefix (notify-email, ...)
	SensorProxsavePrefix = "proxsave-"
)

// CheckKeyNotify returns the Checks/url-map key for a notification channel (lowercased),
// e.g. CheckKeyNotify("email") == "notify-email". The server hc slug is
// SensorProxsavePrefix+CheckKeyNotify(ch) = "proxsave-notify-email".
func CheckKeyNotify(channel string) string {
	return CheckKeyNotifyPrefix + strings.ToLower(strings.TrimSpace(channel))
}

// serverError is the {"error":...} envelope the proxsave_server returns on failure.
type serverError struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// FetchCentralizedConfig asks the proxsave_server for this client's two healthchecks
// ping URLs, reusing the SAME identity the client already uses for /api/notify:
// GET {serverAPIHost}/api/healthcheck/config?server_id=<id> with X-Server-Auth =
// the per-server secret and X-Proxsave-Version. On the server side this lazily
// provisions/self-heals, so a first call after pairing returns ready URLs.
//
// serverAPIHost is the base (e.g. https://bot.proxsave.dev); serverID is the
// client's identity; secret is the raw notify secret (no signing, mirroring the
// existing notify calls). Returns a typed error on the known failure codes so the
// daemon can decide retry vs. give-up. When includeLogin is set, the request asks
// the server (?login=1) to also mint and return a portal magic-link (LoginURL) -
// used by the install-time setup screen; the daemon's poll passes false so it
// never triggers the server-side mint.
func FetchCentralizedConfig(ctx context.Context, client *http.Client, serverAPIHost, serverID, secret string, includeLogin bool) (CentralizedConfig, error) {
	return fetchConfig(ctx, client, serverAPIHost, serverID, secret, includeLogin)
}

func fetchConfig(ctx context.Context, client *http.Client, serverAPIHost, serverID, secret string, includeLogin bool) (CentralizedConfig, error) {
	cfg, _, err := fetchConfigPoll(ctx, client, serverAPIHost, serverID, secret, includeLogin, nil, nil, "", PollLog{})
	return cfg, err
}

// PingURLGate is the gate a server-supplied ping URL passes. It is a seam only so that
// the test suites, whose fixtures serve ping URLs from made-up hosts next to a loopback
// server, can open it; nothing in the program assigns it.
var PingURLGate = serverbot.TrustedPingURL

// PollLog names how a config poll's transport stages are logged in DEBUG
// (serverbot.Request.LogOperation, LogPrefix, LogURLDetail). A nil Logger logs nothing.
type PollLog struct {
	Logger    *logging.Logger
	Operation string
	Prefix    string
	URLDetail string
}

// fetchConfigPoll fetches the config (with extra query parameters, the notify policy contract)
// and also returns the HTTP status of the answer: 0 when
// there was none (the error is then the transport's), the relay's status otherwise, whatever the
// error. With plog.Logger an answer other than 200 adds an excerpt of its body, secret masked.
func fetchConfigPoll(ctx context.Context, client *http.Client, serverAPIHost, serverID, secret string, includeLogin bool, channels []string, extra url.Values, initialEmail string, plog PollLog) (CentralizedConfig, int, error) {
	q := url.Values{"server_id": {serverID}}
	maps.Copy(q, extra)
	if includeLogin {
		q.Set("login", "1")
	}
	// A non-nil channels slice is the daemon's authoritative set; an empty one means "all
	// notify channels disabled" and is sent as the explicit "none" sentinel (never an empty
	// value, which a proxy could drop and silently turn into "leave alone").
	if channels != nil {
		v := strings.Join(channels, ",")
		v = cmp.Or(v, "none")
		q.Set("channels", v)
	}
	// Transport + auth (host normalize, X-Server-Auth, X-Proxsave-Version, timeout,
	// bounded read, error redaction) is the shared serverbot brick; the endpoint
	// vocabulary below (status map + typed errors + completeness check) stays here.
	resp, err := serverbot.New(serverAPIHost, client, plog.Logger).Do(ctx, serverbot.Request{
		Method:   http.MethodGet,
		Path:     "/api/healthcheck/config",
		Query:    q,
		Secret:   secret,
		Timeout:  fetchTimeout,
		MaxBytes: 8192,
		// The address travels in a header and never in LogURLDetail: never logged.
		AccountInitialEmail: initialEmail,
		LogOperation:        plog.Operation,
		LogPrefix:           plog.Prefix,
		LogURLDetail:        plog.URLDetail,
	})
	if err != nil {
		// Transport failure (build/dial/read), already URL-stripped + secret-masked by
		// serverbot. Note: unlike the pre-serverbot code (which swallowed a body-read
		// error and still returned the typed sentinel), a body-read failure now surfaces
		// as this transport error -> the caller retries instead of treating it as
		// definitive. Benign: the affected 4xx/503 bodies are tiny, so the window (status
		// received but body transfer broken) is vanishingly small, and retry is the safer
		// degradation.
		return CentralizedConfig{}, 0, err
	}
	if resp.Status != http.StatusOK && plog.Logger != nil {
		msg := fmt.Sprintf("response body=%q", logging.RedactSecrets(resp.Snippet(200), secret))
		if plog.Prefix != "" {
			msg = plog.Prefix + " " + msg
		}
		logging.DebugStep(plog.Logger, plog.Operation, "%s", msg)
	}

	switch {
	case resp.Status == http.StatusOK:
		var cfg CentralizedConfig
		if err := resp.JSON(&cfg); err != nil {
			return CentralizedConfig{}, resp.Status, fmt.Errorf("healthcheck config: bad JSON: %w", err)
		}
		// The ping URLs come from a lower-trust peer and are POSTed to by the daemon as root:
		// only https URLs without user info on the monitor's registrable domain are kept. A
		// refused alive or backup URL makes the answer incomplete, as a missing one does; a
		// refused check is dropped.
		cfg.AliveURL = PingURLGate(cfg.AliveURL, serverAPIHost)
		cfg.BackupURL = PingURLGate(cfg.BackupURL, serverAPIHost)
		for name, u := range cfg.Checks {
			if trusted := PingURLGate(u, serverAPIHost); trusted != "" {
				cfg.Checks[name] = trusted
				continue
			}
			delete(cfg.Checks, name)
			if plog.Logger != nil {
				logging.DebugStep(plog.Logger, plog.Operation, "ping URL of check %q refused: not https, has user info, or is outside the monitor domain", name)
			}
		}
		if len(cfg.Checks) == 0 {
			cfg.Checks = nil
		}
		if cfg.AliveURL == "" || cfg.BackupURL == "" {
			if plog.Logger != nil {
				logging.DebugStep(plog.Logger, plog.Operation, "alive or backup ping URL missing or refused (not https, has user info, or outside the monitor domain)")
			}
			return CentralizedConfig{}, resp.Status, fmt.Errorf("healthcheck config: incomplete response")
		}
		return cfg, resp.Status, nil
	case serverbot.AuthRejected(resp.Status):
		return CentralizedConfig{}, resp.Status, ErrHCAuth
	case resp.Status == http.StatusNotFound:
		return CentralizedConfig{}, resp.Status, ErrHCUnknown
	case resp.Status == http.StatusGone:
		// 410 SERVER_PARKED: the row was purged but this host still holds the old
		// token. Treat like a definitive auth rejection so the daemon clears the
		// stale secret and re-provisions (which re-admits the returning host).
		return CentralizedConfig{}, resp.Status, ErrHCParked
	case resp.Status == http.StatusServiceUnavailable:
		// The server returns HC_DISABLED (feature off) or HC_NOT_READY (provisioning
		// not done yet). Distinguish so the daemon logs the right thing.
		var e serverError
		_ = resp.JSON(&e)
		if e.Error == "HC_DISABLED" {
			return CentralizedConfig{}, resp.Status, ErrHCDisabled
		}
		return CentralizedConfig{}, resp.Status, ErrHCNotReady
	default:
		return CentralizedConfig{}, resp.Status, fmt.Errorf("healthcheck config: HTTP %d", resp.Status)
	}
}

// LoginKindPortal is CentralizedConfig.LoginKind for a login URL that is the portal's sign-in page.
const LoginKindPortal = "portal"

// AccountInitialEmailAck is the relay's answer about HEALTHCHECK_ACCOUNT_INITIAL_EMAIL (issue 347):
// State is "pending" (a confirmation mail is out, or none could go yet), "applied" (the address
// now signs in to the portal; the variable is not needed any more) or "rejected", with Reason
// "invalid", "reserved" or "unconfirmed". A pending answer may carry Reason "limit".
type AccountInitialEmailAck struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// Final reports whether the relay will answer the same for this address from now on: the daemon
// then stops sending it.
func (a *AccountInitialEmailAck) Final() bool {
	return a != nil && (a.State == "applied" || a.State == "rejected")
}
