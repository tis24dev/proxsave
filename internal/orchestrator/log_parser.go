package orchestrator

import (
	"bufio"
	"cmp"
	"errors"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/tis24dev/proxsave/internal/logging"
	"github.com/tis24dev/proxsave/internal/notify"
	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/ui/theme"
)

// notifyErrorToken is the level token the notify-scoped logger writes for a
// notification/communication failure. Single-sourced from logging.NotifyErrorLabel
// (the emitter) so the parser can never drift from it; a change to the value there
// propagates here at compile time. A NOTIFY-ERR line displays as an error but is
// counted separately (warning-weight) for the run status.
const notifyErrorToken = logging.NotifyErrorLabel

// ParseLogCounts parses a log file and returns error/warning/notify counts and
// categorized issues. This is used both during backup completion and notification
// generation. notifyCount tallies NOTIFY-ERR lines (notification/communication
// failures) which display as errors but are warning-weight for the run status.
func ParseLogCounts(logPath string, categoryLimit int) (categories []notify.LogCategory, errorCount, warningCount, notifyCount int) {
	if strings.TrimSpace(logPath) == "" {
		return nil, 0, 0, 0
	}

	file, err := safefs.OpenFileUnderRoot(logPath, os.O_RDONLY, 0)
	if err != nil {
		return nil, 0, 0, 0
	}
	defer func() { _ = file.Close() }()

	return countLogLines(func(each func(string)) { forEachLogLine(file, each) }, categoryLimit)
}

// errRunLogNotThisRun means the file at the run log path is not the file the logger opened
// for this run: it is gone, no longer a plain file, or another file took its name.
var errRunLogNotThisRun = errors.New("run log is not the file of this run")

// parseRunLogCounts is ParseLogCounts for the log of the run in progress: it counts only
// when the file read is the very file the logger opened (want), so a missing file, a
// symlink or another file under the same name never passes for this run's log.
func parseRunLogCounts(logPath string, want os.FileInfo, categoryLimit int) (categories []notify.LogCategory, errorCount, warningCount, notifyCount int, err error) {
	if want == nil {
		return nil, 0, 0, 0, errRunLogNotThisRun
	}
	if fi, lerr := os.Lstat(logPath); lerr != nil {
		return nil, 0, 0, 0, lerr
	} else if !fi.Mode().IsRegular() {
		return nil, 0, 0, 0, errRunLogNotThisRun
	}
	file, oerr := safefs.OpenFileUnderRoot(logPath, os.O_RDONLY, 0)
	if oerr != nil {
		return nil, 0, 0, 0, oerr
	}
	defer func() { _ = file.Close() }()
	got, serr := file.Stat()
	if serr != nil {
		return nil, 0, 0, 0, serr
	}
	if !os.SameFile(want, got) {
		return nil, 0, 0, 0, errRunLogNotThisRun
	}
	categories, errorCount, warningCount, notifyCount = countLogLines(func(each func(string)) { forEachLogLine(file, each) }, categoryLimit)
	return categories, errorCount, warningCount, notifyCount, nil
}

// countLogLines classifies the lines handed over by lines and tallies the counts and the
// categories; the file parsers and the logger-counter fallback share it.
func countLogLines(lines func(each func(string)), categoryLimit int) (categories []notify.LogCategory, errorCount, warningCount, notifyCount int) {
	categoryMap := make(map[string]*notify.LogCategory)
	errorCount = 0
	warningCount = 0

	lines(func(line string) {
		entryType, message := classifyLogLine(line)
		if entryType == "" || message == "" {
			return
		}

		switch entryType {
		case "error":
			errorCount++
		case "warning":
			warningCount++
		case "notify_error":
			// Notification/communication failure: warning-weight for the run
			// status, but shown as an error in the category list.
			notifyCount++
		}

		label, example := splitCategoryAndExample(message)
		if label == "" {
			return
		}

		// A notify-error displays as ERROR even though it is counted separately.
		categoryType := strings.ToUpper(entryType)
		if entryType == "notify_error" {
			categoryType = "ERROR"
		}

		key := entryType + "::" + label
		if cat, ok := categoryMap[key]; ok {
			cat.Count++
			if cat.Example == "" && example != "" {
				cat.Example = example
			}
		} else {
			categoryMap[key] = &notify.LogCategory{
				Label:   label,
				Type:    categoryType,
				Count:   1,
				Example: example,
			}
		}
	})

	if len(categoryMap) == 0 {
		return nil, errorCount, warningCount, notifyCount
	}

	list := make([]notify.LogCategory, 0, len(categoryMap))
	for _, cat := range categoryMap {
		list = append(list, *cat)
	}

	// Sort by type (ERROR before WARNING), symbol, count (descending), then label
	sortLogCategories(list)

	if categoryLimit > 0 && len(list) > categoryLimit {
		return list[:categoryLimit], errorCount, warningCount, notifyCount
	}
	return list, errorCount, warningCount, notifyCount
}

