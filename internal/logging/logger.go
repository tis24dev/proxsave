package logging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tis24dev/proxsave/internal/safefs"
	"github.com/tis24dev/proxsave/internal/types"
)

// osOpenFile and fileWrite are indirected so tests can simulate a blocking/dead
// log mount on the open and the write paths. The default open refuses anything that is
// not a regular file (safefs.OpenRegular): LOG_PATH may be on a share another host
// writes, and a symlink, FIFO or device planted at the predictable log name must not be
// followed or opened.
var (
	osOpenFile = safefs.OpenRegular
	// osOpenFileAt is the open relative to a directory the caller holds (OpenLogFileIn).
	osOpenFileAt = safefs.OpenRegularAt
	fileWrite    = func(w io.Writer, s string) (int, error) { return fmt.Fprint(w, s) }
)

// logWriteTimeoutCap bounds how long a single log-line write may block before the
// file sink is disabled. It caps the FS_IO_TIMEOUT-derived budget so that a mount
// dying mid-run stalls logging at most this long (once) before degrading to
// stdout-only, rather than for the full (generous) FS_IO_TIMEOUT.
const logWriteTimeoutCap = 5 * time.Second

// logSinkTimeoutStrikes is how many CONSECUTIVE write timeouts disable the file
// sink. One transient stall keeps the sink armed; a genuinely dead mount latches
// after this many strikes (bounded added latency ~= strikes * logWriteTimeoutCap
// once). A successful write resets the count.
const logSinkTimeoutStrikes = 3

// Logger handles application logging.
type Logger struct {
	mu         sync.Mutex
	level      types.LogLevel
	useColor   bool
	output     io.Writer
	timeFormat string
	logFile    *os.File // Log file (optional)
	// ioTimeout bounds the log-file open/write/close so a dead/stale LOG_PATH mount
	// cannot wedge the run in an uninterruptible syscall. Zero means unbounded
	// (legacy / FS_IO_TIMEOUT=0 opt-out). Set via SetIOTimeout by the run logger;
	// session loggers (local /tmp) leave it at 0.
	ioTimeout time.Duration
	// fileSinkDisabled is set after an open/write/close timeout so subsequent log
	// lines skip the (dead) file and go to stdout only. Guarded by mu.
	fileSinkDisabled bool
	// consecutiveLogTimeouts counts back-to-back write timeouts; the sink is disabled
	// only after logSinkTimeoutStrikes strikes so a single transient stall does not
	// permanently truncate the on-disk log. A successful write resets it. Guarded by mu.
	consecutiveLogTimeouts int
	// fileWriteGap counts the lines lost to write errors since the last one that landed,
	// fileWriteGapCause is the error that opened the gap, fileIncomplete stays true once
	// any line of the run missed the file (see writeOnceLocked). Guarded by mu.
	fileWriteGap      int
	fileWriteGapCause error
	fileIncomplete    bool
	// runLogInfo is the identity of the file this run's log was opened as. It outlives
	// the close, so a later read-back can tell this run's file from another file that
	// took the name. nil while no file was ever opened. Guarded by mu.
	runLogInfo   os.FileInfo
	warningCount int64
	errorCount   int64
	// notifyCount tracks NOTIFY-ERR lines: notification/communication failures that
	// display as errors but are warning-weight for the run status (never escalate the
	// exit code / gauge to error). Kept separate from errorCount so a notify failure
	// never looks like a backup error.
	notifyCount int64
	// notifyErrorScope, when > 0, reclassifies every unlabeled error/critical logged
	// through this logger as a NOTIFY-ERR (display-error, warning-weight). It brackets
	// the notification dispatch, whose whole subsystem (notifiers, adapter, serverbot)
	// shares this one logger instance, so a channel outage never escalates the run.
	// Guarded by mu; nestable via Enter/ExitNotifyErrorScope.
	notifyErrorScope int
	issueLines       []string     // Captured WARNING/ERROR/CRITICAL lines for end-of-run summary
	secrets          []secretForm // registered secret values scrubbed from every log line
	// mirror is an optional COLORED tap that receives a copy of every line the
	// logger records, on BOTH the standard path (logWithLabel) AND the raw path
	// (AppendRaw). It is parallel to the file sink, not to the console: the console
	// can be muted (SwapOutput to io.Discard during a UI handoff) while the mirror
	// still captures the full stream, so a late-attaching graphical viewport can
	// replay everything the on-disk log already has (banner, environment, preflight)
	// instead of starting mid-run. nil disables it. Guarded by mu.
	mirror io.Writer
}

