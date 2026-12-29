package client

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// crashCapture is this process's one owner of client crash capture: the
// file the runtime writes crashes to, and the observation of the daemon
// start whose policy that file follows.
type crashCapture struct {
	dir, process string
	id           core.WorkerIdentity
	// ctx ends when the process finishes normally; every attempt runs
	// under it.
	ctx    context.Context
	cancel context.CancelFunc

	mu sync.Mutex
	// off is the capture-off file registered at start, kept open so the
	// runtime can switch back to it; nil when it could not be created.
	off     *os.File
	offPath string
	// enabled is the registered file of a daemon start's local or upload
	// policy, "" while the runtime writes to off.
	enabled string
	// current observes the daemon start whose policy capture follows or
	// is being asked; nil before the first or after a failed attempt.
	current *crashObservation
	// vetoed: DO_NOT_TRACK or CI forbids reporting for the whole process.
	vetoed bool
	// closed: the process finished normally.
	closed bool
}

// crashDaemon names one daemon start reached through one connection. The
// weak pointer names the SSH forward without keeping it open.
type crashDaemon struct {
	instance string
	lease    weak.Pointer[SshLease]
}

// crashObservation is one daemon start's policy: pending while its attempt
// asks for it, applied once capture follows the answer.
type crashObservation struct {
	daemon  crashDaemon
	cancel  context.CancelFunc
	applied bool
}

// crashEndpoint is what an attempt needs from the connection that observed
// the daemon, copied so the attempt never reads the client, which its owner
// may close or replace.
type crashEndpoint struct {
	identity DaemonIdentity
	ssh      bool
	lease    *SshLease
	pid      uint32
}

var registeredCrash atomic.Pointer[crashCapture]

// StartCrashCapture registers an off header until a daemon supplies its
// policy. When the first file cannot be created, the owner still waits for
// a daemon's policy, so capture can start once the disk recovers.
func StartCrashCapture(kind ProcessKind) {
	id, err := core.CurrentWorkerIdentity()
	if err != nil {
		slog.Warn("identify client crash writer", "error", err)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &crashCapture{dir: core.CurrentDataLayout().LogsDir(), process: kind.label(), id: id, ctx: ctx, cancel: cancel}
	if path, f, ok := c.create(telemetry.ClientCrashPolicy{Capture: telemetry.CaptureOff}); ok {
		if err := telemetry.RegisterCrashFile(f); err != nil {
			slog.Warn("register client crash file", "error", err)
			_ = f.Close()
			_ = removeExpiredLog(path)
		} else {
			c.off, c.offPath = f, path
		}
	}
	registeredCrash.Store(c)
}

// FinishCrashCapture stops capture after a normal exit, cancels any attempt
// without waiting for it, and removes the files, which hold no crash. It
// must not run while a panic unwinds: the runtime writes the crash after
// deferred calls.
func FinishCrashCapture() {
	c := registeredCrash.Load()
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.cancel()
	var files []string
	if err := telemetry.StopCrashCapture(); err != nil {
		// The runtime may still write to a file; keep both.
		slog.Warn("stop client crash capture", "error", err)
	} else {
		files = []string{c.enabled, c.offPath}
	}
	if c.off != nil {
		_ = c.off.Close()
	}
	c.off, c.offPath, c.enabled = nil, "", ""
	c.mu.Unlock()
	for _, path := range files {
		if path == "" {
			continue
		}
		if err := removeExpiredLog(path); err != nil {
			slog.Warn("remove client crash file", "error", err)
		}
	}
}

// create writes a new crash file under policy, not yet registered.
func (c *crashCapture) create(policy telemetry.ClientCrashPolicy) (string, *os.File, bool) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		slog.Warn("generate crash launch", "error", err)
		return "", nil, false
	}
	nonce := core.LowerHex(random[:])
	name := fmt.Sprintf("mj-%s-%d-%d-%s.crash", c.process, c.id.Pid, c.id.Start, nonce)
	h := telemetry.NewCrashHeader(c.process, nonce)
	h.Capture, h.Consent, h.InstanceID = policy.Capture, policy.Consent, policy.InstanceID
	path := filepath.Join(c.dir, name)
	f, err := telemetry.CreateCrashFile(path, h)
	if err != nil {
		slog.Warn("open client crash file", "error", err)
		return "", nil, false
	}
	return path, f, true
}

