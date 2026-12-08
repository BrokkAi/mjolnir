//! Commands for a Windows SSH host.
//!
//! OpenSSH for Windows hands the remote command line to `cmd.exe /c`, so a
//! POSIX command never works there. Every generic builder in [`super::ssh`]
//! therefore refuses a Windows target when the command runs (see
//! [`CommandSpec::refuse_unsupported_host`]); only the builders here produce a
//! command a Windows host accepts, and each validates its input first.
//!
//! The quoting rules below were measured against OpenSSH_for_Windows 9.5p2
//! with `cmd.exe` as the default shell:
//!
//! - A quoted program followed by quoted arguments runs as written; wrapping
//!   the whole line in a second pair of quotes fails.
//! - A backslash directly before a closing quote escapes it, so trailing
//!   backslashes are doubled.
//! - `%NAME%` expands inside double quotes, and `"` cannot be escaped, so
//!   both are rejected.
//! - PowerShell 5.1 drops an empty-string argument to a native program,
//!   strips an embedded `"`, turns a trailing `\` into a quote, and passes
//!   the program's output through the console code page. A native program is
//!   therefore started with `ProcessStartInfo` instead (see
//!   [`powershell_native_call`]): it is given the command line quoted as the
//!   Windows runtime reads it, and keeps the raw stdout pipe.

use anyhow::{Result, bail, ensure};
use base64::Engine as _;

use super::{
    CommandSpec, SshHostOs, SshTarget, SshTrafficClass, ssh_probe_line_command,
    ssh_validation_line_command,
};

/// The longest command line `cmd.exe` accepts.
pub const WINDOWS_CMD_MAX_CHARS: usize = 8191;

/// What a command says about the host it is addressed to.
///
/// Executor-local: a command rebuilt from a serialized plan is `Generic`, which
/// a Windows host refuses, so a stale POSIX command can never reach `cmd.exe`.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub(crate) enum WindowsCommand {
    /// Built by a POSIX builder.
    #[default]
    Generic,
    /// A `cmd.exe` line that runs one program, built from validated input.
    Direct,
    /// A PowerShell script, built from validated input. Holds the script
    /// as given, so the start marker can be added before it is encoded.
    PowerShell(String),
    /// A Windows builder rejected its input; the reason is reported when the
    /// command would run.
    Refused(String),
}

impl CommandSpec {
    /// Fail a command that must not reach `os`.
    ///
    /// Every spawn goes through [`CommandSpec::open_ssh_session`], which calls
    /// this first, so the check runs for every executor and every entry point
    /// (plain, to-file, cleanup, no-deadline, streamed stdin), before anything
    /// is spawned, retried, or read from a caller's stream. The message names
    /// the command's final purpose.
    pub fn refuse_unsupported_host(&self, os: SshHostOs) -> Result<()> {
        match (&self.windows, os) {
            (WindowsCommand::Refused(reason), _) => {
                bail!("{reason}: {}", self.purpose)
            }
            (WindowsCommand::Generic, SshHostOs::Windows) => {
                bail!("not supported on Windows targets: {}", self.purpose)
            }
            (WindowsCommand::Direct | WindowsCommand::PowerShell(_), SshHostOs::Posix) => {
                bail!(
                    "Windows command addressed to a POSIX host: {}",
                    self.purpose
                )
            }
            _ => Ok(()),
        }
    }

    /// Whether this command was built for a Windows host.
    pub(crate) fn is_windows_command(&self) -> bool {
        matches!(
            self.windows,
            WindowsCommand::Direct | WindowsCommand::PowerShell(_)
        )
    }

