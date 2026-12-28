// Where the Git clone cache's operations run. This computer's cache is worked
// on in this process. An SSH container host's cache is worked on by this
// build's mj-worker there (`mj-worker worker git-cache`), which reads one
// request as a line of JSON on standard input, then a preparation's answer to
// its token request.

package buildcache

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// HostWorker puts this build's mj-worker on an SSH container host of platform
// and returns its path there.
type HostWorker func(executor core.CommandExecutor, ssh *core.SshTarget, platform targets.TargetPlatform) (string, error)

// gitCacheOperation is one operation on a host's clone cache.
//
//sumtype:decl
type gitCacheOperation interface {
	run(executor core.CommandExecutor) error
}

// gitCacheRequest carries one operation to mj-worker: exactly one field is
// set.
type gitCacheRequest struct {
	Prepare       *gitCachePrepare       `json:"prepare,omitempty"`
	Collect       *gitCacheCollect       `json:"collect,omitempty"`
	RemoveSession *gitCacheRemoveSession `json:"remove_session,omitempty"`
}

func gitCacheRequestFor(operation gitCacheOperation) gitCacheRequest {
	switch operation := operation.(type) {
	case gitCachePrepare:
		return gitCacheRequest{Prepare: &operation}
	case gitCacheCollect:
		return gitCacheRequest{Collect: &operation}
	case gitCacheRemoveSession:
		return gitCacheRequest{RemoveSession: &operation}
	}
	panic(fmt.Sprintf("unclassified clone-cache operation %T", operation))
}

func (r gitCacheRequest) operation() (gitCacheOperation, error) {
	switch {
	case r.Prepare != nil:
		return *r.Prepare, nil
	case r.Collect != nil:
		return *r.Collect, nil
	case r.RemoveSession != nil:
		return *r.RemoveSession, nil
	}
	return nil, errors.New("the clone-cache request names no operation")
}

// gitCacheTokenRequest is the line a preparation helper writes, among
// whatever else the host's shell printed, to ask for the GitHub token. It
// asks at its first network command and keeps its locks while it waits, so
// an overlapping preparation waits for its refresh rather than asking too.
// The controller answers with one gitCacheTokenReply line on the helper's
// input.
const gitCacheTokenRequest = "mj-git-cache-token-request"

// gitCacheTokenReply answers a gitCacheTokenRequest.
type gitCacheTokenReply struct {
	// Token is nil for no token.
	Token *string `json:"token"`
	// Unavailable says the controller could not look the token up. The
	// helper stops, and the controller reports why.
	Unavailable bool `json:"unavailable,omitempty"`
}

var errGitCacheTokenUnavailable = errors.New("the controller could not look up the GitHub token")

// RunGitCacheHelper is `mj-worker worker git-cache`: it runs the one request
// on input. A preparation is cancelled when input closes, which is how it
// learns that its controller gave up or the connection dropped.
func RunGitCacheHelper(input io.Reader) error {
	return runGitCacheHelper(input, os.Stdout)
}

func runGitCacheHelper(input io.Reader, output io.Writer) error {
	reader := bufio.NewReader(input)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("read the clone-cache request: %w", err)
	}
	var request gitCacheRequest
	if err := json.Unmarshal(line, &request); err != nil {
		return fmt.Errorf("decode the clone-cache request: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if p := request.Prepare; p != nil {
		replies := make(chan []byte, 1)
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		go func() {
			defer cancel()
			reply, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			replies <- reply
			_, _ = io.Copy(io.Discard, reader)
		}()
		p.tokenSource = askForGitCacheToken(ctx, output, replies)
	}
	operation, err := request.operation()
	if err != nil {
		return err
	}
	return operation.run(core.NewCancellableProcessExecutor(&atomic.Bool{}).WithCancellation(ctx))
}

// askForGitCacheToken asks the controller for the token and waits for its
// reply, or for ctx to end. gitCachePrepare.run calls it through Once, so at
// most one request and one reply cross the pipe per preparation.
func askForGitCacheToken(ctx context.Context, output io.Writer, replies <-chan []byte) core.GithubTokenSource {
	return func() (*string, error) {
		// The leading newline puts the request on its own line after any text
		// the host's shell printed without one.
		if _, err := fmt.Fprintf(output, "\n%s\n", gitCacheTokenRequest); err != nil {
			return nil, fmt.Errorf("ask for the GitHub token: %w", err)
		}
		select {
		case line := <-replies:
			var reply gitCacheTokenReply
			if err := json.Unmarshal(line, &reply); err != nil {
				return nil, fmt.Errorf("decode the GitHub token reply: %w", err)
			}
			if reply.Unavailable {
				return nil, errGitCacheTokenUnavailable
			}
			return reply.Token, nil
		case <-ctx.Done():
			return nil, core.OperationCancelled("clone-cache token request cancelled")
		}
	}
}

