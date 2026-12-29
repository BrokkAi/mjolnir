package checkpoint

import (
	"context"
	"os"
	"sync/atomic"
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
		var reports atomic.Int32
		path := output.Name()
		stop := watchPackGrowth(core.WithLiveSyncProgress(ctx, func() { reports.Add(1) }), func() (os.FileInfo, error) {
			return os.Stat(path)
		})
		defer stop()
		check := func(want int32) {
			t.Helper()
			time.Sleep(2 * core.LiveSyncProgressInterval)
			synctest.Wait()
			if got := reports.Load(); got != want {
				t.Fatalf("got %d progress reports, want %d", got, want)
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

func TestLiveSyncGitOutputStopDuringSample(t *testing.T) {
	for _, mode := range []string{"cancel", "normal stop"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				output, err := os.CreateTemp(t.TempDir(), "*.pack")
				if err != nil {
					t.Fatal(err)
				}
				path := output.Name()
				if err := output.Close(); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started, release := make(chan struct{}), make(chan struct{})
				var reports atomic.Int32
				stop := watchPackGrowth(core.WithLiveSyncProgress(ctx, func() { reports.Add(1) }), func() (os.FileInfo, error) {
					close(started)
					<-release
					return os.Stat(path)
				})
				<-started
				if err := os.WriteFile(path, []byte("pack"), 0o600); err != nil {
					t.Fatal(err)
				}
				if mode == "cancel" {
					cancel()
				}
				stopped := make(chan struct{})
				go func() {
					stop()
					close(stopped)
				}()
				synctest.Wait()
				select {
				case <-stopped:
				default:
					t.Error("stopping the pack observer waited for a blocked filesystem read")
				}
				close(release)
				<-stopped
				synctest.Wait()
				if got := reports.Load(); got != 0 {
					t.Fatalf("late sample reported progress %d times", got)
				}
			})
		})
	}
}
