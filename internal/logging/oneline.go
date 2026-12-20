package logging

import (
	"strings"

	"github.com/tis24dev/proxsave/internal/ui/components"
)

// lineJoin replaces a line break inside one record.
const lineJoin = " | "

// oneLineRecord makes a message safe to be exactly one physical line of a log or a
// terminal: ANSI/OSC/DCS sequences, C0/C1 controls, DEL and Unicode format runes are
// removed (tab stays), and every CR LF, LF or CR becomes " | ". Leading and trailing
// breaks are dropped and a run of breaks counts once, so a blank line is never doubled.
// Values that reach a message from a share, a remote or a peer can then change the text
// of their own record but never split it or paint the operator's terminal.
func oneLineRecord(s string) string {
	if s == "" {
		return s
	}
	clean := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 && c != '\t' || c >= 0x7f {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	// SanitizeText keeps LF and tab; CR is a control and would vanish, so turn the
	// breaks into LF first.
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = components.SanitizeText(s)
	if !strings.Contains(s, "\n") {
		return s
	}
	parts := strings.Split(s, "\n")
	kept := parts[:0]
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, lineJoin)
}
