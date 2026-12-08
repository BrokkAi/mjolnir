//! Paths on the machine a session runs on.
//!
//! Every session target is a POSIX machine: a Linux container, an SSH or EC2
//! host, or this machine when it is Unix (a Windows controller runs no local
//! sessions). The controller keeps those paths as `Path`/`PathBuf` like its
//! own, but they mean POSIX paths on every controller. On Windows,
//! `Path::is_absolute` requires a drive or UNC prefix and `Path::join` inserts
//! `\`, so neither may decide or render a target path; these functions do.

use std::path::{Component, Path, PathBuf};

use crate::config::SshHostOs;

/// Whether `path` starts at the POSIX root of its target. On Unix this is
/// `Path::is_absolute`.
pub fn is_absolute(path: &Path) -> bool {
    matches!(path.components().next(), Some(Component::RootDir))
}

/// Validate the recorded root of an SSH host's data layout and a session id.
pub fn validate_host_bare(data_root: &Path, session_id: &str) -> anyhow::Result<()> {
    use anyhow::ensure;
    ensure!(
        is_absolute(data_root)
            && !data_root
                .components()
                .any(|part| part == Component::ParentDir)
            && data_root
                .components()
                .any(|part| matches!(part, Component::Normal(_))),
        "invalid host-bare data root"
    );
    let mut parts = Path::new(session_id).components();
    ensure!(
        matches!(parts.next(), Some(Component::Normal(_))) && parts.next().is_none(),
        "invalid host-bare session id"
    );
    Ok(())
}

/// Whether `path` is absolute on this controller or on a session target. For
/// records and drafts that may name either side, such as a mount source on a
/// local or an SSH container host; the side that uses the path checks it again.
/// A drive path is not one: a POSIX container mount source or cache directory
/// must stay a POSIX path on every controller (see [`is_project_absolute`]).
pub fn is_absolute_on_host_or_target(path: &Path) -> bool {
    path.is_absolute() || is_absolute(path)
}

/// The final name of a project path. A drive path splits on both `/` and `\`
/// on every controller, where `Path::file_name` would not on a POSIX one;
/// a drive root has none.
pub fn project_file_name(path: &Path) -> Option<String> {
    if !is_windows_absolute(path) {
        return path
            .file_name()
            .map(|name| name.to_string_lossy().into_owned());
    }
    let text = path.to_string_lossy();
    let trimmed = text.trim_end_matches(['/', '\\']);
    let name = &trimmed[trimmed.rfind(['/', '\\'])? + 1..];
    (trimmed.len() > 2).then(|| name.to_owned())
}

/// The parent of a project path. A drive path is cut at its last `/` or `\`
/// on every controller and keeps its root: the parent of `D:/.git` is `D:/`,
/// and a drive root has no parent.
pub fn project_parent(path: &Path) -> Option<PathBuf> {
    if !is_windows_absolute(path) {
        return path.parent().map(Path::to_path_buf);
    }
    let text = path.to_string_lossy();
    let trimmed = text.trim_end_matches(['/', '\\']);
    if trimmed.len() <= 2 {
        return None;
    }
    let cut = trimmed.rfind(['/', '\\'])?;
    let prefix = &trimmed[..cut];
    Some(PathBuf::from(if prefix.len() == 2 {
        // `D:` alone is not a root: keep the separator.
        &trimmed[..=cut]
    } else {
        prefix
    }))
}

/// [`is_absolute_on_host_or_target`], or a Windows drive path: for the paths of
/// a project, which may live on a Windows SSH target whatever this controller is.
pub fn is_project_absolute(path: &Path) -> bool {
    is_absolute_on_host_or_target(path) || is_windows_absolute(path)
}

/// `path` with `.` removed and `..` resolved lexically, without touching the
/// filesystem. A `..` at the root is dropped, as the OS does; a leading `..` of
/// a relative path is kept. Use it before comparing target paths, so that
/// `/cache/../outside` is not taken for a path under `/cache`.
pub fn normalize(path: &Path) -> PathBuf {
    let mut normalized = PathBuf::new();
    for component in path.components() {
        match component {
            Component::CurDir => {}
            Component::ParentDir => match normalized.components().next_back() {
                Some(Component::Normal(_)) => {
                    normalized.pop();
                }
                Some(Component::RootDir | Component::Prefix(_)) => {}
                _ => normalized.push(".."),
            },
            other => normalized.push(other.as_os_str()),
        }
    }
    normalized
}

/// Whether `path` lies at or below `base`, compared lexically after
/// [`normalize`].
pub fn is_within(path: &Path, base: &Path) -> bool {
    normalize(path).starts_with(normalize(base))
}

