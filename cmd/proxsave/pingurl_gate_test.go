package main

import "github.com/tis24dev/proxsave/internal/health"

// The daemon fixtures serve ping URLs from made-up hosts next to a loopback bot server,
// so this suite runs with the trust gate open. The gate itself is tested in
// internal/health and internal/serverbot.
func init() {
	health.PingURLGate = func(raw, _ string) string { return raw }
}
