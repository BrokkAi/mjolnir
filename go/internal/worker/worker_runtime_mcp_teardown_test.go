package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func startTeardownMCP(t *testing.T, root, socket string, relay *RelayCell) (func(), <-chan struct{}) {
	t.Helper()
	if socket == UtilMCPSocket {
		g := utilMCPTestService(t, root, relay, newDispatchWakeChannel())
		return g.Shutdown, g.stopped
	}
	endpoint, err := subagentsOpenEndpoint(root, relay, nil, nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	g, err := subagentsServe(nil, root, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	return g.Release, g.task.Done()
}

func TestMCPSocketShutdownJoinsHandler(t *testing.T) {
	for _, socket := range []string{UtilMCPSocket, SubagentSocket} {
		t.Run(socket, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := core.ShortTempDir(t)
				relay := utilMCPTestRelay(t, root)
				defer relay.Close()
				stop, done := startTeardownMCP(t, root, socket, relay)
				conn, err := core.ConnectLocalStream(filepath.Join(root, socket))
				if err != nil {
					stop()
					t.Fatal(err)
				}
				defer conn.Close()
				// Hold the writer while the client's synchronous write queues behind it.
				held, resume := make(chan struct{}), make(chan struct{})
				relay.WriteDetached(func(*DurableRelay) { close(held); <-resume })
				<-held
				// Clear the barrier's own notification. Only the client can send the next one.
				wake := relay.writer.queue.wake
				select {
				case <-wake:
				default:
				}
				var request any = core.UtilMcpRpcRequest{Tool: core.ParkToolName}
				if socket == SubagentSocket {
					request = core.SubagentToolRequest{RequestID: "join", CreatedAtMs: 1, Action: core.SubagentToolActionListAgents{}}
				}
				if err := json.NewEncoder(conn).Encode(request); err != nil {
					close(resume)
					stop()
					t.Fatal(err)
				}
				<-wake
				returned := make(chan struct{})
				go func() { stop(); close(returned) }()
				synctest.Wait()
				select {
				case <-returned:
					t.Error("shutdown returned while the handler was waiting for its relay write")
				default:
				}
				close(resume)
				<-returned
				<-done
			})
		})
	}
}

func TestMCPSocketShutdownInterruptsHandshake(t *testing.T) {
	for _, socket := range []string{UtilMCPSocket, SubagentSocket} {
		t.Run(socket, func(t *testing.T) {
			root := core.ShortTempDir(t)
			relay := utilMCPTestRelay(t, root)
			defer relay.Close()
			stop, done := startTeardownMCP(t, root, socket, relay)
			path := filepath.Join(root, socket)
			defer stop()
			if runtime.GOOS == "windows" {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var descriptor struct{ Port uint16 }
				if err := json.Unmarshal(data, &descriptor); err != nil {
					t.Fatal(err)
				}
				conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", descriptor.Port))
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				// Read the server challenge but never send the final proof.
				if _, err := conn.Write(make([]byte, 32)); err != nil {
					t.Fatal(err)
				}
				if _, err := conn.Read(make([]byte, 1)); err != nil {
					t.Fatal(err)
				}
			} else {
				// Unix has no handshake. Leave the first request unfinished instead.
				conn, err := core.ConnectLocalStream(path)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
			}
			// On Windows a join without closing the pending stream would
			// still succeed when the authentication deadline expires.
			started := time.Now()
			stop()
			select {
			case <-done:
			default:
				t.Error("accept task still running after shutdown")
			}
			if runtime.GOOS == "windows" && time.Since(started) >= core.AuthHandshakeTimeout/2 {
				t.Error("shutdown waited for authentication timeout")
			}
		})
	}
}

func TestAbandonedACPSetupClosesMCPSockets(t *testing.T) {
	root := core.ShortTempDir(t)
	relay := utilMCPTestRelay(t, root)
	defer relay.Close()
	role := core.SubagentMcpRoleChild
	setup, err := buildACPSetup(acpPreparationSetup{
		root: root, relay: relay, config: launchConfig(root),
		gitSetup:        &gitSetup{path: filepath.Join(root, "setup")},
		sharedSubagents: newSharedSubagents(nil, nil), subagentRole: &role,
		dispatchWake: newDispatchWakeChannel(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer setup.utilMCPGuard.Shutdown()
	defer setup.subagentSocketGuard.Release()
	sub := setup.subagentSocketGuard.owner.guard.task.Done()
	util := setup.utilMCPGuard.controller.service.stopped
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resume := make(chan struct{})
	var work sync.WaitGroup
	err = core.TrackBlockingWork(ctx, &work, func(ctx context.Context) error {
		_, err := boundedACPSetup(ctx, &preparationStepBudget{}, func(context.Context) (*preparedAcpSetup, error) {
			// Cancel after both sockets opened, then withhold the successful
			// result until the waiting caller has abandoned the step.
			cancel()
			<-resume
			return setup, nil
		})
		return err
	})
	close(resume)
	work.Wait()
	if err == nil {
		t.Fatal("setup was not abandoned")
	}
	for name, done := range map[string]<-chan struct{}{"subagent": sub, "utility": util} {
		select {
		case <-done:
		default:
			t.Errorf("%s service still running after abandoned setup", name)
		}
	}
}
