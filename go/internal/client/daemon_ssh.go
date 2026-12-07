// Port of mj-client/src/daemon/ssh.rs.

// SSH endpoint discovery, independent of CLI startup and local schema
// stores.

package client

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// DiscoveryIntent says whether discovery may start the remote daemon.
type DiscoveryIntent int

const (
	DiscoveryIntentStart DiscoveryIntent = iota
	DiscoveryIntentExisting
)

// hasLogOption reports whether the user's ssh arguments already name a log
// file with -E. Option values are skipped, so "-o -Evalue" is not -E.
func hasLogOption(args []string) bool {
	for i := 0; i < len(args); i++ {
		options, ok := strings.CutPrefix(args[i], "-")
		if !ok || options == "" || strings.HasPrefix(options, "-") {
			break
		}
		for j, option := range options {
			if option == 'E' {
				return true
			}
			// OpenSSH consumes the rest of the option group or the next
			// argument as the value of these options.
			if strings.ContainsRune("BbcDeFIiJLlmOoPpQRSWw", option) {
				if j+1 == len(options) {
					i++
				}
				break
			}
		}
	}
	return false
}

// redirectClientLog is, on Windows, the -E arguments that send the ssh
// client's own log to a new temporary file, and that file's path; nothing
// elsewhere or when the user already passed -E. The caller removes the file.
func redirectClientLog(sshArgs []string) ([]string, string, error) {
	if runtime.GOOS != "windows" || hasLogOption(sshArgs) {
		return nil, "", nil
	}
	// Inbox Win32 OpenSSH 9.5p2 can hang logging a connection error to
	// piped stderr (PowerShell/Win32-OpenSSH#2448). Close the temporary
	// file handle before ssh opens it with -E.
	file, err := os.CreateTemp("", "mj-ssh-*.log")
	if err != nil {
		return nil, "", fmt.Errorf("create OpenSSH client log: %w", err)
	}
	path := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return nil, "", fmt.Errorf("create OpenSSH client log: %w", err)
	}
	return []string{"-E", core.OpenSSHLocalPath(path)}, path, nil
}

// removeClientLog removes a client log redirectClientLog created, as
// dropping Rust's TempPath does.
func removeClientLog(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Debug("could not remove the OpenSSH client log", "path", path, "error", err)
	}
}

