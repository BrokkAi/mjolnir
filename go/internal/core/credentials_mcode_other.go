//go:build !unix

// Port of mj-core/src/credentials/mcode.rs: the flags mcode's lock sentinel
// is opened with off Unix, where Rust sets none.

package core

const mcodeSentinelFlags = 0
