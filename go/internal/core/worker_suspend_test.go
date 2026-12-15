// Port of mj-core/src/worker_suspend.rs (Go-only test: the Rust module has no
// tests).

package core

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// The suspend request, receipt and progress files are read by Rust daemons and
// workers, so their bytes must be serde_json's: serde escapes only the quote,
// the backslash and control characters, where encoding/json also escapes <,
// >, &, U+2028 and U+2029.
func TestSuspendFilesWriteTextAsSerdeDoes(t *testing.T) {
	root := t.TempDir()
	checkout := "/workspace/a<b>&c\u2028d\u2029"
	failure := "stop <worker> & \u2028children\u2029"
	cases := []struct {
		name  string
		value any
		want  string
	}{
		{
			name: WorkerSuspendRequest,
			value: SuspendRequest{
				Operation:     "op<1>&",
				Worker:        WorkerIdentity{Pid: 42, Start: 7},
				Checkout:      checkout,
				ChildSessions: []string{"child&<>"},
			},
			want: `{"operation":"op<1>&","worker":{"pid":42,"start":7},"checkout":"` + checkout + `","child_sessions":["child&<>"]}`,
		},
		{
			name:  WorkerSuspendReceipt,
			value: SuspendReceipt{Operation: "op<1>&", Error: &failure},
			want:  `{"operation":"op<1>&","error":"` + failure + `"}`,
		},
		{
			name:  WorkerSuspendProgress,
			value: SuspendProgress{Operation: "op<1>&\u2028"},
			want:  "{\"operation\":\"op<1>&\u2028\",\"remaining_pids\":[]}",
		},
		{
			name:  WorkerSuspendAccepted,
			value: SuspendCapture{Operation: "op", Checkout: "repo"},
			want:  `{"operation":"op","checkout":"repo","child_sessions":[]}`,
		},
	}
	for _, c := range cases {
		path := filepath.Join(root, c.name)
		if err := WorkerSuspendWrite(root, c.name, c.value); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != c.want {
			t.Fatalf("%s written as\n%s\nserde writes\n%s", c.name, body, c.want)
		}
	}
	request, ok, err := WorkerSuspendRead[SuspendRequest](root, WorkerSuspendRequest)
	if err != nil || !ok {
		t.Fatalf("read request: %v %v", ok, err)
	}
	if !reflect.DeepEqual(request, cases[0].value) {
		t.Fatalf("reread %#v", request)
	}
}

func TestSuspendCaptureMustMatchAcceptedHolderPolicy(t *testing.T) {
	root := t.TempDir()
	strict := SuspendCapture{Operation: "op", Checkout: "repo"}
	shared := strict
	shared.SkipCheckoutHolders = true
	for _, wire := range []any{"op", strict, shared} {
		if err := WorkerSuspendWrite(root, WorkerSuspendAccepted, wire); err != nil {
			t.Fatal(err)
		}
		for _, capture := range []SuspendCapture{strict, shared} {
			_, err := ValidateCaptureAcceptance(root, &capture)
			expected, _ := wire.(SuspendCapture)
			if (err == nil) != (capture.SkipCheckoutHolders == expected.SkipCheckoutHolders) {
				t.Fatalf("accepted %+v, launch %+v: %v", wire, capture, err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(root, WorkerSuspendAccepted), []byte(`{"operation":"op","checkout":"repo","child_sessions":[],"skip_checkout_holders":null}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateCaptureAcceptance(root, &strict); err == nil {
		t.Fatal("null accepted as a strict scope")
	}
}