func mergeDiagnostics(stderr, clientLog string) string {
	var parts []string
	for _, text := range []string{strings.TrimSpace(stderr), strings.TrimSpace(clientLog)} {
		if text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

// sshDiagnostics is ssh's stderr, merged on Windows with the client log
// redirectClientLog captured (logPath empty for none).
func sshDiagnostics(stderr []byte, logPath string) string {
	lossy := strings.ToValidUTF8(string(stderr), "\uFFFD")
	if runtime.GOOS != "windows" {
		return lossy
	}
	var log []byte
	if logPath != "" {
		log, _ = os.ReadFile(logPath)
	}
	return mergeDiagnostics(lossy, strings.ToValidUTF8(string(log), "\uFFFD"))
}

// RunRemoteForwarded runs a remote daemon command, forwarding stderr and
// console stdout live.
func RunRemoteForwarded(ctx context.Context, placement core.DaemonConfig, host string, argv []string, inheritStdout, inheritStderr bool) (*os.ProcessState, error) {
	if strings.HasPrefix(host, "-") {
		return nil, errors.New("[daemon] host cannot be an SSH option")
	}
	var sshArgs []string
	clientLog := ""
	if !inheritStderr {
		logArgs, path, err := redirectClientLog(placement.SSHArgs)
		if err != nil {
			return nil, err
		}
		defer removeClientLog(path)
		sshArgs, clientLog = logArgs, path
	}
	sshArgs = append(sshArgs, placement.SSHArgs...)
	sshArgs = append(sshArgs, host, core.DaemonLoginCommand(argv))
	status, err := core.RunForwardedWithOptionalStdoutFile(ctx, exec.Command("ssh", sshArgs...), inheritStdout, inheritStderr)
	if clientLog != "" {
		if log, _ := os.ReadFile(clientLog); len(log) > 0 {
			if !bytes.HasSuffix(log, []byte("\n")) {
				log = append(log, '\n')
			}
			if _, writeErr := os.Stderr.Write(log); writeErr != nil {
				return nil, fmt.Errorf("write OpenSSH client log to stderr: %w", writeErr)
			}
		}
	}
	return status, err
}

func captureRemote(ctx context.Context, placement core.DaemonConfig, host string, argv []string, batchMode bool) (core.ProcessOutput, error) {
	if strings.HasPrefix(host, "-") {
		return core.ProcessOutput{}, errors.New("[daemon] host cannot be an SSH option")
	}
	logArgs, clientLog, err := redirectClientLog(placement.SSHArgs)
	if err != nil {
		return core.ProcessOutput{}, err
	}
	defer removeClientLog(clientLog)
	sshArgs := logArgs
	if batchMode {
		sshArgs = append(sshArgs, "-o", "BatchMode=yes")
	}
	sshArgs = append(sshArgs, placement.SSHArgs...)
	sshArgs = append(sshArgs, host, core.DaemonLoginCommand(argv))
	command := exec.Command("ssh", sshArgs...)
	if runtime.GOOS != "windows" {
		return core.Capture(ctx, command)
	}
	output, err := core.CaptureWithStdoutFile(ctx, command)
	if err != nil {
		return core.ProcessOutput{}, err
	}
	merged := sshDiagnostics(output.Stderr, clientLog)
	if merged != "" {
		merged += "\n"
	}
	output.Stderr = []byte(merged)
	return output, nil
}

// Discover discovers process-private remote credentials. No client-side
// daemon or store is consulted. Cancelling ctx cancels the SSH process
// group.
//
// remoteInstance nil runs the remote's unnamed instance (no `--instance`).
func Discover(ctx context.Context, placement core.DaemonConfig, remoteInstance *string, intent DiscoveryIntent) (DaemonEndpoint, error) {
	if placement.Host == nil {
		return DaemonEndpoint{}, errors.New("[daemon] host is required for SSH placement")
	}
	host := *placement.Host
	args := []string{placement.RemoteCommandOrDefault()}
	if remoteInstance != nil {
		args = append(args, "--instance", *remoteInstance)
	}
	args = append(args, "daemon", "endpoint", "--json")
	if intent == DiscoveryIntentExisting {
		args = append(args, "--existing")
	}
	output, err := captureRemote(ctx, placement, host, args, true)
	if err != nil {
		return DaemonEndpoint{}, fmt.Errorf("discover SSH daemon: %w", err)
	}
	if !output.Status.Success() {
		stderr := strings.TrimSpace(strings.ToValidUTF8(string(output.Stderr), "\uFFFD"))
		if output.Status.ExitCode() == 127 {
			return DaemonEndpoint{}, fmt.Errorf("[daemon] remote_command %s was not found on %s; install mj on that host through its own installation channel. SSH: %s",
				sshDebugString(placement.RemoteCommandOrDefault()), host, stderr)
		}
		return DaemonEndpoint{}, fmt.Errorf("SSH daemon discovery failed (%s): %s", daemonExitStatus(output.Status), stderr)
	}
	var endpoint DaemonEndpoint
	if err := json.Unmarshal(output.Stdout, &endpoint); err != nil {
		return DaemonEndpoint{}, fmt.Errorf("parse SSH daemon endpoint JSON: %w", err)
	}
	return endpoint, nil
}

func ensureRemoteProtocol(endpoint *DaemonEndpoint, host string) error {
	if !SameDaemonProtocol(endpoint.ProtocolVersion) {
		var instruction string
		if endpoint.ProtocolVersion < ProtocolVersion {
			instruction = fmt.Sprintf("update mj on %s through its own installation", host)
		} else {
			instruction = "update this client through its normal installation or update path"
		}
		return fmt.Errorf("SSH daemon build %s (protocol %d) differs from client build %s (protocol %d); %s",
			endpoint.BuildVersion, endpoint.ProtocolVersion, ThisBuild().Describe(), ProtocolVersion, instruction)
	}
	return nil
}

// sshDebugString formats text as Rust's `{:?}` does for a str.
func sshDebugString(text string) string {
	var builder strings.Builder
	builder.WriteByte('"')
	for _, r := range text {
		switch {
		case r == '"':
			builder.WriteString(`\"`)
		case r == '\\':
			builder.WriteString(`\\`)
		case r == '\n':
			builder.WriteString(`\n`)
		case r == '\r':
			builder.WriteString(`\r`)
		case r == '\t':
			builder.WriteString(`\t`)
		case r == 0:
			builder.WriteString(`\0`)
		case !unicode.IsGraphic(r) || unicode.In(r, unicode.Mn, unicode.Me):
			fmt.Fprintf(&builder, `\u{%x}`, r)
		default:
			builder.WriteRune(r)
		}
	}
	builder.WriteByte('"')
	return builder.String()
}

// sshLines is Rust's str::lines: split at `\n`, drop one `\r` before it,
// and yield no empty line after a final newline.
func sshLines(text string) []string {
	if text == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// SshLease is process-private transport ownership. Closing the lease stops
// and reaps SSH; it never stops the remote daemon.
type SshLease struct {
	LocalAddr    netip.AddrPort
	localAPIAddr *netip.AddrPort
	endpoint     DaemonEndpoint
	// httpProxy holds the remote HTTP API token; the lease's endpoint no
	// longer does once the proxy runs.
	httpProxy *SshHttpProxy
	child     *core.SupervisedChild
	// clientLog is the Windows ssh client log (redirectClientLog); empty
	// elsewhere.
	clientLog string
}

// APIEndpoint is the lease's HTTP proxy's base URL and process-private
// bearer token, ok false when the remote daemon publishes no HTTP API.
func (l *SshLease) APIEndpoint() (baseURL, token string, ok bool) {
	if l.httpProxy == nil {
		return "", "", false
	}
	baseURL, token = l.httpProxy.endpoint()
	return baseURL, token, true
}

// remoteConfigPath is the remote daemon's config.toml, when it named one.
func (l *SshLease) remoteConfigPath() *string {
	return l.endpoint.ConfigPath
}

// Metadata is the credentials for the forwarded connection, never persisted
// to disk. PID zero deliberately carries no local process authority.
func (l *SshLease) Metadata() DaemonMetadata {
	return DaemonMetadata{
		ProtocolVersion: l.endpoint.ProtocolVersion,
		Pid:             0,
		Address:         l.LocalAddr,
		Token:           l.endpoint.Token,
		BuildVersion:    l.endpoint.BuildVersion,
		InstanceID:      l.endpoint.InstanceID,
		Placement:       DaemonPlacement{Kind: DaemonPlacementKindHost},
	}
}

func (l *SshLease) Terminate(ctx context.Context) error {
	if proxy := l.httpProxy; proxy != nil {
		l.httpProxy = nil
		proxy.stop()
	}
	_, err := l.child.Terminate(ctx)
	return err
}

// Close stops the HTTP proxy and stops and reaps SSH, as dropping the Rust
// lease does.
func (l *SshLease) Close() {
	if proxy := l.httpProxy; proxy != nil {
		l.httpProxy = nil
		proxy.stop()
	}
	l.child.Close()
	removeClientLog(l.clientLog)
}

// Open discovers and authenticates a supervised tunnel. Cancellation (ctx,
// or cancel firing; a nil cancel never fires) releases the process group
// without remote teardown.
func Open(
	ctx context.Context,
	placement core.DaemonConfig,
	remoteInstance *string,
	intent DiscoveryIntent,
	cancel <-chan struct{},
) (*SshLease, error) {
	errCancelled := errors.New("SSH daemon connection cancelled")
	opening, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go func() {
		select {
		case <-cancel:
			stop(errCancelled)
		case <-opening.Done():
		}
	}()
	lease, err := openWithPorts(opening, placement, remoteInstance, intent, selectPorts)
	if err != nil {
		if ctx.Err() == nil && errors.Is(context.Cause(opening), errCancelled) {
			return nil, errCancelled
		}
		return nil, err
	}
	return lease, nil
}

// forwardDestination is the `-L` destination for the discovered control
// address, as seen from the remote host. A daemon listening on a wildcard is
// reached through loopback of the same family; IPv6 needs brackets in
// OpenSSH forwarding syntax.
func forwardDestination(address netip.AddrPort) string {
	ip := address.Addr()
	if ip.IsUnspecified() {
		if ip.Is4() {
			ip = netip.AddrFrom4([4]byte{127, 0, 0, 1})
		} else {
			ip = netip.IPv6Loopback()
		}
	}
	if ip.Is4() {
		return fmt.Sprintf("%s:%d", ip, address.Port())
	}
	return fmt.Sprintf("[%s]:%d", ip, address.Port())
}

// selectPorts picks a free local port for the control forward and, when
// needAPI, another for the HTTP forward.
func selectPorts(needAPI bool) (uint16, *uint16, error) {
	control, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, nil, err
	}
	defer control.Close()
	var apiPort *uint16
	if needAPI {
		// Keep both listeners alive until both ports have been selected.
		api, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return 0, nil, err
		}
		defer api.Close()
		port := uint16(api.Addr().(*net.TCPAddr).Port)
		apiPort = &port
	}
	return uint16(control.Addr().(*net.TCPAddr).Port), apiPort, nil
}

// distinctPorts selects until the control and HTTP ports differ.
func distinctPorts(ctx context.Context, needAPI bool, selectPorts func(bool) (uint16, *uint16, error)) (uint16, *uint16, error) {
	for {
		control, api, err := selectPorts(needAPI)
		if err != nil {
			return 0, nil, err
		}
		if api == nil || *api != control {
			return control, api, nil
		}
		// Back off as in the readiness loop so a failing selector cannot spin.
		if err := daemonSleep(ctx, 100*time.Millisecond); err != nil {
			return 0, nil, err
		}
	}
}

// sshRemoteAPI is the remote HTTP API the endpoint publishes, with its token.
type sshRemoteAPI struct {
	address netip.AddrPort
	token   string
}

func openWithPorts(
	ctx context.Context,
	placement core.DaemonConfig,
	remoteInstance *string,
	intent DiscoveryIntent,
	selectPorts func(needAPI bool) (uint16, *uint16, error),
) (*SshLease, error) {
	endpoint, err := Discover(ctx, placement, remoteInstance, intent)
	if err != nil {
		return nil, err
	}
	for {
		if placement.Host == nil {
			return nil, errors.New("missing SSH host")
		}
		if err := ensureRemoteProtocol(&endpoint, *placement.Host); err != nil {
			return nil, err
		}
		var remoteAPI *sshRemoteAPI
		if endpoint.APIAddress != nil && endpoint.APIToken != nil && *endpoint.APIToken != "" {
			remoteAPI = &sshRemoteAPI{address: *endpoint.APIAddress, token: *endpoint.APIToken}
		}
		controlPort, apiPort, err := distinctPorts(ctx, remoteAPI != nil, selectPorts)
		if err != nil {
			return nil, err
		}
		localAddr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), controlPort)
		if placement.Host == nil {
			return nil, errors.New("missing SSH host")
		}
		// The tunnel needs its own connection. Through a shared ControlMaster
		// connection the master would own the listener, and stopping this
		// child would not remove the forward. OpenSSH keeps the first value of
		// an option, so these override the user's `ssh_args` and ssh_config.
		logArgs, clientLog, err := redirectClientLog(placement.SSHArgs)
		if err != nil {
			return nil, err
		}
		args := append(logArgs,
			"-N",
			"-o", "ControlMaster=no",
			"-o", "ControlPath=none",
			"-o", "ExitOnForwardFailure=yes",
			"-o", "BatchMode=yes",
		)
		forward := []string{"-L", fmt.Sprintf("127.0.0.1:%d:%s", localAddr.Port(), forwardDestination(endpoint.ControlAddress))}
		var localAPIAddr *netip.AddrPort
		if remoteAPI != nil {
			if apiPort == nil {
				removeClientLog(clientLog)
				return nil, errors.New("SSH port selector omitted the HTTP port")
			}
			forward = append(forward, "-L", fmt.Sprintf("127.0.0.1:%d:%s", *apiPort, forwardDestination(remoteAPI.address)))
			address := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), *apiPort)
			localAPIAddr = &address
		}
		if runtime.GOOS == "windows" {
			args = append(append(args, forward...), placement.SSHArgs...)
		} else {
			args = append(append(args, placement.SSHArgs...), forward...)
		}
		args = append(args, *placement.Host)
		child, err := core.SupervisedChildSpawn(exec.Command("ssh", args...))
		if err != nil {
			removeClientLog(clientLog)
			return nil, err
		}
		lease := &SshLease{LocalAddr: localAddr, localAPIAddr: localAPIAddr, endpoint: endpoint, child: child, clientLog: clientLog}
		fresh, exited, err := sshTunnelReady(ctx, placement, remoteInstance, intent, lease, remoteAPI)
		if err != nil {
			lease.Close()
			return nil, err
		}
		switch {
		case exited != nil:
			stderr := sshDiagnostics(lease.child.Stderr(), lease.clientLog)
			collision := false
			var shown []string
			for _, line := range sshLines(stderr) {
				if (strings.Contains(line, "bind") && strings.Contains(line, "Address already in use")) ||
					strings.Contains(line, "cannot listen to port") {
					collision = true
				}
				if !strings.HasPrefix(line, "debug") && !strings.HasPrefix(line, "OpenSSH") {
					shown = append(shown, line)
				}
			}
			lease.Close()
			if collision {
				continue
			}
			return nil, fmt.Errorf("SSH daemon tunnel exited (%s): %s", daemonExitStatus(exited), strings.Join(shown, "\n"))
		case fresh != nil:
			// The daemon was replaced after discovery: the new endpoint is
			// the state change that restarts the tunnel. Rust drops the
			// lease on both paths, releasing the child and the client log.
			err := lease.Terminate(ctx)
			lease.Close()
			if err != nil {
				return nil, err
			}
			endpoint = *fresh
		default:
			// The lease never keeps the remote API token: it goes to the
			// proxy or nowhere (Rust's `api_token.take()` runs whether or
			// not there is a local API address).
			token := lease.endpoint.APIToken
			lease.endpoint.APIToken = nil
			if lease.localAPIAddr != nil && token != nil {
				proxy, err := startSshHTTPProxy(*lease.localAPIAddr, *token)
				if err != nil {
					lease.Close()
					return nil, err
				}
				lease.httpProxy = proxy
			}
			// An unreachable lease stops its HTTP proxy and stops and reaps
			// its SSH, as dropping the last Rust Arc does; a replaced lease
			// stays alive while any client still holds it.
			type owned struct {
				proxy     *SshHttpProxy
				child     *core.SupervisedChild
				clientLog string
			}
			runtime.AddCleanup(lease, func(owned owned) {
				if owned.proxy != nil {
					owned.proxy.stop()
				}
				owned.child.Close()
				removeClientLog(owned.clientLog)
			}, owned{lease.httpProxy, lease.child, lease.clientLog})
			return lease, nil
		}
	}
}