// RegisterSecret records a secret value so it is masked out of every subsequent
// log line (stdout, log file, and the end-of-run issue summary), at any level.
// This is a defense-in-depth net on top of source-level redaction; empty/too
// short secrets are ignored, and both raw and URL-encoded forms are covered.
func (l *Logger) RegisterSecret(s string) {
	// The sanitized form too: the record is masked again once it is one clean line.
	forms := secretReplaceForms([]string{s, oneLineRecord(s)})
	if len(forms) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, f := range forms {
		dup := false
		for _, existing := range l.secrets {
			if existing.form == f.form {
				dup = true
				break
			}
		}
		if !dup {
			l.secrets = append(l.secrets, f)
		}
	}
	sort.Slice(l.secrets, func(i, j int) bool {
		return len(l.secrets[i].form) > len(l.secrets[j].form)
	})
}

// New creates a new logger.
func New(level types.LogLevel, useColor bool) *Logger {
	return &Logger{
		level:      level,
		useColor:   useColor,
		output:     os.Stdout,
		timeFormat: "2006-01-02 15:04:05",
	}
}

// SwapOutput replaces the console writer and returns the previous one, so
// full-screen UI sessions can silence the console for their lifetime (log
// files are unaffected) and restore it afterwards.
func (l *Logger) SwapOutput(w io.Writer) io.Writer {
	l.mu.Lock()
	defer l.mu.Unlock()
	prev := l.output
	if w == nil {
		w = os.Stdout
	}
	l.output = w
	return prev
}

// SetOutput sets the logger output writer.
func (l *Logger) SetOutput(w io.Writer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w == nil {
		l.output = os.Stdout
		return
	}
	l.output = w
}

// SetMirror sets (or clears, with nil) the optional COLORED mirror tap. Every
// line the logger records is copied to w in the same colored "[ts] LEVEL msg"
// shape the console uses, on both the standard and the raw (AppendRaw) paths,
// independently of the console writer (which a UI handoff may mute). A late
// graphical consumer sets it before the run's early lines are logged, drains the
// captured lines when its viewport exists, then clears it (SetMirror(nil)) so the
// live stream is not double-captured.
func (l *Logger) SetMirror(w io.Writer) {
	l.mu.Lock()
	l.mirror = w
	l.mu.Unlock()
}

// SetIOTimeout bounds subsequent log-file open/write/close operations so a dead or
// stale LOG_PATH mount cannot wedge the logger in an uninterruptible syscall. A
// non-positive value restores unbounded behaviour (the FS_IO_TIMEOUT=0 opt-out).
// Callers pass fsIoTimeoutDuration(cfg).
func (l *Logger) SetIOTimeout(d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ioTimeout = d
}

// SetLevel sets the logging level.
func (l *Logger) SetLevel(level types.LogLevel) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.level = level
}

// OpenLogFile opens a log file and starts real-time writing.
func (l *Logger) OpenLogFile(logPath string) error {
	return l.openLogFile(nil, logPath)
}

// OpenLogFileIn is OpenLogFile for a folder the caller already checked and holds open: the
// file is created relative to dir (by openat), so what happens to the folder's name
// afterwards cannot redirect it. logPath is the configured path of the file; it is what
// GetLogFilePath reports.
func (l *Logger) OpenLogFileIn(dir *os.File, logPath string) error {
	return l.openLogFile(dir, logPath)
}

