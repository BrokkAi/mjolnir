package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestCrashHelper(t *testing.T) {
	mode := os.Getenv("MJ_TEST_CRASH_MODE")
	if mode == "" {
		return
	}
	path := os.Getenv("MJ_TEST_CRASH_PATH")
	header := CrashHeader{Schema: 1, Process: "worker", Launch: "test-launch", Capture: "off"}
	if os.Getenv("MJ_TEST_CRASH_DAEMON") != "" { // An enabled daemon crash, with a forged trace in the panic value.
		header = NewCrashHeader("daemon", "test-launch")
		header.Capture = CaptureLocal
		// This is a genuine stack with matching symbols and offsets, but
		// from a different goroutine. It must not enter the event.
		crashPanicValue = "canary /home/canary/private\n\n" + string(debug.Stack())
	}
	if err := OpenCrashFile(path, header, mode == "reexec-child"); err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "panic", "reexec-child":
		go crashOuter(crashPanic)
		select {}
	case "inline":
		go crashOuter(crashMiddle)
		select {}
	case "nil":
		go crashOuter(crashNil)
		select {}
	case "repanic", "twice", "boom":
		go crashWithRecovery()
		select {}
	case "overflow":
		// A throw that fires under the race detector too, where a deadlock
		// is not reported.
		debug.SetMaxStack(1 << 20)
		recurse(0)
	case "signal":
		if err := os.WriteFile(path+".ready", []byte("ready"), 0600); err != nil {
			t.Fatal(err)
		}
		for {
			time.Sleep(time.Hour)
		}
	case "reexec":
		cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelper$")
		cmd.Env = append(os.Environ(), "MJ_TEST_CRASH_MODE=reexec-child")
		if err := cmd.Run(); err == nil {
			t.Fatal("child did not crash")
		}
		os.Exit(1)
	}
}

var crashPanicValue = "test panic"

//go:noinline
func crashOuter(inner func()) {
	growCrashStack()
	inner()
}

// Only tiny should inline, leaving independently verifiable callers on
// either side of the physical frame that contains it.
//
//go:noinline
func crashMiddle() { tiny() }

func tiny() { crashPanic() }

//go:noinline
func crashPanic() { panic(crashPanicValue) }

// Keep the instruction before the fault on a different source line.
//
//go:noinline
func nilPointer() *int { return nil }

//go:noinline
func crashNil() {
	p := nilPointer()
	*p = 1
}

// growCrashStack leaves the goroutine's stack with room below the caller's
// frame. Windows delivers a fault on the faulting goroutine's own stack, and
// its record does not fit a fresh stack on a processor with AMX, where the Go
// runtime then dies instead of panicking (golang/go#81238).
//
//go:noinline
func growCrashStack() byte {
	var room [64 << 10]byte
	room[len(os.Args)] = 1
	return room[len(room)-1]
}

func crashWithRecovery() {
	mode := os.Getenv("MJ_TEST_CRASH_MODE")
	defer crashRepanic()
	if mode == "twice" {
		defer crashRepanic()
	}
	if mode == "boom" {
		panic("boom")
	}
	crashOuter(crashNil)
}

// Like workerbin.recordWorkerLastWords, re-panic before the defer returns.
func crashRepanic() {
	if recovered := recover(); recovered != nil {
		panic(recovered)
	}
}

// recurse grows the stack until the runtime stops the process.
func recurse(depth int) int {
	var frame [256]byte
	frame[0] = byte(depth)
	return recurse(depth+1) + int(frame[0]) //nolint:staticcheck // The recursion is the point: it overflows the stack.
}

