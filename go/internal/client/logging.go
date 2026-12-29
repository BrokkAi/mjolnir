// Port of mj-client/src/logging.rs.
//
// Durable, non-blocking diagnostics for controller-facing Mjolnir processes.
//
// tracing-subscriber becomes log/slog: StartControllerLog installs the
// process-wide slog default writing tracing's fmt lines (no ANSI) behind
// RUST_LOG's EnvFilter. The handler and filter are the worker's
// (logfmt.NewTracingHandler), so both kinds of process write the same
// lines.

package client

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/logfmt"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// RetainedLogs is the minimum number of logs retained per kind.
const RetainedLogs = 10

// recentLogWindow: logs started within this window are kept beyond
// RetainedLogs, up to recentLogLimit of a kind. Scripts and agents start a
// CLI command every second or so; a newest-ten window then lost the log of
// a command that ran a minute ago, such as the one whose slow daemon upgrade
// needed explaining.
const recentLogWindow = time.Hour

const recentLogLimit = 1000

// logFlushTimeout gives a queued burst time to drain under contention
// without allowing a stuck writer to hold process shutdown indefinitely.
const logFlushTimeout = 10 * time.Second

// ProcessKind is the kind of process writing a Mjolnir log, recorded in the
// log filename so retention can keep the newest logs of each kind
// separately. A short-lived `mj sessions` or `mj wait` invocation must never
// crowd the long-running daemon's own log out of a single shared newest-N
// window.
type ProcessKind int

const (
	// ProcessKindDaemon is the persistent per-user daemon (`mj daemon-run`).
	ProcessKindDaemon ProcessKind = iota
	// ProcessKindTui is an interactive dashboard or other terminal-owning
	// surface (no subcommand, `go`, `workspaces`, `app`).
	ProcessKindTui
	// ProcessKindCli is a one-shot CLI invocation (everything else).
	ProcessKindCli
	// ProcessKindCrashedDaemon is a daemon log kept because that daemon
	// crashed (see core.CrashedLogName). Never the kind of a new log.
	ProcessKindCrashedDaemon
)

func (k ProcessKind) label() string {
	switch k {
	case ProcessKindDaemon, ProcessKindCrashedDaemon:
		return "daemon"
	case ProcessKindTui:
		return "tui"
	case ProcessKindCli:
		return "cli"
	}
	panic(fmt.Sprintf("unclassified ProcessKind %d", int(k)))
}

// ControllerLog keeps the log writer draining until the process ends;
// Close is Rust's Drop of its guard.
type ControllerLog struct {
	writerGuard *reliableWorkerGuard
	file        *rotatingLogFile
}

// FileName is the base name of this process's log file, or false when it is
// not UTF-8.
func (l *ControllerLog) FileName() (string, bool) {
	name := filepath.Base(l.file.currentPath())
	return name, utf8.ValidString(name)
}

// Close flushes the log before exit.
func (l *ControllerLog) Close() {
	if l.writerGuard != nil {
		l.writerGuard.Close()
	}
}

// reliableWriter is a non-blocking logger with reliable delivery to its
// writer goroutine. A bounded, lossy queue can discard a fatal error when a
// controller emits a burst of diagnostics. An unbounded queue keeps the UI
// call site free of filesystem I/O while retaining every record until the
// worker writes it or the process exits.
type reliableWriter struct {
	sender *async.Unbounded[logMessage]
}

// logMessage is a line to write, or a flush (flushed set) whose result the
// worker reports.
type logMessage struct {
	line    []byte
	flushed chan error
}

// reliableWorkerGuard drains the writer when it is closed.
type reliableWorkerGuard struct {
	sender *async.Unbounded[logMessage]
}

// Write queues bytes. A stopped worker is reported on stderr; the write
// still succeeds, as the Rust writer's does.
func (w reliableWriter) Write(bytes []byte) (int, error) {
	length := len(bytes)
	if err := w.sender.Send(logMessage{line: append([]byte(nil), bytes...)}); err != nil {
		core.DiagnosticStderr("Mjolnir log worker stopped; dropped diagnostic: %s", core.LossyUTF8(bytes))
	}
	return length, nil
}

