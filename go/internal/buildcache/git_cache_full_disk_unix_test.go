//go:build unix

package buildcache

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

const gitCacheHelperProcess = "MJ_TEST_GIT_CACHE_HELPER"

// `git` translates the full disk too, and mj-worker passes its error on (#2621).
func TestCloneCacheOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	if os.Getenv(gitCacheHelperProcess) != "" {
		if err := RunGitCacheHelper(os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	host := targets.NewFullDiskHost(t)
	bin := t.TempDir()
	core.InstallScriptOnlyFake(bin, "mj-worker", gitCacheHelperProcess+"=1 exec "+core.PosixQuote(os.Args[0])+" -test.run='^"+t.Name()+"$'\n")
	cache := filepath.Join(host.Home, cacheRelativeRoot)
	location := cacheLocation{host: CacheHost{SSH: host.SSH}, worker: filepath.Join(bin, "mj-worker")}
	err := location.run(gitCachePrepare{
		CacheRoot: cache, Key: "repository", Source: "file:///source.git", Snapshot: filepath.Join(cache, "sessions/fixture/repository.git"),
		SourceID: "fixture-source", Engine: "podman", StaleCap: defaultStaleLockAttempts,
	}, "prepare the clone cache", core.ProcessExecutor{})
	host.CheckRecorded(t, err, host.Home)
}