/// Join `relative` onto `base`. When `base` is a target path, absolute or
/// relative to the target user's home (as SSH and EC2 worker roots are), the
/// result keeps POSIX separators on a Windows controller too, so it reads the
/// same wherever it is shown or sent. Only a base this controller would call
/// absolute, with a Windows drive or UNC prefix, is joined as a host path.
pub fn join(base: &Path, relative: &Path) -> PathBuf {
    if !cfg!(windows) {
        return base.join(relative);
    }
    if base.is_absolute() {
        // Pushed part by part: `relative` is often Git's `/`-separated text,
        // and a verbatim `\\?\` base would keep a `/` as a file name character.
        let mut joined = base.to_path_buf();
        for component in relative.components() {
            joined.push(component);
        }
        return joined;
    }
    // As with `Path::join`, an absolute `relative` replaces the base.
    if is_absolute(relative) {
        return PathBuf::from(text(relative));
    }
    let mut joined = text(base);
    for component in relative.components() {
        if !joined.is_empty() && !joined.ends_with('/') {
            joined.push('/');
        }
        joined.push_str(&component.as_os_str().to_string_lossy());
    }
    PathBuf::from(joined)
}

/// The POSIX text of a target path, for an argv element or a remote command.
/// A path with a Windows drive or UNC prefix is this controller's own, as in
/// [`join`], and keeps its spelling.
pub fn text(path: &Path) -> String {
    let text = path.to_string_lossy();
    // Only Windows joins components with `\`; on POSIX a backslash is an
    // ordinary file name character and must survive.
    if cfg!(windows) && !path.is_absolute() {
        text.replace('\\', "/")
    } else {
        text.into_owned()
    }
}

/// Whether `path` starts at a drive root of a Windows target (`C:\` or `C:/`),
/// whatever this controller's operating system is.
pub fn is_windows_absolute(path: &Path) -> bool {
    let text = path.to_string_lossy();
    let bytes = text.as_bytes();
    bytes.len() >= 3
        && bytes[0].is_ascii_alphabetic()
        && bytes[1] == b':'
        && matches!(bytes[2], b'\\' | b'/')
}

/// Whether `path` has a `..` component when read as target text. A Windows
/// target takes both `/` and `\` as separators, so both split here on every
/// controller; a POSIX path keeps `\` as an ordinary file name character.
pub fn has_parent_dir_for_ssh(os: SshHostOs, path: &Path) -> bool {
    let text = path.to_string_lossy();
    // Split the text rather than call `Path::components`, which would also
    // split on `\` when this controller is Windows.
    match os {
        SshHostOs::Posix => text.split('/').any(|part| part == ".."),
        SshHostOs::Windows => text.split(['/', '\\']).any(|part| part == ".."),
    }
}

/// [`is_absolute`] for a target of the given operating system.
pub fn is_absolute_for_ssh(os: SshHostOs, path: &Path) -> bool {
    match os {
        SshHostOs::Posix => is_absolute(path),
        SshHostOs::Windows => is_windows_absolute(path),
    }
}

/// [`text`] for a target of the given operating system: a Windows target
/// spells every path with `\`.
pub fn text_for_ssh(os: SshHostOs, path: &Path) -> String {
    match os {
        SshHostOs::Posix => text(path),
        SshHostOs::Windows => path.to_string_lossy().replace('/', "\\"),
    }
}

/// [`join`] for a target of the given operating system. A Windows target
/// joins with `\`, and an absolute `relative` replaces the base.
pub fn join_for_ssh(os: SshHostOs, base: &Path, relative: &Path) -> PathBuf {
    match os {
        SshHostOs::Posix => join(base, relative),
        SshHostOs::Windows => {
            let relative = text_for_ssh(os, relative);
            if is_windows_absolute(Path::new(&relative)) {
                return PathBuf::from(relative);
            }
            let mut joined = text_for_ssh(os, base);
            for part in relative
                .split('\\')
                .filter(|part| !part.is_empty() && *part != ".")
            {
                if !joined.is_empty() && !joined.ends_with('\\') {
                    joined.push('\\');
                }
                joined.push_str(part);
            }
            PathBuf::from(joined)
        }
    }
}

#[cfg(test)]
mod ssh_os_tests {
    use super::*;

    #[test]
    fn windows_target_paths_are_read_the_same_on_every_controller() {
        assert!(is_windows_absolute(Path::new(r"C:\Users\dev")));
        assert!(is_windows_absolute(Path::new("d:/work")));
        assert!(!is_windows_absolute(Path::new("/work")));
        assert!(!is_windows_absolute(Path::new(r"C:work")));
        assert!(!is_windows_absolute(Path::new(r"\\server\share")));
        for escaping in [r"C:\a\..\b", "C:/a/../b", r"C:\a/..\b", r"..\x"] {
            assert!(
                has_parent_dir_for_ssh(SshHostOs::Windows, Path::new(escaping)),
                "{escaping}"
            );
        }
        assert!(!has_parent_dir_for_ssh(
            SshHostOs::Windows,
            Path::new(r"C:\a\..b\c")
        ));
        // A backslash is an ordinary name character on a POSIX target.
        assert!(!has_parent_dir_for_ssh(
            SshHostOs::Posix,
            Path::new(r"/a\..\b")
        ));
        assert!(has_parent_dir_for_ssh(
            SshHostOs::Posix,
            Path::new("/a/../b")
        ));
        assert_eq!(
            join_for_ssh(
                SshHostOs::Windows,
                Path::new(".local/share/hel"),
                Path::new("workers/s1")
            ),
            Path::new(r".local\share\hel\workers\s1")
        );
        assert_eq!(
            join_for_ssh(
                SshHostOs::Windows,
                Path::new(r"C:\repo"),
                Path::new(r"D:\other")
            ),
            Path::new(r"D:\other")
        );
        assert_eq!(text_for_ssh(SshHostOs::Windows, Path::new("a/b")), r"a\b");
        assert_eq!(text_for_ssh(SshHostOs::Posix, Path::new("a/b")), "a/b");
    }
}

