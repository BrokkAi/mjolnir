// Port of `IndexStamp::identity` of brokk-sessionwiki 0.34.30
// src/adapters/kimi.rs where it has no value (everything but Unix; the
// Rust field exists on every Unix, which this port narrows to Linux and macOS).

//go:build !linux && !darwin

package brokksessionwiki

import "os"

// kimiFileIdentity is zero where the platform has no (device, inode, ctime).
func kimiFileIdentity(os.FileInfo) [4]int64 { return [4]int64{} }
