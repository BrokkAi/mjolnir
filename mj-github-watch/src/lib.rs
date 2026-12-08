//! Durable GitHub activity polling for live primary sessions.

#[cfg(test)]
mj_core::enable_test_fixtures_on_startup!();

pub mod query;
pub mod service;
