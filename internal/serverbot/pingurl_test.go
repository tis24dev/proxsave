package serverbot

import "testing"

func TestTrustedPingURL(t *testing.T) {
	const host = "https://bot.proxsave.dev"
	for _, tc := range []struct {
		name, raw, want string
	}{
		{"monitor host", "https://hc.proxsave.dev/ping/abc", "https://hc.proxsave.dev/ping/abc"},
		{"same host", "https://bot.proxsave.dev/ping/abc", "https://bot.proxsave.dev/ping/abc"},
		{"surrounding space", "  https://hc.proxsave.dev/ping/abc ", "https://hc.proxsave.dev/ping/abc"},
		{"plain http", "http://hc.proxsave.dev/ping/abc", ""},
		{"user info", "https://u:p@hc.proxsave.dev/ping/abc", ""},
		{"user info trick", "https://hc.proxsave.dev@evil.example/ping/abc", ""},
		{"foreign domain", "https://evil.example/ping/abc", ""},
		{"look-alike suffix", "https://hc.proxsave.dev.evil.example/ping/abc", ""},
		{"look-alike prefix", "https://evilproxsave.dev/ping/abc", ""},
		{"loopback", "https://127.0.0.1/ping/abc", ""},
		{"upper-case scheme", "HTTPS://hc.proxsave.dev/ping/abc", ""},
		{"control byte", "https://hc.proxsave.dev/ping/a\x1bbc", ""},
		{"inner space", "https://hc.proxsave.dev/ping /abc", ""},
		{"no scheme", "hc.proxsave.dev/ping/abc", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := TrustedPingURL(tc.raw, host); got != tc.want {
				t.Errorf("TrustedPingURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
