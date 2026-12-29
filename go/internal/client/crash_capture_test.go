package client

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

func TestClientCrashCapture(t *testing.T) {
	switch os.Getenv("MJ_TEST_CLI_CRASH") {
	case "1":
		StartCrashCapture(ProcessKindCli)
		go func() { panic("client panic") }()
		select {}
	case "exit":
		StartCrashCapture(ProcessKindCli)
		FinishCrashCapture()
		os.Exit(0)
	}
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	dir := core.CurrentDataLayout().LogsDir()
	if err := core.CreateOwnerOnlyDirectory(dir); err != nil {
		t.Fatal(err)
	}
	// A normal exit leaves no crash file.
	t.Setenv("MJ_TEST_CLI_CRASH", "exit")
	if out, err := core.RunWithInput(exec.Command(os.Args[0], "-test.run=^TestClientCrashCapture$"), nil); err != nil || !out.Status.Success() {
		t.Fatalf("normal exit: %v %s", err, out.Stderr)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "mj-cli-*.crash")); len(files) != 0 {
		t.Fatalf("normal exit left %v", files)
	}
	t.Setenv("MJ_TEST_CLI_CRASH", "1")
	out, err := core.RunWithInput(exec.Command(os.Args[0], "-test.run=^TestClientCrashCapture$"), nil)
	files, _ := filepath.Glob(filepath.Join(dir, "mj-cli-*.crash"))
	if err != nil || len(files) != 1 {
		t.Fatalf("%v %v %s", err, files, out.Stderr)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(string(data), "\n")
	var h telemetry.CrashHeader
	cat, ok := telemetry.CrashCategory(data)
	id, kind, nonce, valid := parseClientCrash(filepath.Base(files[0]))
	if json.Unmarshal([]byte(strings.TrimPrefix(line, "mj-crash ")), &h) != nil || !valid || int(id.Pid) != out.Status.Pid() || kind != "cli" || h.Process != kind || h.Launch != nonce || h.Capture != "off" || !ok || cat != "panic" {
		t.Fatalf("unexpected crash %s", data)
	}
}
