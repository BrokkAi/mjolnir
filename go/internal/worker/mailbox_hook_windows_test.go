//go:build windows

package worker

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsMailboxHookFailsOpenWithoutConnecting(t *testing.T) {
	root := core.ShortTempDir(t)
	socket := filepath.Join(root, "control.sock")
	listener := mailboxListen(t, socket)
	defer listener.Close()
	var output bytes.Buffer
	if err := mailboxHookRunWithTimeout(socket, "PostToolBatch", HookOutputFormatStandard, strings.NewReader("{}"), &output, time.Second); err != nil {
		t.Fatal(err)
	}
	if output.String() != "{}\n" {
		t.Fatalf("output = %q", output.String())
	}
	for _, request := range []core.RelayRequest{core.RelayRequestDrainMailbox{}, core.RelayRequestAckMailbox{}, core.RelayRequestAntigravityStop{}} {
		if _, err := mailboxHookSendRequest(socket, request, time.Now().Add(time.Second), new(*int64), new(*int64)); err == nil || !strings.Contains(err.Error(), "not yet available") {
			t.Fatalf("request %T: %v", request, err)
		}
	}
	if err := listener.SetDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	pending, err := listener.listener.AcceptPending()
	if err == nil {
		pending.Close()
		t.Fatal("mailbox hook connected while gated")
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(err)
	}
}