// sortLogCategories sorts log categories by priority: ERROR before WARNING; within a
// type the labels that open with ✗ (theme.SymbolError), then those that open with ⚠
// (theme.SymbolWarning, the ⚠️ form included), then all the others; then by count,
// descending; then by label, ascending and CASE-INSENSITIVELY. A raw byte compare put
// every lowercase-initial label below every uppercase one (39 production warnings begin
// lowercase against 645 uppercase), and without the symbol rank a "✗ ... backup not
// saved" sorted after every plain label, at the bottom of a long list.
func sortLogCategories(list []notify.LogCategory) {
	slices.SortStableFunc(list, func(a, b notify.LogCategory) int {
		return cmp.Or(
			strings.Compare(a.Type, b.Type), // "ERROR" < "WARNING" lexicographically.
			cmp.Compare(logCategorySymbolRank(a.Label), logCategorySymbolRank(b.Label)),
			cmp.Compare(b.Count, a.Count),
			strings.Compare(strings.ToLower(a.Label), strings.ToLower(b.Label)),
			strings.Compare(a.Label, b.Label),
		)
	})
}

// logCategorySymbolRank is 0 for a label that opens with the error symbol, 1 for one
// that opens with the warning symbol (with or without its variation selector), 2 for
// any other.
func logCategorySymbolRank(label string) int {
	label = strings.TrimSpace(label)
	switch {
	case strings.HasPrefix(label, theme.SymbolError):
		return 0
	case strings.HasPrefix(label, theme.SymbolWarning):
		return 1
	default:
		return 2
	}
}

// logLineClassifyBytes is how much of one physical line ParseLogCounts classifies: the
// level and the start of the message are all it needs (messages are cut to 300 bytes,
// labels and examples to 120), and the rest of a longer line is skipped, not held.
const logLineClassifyBytes = 64 * 1024

// forEachLogLine calls fn with the first logLineClassifyBytes of every line of r, of any
// length, without its line ending. The bufio.Scanner it replaces stopped at its 1 MiB
// token limit without a word: the long line and every line after it went uncounted, so
// an ERROR logged after it left the exit code and the healthchecks ping at success. A
// read error that is not the end of the file ends the walk, as it did before: what was
// read so far is counted.
func forEachLogLine(r io.Reader, fn func(line string)) {
	reader := bufio.NewReaderSize(r, logLineClassifyBytes)
	for {
		chunk, err := reader.ReadSlice('\n')
		line := strings.TrimSuffix(strings.TrimSuffix(string(chunk), "\n"), "\r")
		for errors.Is(err, bufio.ErrBufferFull) {
			_, err = reader.ReadSlice('\n')
		}
		if len(chunk) > 0 {
			fn(line)
		}
		if err != nil {
			return
		}
	}
}