func (l *Logger) openLogFile(dir *os.File, logPath string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	// If a log file is already open, close it first.
	if l.logFile != nil {
		err := l.logFile.Close()
		l.logFile = nil
		if err != nil {
			return fmt.Errorf("failed to close existing log file: %w", err)
		}
	}

	file, err := l.openFileBounded(dir, logPath)
	if err != nil {
		return fmt.Errorf("failed to open log file %s: %w", logPath, err)
	}

	l.logFile = file
	l.runLogInfo = l.statOpenedLocked(file, logPath)
	l.fileSinkDisabled = false
	l.fileWriteGap, l.fileWriteGapCause, l.fileIncomplete = 0, nil, false
	// A fresh mount must start with a clean strike count: OpenLogFile is the only
	// re-enable path, so any stale count from a prior disable would otherwise let
	// a single new timeout re-latch the sink and defeat the N-strike protection.
	l.consecutiveLogTimeouts = 0
	return nil
}

// statOpenedLocked takes the identity of a log file just opened, bounded like the open.
// nil when it cannot be taken: the run then counts from the logger, not from the file.
func (l *Logger) statOpenedLocked(f *os.File, logPath string) os.FileInfo {
	if l.ioTimeout <= 0 {
		fi, err := f.Stat()
		if err != nil {
			return nil
		}
		return fi
	}
	fi, err := safefs.Run(context.Background(), "logstat", logPath, l.ioTimeout, func() (os.FileInfo, error) {
		return f.Stat()
	})
	if err != nil {
		return nil
	}
	return fi
}

// RunLogFileInfo returns the identity of the file the logger opened as this run's log,
// or nil when no log file was ever opened. It stays available after CloseLogFile.
func (l *Logger) RunLogFileInfo() os.FileInfo {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.runLogInfo
}

// openFileBounded performs the O_SYNC create+open, bounded by l.ioTimeout when set
// (0 = unbounded, legacy). On timeout safefs returns *TimeoutError and abandons the
// worker goroutine; the caller falls back to stdout-only. Caller must hold l.mu.
func (l *Logger) openFileBounded(dir *os.File, logPath string) (*os.File, error) {
	open := func() (*os.File, error) {
		if dir != nil {
			return osOpenFileAt(dir, filepath.Base(logPath), logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND|os.O_SYNC, 0600)
		}
		// O_SYNC forces immediate writes to disk (real-time, no buffering). No O_EXCL: an
		// existing regular file is appended to (two commands in one second share a name).
		return osOpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND|os.O_SYNC, 0600)
	}
	if l.ioTimeout <= 0 {
		return open()
	}
	return safefs.Run(context.Background(), "logopen", logPath, l.ioTimeout, open)
}

// writeFileLocked writes one preformatted line to the open log file, bounding the
// (O_SYNC) write so a dead/stale mount cannot wedge the logger while it holds l.mu.
// A single write timeout is a strike; only logSinkTimeoutStrikes CONSECUTIVE
// strikes permanently disable the sink (subsequent lines then skip the file). A
// non-timeout outcome resets the streak. Caller MUST hold l.mu and have checked
// logFile != nil && !fileSinkDisabled.
func (l *Logger) writeFileLocked(line string) {
	if l.fileWriteGap > 0 {
		// The first line that lands after lost ones says how many are missing above it.
		marker := fmt.Sprintf("[%s] %-8s log file writes failed (%v); %d lines missing from the on-disk log here\n",
			time.Now().Format(l.timeFormat), types.LogLevelWarning.String(), l.fileWriteGapCause, l.fileWriteGap)
		if !l.writeOnceLocked(marker) {
			l.fileWriteGap++ // this line is lost too
			return
		}
		l.fileWriteGap = 0
	}
	if !l.writeOnceLocked(line) {
		l.fileWriteGap++
	}
}