    /// The remote line of a Windows command with the start marker printed
    /// first, so a stream's writer can wait for the session to start (see
    /// [`SSH_START_MARKER`](super::SSH_START_MARKER)) exactly as for a POSIX
    /// one. `cmd.exe` prints it with `echo` (its line ends in `\r\n`);
    /// PowerShell writes it to stdout itself, as ASCII with a bare `\n`.
    pub(crate) fn windows_line_with_start_marker(&self, line: &str) -> Result<String> {
        let name = super::SSH_START_MARKER.trim_end();
        match &self.windows {
            // No space before `&`: `echo` would print it.
            WindowsCommand::Direct => {
                let wrapped = format!("echo {name}& {line}");
                ensure!(
                    wrapped.chars().count() <= WINDOWS_CMD_MAX_CHARS,
                    "Windows command line is {} characters with the start marker, over cmd.exe's limit of {WINDOWS_CMD_MAX_CHARS}",
                    wrapped.chars().count()
                );
                Ok(wrapped)
            }
            WindowsCommand::PowerShell(script) => powershell_encoded_command(&format!(
                "$__o = [Console]::OpenStandardOutput(); \
                 $__b = [Text.Encoding]::ASCII.GetBytes('{name}' + [char]10); \
                 $__o.Write($__b, 0, $__b.Length); $__o.Flush(); {script}"
            )),
            WindowsCommand::Generic | WindowsCommand::Refused(_) => {
                bail!("not a Windows command line: {}", self.purpose)
            }
        }
    }

    pub(crate) fn with_windows_state(mut self, state: WindowsCommand) -> Self {
        self.windows = state;
        self
    }
}

fn reject_control_characters(what: &str, value: &str) -> Result<()> {
    ensure!(
        !value.contains(['\r', '\n', '\0']),
        "{what} contains a line break or NUL character"
    );
    Ok(())
}

/// One `cmd.exe` command line that runs `args[0]` with the remaining
/// arguments, every one in double quotes.
///
/// Rejects an empty argument list, `"`, `%`, a line break or NUL, a trailing
/// `\` on the program, and a line longer than [`WINDOWS_CMD_MAX_CHARS`].
pub fn windows_direct_command_line(args: &[String]) -> Result<String> {
    let Some(program) = args.first() else {
        bail!("a Windows command needs a program");
    };
    ensure!(!program.is_empty(), "a Windows command needs a program");
    ensure!(
        !program.ends_with('\\'),
        "Windows program path {program:?} ends with a backslash"
    );
    let mut line = String::new();
    for (index, arg) in args.iter().enumerate() {
        reject_control_characters("a Windows command argument", arg)?;
        ensure!(
            !arg.contains('"'),
            "Windows command argument {arg:?} contains a double quote"
        );
        ensure!(
            !arg.contains('%'),
            "Windows command argument {arg:?} contains a percent sign, which cmd.exe expands"
        );
        if index > 0 {
            line.push(' ');
        }
        line.push('"');
        line.push_str(arg);
        // A backslash run before the closing quote would escape it.
        let trailing = arg.len() - arg.trim_end_matches('\\').len();
        line.extend(std::iter::repeat_n('\\', trailing));
        line.push('"');
    }
    ensure!(
        line.chars().count() <= WINDOWS_CMD_MAX_CHARS,
        "Windows command line is {} characters, over cmd.exe's limit of {WINDOWS_CMD_MAX_CHARS}",
        line.chars().count()
    );
    Ok(line)
}

/// The `cmd.exe` command line that runs `script` in PowerShell 5.1 without a
/// profile, prompt, or progress output, and stops at the first error.
///
/// The script travels as base64 of its UTF-16LE text, so it needs no quoting.
/// Fails when the line would exceed [`WINDOWS_CMD_MAX_CHARS`].
pub fn powershell_encoded_command(script: &str) -> Result<String> {
    let full = format!(
        "$ProgressPreference = 'SilentlyContinue'; $ErrorActionPreference = 'Stop'; {script}"
    );
    let utf16: Vec<u8> = full.encode_utf16().flat_map(u16::to_le_bytes).collect();
    let line = format!(
        "powershell.exe -NoProfile -NonInteractive -InputFormat None -OutputFormat Text -EncodedCommand {}",
        base64::engine::general_purpose::STANDARD.encode(utf16)
    );
    ensure!(
        line.len() <= WINDOWS_CMD_MAX_CHARS,
        "PowerShell command line is {} characters, over cmd.exe's limit of {WINDOWS_CMD_MAX_CHARS}; \
         shorten the script",
        line.len()
    );
    Ok(line)
}