// classifyLogLine extracts the entry type and message from a log line
// Supports both Go format ("[2025-11-14 10:30:45] WARNING message") and Bash format ("[WARNING] message")
func classifyLogLine(line string) (entryType, message string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return "", ""
	}

	// Only count issues from non-debug lines.
	//
	// Supported formats:
	// - Go file logger: "[2025-11-14 10:30:45] WARNING  message"
	// - Legacy/Bash:    "[WARNING] message"
	// - Mixed:          "[2025-11-14 10:30:45] [WARNING] message"

	// 1) Pure bracketed legacy format (no timestamp).
	if t, msg := classifyBracketedIssueLine(line); t != "" {
		return t, msg
	}

	// 2) Go logger format with timestamp prefix.
	if strings.HasPrefix(line, "[") {
		if _, after, ok := strings.Cut(line, "]"); ok {
			rest := strings.TrimSpace(after)
			if rest == "" {
				return "", ""
			}

			// Timestamp + "[WARNING]/[ERROR]" legacy style.
			if t, msg := classifyBracketedIssueLine(rest); t != "" {
				return t, msg
			}

			levelToken, msg := splitFirstToken(rest)
			if levelToken == "" {
				return "", ""
			}

			switch strings.ToUpper(levelToken) {
			case "DEBUG":
				return "", ""
			case "WARNING":
				msg = sanitizeLogMessage(msg)
				if msg == "" {
					return "", ""
				}
				return "warning", msg
			case "ERROR", "CRITICAL":
				msg = sanitizeLogMessage(msg)
				if msg == "" {
					return "", ""
				}
				return "error", msg
			case notifyErrorToken:
				// Notification/communication failure: displays as an error but is
				// counted separately (warning-weight) for the run status.
				msg = sanitizeLogMessage(msg)
				if msg == "" {
					return "", ""
				}
				return "notify_error", msg
			default:
				return "", ""
			}
		}
	}

	return "", ""
}

func classifyBracketedIssueLine(line string) (entryType, message string) {
	if strings.HasPrefix(line, "[ERROR]") || strings.HasPrefix(line, "[Error]") || strings.HasPrefix(line, "[error]") {
		msg := strings.TrimSpace(line[strings.Index(line, "]")+1:])
		msg = sanitizeLogMessage(msg)
		if msg == "" {
			return "", ""
		}
		return "error", msg
	}
	if strings.HasPrefix(line, "[WARNING]") || strings.HasPrefix(line, "[Warning]") || strings.HasPrefix(line, "[warning]") {
		msg := strings.TrimSpace(line[strings.Index(line, "]")+1:])
		msg = sanitizeLogMessage(msg)
		if msg == "" {
			return "", ""
		}
		return "warning", msg
	}
	return "", ""
}

func splitFirstToken(value string) (token, rest string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", ""
	}
	for i := 0; i < len(value); i++ {
		if value[i] == ' ' || value[i] == '\t' || value[i] == '\n' || value[i] == '\r' {
			return value[:i], strings.TrimSpace(value[i:])
		}
	}
	return value, ""
}

// sanitizeLogMessage cleans up log messages
func sanitizeLogMessage(msg string) string {
	msg = strings.TrimSpace(msg)
	switch {
	case strings.HasPrefix(msg, "[Warning]"):
		msg = strings.TrimSpace(msg[len("[Warning]"):])
	case strings.HasPrefix(msg, "[warning]"):
		msg = strings.TrimSpace(msg[len("[warning]"):])
	case strings.HasPrefix(msg, "[Error]"):
		msg = strings.TrimSpace(msg[len("[Error]"):])
	case strings.HasPrefix(msg, "[error]"):
		msg = strings.TrimSpace(msg[len("[error]"):])
	}

	if strings.HasPrefix(msg, "#") {
		i := 1
		for i < len(msg) && msg[i] >= '0' && msg[i] <= '9' {
			i++
		}
		msg = strings.TrimSpace(msg[i:])
	}

	if len(msg) > 300 {
		msg = msg[:297] + "..."
	}
	return msg
}

// splitCategoryAndExample splits a message into category and example
func splitCategoryAndExample(msg string) (label, example string) {
	parts := strings.SplitN(msg, " - ", 2)
	label = strings.TrimSpace(parts[0])
	label = cmp.Or(label, msg)
	label = truncateString(label, 120)

	if len(parts) == 2 {
		example = strings.TrimSpace(parts[1])
	} else {
		example = msg
	}
	example = truncateString(example, 120)
	return label, example
}

// truncateString truncates a string to a maximum length, adding "..." if truncated
func truncateString(value string, max int) string {
	if max <= 0 || len(value) <= max {
		return value
	}
	if max > 3 {
		return value[:max-3] + "..."
	}
	return value[:max]
}