// writeOnceLocked writes s to the log file and reports whether it landed. A timeout is a
// strike (see writeFileLocked) and is not a gap: the third one disables the sink with its
// own marker. Any other error (disk full, EIO, a read-only remount) was dropped without a
// word, so the run log - copied to the secondary and the cloud, attached to the email -
// lost its WARNING and ERROR lines and the exit code computed from it read clean. The
// first one of a series now says so on stdout, counted as a warning.
func (l *Logger) writeOnceLocked(s string) bool {
	f := l.logFile // local: a disable nils l.logFile, the abandoned goroutine keeps f
	var err error
	if l.ioTimeout <= 0 {
		_, err = fileWrite(f, s) // opt-out / legacy: unbounded
	} else {
		wt := min(l.ioTimeout, logWriteTimeoutCap)
		_, err = safefs.Run(context.Background(), "logwrite", f.Name(), wt, func() (int, error) {
			return fileWrite(f, s)
		})
	}
	if err != nil && errors.Is(err, safefs.ErrTimeout) {
		l.consecutiveLogTimeouts++
		l.fileIncomplete = true
		if l.consecutiveLogTimeouts >= logSinkTimeoutStrikes {
			l.disableFileSinkLocked(err)
		}
		return true // not a gap: the strikes and the disable marker account for it
	}
	// Any non-timeout outcome (a clean write or a non-timeout error) breaks the streak.
	l.consecutiveLogTimeouts = 0
	if err == nil {
		return true
	}
	l.fileIncomplete = true
	if l.fileWriteGap == 0 {
		l.fileWriteGapCause = err
		timestamp := time.Now().Format(l.timeFormat)
		warn := fmt.Sprintf("log file write failed (%v); continuing on stdout, lines are missing from the on-disk log", err)
		// stdout only - never route this back through the failing file sink.
		_, _ = fmt.Fprintf(l.output, "[%s] %-8s %s\n", timestamp, types.LogLevelWarning.String(), warn)
		l.warningCount++
		l.issueLines = append(l.issueLines, fmt.Sprintf("[%s] %-8s %s", timestamp, types.LogLevelWarning.String(), warn))
	}
	return false
}

// FileIncomplete reports whether lines of this run never reached the log file (a write
// error, a write timeout, or the sink disabled): the counts parsed back from that file
// then miss them.
func (l *Logger) FileIncomplete() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fileIncomplete || l.fileSinkDisabled
}

// disableFileSinkLocked turns the file sink off after a timed-out write so every
// subsequent line skips the dead mount. The blocked write goroutine is abandoned
// and the *os.File is intentionally NOT closed here: a Close() on the dead mount
// would block too, and the abandoned goroutine still references it. We drop our
// reference (the fd is reclaimed at process exit). Caller MUST hold l.mu.
func (l *Logger) disableFileSinkLocked(cause error) {
	if l.fileSinkDisabled {
		return
	}
	timestamp := time.Now().Format(l.timeFormat)
	// Best-effort bounded marker so the shipped/attached on-disk log self-documents
	// the cut. Bounded via the same safefs path (min(ioTimeout, cap)) so it cannot
	// re-wedge; its failure is ignored. disableFileSinkLocked is only reached with
	// ioTimeout > 0 (the bounded write path), so mwt is always positive.
	if f := l.logFile; f != nil {
		mwt := min(l.ioTimeout, logWriteTimeoutCap)
		marker := fmt.Sprintf("[%s] %-8s log file sink disabled after I/O timeout; on-disk log truncated here\n", timestamp, types.LogLevelWarning.String())
		_, _ = safefs.Run(context.Background(), "logwrite-marker", f.Name(), mwt, func() (int, error) {
			return fileWrite(f, marker)
		})
	}
	l.fileSinkDisabled = true
	l.logFile = nil
	warn := fmt.Sprintf("log file sink disabled after I/O timeout (%v); continuing on stdout only", cause)
	// stdout only - never route this back through the (dead) file sink.
	_, _ = fmt.Fprintf(l.output, "[%s] %-8s %s\n", timestamp, types.LogLevelWarning.String(), warn)
	l.warningCount++
	l.issueLines = append(l.issueLines, fmt.Sprintf("[%s] %-8s %s", timestamp, types.LogLevelWarning.String(), warn))
}

