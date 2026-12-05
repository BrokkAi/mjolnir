//! File locks whose release belongs to their Rust owner, even across fork.

use std::fs::File;
use std::io;

/// Owns an already locked file. Explicit unlock releases the open file
/// description's lock even if an unrelated fork still holds a descriptor.
#[derive(Debug)]
pub struct FileLock {
    file: Option<File>,
}

impl FileLock {
    /// Acquire a path's exclusive lock, creating the file if needed.
    pub fn acquire_blocking(path: &std::path::Path) -> io::Result<Self> {
        let file = Self::open_lock_file(path)?;
        file.lock()?;
        Ok(Self::new(file))
    }

    /// Try to acquire a path's exclusive lock without waiting for its owner.
    pub fn try_acquire(path: &std::path::Path) -> io::Result<Option<Self>> {
        let file = Self::open_lock_file(path)?;
        match file.try_lock() {
            Ok(()) => Ok(Some(Self::new(file))),
            Err(std::fs::TryLockError::WouldBlock) => Ok(None),
            Err(std::fs::TryLockError::Error(error)) => Err(error),
        }
    }

    fn open_lock_file(path: &std::path::Path) -> io::Result<File> {
        let mut options = std::fs::OpenOptions::new();
        options.create(true).truncate(false).read(true).write(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            options.mode(0o600);
        }
        options.open(path)
    }

    /// Transfer ownership immediately after successfully locking `file`.
    pub fn new(file: File) -> Self {
        Self { file: Some(file) }
    }

    /// Wait for an exclusive lock, checking cancellation between attempts.
    pub fn acquire_cancellable(file: File, cancelled: &dyn Fn() -> bool) -> io::Result<Self> {
        loop {
            if cancelled() {
                return Err(io::Error::other("file lock wait cancelled"));
            }
            match file.try_lock() {
                Ok(()) => return Ok(Self::new(file)),
                Err(std::fs::TryLockError::WouldBlock) => {
                    std::thread::sleep(std::time::Duration::from_millis(25));
                }
                Err(std::fs::TryLockError::Error(error)) => return Err(error),
            }
        }
    }

    /// Inspect the locked file without duplicating ownership of its lock.
    pub fn file(&self) -> &File {
        self.file.as_ref().expect("file lock has not been released")
    }

    /// Release now and report an unlock failure to the caller.
    pub fn release(mut self) -> io::Result<()> {
        self.file
            .take()
            .expect("file lock has not been released")
            .unlock()
    }
}

impl Drop for FileLock {
    fn drop(&mut self) {
        if let Some(file) = self.file.take()
            && let Err(error) = file.unlock()
        {
            tracing::warn!(%error, "could not release file lock");
        }
    }
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;

    // A fork keeps the same open file description alive after its owner exits.
    #[test]
    fn drop_unlocks_even_when_an_inherited_descriptor_remains_open() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("lock");
        let file = File::create(&path).unwrap();
        file.try_lock().unwrap();
        let inherited = file.try_clone().unwrap();
        let lock = FileLock::new(file);
        drop(lock);
        let other = File::open(&path).unwrap();
        other.try_lock().unwrap();
        other.unlock().unwrap();
        drop(inherited);
    }
}
