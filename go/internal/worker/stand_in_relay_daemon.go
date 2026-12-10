// Port of mj-worker/src/stand_in_relay.rs: the `cfg(any(unix, windows))`
// parts of the stand-in relays. The latch relay runs as a detached daemon
// that every proxied connection shares, so one exclusive SQLite owner serves
// them all. Its lock is in stand_in_relay_unix.go and
// stand_in_relay_windows.go.

package worker

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const (
	standInRelayLock      = "s.lock"
	standInLatchDaemonEnv = "MJ_STAND_IN_LATCH_DAEMON"
)

// standInRelaySockPath keeps the stand-in socket path well under macOS's
// 104-byte sun_path limit regardless of how deep the test fixture root is.
func standInRelaySockPath(root string) string {
	canonical, err := core.Canonicalize(root)
	if err != nil {
		canonical = root
	}
	digest := sha256.Sum256([]byte(canonical))
	return filepath.Join(os.TempDir(), "mjl-"+hex.EncodeToString(digest[:8])+".sock")
}

// runLatchRelayDaemonIfAsked runs the detached latch relay daemon when the
// environment says this process is one, and reports whether it did.
func runLatchRelayDaemonIfAsked(root string) bool {
	if _, ok := os.LookupEnv(standInLatchDaemonEnv); !ok {
		return false
	}
	runLatchRelayDaemon(root)
	return true
}

// latchRelayPeers counts the proxied connections of the daemon. The daemon
// retires once it has had a peer and has none, or has had none for ten
// seconds; shuttingDown refuses every connection that arrives after that.
type latchRelayPeers struct {
	mu           sync.Mutex
	active       int
	seenAny      bool
	shuttingDown bool
	changed      chan struct{}
}

