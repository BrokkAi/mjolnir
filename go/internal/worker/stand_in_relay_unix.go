// Port of mj-worker/src/stand_in_relay.rs: the Unix parts of the stand-in
// relays. The leased relay's journal owner lock (Rust's File::lock,
// flock(LOCK_EX)), and the latch relay as a detached daemon that every
// proxied connection shares, so one exclusive SQLite owner serves them all.

//go:build unix

package worker

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// standInLockExclusive waits for the exclusive lock on file.
func standInLockExclusive(file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// standInLockExclusiveNow takes the exclusive lock on file without waiting;
// false means another process holds it.
func standInLockExclusiveNow(file *os.File) (bool, error) {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, syscall.EINTR):
		case errors.Is(err, syscall.EWOULDBLOCK):
			return false, nil
		default:
			return false, err
		}
	}
}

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
		if conn, err := net.Dial("unix", sockPath); err == nil {
			conn.Close()
			return
		}
		standInMust(standInLockExclusive(lock), "wait for retiring stand-in relay daemon")
		if conn, err := net.Dial("unix", sockPath); err == nil {
			conn.Close()
			return
		}
	}
	_ = os.Remove(sockPath)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	standInMust(err, "bind stand-in relay socket")
	// Rust's listener unlinks nothing on drop; the daemon removes the socket
	// itself below.
	listener.SetUnlinkOnClose(false)
	var stateMu sync.Mutex
	state := newLatchRelayState(root)
	peers := &latchRelayPeers{changed: make(chan struct{}, 1)}
	go func() {
		for {
			conn, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			peers.mu.Lock()
			if peers.shuttingDown {
				peers.mu.Unlock()
				conn.Close()
				return
			}
			peers.active++
			peers.mu.Unlock()
			go func() {
				defer conn.Close()
				defer peers.disconnected()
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
				for {
					request, err := core.ReadRelayFrame(reader)
					if err != nil || request == nil {
						return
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
			_ = os.Remove(sockPath)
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
		if conn, err := net.Dial("unix", sockPath); err == nil {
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
			command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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