// sshTunnelReady waits until the tunnel's listener proves it reaches the
// discovered daemon, the daemon turns out to have been replaced (fresh), or
// ssh exits (exited), whichever comes first; the other wait is cancelled.
//
// Each forward proves possession of its token without the client sending
// it. There is no deadline. A silent listener that is not
// ssh ends when ssh exits on its failed bind, and a slow link only makes the
// proof slower.
func sshTunnelReady(
	ctx context.Context,
	placement core.DaemonConfig,
	remoteInstance *string,
	intent DiscoveryIntent,
	lease *SshLease,
	remoteAPI *sshRemoteAPI,
) (fresh *DaemonEndpoint, exited *os.ProcessState, err error) {
	waiting, stop := context.WithCancel(ctx)
	defer stop()
	type readiness struct {
		fresh *DaemonEndpoint
		err   error
	}
	ready := make(chan readiness, 1)
	go func() {
		fresh, err := sshProbeUntilReady(waiting, placement, remoteInstance, intent, lease, remoteAPI)
		ready <- readiness{fresh: fresh, err: err}
	}()
	type exit struct {
		state *os.ProcessState
		err   error
	}
	exits := make(chan exit, 1)
	go func() {
		state, err := lease.child.Wait(waiting)
		exits <- exit{state: state, err: err}
	}()
	select {
	case outcome := <-ready:
		return outcome.fresh, nil, outcome.err
	case outcome := <-exits:
		// The probe is abandoned; wait for it so nothing still dials or
		// discovers once this tunnel is gone.
		stop()
		<-ready
		if outcome.err != nil {
			return nil, nil, outcome.err
		}
		return nil, outcome.state, nil
	}
}