func (p *latchRelayPeers) disconnected() {
	p.mu.Lock()
	p.active--
	p.mu.Unlock()
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

// runLatchRelayDaemon serves the latch relay on a Unix socket in root to every
// proxy that connects, from one relay journal, and exits when the last proxy
// has gone. A proxy opens with a line holding its standInPeerConfig, which
// the daemon answers "OK" once it has read it; the configuration then travels
// with every request of that connection.
func runLatchRelayDaemon(root string) {
	lockPath := filepath.Join(root, standInRelayLock)
	sockPath := standInRelaySockPath(root)
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o666)
	standInMust(err, "open stand-in relay daemon lock")
	locked, err := standInLockExclusiveNow(lock)
	standInMust(err, "acquire stand-in relay daemon lock")
	if !locked {
		if conn, err := core.ConnectLocalStream(sockPath); err == nil {
			conn.Close()
			return
		}
		standInMust(standInLockExclusive(lock), "wait for retiring stand-in relay daemon")
		if conn, err := core.ConnectLocalStream(sockPath); err == nil {
			conn.Close()
			return
		}
	}
	_ = os.Remove(sockPath)
	listener, socket, err := core.BindOwnedLocalListener(sockPath)
	standInMust(err, "bind stand-in relay socket")
	var stateMu sync.Mutex
	state := newLatchRelayState(root)
	peers := &latchRelayPeers{changed: make(chan struct{}, 1)}
	go func() {
		for {
			pending, err := listener.AcceptPending()
			if err != nil {
				return
			}
			peers.mu.Lock()
			if peers.shuttingDown {
				peers.mu.Unlock()
				pending.Close()
				return
			}
			peers.active++
			peers.mu.Unlock()
			go func() {
				defer peers.disconnected()
				conn, err := pending.Finish()
				if err != nil {
					return
				}
				defer conn.Close()
				reader := bufio.NewReader(conn)
				line, err := reader.ReadBytes('\n')
				if err != nil || len(line) == 0 {
					return
				}
				var peerConfig standInPeerConfig
				if json.Unmarshal(line, &peerConfig) != nil {
					return
				}
				peers.mu.Lock()
				if peers.shuttingDown {
					peers.mu.Unlock()
					return
				}
				peers.seenAny = true
				peers.mu.Unlock()
				readyAt := time.Now().Add(time.Duration(peerConfig.StartupDelayMs) * time.Millisecond)
				if _, err := conn.Write([]byte("OK\n")); err != nil {
					return
				}
				var raceBarrier *string
				defer func() {
					if raceBarrier == nil {
						return
					}
					stateMu.Lock()
					defer stateMu.Unlock()
					if state.relay != nil {
						_, _, err := state.relay.relay.CancelCheckpointBarrierOnDisconnect(*raceBarrier)
						standInMust(err, "cancel the raced checkpoint barrier")
					}
				}()
				for {
					request, err := core.ReadRelayFrame(reader)
					if err != nil || request == nil {
						return
					}
					if reserve, ok := request.Request.(core.RelayRequestReserveSuspendIdle); ok {
						stateMu.Lock()
						buffered := standInExists(filepath.Join(state.root, "idle-suspend-buffered-turn"))
						stateMu.Unlock()
						if buffered {
							commandID := reserve.CommandID
							raceBarrier = &commandID
						}
					}
					stateMu.Lock()
					outcome := state.handleRelayRequest(request, &peerConfig, readyAt, conn)
					if outcome == latchFrameExitAfterFlush || outcome == latchFrameStallAndExit {
						state.drop()
					}
					stateMu.Unlock()
					switch outcome {
					case latchFrameContinue:
					case latchFrameBreak, latchFrameExitAfterFlush:
						return
					case latchFrameStallAndExit:
						time.Sleep(3 * time.Second)
						return
					}
				}
			}()
		}
	}()

	started := time.Now()
	for {
		peers.mu.Lock()
		if peers.active == 0 && (peers.seenAny || time.Since(started) >= 10*time.Second) {
			peers.shuttingDown = true
			socket.Drop()
			peers.mu.Unlock()
			break
		}
		peers.mu.Unlock()
		select {
		case <-peers.changed:
		case <-time.After(100 * time.Millisecond):
		}
	}
	stateMu.Lock()
	if state.relay != nil {
		_ = state.relay.relay.flushForCleanShutdown()
		state.relay.relay.Shutdown()
		state.relay = nil
	}
	stateMu.Unlock()
	lock.Close()
	os.Exit(0)
}

