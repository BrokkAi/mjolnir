package cli

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
			if err := traceReadLog(path, filepath.ToSlash(rel), sessionID, worker, &logs); err != nil {
				return err
			}
		}
		return nil
	}
	if err := readDir(layout.LogsDir(), false); err != nil {
		return nil, err
	}
	if err := readDir(layout.WorkerRoot(sessionID), true); err != nil {
		return nil, err
	}
	return logs, nil
}

func traceReadLog(path, name, sessionID string, worker bool, logs *[]traceLog) error {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	reader := bufio.NewReader(file)
	var current *traceLog
	var body strings.Builder
	flush := func() {
		if current != nil {
			current.Text = body.String()
			if worker || traceHasSessionField(current.Text, sessionID) {
				*logs = append(*logs, *current)
			}
			current = nil
			body.Reset()
		}
	}
	for line := 1; ; line++ {
		text, readErr := reader.ReadString('\n')
		if len(text) > 0 {
			text = strings.TrimSuffix(strings.TrimSuffix(text, "\n"), "\r")
			stamp, rest, found := strings.Cut(text, " ")
			at, parseErr := time.Parse(time.RFC3339Nano, stamp)
			if found && parseErr == nil {
				flush()
				current = &traceLog{Time: at, File: name, Line: line}
				body.WriteString(strings.TrimLeft(rest, " "))
			} else if current != nil {
				body.WriteByte('\n')
				body.WriteString(text)
			} else if worker {
				current = &traceLog{File: name, Line: line}
				body.WriteString(text)
			}
		}
		if readErr != nil {
			flush()
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

// Quoted log values escape newlines, so each physical line can be scanned
// independently even when an error's display text has an unbalanced quote.
func traceHasSessionField(text, sessionID string) bool {
	if !strings.Contains(text, sessionID) {
		return false
	}
	quoted := core.RustDebugString(sessionID)
	for _, line := range strings.Split(text, "\n") {
		if traceLineHasSessionField(line, sessionID, quoted) {
			return true
		}
	}
	return false
}

// Only examine tokens outside quoted strings, including escaped quotes.
func traceLineHasSessionField(text, sessionID, quoted string) bool {
	for i := 0; i < len(text); {
		for i < len(text) && text[i] == ' ' {
			i++
		}
		start := i
		inQuote := false
		for i < len(text) && (inQuote || text[i] != ' ') {
			if inQuote && text[i] == '\\' && i+1 < len(text) {
				i += 2
				continue
			}
			if text[i] == '"' {
				inQuote = !inQuote
			}
			i++
		}
		key, value, found := strings.Cut(text[start:i], "=")
		if found && (key == "session_id" || strings.HasSuffix(key, "_session_id")) && (value == sessionID || value == quoted) {
			return true
		}
	}
	return false
}
