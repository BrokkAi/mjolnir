package worker

import (
	"context"
	"errors"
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

// A page read only reads, so a stalled read never holds the worker's exit.
// Removals (acknowledged reports, and corrupt ones a finished read found)
// are joined even on disconnect, without taking the durable relay writer.
func workerLogResponse(ctx context.Context, root string, envelope core.RelayRequestEnvelope, request core.RelayRequestWorkerLogReports, frames <-chan connectionFrame) (core.RelayResponseEnvelope, *connectionFrame) {
	response := core.RelayResponseEnvelope{RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion}
	fail := func(err error) {
		response.Body = core.RelayError(core.RelayErrorCodeInternal, err.Error(), false, nil)
	}
	if len(request.Acknowledge) > 0 {
		out, interrupted := runRequestIO(ctx, frames, "worker log retirement", true, func(ctx context.Context) ([]string, error) {
			return retireWorkerLogs(ctx, root, request.Acknowledge)
		})
		if err := errors.Join(out.joinErr, out.err); err != nil {
			fail(err)
		} else {
			response.Body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadWorkerLogReports{Reports: []core.RelayWorkerLogReport{}, Acknowledged: out.value}}
		}
		return response, interrupted
	}
	out, interrupted := runRequestIO(ctx, frames, "worker log reports", false, func(ctx context.Context) (workerLogScan, error) {
		return scanWorkerLogReports(ctx, root, response, request)
	})
	if out == nil {
		return response, interrupted
	}
	if err := errors.Join(out.joinErr, out.err); err != nil {
		fail(err)
		return response, interrupted
	}
	if len(out.value.discards) > 0 && ctx.Err() == nil {
		retired, retireInterrupted := runRequestIO(ctx, frames, "worker log retirement", true, func(ctx context.Context) ([]string, error) {
			return retireWorkerLogs(ctx, root, out.value.discards)
		})
		if err := errors.Join(retired.joinErr, retired.err); err != nil {
			slog.Warn("could not discard corrupt worker log reports, will retry on attachment", "error", err)
		}
		interrupted = retireInterrupted
	}
	response.Body = core.RelayResponseBodyOk{Payload: out.value.page}
	return response, interrupted
}

// retireWorkerLogs removes the named reports and returns those it removed.
func retireWorkerLogs(ctx context.Context, root string, ids []string) ([]string, error) {
	retired := []string{}
	if err := ctx.Err(); err != nil {
		return retired, err
	}
	dir, err := core.ConfinedDirOpenRoot(filepath.Join(root, "worker-errors"))
	if err != nil || dir == nil {
		return retired, err
	}
	defer dir.Close() //nolint:errcheck // directory handle
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return retired, err
		}
		if !telemetry.ValidWorkerLogNonce(id) {
			continue
		}
		err := dir.RemoveRegularFile(id + ".json")
		if err == nil {
			retired = append(retired, id)
		} else if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("could not retire worker log report, will retry on attachment", "error", err)
		}
	}
	return retired, nil
}

// workerLogScan is a page and the corrupt or oversized reports the read
// found, which only the connection that asked removes.
type workerLogScan struct {
	page     core.RelayResponsePayloadWorkerLogReports
	discards []string
}

func scanWorkerLogReports(ctx context.Context, root string, envelope core.RelayResponseEnvelope, request core.RelayRequestWorkerLogReports) (workerLogScan, error) {
	scan := workerLogScan{page: core.RelayResponsePayloadWorkerLogReports{Reports: []core.RelayWorkerLogReport{}, Acknowledged: []string{}}}
	page := &scan.page
	dir, err := core.ConfinedDirOpenRoot(filepath.Join(root, "worker-errors"))
	if err != nil || dir == nil {
		return scan, err
	}
	defer dir.Close() //nolint:errcheck // directory handle
	nonce := func(name string) string {
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !telemetry.ValidWorkerLogNonce(id) {
			return ""
		}
		return id
	}
	names, err := dir.ReadNames()
	if err != nil {
		return scan, err
	}
	slices.Sort(names)
	envelope.Body = core.RelayResponseBodyOk{Payload: *page}
	empty, err := encodeResponse(&envelope)
	if err != nil {
		return scan, err
	}
	size := len(empty)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return scan, err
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
			scan.discards = append(scan.discards, id)
			continue
		}
		encoded, err := encodeFrame(report)
		if err != nil {
			return scan, err
		}
		n := len(encoded) - 1 // only the enclosing frame has a newline
		if len(empty)+n > core.MaxFrameBytes {
			slog.Warn("discarding worker log report larger than a relay frame", "nonce", id)
			scan.discards = append(scan.discards, id)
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
	return scan, nil
}