// connectLatchRelayDaemon connects to the daemon of the latch relay in root
// and hands it config, starting the daemon first when nothing listens: a copy
// of this test binary, in a process group of its own so it outlives the proxy
// that started it. A daemon that does not answer the handshake is retiring,
// so a new one is started.
func connectLatchRelayDaemon(root string, config *standInPeerConfig) (net.Conn, *bufio.Reader) {
	sockPath := standInRelaySockPath(root)
	spawned := false
	deadline := time.Now().Add(15 * time.Second)
	for {
		if conn, err := core.ConnectLocalStream(sockPath); err == nil {
			reader := bufio.NewReader(conn)
			if encoded, err := core.SerdeJSON(config); err == nil {
				if _, err := conn.Write(append(encoded, '\n')); err == nil {
					if line, err := reader.ReadString('\n'); err == nil && strings.TrimRight(line, "\r\n") == "OK" {
						return conn, reader
					}
				}
			}
			conn.Close()
			spawned = false
		}
		if !spawned {
			spawned = true
			executable, err := os.Executable()
			standInMust(err, "resolve stand-in test binary")
			command := exec.Command(executable, os.Args[1:]...)
			command.Env = append(os.Environ(), standInLatchDaemonEnv+"=1")
			command.Stdin = nil
			command.Stdout = nil
			command.Stderr = os.Stderr
			command.SysProcAttr = standInDaemonProcAttr()
			standInMust(command.Start(), "spawn stand-in relay daemon")
			go func() { _ = command.Wait() }()
		}
		if !time.Now().Before(deadline) {
			panic("stand-in relay daemon at " + sockPath + " did not accept connections")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// serveLatchRelayConnection proxies one control connection to the shared
// daemon: what the parent test holds is this connection, and a test command
// hold waits here, outside the daemon, so concurrent connections do not stall
// behind it.
func serveLatchRelayConnection(root string, reader *bufio.Reader, writer io.Writer) {
	var proxy net.Conn
	var proxyReader *bufio.Reader
	config := standInPeerConfigFromEnv()
	for {
		request, err := core.ReadRelayFrame(reader)
		standInMust(err, "read a relay request")
		if request == nil {
			return
		}
		maxProtocol := latchMaxProtocol()
		if cutQuiescenceTestHook(request, writer) || moveRecoveryTestHook(request, writer) {
			continue
		}
		if handlePreRelayRequest(root, request, maxProtocol, writer) {
			continue
		}
		// Wait on any test command hold outside the shared relay daemon so
		// concurrent proxy connections do not stall behind a held command.
		holdNamedRelayCommand(request.Request)

		if proxy == nil {
			recordLatchRelayStart()
			proxy, proxyReader = connectLatchRelayDaemon(root, &config)
			defer proxy.Close()
		}
		encoded, err := core.SerdeJSON(request)
		if err != nil {
			return
		}
		if _, err := proxy.Write(append(encoded, '\n')); err != nil {
			return
		}
		line, err := proxyReader.ReadBytes('\n')
		if err != nil {
			return
		}
		_, err = writer.Write(line)
		standInMust(err, "write forwarded stand-in relay response")
	}
}

// moveRecoveryTestHook emulates a stop published by a decision serialized
// just before barrier release. It reports whether it answered the request.
func moveRecoveryTestHook(request *core.RelayRequestEnvelope, writer io.Writer) bool {
	wireRoot, ok := os.LookupEnv("MJ_TEST_MOVE_RECOVERY_WIRE_ROOT")
	if !ok {
		return false
	}
	root := wireRoot
	mode, ok := os.LookupEnv("MJ_TEST_MOVE_RECOVERY_MODE")
	if !ok {
		panic("MJ_TEST_MOVE_RECOVERY_MODE is not set")
	}
	if mode == "legacy_disconnect" && standInExists(filepath.Join(root, "test-arm-disconnect")) {
		os.Exit(0)
	}
	_, isStatus := request.Request.(core.RelayRequestStatus)
	disconnect := mode == "late_disconnect" && standInExists(filepath.Join(root, "test-arm-disconnect")) && isStatus
	if !requestsCheckpointRelease(request) && !disconnect {
		return false
	}
	if mode == "stays_open" {
		submit, ok := request.Request.(core.RelayRequestSubmit)
		if !ok {
			panic("unreachable: a release is a submit")
		}
		standInWrite(writer, core.RelayResponseEnvelope{
			RequestID:       request.RequestID,
			ProtocolVersion: request.ProtocolVersion,
			Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadAccepted{
				CommandID: submit.CommandID,
				Ordinal:   0,
			}},
		}, "write the injected acceptance")
		return true
	}
	if mode == "late_request" || mode == "late_reject" || mode == "late_disconnect" {
		accepted, found, err := core.WorkerSuspendRead[core.AcceptedSuspend](root, core.WorkerSuspendAccepted)
		standInMust(err, "read the accepted suspend")
		if !found {
			panic("the accepted suspend is missing")
		}
		worker := core.WorkerIdentity{Pid: 999_999_999, Start: 1}
		if mode == "late_disconnect" {
			draining, found, err := core.WorkerSuspendRead[core.WorkerIdentity](root, "test-draining-worker.json")
			standInMust(err, "read the draining worker")
			if !found {
				panic("the draining worker is missing")
			}
			worker = draining
		}
		suspend := core.SuspendRequest{
			Operation:     accepted.Operation(),
			Worker:        worker,
			Checkout:      filepath.Join(root, "origin", ".mj/clones", core.LatchRelaySession),
			ChildSessions: []string{},
		}
		standInMust(core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, &suspend), "write the suspend request")
		if mode == "late_disconnect" {
			os.Exit(0)
		}
	}
	if mode == "reject" || mode == "late_reject" {
		standInWrite(writer, core.RelayResponseEnvelope{
			RequestID:       request.RequestID,
			ProtocolVersion: request.ProtocolVersion,
			Body:            core.RelayError(core.RelayErrorCodeInvalidState, "injected release refusal", false, nil),
		}, "write the injected refusal")
		return true
	}
	return false
}

// cutQuiescenceTestHook holds an RPC or a reconnect after a refusal at the
// test's request. It reports whether it answered the request.
func cutQuiescenceTestHook(request *core.RelayRequestEnvelope, writer io.Writer) bool {
	hook, ok := os.LookupEnv("MJ_TEST_CUT_QUIESCE_HOOK")
	if !ok {
		return false
	}
	mode, ok := os.LookupEnv("MJ_TEST_CUT_QUIESCE_MODE")
	if variable, exists := os.LookupEnv("MJ_TEST_CUT_QUIESCE_MODE_FROM"); exists {
		mode, ok = os.LookupEnv(variable)
	}
	if !ok {
		panic("MJ_TEST_CUT_QUIESCE_MODE is not set")
	}
	waitForRelease := func() {
		deadline := time.Now().Add(30 * time.Second)
		for !standInExists(standInWithExtension(hook, "release")) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if _, reserve := request.Request.(core.RelayRequestReserveSuspendIdle); reserve && mode == "lease_stall" {
		standInMust(os.WriteFile(standInWithExtension(hook, "lease"), []byte("lease"), 0o666), "record idle lease reservation")
		waitForRelease()
	}
	if _, reserve := request.Request.(core.RelayRequestReserveSuspendIdle); reserve && standInExists(standInWithExtension(hook, "busy")) {
		standInWrite(writer, core.RelayResponseEnvelope{RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion, Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadSuspendReservation{Refused: core.SuspendBusyReasonRunningOrStartingTurn{}}}}, "write reservation refusal")
		return true
	}
	if quiesce, ok := request.Request.(core.RelayRequestRequestQuiesce); ok {
		type plainQuiesce core.RelayRequestRequestQuiesce
		encoded, err := json.Marshal(plainQuiesce(quiesce))
		standInMust(err, "encode the quiesce request")
		standInMust(os.WriteFile(standInWithExtension(hook, "requested"), encoded, 0o666), "record the quiesce request")
		switch mode {
		case "rpc", "invalid", "readmission", "user_empty", "user_recorded":
			waitForRelease()
		}
		if mode == "accepted" {
			workerRoot := os.Getenv("MJ_TEST_CUT_QUIESCE_WORKER_ROOT")
			standInMust(core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendRequest, core.SuspendRequest{Operation: quiesce.Operation, Checkout: quiesce.Checkout, ChildSessions: quiesce.ChildSessions, Worker: core.WorkerIdentity{Pid: 4242, Start: 99}}), "record accepted stop")
			standInWrite(writer, core.RelayResponseEnvelope{RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion, Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadQuiesceAccepted{}}}, "write quiesce acceptance")
			return true
		}
		code := core.RelayErrorCodeInternal
		if mode == "invalid" || mode == "readmission" {
			code = core.RelayErrorCodeInvalidState
		}
		standInWrite(writer, core.RelayResponseEnvelope{
			RequestID:       request.RequestID,
			ProtocolVersion: request.ProtocolVersion,
			Body:            core.RelayError(code, "injected quiesce refusal", false, nil),
		}, "write the injected quiesce refusal")
		return true
	}
	if _, status := request.Request.(core.RelayRequestStatus); mode == "confirm" &&
		standInExists(standInWithExtension(hook, "requested")) && status {
		standInMust(os.WriteFile(standInWithExtension(hook, "confirm"), []byte("confirm"), 0o666), "record the confirmation")
		waitForRelease()
	}
	return false
}
