package checkpoint

import (
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SourceForStore maps the fetched path into the source argument a destination
// of the given OS stores the copy under: the daemon's `worker store-fetch`
// argument, and the names FetchedPath.Save and LocalPath give the copy on this
// machine. It is the only place that turns a source path into storage names.
//
// A Windows source must be a drive or network path, whatever the destination.
// Windows-to-POSIX maps the Windows drive (such as C:) or network share (such
// as //server/share) to the first POSIX components. Windows-to-Windows keeps a
// drive path as it is, and puts a network path below the reserved name
// fetchNetworkName, because the destination drops the volume: this keeps the
// server and share, so two shares stay apart and a share root still has a
// name. POSIX-to-Windows passes through only conservatively Windows-safe
// lowercase components and digests every other component, because a Windows
// volume treats / and \ alike, folds case, and alters reserved or
// trailing-dot/space names. Every destination gets FetchComponent's names,
// because its command line must be text, and stores the copy under them as
// they are. The original source stays in Path.
func (p *FetchedPath) SourceForStore(destination core.SshHostOs) (string, error) {
	source := p.Path
	switch {
	case p.SourceOS == core.SshHostOsWindows:
		if !core.IsAbsoluteForSSH(core.SshHostOsWindows, source) {
			return "", fmt.Errorf("Windows fetch source is not a drive or network path: %s", source)
		}
		// A verbatim drive or UNC path names the same volume as its ordinary
		// spelling.
		windowsPath := core.WindowsPathWithoutVerbatimPrefix(core.TextForSSH(core.SshHostOsWindows, source))
		if destination != core.SshHostOsWindows {
			return FetchComponents(strings.ReplaceAll(windowsPath, `\`, "/"), "/"), nil
		}
		if share, network := strings.CutPrefix(windowsPath, `\\`); network {
			// A share's server and names need not be valid names on a
			// Windows volume (a Samba share may hold `con` or `a:b`).
			return fetchNetworkName + `\` + mapComponents(share, `\`, func(name string) string {
				if name != "." && name != ".." && windowsReservedOrInvalidName(name) {
					return FetchComponentDigest(name)
				}
				return FetchComponent(name)
			}), nil
		}
		return FetchComponents(source, `/\`), nil
	case destination == core.SshHostOsWindows:
		return mapComponents(source, "/", func(name string) string {
			// A resolved path has no . or .., and localFetchPath drops them.
			if name == "" || name == "." || name == ".." {
				return name
			}
			return windowsStoreFetchComponent(name)
		}), nil
	default:
		return FetchComponents(source, "/"), nil
	}
}

// fetchNetworkName is the first name of a fetched network path on a Windows
// destination. It has FetchDigestPrefix, which FetchComponent never leaves on a
// name of the source, and is not a digest, so no drive path's names can spell
// it. It is never passed through FetchComponent, which is not idempotent.
const fetchNetworkName = FetchDigestPrefix + "unc"

// windowsStoreFetchComponent keeps a component only when it is conservatively
// safe on Windows and already lowercase; otherwise it replaces it with a
// reserved prefix and the SHA-256 digest of the exact component.
func windowsStoreFetchComponent(name string) string {
	if windowsStoreFetchComponentSafe(name) {
		return name
	}
	return FetchComponentDigest(name)
}

func windowsStoreFetchComponentSafe(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 251 || FetchComponent(name) != name {
		return false
	}
	if name[0] == ' ' || windowsReservedOrInvalidName(name) {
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
	return true
}

// windowsReservedOrInvalidName is whether a Windows volume refuses name or
// reads it as another: it ends in a space or a dot, holds a character no
// Windows file name may hold, or is a device name such as `CON` or `nul.txt`
// in any letter case.
func windowsReservedOrInvalidName(name string) bool {
	if name == "" {
		return false
	}
	if last := name[len(name)-1]; last == ' ' || last == '.' {
		return true
	}
	for index := 0; index < len(name); index++ {
		if character := name[index]; character < 0x20 || strings.IndexByte(`<>:"|?*`, character) >= 0 {
			return true
		}
	}
	stem := name
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.ToLower(strings.TrimRight(stem, " "))
	switch stem {
	case "con", "prn", "aux", "nul", "clock$":
		return true
	}
	// Windows also reads the superscript digits ¹, ² and ³ as digits here.
	if len(stem) >= 4 && (strings.HasPrefix(stem, "com") || strings.HasPrefix(stem, "lpt")) {
		switch stem[3:] {
		case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
			return true
		}
	}
	return false
}