// sshProbeUntilReady proves the listener until it answers for the
// discovered daemon (nil), or until discovery names a replacement daemon.
func sshProbeUntilReady(
	ctx context.Context,
	placement core.DaemonConfig,
	remoteInstance *string,
	intent DiscoveryIntent,
	lease *SshLease,
	remoteAPI *sshRemoteAPI,
) (*DaemonEndpoint, error) {
	// Bounds only the pause between probes, never the work.
	const maxProbeDelay = 2 * time.Second
	delay := 100 * time.Millisecond
	for {
		proven, err := proveListener(ctx, lease.LocalAddr, lease.endpoint.Token)
		if err == nil && proven && lease.localAPIAddr != nil && remoteAPI != nil {
			proven, err = proveHTTPListener(ctx, *lease.localAPIAddr, remoteAPI.token)
		}
		switch {
		case err == nil && proven:
			return nil, nil
		case err != nil && daemonConnectionRefused(err):
			// Nothing listens yet: ssh is still connecting.
		default:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// A wrong or garbled proof, or a dropped connection: either the
			// daemon was replaced after discovery, or the listener is
			// another local process. Discovery tells them apart without
			// sending the token anywhere.
			fresh, err := Discover(ctx, placement, remoteInstance, intent)
			if err != nil {
				return nil, err
			}
			if fresh.InstanceID != lease.endpoint.InstanceID || fresh.ControlAddress != lease.endpoint.ControlAddress ||
				!sshOptionEqual(fresh.APIAddress, lease.endpoint.APIAddress) ||
				!sshOptionEqual(fresh.APIToken, lease.endpoint.APIToken) {
				return &fresh, nil
			}
			delay = min(delay*2, maxProbeDelay)
		}
		if err := daemonSleep(ctx, delay); err != nil {
			return nil, err
		}
	}
}