/// The script a [`powershell_encoded_command`] line carries, including the
/// preferences it prepends. For tests that inspect what a command would run.
#[doc(hidden)]
pub fn decode_powershell_command(line: &str) -> Result<String> {
    let encoded = line
        .rsplit(' ')
        .next()
        .filter(|_| line.starts_with("powershell.exe "))
        .ok_or_else(|| anyhow::anyhow!("not a PowerShell command line"))?;
    let bytes = base64::engine::general_purpose::STANDARD.decode(encoded)?;
    Ok(String::from_utf16(
        &bytes
            .chunks(2)
            .map(|pair| u16::from_le_bytes([pair[0], pair.get(1).copied().unwrap_or(0)]))
            .collect::<Vec<_>>(),
    )?)
}

/// `value` as a PowerShell single-quoted string literal.
///
/// PowerShell's lexer ends a single-quoted string at any of five characters:
/// the ASCII apostrophe and the typographic ones below. Doubling each keeps it
/// in the string (checked on PowerShell 5.1); typographic double quotes need no
/// escape inside single quotes.
pub fn powershell_literal(value: &str) -> Result<String> {
    ensure!(
        !value.contains('\0'),
        "a PowerShell string cannot contain NUL"
    );
    let mut literal = String::with_capacity(value.len() + 2);
    literal.push('\'');
    for character in value.chars() {
        literal.push(character);
        if matches!(
            character,
            '\'' | '\u{2018}' | '\u{2019}' | '\u{201A}' | '\u{201B}'
        ) {
            literal.push(character);
        }
    }
    literal.push('\'');
    Ok(literal)
}

/// `args` as one Windows command line tail: each argument in double quotes,
/// with the backslashes before a `"` doubled and the `"` escaped, and those
/// before the closing quote doubled (the rule `CommandLineToArgvW` and the C
/// runtime read back). An empty argument is `""`.
pub fn windows_process_arguments(args: &[String]) -> String {
    let mut line = String::new();
    for (index, arg) in args.iter().enumerate() {
        if index > 0 {
            line.push(' ');
        }
        line.push('"');
        let mut backslashes = 0usize;
        for character in arg.chars() {
            match character {
                '\\' => backslashes += 1,
                '"' => {
                    line.extend(std::iter::repeat_n('\\', backslashes * 2 + 1));
                    line.push('"');
                    backslashes = 0;
                }
                other => {
                    line.extend(std::iter::repeat_n('\\', backslashes));
                    line.push(other);
                    backslashes = 0;
                }
            }
        }
        line.extend(std::iter::repeat_n('\\', backslashes * 2));
        line.push('"');
    }
    line
}

/// A PowerShell statement that runs the native program `program` with `args`
/// and exits with its status when that is not zero.
///
/// The program is started with `ProcessStartInfo` and no redirection, so it
/// is created with the arguments exactly as [`windows_process_arguments`]
/// quotes them (an empty one, a `"`, a trailing `\` and `%` arrive as
/// written) and writes to the session's own stdout, bytes unchanged. The
/// environment set in the script before it (`$env:NAME = ...`) is inherited.
/// Rejects an empty program, a trailing `\` on it, and a line break or NUL.
pub fn powershell_native_call(program: &str, args: &[String]) -> Result<String> {
    ensure!(!program.is_empty(), "a native call needs a program");
    ensure!(
        !program.ends_with('\\'),
        "PowerShell native program {program:?} ends with a backslash"
    );
    for arg in std::iter::once(program).chain(args.iter().map(String::as_str)) {
        reject_control_characters("a PowerShell native argument", arg)?;
    }
    Ok(format!(
        "$__psi = New-Object Diagnostics.ProcessStartInfo; $__psi.FileName = {}; \
         $__psi.Arguments = {}; $__psi.UseShellExecute = $false; \
         $__p = [Diagnostics.Process]::Start($__psi); $__p.WaitForExit(); \
         $__ec = $__p.ExitCode; $__p.Dispose(); if ($__ec -ne 0) {{ exit $__ec }}",
        powershell_literal(program)?,
        powershell_literal(&windows_process_arguments(args))?,
    ))
}

