fn main() {
    println!("cargo:rerun-if-changed=build.rs");
    // `mj-worker` polls each subcommand's root future on the main thread. Linux
    // and macOS give that thread an 8 MiB stack, while Windows defaults to
    // 1 MiB and debug `worker proxy` / `worker run` overflow that
    // (`0xC00000FD`) before serving. Match `mj-cli/build.rs` and Tokio worker
    // threads with an 8 MiB stack reserve.
    if std::env::var("CARGO_CFG_TARGET_OS").as_deref() == Ok("windows") {
        match std::env::var("CARGO_CFG_TARGET_ENV").as_deref() {
            Ok("msvc") => println!("cargo:rustc-link-arg-bins=/STACK:8388608"),
            Ok("gnu") => println!("cargo:rustc-link-arg-bins=-Wl,--stack,8388608"),
            _ => {}
        }
    }
}
