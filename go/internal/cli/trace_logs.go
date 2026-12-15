package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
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
	if err := readDir(layout.WorkerRoot(sessionID), true); err != nil {
		return nil, err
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
	reader := bufio.NewReader(file)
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
	var current *traceLog
	var body strings.Builder
	flush := func() {
		if current != nil {
			current.Text = body.String()
			*logs = append(*logs, *current)
			current = nil
			body.Reset()
		}
	}
	marked := false
	for line := 1; ; line++ {
		text, err := reader.ReadString('\n')
		if line == 1 {
			marked = text == core.DiagnosticLogHeader
		}
		if !marked {
			if worker && len(text) > 0 {
				_, _ = fmt.Fprintln(warnings, l10n.F("Skipped %s because the older log format has no reliable record boundaries.", core.SanitizeTerminalText(name)))
				return nil
			}
			if !worker && strings.Contains(text, sessionID) {
				_, _ = fmt.Fprintln(warnings, l10n.F("Skipped older records in %s because their session could not be determined.", core.SanitizeTerminalText(name)))
				return nil
			}
		} else if line > 1 && len(text) > 0 {
			if noticeDropped(text) {
				flush()
			} else {
				complete := strings.HasSuffix(text, "\n")
				text = strings.TrimSuffix(strings.TrimSuffix(text, "\n"), "\r")
				at, rest, found := logfmt.ParseHeader(text)
				if found && complete {
					flush()
					if worker || traceHasSessionField(rest, sessionID) {
						*logs = append(*logs, traceLog{Time: at, File: name, Line: line, Text: rest})
					}
				} else if worker {
					if current == nil {
						current = &traceLog{File: name, Line: line}
					} else {
						body.WriteByte('\n')
					}
					body.WriteString(text)
				}
			}
		}
		if err != nil {
			flush()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

var traceLogToken = regexp.MustCompile(`(?:[^ "=]+=)?"(?:\\.|[^"\\])*"(?: |$)|[^ ]+`)

func traceHasSessionField(text, sessionID string) bool {
	if !strings.Contains(text, sessionID) {
		return false
	}
	for _, token := range traceLogToken.FindAllString(text, -1) {
		key, value, found := strings.Cut(strings.TrimSuffix(token, " "), "=")
		if !found || (key != "session_id" && !strings.HasSuffix(key, "_session_id")) {
			continue
		}
		if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
			value = value[1 : len(value)-1]
		}
		if value == sessionID {
			return true
		}
	}
	return false
}
