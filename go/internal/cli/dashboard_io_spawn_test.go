// Port of the tests in mj-cli/src/dashboard/io/spawn.rs (the
// wiki_search_tests and create_wait_tests modules).

package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
)

// Hard-won: 8f4dcf3: detached read panics stranded pending queries and canceled siblings.
func TestWikiTaskPanicsAreReportedWithoutLosingSiblingsAndCancellationAbortsWork(t *testing.T) {
	ctx := context.Background()
	var (
		brokenErr    error
		siblingValue string
		siblingErr   error
		joined       sync.WaitGroup
	)
	// tokio::join! drives both supervisors at once.
	joined.Add(2)
	go func() {
		defer joined.Done()
		_, brokenErr = supervisedWikiTask(ctx, "archive search", func(context.Context) (struct{}, error) {
			panic("archive read panicked")
		})
	}()
	go func() {
		defer joined.Done()
		siblingValue, siblingErr = supervisedWikiTask(ctx, "live search", func(context.Context) (string, error) {
			runtime.Gosched()
			return "live answer", nil
		})
	}()
	joined.Wait()
	if brokenErr == nil {
		t.Fatal("the panicking read must fail")
	}
	if !strings.Contains(brokenErr.Error(), "archive search task failed") {
		t.Fatalf("failure %q", brokenErr)
	}
	if !strings.Contains(brokenErr.Error(), "archive read panicked") {
		t.Fatalf("failure %q", brokenErr)
	}
	check(t, siblingErr)
	if siblingValue != "live answer" {
		t.Fatalf("sibling %q, want the live answer", siblingValue)
	}

	stopped := make(chan struct{})
	ready := make(chan struct{})
	supervisorCtx, abort := context.WithCancel(ctx)
	supervisor := core.Spawn(func() error {
		_, err := supervisedWikiTask(supervisorCtx, "pending read", func(ctx context.Context) (struct{}, error) {
			defer close(stopped)
			close(ready)
			// The read never answers: it ends only when its context does, as
			// the Rust future ends only when dropped.
			<-ctx.Done()
			return struct{}{}, ctx.Err()
		})
		return err
	})
	<-ready
	abort()
	result, joinErr := supervisor.Join(ctx)
	check(t, joinErr)
	if !errors.Is(result, context.Canceled) {
		t.Fatalf("supervisor %v, want cancelled", result)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("dropping supervision must abort the pending read")
	}
}

func TestCancellingAQueryDuringDebounceStopsItsBackgroundTask(t *testing.T) {
	// A task that outlives its cancellation would reach a daemon; the
	// isolated instance keeps such a failure away from live sessions.
	if rerunInIsolatedChild(t, "MJ_TEST_DEBOUNCE_CANCELLATION") {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		updates := async.NewUnbounded[dashboardIoUpdate]()
		query := spawnWikiSearch(17, "quokka", false, false, "", nil, 60*time.Second, updates)
		synctest.Wait()
		query()
		// The paused clock runs past the debounce: a task still waiting on
		// it would wake and answer.
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if update, ok, _ := updates.TryRecv(); ok {
			t.Fatalf("a cancelled search answered: %#v", update)
		}
		updates = async.NewUnbounded[dashboardIoUpdate]()
		query = spawnSessionsTextSearch(18, "quokka", updates)
		synctest.Wait()
		query()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if update, ok, _ := updates.TryRecv(); ok {
			t.Fatalf("a cancelled search answered: %#v", update)
		}
	})
}

// readHTTPRequest reads one request's line and headers, which end at the
// empty line.
func readHTTPRequest(reader *bufio.Reader) (string, error) {
	requestLine, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", err
		}
		if line == "\r\n" {
			return strings.TrimRight(requestLine, "\r\n"), nil
		}
	}
}

