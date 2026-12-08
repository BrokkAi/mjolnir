// Port of mj-daemon/src/daemon/tests.rs, lines 9539-9650 (dmn-t): the
// dashboard startup after a saved sidebar size, a startup larger than a frame,
// and the oversized daemon response.

package daemon

import (
	"context"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Hard-won: 1b13e4a69: reopening a dashboard before the config refresh restored a stale sidebar size.
func TestSavedSidebarSizeIsInTheNextDashboardStartupWithoutARefresh(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	const child = "MJ_SIDEBAR_SAVE_STARTUP_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "sidebar-save-startup").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestDashboardHTTPAPI(t, state)
	// No periodic config refresher runs in this fixture: the save itself must
	// install the preference before acknowledging it to the terminal.
	for _, size := range []core.PaneSize{core.PaneSizeMinimized, core.PaneSizeStandard} {
		if err := api.HTTP.SaveSidebarSize(ctx, size); err != nil {
			t.Fatal(err)
		}
		saved, err := core.ConfigLoad()
		if err != nil {
			t.Fatal(err)
		}
		if saved.SidebarSize != size {
			t.Fatalf("saved sidebar size = %v, want %v", saved.SidebarSize, size)
		}
		startup, err := api.HTTP.DashboardStartup(ctx, "reopened-dashboard", "default")
		if err != nil {
			t.Fatal(err)
		}
		if installed := startup.Runtime.Projection.Metadata.InstalledConfig().SidebarSize; installed != size {
			t.Fatalf("the next dashboard startup holds sidebar size %v, want %v", installed, size)
		}
	}
	api.Stop(t)
}

// Hard-won: 0bd61a289: dashboard startup failed when live session state exceeded one frame.
func TestDashboardStartupLargerThanAFrameArrivesWhole(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	session := runtimeTestSession("large-draft", "default", core.SessionStateRunning)
	session.DraftInput = strings.Repeat("draft 🙂\n", client.MaxFrameBytes/8)
	expected := session.DraftInput
	if len(expected) <= client.MaxFrameBytes {
		t.Fatalf("the draft of %d bytes does not exceed a frame", len(expected))
	}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	api := startTestDashboardHTTPAPI(t, state)
	startup, err := api.HTTP.DashboardStartup(ctx, "large-dashboard", "default")
	if err != nil {
		t.Fatal(err)
	}
	record := startup.Runtime.Projection.Records.GetShared("large-draft")
	if record == nil {
		t.Fatal("the startup lacks the large session")
	}
	if record.DraftInput != expected {
		t.Fatalf("the startup holds a draft of %d bytes, want %d", len(record.DraftInput), len(expected))
	}
	api.Stop(t)
}

func TestOversizedResponseReportsItsSizeAndKeepsConnectionUsable(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	address := listener.Addr().String()
	sender := core.Spawn(func() error {
		stream, err := net.Dial("tcp", address)
		if err != nil {
			return err
		}
		defer stream.Close()
		for _, response := range []client.ResponseEnvelope{
			{
				ProtocolVersion: client.ProtocolVersion,
				RequestID:       7,
				Result: client.DaemonOk[client.DaemonReply](client.DaemonReplyUpgradeBlockers{
					Blockers: []string{strings.Repeat("x", client.MaxFrameBytes)},
				}),
			},
			{
				ProtocolVersion: client.ProtocolVersion,
				RequestID:       8,
				Result:          client.DaemonOk[client.DaemonReply](client.DaemonReplyPong{}),
			},
		} {
			if err := writeResponse(ctx, stream, response); err != nil {
				return err
			}
		}
		return nil
	})
	stream, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	response, err := client.ReadFrame[client.ResponseEnvelope](stream)
	if err != nil {
		t.Fatal(err)
	}
	if response.RequestID != 7 {
		t.Fatalf("request id = %d, want 7", response.RequestID)
	}
	if response.Result.Err == nil {
		t.Fatal("an oversized response is reported as an error")
	}
	message := *response.Result.Err
	if !strings.Contains(message, "upgrade_blockers response for request 7") {
		t.Fatalf("%s", message)
	}
	if !strings.Contains(message, strconv.Itoa(client.MaxFrameBytes)) {
		t.Fatalf("%s", message)
	}
	response, err = client.ReadFrame[client.ResponseEnvelope](stream)
	if err != nil {
		t.Fatal(err)
	}
	if response.RequestID != 8 {
		t.Fatalf("request id = %d, want 8", response.RequestID)
	}
	if _, pong := response.Result.Ok.(client.DaemonReplyPong); response.Result.Err != nil || !pong {
		t.Fatalf("the next response = %+v", response.Result)
	}
	if sent, err := sender.Join(ctx); err != nil || sent != nil {
		t.Fatalf("the sender ended with %v, %v", sent, err)
	}
}