// Flush waits for the worker to flush, reporting a failure on stderr.
func (w reliableWriter) Flush() error {
	if err := w.flushChecked(); err != nil {
		core.DiagnosticStderr("Mjolnir log writer could not flush: %s", err)
	}
	return nil
}

func (w reliableWriter) flushChecked() error {
	flushed := make(chan error, 1)
	if err := w.sender.Send(logMessage{flushed: flushed}); err != nil {
		return errors.New("log worker stopped")
	}
	timer := time.NewTimer(logFlushTimeout)
	defer timer.Stop()
	select {
	case result := <-flushed:
		return result
	case <-timer.C:
		return errors.New("log worker did not flush: timed out waiting on channel")
	}
}

// Close is Rust's Drop: flush once before exit. The process-wide logger
// owns another sender for the rest of the process, so the worker stays
// valid after this flush and a late diagnostic cannot turn into terminal
// output. The detached writer stops at process exit.
func (g *reliableWorkerGuard) Close() {
	sender := g.sender
	if sender == nil {
		return
	}
	g.sender = nil
	writer := reliableWriter{sender: sender}
	if err := writer.flushChecked(); err != nil {
		core.DiagnosticStderr("Mjolnir log writer failed to drain before exit: %s", err)
	}
}

func reliableNonBlocking(file core.ResilientWriter) (reliableWriter, *reliableWorkerGuard, error) {
	sender := async.NewUnbounded[logMessage]()
	go func() {
		defer func() {
			if recovered := async.CapturePanic(recover()); recovered != nil {
				core.DiagnosticStderr("Mjolnir log writer panicked: %s", core.PanicReport(recovered))
			}
		}()
		writeLogMessages(file, sender)
	}()
	return reliableWriter{sender: sender}, &reliableWorkerGuard{sender: sender}, nil
}

func writeLogMessages(file core.ResilientWriter, receiver *async.Unbounded[logMessage]) {
	for {
		message, ok := receiver.Recv(context.Background())
		if !ok {
			break
		}
		if message.flushed == nil {
			_, _ = file.Write(message.line)
			continue
		}
		result := file.Flush()
		select {
		case message.flushed <- result:
		default:
			core.DiagnosticStderr("Mjolnir log writer flush completion could not be reported")
		}
	}
	_ = file.Flush()
}

// panicLogWriter publishes the path independently of the worker queue.
var panicLogWriter atomic.Pointer[rotatingLogFile]

// PanicLog reports reason on stderr and appends it to this process's log.
func PanicLog(reason string) {
	core.DiagnosticStderr("%s", reason)
	if writer := panicLogWriter.Load(); writer != nil {
		writer.mu.Lock()
		err := writer.file.initialize()
		var file *os.File
		if err == nil {
			file, err = os.OpenFile(writer.file.path, os.O_WRONLY|os.O_APPEND, 0o600)
		}
		writer.mu.Unlock()
		if err != nil {
			core.DiagnosticStderr("Mjolnir could not open panic log: %s", err)
			return
		}
		if _, err := file.Write([]byte(core.FormatChronoRFC3339(time.Now()) + " " + logfmt.FormatMessage(reason) + "\n")); err != nil {
			core.DiagnosticStderr("Mjolnir could not write panic log: %s", err)
		}
		if err := file.Close(); err != nil {
			core.DiagnosticStderr("Mjolnir could not close panic log: %s", err)
		}
	}
}

// deferredLogFile creates its file on the first write. Startup can also run
// out of space; it keeps trying to create the log on later lines instead of
// making a diagnostic file a prerequisite for daemon startup.
type deferredLogFile struct {
	path            string
	file            *os.File
	remainingHeader string
}

// Write creates the file owner-only on the first write. The descriptor
// remains valid after ENOSPC and is not replaced.
func (f *deferredLogFile) Write(bytes []byte) (int, error) {
	err := f.initialize()
	if err != nil {
		return 0, err
	}
	return f.file.Write(bytes)
}

