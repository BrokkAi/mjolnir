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

// A path's identity on Windows includes its volume's GUID name, so a copy of
// a volume mounted beside it (same serial, same file IDs) is another volume.
// Any other form of final path has no volume name and so no identity.
func TestWindowsVolumeGUIDPrefixNamesOnlyAGUIDVolume(t *testing.T) {
	const guid = `\\?\Volume{0A1b2C3d-4e5F-6789-abcd-EF0123456789}\`
	const lower = `\\?\volume{0a1b2c3d-4e5f-6789-abcd-ef0123456789}\`
	for _, tc := range []struct {
		path, want string
		ok         bool
	}{
		{guid + `dir\sub`, lower, true},
		{guid, lower, true},
		{`\\?\volume{0a1b2c3d-4e5f-6789-abcd-ef0123456789}\x`, lower, true},
		{`\\?\Volume{11111111-2222-3333-4444-555555555555}\dir`, `\\?\volume{11111111-2222-3333-4444-555555555555}\`, true},
		{`\\?\Volume{0a1b2c3d-4e5f-6789-abcd-ef0123456789`, "", false},
		{`\\?\Volume{0a1b2c3d-4e5f-6789-abcd-ef0123456789}`, "", false},
		{`\\?\Volume{0a1b2c3d-4e5f-6789-abcd-ef012345678}\dir`, "", false},
		{`\\?\Volume{0a1b2c3d-4e5f-6789-abcd-ef01234567890}\dir`, "", false},
		{`\\?\Volume{0a1b2c3d_4e5f-6789-abcd-ef0123456789}\dir`, "", false},
		{`\\?\Volume{0a1b2c3d-4e5f-6789-abcd-ef012345678g}\dir`, "", false},
		{`\\?\UNC\server\share\dir`, "", false},
		{`\\?\C:\dir`, "", false},
		{`C:\dir`, "", false},
		{"", "", false},
	} {
		got, ok := windowsVolumeGUIDPrefix(tc.path)
		if got != tc.want || ok != tc.ok {
			t.Errorf("windowsVolumeGUIDPrefix(%q) = %q, %v; want %q, %v", tc.path, got, ok, tc.want, tc.ok)
		}
	}
}