// cacheLocation is where a host's clone cache is worked on.
type cacheLocation struct {
	host CacheHost
	// worker is mj-worker on an SSH host, empty on this computer.
	worker string
}

// join is a path on the cache's machine.
func (l cacheLocation) join(elements ...string) string {
	if l.host.IsLocal() {
		return filepath.Join(elements...)
	}
	return path.Join(elements...)
}

// locateGitCache finds the host's cache root and checks that Git is there. On
// an SSH host it also puts mj-worker there to run the operations.
func locateGitCache(host CacheHost, hostWorker HostWorker, executor core.CommandExecutor) (cacheLocation, string, error) {
	const purpose = "locate the container host Git cache"
	stage := core.ProvisionStage{Kind: core.ProvisionStageCloning}
	location := cacheLocation{host: host}
	fail := func(err error) (cacheLocation, string, error) { return cacheLocation{}, "", err }
	if host.IsLocal() {
		command := core.NewCommandSpec("git", []string{"--version"}).WithPurpose(purpose).WithStage(stage)
		output, err := executor.Execute(&command)
		if err != nil {
			return fail(err)
		}
		if _, err := checked(output, &command); err != nil {
			return fail(err)
		}
		home, ok := core.UserHome()
		if !ok || !filepath.IsAbs(home) {
			return fail(errors.New("container host HOME is not absolute"))
		}
		return location, filepath.Join(home, filepath.FromSlash(cacheRelativeRoot)), nil
	}
	if hostWorker == nil {
		return fail(errors.New("no mj-worker is available for the SSH container host"))
	}
	script := targets.ProbeHelperSh + "probe platform uname -sm || exit 0\n" +
		"probe git sh -c 'command -v git'\n" +
		"probe home sh -c \"$1\" " + homeLabel + "\nexit 0\n"
	command := host.ShellCommand(script, "hel-git-cache", []string{homeScript}, purpose).WithStage(stage)
	output, err := executor.Execute(&command)
	if err != nil {
		return fail(err)
	}
	probes := targets.ParseFramedProbes(output.Stdout, targets.DefaultProbeFrames)
	platformOutput, ok := probes["platform"]
	if !ok || platformOutput.Status != 0 {
		return fail(fmt.Errorf("%s failed with status %d: %s", purpose, output.Status, trimmedLossy(output.Stderr)))
	}
	platformText, err := fromUTF8(platformOutput.Stdout)
	if err != nil {
		return fail(fmt.Errorf("decode the container host platform: %w", err))
	}
	platform, err := targets.TargetPlatformParse(platformText)
	if err != nil {
		return fail(err)
	}
	if git, ok := probes["git"]; !ok || git.Status != 0 {
		return fail(errors.New("Git is not installed on the container host"))
	}
	homeOutput, ok := probes["home"]
	if !ok {
		return fail(errors.New("the container host did not report its home"))
	}
	home, err := parseHomeOutput(&homeOutput, host.SSH.Os)
	if err != nil {
		return fail(err)
	}
	location.worker, err = hostWorker(executor, host.SSH, platform)
	if err != nil {
		return fail(fmt.Errorf("put mj-worker on the container host: %w", err))
	}
	return location, path.Join(home, cacheRelativeRoot), nil
}

