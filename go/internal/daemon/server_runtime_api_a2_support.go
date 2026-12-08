// Helpers for the second half of mj-daemon/src/server_runtime/api.rs.
//
// The Rust file spells these inline: `json!` objects, `Path::components`
// kinds, `entry["key"] = value`. They sit here so the ported functions in
// server_runtime_api.go read as the Rust does.

package daemon

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// jsonObjectSet is `entry[key] = value` on a `serde_json::Value` that holds an
// object: an existing member keeps its place, a new one is appended
// (serde_json is built with `preserve_order` here). Rust panics when the value
// is not an object, as `IndexMut` does.
func jsonObjectSet(entry any, key string, value any) {
	object, ok := entry.(*jsonvalue.Object)
	if !ok {
		panic(fmt.Sprintf("cannot access key %q in a JSON value that is not an object: %T", key, entry))
	}
	object.Set(key, value)
}

// pathComponentIsRoot is whether a component `core.PathComponents` returned is
// Rust's `RootDir` or, on Windows, `Prefix`.
func pathComponentIsRoot(component string) bool {
	if component == "/" {
		return true
	}
	if runtime.GOOS == "windows" {
		return component == `\` || filepath.VolumeName(component) != ""
	}
	return false
}

// pathComponentIsNormal is whether a component `core.PathComponents` returned
// is Rust's `Normal`: not a root, prefix, `.` or `..`.
func pathComponentIsNormal(component string) bool {
	return component != "." && component != ".." && !pathComponentIsRoot(component)
}

// pathHasRoot is `Path::has_root`.
func pathHasRoot(path string) bool {
	return slices.ContainsFunc(core.PathComponents(path), func(component string) bool {
		return component == "/" || (runtime.GOOS == "windows" && component == `\`)
	})
}

// alternateInner is `.map_err(|error| format!("{error:#}"))` on a backend's
// inner result: the value, or the whole error chain as the inner failure.
func alternateInner[T any](value T, err error) server.InnerResult[T, string] {
	if err != nil {
		return server.InnerErr[T, string](alternateText(err))
	}
	return server.InnerOk[T, string](value)
}
