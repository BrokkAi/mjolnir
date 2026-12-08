//! The one way to read a file that a session, a profile home or a store may
//! have replaced with something else.
//!
//! Opening a FIFO for reading blocks until a writer connects. A reader of a
//! staged or stored file that runs under lifecycle admission must therefore
//! never open what is not a regular file: it opens the path without blocking
//! (so a FIFO opens at once), asks the opened file what it is, and reads only a
//! regular one. The check is on the open file, so a path swapped for a FIFO
//! after a look cannot make a later read block.

use std::io;
use std::path::Path;

/// What reading one path found.
#[derive(Debug, PartialEq, Eq)]
pub enum RegularFile {
    /// Nothing is there (including a link to nothing). A path whose parent is
    /// not a directory is an error, not absent: it means the path is broken,
    /// not that the file is missing.
    Absent,
    /// Something is there that is not a regular file once links are resolved: a
    /// FIFO, a socket, a device or a directory. It was not read.
    NotRegular,
    Bytes(Vec<u8>),
}

/// Read the regular file at `path`, resolving links, without ever blocking on
/// what is not one.
pub fn read_regular_file(path: &Path) -> io::Result<RegularFile> {
    use std::io::Read;

    let mut options = std::fs::OpenOptions::new();
    options.read(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.custom_flags(libc::O_NONBLOCK);
    }
    let mut file = match options.open(path) {
        Ok(file) => file,
        Err(error) if error.kind() == io::ErrorKind::NotFound => {
            return Ok(RegularFile::Absent);
        }
        Err(error) if open_refused_for_not_being_a_file(path, &error) => {
            return Ok(RegularFile::NotRegular);
        }
        Err(error) => return Err(error),
    };
    if !file.metadata()?.is_file() {
        return Ok(RegularFile::NotRegular);
    }
    let mut bytes = Vec::new();
    file.read_to_end(&mut bytes)?;
    Ok(RegularFile::Bytes(bytes))
}

/// Whether `error`, from opening `path`, is the system saying the path cannot
/// be opened as a file at all, rather than that this process may not read it.
#[cfg(unix)]
fn open_refused_for_not_being_a_file(_path: &Path, error: &io::Error) -> bool {
    // Linux refuses to open a socket with `ENXIO`, macOS with `EOPNOTSUPP`, and
    // a device whose driver is gone with `ENODEV`.
    matches!(
        error.raw_os_error(),
        Some(libc::ENXIO | libc::ENODEV | libc::EOPNOTSUPP)
    )
}

/// Windows refuses to open a directory as a file with an access error, which a
/// real permission failure shares; ask what the path is to tell them apart.
#[cfg(not(unix))]
fn open_refused_for_not_being_a_file(path: &Path, error: &io::Error) -> bool {
    error.kind() == io::ErrorKind::PermissionDenied
        && std::fs::metadata(path).is_ok_and(|metadata| !metadata.is_file())
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;

    // Opening a socket fails with ENXIO before the file type can be checked.
    #[test]
    fn a_unix_socket_is_not_regular_rather_than_an_error() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("socket");
        let _listener = std::os::unix::net::UnixListener::bind(&path).unwrap();
        assert_eq!(read_regular_file(&path).unwrap(), RegularFile::NotRegular);
    }
}