// run runs operation on the machine that holds the cache, reporting it as
// purpose.
func (l cacheLocation) run(operation gitCacheOperation, purpose string, executor core.CommandExecutor) error {
	if l.host.IsLocal() {
		if err := operation.run(executor); err != nil {
			return fmt.Errorf("%s failed: %w", purpose, err)
		}
		return nil
	}
	encoded, err := json.Marshal(gitCacheRequestFor(operation))
	if err != nil {
		return fmt.Errorf("encode the clone-cache request: %w", err)
	}
	encoded = append(encoded, '\n')
	remote := []string{l.worker, "worker", "git-cache"}
	stage := core.ProvisionStage{Kind: core.ProvisionStageCloning}
	prepare, ok := operation.(gitCachePrepare)
	if !ok {
		command := l.host.Command(remote, purpose).WithSensitiveStdin(encoded).WithStage(stage)
		output, err := executor.Execute(&command)
		if err != nil {
			return err
		}
		_, err = checked(output, &command)
		return err
	}
	// Git on the host reaches SSH remotes with this computer's agent, and
	// the helper cancels a preparation when its input closes.
	exchange := newGitCacheExchange(encoded, prepare.tokenSource)
	command := l.host.commandWithAgentForwarding(remote, purpose).WithKeepStdinOpen().
		WithWritesPath(prepare.CacheRoot).WithStreamReply(exchange.observe).WithStage(stage)
	output, err := executor.ExecuteWithStdin(&command, exchange)
	failure := exchange.stop()
	if err != nil {
		return err
	}
	// A helper that could not have the token stopped for it.
	if output.Status != 0 && failure != nil {
		return failure
	}
	_, err = checked(output, &command)
	return err
}

// gitCacheExchange is a preparation helper's input: the request, then the
// gitCacheTokenReply to the helper's gitCacheTokenRequest, if it writes one
// on its output. It ends with the helper's output, or when the command is
// cancelled, even while the token is being looked up. A lookup still running
// when the command returns finishes on its own, and nothing reads it.
type gitCacheExchange struct {
	mu      sync.Mutex
	changed sync.Cond
	// pending is input not yet read.
	pending []byte
	// line is the helper's output since its last newline.
	line          []byte
	asked         bool
	ended         bool
	token         core.GithubTokenSource
	lookupStarted bool
	failure       error
}

func newGitCacheExchange(request []byte, token core.GithubTokenSource) *gitCacheExchange {
	exchange := &gitCacheExchange{pending: request, token: token}
	exchange.changed.L = &exchange.mu
	return exchange
}

// observe reads the helper's output. nil ends it: the helper's output ended,
// or the command was cancelled, after which output can still arrive.
func (e *gitCacheExchange) observe(chunk []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.changed.Broadcast()
	if e.ended {
		return
	}
	if chunk == nil {
		e.ended = true
		return
	}
	if e.asked {
		return
	}
	for {
		end := bytes.IndexByte(chunk, '\n')
		if end < 0 {
			e.line = append(e.line, chunk...)
			return
		}
		line := append(e.line, chunk[:end]...)
		if string(bytes.TrimSuffix(line, []byte("\r"))) == gitCacheTokenRequest {
			e.asked = true
		}
		e.line, chunk = line[:0], chunk[end+1:]
	}
}

func (e *gitCacheExchange) Read(buffer []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for len(e.pending) == 0 {
		switch {
		case e.ended:
			return 0, io.EOF
		case e.asked && !e.lookupStarted:
			// Off the writer, so that cancelling a slow lookup still closes
			// the helper's input and lets it release its locks.
			e.lookupStarted = true
			go e.answer()
		default:
			e.changed.Wait()
		}
	}
	count := copy(buffer, e.pending)
	e.pending = e.pending[count:]
	return count, nil
}

// answer looks the token up and queues the reply.
func (e *gitCacheExchange) answer() {
	var reply gitCacheTokenReply
	var failure error
	func() {
		// A panic fails this preparation, as it would on this computer.
		defer func() {
			if payload := recover(); payload != nil {
				panicked := async.CapturePanic(payload)
				slog.Error("the GitHub token lookup panicked", "panic", panicked.Error(), "stack", panicked.Stack)
				failure = fmt.Errorf("the GitHub token lookup panicked: %s", core.CommandThreadPanicMessage(payload))
			}
		}()
		if e.token != nil {
			reply.Token, failure = e.token()
		}
	}()
	if failure != nil {
		reply = gitCacheTokenReply{Unavailable: true}
	}
	encoded, err := json.Marshal(reply)
	if err != nil {
		panic(fmt.Sprintf("encode a clone-cache token reply: %v", err))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	defer e.changed.Broadcast()
	e.failure = failure
	if !e.ended {
		e.pending = append(encoded, '\n')
	}
}

// stop ends the exchange once the command has returned and is the lookup's
// error, if any. A helper that stopped for a failed lookup received the
// reply, which answer queued after recording the error.
func (e *gitCacheExchange) stop() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ended = true
	e.changed.Broadcast()
	return e.failure
}
