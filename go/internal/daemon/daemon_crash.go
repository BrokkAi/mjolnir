package daemon

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// setupDaemonCrashCapture runs only while this daemon owns the store.
func setupDaemonCrashCapture(ctx context.Context, logs string, logFile *string) {
	current := ""
	if logFile == nil {
		slog.Warn("could not set up daemon crash capture", "error", "daemon log name unavailable")
	} else if parsed := core.ParseDaemonLogName(filepath.Base(*logFile)); parsed == nil || parsed.Pid == nil || parsed.Crashed {
		slog.Warn("could not set up daemon crash capture", "error", "invalid daemon log name")
	} else {
		key := fmt.Sprintf("mj-daemon-%s-%d", parsed.Started, *parsed.Pid)
		current = key + ".crash"
		header := telemetry.NewCrashHeader("daemon", key)
		decision := telemetry.StartDecision()
		header.Capture, header.Consent = decision.Capture(), decision.Consent
		if err := telemetry.OpenCrashFile(filepath.Join(logs, current), header, false); err != nil {
			slog.Warn("could not set up daemon crash capture", "error", err)
		}
	}
	entries, err := os.ReadDir(logs)
	if err != nil {
		slog.Warn("could not scan daemon crash files", "error", err)
		return
	}
	type handledFile struct {
		name string
		info os.FileInfo
	}
	var handled []handledFile
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "mj-daemon-") {
			continue
		}
		path := filepath.Join(logs, name)
		if strings.HasSuffix(name, ".crash") && name != current {
			file, err := os.Open(path)
			if err != nil {
				slog.Warn("could not read daemon crash file", "file", path, "error", err)
				continue
			}
			sample, err := io.ReadAll(io.LimitReader(file, 4096))
			closeErr := file.Close()
			if err == nil {
				err = closeErr
			}
			if err != nil {
				slog.Warn("could not read daemon crash file", "file", path, "error", err)
				continue
			}
			category, hasCrash := telemetry.CrashCategory(sample)
			if !hasCrash {
				if err := os.Remove(path); err != nil {
					slog.Warn("could not remove empty daemon crash file", "file", path, "error", err)
				}
				continue
			}
			decision := telemetry.StartDecision()
			if decision.Unavailable {
				continue
			}
			if event, destination, ok := telemetry.CrashEvent(sample, "daemon", decision); ok {
				if err := telemetry.WriteActive(ctx, event, destination); err != nil {
					continue
				}
			}
			if err := os.Rename(path, path+".handled"); err != nil {
				slog.Warn("could not mark daemon crash file handled", "file", path, "error", err)
				continue
			}
			name += ".handled"
			path += ".handled"
			slog.Error("previous daemon crashed", slog.String("file", path), slog.String("category", category), telemetry.DoNotReport())
		}
		if strings.HasSuffix(name, ".crash.handled") {
			info, err := os.Stat(path)
			if err != nil {
				slog.Warn("could not inspect daemon crash file", "file", path, "error", err)
				continue
			}
			handled = append(handled, handledFile{name, info})
		}
	}
	sort.Slice(handled, func(i, j int) bool {
		if handled[i].info.ModTime().Equal(handled[j].info.ModTime()) {
			return handled[i].name < handled[j].name
		}
		return handled[i].info.ModTime().Before(handled[j].info.ModTime())
	})
	for _, file := range handled[:max(0, len(handled)-client.RetainedLogs)] {
		path := filepath.Join(logs, file.name)
		if err := os.Remove(path); err != nil {
			slog.Warn("could not prune daemon crash file", "file", path, "error", err)
		}
	}
}
