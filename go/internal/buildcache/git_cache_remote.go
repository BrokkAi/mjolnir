// Where the Git clone cache's operations run. This computer's cache is worked
// on in this process. An SSH container host's cache is worked on by this
// build's mj-worker there (`mj-worker worker git-cache`), which reads one
// request as a line of JSON on standard input.

package buildcache

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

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

// ErrGitCacheTokenRequired stops a helper's preparation at its first network
// command when the request left the token pending. mj-worker leaves with
// GitCacheTokenRequiredExitCode for it.
var ErrGitCacheTokenRequired = errors.New("clone cache needs GitHub credentials")

// GitCacheTokenRequiredExitCode is mj-worker's exit status when a clone-cache
// preparation stopped to ask for the token. The status, not the output, says
// so: an SSH host's shell can print its own text before and after the
// helper's. Exit status 0 still means the preparation finished.
const GitCacheTokenRequiredExitCode = 43

// gitCacheReplyPrefix starts the line that carries a token request's
// gitCacheReply, among whatever else the host's shell printed.
const gitCacheReplyPrefix = "mj-git-cache-reply:"

// gitCacheReply is what the retry of a token request needs from the helper.
type gitCacheReply struct {
	ObservedGeneration string `json:"observed_generation"`
}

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
	if p := request.Prepare; p != nil {
		if p.TokenPending {
			// The retry starts from the generation this request saw.
			observed := p.observedGeneration()
			p.ObservedGeneration = &observed
			p.tokenSource = func() (*string, error) { return nil, ErrGitCacheTokenRequired }
		} else {
			p.tokenSource = core.FixedGithubToken(p.Token)
		}
	}
	operation, err := request.operation()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if request.Prepare != nil {
		var cancel context.CancelFunc
		ctx, cancel = core.ContextUntilInputCloses(ctx, reader)
		defer cancel()
	}
	err = operation.run(core.NewCancellableProcessExecutor(&atomic.Bool{}).WithCancellation(ctx))
	if errors.Is(err, ErrGitCacheTokenRequired) {
		reply, encodeErr := json.Marshal(gitCacheReply{ObservedGeneration: *request.Prepare.ObservedGeneration})
		if encodeErr != nil {
			return fmt.Errorf("encode the clone-cache reply: %w", encodeErr)
		}
		// The leading newline puts the reply on its own line after any text
		// the host's shell printed without one.
		if _, writeErr := fmt.Fprintf(output, "\n%s%s\n", gitCacheReplyPrefix, reply); writeErr != nil {
			return writeErr
		}
	}
	return err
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
	request := gitCacheRequestFor(operation)
	if p := request.Prepare; p != nil {
		p.TokenPending = p.tokenSource != nil
	}
	reply, err := l.runRemote(request, purpose, executor)
	if err != nil || reply == nil {
		return err
	}
	// The helper released its locks before asking. Retry with a resolved
	// token (possibly nil), never another pending lookup, from the mirror
	// generation the helper saw.
	p := request.Prepare
	p.Token, err = p.tokenSource()
	if err != nil {
		return err
	}
	p.TokenPending = false
	p.ObservedGeneration = &reply.ObservedGeneration
	_, err = l.runRemote(request, purpose, executor)
	return err
}

// runRemote runs request on the SSH host. The reply is the helper's request
// for the token, nil when the request finished.
func (l cacheLocation) runRemote(request gitCacheRequest, purpose string, executor core.CommandExecutor) (*gitCacheReply, error) {
	encoded, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("encode the clone-cache request: %w", err)
	}
	remote := []string{l.worker, "worker", "git-cache"}
	var command core.CommandSpec
	if prepare := request.Prepare; prepare != nil {
		// Git on the host reaches SSH remotes with this computer's agent, and
		// the helper cancels a preparation when its input closes.
		command = l.host.commandWithAgentForwarding(remote, purpose).WithKeepStdinOpen().WithWritesPath(prepare.CacheRoot)
	} else {
		command = l.host.Command(remote, purpose)
	}
	command = command.WithSensitiveStdin(append(encoded, '\n')).
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageCloning})
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, err
	}
	if output.Status == GitCacheTokenRequiredExitCode && request.Prepare != nil && request.Prepare.TokenPending {
		return parseGitCacheReply(output.Stdout)
	}
	_, err = checked(output, &command)
	return nil, err
}

// parseGitCacheReply finds a token request's reply among the lines of the
// helper's output. A missing or damaged reply fails the preparation.
func parseGitCacheReply(stdout []byte) (*gitCacheReply, error) {
	for _, line := range strings.Split(string(stdout), "\n") {
		encoded, found := strings.CutPrefix(strings.TrimSuffix(line, "\r"), gitCacheReplyPrefix)
		if !found {
			continue
		}
		var reply gitCacheReply
		if err := json.Unmarshal([]byte(encoded), &reply); err != nil {
			return nil, fmt.Errorf("decode the clone-cache helper reply: %w", err)
		}
		return &reply, nil
	}
	return nil, errors.New("the clone-cache helper asked for GitHub credentials without its reply")
}
