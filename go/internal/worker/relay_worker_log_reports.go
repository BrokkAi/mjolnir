package worker

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// workerLogIOHook runs before each report read and removal in tests.
var workerLogIOHook atomic.Pointer[func()]

type workerLogReportKey struct {
	root string
	id   string
}

// workerLogRemovals serializes concurrent removals of the same report within
// this worker without blocking unrelated reports. On macOS and Windows,
// overlapping removals of the same regular file can both report success,
// which would double-acknowledge a single report.
var workerLogRemovals struct {
	mu       sync.Mutex
	inFlight map[workerLogReportKey]chan struct{}
}

func claimWorkerLogRemoval(ctx context.Context, root, id string) (func(), error) {
	key := workerLogReportKey{root: filepath.Clean(root), id: id}
	for {
		workerLogRemovals.mu.Lock()
		wait := workerLogRemovals.inFlight[key]
		if wait == nil {
			if err := ctx.Err(); err != nil {
				workerLogRemovals.mu.Unlock()
				return nil, err
			}
			done := make(chan struct{})
			if workerLogRemovals.inFlight == nil {
				workerLogRemovals.inFlight = make(map[workerLogReportKey]chan struct{})
			}
			workerLogRemovals.inFlight[key] = done
			workerLogRemovals.mu.Unlock()
			return func() {
				workerLogRemovals.mu.Lock()
				delete(workerLogRemovals.inFlight, key)
				close(done)
				workerLogRemovals.mu.Unlock()
			}, nil
		}
		workerLogRemovals.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Worker log I/O is optional, so the worker's exit never waits for it: a
// stalled read or removal is abandoned when the connection or worker stops.
// A removal still in the kernel can only unlink a report the daemon already
// spooled or this request proved corrupt.
func workerLogResponse(ctx context.Context, root string, envelope core.RelayRequestEnvelope, request core.RelayRequestWorkerLogReports, frames <-chan connectionFrame) (core.RelayResponseEnvelope, *connectionFrame) {
	response := core.RelayResponseEnvelope{RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion}
	out, interrupted := runRequestIO(ctx, frames, "worker log reports", false, func(ctx context.Context) (core.RelayResponsePayloadWorkerLogReports, error) {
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
	if err := ctx.Err(); err != nil {
		return page, err
	}
	dir, err := core.ConfinedDirOpenRoot(filepath.Join(root, "worker-errors"))
	if err != nil || dir == nil {
		return page, err
	}
	defer dir.Close() //nolint:errcheck // directory handle
	remove := func(id string) (bool, error) {
		if hook := workerLogIOHook.Load(); hook != nil {
			(*hook)()
		}
		release, err := claimWorkerLogRemoval(ctx, root, id)
		if err != nil {
			return false, err
		}
		defer release()
		err = dir.RemoveRegularFile(id + ".json")
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("could not retire worker log report, will retry on attachment", "error", err)
		}
		return err == nil, nil
	}
	if len(request.Acknowledge) > 0 {
		for _, id := range request.Acknowledge {
			if !telemetry.ValidWorkerLogNonce(id) {
				continue
			}
			removed, err := remove(id)
			if err != nil {
				return page, err
			}
			if removed {
				page.Acknowledged = append(page.Acknowledged, id)
			}
		}
		return page, nil
	}
	nonce := func(name string) string {
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !telemetry.ValidWorkerLogNonce(id) {
			return ""
		}
		return id
	}
	names, err := dir.ReadNames()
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
		if hook := workerLogIOHook.Load(); hook != nil {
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
			if _, err := remove(id); err != nil {
				return page, err
			}
			continue
		}
		encoded, err := encodeFrame(report)
		if err != nil {
			return page, err
		}
		n := len(encoded) - 1 // only the enclosing frame has a newline
		if len(empty)+n > core.MaxFrameBytes {
			slog.Warn("discarding worker log report larger than a relay frame", "nonce", id)
			if _, err := remove(id); err != nil {
				return page, err
			}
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
