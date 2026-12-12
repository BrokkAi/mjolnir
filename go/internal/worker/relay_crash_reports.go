package worker

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// crashReports answers crash_reports. A call that acknowledges does only
// that: each acknowledged attempt's file becomes worker-crash.previous.txt,
// and the rename decides which caller logs a crash, so two attachments at
// once cannot both log it, and nothing after a rename can fail the call. A
// call with nothing to acknowledge reports the other attempts' files that
// hold a crash and deletes those with only a header.
func (r *DurableRelay) crashReports(ack []string) (core.RelayResponsePayloadCrashReports, error) {
	result := core.RelayResponsePayloadCrashReports{Reports: []core.RelayCrashReport{}, Acknowledged: []string{}}
	current := ""
	if r.rootOwner != nil {
		current = r.rootOwner.Attempt()
	}
	for _, id := range ack {
		if id == current || core.ValidateSessionID(id) != nil {
			continue
		}
		err := os.Rename(filepath.Join(r.root, "worker-crash-"+id+".txt"), filepath.Join(r.root, "worker-crash.previous.txt"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			// The file stays and is reported again; the acknowledgements
			// already made must still reach the daemon.
			slog.Warn("could not retire worker crash file", "attempt", id, "error", err)
			continue
		}
		result.Acknowledged = append(result.Acknowledged, id)
	}
	if len(ack) > 0 {
		return result, nil
	}
	entries, err := os.ReadDir(r.root)
	if err != nil {
		return result, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "worker-crash-") || !strings.HasSuffix(name, ".txt") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimPrefix(name, "worker-crash-"), ".txt")
		if id == current || core.ValidateSessionID(id) != nil {
			continue
		}
		path := filepath.Join(r.root, name)
		sample, err := readCrashSample(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			// One bad file must not hide the others; it is tried again at
			// the next attachment.
			slog.Warn("could not read worker crash file", "attempt", id, "error", err)
			continue
		}
		if _, crashed := telemetry.CrashCategory(sample); !crashed {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Warn("could not delete worker crash file", "attempt", id, "error", err)
			}
			continue
		}
		result.Reports = append(result.Reports, core.RelayCrashReport{Attempt: id, Sample: string(sample)})
	}
	return result, nil
}

// readCrashSample returns the first 4 KiB of a crash file, the sample
// telemetry.CrashCategory reads.
func readCrashSample(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	sample, err := io.ReadAll(io.LimitReader(f, 4096))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return sample, err
}
