package sessionruntime

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// The executable used by credential sync is this test binary. Dispatch its
// private helper request to the per-test fixture while preserving its process
// boundary and cancellation behavior.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == targets.AWSHelperArg && os.Getenv("MJ_TEST_AWS_HELPER") == "1" {
		os.Exit(runAWSFixture())
	}
	os.Exit(m.Run())
}

func runAWSFixture() int {
	var request struct {
		Profile     string              `json:"profile"`
		Role        *core.AwsRoleConfig `json:"role"`
		SessionName string              `json:"session_name"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&request); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	args := []string{filepath.Join(os.Getenv("PATH"), "aws")}
	if request.Role == nil {
		args = append(args, "configure", "export-credentials")
	} else {
		args = append(args, "sts", "assume-role", "--role-session-name", request.SessionName)
	}
	if request.Profile != "" {
		args = append(args, "--profile", request.Profile)
	}
	if filepath.Ext(args[0]) == "" { // StandInProgram writes a .py on Windows.
		if _, err := os.Stat(args[0] + ".py"); err == nil {
			args[0] += ".py"
		}
	}
	command := exec.Command(os.Getenv("MJ_TEST_PYTHON"), args...)
	result, err := core.RunWithInput(command, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_, _ = os.Stdout.Write(result.Stdout)
	_, _ = os.Stderr.Write(result.Stderr)
	return result.Status.ExitCode()
}
