//! Interpretation of explicitly entered paths, without shell evaluation or I/O.
use anyhow::{Context, Result, bail, ensure};
use std::path::{Component, Path, PathBuf};

/// This user's home directory: the one owner of that answer in mj.
///
/// On Windows, `dirs` asks the shell's known-folder API, which ignores
/// `USERPROFILE`. Node's `os.homedir()`, and so Claude Code, reads
/// `USERPROFILE` first. Honouring it keeps mj on the same home as the agents
/// it starts, and lets an isolated test instance relocate the home as `HOME`
/// does on Unix, where `dirs` already honours it.
#[allow(clippy::disallowed_methods)] // The one sanctioned home lookup.
pub fn user_home() -> Option<PathBuf> {
    #[cfg(windows)]
    if let Some(profile) = std::env::var_os("USERPROFILE")
        .map(PathBuf::from)
        .filter(|profile| profile.is_absolute())
    {
        return Some(profile);
    }
    dirs::home_dir()
}

/// Whether an input requests home expansion. Named users are not supported.
pub fn needs_home(path: &Path) -> Result<bool> {
    let first = path.components().next();
    if first.is_some_and(|part| part.as_os_str() == "~") {
        return Ok(true);
    }
    if let Some(Component::Normal(first)) = first
        && first.to_string_lossy().starts_with('~')
    {
        bail!("Named-user paths are unsupported; use ~/ or an explicit path.");
    }
    Ok(false)
}

/// Expand only a leading home component; leave all other components intact.
pub fn expand_home(path: &Path, home: Option<&Path>) -> Result<PathBuf> {
    if !needs_home(path)? {
        return Ok(path.to_path_buf());
    }
    let home = home.context("Cannot expand ~: the home directory is unavailable.")?;
    ensure!(
        crate::target_path::is_absolute_on_host_or_target(home),
        "Cannot expand ~: the home directory must be absolute."
    );
    let rest = path.components().skip(1).collect::<PathBuf>();
    // A Windows target's home joins with `\`, whatever this controller is.
    if crate::target_path::is_windows_absolute(home) {
        return Ok(crate::target_path::join_for_ssh(
            crate::targets::SshHostOs::Windows,
            home,
            &rest,
        ));
    }
    Ok(crate::target_path::join(home, &rest))
}

pub fn expand_local(path: &Path) -> Result<PathBuf> {
    expand_home(path, user_home().as_deref())
}

/// Keep target-specific validation after resolution, but reject unsafe drafts early.
pub fn validate_absolute_input(path: &Path) -> Result<()> {
    // A drive path names a Windows target's directory; the target checks it
    // again once it is known (`validate_bare_project_path`).
    ensure!(
        crate::target_path::is_absolute_on_host_or_target(path)
            || crate::target_path::is_windows_absolute(path)
            || needs_home(path)?,
        "Enter an absolute path or a path starting with ~/."
    );
    ensure!(
        !path.components().any(|part| part == Component::ParentDir),
        "Path must not contain '..'."
    );
    Ok(())
}

/// Interpret one path exactly as Git emitted it in `-z` output.
///
/// Git writes raw bytes, which are not UTF-8 on every filesystem, so the
/// platform's own path encoding decides how they are read.
pub fn from_git_bytes(bytes: &[u8]) -> Result<PathBuf> {
    #[cfg(unix)]
    {
        use std::os::unix::ffi::OsStrExt;
        Ok(PathBuf::from(std::ffi::OsStr::from_bytes(bytes)))
    }
    #[cfg(not(unix))]
    {
        Ok(PathBuf::from(
            std::str::from_utf8(bytes).context("Git path is not UTF-8")?,
        ))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn expands_only_the_leading_home_component() {
        let home = Path::new("/home/test user");
        for (input, expected) in [
            ("~", "/home/test user"),
            ("~/資料/a b", "/home/test user/資料/a b"),
            ("relative/~", "relative/~"),
            ("/absolute/~", "/absolute/~"),
            ("./~", "./~"),
            ("$HOME/file", "$HOME/file"),
            ("~/$(touch nope)", "/home/test user/$(touch nope)"),
        ] {
            assert_eq!(
                expand_home(Path::new(input), Some(home)).unwrap(),
                Path::new(expected)
            );
        }
        assert!(expand_home(Path::new("~/file"), None).is_err());
        assert!(expand_home(Path::new("~someone/file"), Some(home)).is_err());
        assert!(expand_home(Path::new("~/file"), Some(Path::new("relative"))).is_err());
    }

    // A Windows target's home is a drive path, which joins with `\` and keeps
    // non-ASCII names; a POSIX host's literal backslash stays a name character.
    #[test]
    fn expands_a_windows_home_with_its_own_separators() {
        let home = Path::new(r"C:\Users\Jörg");
        for (input, expected) in [
            ("~", r"C:\Users\Jörg"),
            ("~/repo", r"C:\Users\Jörg\repo"),
            ("~/dir/日本語/repo", r"C:\Users\Jörg\dir\日本語\repo"),
            ("~/a\\b", r"C:\Users\Jörg\a\b"),
            ("relative/~", "relative/~"),
        ] {
            assert_eq!(
                expand_home(Path::new(input), Some(home)).unwrap(),
                Path::new(expected),
                "{input}"
            );
        }
        assert!(expand_home(Path::new("~alice/x"), Some(home)).is_err());
        let posix = Path::new("/home/dev");
        assert_eq!(
            expand_home(Path::new("~/foo\\bar"), Some(posix)).unwrap(),
            Path::new("/home/dev/foo\\bar")
        );
    }
}