// writeHTTPJSON answers one request and closes the connection.
func writeHTTPJSON(conn net.Conn, status, body string) error {
	_, err := fmt.Fprintf(conn,
		"HTTP/1.1 %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		status, len(body), body)
	return err
}

func TestWikiSyncEpisodeStopsOnWatchLossRefusalOrEpochChange(t *testing.T) {
	for _, failure := range []string{"loss", "refusal", "epoch"} {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		check(t, err)
		api, err := client.NewHttpDaemonClient("http://"+listener.Addr().String(), "wiki-sync-test")
		check(t, err)
		served := make(chan error, 1)
		go func() {
			served <- func() error {
				for step := range 2 {
					conn, err := listener.Accept()
					if err != nil {
						return err
					}
					err = func() error {
						defer conn.Close()
						requestLine, err := readHTTPRequest(bufio.NewReader(conn))
						if err != nil {
							return err
						}
						want := "POST /api/v1/wiki/sync HTTP/1.1"
						if step != 0 {
							want = "GET /api/v1/wiki/sync/watch?epoch=original&after=1 HTTP/1.1"
						}
						if requestLine != want {
							return fmt.Errorf("%s: request %q, want %q", failure, requestLine, want)
						}
						switch {
						case step == 1 && failure == "loss":
							return nil
						case step == 1 && failure == "refusal":
							return writeHTTPJSON(conn, "503 Service Unavailable", `{"error":"restarting","code":"daemon_handoff"}`)
						}
						epoch := "original"
						if step == 1 {
							epoch = "replacement"
						}
						target := uint64(2)
						body, err := json.Marshal(client.WikiSyncStatus{
							Epoch:     epoch,
							Version:   1,
							Started:   1,
							Requested: 2,
							Target:    &target,
						})
						if err != nil {
							return err
						}
						return writeHTTPJSON(conn, "200 OK", string(body))
					}()
					if err != nil {
						return err
					}
				}
				return nil
			}()
		}()
		var states []client.WikiSyncStatus
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		result := followWikiSync(ctx, api, func(state client.WikiSyncStatus) {
			states = append(states, state)
		})
		timedOut := ctx.Err() != nil
		cancel()
		if timedOut {
			t.Fatalf("%s: a failed episode must stop without reconnecting", failure)
		}
		if result == nil {
			t.Fatalf("%s: the episode must fail", failure)
		}
		if len(states) != 1 {
			t.Fatalf("%s: replacement state must not reach the surface: %d states", failure, len(states))
		}
		check(t, <-served)
		listener.Close()
	}
}

// The follower remains subscribed after sync completion so a later backfill
// publication reaches the same dashboard refresh path.
func TestWikiSyncEpisodeFollowsBackfillPublication(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	defer listener.Close()
	api, err := client.NewHttpDaemonClient("http://"+listener.Addr().String(), "wiki-sync-test")
	check(t, err)
	served := make(chan error, 1)
	go func() {
		for step := range 2 {
			conn, err := listener.Accept()
			if err != nil {
				served <- err
				return
			}
			line, err := readHTTPRequest(bufio.NewReader(conn))
			if err != nil {
				conn.Close()
				served <- err
				return
			}
			want := "POST /api/v1/wiki/sync HTTP/1.1"
			if step == 1 {
				want = "GET /api/v1/wiki/sync/watch?epoch=original&after=1 HTTP/1.1"
			}
			if line != want {
				conn.Close()
				served <- fmt.Errorf("request %q, want %q", line, want)
				return
			}
			target := uint64(1)
			body, err := json.Marshal(client.WikiSyncStatus{Epoch: "original", Version: uint64(step + 1), Requested: 1, Started: 1, Finished: 1, Successful: 1, Target: &target})
			if err == nil {
				err = writeHTTPJSON(conn, "200 OK", string(body))
			}
			conn.Close()
			if err != nil {
				served <- err
				return
			}
		}
		served <- nil
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var states []client.WikiSyncStatus
	err = followWikiSync(ctx, api, func(status client.WikiSyncStatus) {
		states = append(states, status)
		if status.Version == 2 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("follower: %v", err)
	}
	if len(states) != 2 || states[1].Version != 2 {
		t.Fatalf("statuses: %+v", states)
	}
	check(t, <-served)
}

// createWaitServe is a fake daemon that serves one scripted answer per
// connection: a nil entry reads the request and drops the connection. The
// returned function waits for the script to finish.
func createWaitServe(t *testing.T, script []*[2]string) (*client.HttpDaemonClient, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	t.Cleanup(func() { listener.Close() })
	api, err := client.NewHttpDaemonClient("http://"+listener.Addr().String(), "create-test")
	check(t, err)
	served := make(chan error, 1)
	go func() {
		served <- func() error {
			for _, answer := range script {
				conn, err := listener.Accept()
				if err != nil {
					return err
				}
				err = func() error {
					defer conn.Close()
					requestLine, err := readHTTPRequest(bufio.NewReader(conn))
					if err != nil {
						return err
					}
					if want := "POST /api/v1/sessions/session-1/create/wait HTTP/1.1"; requestLine != want {
						return fmt.Errorf("request %q, want %q", requestLine, want)
					}
					if answer == nil {
						return nil
					}
					return writeHTTPJSON(conn, answer[0], answer[1])
				}()
				if err != nil {
					return err
				}
			}
			return nil
		}()
	}()
	return api, func() {
		t.Helper()
		check(t, <-served)
	}
}

// Dropped connections, then the answer: the wait reconnects each time and
// ends Finished.
func TestTheCreateWaitReconnectsAfterADroppedConnection(t *testing.T) {
	api, server := createWaitServe(t, []*[2]string{nil, nil, {"204 No Content", ""}})
	cancelled := new(atomic.Bool)
	outcome, err := followCreateWait(context.Background(), "session-1", cancelled, func(ctx context.Context) error {
		return api.WaitCreateSession(ctx, "session-1")
	})
	check(t, err)
	if _, ok := outcome.(daemonfeed.LifecycleSuccessCreated); !ok {
		t.Fatalf("outcome %#v, want Created", outcome)
	}
	server()
}

func TestARefusalEndsTheCreateWaitWithItsReason(t *testing.T) {
	api, server := createWaitServe(t, []*[2]string{{"409 Conflict", `{"error":"clone refused"}`}})
	cancelled := new(atomic.Bool)
	_, err := followCreateWait(context.Background(), "session-1", cancelled, func(ctx context.Context) error {
		return api.WaitCreateSession(ctx, "session-1")
	})
	if err == nil {
		t.Fatal("a refusal ends the wait")
	}
	if !strings.Contains(err.Error(), "clone refused") {
		t.Fatalf("error %q", err)
	}
	server()
}