// CloseLogFile closes the log file (call after notifications).
func (l *Logger) CloseLogFile() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logFile == nil {
		return nil
	}

	f := l.logFile
	l.logFile = nil
	if l.ioTimeout <= 0 {
		return f.Close()
	}
	// Bound the flushing close so a dead mount cannot hang shutdown; on timeout the
	// close goroutine and fd are abandoned (l.logFile is already nil, no double close).
	_, err := safefs.Run(context.Background(), "logclose", f.Name(), l.ioTimeout, func() (struct{}, error) {
		return struct{}{}, f.Close()
	})
	return err
}

// GetLogFilePath returns the path of the currently open log file (or "" if none).
func (l *Logger) GetLogFilePath() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.logFile == nil {
		return ""
	}
	return l.logFile.Name()
}

// UsesColor returns whether color output is enabled.
func (l *Logger) UsesColor() bool {
	return l.useColor
}

// GetLevel returns the current log level.
func (l *Logger) GetLevel() types.LogLevel {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.level
}

// levelColorCode returns the ANSI color code for a level using the standard
// console palette. It is the single source of truth for the level->color
// mapping shared by the main Logger and FormatConsoleLogLine.
func levelColorCode(level types.LogLevel) string {
	switch level {
	case types.LogLevelDebug:
		return "\033[36m" // Cyan
	case types.LogLevelInfo:
		return "\033[32m" // Green
	case types.LogLevelWarning:
		return "\033[33m" // Yellow
	case types.LogLevelError:
		return "\033[31m" // Red
	case types.LogLevelCritical:
		return "\033[1;31m" // Bold Red
	}
	return ""
}

// assembleConsoleLine is the single source of truth for the stdout console log
// format. Both the main Logger and FormatConsoleLogLine build their output from
// this one Sprintf so the two can never drift. colorCode/resetCode are empty
// when color is disabled.
func assembleConsoleLine(timestamp, colorCode, levelStr, resetCode, message string) string {
	return fmt.Sprintf("[%s] %s%-8s%s %s\n",
		timestamp,
		colorCode,
		levelStr,
		resetCode,
		message,
	)
}

// FormatConsoleLogLine returns the exact stdout console format used by the main
// Logger for a standard (unlabelled) level:
//
//	[<timestamp>] <color><LEVEL padded %-8s><reset> <message>\n
//
// The color is applied only when useColor is true, using the same palette as
// the main Logger (see levelColorCode). This shared formatter lets the
// BootstrapLogger print early semantic lines with the same prefix as the main
// Logger, so the console format stays consistent across the whole run.
func FormatConsoleLogLine(timestamp string, level types.LogLevel, message string, useColor bool) string {
	message = oneLineRecord(message)
	var colorCode, resetCode string
	if useColor {
		resetCode = "\033[0m"
		colorCode = levelColorCode(level)
	}
	return assembleConsoleLine(timestamp, colorCode, level.String(), resetCode, message)
}

// log is the internal method used to write logs.
func (l *Logger) log(level types.LogLevel, format string, args ...any) {
	l.logWithLabel(level, "", "", format, args...)
}

func (l *Logger) logWithLabel(level types.LogLevel, label string, colorOverride string, format string, args ...any) {
	l.emit(level, label, colorOverride, true, format, args...)
}

// logFileOnly records a line the console has already shown (a bootstrap line
// printed before this logger existed): the same counters, issue capture, mirror
// tap and file line as any other, without printing it on the console again.
func (l *Logger) logFileOnly(level types.LogLevel, message string) {
	l.emit(level, "", "", false, "%s", message)
}