// The POSIX behavior only differs from the standard library on Windows.
#[cfg(all(test, windows))]
mod tests {
    use super::*;

    // Hard-won: #1238: home-relative SSH worker roots and remote clones were joined with `\` on Windows.
    #[test]
    fn target_paths_keep_posix_separators_on_a_windows_controller() {
        // The raw spelling, not `text`, which would hide a `\`.
        let join = |base: &str, relative: &str| {
            super::join(Path::new(base), Path::new(relative))
                .to_string_lossy()
                .into_owned()
        };
        assert_eq!(
            join(".local/share/hel/workers/s", "control.sock"),
            ".local/share/hel/workers/s/control.sock"
        );
        assert_eq!(
            join("/home/dev/project", r".mj\clones\s"),
            "/home/dev/project/.mj/clones/s"
        );
        assert_eq!(join("/home/dev/project", ""), "/home/dev/project");
        assert_eq!(join("", "memory"), "memory");
        assert_eq!(join("/workspace", "/home/dev"), "/home/dev");
        assert_eq!(join(r"C:\Users\dev", ".codex"), r"C:\Users\dev\.codex");
        assert_eq!(
            crate::local_git::resolve_git_path(Path::new("/home/dev/project"), ".git/info/exclude")
                .unwrap()
                .to_string_lossy(),
            "/home/dev/project/.git/info/exclude"
        );
    }
}

#[cfg(all(test, unix))]
mod normalize_tests {
    use super::*;

    #[test]
    fn dot_dot_cannot_make_an_outside_path_look_inside() {
        assert_eq!(
            normalize(Path::new("/cache/./a/../targets")),
            Path::new("/cache/targets")
        );
        assert_eq!(normalize(Path::new("/cache/../../x")), Path::new("/x"));
        assert_eq!(normalize(Path::new("../a/../../b")), Path::new("../../b"));
        assert!(is_within(
            Path::new("/cache/views/../targets"),
            Path::new("/cache")
        ));
        assert!(!is_within(
            Path::new("/cache/../outside"),
            Path::new("/cache")
        ));
        assert!(!is_within(
            Path::new("/cache2/targets"),
            Path::new("/cache")
        ));
    }
}

// A POSIX container mount source or cache directory stays a POSIX path on a
// Linux controller; only a project path may be a Windows drive path.
#[cfg(all(test, unix))]
mod posix_controller_tests {
    use super::*;

    #[test]
    fn a_drive_path_is_absolute_only_for_a_project() {
        for path in ["C:/work", r"C:\work", r"C:\"] {
            let path = Path::new(path);
            assert!(!is_absolute_on_host_or_target(path), "{path:?}");
            assert!(is_project_absolute(path), "{path:?}");
        }
        assert!(is_absolute_on_host_or_target(Path::new("/work")));
        assert!(!is_project_absolute(Path::new("work")));
        let mount = |source: &str| crate::targets::AdditionalMount {
            source: source.into(),
            destination: "/mnt/data".into(),
            access: crate::targets::MountAccess::Ro,
        };
        assert!(crate::targets::validate_additional_mounts(&[mount("/work")]).is_ok());
        for source in ["C:/work", r"C:\work"] {
            assert!(
                crate::targets::validate_additional_mounts(&[mount(source)]).is_err(),
                "{source}"
            );
        }
    }
}

// A Windows host's Git prints drive paths with `/`, and a repository can sit at a
// drive root; the helpers read them the same on every controller.
#[cfg(test)]
mod project_path_tests {
    use super::*;

    #[test]
    fn a_drive_path_keeps_its_root_and_reads_both_separators() {
        for (path, parent, name) in [
            ("D:/repo/.git", Some("D:/repo"), Some(".git")),
            (r"D:\repo\.git", Some(r"D:\repo"), Some(".git")),
            ("D:/.git", Some("D:/"), Some(".git")),
            (r"D:\.git", Some(r"D:\"), Some(".git")),
            ("D:/repo/sub/", Some("D:/repo"), Some("sub")),
            ("D:/repo", Some("D:/"), Some("repo")),
            ("D:/", None, None),
            (r"D:\", None, None),
            ("D://", None, None),
            ("/srv/repo/.git", Some("/srv/repo"), Some(".git")),
        ] {
            let path = Path::new(path);
            assert_eq!(
                project_parent(path).as_deref(),
                parent.map(Path::new),
                "{path:?}"
            );
            assert_eq!(project_file_name(path).as_deref(), name, "{path:?}");
        }
        // A parent that is a drive root is still a project path.
        assert!(is_project_absolute(
            &project_parent(Path::new("D:/.git")).unwrap()
        ));
    }
}
