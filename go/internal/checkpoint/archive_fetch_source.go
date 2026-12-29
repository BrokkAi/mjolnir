package checkpoint

import (
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SourceForStore is the source argument of a destination worker's
// `worker store-fetch`: storageNames for that destination. A POSIX worker
// takes a Windows source only on a drive or share, as it did before network
// paths, because it reads the first components as that volume.
func (p *FetchedPath) SourceForStore(destination core.SshHostOs) (string, error) {
	if p.SourceOS == core.SshHostOsWindows && destination != core.SshHostOsWindows &&
		!core.IsFilesystemPathForSSH(core.SshHostOsWindows, p.Path) {
		return "", fmt.Errorf("Windows fetch source is not a drive or network path: %s", p.Path)
	}
	return p.storageNames(destination), nil
}

// storageNames maps the fetched path into the names a destination of the given
// OS stores the copy under: the worker command's source, and the names Save and
// LocalPath give the copy on this machine. It is the only place that turns a
// source path into storage names. The original source stays in Path.
//
// A Windows source on a drive or share (core.WindowsDriveOrSharePath) maps to
// a POSIX destination with the drive (such as C:) or share (such as
// //server/share) as its first components. A Windows destination keeps a
// drive path as it is, because a Windows volume made its names. It puts a
// network path below the reserved name fetchNetworkName, because the
// destination drops the volume: this keeps the server and share, so two shares
// stay apart and a share root still has a name. A share's names need not be
// names a Windows volume can hold, so they get the names a POSIX source gets
// on a Windows destination: windowsStoreFetchComponent keeps a lowercase,
// conservatively Windows-safe name as it is and digests every other one,
// because a Windows volume treats / and \ alike, folds case, limits a name's
// length, and refuses or alters device and trailing-dot or space names. Any
// other Windows source, such as a volume GUID path the worker resolved, keeps
// its components as they are, split on the destination's separators. Every
// destination gets FetchComponent's names, because its command line must be
// text, and stores the copy under them as they are.
func (p *FetchedPath) storageNames(destination core.SshHostOs) string {
	source := p.Path
	switch {
	case p.SourceOS == core.SshHostOsWindows:
		ordinary, onDriveOrShare := core.WindowsDriveOrSharePath(source)
		switch {
		case !onDriveOrShare && destination == core.SshHostOsWindows:
			return FetchComponents(source, `/\`)
		case !onDriveOrShare:
			return FetchComponents(source, "/")
		case destination != core.SshHostOsWindows:
			return FetchComponents(strings.ReplaceAll(ordinary, `\`, "/"), "/")
		}
		if share, network := strings.CutPrefix(ordinary, `\\`); network {
			return fetchNetworkName + `\` + mapComponents(share, `\`, windowsStoreFetchComponent)
		}
		return FetchComponents(source, `/\`)
	case destination == core.SshHostOsWindows:
		return mapComponents(source, "/", windowsStoreFetchComponent)
	default:
		return FetchComponents(source, "/")
	}
}

// fetchNetworkName is the first name of a fetched network path on a Windows
// destination. It has FetchDigestPrefix, which FetchComponent never leaves on a
// name of the source, and is not a digest, so no drive path's names can spell
// it. It is never passed through FetchComponent, which is not idempotent.
const fetchNetworkName = FetchDigestPrefix + "unc"

// windowsStoreFetchComponent keeps a component only when it is conservatively
// safe on Windows and already lowercase; otherwise it replaces it with a
// reserved prefix and the SHA-256 digest of the exact component. A structural
// empty, . or .. component stays: a resolved path has none, and localFetchPath
// drops them.
func windowsStoreFetchComponent(name string) string {
	if name == "" || name == "." || name == ".." || windowsStoreFetchComponentSafe(name) {
		return name
	}
	return FetchComponentDigest(name)
}

// windowsStoreFetchComponentSafe allows only lowercase ASCII letters, digits,
// `.`, `_`, `-` and inner spaces, in at most 251 bytes so that `.zip` still
// fits, and no device name. Every other name is digested, so no Windows naming
// rule beyond these needs a case here.
func windowsStoreFetchComponentSafe(name string) bool {
	if name == "" || len(name) > 251 || FetchComponent(name) != name {
		return false
	}
	if name[0] == ' ' || name[len(name)-1] == ' ' || name[len(name)-1] == '.' {
		return false
	}
	for index := 0; index < len(name); index++ {
		character := name[index]
		switch {
		case 'a' <= character && character <= 'z',
			'0' <= character && character <= '9',
			character == '.', character == '_', character == '-', character == ' ':
		default:
			return false
		}
	}
	stem := name
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.TrimRight(stem, " ")
	switch stem {
	case "con", "prn", "aux", "nul":
		return false
	}
	return len(stem) != 4 || !(strings.HasPrefix(stem, "com") || strings.HasPrefix(stem, "lpt")) ||
		stem[3] < '0' || stem[3] > '9'
}