// initialize completes the header before any payload is written.
func (f *deferredLogFile) initialize() error {
	if f.file == nil {
		if parent := filepath.Dir(f.path); parent != f.path {
			if err := os.MkdirAll(parent, 0o777); err != nil {
				return err
			}
		}
		file, err := os.OpenFile(f.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
		if errors.Is(err, fs.ErrExist) {
			file, err = os.OpenFile(f.path, os.O_WRONLY|os.O_APPEND, 0o600)
		} else if err == nil {
			f.remainingHeader = core.DiagnosticLogHeader
		}
		if err != nil {
			return err
		}
		f.file = file
	}
	if f.remainingHeader != "" {
		n, err := f.file.Write([]byte(f.remainingHeader))
		f.remainingHeader = f.remainingHeader[n:]
		if err != nil {
			return err
		}
		if f.remainingHeader != "" {
			return io.ErrShortWrite
		}
	}
	return nil
}

// Flush is std::fs::File's flush, which has nothing buffered to write: it
// does not sync.
func (f *deferredLogFile) Flush() error {
	return nil
}

// rotatingLogFile serializes segment selection and initialization with panic
// logging, but does not hold the mutex while writing a normal record.
type rotatingLogFile struct {
	directory  string
	kind       ProcessKind
	now        func() time.Time
	file       *deferredLogFile
	opened     time.Time
	launchPath string
	segment    uint64
	mu         sync.Mutex
	path       string
}

func (f *rotatingLogFile) currentPath() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.path
}

func (f *rotatingLogFile) Write(b []byte) (int, error) {
	f.mu.Lock()
	now := f.now().UTC()
	if now.Format("2006-01-02") != f.opened.Format("2006-01-02") {
		if f.file.file != nil {
			if err := f.file.file.Close(); err != nil {
				core.DiagnosticStderr("Mjolnir could not close diagnostic log: %s", err)
			}
		}
		if f.launchPath == "" {
			f.launchPath = f.file.path
		}
		f.segment++
		path := fmt.Sprintf("%s.%d.log", strings.TrimSuffix(f.launchPath, ".log"), f.segment)
		f.file = &deferredLogFile{path: path}
		f.opened = now
	}
	if err := f.file.initialize(); err != nil {
		f.mu.Unlock()
		return 0, err
	}
	file := f.file.file
	path := f.file.path
	rotated := f.path != path
	if rotated {
		f.path = path
	}
	f.mu.Unlock()
	n, err := file.Write(b)
	if rotated {
		if pruneErr := pruneLogsForRotation(f.directory, RetainedLogs-1, path); pruneErr != nil {
			core.DiagnosticStderr("Mjolnir could not prune diagnostic logs: %s", pruneErr)
		}
	}
	return n, err
}

func (f *rotatingLogFile) Flush() error { return f.file.Flush() }

// StartControllerLog starts this process's diagnostic log in
// `<data>/logs`, pruning old logs first, and installs it as the slog
// default (Rust `ControllerLog::start`).
func StartControllerLog(command string, kind ProcessKind) (*ControllerLog, error) {
	layout := core.CurrentDataLayout()
	dataDir := layout.Root()
	directory := layout.LogsDir()
	var prepared error
	if err := core.CreateOwnerOnlyDirectory(directory); err != nil {
		prepared = err
	} else {
		var protected *uint32
		if pid, ok := currentDaemonPID(dataDir); ok {
			protected = &pid
		}
		if err := pruneLogs(directory, RetainedLogs-1, protected); err != nil {
			prepared = fmt.Errorf("prune diagnostic logs in %s: %w", directory, err)
		}
	}
	if prepared != nil {
		core.DiagnosticStderr("Mjolnir could not prepare diagnostic logs: %s", prepared)
	}
	now := time.Now().UTC()
	path := filepath.Join(directory, logFilenameAt(kind, now))
	rotating := &rotatingLogFile{directory: directory, kind: kind, now: time.Now, opened: now, path: path, file: &deferredLogFile{path: path}}
	file := core.NewResilientWriter(rotating)
	writer, writerGuard, err := reliableNonBlocking(file)
	if err != nil {
		return nil, err
	}
	panicLogWriter.CompareAndSwap(nil, rotating)
	filter, filterError := envFilter("info")
	handler, err := logfmt.NewControllerHandler(filter, writer)
	if err != nil {
		return nil, fmt.Errorf("install Mjolnir log subscriber: %w", err)
	}
	if !controllerLogInstalled.CompareAndSwap(false, true) {
		return nil, errors.New("install Mjolnir log subscriber: a global default trace dispatcher has already been set")
	}
	var finalHandler slog.Handler = handler
	if kind == ProcessKindDaemon {
		finalHandler = telemetry.NewHandler(handler, telemetry.QueueActive, core.BuildIdentity{BuildID: core.BuildID()}, "daemon")
	}
	slog.SetDefault(slog.New(finalHandler))
	// Preserve existing RUST_LOG filters after moving this module to
	// mj-client.
	slog.Info("Mjolnir started",
		"target", "mj::logging",
		"version", core.PackageVersion,
		"process_id", os.Getpid(),
		"command", command,
		"log", path)
	if filterError != nil {
		slog.Warn("ignored invalid RUST_LOG filter", "target", "mj::logging", "error", *filterError)
	}
	return &ControllerLog{writerGuard: writerGuard, file: rotating}, nil
}