func TestCrashFiles(t *testing.T) {
	cases := []struct{ mode, category string }{{"panic", "panic"}, {"nil", "runtime_error/nil_pointer"}, {"overflow", "fatal/no_heading"}}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		cases = append(cases, struct{ mode, category string }{"signal", "signal/SIGQUIT"}, struct{ mode, category string }{"reexec", "panic"})
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "crash")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrashHelper$")
			cmd.Env = append(os.Environ(), "MJ_TEST_CRASH_MODE="+tc.mode, "MJ_TEST_CRASH_PATH="+path)
			var output bytes.Buffer
			cmd.Stdout = &output
			cmd.Stderr = &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if tc.mode == "signal" {
				for {
					if _, err := os.Stat(path + ".ready"); err == nil {
						break
					}
					if ctx.Err() != nil {
						t.Fatal(ctx.Err())
					}
					time.Sleep(10 * time.Millisecond)
				}
				if err := cmd.Process.Signal(syscall.Signal(3)); err != nil {
					t.Fatal(err)
				}
			}
			if err := cmd.Wait(); err == nil {
				t.Fatal("helper did not crash")
			}
			if ctx.Err() != nil {
				t.Fatalf("helper timed out: %s", output.String())
			}
			if err := core.CheckOwnerOnlyPath(path, 0o600); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read crash: %v; output: %s", err, output.String())
			}
			line, _, ok := bytes.Cut(data, []byte("\n"))
			if !ok || !bytes.HasPrefix(line, []byte("mj-crash ")) {
				t.Fatalf("missing header: %q", data)
			}
			var header CrashHeader
			if err := json.Unmarshal(bytes.TrimPrefix(line, []byte("mj-crash ")), &header); err != nil {
				t.Fatal(err)
			}
			if header.Schema != 1 || header.Process != "worker" || header.Launch != "test-launch" || header.Capture != "off" {
				t.Fatalf("header: %+v", header)
			}
			category, hasCrash := CrashCategory(data)
			expected := category == tc.category
			if tc.mode == "overflow" {
				expected = expected || category == "fatal/stack_overflow"
			}
			if !hasCrash || !expected {
				t.Fatalf("category=%q hasCrash=%v output=%s crash=%s", category, hasCrash, output.String(), data)
			}
			if bytes.Count(data, []byte("mj-crash ")) != 1 {
				t.Fatal("expected exactly one header")
			}
			if tc.mode == "overflow" {
				t.Logf("fatal heading present: %v", bytes.Contains(data, []byte("fatal error: ")))
			}
		})
	}
}

func TestCrashCategoryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		sample, category string
		hasCrash         bool
	}{
		{"mj-crash {}\n", "unknown", false}, {"panic: test\n", "panic", true}, {"SIGABRT: abort\n", "signal/SIGABRT", true}, {"SIGSECRET: private\n", "signal/other", true}, {"panic: incomplete", "unknown", true}, {"mj-crash {}\n" + strings.Repeat(" ", 4096) + "panic: beyond sample\n", "unknown", true},
	} {
		got, has := CrashCategory([]byte(tc.sample))
		if got != tc.category || has != tc.hasCrash {
			t.Errorf("category=%q hasCrash=%v, want %q %v", got, has, tc.category, tc.hasCrash)
		}
	}
}

func crashSample(t *testing.T, mode, traceback string) []byte {
	t.Helper()
	crash := filepath.Join(t.TempDir(), "crash")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrashHelper$")
	cmd.Env = append(os.Environ(), "MJ_TEST_CRASH_MODE="+mode, "MJ_TEST_CRASH_PATH="+crash, "MJ_TEST_CRASH_DAEMON=1", "GOTRACEBACK="+traceback)
	if out, err := core.RunWithInput(cmd, nil); err != nil || out.Status.Success() {
		t.Fatalf("helper did not crash: %v %s", err, out.Stderr)
	}
	data, err := os.ReadFile(crash)
	if err != nil {
		t.Fatal(err)
	}
	return data[:min(len(data), CrashSampleSize)] // What the daemon reads.
}

func TestCrashRepanic(t *testing.T) {
	for _, tc := range []struct {
		mode, traceback string
		want            []string
	}{
		{"repanic", "single", []string{"crashWithRecovery", "crashOuter", "crashNil", "crashRepanic"}},
		{"twice", "single", []string{"crashWithRecovery", "crashOuter", "crashNil", "crashRepanic", "crashRepanic"}},
		{"boom", "single", []string{"crashWithRecovery", "crashRepanic"}},
		{"repanic", "system", []string{"crashWithRecovery", "crashOuter", "crashNil", "crashRepanic"}},
	} {
		t.Run(tc.mode+"/"+tc.traceback, func(t *testing.T) {
			sample := crashSample(t, tc.mode, tc.traceback)
			event, _, ok := CrashEvent(sample, "daemon", Decision{Collect: true})
			if !ok {
				t.Fatalf("missing event\n%s", sample)
			}
			stack := event.Exception.Values[0].Stacktrace
			if stack == nil || len(stack.Frames) != len(tc.want) {
				t.Fatalf("got %+v, want %v\n%s", stack, tc.want, sample)
			}
			for i, frame := range stack.Frames {
				if frame.Function != "internal/telemetry."+tc.want[i] || frame.Filename != "internal/telemetry/crash_test.go" || frame.Line <= 0 {
					t.Fatalf("unexpected frame %d: %+v\n%s", i, frame, sample)
				}
			}
			var h CrashHeader
			header, body, _ := bytes.Cut(sample, []byte("\n"))
			if err := json.Unmarshal(header[len("mj-crash "):], &h); err != nil {
				t.Fatal(err)
			}
			checkCompatibleWorkerCrash(t, h, string(body), stack.Frames)
			if tc.mode == "repanic" {
				// End after the whole boundary pair, before the fault itself.
				fault := bytes.Index(sample, []byte(modulePrefix+"internal/telemetry.crashNil("))
				if fault < 0 {
					t.Fatal("missing fault in traceback")
				}
				short, _, ok := CrashEvent(sample[:fault], "daemon", Decision{Collect: true})
				if !ok || short.Exception.Values[0].Stacktrace != nil {
					t.Fatal("accepted a boundary without a faulting frame")
				}
			}
		})
	}
}

