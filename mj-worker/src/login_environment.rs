//! The worker's one way to reach the process's login environment.
//!
//! Production delegates to `mj_harness_install::login_environment`. The
//! worker's own unit tests get one fixed environment instead: a login shell's
//! startup would count against test deadlines and depend on the host's profile
//! (.agents/plans/guardian-review-escalation.md:56-57), no `MJ_*` variable from
//! the session running the tests may leak in, and every test must see the same
//! environment whichever runs first (#1859). `cfg(test)` is true only while this
//! crate's unit tests are built, so neither a Cargo feature nor feature unification can
//! turn the substitute on elsewhere.
//!
//! Opt-in live tests launch real adapters under a real account, so they pass
//! the developer's environment explicitly through `live_test_environment`.

use anyhow::Result;
use mj_harness_install::login_environment::Environment;

/// Live tests run by hand from a developer's shell, so its environment is the
/// closest stand-in for the account's login environment, including the profile
/// variables each harness reads.
#[cfg(test)]
pub(crate) fn live_test_environment() -> Environment {
    std::env::vars_os()
        .filter_map(|(name, value)| Some((name.into_string().ok()?, value.into_string().ok()?)))
        .filter(|(name, _)| !name.starts_with("MJ_"))
        .collect()
}

#[cfg(not(test))]
pub(crate) async fn resolve() -> Result<&'static Environment> {
    mj_harness_install::login_environment::resolve().await
}

#[cfg(not(test))]
pub(crate) async fn with_overrides(overrides: &Environment) -> Result<Environment> {
    mj_harness_install::login_environment::with_overrides(overrides).await
}

#[cfg(test)]
pub(crate) async fn resolve() -> Result<&'static Environment> {
    static FIXED: std::sync::OnceLock<Environment> = std::sync::OnceLock::new();
    Ok(FIXED.get_or_init(|| {
        [
            "PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE",
            "TERM",
        ]
        .into_iter()
        .filter_map(|name| {
            std::env::var(name)
                .ok()
                .map(|value| (name.to_owned(), value))
        })
        .collect()
    }))
}

#[cfg(test)]
pub(crate) async fn with_overrides(overrides: &Environment) -> Result<Environment> {
    let mut environment = resolve().await?.clone();
    environment.extend(overrides.clone());
    Ok(environment)
}
