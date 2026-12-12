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
func (r *DurableRelay) crashReports(envelope *core.RelayRequestEnvelope, request core.RelayRequestCrashReports) (core.RelayResponsePayloadCrashReports, error) {
	result := core.RelayResponsePayloadCrashReports{Reports: []core.RelayCrashReport{}, Acknowledged: []string{}}
	current := ""
	if r.rootOwner != nil {
		current = r.rootOwner.Attempt()
	}
	for _, id := range request.Acknowledge {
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
	if len(request.Acknowledge) > 0 {
		return result, nil
	}
	encoded, err := core.SerdeJSON(core.RelayResponseEnvelope{
		RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion,
		Body: core.RelayResponseBodyOk{Payload: result},
	})
	if err != nil {
		return result, err
	}
	frameSize := len(encoded) + 1 // newline-delimited relay frame
	cursor := ""
	if request.After != "" {
		cursor = "worker-crash-" + request.After + ".txt"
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
		if cursor != "" && name <= cursor {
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
		report := core.RelayCrashReport{Attempt: id, Sample: string(sample)}
		encoded, err := core.SerdeJSON(report)
		if err != nil {
			return result, err
		}
		extra := len(encoded)
		if len(result.Reports) > 0 {
			extra++ // the comma between array members
		}
		if frameSize+extra > core.MaxFrameBytes && len(result.Reports) > 0 {
			break
		}
		result.Reports = append(result.Reports, report)
		frameSize += extra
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
