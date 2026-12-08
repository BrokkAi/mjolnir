use super::*;
use mj_core::targets::SshTrafficClass;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TargetOs {
    Linux,
    Darwin,
    Windows,
}

/// Platform of the execution boundary, which may differ from both the
/// controller and the host of a Linux container.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct TargetPlatform {
    pub os: TargetOs,
    pub architecture: &'static str,
}

impl TargetPlatform {
    pub fn parse(uname: &str) -> Result<Self> {
        let mut fields = uname.split_whitespace();
        let os = match fields.next() {
            Some("Linux") => TargetOs::Linux,
            Some("Darwin") => TargetOs::Darwin,
            Some("Windows") => TargetOs::Windows,
            other => bail!("unsupported target operating system {other:?}"),
        };
        let architecture = normalize_architecture(fields.next().unwrap_or_default())?;
        ensure!(
            fields.next().is_none(),
            "invalid target platform response {uname:?}"
        );
        Ok(Self { os, architecture })
    }
}

/// The architecture name Mjolnir uses. ASCII case is folded because Windows
/// reports `AMD64` and `ARM64`.
pub fn normalize_architecture(architecture: &str) -> Result<&'static str> {
    match architecture.to_ascii_lowercase().as_str() {
        "x86_64" | "amd64" => Ok("x86_64"),
        "aarch64" | "arm64" => Ok("aarch64"),
        _ => bail!("unsupported target architecture {architecture:?}"),
    }
}

/// Reports `Windows <architecture>` for a host whose OpenSSH default shell is
/// `cmd.exe` (an unset `DefaultShell` is `cmd.exe`), and fails for any other
/// shell: every command line Mjolnir sends a Windows host is `cmd.exe` syntax.
const WINDOWS_PLATFORM_SCRIPT: &str = "try { $s = (Get-ItemProperty -LiteralPath 'HKLM:\\SOFTWARE\\OpenSSH' -Name DefaultShell).DefaultShell } catch { $s = '' }; \
    if ($s -and -not $s.Trim().ToLowerInvariant().EndsWith('cmd.exe')) { [Console]::Error.WriteLine('the OpenSSH DefaultShell is ' + $s + ', but Mjolnir needs cmd.exe (the default); remove HKLM:\\SOFTWARE\\OpenSSH\\DefaultShell'); exit 1 }; \
    [Console]::Out.Write('Windows ' + $env:PROCESSOR_ARCHITECTURE)";

/// The platform probe for a host configured as `ssh.os`.
pub fn ssh_platform_probe(ssh: &SshTarget) -> CommandSpec {
    match ssh.os {
        SshHostOs::Windows => ssh_windows_powershell_command(
            SshTrafficClass::Control,
            ssh,
            Ok(WINDOWS_PLATFORM_SCRIPT.to_owned()),
        ),
        SshHostOs::Posix => ssh_command(SshTrafficClass::Control, ssh, ["uname", "-sm"]),
    }
    .purpose("detect target platform")
}

pub fn platform_probe(locator: &TargetLocator) -> CommandSpec {
    match locator {
        TargetLocator::SshBare { ssh, .. } => ssh_platform_probe(ssh),
        _ => locator_command(
            SshTrafficClass::Control,
            locator,
            vec!["uname".into(), "-sm".into()],
        )
        .purpose("detect target platform"),
    }
}

/// Probe a bare SSH host's platform as configured. When a host configured as
/// POSIX fails `uname`, ask once whether it is a Windows host, and if so say
/// which setting to change instead of reporting a failed `uname`.
pub fn probe_ssh_platform(
    executor: &impl CommandExecutor,
    ssh: &SshTarget,
) -> Result<TargetPlatform> {
    let probe = |ssh: &SshTarget| -> Result<TargetPlatform> {
        let output = crate::command_checks::execute_checked(executor, ssh_platform_probe(ssh))?;
        TargetPlatform::parse(std::str::from_utf8(&output.stdout)?)
    };
    match probe(ssh) {
        Err(error) if ssh.os == SshHostOs::Posix => {
            let as_windows = SshTarget {
                os: SshHostOs::Windows,
                ..ssh.clone()
            };
            match probe(&as_windows) {
                Ok(platform) if platform.os == TargetOs::Windows => bail!(
                    "{} is a Windows host; set os = \"windows\" on its machine in config.toml",
                    ssh.destination
                ),
                _ => Err(error),
            }
        }
        result => result,
    }
}

