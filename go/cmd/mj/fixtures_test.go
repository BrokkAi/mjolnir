// File helpers of the ported integration tests: Rust unwraps these calls, so
// a failure is a test failure.

package main

import (
	"os"
	"testing"
)

func mustWrite(t testing.TB, path string, contents []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, contents, mode); err != nil {
		t.Fatal(err)
	}
}

func mustMkdirAll(t testing.TB, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
	}
}
