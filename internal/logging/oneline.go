package logging

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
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
	// A lone byte above 0x7f would be read as a C1 control that swallows what follows.
	s = strings.ToValidUTF8(s, "\uFFFD")
	// SanitizeText keeps LF and tab; CR is a control and would vanish, so turn the
	// breaks into LF first.
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = components.SanitizeText(stripEscapeSequences(s))
	if !strings.Contains(s, "\n") {
		return s
	}
	var b strings.Builder
	for p := range strings.SplitSeq(s, "\n") {
		if p == "" {
			continue
		}
		if b.Len() > 0 {
			// A line feed right after a colon ("output:\nline") reads "output: line".
			if strings.HasSuffix(b.String(), ":") {
				b.WriteByte(' ')
			} else {
				b.WriteString(lineJoin)
			}
		}
		b.WriteString(p)
	}
	return b.String()
}

// stripEscapeSequences removes the escape sequences of s like ansi.Strip, except that an
// OSC/DCS/SOS/PM/APC string that is never terminated loses only its introducer: the rest
// of the text is the program's own words and a lost reason is worse than a stray "0;".
func stripEscapeSequences(s string) string {
	if !strings.ContainsRune(s, 0x1b) {
		return s
	}
	var b strings.Builder
	var state byte
	for len(s) > 0 {
		seq, width, n, newState := ansi.DecodeSequence(s, state, nil)
		switch {
		case width > 0:
			b.WriteString(seq)
		case isStringIntroducer(seq) && n == len(s) && !stringTerminated(seq):
			// Unterminated: skip the two-byte introducer, keep the rest as text.
			b.WriteString(seq[2:])
		case strings.HasPrefix(seq, "\x1b"):
			// A complete escape sequence: dropped.
		default:
			b.WriteString(seq)
		}
		s = s[n:]
		state = newState
	}
	return b.String()
}

func isStringIntroducer(seq string) bool {
	return len(seq) >= 2 && seq[0] == 0x1b && strings.IndexByte("]PX^_", seq[1]) >= 0
}

func stringTerminated(seq string) bool {
	return strings.HasSuffix(seq, "\x07") || strings.HasSuffix(seq, "\x1b\\") || strings.HasSuffix(seq, "\u009c")
}
