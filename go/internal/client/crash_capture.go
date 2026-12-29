package client

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

type crashCapture struct {
	dir, process string
	id           core.WorkerIdentity
	// handoff is handoffIdle, handoffRunning or handoffDone. Only a daemon's
	// deliberate policy answer ends the process's handoffs, so a failed
	// request is tried again at the next connection.
	handoff atomic.Int32
	// mu guards active, the file the runtime writes crashes to; "" once the
	// process finished normally.
	mu     sync.Mutex
	active string
}

const (
	handoffIdle int32 = iota
	handoffRunning
	handoffDone
)

var registeredCrash atomic.Pointer[crashCapture]

// StartCrashCapture registers an off header until a daemon supplies its policy.
func StartCrashCapture(kind ProcessKind) {
	id, err := core.CurrentWorkerIdentity()
	if err != nil {
		slog.Warn("identify client crash writer", "error", err)
		return
	}
	c := &crashCapture{dir: core.CurrentDataLayout().LogsDir(), process: kind.label(), id: id}
	if path, ok := c.open(telemetry.ClientCrashPolicy{Capture: telemetry.CaptureOff}); ok {
		c.active = path
		registeredCrash.Store(c)
	}
}

// FinishCrashCapture stops capture after a normal exit and removes the file,
// which holds no crash. It must not run while a panic unwinds: the runtime
// writes the crash after deferred calls.
func FinishCrashCapture() {
	c := registeredCrash.Load()
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == "" {
		return
	}
	if err := debug.SetCrashOutput(nil, debug.CrashOptions{}); err != nil {
		slog.Warn("stop client crash capture", "error", err)
		return
	}
	if err := removeExpiredLog(c.active); err != nil {
		slog.Warn("remove client crash file", "error", err)
	}
	c.active = ""
}

func (c *crashCapture) open(policy telemetry.ClientCrashPolicy) (string, bool) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		slog.Warn("generate crash launch", "error", err)
		return "", false
	}
	nonce := core.LowerHex(random[:])
	name := fmt.Sprintf("mj-%s-%d-%d-%s.crash", c.process, c.id.Pid, c.id.Start, nonce)
	h := telemetry.NewCrashHeader(c.process, nonce)
	h.Capture, h.Consent, h.InstanceID = policy.Capture, policy.Consent, policy.InstanceID
	path := filepath.Join(c.dir, name)
	if err := telemetry.OpenCrashFile(path, h, false); err != nil {
		slog.Warn("open client crash file", "error", err)
		return "", false
	}
	return path, true
}

// capture replaces the off registration with one under the daemon's policy,
// unless the process already finished.
func (c *crashCapture) capture(policy telemetry.ClientCrashPolicy) {
	// Hash the executable before taking the lock, so a normal exit never
	// waits for it.
	telemetry.CrashExecutable()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == "" {
		return
	}
	path, ok := c.open(policy)
	if !ok {
		return
	}
	// The runtime now writes crashes to the new file only.
	if err := removeExpiredLog(c.active); err != nil {
		slog.Warn("remove superseded client crash file", "error", err)
	}
	c.active = path
}

func scheduleCrashHandoff(baseURL, token string, lease *SshLease) {
	c := registeredCrash.Load()
	if c == nil || !c.handoff.CompareAndSwap(handoffIdle, handoffRunning) {
		return
	}
	go func() {
		defer runtime.KeepAlive(lease)
		defer func() {
			// A panicking handoff stays running and is not tried again.
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("client crash handoff panicked", "panic", p.Error(), "stack", p.Stack)
			}
		}()
		c.finishHandoff(c.runHandoff(baseURL, token))
	}()
}

func (c *crashCapture) finishHandoff(answered bool) {
	if answered {
		c.handoff.Store(handoffDone)
	} else {
		c.handoff.Store(handoffIdle)
	}
}

// RunCrashHandoffForTest runs a handoff synchronously and reports whether it
// ran. In the registered capture's own directory it follows the same states
// as a handoff after a connection; elsewhere it scans a fixture directory.
func RunCrashHandoffForTest(dir, baseURL, token string) bool {
	c := registeredCrash.Load()
	if c == nil || c.dir != dir {
		(&crashCapture{dir: dir}).runHandoff(baseURL, token)
		return true
	}
	if !c.handoff.CompareAndSwap(handoffIdle, handoffRunning) {
		return false
	}
	c.finishHandoff(c.runHandoff(baseURL, token))
	return true
}

const clientCrashPath = "/api/v1/telemetry/client-crash"

