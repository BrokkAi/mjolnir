//! Prototype selector for live_checkpoint_native_copy.py.
use mj_core::{archive::NativeArtifactData, config::HarnessKind};
use std::{env, fs, io, path::PathBuf, time::SystemTime};

fn main() -> anyhow::Result<()> {
    let mut args = env::args_os().skip(1);
    let kind: HarnessKind = args.next().expect("kind").to_string_lossy().parse()?;
    let home = PathBuf::from(args.next().expect("home"));
    let id = args
        .next()
        .expect("native session ID")
        .to_string_lossy()
        .into_owned();
    let dest = PathBuf::from(args.next().expect("destination"));
    let started = SystemTime::now()
        .duration_since(SystemTime::UNIX_EPOCH)?
        .as_secs_f64();
    let artifacts = mj_checkpoint::checkpoint::collect_native_artifacts(kind, &home, &id, false)?;
    let finished = SystemTime::now()
        .duration_since(SystemTime::UNIX_EPOCH)?
        .as_secs_f64();
    println!(
        "{}",
        serde_json::json!({"event": "selection_and_sqlite_backup", "start": started, "end": finished})
    );
    for artifact in artifacts {
        let target = dest.join(&artifact.relative_path);
        fs::create_dir_all(target.parent().unwrap())?;
        let start = SystemTime::now()
            .duration_since(SystemTime::UNIX_EPOCH)?
            .as_secs_f64();
        let mut out = fs::File::create(&target)?;
        match artifact.data {
            NativeArtifactData::File(path) => {
                io::copy(&mut fs::File::open(path)?, &mut out)?;
            }
            NativeArtifactData::Bytes(bytes) => {
                use io::Write;
                out.write_all(&bytes)?;
            }
        }
        let end = SystemTime::now()
            .duration_since(SystemTime::UNIX_EPOCH)?
            .as_secs_f64();
        println!(
            "{}",
            serde_json::json!({"path": artifact.relative_path, "start": start, "end": end})
        );
    }
    Ok(())
}