func proveListener(ctx context.Context, address netip.AddrPort, token string) (bool, error) {
	var dialer net.Dialer
	stream, err := dialer.DialContext(ctx, "tcp", address.String())
	if err != nil {
		return false, err
	}
	defer stream.Close()
	return proveStream(ctx, stream, token)
}

// proveStream asks the peer on stream to prove it holds token, sending only a
// nonce. Every SSH-placement connection runs this before its first
// token-bearing request: a proof covers only the TCP connection that carried
// it.
//
// Cancelling ctx closes stream, as dropping the Rust future that owns it
// does.
func proveStream(ctx context.Context, stream net.Conn, token string) (bool, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return false, err
	}
	nonce := core.LowerHex(random)
	release := daemonWatch(ctx, stream)
	err := WriteFrame(stream, RequestEnvelope{
		ProtocolVersion: ProtocolVersion,
		RequestID:       0,
		Token:           "",
		Action:          DaemonActionProveIdentity{Nonce: nonce},
	})
	if err != nil {
		return false, daemonAbandon(ctx, stream, release, err)
	}
	response, err := ReadFrame[ResponseEnvelope](stream)
	if err != nil {
		return false, daemonAbandon(ctx, stream, release, err)
	}
	if !release() {
		_ = stream.Close()
		return false, ctx.Err()
	}
	proof, ok := response.Result.Ok.(DaemonReplyIdentityProof)
	if response.Result.Err != nil || !ok {
		return false, nil
	}
	return hmac.Equal(IdentityProof(token, nonce).Sum(nil), proof.Mac), nil
}