fn windows_ssh_command(
    class: SshTrafficClass,
    ssh: &SshTarget,
    line: Result<(String, WindowsCommand)>,
) -> CommandSpec {
    let (line, state) = match line {
        Ok(line) => line,
        Err(error) => (String::new(), WindowsCommand::Refused(format!("{error:#}"))),
    };
    let mut args = ssh.ssh_args.clone();
    args.push(ssh.destination.clone());
    args.push(line);
    CommandSpec::new("ssh", args)
        .ssh_session(ssh, class)
        .with_windows_state(state)
}

/// Run `args` directly on a Windows host: program first, no shell features.
/// Input [`windows_direct_command_line`] rejects makes a command that fails
/// when it would run, naming the reason.
pub fn ssh_windows_direct_command(
    class: SshTrafficClass,
    ssh: &SshTarget,
    args: &[String],
) -> CommandSpec {
    windows_ssh_command(class, ssh, direct(windows_direct_command_line(args)))
}

/// [`ssh_windows_direct_command`] for paths relative to the user's profile
/// directory. OpenSSH may start the shell elsewhere (`C:\Windows`), so the line
/// first changes into `%USERPROFILE%`, the base `POWERSHELL_HOME_PATH` uses for
/// the same relative paths. A failed `cd` skips the program and exits non-zero.
pub fn ssh_windows_direct_command_in_home(
    class: SshTrafficClass,
    ssh: &SshTarget,
    args: &[String],
) -> CommandSpec {
    windows_ssh_command(
        class,
        ssh,
        direct(windows_direct_command_line_in_home(args)),
    )
}

/// [`windows_direct_command_line`] after a change into the profile directory.
pub fn windows_direct_command_line_in_home(args: &[String]) -> Result<String> {
    // The caller's arguments are validated (no `%`, `"` or line break) by the
    // builder; the `%USERPROFILE%` here is the one expansion we want.
    let line = format!(
        "cd /d \"%USERPROFILE%\" && {}",
        windows_direct_command_line(args)?
    );
    ensure!(
        line.chars().count() <= WINDOWS_CMD_MAX_CHARS,
        "Windows command line is {} characters, over cmd.exe's limit of {WINDOWS_CMD_MAX_CHARS}",
        line.chars().count()
    );
    Ok(line)
}

fn direct(line: Result<String>) -> Result<(String, WindowsCommand)> {
    line.map(|line| (line, WindowsCommand::Direct))
}

fn powershell(script: Result<String>) -> Result<(String, WindowsCommand)> {
    let script = script?;
    Ok((
        powershell_encoded_command(&script)?,
        WindowsCommand::PowerShell(script),
    ))
}

/// Run `script` in PowerShell on a Windows host. Input
/// [`powershell_encoded_command`] rejects makes a command that fails when it
/// would run, naming the reason.
pub fn ssh_windows_powershell_command(
    class: SshTrafficClass,
    ssh: &SshTarget,
    script: Result<String>,
) -> CommandSpec {
    windows_ssh_command(class, ssh, powershell(script))
}

/// [`ssh_probe_command`](super::ssh_probe_command) for a Windows host: a
/// read-only PowerShell `script` that never prompts and never accepts an
/// unknown host key.
pub fn ssh_windows_probe_command(
    ssh: &SshTarget,
    script: Result<String>,
    purpose: &'static str,
) -> CommandSpec {
    probe_state(ssh, powershell(script), purpose, ssh_probe_line_command)
}

/// [`ssh_validation_command`](super::ssh_validation_command) for a Windows
/// host: a PowerShell `script` that validates a target quickly.
pub fn ssh_windows_validation_command(
    ssh: &SshTarget,
    script: Result<String>,
    purpose: &'static str,
) -> CommandSpec {
    probe_state(
        ssh,
        powershell(script),
        purpose,
        ssh_validation_line_command,
    )
}