// observeDaemon is called after a daemon answered Identity on a connection.
// It never waits.
func observeDaemon(endpoint crashEndpoint) {
	if c := registeredCrash.Load(); c != nil {
		c.observe(endpoint)
	}
}

// observe starts an attempt for a daemon start not yet applied. A start
// already applied, or pending through the same forward, needs nothing. A
// different start first returns capture to the off file, so no crash is
// captured under the previous start's policy while the new one is asked.
func (c *crashCapture) observe(endpoint crashEndpoint) {
	daemon := crashDaemon{instance: endpoint.identity.InstanceID, lease: weak.Make(endpoint.lease)}
	c.mu.Lock()
	if c.closed || c.vetoed {
		c.mu.Unlock()
		return
	}
	stale := ""
	if current := c.current; current != nil {
		if current.daemon.instance == daemon.instance && (current.applied || current.daemon.lease == daemon.lease) {
			c.mu.Unlock()
			return
		}
		current.cancel()
		if current.daemon.instance != daemon.instance {
			stale = c.captureOffLocked()
		}
	}
	ctx, cancel := context.WithCancel(c.ctx)
	observation := &crashObservation{daemon: daemon, cancel: cancel}
	c.current = observation
	c.mu.Unlock()
	removeSupersededCrash(stale)
	go func() {
		defer runtime.KeepAlive(endpoint.lease)
		defer c.release(observation)
		defer func() {
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("client crash handoff panicked", "panic", p.Error(), "stack", p.Stack)
			}
		}()
		c.run(ctx, observation, endpoint)
	}()
}

// captureOffLocked makes the runtime write crashes to the off file, or to
// nothing when there is none, and returns the enabled file it replaced.
func (c *crashCapture) captureOffLocked() string {
	if c.enabled == "" {
		return ""
	}
	var err error
	if c.off != nil {
		err = telemetry.RegisterCrashFile(c.off)
	} else {
		err = telemetry.StopCrashCapture()
	}
	if err != nil {
		slog.Warn("return client crash capture to off", "error", err)
		if err := telemetry.StopCrashCapture(); err != nil {
			slog.Warn("stop client crash capture", "error", err)
			return ""
		}
	}
	stale := c.enabled
	c.enabled = ""
	return stale
}

func removeSupersededCrash(path string) {
	if path == "" {
		return
	}
	if err := removeExpiredLog(path); err != nil {
		slog.Warn("remove superseded client crash file", "error", err)
	}
}

// release ends observation's attempt. An attempt that ended without an
// answer for its start lets the next Identity ask again.
func (c *crashCapture) release(observation *crashObservation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	observation.cancel()
	if c.current == observation && !observation.applied {
		c.current = nil
	}
}

const clientCrashPath = "/api/v1/telemetry/client-crash"

