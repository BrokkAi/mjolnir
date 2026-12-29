package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

var workerLogReadHook atomic.Pointer[func()]

// Page reads may remove corrupt reports. Join those and acknowledgements
// even on disconnect, without taking the durable relay writer.
func workerLogResponse(ctx context.Context, root string, envelope core.RelayRequestEnvelope, request core.RelayRequestWorkerLogReports, frames <-chan connectionFrame) (core.RelayResponseEnvelope, *connectionFrame) {
	response := core.RelayResponseEnvelope{RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion}
	out, interrupted := runRequestIO(ctx, frames, "worker log reports", !request.Probe, func(ctx context.Context) (core.RelayResponsePayloadWorkerLogReports, error) {
		return workerLogReports(ctx, root, response, request)
	})
	if out != nil {
		if err := errors.Join(out.joinErr, out.err); err != nil {
			response.Body = core.RelayError(core.RelayErrorCodeInternal, err.Error(), false, nil)
		} else {
			response.Body = core.RelayResponseBodyOk{Payload: out.value}
		}
	}
	return response, interrupted
}

func workerLogReports(ctx context.Context, root string, envelope core.RelayResponseEnvelope, request core.RelayRequestWorkerLogReports) (core.RelayResponsePayloadWorkerLogReports, error) {
	page := core.RelayResponsePayloadWorkerLogReports{Reports: []core.RelayWorkerLogReport{}, Acknowledged: []string{}}
	dir, err := core.ConfinedDirOpenRoot(filepath.Join(root, "worker-errors"))
	if err != nil || dir == nil {
		return page, err
	}
	defer dir.Close() //nolint:errcheck // directory handle
	nonce := func(name string) string {
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !telemetry.ValidWorkerLogNonce(id) {
			return ""
		}
		return id
	}
	if request.Probe {
		for ctx.Err() == nil {
			names, err := dir.ReadNames(1)
			if errors.Is(err, io.EOF) {
				return page, nil
			}
			if err != nil {
				return page, err
			}
			if nonce(names[0]) != "" {
				page.Pending = true
				return page, nil
			}
		}
		return page, ctx.Err()
	}
	remove := func(name string) bool {
		err := dir.RemoveRegularFile(name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("could not retire worker log report, will retry on attachment", "error", err)
		}
		return err == nil
	}
	if len(request.Acknowledge) > 0 {
		for _, id := range request.Acknowledge {
			if telemetry.ValidWorkerLogNonce(id) && remove(id+".json") {
				page.Acknowledged = append(page.Acknowledged, id)
			}
		}
		return page, nil
	}
	names, err := dir.ReadNames(-1)
	if err != nil {
		return page, err
	}
	slices.Sort(names)
	envelope.Body = core.RelayResponseBodyOk{Payload: page}
	empty, err := encodeResponse(&envelope)
	if err != nil {
		return page, err
	}
	size := len(empty)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return page, err
		}
		id := nonce(name)
		if id == "" || id <= request.After {
			continue
		}
		if hook := workerLogReadHook.Load(); hook != nil {
			(*hook)()
		}
		data, err := dir.ReadBytesLimit(name, core.MaxFrameBytes+1)
		if err != nil {
			slog.Warn("could not read worker log report, will retry on attachment", "error", err)
			continue
		}
		if data == nil {
			continue
		}
		var report core.RelayWorkerLogReport
		if len(data) > core.MaxFrameBytes || core.SerdeDecodeStruct(data, &report, true) != nil || report.Nonce != id {
			slog.Warn("discarding corrupt worker log report", "nonce", id)
			remove(name)
			continue
		}
		encoded, err := encodeFrame(report)
		if err != nil {
			return page, err
		}
		n := len(encoded) - 1 // only the enclosing frame has a newline
		if len(empty)+n > core.MaxFrameBytes {
			slog.Warn("discarding worker log report larger than a relay frame", "nonce", id)
			remove(name)
			continue
		}
		if len(page.Reports) > 0 {
			n++
		}
		if size+n > core.MaxFrameBytes {
			break
		}
		page.Reports = append(page.Reports, report)
		size += n
	}
	return page, nil
}
