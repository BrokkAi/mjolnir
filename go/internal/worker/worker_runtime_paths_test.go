package worker

import (
	"os"
	"reflect"
	"testing"
)

func TestWorkerRuntimePathComponents(t *testing.T) {
	sep := string(os.PathSeparator)
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"." + sep + "bridge", []string{".", "bridge"}},
		{"bin" + sep + ".." + sep + "bridge", []string{"bin", "..", "bridge"}},
		{"a" + sep + "." + sep + "b", []string{"a", "b"}},
		{"a" + sep + sep + "b", []string{"a", "b"}},
		{sep, []string{sep}},
	} {
		if got := workerRuntimePathComponents(tc.path); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: %q, want %q", tc.path, got, tc.want)
		}
	}
}
