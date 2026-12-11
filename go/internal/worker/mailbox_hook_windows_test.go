//go:build windows

package worker

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsMailboxHookConnectsAndDrains(t *testing.T) {
	root := core.ShortTempDir(t)
	socket := filepath.Join(root, "control.sock")
	listener := mailboxListen(t, socket)
	defer listener.Close()
	served := mailboxHookServe(listener, core.RelayResponsePayloadMailboxDrained{})
	var output bytes.Buffer
	if err := mailboxHookRunWithTimeout(socket, "PostToolBatch", HookOutputFormatStandard, strings.NewReader("{}"), &output, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if output.String() != "{}\n" {
		t.Fatalf("output = %q", output.String())
	}
}