// emit is the single write path of the logger. toConsole is false only for a line
// the console already shows.
func (l *Logger) emit(level types.LogLevel, label string, colorOverride string, toConsole bool, format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// The threshold is a CONSOLE filter (maintainer call, 2026-09-02). It used to
	// return here for every level, before the counters, the issue capture and the
	// file sink - so `--log-level error` made a warning vanish from the footer,
	// the exit code AND the shipped log at once. Warning-weight lines and above
	// are always counted and always reach the file; only their display is muted.
	// Below warning the threshold keeps its full meaning.
	consoleMuted := level > l.level
	if consoleMuted && level != types.LogLevelWarning &&
		level != types.LogLevelError && level != types.LogLevelCritical {
		return
	}

	// Inside a notification-dispatch scope, an unlabeled error/critical is a
	// notification/communication failure: emit it as a NOTIFY-ERR (display-error,
	// warning-weight) so a channel outage never escalates the run status. Explicitly
	// labeled lines (PHASE/STEP/SKIP, or an already-NOTIFY-ERR) are left untouched.
	if l.notifyErrorScope > 0 && label == "" &&
		(level == types.LogLevelError || level == types.LogLevelCritical) {
		label = NotifyErrorLabel
	}

	// Track warning/error counters for summary/exit coloring. A NOTIFY-ERR line
	// (notification/communication failure) is emitted at error level but counts into
	// notifyCount, not errorCount: it displays as an error yet is warning-weight for
	// the run status.
	switch {
	case label == NotifyErrorLabel:
		l.notifyCount++
	case level == types.LogLevelWarning:
		l.warningCount++
	case level == types.LogLevelError, level == types.LogLevelCritical:
		l.errorCount++
	}

	timestamp := time.Now().Format(l.timeFormat)
	levelStr := level.String()
	if label != "" {
		levelStr = label
	}
	message := fmt.Sprintf(format, args...)
	if len(l.secrets) > 0 {
		// Defense-in-depth: scrub any registered secret value (raw or
		// URL-encoded) from the line before it hits stdout, the log file, or
		// the issue summary (the log is shipped off-host to secondary/cloud).
		message = applySecretForms(message, l.secrets)
	}
	// One record is one physical line: after the masking (a secret may span lines),
	// so file, console, mirror and issue summary all carry the same single line.
	message = oneLineRecord(message)
	if len(l.secrets) > 0 {
		// Again after the sanitizer: a control or zero-width character inside a secret,
		// or a line break inside one, hid it from the first pass. A mask keeps the last
		// characters of its secret, so a line break can come back with it: the record is
		// made one physical line again after this last transformation.
		message = oneLineRecord(applySecretForms(message, l.secrets))
	}

	var colorCode string
	var resetCode string

	if l.useColor {
		resetCode = "\033[0m"
		if colorOverride != "" {
			colorCode = colorOverride
		} else {
			colorCode = levelColorCode(level)
		}
	}

	// Format for stdout (with colors if enabled). Built from the shared
	// assembler so this and FormatConsoleLogLine can never drift. levelStr may
	// be a label override (PHASE/STEP/SKIP) and colorCode a color override, so
	// this path passes the resolved parts rather than calling
	// FormatConsoleLogLine directly.
	outputStdout := assembleConsoleLine(timestamp, colorCode, levelStr, resetCode, message)

	// Format for file (without colors).
	outputFile := fmt.Sprintf("[%s] %-8s %s\n",
		timestamp,
		levelStr,
		message,
	)

	// Capture warnings/errors for final summary output (single-line).
	switch level {
	case types.LogLevelWarning, types.LogLevelError, types.LogLevelCritical:
		issue := fmt.Sprintf("[%s] %-8s %s", timestamp, levelStr, message)
		issue = strings.ReplaceAll(issue, "\r", " ")
		issue = strings.ReplaceAll(issue, "\n", " ")
		l.issueLines = append(l.issueLines, issue)
	}

	// Write to stdout with colors - unless the console threshold mutes it, or the
	// console already shows the line.
	if !consoleMuted && toConsole {
		_, _ = fmt.Fprint(l.output, outputStdout)
	}

	// Mirror the COLORED line to the optional tap independently of console
	// visibility, so every recorded line remains available for a later UI replay.
	if l.mirror != nil {
		_, _ = io.WriteString(l.mirror, outputStdout)
	}

	// If a log file is open and not disabled, write there too (without colors),
	// bounded so a dead/stale mount cannot wedge logging while holding l.mu.
	if l.logFile != nil && !l.fileSinkDisabled {
		l.writeFileLocked(outputFile)
	}
}

