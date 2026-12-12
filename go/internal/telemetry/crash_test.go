package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCrashHelper(t *testing.T) {
	mode := os.Getenv("MJ_TEST_CRASH_MODE")
	if mode == "" {
		return
	}
	path := os.Getenv("MJ_TEST_CRASH_PATH")
	if err := OpenCrashFile(path, CrashHeader{Schema: 1, Process: "worker", Launch: "test-launch", Capture: "off"}, mode == "reexec-child"); err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "panic", "reexec-child":
		go func() { panic("test panic") }()
		select {}
	case "nil":
		var p *int
		*p = 1
	case "map":
		m := make(map[int]int)
		go func() {
			for {
				m[0] = 1
			}
		}()
		for {
			m[1] = 1
		}
	case "deadlock":
		select {}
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

func TestCrashFiles(t *testing.T) {
	cases := []struct{ mode, category string }{{"panic", "panic"}, {"nil", "runtime_error/nil_pointer"}, {"map", "fatal/no_heading"}, {"deadlock", "fatal/no_heading"}}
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
			if tc.mode == "map" {
				expected = expected || category == "fatal/concurrent_map_writes"
			}
			if tc.mode == "deadlock" {
				expected = expected || category == "fatal/deadlock"
			}
			if !hasCrash || !expected {
				t.Fatalf("category=%q hasCrash=%v output=%s crash=%s", category, hasCrash, output.String(), data)
			}
			if bytes.Count(data, []byte("mj-crash ")) != 1 {
				t.Fatal("expected exactly one header")
			}
			if tc.mode == "map" || tc.mode == "deadlock" {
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
		{"mj-crash {}\n", "unknown", false}, {"panic: test\n", "panic", true}, {"SIGABRT: abort\n", "signal/SIGABRT", true}, {"SIGSECRET: private\n", "signal/other", true}, {"panic: incomplete", "unknown", true}, {"mj-crash {}\n" + strings.Repeat(" ", 4096) + "panic: beyond sample\n", "unknown", false},
	} {
		got, has := CrashCategory([]byte(tc.sample))
		if got != tc.category || has != tc.hasCrash {
			t.Errorf("category=%q hasCrash=%v, want %q %v", got, has, tc.category, tc.hasCrash)
		}
	}
}
