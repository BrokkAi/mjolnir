//! Bounded checks for the distributed daemon launch protocol.
//!
//! The first client exercises every service outcome. After its SIGKILL, the
//! second client uses a ready daemon or starts a detached waiter. A reused
//! waiter PID is represented by an unrelated live process, separately from
//! the canonical daemon PID pool.

use super::*;
use stateright::{Checker, Model, Property};

mod composed;
