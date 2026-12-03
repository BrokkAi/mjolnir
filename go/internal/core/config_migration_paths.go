// Port of mj-core/src/config/migration_paths.rs.
//
// Component-aware relocation of EC2 connection files during host migration.

package core

import "strings"

// RelocateEc2Path moves a path under the old configuration's `ec2`
// directory to the same place under the new one.
func RelocateEc2Path(path *string, oldConfig, newConfig string) {
	if relative, ok := pathStripPrefix(*path, rustPathPush(oldConfig, "ec2")); ok {
		*path = rustPathPush(rustPathPush(newConfig, "ec2"), relative)
	}
}

// RelocateEc2SSHArgs relocates the identity and known-hosts files that ssh
// arguments name under the old configuration's `ec2` directory.
func RelocateEc2SSHArgs(args []string, oldConfig, newConfig string) {
	identityNext := false
	for index, arg := range args {
		var prefix string
		switch {
		case identityNext:
			prefix = ""
		case arg == "-i":
			identityNext = true
			continue
		case strings.HasPrefix(arg, "-i"):
			prefix = "-i"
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
		RelocateEc2Path(&path, oldConfig, newConfig)
		if !statePathEqual(path, previous) {
			args[index] = prefix + path
		}
	}
}

// PathParent is Rust's Path::parent; false for a path that ends in its root
// or prefix, or is empty.
func PathParent(path string) (string, bool) { return pathParent(path) }

// PathFileName is Rust's Path::file_name; false when the last component is
// not a normal name.
func PathFileName(path string) (string, bool) { return pathFileName(path) }

// PathPush is Rust's PathBuf::push (and Path::join) on this machine.
func PathPush(base, part string) string { return rustPathPush(base, part) }

// PathStartsWith is Rust's Path::starts_with: whether base is a component
// prefix of path.
func PathStartsWith(path, base string) bool { return pathStartsWith(path, base) }