func TestCrashTrapBoundaries(t *testing.T) {
	const frame = "p.f()\n\tp/f.go:1 +0x12\n"
	const inline = "p.tiny(...)\n\tp/tiny.go:1\n"
	const signal = "runtime.sigpanic()\n\truntime/signal.go:1 +0x10\n"
	const boundary = "panic()\n\truntime/panic.go:2 +0x20\n"
	for _, tc := range []struct {
		trace     string
		hasSignal bool
		want      []int // Interrupted physical frame indices.
	}{
		{frame + boundary + frame, false, nil},
		{frame + boundary + inline + frame + frame, true, []int{2}},
		{frame + signal + inline + frame + boundary + frame + signal + frame, true, []int{2, 6}},
	} {
		calls := parseCrashCalls(tc.trace, tc.hasSignal)
		var got []int
		for i, c := range calls {
			if c.trap {
				got = append(got, i)
			}
		}
		if len(calls) == 0 || !slices.Equal(got, tc.want) {
			t.Errorf("traps %v, want %v in %q", got, tc.want, tc.trace)
		}
	}
	for _, bad := range []string{boundary + inline, signal, "panic()\n\truntime/panic.go:2 +0xg\n" + frame} {
		if calls := parseCrashCalls(frame+bad, true); calls != nil {
			t.Errorf("accepted malformed boundary %q", bad)
		}
	}
}