// HasWarnings returns true if at least one warning was logged.
func (l *Logger) HasWarnings() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.warningCount > 0
}

// HasErrors returns true if at least one error or critical message was logged.
func (l *Logger) HasErrors() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.errorCount > 0
}

// WarningCount returns the total number of WARNING log entries emitted.
func (l *Logger) WarningCount() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.warningCount
}

// ErrorCount returns the total number of ERROR/CRITICAL log entries emitted.
func (l *Logger) ErrorCount() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.errorCount
}

// NotifyCount returns the number of NOTIFY-ERR entries emitted (notification/
// communication failures shown as errors but treated as warning-weight).
func (l *Logger) NotifyCount() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.notifyCount
}

// IssueLines returns a copy of captured WARNING/ERROR/CRITICAL log lines in
// chronological order. Intended for end-of-run summaries.
func (l *Logger) IssueLines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.issueLines) == 0 {
		return nil
	}
	out := make([]string, len(l.issueLines))
	copy(out, l.issueLines)
	return out
}

// Debug writes a debug log.
func (l *Logger) Debug(format string, args ...any) {
	l.log(types.LogLevelDebug, format, args...)
}

// Info writes an informational log
func (l *Logger) Info(format string, args ...any) {
	l.log(types.LogLevelInfo, format, args...)
}

// Phase writes an informational log with PHASE label
func (l *Logger) Phase(format string, args ...any) {
	if l == nil {
		return
	}
	colorOverride := ""
	if l.useColor {
		colorOverride = "\033[34m"
	}
	l.logWithLabel(types.LogLevelInfo, "PHASE", colorOverride, format, args...)
}

// Step writes an informational log with STEP label (to highlight sequential activities)
func (l *Logger) Step(format string, args ...any) {
	if l == nil {
		return
	}
	colorOverride := ""
	if l.useColor {
		colorOverride = "\033[34m"
	}
	l.logWithLabel(types.LogLevelInfo, "STEP", colorOverride, format, args...)
}

// Skip writes an informational log with SKIP label (for disabled/ignored elements)
func (l *Logger) Skip(format string, args ...any) {
	if l == nil {
		return
	}
	colorOverride := ""
	if l.useColor {
		colorOverride = "\033[35m"
	}
	l.logWithLabel(types.LogLevelInfo, "SKIP", colorOverride, format, args...)
}

// Warning writes a warning log.
func (l *Logger) Warning(format string, args ...any) {
	l.log(types.LogLevelWarning, format, args...)
}

// Error writes an error log.
func (l *Logger) Error(format string, args ...any) {
	l.log(types.LogLevelError, format, args...)
}

// NotifyErrorLabel is the level token written for a NOTIFY-ERR line: a
// notification/communication failure that must display as an error but stay
// warning-weight for the run exit code / status gauge.
const NotifyErrorLabel = "NOTIFY-ERR"

// NotifyError writes a notification/communication failure. It renders like an error
// (red, captured in the issue summary) but is tallied into notifyCount rather than
// errorCount, so it displays as ERROR yet never escalates the run status to error.
// The run-side count logic buckets the NOTIFY-ERR token as warning-weight.
func (l *Logger) NotifyError(format string, args ...any) {
	if l == nil {
		return
	}
	l.logWithLabel(types.LogLevelError, NotifyErrorLabel, "", format, args...)
}

