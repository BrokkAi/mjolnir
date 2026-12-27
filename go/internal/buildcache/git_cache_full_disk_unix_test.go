//go:build unix

package buildcache

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const gitCacheHelperProcess = "MJ_TEST_GIT_CACHE_HELPER"

// serveGitCacheHelperWhenAsked turns this test process into the host's
// mj-worker when the fake one starts it.
func serveGitCacheHelperWhenAsked() {
	if os.Getenv(gitCacheHelperProcess) != "" {
		if err := RunGitCacheHelper(os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

// prepareCloneCacheOnAFullDisk prepares a clone cache on a host whose disk is
// full and checks the failure is recorded against the connection that was
// configured. The test, named testName, is run again as the host's helper.
func prepareCloneCacheOnAFullDisk(t *testing.T, testName string) *targets.FullDiskHost {
	host := targets.NewFullDiskHost(t)
	bin := t.TempDir()
	core.InstallScriptOnlyFake(bin, "mj-worker", gitCacheHelperProcess+"=1 exec "+core.PosixQuote(os.Args[0])+" -test.run='^"+testName+"$'\n")
	cache := filepath.Join(host.Home, cacheRelativeRoot)
	location := cacheLocation{host: CacheHost{SSH: host.SSH}, worker: filepath.Join(bin, "mj-worker")}
	err := location.run(gitCachePrepare{
		CacheRoot: cache, Key: "repository", Source: "file:///source.git", Snapshot: filepath.Join(cache, "sessions/fixture/repository.git"),
		SourceID: "fixture-source", Engine: "podman", StaleCap: defaultStaleLockAttempts,
	}, "prepare the clone cache", core.ProcessExecutor{})
	host.CheckRecorded(t, err, host.Home)
	return host
}

// `git` translates the full disk too, and mj-worker passes its error on (#2621).
func TestCloneCacheOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	serveGitCacheHelperWhenAsked()
	prepareCloneCacheOnAFullDisk(t, t.Name())
}

// With the controller's agent forwarded, the command reaches the host through
// a copy of the configured connection that differs in one option. Its full
// disk is the configured connection's, the one the capacity probes measure.
func TestCloneCacheThroughAForwardedAgentChargesTheConfiguredConnection(t *testing.T) {
	serveGitCacheHelperWhenAsked()
	// A short directory keeps the socket path inside the Unix limit.
	directory, err := os.MkdirTemp("/tmp", "agent")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	listener, err := net.Listen("unix", filepath.Join(directory, "agent.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			connection.Close()
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(directory, "agent.sock"))
	host := prepareCloneCacheOnAFullDisk(t, t.Name())
	forwarded := CacheHost{SSH: host.SSH}.commandWithAgentForwarding([]string{"true"}, "check")
	if !slices.Contains(forwarded.SSHSession.Target.SSHArgs, "ForwardAgent=yes") {
		t.Fatalf("the command did not forward the agent: %v", forwarded.SSHSession.Target.SSHArgs)
	}
}
