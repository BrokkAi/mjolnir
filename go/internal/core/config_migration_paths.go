// Port of mj-core/src/config/migration_paths.rs.
//
// Component-aware relocation of connection files during host migration.

package core

import "strings"

// StripNormalPrefix is path relative to root when it is lexically inside
// it. A path such as `<root>/../shared` has root as a textual prefix but
// names a place outside it, so any relative part other than plain names is
// refused.
func StripNormalPrefix(path, root string) (string, bool) {
	relative, ok := pathStripPrefix(path, root)
	if !ok {
		return "", false
	}
	for _, component := range pathComponents(relative) {
		if component.kind != pathComponentNormal {
			return "", false
		}
	}
	return relative, true
}

// MigrationPaths describes credential locations on the source and destination.
type MigrationPaths struct {
	OldConfig, ConfigAlias, NewConfig string
	OldHome, NewHome                  string
}

// ConfigRelativeCredential accepts either spelling of a shared source root,
// excluding credentials belonging to nested instances.
func ConfigRelativeCredential(path, oldConfig, alias string) (string, bool) {
	for _, root := range []string{oldConfig, alias} {
		if root == "" {
			continue
		}
		if relative, ok := StripNormalPrefix(path, root); ok {
			if PathStartsWith(relative, "instances") {
				return "", false
			}
			return relative, true
		}
	}
	return "", false
}

func (m MigrationPaths) configRelative(path string) (source, relative string, ok bool) {
	// Expand only for matching. Leave other SSH paths (including ~user)
	// in their original spelling for SSH on the destination.
	expanded, err := ExpandHome(path, &m.OldHome)
	if err != nil {
		return "", "", false
	}
	relative, ok = ConfigRelativeCredential(expanded, m.OldConfig, m.ConfigAlias)
	return expanded, relative, ok
}

// ManagedEC2Path returns the expanded source path and config-relative name
// of an SSH file managed under ec2.
func (m MigrationPaths) ManagedEC2Path(path string) (source, relative string, ok bool) {
	source, relative, ok = m.configRelative(path)
	return source, relative, ok && PathStartsWith(relative, "ec2")
}

// RelocateEc2Path moves only managed EC2 files.
func (m MigrationPaths) RelocateEc2Path(path *string) {
	if _, relative, ok := m.ManagedEC2Path(*path); ok {
		*path = Join(m.NewConfig, relative)
	}
}

// RelocateSSHIdentityPath prefers copied configuration files over home files.
func (m MigrationPaths) RelocateSSHIdentityPath(path *string) {
	if _, relative, ok := m.configRelative(*path); ok {
		*path = Join(m.NewConfig, relative)
	} else if relative, ok := StripNormalPrefix(*path, m.OldHome); ok {
		*path = Join(m.NewHome, relative)
	}
}

// forEachSSHPath visits each path ssh arguments name, saying whether it is
// an identity file, and writes back a path the visit changed.
func forEachSSHPath(args []string, visit func(path *string, identity bool)) {
	identityNext := false
	for index, arg := range args {
		var prefix string
		var identity bool
		switch {
		case identityNext:
			prefix, identity = "", true
		case arg == "-i":
			identityNext = true
			continue
		case strings.HasPrefix(arg, "-i"):
			prefix, identity = "-i", true
		case strings.HasPrefix(arg, "IdentityFile="):
			prefix, identity = "IdentityFile=", true
		case strings.HasPrefix(arg, "-oIdentityFile="):
			prefix, identity = "-oIdentityFile=", true
		case strings.HasPrefix(arg, "UserKnownHostsFile="):
			prefix = "UserKnownHostsFile="
		case strings.HasPrefix(arg, "-oUserKnownHostsFile="):
			prefix = "-oUserKnownHostsFile="
		default:
			continue
		}
		identityNext = false
		path := arg[len(prefix):]
		previous := path
		visit(&path, identity)
		if !statePathEqual(path, previous) {
			args[index] = prefix + path
		}
	}
}

// ExtractSSHIdentityArgPaths is the identity files ssh arguments name.
func ExtractSSHIdentityArgPaths(args []string) []string {
	var paths []string
	forEachSSHPath(append([]string{}, args...), func(path *string, identity bool) {
		if identity {
			paths = append(paths, *path)
		}
	})
	return paths
}

// ExtractSSHKnownHostsArgPaths extracts known-hosts paths from the SSH
// argument forms this module relocates.
func ExtractSSHKnownHostsArgPaths(args []string) []string {
	var paths []string
	forEachSSHPath(append([]string{}, args...), func(path *string, identity bool) {
		if !identity {
			paths = append(paths, *path)
		}
	})
	return paths
}

// RelocateEc2SSHArgs relocates the files ssh arguments name under the old
// configuration's `ec2` directory.
func (m MigrationPaths) RelocateEc2SSHArgs(args []string) {
	forEachSSHPath(args, func(path *string, _ bool) {
		m.RelocateEc2Path(path)
	})
}

// RelocateSSHArgs relocates the identity files ssh arguments name as
// RelocateSSHIdentityPath does, and their known-hosts files under the old
// configuration's `ec2` directory.
func (m MigrationPaths) RelocateSSHArgs(args []string) {
	forEachSSHPath(args, func(path *string, identity bool) {
		if identity {
			m.RelocateSSHIdentityPath(path)
		} else {
			m.RelocateEc2Path(path)
		}
	})
}

// PathPush is Rust's PathBuf::push (and Path::join) on this machine.
func PathPush(base, part string) string { return rustPathPush(base, part) }

// PathPushForSSH is PathPush by the rules of the given operating system.
func PathPushForSSH(os SshHostOs, base, part string) string {
	return rustPathPushForOS(base, part, os.IsWindows())
}

// PathStartsWith is Rust's Path::starts_with: whether base is a component
// prefix of path.
func PathStartsWith(path, base string) bool { return pathStartsWith(path, base) }

// PathStripPrefix is Rust's Path::strip_prefix: the rest of path, as it is
// spelled there, after the components of base; false when base is not a
// component prefix of path.
func PathStripPrefix(path, base string) (string, bool) { return pathStripPrefix(path, base) }

// PathComponentText is one component of a path as Rust's Path::components
// yields it: its text, and whether it is a Normal component (not a prefix,
// root, `.` or `..`).
type PathComponentText struct {
	Text   string
	Normal bool
}

// PathComponentTexts is Rust's Path::components of path.
func PathComponentTexts(path string) []PathComponentText {
	components := pathComponents(path)
	texts := make([]PathComponentText, len(components))
	for i, component := range components {
		texts[i] = PathComponentText{Text: component.text, Normal: component.kind == pathComponentNormal}
	}
	return texts
}
