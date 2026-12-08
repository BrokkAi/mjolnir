//! Where a session's harness profile lives on its target.

use super::*;
use mj_core::config::HarnessKind;

pub fn target_profile_home(
    locator: &TargetLocator,
    session_id: &str,
    profile: &mj_core::config::HarnessProfile,
) -> String {
    target_profile_home_for_kind(locator, session_id, profile.kind)
}

pub fn target_profile_home_for_kind(
    locator: &TargetLocator,
    session_id: &str,
    kind: HarnessKind,
) -> String {
    let root = removable_profile_root_for_kind(locator, session_id, kind);
    if kind.nested_home() {
        let os = locator.host_os();
        mj_core::target_path::text_for_ssh(
            os,
            &mj_core::target_path::join_for_ssh(
                os,
                Path::new(&root),
                Path::new(kind.product_leaf()),
            ),
        )
    } else {
        root
    }
}

/// The per-session profile directory a session's harness home lives in, which
/// the session owns and an in-place harness replacement or teardown may delete.
///
/// This is the root that [`target_profile_home`] derives its answer from, not
/// that answer itself: a harness with an XDG-nested home keeps its home in a
/// subdirectory of a per-session root under the data directory, and the whole
/// root is what belongs to the session.
pub fn removable_profile_root(
    locator: &TargetLocator,
    session_id: &str,
    profile: &mj_core::config::HarnessProfile,
) -> String {
    removable_profile_root_for_kind(locator, session_id, profile.kind)
}

fn removable_profile_root_for_kind(
    locator: &TargetLocator,
    session_id: &str,
    kind: HarnessKind,
) -> String {
    if let TargetLocator::LocalBare { worker_root } = locator
        && !kind.nested_home()
    {
        return mj_core::target_path::text(&mj_core::target_path::join(
            Path::new(worker_root),
            Path::new("profile"),
        ));
    }
    if let TargetLocator::SshHostBare { data_root, .. } = locator
        && !kind.nested_home()
    {
        return mj_core::target_path::text(
            &mj_core::config::DataLayout::at(data_root)
                .worker_root(session_id)
                .join("profile"),
        );
    }
    session_profile_root(locator, session_id)
}

/// The profile root to remove when the original harness profile is unknown.
/// Local bare sessions with a non-nested home keep it inside the worker root.
pub(super) fn session_profile_root(locator: &TargetLocator, session_id: &str) -> String {
    match locator {
        TargetLocator::SshHostBare { data_root, .. } => mj_core::target_path::text(
            &mj_core::config::DataLayout::at(data_root)
                .profiles_dir()
                .join(session_id),
        ),
        TargetLocator::LocalBare { .. } => local_nested_profile_root(session_id)
            .to_string_lossy()
            .into_owned(),
        TargetLocator::LocalPodman { .. }
        | TargetLocator::LocalDocker { .. }
        | TargetLocator::AppleContainer { .. }
        | TargetLocator::SshPodman { .. }
        | TargetLocator::SshDocker { .. }
        | TargetLocator::SshAppleContainer { .. }
        | TargetLocator::SshNitro { .. } => {
            format!("/var/lib/hel/profiles/{session_id}")
        }
        TargetLocator::SshBare { ssh, .. } if ssh.os.is_windows() => {
            format!(r".local\share\hel\profiles\{session_id}")
        }
        TargetLocator::AwsEc2 { .. } | TargetLocator::SshBare { .. } => {
            format!(".local/share/hel/profiles/{session_id}")
        }
    }
}