fn probe_state(
    ssh: &SshTarget,
    line: Result<(String, WindowsCommand)>,
    purpose: &'static str,
    build: fn(&SshTarget, String, &'static str) -> CommandSpec,
) -> CommandSpec {
    match line {
        Ok((line, state)) => build(ssh, line, purpose).with_windows_state(state),
        Err(error) => build(ssh, String::new(), purpose)
            .with_windows_state(WindowsCommand::Refused(format!("{error:#}"))),
    }
}

/// [`ssh_windows_probe_command`] for a program run directly instead of a
/// PowerShell script: a read-only, fail-fast probe on a Windows host.
pub fn ssh_windows_direct_probe_command(
    ssh: &SshTarget,
    args: &[String],
    purpose: &'static str,
) -> CommandSpec {
    probe_state(
        ssh,
        direct(windows_direct_command_line(args)),
        purpose,
        ssh_probe_line_command,
    )
}

#[cfg(test)]
mod tests {
    use super::super::CommandExecutor;
    use super::*;
    use std::io::Read;
    use std::time::Duration;

    fn windows_host() -> SshTarget {
        SshTarget {
            destination: "dev@win.test".into(),
            ssh_args: vec!["-p".into(), "2222".into()],
            os: SshHostOs::Windows,
        }
    }

    fn strings(args: &[&str]) -> Vec<String> {
        args.iter().map(|arg| (*arg).to_owned()).collect()
    }

    // The probes behind these expectations ran on OpenSSH_for_Windows 9.5p2
    // with cmd.exe as the default shell (see the module documentation).
    #[test]
    fn a_direct_windows_command_quotes_every_argument_and_refuses_what_cmd_would_reinterpret() {
        // No outer pair of quotes, every argument quoted, and `& | < > ^ ( )`
        // stay literal inside them.
        assert_eq!(
            windows_direct_command_line(&strings(&[
                r"C:\Program Files\Git\git.exe",
                "a&b|c<d>e^f(g)",
                ""
            ]))
            .unwrap(),
            r#""C:\Program Files\Git\git.exe" "a&b|c<d>e^f(g)" """#
        );
        // A backslash before a closing quote would escape it: double the run.
        assert_eq!(
            windows_direct_command_line(&strings(&[r"C:\a b\hel.exe", r"C:\foo bar\", r"x\\"]))
                .unwrap(),
            r#""C:\a b\hel.exe" "C:\foo bar\\" "x\\\\""#
        );
        for (rejected, argv) in [
            ("no program", strings(&[])),
            ("empty program", strings(&[""])),
            ("program ending in a backslash", strings(&[r"C:\dir\"])),
            ("double quote", strings(&["git", r#"say "hi""#])),
            ("percent expansion", strings(&["git", "%TEMP%"])),
            ("carriage return", strings(&["git", "a\rb"])),
            ("line feed", strings(&["git", "a\nb"])),
            ("NUL", strings(&["git", "a\0b"])),
        ] {
            assert!(windows_direct_command_line(&argv).is_err(), "{rejected}");
        }
        // 8191 characters is cmd.exe's limit, counting the quotes.
        let at_limit = "x".repeat(WINDOWS_CMD_MAX_CHARS - 2);
        assert_eq!(
            windows_direct_command_line(std::slice::from_ref(&at_limit))
                .unwrap()
                .len(),
            WINDOWS_CMD_MAX_CHARS
        );
        assert!(windows_direct_command_line(&[format!("{at_limit}x")]).is_err());
    }

    #[test]
    fn a_powershell_command_is_encoded_bounded_and_stops_on_a_failed_native_program() {
        let line = powershell_encoded_command("Write-Output 'é'").unwrap();
        assert!(line.starts_with(
            "powershell.exe -NoProfile -NonInteractive -InputFormat None -OutputFormat Text -EncodedCommand "
        ));
        let script = decode_powershell_command(&line).unwrap();
        assert_eq!(
            script,
            "$ProgressPreference = 'SilentlyContinue'; $ErrorActionPreference = 'Stop'; Write-Output 'é'"
        );
        assert!(powershell_encoded_command(&"x".repeat(4000)).is_err());

        // Started with `ProcessStartInfo`, every argument quoted as the runtime
        // reads it (`'` doubled in the PowerShell literal), the exit status kept.
        let call =
            powershell_native_call("git", &strings(&["-C", r"C:\it's here\", "", "a\"b"])).unwrap();
        assert!(call.contains("$__psi.FileName = 'git'"), "{call}");
        assert!(
            call.contains(r#"$__psi.Arguments = '"-C" "C:\it''s here\\" "" "a\"b"'"#),
            "{call}"
        );
        assert!(call.contains("$__psi.UseShellExecute = $false"));
        assert!(!call.contains("RedirectStandardOutput") && !call.contains("& '"));
        assert!(call.ends_with("if ($__ec -ne 0) { exit $__ec }"));
        // An empty argument, `"`, a trailing `\`, `%` and `C:\` all arrive as written.
        let quoted = windows_process_arguments(&strings(&[
            "", "a\"b", "x\\", "C:\\", "%TEMP%", "a\\\"b", "d\\\\",
        ]));
        assert_eq!(
            quoted,
            "\"\" \"a\\\"b\" \"x\\\\\" \"C:\\\\\" \"%TEMP%\" \"a\\\\\\\"b\" \"d\\\\\\\\\""
        );
        // Only a program that cannot be named, or a line break, is refused.
        for (rejected, program, argument) in [
            ("empty program", "", "x"),
            ("trailing backslash on the program", r"C:\tools\", "x"),
            ("carriage return", "git", "a\rb"),
            ("line feed", "git", "a\nb"),
            ("NUL", "git", "a\0b"),
        ] {
            assert!(
                powershell_native_call(program, &[argument.to_owned()]).is_err(),
                "{rejected}"
            );
        }
    }

    struct ReadFlag(std::sync::Arc<std::sync::atomic::AtomicBool>);
    impl Read for ReadFlag {
        fn read(&mut self, _: &mut [u8]) -> std::io::Result<usize> {
            self.0.store(true, std::sync::atomic::Ordering::SeqCst);
            Ok(0)
        }
    }

    fn assert_refused<E: CommandExecutor + Sync>(
        executor: &E,
        command: &CommandSpec,
        purpose: &str,
    ) {
        let expected = format!("not supported on Windows targets: {purpose}");
        let refused = |result: Result<super::super::CommandOutput>, entry: &str| {
            let error = result.expect_err(entry);
            assert_eq!(error.root_cause().to_string(), expected, "{entry}");
        };
        refused(executor.execute(command), "execute");
        refused(executor.execute_cleanup(command), "execute_cleanup");
        refused(
            executor.execute_cleanup_with_timeout(command, Duration::from_secs(5)),
            "execute_cleanup_with_timeout",
        );
        refused(
            executor.execute_without_deadline(command),
            "execute_without_deadline",
        );
        refused(
            executor.execute_to_file(command, &tempfile::tempfile().unwrap()),
            "execute_to_file",
        );
        // A refused command never reads the caller's stream.
        let read = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        refused(
            executor.execute_with_stdin(command, &mut ReadFlag(read.clone())),
            "execute_with_stdin",
        );
        refused(
            executor.execute_with_stdin_without_deadline(command, &mut ReadFlag(read.clone())),
            "execute_with_stdin_without_deadline",
        );
        assert!(!read.load(std::sync::atomic::Ordering::SeqCst));
    }

    #[test]
    fn every_generic_command_for_a_windows_host_is_refused_by_every_executor_before_it_runs() {
        let ssh = windows_host();
        let locator = super::super::TargetLocator::SshBare {
            ssh: ssh.clone(),
            workspace: r".local\share\hel\workspaces\session".into(),
            worker_id: None,
        };
        // The purpose is read when the command runs, so a later `purpose`
        // is the one reported; the direct-argv form is the one that would
        // otherwise create a directory named `-p` on the host.
        let mkdir = super::super::locator_command(
            SshTrafficClass::Control,
            &locator,
            strings(&["mkdir", "-p", "workspace"]),
        )
        .purpose("create workspace");
        let generic = super::super::ssh_command(SshTrafficClass::Bulk, &ssh, ["uname", "-sm"])
            .purpose("detect platform");
        let probe = super::super::ssh_connectivity_probe(&windows_host());
        assert!(probe.refuse_unsupported_host(SshHostOs::Windows).is_ok());
        for (command, purpose) in [(mkdir, "create workspace"), (generic, "detect platform")] {
            assert_refused(&super::super::ProcessExecutor, &command, purpose);
            assert_refused(
                &super::super::CancellableProcessExecutor::new(Default::default()),
                &command,
                purpose,
            );
            assert_refused(
                &super::super::BoundedProcessExecutor::new(Duration::from_secs(5)),
                &command,
                purpose,
            );
        }
    }

    #[test]
    fn a_windows_builder_refuses_unsafe_input_when_it_runs_and_only_for_a_windows_host() {
        let ssh = windows_host();
        let unsafe_argument = ssh_windows_direct_command(
            SshTrafficClass::Control,
            &ssh,
            &strings(&["git", "%TEMP%"]),
        )
        .purpose("clone");
        let error = unsafe_argument
            .refuse_unsupported_host(SshHostOs::Windows)
            .unwrap_err()
            .to_string();
        assert!(
            error.contains("percent sign") && error.ends_with(": clone"),
            "{error}"
        );

        let fine = ssh_windows_direct_command(
            SshTrafficClass::Control,
            &ssh,
            &strings(&["git", "--version"]),
        );
        assert_eq!(fine.args.last().unwrap(), r#""git" "--version""#);
        assert!(fine.refuse_unsupported_host(SshHostOs::Windows).is_ok());
        // A Windows command line never reaches a POSIX host's shell.
        assert!(fine.refuse_unsupported_host(SshHostOs::Posix).is_err());
    }

    #[test]
    fn a_machine_file_names_a_windows_host_with_os() {
        let machine: crate::config::Machine =
            toml::from_str("kind = \"ssh\"\nhost = \"win.test\"\nos = \"windows\"\n").unwrap();
        let crate::config::Machine::Ssh { ssh, .. } = &machine else {
            panic!("an ssh machine");
        };
        assert_eq!(ssh.os, SshHostOs::Windows);
        assert!(
            toml::to_string(&machine)
                .unwrap()
                .contains("os = \"windows\"")
        );
    }

    // Real PowerShell 5.1 ends a single-quoted string at any of these five
    // characters, so a typographic quote in a path could otherwise run a command.
    #[test]
    fn a_powershell_literal_doubles_every_character_that_ends_a_single_quoted_string() {
        assert_eq!(
            powershell_literal("C:\\Users\\O\u{2019}Brien\\repo").unwrap(),
            "'C:\\Users\\O\u{2019}\u{2019}Brien\\repo'"
        );
        assert_eq!(
            powershell_literal("a'\u{2018}\u{2019}\u{201A}\u{201B}b").unwrap(),
            "'a''\u{2018}\u{2018}\u{2019}\u{2019}\u{201A}\u{201A}\u{201B}\u{201B}b'"
        );
        // The injection payload stays inside the string, with no lone quote.
        assert_eq!(
            powershell_literal("x\u{2019}; Write-Output INJECTED; \u{2018}y").unwrap(),
            "'x\u{2019}\u{2019}; Write-Output INJECTED; \u{2018}\u{2018}y'"
        );
        // Typographic double quotes need no escape inside single quotes.
        assert_eq!(
            powershell_literal("p \u{201C}q\u{201D} \u{201E}r\u{201F}").unwrap(),
            "'p \u{201C}q\u{201D} \u{201E}r\u{201F}'"
        );
        let call = powershell_native_call("C:\\p.exe", &["O\u{2019}Brien".into()]).unwrap();
        assert!(call.contains("\"O\u{2019}\u{2019}Brien\""), "{call}");
    }

    // The start marker is what lets a stream's writer wait for the session
    // before it reads the caller's input.
    #[test]
    fn a_windows_command_prints_the_start_marker_first_in_the_way_its_shell_can() {
        let ssh = windows_host();
        let name = super::super::SSH_START_MARKER.trim_end();
        // `cmd.exe`: `echo`, with no space before `&`, which it would print.
        let direct = ssh_windows_direct_command_in_home(
            SshTrafficClass::Control,
            &ssh,
            &strings(&[r"C:\Windows\System32\tar.exe", "-xf", "-"]),
        );
        let line = direct
            .windows_line_with_start_marker(direct.args.last().unwrap())
            .unwrap();
        assert_eq!(
            line,
            format!(
                r#"echo {name}& cd /d "%USERPROFILE%" && "C:\Windows\System32\tar.exe" "-xf" "-""#
            )
        );
        // The line may use the whole of cmd.exe's allowance, marker included.
        let room = WINDOWS_CMD_MAX_CHARS - format!("echo {name}& ").len();
        // A line of exactly `length` characters: a quoted `C:\ppp...` program.
        let line_of = |length: usize| {
            let program = format!(r"C:\{}", "p".repeat(length - 5));
            ssh_windows_direct_command(SshTrafficClass::Control, &ssh, &[program])
        };
        let fits = line_of(room);
        assert_eq!(fits.args.last().unwrap().chars().count(), room);
        assert!(
            fits.windows_line_with_start_marker(fits.args.last().unwrap())
                .is_ok()
        );
        let over = line_of(room + 1);
        assert!(over.args.last().unwrap().chars().count() <= WINDOWS_CMD_MAX_CHARS);
        let error = over
            .windows_line_with_start_marker(over.args.last().unwrap())
            .unwrap_err();
        assert!(error.to_string().contains("start marker"), "{error:#}");

        // PowerShell: the script writes the marker to stdout itself, as ASCII.
        let script = ssh_windows_powershell_command(
            SshTrafficClass::Control,
            &ssh,
            Ok("[Console]::Out.Write('x')".to_owned()),
        );
        let line = script
            .windows_line_with_start_marker(script.args.last().unwrap())
            .unwrap();
        assert!(line.starts_with("powershell.exe "), "{line}");
        let decoded = decode_powershell_command(&line).unwrap();
        assert!(
            decoded.contains(&format!("GetBytes('{name}' + [char]10)")),
            "{decoded}"
        );
        assert!(decoded.contains("OpenStandardOutput()"));
        assert!(decoded.ends_with("[Console]::Out.Write('x')"), "{decoded}");
        // A script that fits only without the marker is refused, not truncated.
        let big =
            ssh_windows_powershell_command(SshTrafficClass::Control, &ssh, Ok("x".repeat(3000)));
        assert!(big.args.last().unwrap().len() <= WINDOWS_CMD_MAX_CHARS);
        assert!(
            big.windows_line_with_start_marker(big.args.last().unwrap())
                .is_err()
        );
    }

    // `cmd.exe` starts the profile-relative command in the profile directory,
    // and a bad argument is still refused.
    #[test]
    fn a_direct_command_in_the_profile_directory_changes_into_it_and_refuses_what_cmd_would_expand()
    {
        let args = strings(&[r"C:\tools\hel.exe", "worker", r".local\share\hel\root"]);
        assert_eq!(
            windows_direct_command_line_in_home(&args).unwrap(),
            r#"cd /d "%USERPROFILE%" && "C:\tools\hel.exe" "worker" ".local\share\hel\root""#
        );
        for bad in ["%TEMP%", "a\"b", "a\nb"] {
            assert!(windows_direct_command_line_in_home(&strings(&["x.exe", bad])).is_err());
        }
    }
}