/// OCI platform of a container target, before its container exists.
pub fn session_image_platform(
    template: &mj_core::config::TargetTemplate,
    executor: &impl CommandExecutor,
) -> Result<String> {
    let (host, container) = template
        .image_host()
        .context("image operation requires a container target")?;
    let architecture = if let Some(platform) = &container.platform {
        platform
            .split('/')
            .find_map(|part| normalize_architecture(part).ok())
            .context("unsupported container platform")?
    } else if matches!(
        host,
        ImageHost::AppleContainer | ImageHost::SshAppleContainer(_)
    ) {
        "aarch64"
    } else {
        // The engine owns its native architecture, including Docker Desktop
        // on a Windows daemon host where uname is not available.
        let args = match host.engine() {
            "podman" => vec![
                "podman".into(),
                "info".into(),
                "--format".into(),
                "{{.Host.Arch}}".into(),
            ],
            "docker" => vec![
                "docker".into(),
                "info".into(),
                "--format".into(),
                "{{.Architecture}}".into(),
            ],
            _ => vec!["uname".into(), "-sm".into()], // Nitro hosts run Linux.
        };
        let output = crate::command_checks::execute_checked(
            executor,
            host.command(args, "detect image platform".into()),
        )?;
        let output = std::str::from_utf8(&output.stdout)?;
        if matches!(host, ImageHost::SshNitro(_)) {
            TargetPlatform::parse(output)?.architecture
        } else {
            normalize_architecture(output.trim())?
        }
    };
    Ok(format!(
        "linux/{}",
        match architecture {
            "x86_64" => "amd64",
            "aarch64" => "arm64",
            _ => unreachable!(),
        }
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn detects_supported_platforms_and_rejects_unknown_responses() {
        for (text, os, architecture) in [
            ("Darwin arm64\n", TargetOs::Darwin, "aarch64"),
            ("Darwin x86_64\n", TargetOs::Darwin, "x86_64"),
            ("Linux aarch64\n", TargetOs::Linux, "aarch64"),
            ("Linux x86_64\n", TargetOs::Linux, "x86_64"),
            ("Windows AMD64", TargetOs::Windows, "x86_64"),
            ("Windows ARM64\r\n", TargetOs::Windows, "aarch64"),
        ] {
            assert_eq!(
                TargetPlatform::parse(text).unwrap(),
                TargetPlatform { os, architecture }
            );
        }
        for text in [
            "FreeBSD arm64",
            "Linux riscv64",
            "Darwin",
            "",
            "Linux x86_64 junk",
        ] {
            assert!(TargetPlatform::parse(text).is_err(), "{text}");
        }
    }

    /// A host that answers the way `cmd.exe` does: `uname` is not a command,
    /// and PowerShell reports the processor architecture Windows names.
    struct WindowsHost {
        commands: std::cell::RefCell<Vec<String>>,
    }

    impl CommandExecutor for WindowsHost {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            false
        }

        fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &CommandSpec,
            _input: &mut (dyn std::io::Read + Send),
        ) -> Result<CommandOutput> {
            self.execute(command)
        }

        fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
            let line = command.args.last().cloned().unwrap_or_default();
            self.commands.borrow_mut().push(line.clone());
            Ok(if line.starts_with("powershell.exe ") {
                CommandOutput {
                    status: 0,
                    stdout: b"Windows AMD64".to_vec(),
                    stderr: Vec::new(),
                }
            } else {
                CommandOutput {
                    status: 1,
                    stdout: Vec::new(),
                    stderr: b"'uname' is not recognized as an internal or external command"
                        .to_vec(),
                }
            })
        }
    }

    #[test]
    fn a_windows_host_is_probed_in_powershell_and_a_posix_setting_for_one_names_the_fix() {
        let host = WindowsHost {
            commands: Default::default(),
        };
        let mut ssh = SshTarget {
            destination: "dev@win.test".into(),
            ssh_args: Vec::new(),
            os: SshHostOs::Windows,
        };
        assert_eq!(
            probe_ssh_platform(&host, &ssh).unwrap(),
            TargetPlatform {
                os: TargetOs::Windows,
                architecture: "x86_64"
            }
        );
        assert!(host.commands.borrow()[0].starts_with("powershell.exe "));

        // Configured as POSIX, `uname` fails once, PowerShell answers once.
        host.commands.borrow_mut().clear();
        ssh.os = SshHostOs::Posix;
        let error = probe_ssh_platform(&host, &ssh).unwrap_err().to_string();
        assert!(
            error.contains("os = \"windows\"") && error.contains("config.toml"),
            "{error}"
        );
        assert_eq!(host.commands.borrow().len(), 2);
    }
}
