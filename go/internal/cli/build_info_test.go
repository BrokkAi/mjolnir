package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestBuildInfoReportsChannelAndImageAndStaysHidden(t *testing.T) {
	if help := rootHelp(t); strings.Contains(help, "build-info") {
		t.Fatalf("build-info appeared in --help:\n%s", help)
	}
	parsed, err := parseCommandLine([]string{"build-info"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := parsed.command.(commandBuildInfo); !ok {
		t.Fatalf("build-info parsed as %T", parsed.command)
	}
	if got := commandName(parsed.command); got != "build-info" {
		t.Fatalf("command name = %q, want build-info", got)
	}
	var stderr bytes.Buffer
	output := captureStdout(t, func() error {
		if code := Main([]string{"build-info"}, &bytes.Buffer{}, &stderr, DaemonHooks{}); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		return nil
	})
	want := "channel=\nimage=" + core.ReleaseContainerImage + "\n"
	if output != want {
		t.Fatalf("build-info output = %q, want %q", output, want)
	}
}
