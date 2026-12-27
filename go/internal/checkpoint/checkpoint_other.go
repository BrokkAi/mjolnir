// Port of the `cfg(not(unix))` parts of mj-checkpoint/src/checkpoint.rs and
// its submodules.

//go:build !unix

package checkpoint

// checkpointNoFollow is zero: Rust sets O_NOFOLLOW only on Unix.
const checkpointNoFollow = 0