// proveHTTPListener asks the HTTP forward at address to prove it holds
// token, over a raw connection that carries no credential.
func proveHTTPListener(ctx context.Context, address netip.AddrPort, token string) (bool, error) {
	var dialer net.Dialer
	stream, err := dialer.DialContext(ctx, "tcp", address.String())
	if err != nil {
		return false, err
	}
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stop()
	nonce, err := proofNonce()
	if err != nil {
		return false, err
	}
	request := "GET /api/v1/prove?nonce=" + nonce + " HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n"
	if _, err := io.WriteString(stream, request); err != nil {
		return false, sshContextError(ctx, err)
	}
	response, err := io.ReadAll(io.LimitReader(stream, maxProofResponseBytes+1))
	if err != nil {
		return false, sshContextError(ctx, err)
	}
	if len(response) > maxProofResponseBytes || !utf8.Valid(response) {
		return false, nil
	}
	headers, body, found := strings.Cut(string(response), "\r\n\r\n")
	if !found {
		return false, nil
	}
	statusLine := ""
	if lines := sshLines(headers); len(lines) > 0 {
		statusLine = lines[0]
	}
	status := strings.Fields(statusLine)
	if len(status) < 2 || (status[0] != "HTTP/1.0" && status[0] != "HTTP/1.1") || status[1] != "200" {
		return false, nil
	}
	proof, ok := decodeHTTPProof([]byte(body))
	return ok && VerifyHTTPAPIProof(token, nonce, proof.Mac), nil
}

// sshContextError is ctx's error when ctx ended, closing the stream under
// the read or write; err otherwise.
func sshContextError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// sshOptionEqual is Rust's Option PartialEq.
func sshOptionEqual[T comparable](left, right *T) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}
