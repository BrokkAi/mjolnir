package telemetry

import (
	"strings"
	"testing"
)

// The daemon cannot verify a client's frames against its executable, so it
// accepts only the shapes crashFrames produces and drops anything else.
func TestClientCrashEventBoundary(t *testing.T) {
	valid := ClientCrash{Process: ProcessCLI, Launch: strings.Repeat("a", 32), Version: "1.2.3", Revision: "abcdef0", Channel: "release", OS: "linux", Arch: "amd64", Capture: CaptureLocal, Category: "panic"}
	withFrame := func(function, filename string) ClientCrash {
		c := valid
		c.Frames = []CrashFrame{{Function: "internal/cli.run", Filename: "internal/cli/main.go", Line: 1}, {Function: function, Filename: filename, Line: 2}}
		return c
	}
	for _, tc := range []struct {
		name, function, filename string
		kept                     bool
	}{
		{"method value", "internal/client.(*crashCapture).handoff-fm", "internal/client/crash_capture.go", true},
		{"closure", "internal/client.scheduleCrashHandoff.func1.1", "internal/client/crash_capture.go", true},
		{"bare extension", "internal/client.f", "internal/client/.go", false},
		{"dot name", "internal/client.f", "internal/client/..go", false},
		{"traversal", "internal/client.f", "internal/client/../x.go", false},
		{"other package", "internal/client.f", "internal/server/x.go", false},
		{"absolute", "internal/client.f", "/home/user/x.go", false},
		{"external", "os.Exit", "os/proc.go", false},
	} {
		event, destination, ok, invalid := ClientCrashEvent(withFrame(tc.function, tc.filename), Decision{Collect: true})
		if !ok || invalid != "" || destination != DestinationLocal {
			t.Fatalf("%s: ok=%v invalid=%q destination=%q", tc.name, ok, invalid, destination)
		}
		if stack := event.Exception.Values[0].Stacktrace; (stack != nil) != tc.kept {
			t.Errorf("%s: stack %+v, kept %v", tc.name, stack, tc.kept)
		}
	}
	for _, category := range []string{"signal/SIGQUIT", "panic: secret", "runtime_error/", "fatal/no_heading/x"} {
		c := valid
		c.Category = category
		if _, _, ok, invalid := ClientCrashEvent(c, Decision{Collect: true}); ok || invalid != "category" {
			t.Errorf("category %q: ok=%v invalid=%q", category, ok, invalid)
		}
	}
}