// controllerLogInstalled is whether StartControllerLog has set the
// process-wide logger, which tracing allows once.
var controllerLogInstalled atomic.Bool

// envFilter is the RUST_LOG filter, or defaultFilter with the reason
// RUST_LOG was ignored (nil when it was not).
func envFilter(defaultFilter string) (filter string, filterError *string) {
	value, present := os.LookupEnv("RUST_LOG")
	if !present {
		return defaultFilter, nil
	}
	if !utf8.ValidString(value) {
		reason := "environment variable was not valid unicode: " + core.RustOsStrDebug(value)
		return defaultFilter, &reason
	}
	if _, err := logfmt.NewTracingHandler(value, nil); err != nil {
		reason := err.Error()
		return defaultFilter, &reason
	}
	return value, nil
}

func logFilenameAt(kind ProcessKind, now time.Time) string {
	return fmt.Sprintf("mj-%s-%s-%d.log", kind.label(), now.UTC().Format(core.LogTimestampFormat), os.Getpid())
}

// currentDaemonPID reads the PID of the daemon currently recorded in
// `<dataDir>/daemon.json`, if any. A missing or unparseable file means "no
// protected PID" rather than an error: absence just means no daemon has
// started under this data directory yet, or its metadata predates this
// process.
func currentDaemonPID(dataDir string) (uint32, bool) {
	body, err := core.ReadSharedFile(core.DataLayoutAt(dataDir).DaemonJSON())
	if err != nil {
		return 0, false
	}
	var metadata DaemonMetadata
	if err := metadata.UnmarshalJSON(body); err != nil {
		return 0, false
	}
	return metadata.Pid, true
}

// parseLogFilename parses a managed Mjolnir log filename (already known to
// start with `mj-` and end with `.log`) into its process kind and PID. The
// current format is `mj-<kind>-<timestamp>-<pid>[.<segment>].log`; the pre-existing
// format `mj-<timestamp>-<pid>.log` (no kind, three `-`-separated parts) is
// treated as kind `cli` so its retention matches today's short CLI
// invocations. The PID is nil when it cannot be parsed, which keeps the file
// eligible for pruning as before this change.
func parseLogFilename(name string) (kind ProcessKind, pid *uint32, ok bool) {
	parsed := core.ParseLogName(name)
	if parsed == nil {
		return 0, nil, false
	}
	switch {
	case parsed.Kind != nil && *parsed.Kind == "daemon" && parsed.Crashed:
		kind = ProcessKindCrashedDaemon
	case parsed.Kind != nil && *parsed.Kind == "daemon":
		kind = ProcessKindDaemon
	case parsed.Crashed:
		return 0, nil, false
	case parsed.Kind != nil && *parsed.Kind == "tui":
		kind = ProcessKindTui
	case parsed.Kind == nil || *parsed.Kind == "cli":
		kind = ProcessKindCli
	default:
		return 0, nil, false
	}
	return kind, parsed.Pid, true
}

// DaemonLogPath is the newest diagnostic log of the daemon with pid under
// dataDir, or false when there is none.
func DaemonLogPath(dataDir string, pid uint32) (string, bool, error) {
	return DaemonLogPathSince(dataDir, pid, nil, map[string]struct{}{})
}

