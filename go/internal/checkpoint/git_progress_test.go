package checkpoint

import (
	"context"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestLiveSyncGitOutputReportsOnlyGrowth(t *testing.T) {
	output, err := os.CreateTemp(t.TempDir(), "*.pack")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close() //nolint:errcheck // scratch file
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reports := 0
		stop := watchGitOutput(core.WithLiveSyncProgress(ctx, func() { reports++ }), output)
		defer stop()
		check := func(want int) {
			t.Helper()
			time.Sleep(2 * core.LiveSyncProgressInterval)
			synctest.Wait()
			if reports != want {
				t.Fatalf("got %d progress reports, want %d", reports, want)
			}
		}
		write := func() {
			t.Helper()
			if _, err := output.Write(make([]byte, 128<<10)); err != nil {
				t.Fatal(err)
			}
		}
		check(0)
		write()
		check(1)
		check(1)
		write()
		check(2)
		cancel()
		write()
		check(2)
	})
}