// runHandoff reports whether this process needs no further handoff: the
// daemon answered with a policy, or the environment forbids reporting.
func (c *crashCapture) runHandoff(baseURL, token string) bool {
	var policy telemetry.ClientCrashPolicy
	var httpClient *HttpDaemonClient
	vetoed := telemetry.EnvironmentVetoes(os.Getenv)
	if !vetoed {
		var err error
		httpClient, err = NewHttpDaemonClient(baseURL, token)
		if err == nil {
			policy, err = HttpPostJSON[telemetry.ClientCrashPolicy](context.Background(), httpClient, clientCrashPath, telemetry.ClientCrashRequest{})
		}
		if err != nil {
			slog.Debug("query client crash policy", "error", err)
			policy = telemetry.ClientCrashPolicy{}
		}
	}
	// Without the daemon's identity a policy cannot be bound to crash files.
	if policy.Unavailable || policy.InstanceID == "" {
		policy = telemetry.ClientCrashPolicy{}
	}
	answered := vetoed || policy.Capture != ""
	if c.process != "" && (policy.Capture == telemetry.CaptureLocal || policy.Capture == telemetry.CaptureUpload) {
		c.capture(policy)
	}

	entries, err := os.ReadDir(c.dir)
	if err != nil {
		slog.Warn("scan client crash files", "error", err)
		return answered
	}
	handled := map[string][]os.FileInfo{}
	for _, entry := range entries {
		name, done := strings.CutSuffix(entry.Name(), ".handled")
		id, kind, nonce, ok := parseClientCrash(name)
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(c.dir, entry.Name())
		if !done {
			alive, err := id.IsAlive()
			if alive || err != nil {
				continue
			}
			if !processCrashFile(path, kind, nonce, httpClient, policy) {
				continue
			}
			path += ".handled"
		}
		info, err := os.Lstat(path)
		if err == nil && info.Mode().IsRegular() {
			handled[kind] = append(handled[kind], info)
		}
	}
	for _, files := range handled {
		sort.Slice(files, func(i, j int) bool {
			if files[i].ModTime().Equal(files[j].ModTime()) {
				return files[i].Name() < files[j].Name()
			}
			return files[i].ModTime().Before(files[j].ModTime())
		})
		for _, file := range files[:max(0, len(files)-RetainedLogs)] {
			if err := removeExpiredLog(filepath.Join(c.dir, file.Name())); err != nil {
				slog.Warn("prune client crash", "error", err)
			}
		}
	}
	return answered
}

var crashName = regexp.MustCompile(`^mj-(cli|tui)-([1-9][0-9]*)-([0-9]+)-([0-9a-f]{32})\.crash$`)

func parseClientCrash(name string) (core.WorkerIdentity, string, string, bool) {
	m := crashName.FindStringSubmatch(name)
	if m == nil {
		return core.WorkerIdentity{}, "", "", false
	}
	pid, e1 := strconv.ParseUint(m[2], 10, 32)
	start, e2 := strconv.ParseUint(m[3], 10, 64)
	return core.WorkerIdentity{Pid: uint32(pid), Start: start}, m[1], m[4], e1 == nil && e2 == nil
}

// processCrashFile returns true only to the client that retired the file.
func processCrashFile(path, process, nonce string, c *HttpDaemonClient, policy telemetry.ClientCrashPolicy) bool {
	f, err := os.Open(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("open previous client crash", "error", err)
		}
		return false
	}
	sample, err := io.ReadAll(io.LimitReader(f, telemetry.CrashSampleSize))
	_ = f.Close()
	if err != nil {
		slog.Warn("read previous client crash", "error", err)
		return false
	}
	report, category, verdict := telemetry.ReadClientCrash(sample, process, nonce)
	switch verdict {
	case telemetry.ClientCrashRetire:
		// No report is needed before retirement.
	case telemetry.ClientCrashEmpty:
		if err := removeExpiredLog(path); err != nil {
			slog.Warn("remove empty client crash", "error", err)
		}
		return false
	case telemetry.ClientCrashReport:
		// Only the daemon whose policy covered the crash may take or decline
		// it; another daemon, or an unknown one, leaves it untouched.
		if policy.InstanceID == "" || report.InstanceID != policy.InstanceID {
			return false
		}
		switch policy.Capture {
		case telemetry.CaptureLocal, telemetry.CaptureUpload:
			reply, err := HttpPostJSON[telemetry.ClientCrashPolicy](context.Background(), c, clientCrashPath, telemetry.ClientCrashRequest{Report: &report})
			if err != nil || (reply.Outcome != "recorded" && reply.Outcome != "discarded") {
				slog.Warn("keeping client crash for next run", "error", err, "outcome", reply.Outcome)
				return false
			}
		case telemetry.CaptureOff:
		default:
			return false
		}
	}
	if err := os.Rename(path, path+".handled"); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("retire client crash", "error", err)
		}
		return false
	}
	slog.Error("previous Mjolnir client crashed", slog.String("file", path), slog.String("category", category), telemetry.DoNotReport())
	return true
}