// DaemonLaunchLogs finds every existing segment of the named launch.
func DaemonLaunchLogs(dataDir, name string) []string {
	anchor := core.ParseDaemonLogName(name)
	if filepath.Base(name) != name || strings.ContainsAny(name, `/\`) || anchor == nil || anchor.Crashed || anchor.Pid == nil {
		return nil
	}
	directory := core.DataLayoutAt(dataDir).LogsDir()
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil
	}
	var paths []string
	for _, entry := range entries {
		parsed := core.ParseDaemonLogName(entry.Name())
		if parsed == nil || parsed.Crashed || parsed.Pid == nil || *parsed.Pid != *anchor.Pid || parsed.Started != anchor.Started {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		if isRegularFile(path) {
			paths = append(paths, path)
		}
	}
	return paths
}

// LatestDaemonLog selects the highest segment within a launch. Legacy
// PID-only recovery may contain multiple launches, ordered by name.
func LatestDaemonLog(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	return slices.MaxFunc(paths, func(a, b string) int {
		left, right := core.ParseDaemonLogName(filepath.Base(a)), core.ParseDaemonLogName(filepath.Base(b))
		if left != nil && right != nil && left.Started == right.Started && left.Pid != nil && right.Pid != nil && *left.Pid == *right.Pid {
			return cmp.Compare(left.Segment, right.Segment)
		}
		return strings.Compare(a, b)
	})
}

// NamedDaemonLog resolves the latest segment of a recorded launch.
func NamedDaemonLog(dataDir, name string) (string, bool) {
	path := LatestDaemonLog(DaemonLaunchLogs(dataDir, name))
	return path, path != ""
}

// isRegularFile is Path::is_file: the path names a regular file, following
// links.
func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// ExistingDaemonLogNames snapshots the names already present before starting
// a daemon.
func ExistingDaemonLogNames(dataDir string) map[string]struct{} {
	names := map[string]struct{}{}
	entries, err := os.ReadDir(core.DataLayoutAt(dataDir).LogsDir())
	if err != nil {
		return names
	}
	for _, entry := range entries {
		name := entry.Name()
		if !utf8.ValidString(name) {
			continue
		}
		if parsed := core.ParseDaemonLogName(name); parsed != nil && !parsed.Crashed {
			names[name] = struct{}{}
		}
	}
	return names
}

// daemonLogStarted is the start time in a daemon log name, which is written
// as `%Y%m%dT%H%M%S%.3fZ` and read as chrono's
// `NaiveDateTime::parse_from_str` does with `%Y%m%dT%H%M%S%.fZ`: each number
// may follow whitespace, and the fraction is optional. A leap second reads
// as unparsed.
func daemonLogStarted(started string) (time.Time, bool) {
	s := started
	number := func(width int, signed bool) (int64, bool) {
		s = strings.TrimLeftFunc(s, unicode.IsSpace)
		negative := false
		if signed && len(s) > 0 && (s[0] == '-' || s[0] == '+') {
			negative = s[0] == '-'
			s = s[1:]
			width = math.MaxInt
		}
		var value int64
		count := 0
		for count < len(s) && count < width && s[count] >= '0' && s[count] <= '9' {
			digit := int64(s[count] - '0')
			if value > (math.MaxInt64-digit)/10 {
				return 0, false
			}
			value = value*10 + digit
			count++
		}
		if count == 0 {
			return 0, false
		}
		s = s[count:]
		if negative {
			value = -value
		}
		return value, true
	}
	literal := func(r byte) bool {
		if len(s) == 0 || s[0] != r {
			return false
		}
		s = s[1:]
		return true
	}
	year, ok := number(4, true)
	if !ok {
		return time.Time{}, false
	}
	month, ok := number(2, false)
	if !ok {
		return time.Time{}, false
	}
	day, ok := number(2, false)
	if !ok || !literal('T') {
		return time.Time{}, false
	}
	hour, ok := number(2, false)
	if !ok {
		return time.Time{}, false
	}
	minute, ok := number(2, false)
	if !ok {
		return time.Time{}, false
	}
	second, ok := number(2, false)
	if !ok {
		return time.Time{}, false
	}
	var nanosecond int64
	if len(s) > 0 && s[0] == '.' {
		s = s[1:]
		digits := 0
		for digits < len(s) && s[digits] >= '0' && s[digits] <= '9' {
			if digits < 9 {
				nanosecond = nanosecond*10 + int64(s[digits]-'0')
			}
			digits++
		}
		if digits == 0 {
			return time.Time{}, false
		}
		for scaled := min(digits, 9); scaled < 9; scaled++ {
			nanosecond *= 10
		}
		s = s[digits:]
	}
	if !literal('Z') || s != "" {
		return time.Time{}, false
	}
	if year < core.ChronoMinYear || year > core.ChronoMaxYear || month < 1 || month > 12 || day < 1 ||
		hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}
	built := time.Date(int(year), time.Month(month), int(day), int(hour), int(minute), int(second), int(nanosecond), time.UTC)
	// time.Date normalizes a day the month does not have.
	if built.Day() != int(day) {
		return time.Time{}, false
	}
	return built, true
}

// DaemonLogPathSince finds a daemon log created for this launch, excluding
// earlier filenames: the newest by start time (a name that reads as no time
// is the oldest, then by path), not started before startedAt when it is
// given, and not named in excluded.
func DaemonLogPathSince(dataDir string, pid uint32, startedAt *time.Time, excluded map[string]struct{}) (string, bool, error) {
	directory := core.DataLayoutAt(dataDir).LogsDir()
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("find the launched daemon's diagnostic log: %w", err)
	}
	var minStarted *time.Time
	if startedAt != nil {
		truncated := time.UnixMilli(startedAt.UnixMilli()).UTC()
		minStarted = &truncated
	}
	var latestTime *time.Time
	latestPath := ""
	var latestName *core.DaemonLogName
	found := false
	for _, entry := range entries {
		name := entry.Name()
		if _, skip := excluded[name]; skip || !utf8.ValidString(name) {
			continue
		}
		parsed := core.ParseDaemonLogName(name)
		if parsed == nil || parsed.Crashed || parsed.Pid == nil || *parsed.Pid != pid {
			continue
		}
		var timestamp *time.Time
		if started, ok := daemonLogStarted(parsed.Started); ok {
			timestamp = &started
		}
		if minStarted != nil && (timestamp == nil || timestamp.Before(*minStarted)) {
			continue
		}
		path := filepath.Join(directory, name)
		newer := !found || daemonLogCandidateAfter(timestamp, path, latestTime, latestPath)
		if found && parsed.Started == latestName.Started {
			newer = parsed.Segment > latestName.Segment
		}
		if newer {
			latestTime, latestPath, latestName, found = timestamp, path, parsed, true
		}
	}
	return latestPath, found, nil
}

// daemonLogCandidateAfter is `candidate > previous` over Rust's
// `(Option<DateTime<Utc>>, PathBuf)`: a missing time orders before any time.
func daemonLogCandidateAfter(candidate *time.Time, path string, previousTime *time.Time, previousPath string) bool {
	switch {
	case candidate == nil && previousTime != nil:
		return false
	case candidate != nil && previousTime == nil:
		return true
	case candidate != nil && !candidate.Equal(*previousTime):
		return candidate.After(*previousTime)
	}
	return path > previousPath
}

func pruneLogs(directory string, retain int, protectedPID *uint32) error {
	return pruneLogsSince(directory, retain, protectedPID, time.Now().Add(-recentLogWindow))
}

func pruneLogsSince(directory string, retain int, protectedPID *uint32, recent time.Time) error {
	return pruneLogsSinceExcept(directory, retain, protectedPID, recent, "")
}

func pruneLogsForRotation(directory string, retain int, current string) error {
	var protected *uint32
	if pid, ok := currentDaemonPID(filepath.Dir(directory)); ok {
		protected = &pid
	}
	return pruneLogsSinceExcept(directory, retain, protected, time.Now().Add(-recentLogWindow), current)
}

// sidecarLog returns the named launch only after validating the complete name.
func sidecarLog(dataDir string) (*core.DaemonLogName, error) {
	path := core.DataLayoutAt(dataDir).DaemonLaunchSidecar()
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read daemon launch identity %s: %w", path, err)
	}
	var launch core.DaemonLaunch
	if err := json.Unmarshal(body, &launch); err != nil {
		return nil, fmt.Errorf("decode daemon launch identity %s: %w", path, err)
	}
	if launch.LogFile == nil {
		return nil, nil
	}
	name := *launch.LogFile
	parsed := core.ParseDaemonLogName(name)
	if filepath.Base(name) != name || strings.ContainsAny(name, `/\`) || parsed == nil || parsed.Crashed || parsed.Pid == nil || *parsed.Pid != launch.Pid {
		return nil, fmt.Errorf("invalid daemon launch log name %q in %s", name, path)
	}
	return parsed, nil
}

func pruneLogsSinceExcept(directory string, retain int, protectedPID *uint32, recent time.Time, current string) error {
	sidecar, err := sidecarLog(filepath.Dir(directory))
	if err != nil {
		core.DiagnosticStderr("Mjolnir could not prepare diagnostic logs: %s", err)
	}
	if sidecar != nil {
		protectedPID = nil
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return fmt.Errorf("read Mjolnir log directory %s: %w", directory, err)
	}
	type launchKey struct {
		kind    ProcessKind
		started string
		pid     uint32
	}
	type logFile struct {
		path     string
		modified time.Time
		segment  uint64
		key      *launchKey
	}
	logsByKind := map[ProcessKind][]logFile{}
	latestProtected := map[launchKey]logFile{}
	alive := map[uint32]bool{}
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(directory, name)
		if !utf8.ValidString(name) || !strings.HasPrefix(name, "mj-") || !strings.HasSuffix(name, ".log") {
			continue
		}
		kind, pid, ok := parseLogFilename(name)
		if !ok {
			kind, pid = ProcessKindCli, nil
		}
		parsed := core.ParseLogName(name)
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect Mjolnir log %s: %w", path, err)
		}
		log := logFile{path: path, modified: info.ModTime()}
		if kind != ProcessKindCrashedDaemon && pid != nil {
			log.segment = parsed.Segment
			key := launchKey{kind, parsed.Started, *pid}
			log.key = &key
			live, seen := alive[*pid]
			if !seen {
				live = (protectedPID != nil && *pid == *protectedPID) || ProcessIsAlive(*pid)
				alive[*pid] = live
			}
			inSidecar := sidecar != nil && kind == ProcessKindDaemon && parsed.Started == sidecar.Started && *pid == *sidecar.Pid
			if live || inSidecar {
				last, found := latestProtected[key]
				if !found || parsed.Segment > last.segment || (parsed.Segment == last.segment && path > last.path) {
					latestProtected[key] = log
				}
			}
		}
		logsByKind[kind] = append(logsByKind[kind], log)
	}
	for _, logs := range logsByKind {
		logs = slices.DeleteFunc(logs, func(log logFile) bool {
			return log.path == current || (log.key != nil && latestProtected[*log.key].path == log.path)
		})
		sort.Slice(logs, func(i, j int) bool {
			if logs[i].modified.Equal(logs[j].modified) {
				return logs[i].path < logs[j].path
			}
			return logs[i].modified.Before(logs[j].modified)
		})
		recentCount := 0
		for _, log := range logs {
			if !log.modified.Before(recent) {
				recentCount++
			}
		}
		keep := max(retain, min(recentCount, recentLogLimit))
		for _, log := range logs[:max(len(logs)-keep, 0)] {
			if err := removeExpiredLog(log.path); err != nil {
				return err
			}
		}
	}
	return nil
}

func removeExpiredLog(path string) error {
	err := RemoveFile(path)
	switch {
	case err == nil:
		return nil
	// Another Mjolnir process may have pruned this file after the scan.
	case errors.Is(err, fs.ErrNotExist):
		return nil
	}
	return fmt.Errorf("remove expired Mjolnir log %s: %w", path, err)
}

// RemoveFile is Rust's std::fs::remove_file: it unlinks a file or a link
// and, unlike os.Remove, never removes a directory.
func RemoveFile(path string) error {
	if err := syscall.Unlink(path); err != nil {
		return &fs.PathError{Op: "remove", Path: path, Err: err}
	}
	return nil
}

// OldestRetainedDaemonLog reads the files left by the shared log pruner.
func OldestRetainedDaemonLog(directory string) (time.Time, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return time.Time{}, err
	}
	var oldest time.Time
	for _, entry := range entries {
		kind, _, ok := parseLogFilename(entry.Name())
		if !ok || kind != ProcessKindDaemon {
			continue
		}
		parsed := core.ParseLogName(entry.Name())
		if parsed == nil {
			continue
		}
		started, ok := daemonLogStarted(parsed.Started)
		if !ok {
			continue
		}
		if oldest.IsZero() || started.Before(oldest) {
			oldest = started
		}
	}
	return oldest, nil
}
