use super::*;
use mj_core::targets::SshTrafficClass;

/// Reuse the same Git configuration resolver on a remote bare host.
pub struct RemoteGitExecutor<'a, E> {
    pub executor: &'a E,
    pub ssh: SshTarget,
}

/// A Git command on a Windows host. `cmd.exe` expands `%` even inside double
/// quotes (Git formats such as `--format=%(objectname)` contain it) and cannot
/// carry a `"`, so a command with either, or an environment override, runs
/// through PowerShell, which starts Git with the arguments as written; every
/// other command runs directly. Both leave Git's stdout bytes unchanged.
fn windows_git_command(ssh: &SshTarget, command: &CommandSpec) -> CommandSpec {
    let mut argv = vec![command.program.clone()];
    argv.extend(command.args.iter().cloned());
    if command.env.is_empty() && !argv.iter().any(|argument| argument.contains(['%', '"'])) {
        return ssh_windows_direct_command(SshTrafficClass::Control, ssh, &argv);
    }
    let script = (|| -> Result<String> {
        let mut script = String::new();
        for (name, value) in &command.env {
            validate_inherited_environment_name(name)?;
            script.push_str(&format!("$env:{name} = {}; ", powershell_literal(value)?));
        }
        script.push_str(&powershell_native_call(&command.program, &command.args)?);
        Ok(script)
    })();
    ssh_windows_powershell_command(SshTrafficClass::Control, ssh, script)
}

impl<E: CommandExecutor> RemoteGitExecutor<'_, E> {
    fn remote(&self, command: &CommandSpec) -> CommandSpec {
        if self.ssh.os.is_windows() {
            let remote = windows_git_command(&self.ssh, command).purpose(&command.purpose);
            return if command.is_shutdown_only() {
                remote.shutdown_only()
            } else {
                remote
            };
        }
        let mut arguments = vec!["env".to_owned()];
        arguments.extend(
            command
                .env
                .iter()
                .map(|(key, value)| format!("{key}={value}")),
        );
        arguments.push(command.program.clone());
        arguments.extend(command.args.clone());
        let remote =
            ssh_command(SshTrafficClass::Control, &self.ssh, arguments).purpose(&command.purpose);
        if command.is_shutdown_only() {
            remote.shutdown_only()
        } else {
            remote
        }
    }
}

impl<E: CommandExecutor> CommandExecutor for RemoteGitExecutor<'_, E> {
    fn execute_to_file(
        &self,
        command: &CommandSpec,
        output: &std::fs::File,
    ) -> Result<CommandOutput> {
        self.executor.execute_to_file(&self.remote(command), output)
    }

    fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
        self.executor.pause_deadline()
    }

    fn cancellation_requested_without_deadline(&self) -> bool {
        self.executor.cancellation_requested_without_deadline()
    }

    fn execute(&self, command: &CommandSpec) -> Result<CommandOutput> {
        self.executor.execute(&self.remote(command))
    }

    fn execute_without_deadline(&self, command: &CommandSpec) -> Result<CommandOutput> {
        self.executor
            .execute_without_deadline(&self.remote(command))
    }

    fn execute_with_stdin_without_deadline(
        &self,
        command: &CommandSpec,
        input: &mut (dyn std::io::Read + Send),
    ) -> Result<CommandOutput> {
        // Like `execute_with_stdin`, streamed input is not supported here.
        self.execute_with_stdin(command, input)
    }

    fn cancellation_requested(&self) -> bool {
        self.executor.cancellation_requested()
    }

    fn shutdown_interrupted(&self) -> bool {
        self.executor.shutdown_interrupted()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use mj_core::targets::decode_powershell_command;

    fn windows_host() -> SshTarget {
        SshTarget {
            destination: "dev@win.test".into(),
            ssh_args: Vec::new(),
            os: SshHostOs::Windows,
        }
    }

    // `cmd.exe` expands `%NAME%` even inside double quotes, and Git formats
    // such as `--format=%(objectname)` contain `%`; PowerShell's single quotes
    // are literal.
    #[test]
    fn git_on_a_windows_host_runs_directly_unless_cmd_would_expand_or_an_environment_is_set() {
        let ssh = windows_host();
        let git = |args: &[&str]| CommandSpec::new("git", args.iter().copied());
        let direct = windows_git_command(&ssh, &git(&["-C", r"C:\work\repo", "status"]));
        assert_eq!(
            direct.args.last().unwrap(),
            r#""git" "-C" "C:\work\repo" "status""#
        );

        let format = windows_git_command(
            &ssh,
            &git(&[
                "for-each-ref",
                "--format=%(objectname)",
                "refs/remotes/origin",
            ]),
        );
        let script = decode_powershell_command(format.args.last().unwrap()).unwrap();
        assert!(script.contains("$__psi.FileName = 'git'"), "{script}");
        assert!(
            script.contains(
                r#"$__psi.Arguments = '"for-each-ref" "--format=%(objectname)" "refs/remotes/origin"'"#
            ),
            "{script}"
        );

        let mut with_env = git(&["config", "--list"]);
        with_env
            .env
            .insert("GIT_CONFIG_NOSYSTEM".into(), "1".into());
        let script =
            decode_powershell_command(windows_git_command(&ssh, &with_env).args.last().unwrap())
                .unwrap();
        assert!(script.contains("$env:GIT_CONFIG_NOSYSTEM = '1'; $__psi = New-Object"));
        assert!(script.contains(r#"$__psi.Arguments = '"config" "--list"'"#));

        // A trailing `\`, an empty argument and a `"` are what `cmd.exe` cannot
        // carry or PowerShell's own call would mangle: they are started with
        // `ProcessStartInfo`, quoted as the runtime reads them, and run.
        let odd = windows_git_command(&ssh, &git(&["log", r"C:\work\repo\", "", r#"a"b"#]));
        assert!(odd.refuse_unsupported_host(SshHostOs::Windows).is_ok());
        let script = decode_powershell_command(odd.args.last().unwrap()).unwrap();
        assert!(
            script.contains(r#"$__psi.Arguments = '"log" "C:\work\repo\\" "" "a\"b"'"#),
            "{script}"
        );
        // A trailing `\` is doubled on the direct route too, and a drive root keeps its `\`.
        let root = windows_git_command(&ssh, &git(&["-C", r"C:\", "status"]));
        assert_eq!(root.args.last().unwrap(), r#""git" "-C" "C:\\" "status""#);
    }
}
