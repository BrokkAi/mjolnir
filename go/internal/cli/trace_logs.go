package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/logfmt"
)

type traceLog struct {
	Time time.Time `json:"-"`
	File string    `json:"file"`
	Line int       `json:"line"`
	Text string    `json:"text"`
}

// traceLogs reads controller records attributed to this session and the
// session's local worker diagnostics. The caller validates sessionID.
func traceLogs(dataDir, sessionID string) ([]traceLog, error) {
	layout := core.DataLayoutAt(dataDir)
	var logs []traceLog
	readDir := func(dir string, worker bool) error {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if worker {
				id, launch := strings.CutPrefix(name, "worker-launch-")
				id, suffix := strings.CutSuffix(id, ".log")
				if name != "worker.log" && name != "worker.previous.log" && !(launch && suffix && id != "") {
					continue
				}
			} else {
				parsed := core.ParseLogName(name)
				if parsed == nil || (parsed.Kind != nil && *parsed.Kind != "daemon" && *parsed.Kind != "cli" && *parsed.Kind != "tui") {
					continue
				}
			}
			info, err := entry.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				continue
			}
			path := filepath.Join(dir, name)
			rel, err := filepath.Rel(dataDir, path)
			if err != nil {
				return err
			}
			if err := traceReadLog(path, filepath.ToSlash(rel), sessionID, worker, &logs, os.Stderr); err != nil {
				return err
			}
		}
		return nil
	}
	if err := readDir(layout.LogsDir(), false); err != nil {
		return nil, err
	}
	workerRoot := layout.WorkerRoot(sessionID)
	previousPath := filepath.Join(workerRoot, "worker.previous.log")
	// A fresh Unix worker replaces the previous log before truncating its log.
	previousLog := func() (os.FileInfo, error) {
		info, err := os.Lstat(previousPath)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return info, err
	}
	previous, err := previousLog()
	if err != nil {
		return nil, err
	}
	workerStart := len(logs)
	if err := readDir(workerRoot, true); err != nil {
		return nil, err
	}
	after, err := previousLog()
	if err != nil {
		return nil, err
	}
	if (previous == nil) != (after == nil) || (previous != nil && after != nil && !os.SameFile(previous, after)) {
		logs = logs[:workerStart]
		_, _ = fmt.Fprintln(os.Stderr, l10n.T("Skipped worker logs because the worker restarted during the trace."))
	}
	return logs, nil
}

func traceReadLog(path, name, sessionID string, worker bool, logs *[]traceLog, warnings io.Writer) error {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	reader := bufio.NewReader(io.LimitReader(file, info.Size()))
	dropped := false
	noticeDropped := func(text string) bool {
		if !core.IsDroppedLogSummary(text) {
			return false
		}
		if !dropped {
			_, _ = fmt.Fprintln(warnings, l10n.F("%s reports dropped log lines. The trace may be incomplete.", core.SanitizeTerminalText(name)))
			dropped = true
		}
		return true
	}
	marked := false
	for line := 1; ; line++ {
		text, err := reader.ReadString('\n')
		if worker {
			if len(text) > 0 {
				*logs = append(*logs, traceLog{File: name, Line: line, Text: strings.TrimSuffix(text, "\n")})
			}
		} else {
			if line == 1 {
				marked = text == core.DiagnosticLogHeader
			}
			if !marked && strings.Contains(text, sessionID) {
				_, _ = fmt.Fprintln(warnings, l10n.F("Skipped older records in %s because their session could not be determined.", core.SanitizeTerminalText(name)))
				return nil
			} else if marked && line > 1 && len(text) > 0 && !noticeDropped(text) {
				if at, rest, found := logfmt.ParseControllerRecord(text, sessionID); found {
					*logs = append(*logs, traceLog{Time: at, File: name, Line: line, Text: rest})
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
