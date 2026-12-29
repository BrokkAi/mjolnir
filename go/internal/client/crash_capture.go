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
// registered crash file, the daemon policy it was captured under, and the
// background attempt that asks a daemon for that policy and hands over
// earlier crashes.
type crashCapture struct {
	dir, process string
	id           core.WorkerIdentity
	// ctx ends when the process finishes normally; every attempt runs
	// under it.
	ctx    context.Context
	cancel context.CancelFunc

	mu sync.Mutex
	// active is the file the runtime writes crashes to, "" when none.
	active string
	// settled: capture follows a daemon's deliberate answer, or the
	// environment forbids reporting. No attempt starts after it.
	settled bool
	// closed: the process finished normally.
	closed bool
	// current is the running attempt; last is the daemon the latest attempt
	// asked, which is not asked again.
	current *crashAttempt
	last    crashDaemon
}

// crashDaemon names one daemon start reached through one connection: a new
// daemon start or a new SSH forward is a different one. The weak pointer
// names the forward without keeping it open.
type crashDaemon struct {
	instance string
	lease    weak.Pointer[SshLease]
}

type crashAttempt struct {
	cancel context.CancelFunc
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
			_ = removeExpiredLog(path)
		} else {
			c.active = path
		}
		_ = f.Close()
	}
	registeredCrash.Store(c)
}

// FinishCrashCapture stops capture after a normal exit, cancels any attempt
// without waiting for it, and removes the file, which holds no crash. It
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
	active := c.active
	c.active = ""
	if active != "" {
		if err := telemetry.StopCrashCapture(); err != nil {
			slog.Warn("stop client crash capture", "error", err)
			active = ""
		}
	}
	c.mu.Unlock()
	if active != "" {
		if err := removeExpiredLog(active); err != nil {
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
// It starts an attempt for a daemon not asked before, cancelling one still
// running for another, and never waits.
func observeDaemon(endpoint crashEndpoint) {
	if c := registeredCrash.Load(); c != nil {
		c.observe(endpoint)
	}
}

func (c *crashCapture) observe(endpoint crashEndpoint) {
	daemon := crashDaemon{instance: endpoint.identity.InstanceID, lease: weak.Make(endpoint.lease)}
	c.mu.Lock()
	if c.closed || c.settled || daemon == c.last {
		c.mu.Unlock()
		return
	}
	if c.current != nil {
		c.current.cancel()
	}
	ctx, cancel := context.WithCancel(c.ctx)
	attempt := &crashAttempt{cancel: cancel}
	c.current, c.last = attempt, daemon
	c.mu.Unlock()
	go func() {
		defer runtime.KeepAlive(endpoint.lease)
		defer c.release(attempt)
		defer func() {
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("client crash handoff panicked", "panic", p.Error(), "stack", p.Stack)
			}
		}()
		c.run(ctx, attempt, endpoint)
	}()
}

// release ends attempt, if it is still the current one.
func (c *crashCapture) release(attempt *crashAttempt) {
	c.mu.Lock()
	defer c.mu.Unlock()
	attempt.cancel()
	if c.current == attempt {
		c.current = nil
	}
}

const clientCrashPath = "/api/v1/telemetry/client-crash"

// run asks the daemon for its policy, captures under it, and then hands over
// earlier crashes once. Whatever the daemon start answers stands for that
// start; a failure before it answers lets the next Identity ask again.
func (c *crashCapture) run(ctx context.Context, attempt *crashAttempt, endpoint crashEndpoint) {
	if telemetry.EnvironmentVetoes(os.Getenv) {
		if c.settle(attempt, telemetry.ClientCrashPolicy{}, "", nil) {
			c.scan(ctx, nil, telemetry.ClientCrashPolicy{})
		}
		return
	}
	baseURL, token, ok, err := directAPIEndpoint(endpoint.ssh, endpoint.lease, endpoint.pid, &endpoint.identity)
	if err != nil || !ok {
		slog.Debug("no daemon endpoint for client crashes", "error", err)
		c.forget(attempt)
		return
	}
	api, err := NewHttpDaemonClient(baseURL, token)
	if err != nil {
		slog.Debug("connect for client crashes", "error", err)
		c.forget(attempt)
		return
	}
	policy, err := httpPostJSONPrivate[telemetry.ClientCrashPolicy](ctx, api, clientCrashPath, telemetry.ClientCrashRequest{})
	if err != nil {
		slog.Debug("query client crash policy", "error", err)
		var answered *HttpApiError
		if !errors.As(err, &answered) {
			c.forget(attempt)
		}
		return
	}
	if !policy.Deliberate() {
		return
	}
	if policy.Capture == telemetry.CaptureOff {
		if c.settle(attempt, policy, "", nil) {
			c.scan(ctx, api, policy)
		}
		return
	}
	// Hash the executable and write the file before taking the lock, so a
	// normal exit never waits for them.
	path, f, ok := c.create(policy)
	if !ok {
		// A local failure: the next Identity may try this daemon again.
		c.forget(attempt)
		return
	}
	installed := c.settle(attempt, policy, path, f)
	if err := f.Close(); err != nil && installed {
		slog.Debug("close registered client crash file", "error", err)
	}
	if !installed {
		_ = removeExpiredLog(path)
		return
	}
	c.scan(ctx, api, policy)
}

// settle makes capture follow policy if attempt is still current and the
// process has not finished: with a file, it registers it in place of the
// active one. It reports whether capture is now settled by this attempt.
func (c *crashCapture) settle(attempt *crashAttempt, policy telemetry.ClientCrashPolicy, path string, f *os.File) bool {
	c.mu.Lock()
	if c.current != attempt || c.closed || c.settled {
		c.mu.Unlock()
		return false
	}
	previous := ""
	if f != nil {
		if err := telemetry.RegisterCrashFile(f); err != nil {
			slog.Warn("register client crash file", "error", err)
			c.last = crashDaemon{}
			c.mu.Unlock()
			return false
		}
		previous, c.active = c.active, path
	}
	c.settled = true
	c.mu.Unlock()
	if previous != "" {
		// The runtime now writes crashes to the new file only.
		if err := removeExpiredLog(previous); err != nil {
			slog.Warn("remove superseded client crash file", "error", err)
		}
	}
	return true
}

// forget lets a later Identity ask attempt's daemon again, unless the
// attempt was superseded or the process finished.
func (c *crashCapture) forget(attempt *crashAttempt) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == attempt && !c.closed {
		c.last = crashDaemon{}
	}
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