// NormalizeNotifyErrorToken rewrites the NOTIFY-ERR level token in a captured issue
// line to ERROR, so recap/footer renderers present notify failures as errors.
func NormalizeNotifyErrorToken(line string) string {
	return strings.Replace(line, NotifyErrorLabel, "ERROR", 1)
}

// EnterNotifyErrorScope brackets a region (the notification dispatch) in which every
// unlabeled error/critical logged through this logger is a notification/communication
// failure: it displays as an error but is warning-weight for the run status. Balanced
// by ExitNotifyErrorScope and nestable. Because the whole notification subsystem shares
// this one logger instance, wrapping the (sequential) dispatch reclassifies every
// channel failure in one place, with no per-call-site edits.
func (l *Logger) EnterNotifyErrorScope() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.notifyErrorScope++
	l.mu.Unlock()
}

// ExitNotifyErrorScope ends one EnterNotifyErrorScope level.
func (l *Logger) ExitNotifyErrorScope() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.notifyErrorScope > 0 {
		l.notifyErrorScope--
	}
	l.mu.Unlock()
}

// Critical writes a critical log.
func (l *Logger) Critical(format string, args ...any) {
	l.log(types.LogLevelCritical, format, args...)
}

// AppendRaw writes a raw log line directly to the log file (if any)
// without emitting it to stdout. It is primarily used by the bootstrap
// logger to persist early banner/output without duplicating it on console.
func (l *Logger) AppendRaw(message string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.secrets) > 0 {
		message = applySecretForms(message, l.secrets)
	}
	message = oneLineRecord(message)
	if len(l.secrets) > 0 {
		// A mask can bring a line break back (see logWithLabel): one line after the last pass.
		message = oneLineRecord(applySecretForms(message, l.secrets))
	}
	timestamp := time.Now().Format(l.timeFormat)
	// Mirror the raw line to the COLORED tap as an INFO-level line (the same shape
	// the file records it, and the same color logWithLabel gives Info), so a
	// graphical viewport replays the early banner even though the console path
	// deliberately skips raw lines. Done before the file-sink guard so a viewport
	// never depends on the log file being open.
	if l.mirror != nil {
		_, _ = io.WriteString(l.mirror, FormatConsoleLogLine(timestamp, types.LogLevelInfo, message, l.useColor))
	}
	if l.logFile == nil || l.fileSinkDisabled {
		return
	}
	output := fmt.Sprintf("[%s] %-8s %s\n",
		timestamp,
		types.LogLevelInfo.String(),
		message,
	)
	l.writeFileLocked(output)
}

// Package-level default logger
var defaultLogger *Logger

func init() {
	defaultLogger = New(types.LogLevelInfo, true)
}

// SetDefaultLogger sets the default logger.
func SetDefaultLogger(logger *Logger) {
	defaultLogger = logger
}

// GetDefaultLogger returns the default logger.
func GetDefaultLogger() *Logger {
	return defaultLogger
}

// Package-level convenience functions

// Debug writes a debug log using the default logger.
func Debug(format string, args ...any) {
	defaultLogger.Debug(format, args...)
}

// Info writes an informational log using the default logger
func Info(format string, args ...any) {
	defaultLogger.Info(format, args...)
}

// Step writes a STEP log using the default logger.
func Step(format string, args ...any) {
	defaultLogger.Step(format, args...)
}

// Skip writes a SKIP log using the default logger.
func Skip(format string, args ...any) {
	defaultLogger.Skip(format, args...)
}

// Warning writes a warning log using the default logger.
func Warning(format string, args ...any) {
	defaultLogger.Warning(format, args...)
}

// Error writes an error log using the default logger.
func Error(format string, args ...any) {
	defaultLogger.Error(format, args...)
}

// Critical writes a critical log using the default logger.
func Critical(format string, args ...any) {
	defaultLogger.Critical(format, args...)
}