func TestDaemonCrashEventStacktrace(t *testing.T) {
	for _, tc := range []struct{ mode, inner string }{{"panic", "crashPanic"}, {"nil", "crashNil"}, {"inline", "crashPanic"}} {
		t.Run(tc.mode, func(t *testing.T) {
			traceback := "single"
			if tc.mode == "panic" {
				traceback = "all"
			}
			sample := crashSample(t, tc.mode, traceback)
			frames := func(sample []byte) []CrashFrame {
				event, _, ok := CrashEvent(sample, "daemon", Decision{Collect: true})
				if encoded, _ := json.Marshal(event); !ok || bytes.Contains(encoded, []byte("canary")) {
					t.Fatalf("event ok=%v: %s", ok, encoded)
				}
				if st := event.Exception.Values[0].Stacktrace; st != nil {
					return st.Frames
				}
				return nil
			}
			got, want := frames(sample), []string{"internal/telemetry.crashOuter", "internal/telemetry." + tc.inner}
			if tc.mode == "inline" {
				_, rest, inlined := strings.Cut(string(sample), ".tiny(...)\n\t")
				if inlined {
					location, _, _ := strings.Cut(rest, "\n")
					if strings.Contains(location, " +0x") {
						t.Fatalf("expected an inline location, got %q", location)
					}
					t.Logf("observed tiny(...) at %s without a PC offset", location)
				} else {
					// go-dev disables inlining. All four physical frames must match.
					want = slices.Insert(want, 1, "internal/telemetry.crashMiddle", "internal/telemetry.tiny")
				}
			}
			if len(got) != len(want) {
				t.Fatalf("frames %+v, want %v\n%s", got, want, sample)
			}
			for i, f := range got { // Oldest first.
				if f.Function != want[i] || f.Filename != "internal/telemetry/crash_test.go" || f.Line <= 0 {
					t.Fatalf("frame %d: %+v, want %s", i, f, want[i])
				}
			}

			var h CrashHeader
			if err := json.Unmarshal(sample[len("mj-crash "):bytes.IndexByte(sample, '\n')], &h); err != nil || len(h.Executable) != 64 {
				t.Fatalf("header %+v: %v", h, err)
			}
			start := bytes.Index(sample, []byte("\n\ngoroutine "))
			if tc.mode == "panic" {
				first, _, more := strings.Cut(string(sample[start+2:]), "\n\ngoroutine ")
				if !more {
					t.Fatal("GOTRACEBACK=all did not capture another goroutine")
				}
				// Even another fully verifiable stack adds no callers.
				fatal := "fatal error: concurrent map writes\n\n" + first + "\n"
				for _, rest := range []string{"", "\n" + first + "\n", "\ngoroutine 2 [sleep]:\n" + strings.Repeat("x", CrashSampleSize)} {
					dump := sampleFor(t, h, fatal+rest)
					if verified := frames(dump[:min(len(dump), CrashSampleSize)]); !slices.Equal(verified, got) {
						t.Errorf("fatal error frames %+v, want %+v", verified, got)
					}
				}
				// The same first stack ending at the sample limit does not
				// establish a boundary, even with a complete last line.
				dump := sampleFor(t, h, fatal)
				padded := bytes.Replace(dump, []byte("writes"), []byte("writes"+strings.Repeat("x", CrashSampleSize-len(dump))), 1)
				if verified := frames(padded); verified != nil {
					t.Errorf("capped first goroutine: %+v", verified)
				}
				checkCompatibleWorkerCrash(t, h, fatal, got)
			}

			body := start + bytes.Index(sample[start:], []byte("[running]:\n")) + len("[running]:\n")
			after := func(old, new string) []byte { // The first old in the real trace becomes new.
				return append(append([]byte{}, sample[:body]...), bytes.Replace(sample[body:], []byte(old), []byte(new), 1)...)
			}
			if tc.mode == "panic" {
				const outer = modulePrefix + "internal/telemetry.crashOuter("
				const inline = "strings.IndexByte(...)\n\tstrings/strings.go:1\n"
				const external = "strings.Contains(...)\n\tstrings/strings.go:2 +0x10\n"
				group := after(outer, inline+outer)
				if verified := frames(group); !slices.Equal(verified, got[1:]) {
					t.Errorf("external inline in product frame: %+v", verified)
				}
				if verified := frames(group[:bytes.Index(group, []byte(outer))]); verified != nil {
					t.Errorf("incomplete inline group: %+v", verified)
				}
				if verified := frames(after(outer, inline+external+outer)); !slices.Equal(verified, got) {
					t.Errorf("external inline in external frame: %+v", verified)
				}
				if verified := frames(after("crashPanic()", "crashPanic(...)")); !slices.Equal(verified, got) {
					t.Errorf("abbreviated physical arguments: %+v", verified)
				}
			}
			// Each mutation must leave a category-only event.
			for name, mutated := range map[string][]byte{
				"other version":              bytes.Replace(sample, []byte(h.Version), []byte("0.0.0"), 1),
				"other revision":             bytes.Replace(sample, []byte(h.Revision), []byte("ffffff0"), 1),
				"other executable":           bytes.Replace(sample, []byte(h.Executable), bytes.Repeat([]byte("0"), 64), 1),
				"truncated first frame":      sample[:body+5],
				"malformed line":             after(".go:", ".go:x"),
				"different file":             after("crash_test.go:", "canary.go:"),
				"receiver without arguments": after(tc.inner+"()", "(*Bar)"),
				"unknown function":           after(tc.inner+"(", "canary("),
				"malformed offset":           after(" +0x", " +0xg"),
			} {
				if got := frames(mutated); len(got) != 0 {
					t.Errorf("%s: frames %+v", name, got)
				}
			}
		})
	}
}

// A pinned worker can have the same worker inputs as a newer daemon but a
// different commit. The digest of the open image must still match.
func checkCompatibleWorkerCrash(t *testing.T, h CrashHeader, body string, want []CrashFrame) {
	t.Helper()
	h.Process, h.Revision = "worker", strings.Repeat("f", 40)
	open := func(context.Context, string) *os.File {
		f, err := os.Open(os.Args[0])
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	for _, digest := range []string{h.Executable, strings.Repeat("0", 64)} {
		worker := h
		worker.Executable = digest
		report := core.RelayCrashReport{Attempt: worker.Launch, Sample: string(sampleFor(t, worker, body))}
		event, _, ok := WorkerCrashEvent(t.Context(), report, Decision{Collect: true}, open)
		if !ok || event.Tags.Revision != worker.Revision {
			t.Fatal("lost worker crash or its revision")
		}
		stack := event.Exception.Values[0].Stacktrace
		if digest == h.Executable {
			if stack == nil || !slices.Equal(stack.Frames, want) {
				t.Errorf("compatible worker stack %+v, want %+v", stack, want)
			}
		} else if stack != nil {
			t.Errorf("mismatched worker stack %+v", stack)
		}
	}
}