// run asks the daemon start for its policy, captures under it, and then
// hands over earlier crashes once. Only the daemon's own answer stands for
// its start: a missing endpoint, a transport failure, a server error (an
// SSH forward answers 502 for an unreachable daemon) or a local file
// failure leaves the observation pending, so the next Identity asks again.
func (c *crashCapture) run(ctx context.Context, observation *crashObservation, endpoint crashEndpoint) {
	if telemetry.EnvironmentVetoes(os.Getenv) {
		if c.apply(observation, "", nil, true) {
			c.scan(ctx, nil, telemetry.ClientCrashPolicy{})
		}
		return
	}
	baseURL, token, ok, err := directAPIEndpoint(endpoint.ssh, endpoint.lease, endpoint.pid, &endpoint.identity)
	if err != nil || !ok {
		slog.Debug("no daemon endpoint for client crashes", "error", err)
		return
	}
	api, err := NewHttpDaemonClient(baseURL, token)
	if err != nil {
		slog.Debug("connect for client crashes", "error", err)
		return
	}
	policy, err := httpPostJSONPrivate[telemetry.ClientCrashPolicy](ctx, api, clientCrashPath, telemetry.ClientCrashRequest{})
	if err != nil {
		slog.Debug("query client crash policy", "error", err)
		var refused *HttpApiError
		if errors.As(err, &refused) && refused.Status < http.StatusInternalServerError {
			// A daemon without the route, or one that refuses it, captures
			// nothing for this start.
			c.apply(observation, "", nil, false)
		}
		return
	}
	if !policy.Deliberate() {
		// The daemon could not decide at start; capture stays off for it.
		c.apply(observation, "", nil, false)
		return
	}
	if policy.Capture == telemetry.CaptureOff {
		if c.apply(observation, "", nil, false) {
			c.scan(ctx, api, policy)
		}
		return
	}
	// Hash the executable and write the file before taking the lock, so a
	// normal exit never waits for them.
	path, f, ok := c.create(policy)
	if !ok {
		return
	}
	installed := c.apply(observation, path, f, false)
	if err := f.Close(); err != nil && installed {
		slog.Debug("close registered client crash file", "error", err)
	}
	if !installed {
		_ = removeExpiredLog(path)
		return
	}
	c.scan(ctx, api, policy)
}

// apply makes capture follow observation's answer if it is still current
// and the process has not finished: with a file, it registers it. veto
// ends capture changes for the process. It reports whether the answer was
// applied.
func (c *crashCapture) apply(observation *crashObservation, path string, f *os.File, veto bool) bool {
	c.mu.Lock()
	if c.current != observation || c.closed {
		c.mu.Unlock()
		return false
	}
	// Capture is off while a start is pending; stale is set only when
	// returning to off failed.
	stale := ""
	if f != nil {
		if err := telemetry.RegisterCrashFile(f); err != nil {
			slog.Warn("register client crash file", "error", err)
			c.mu.Unlock()
			return false
		}
		stale, c.enabled = c.enabled, path
	}
	observation.applied = true
	c.vetoed = c.vetoed || veto
	c.mu.Unlock()
	removeSupersededCrash(stale)
	return true
}

// CrashCaptureFileForTest is the registered policy file, "" while capture
// is off.
func CrashCaptureFileForTest() string {
	c := registeredCrash.Load()
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.enabled
}

// RunCrashHandoffForTest scans dir as a settled attempt would, with the
// policy the daemon at baseURL answers, without touching this process's
// capture.
func RunCrashHandoffForTest(dir, baseURL, token string) {
	c := &crashCapture{dir: dir}
	ctx := context.Background()
	policy := telemetry.ClientCrashPolicy{}
	var api *HttpDaemonClient
	if !telemetry.EnvironmentVetoes(os.Getenv) {
		api, _ = NewHttpDaemonClient(baseURL, token)
		if answer, err := httpPostJSONPrivate[telemetry.ClientCrashPolicy](ctx, api, clientCrashPath, telemetry.ClientCrashRequest{}); err == nil && answer.Deliberate() {
			policy = answer
		}
	}
	c.scan(ctx, api, policy)
}

// scan hands over the crash files of client processes that have exited,
// once, and prunes handled ones. A file it cannot hand over stays for a
// later run.
func (c *crashCapture) scan(ctx context.Context, api *HttpDaemonClient, policy telemetry.ClientCrashPolicy) {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		slog.Warn("scan client crash files", "error", err)
		return
	}
	handled := map[string][]os.FileInfo{}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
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
			if !processCrashFile(ctx, path, kind, nonce, api, policy) {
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
func processCrashFile(ctx context.Context, path, process, nonce string, c *HttpDaemonClient, policy telemetry.ClientCrashPolicy) bool {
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
			reply, err := httpPostJSONPrivate[telemetry.ClientCrashPolicy](ctx, c, clientCrashPath, telemetry.ClientCrashRequest{Report: &report})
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
