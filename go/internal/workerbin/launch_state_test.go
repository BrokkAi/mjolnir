package workerbin

import "testing"

func TestLaunchStateCommandsParse(t *testing.T) {
	for _, args := range [][]string{
		{"hel", "worker", "publish-launch", "--root", "root", "--operation-id", "id", "--expected-revision", "0", "--expected-state", "", "--build-digest", "digest", "--boot-inputs", "boot"},
		{"hel", "worker", "revoke-launch", "--root", "root", "--operation-id", "id", "--expected-revision", "1"},
	} {
		parsed, err := parseCli(args)
		if err != nil {
			t.Fatal(err)
		}
		if parsed == nil {
			t.Fatal("missing command")
		}
	}
}
