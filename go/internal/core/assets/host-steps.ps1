# Mjolnir's host steps on a Windows computer: the form, for Windows PowerShell
# 5.1, of the sh scripts that drive a container engine elsewhere. The command
# that starts it passes the steps as JSON in MJ_HOST_STEPS, each an op and its
# data (core.HostStep); they run in order, and the first failure ends the
# process with that status. No value in a step is ever parsed as script.

$ErrorActionPreference = 'Stop'
$MjUtf8 = New-Object System.Text.UTF8Encoding($false)

# Text goes out as UTF-8 bytes, whatever the console's code page is.
function Write-MjStream([IO.Stream]$Stream, [string]$Text) {
    $bytes = $MjUtf8.GetBytes($Text)
    $Stream.Write($bytes, 0, $bytes.Length)
    $Stream.Flush()
}
function Write-MjError([string]$Text) { Write-MjStream ([Console]::OpenStandardError()) ($Text + "`n") }

# Stop-MjStep fails the step with a status, after any rollback around it.
function Stop-MjStep([int]$Status, [string]$Message) {
    $failure = New-Object System.Exception([string]$Message)
    $failure.Data['status'] = $Status
    throw $failure
}

# One line of standard input, leaving the rest for the programs started later.
function Read-MjLine {
    $stream = [Console]::OpenStandardInput()
    $buffer = New-Object IO.MemoryStream
    while ($true) {
        $next = $stream.ReadByte()
        if ($next -lt 0) { if ($buffer.Length -eq 0) { return $null }; break }
        if ($next -eq 10) { break }
        $buffer.WriteByte([byte]$next)
    }
    return $MjUtf8.GetString($buffer.ToArray())
}

# One argument of a command line, quoted as the C runtime reads it back.
# PowerShell 5.1's own quoting loses empty arguments and embedded quotes.
function ConvertTo-MjArgument([string]$Value) {
    if ($Value.Length -gt 0 -and $Value -notmatch '[\s"]') { return $Value }
    $quoted = [regex]::Replace($Value, '(\\*)"', '$1$1\"')
    $quoted = [regex]::Replace($quoted, '(\\+)$', '$1$1')
    return '"' + $quoted + '"'
}

# Invoke-MjProgram runs a program and sets $script:MjStatus. Its standard
# output goes to ours ('inherit'), is returned without its final newlines
# ('capture'), or is dropped ('discard'); -Quiet drops standard error too.
function Invoke-MjProgram([string[]]$Command, [string]$Output = 'inherit', [switch]$Quiet) {
    $program = $Command[0]
    if (-not [IO.Path]::IsPathRooted($program)) {
        $found = Get-Command -CommandType Application -Name $program -ErrorAction SilentlyContinue | Select-Object -First 1
        if (-not $found) { Stop-MjStep 127 "${program}: command not found" }
        $program = $found.Source
    }
    $info = New-Object System.Diagnostics.ProcessStartInfo
    $info.FileName = $program
    $info.Arguments = [string]::Join(' ', @($Command | Select-Object -Skip 1 | ForEach-Object { ConvertTo-MjArgument $_ }))
    $info.UseShellExecute = $false
    if ($Output -ne 'inherit') {
        $info.RedirectStandardOutput = $true
        $info.StandardOutputEncoding = $MjUtf8
    }
    if ($Quiet) { $info.RedirectStandardError = $true }
    $process = [System.Diagnostics.Process]::Start($info)
    $errors = $null
    if ($Quiet) { $errors = $process.StandardError.ReadToEndAsync() }
    $captured = ''
    if ($Output -ne 'inherit') { $captured = $process.StandardOutput.ReadToEnd() }
    $process.WaitForExit()
    if ($errors) { $null = $errors.Result }
    $script:MjStatus = $process.ExitCode
    if ($Output -eq 'capture') { return $captured.TrimEnd([char[]]"`r`n") }
}

# Invoke-MjChecked runs a program whose failure fails the step; the program
# has already said why.
function Invoke-MjChecked([string[]]$Command, [string]$Output = 'inherit') {
    Invoke-MjProgram $Command $Output
    if ($script:MjStatus -ne 0) { Stop-MjStep $script:MjStatus '' }
}

$MjIdentityLabels = '{{index .Labels "dev.mj.managed"}}|{{index .Labels "dev.mj.session"}}'
$MjContainerIdentity = '{{index .Config.Labels "dev.mj.managed"}}|{{index .Config.Labels "dev.mj.session"}}'

# Test-MjResource is 'present', 'absent' or 'unknown', from one successful
# listing: the listing's own status proves the engine could answer.
function Test-MjResource([string]$Kind, [string]$Name) {
    if (-not $Name) { return 'unknown' }
    if ($Kind -eq 'container') {
        $listing = Invoke-MjProgram @('podman', 'container', 'ls', '--all', '--no-trunc', '--format', '{{.ID}} {{.Names}}') capture
    } else {
        $listing = Invoke-MjProgram @('podman', 'volume', 'ls', '--format', '{{.Name}}') capture
    }
    if ($script:MjStatus -ne 0) { return 'unknown' }
    foreach ($line in ([string]$listing -split "`n")) {
        $fields = @($line.Replace(',', ' ').Split([char[]]" `t`r", [StringSplitOptions]::RemoveEmptyEntries))
        if ($fields.Count -eq 0) { continue }
        # A container is named by its name or by a prefix of its ID.
        if ($Kind -eq 'container' -and $fields[0].StartsWith($Name, [StringComparison]::Ordinal)) { return 'present' }
        if ($fields -ccontains $Name) { return 'present' }
    }
    return 'absent'
}

# Assert-MjOwnContainer is whether the container exists and is this session's;
# it fails on one that is someone else's.
function Assert-MjOwnContainer([string]$Container, [string]$Session) {
    switch (Test-MjResource 'container' $Container) {
        'present' { }
        'absent' { return $false }
        default { Stop-MjStep 1 'could not determine whether the Podman session container exists' }
    }
    $identity = Invoke-MjProgram @('podman', 'container', 'inspect', '--format', $MjContainerIdentity, $Container) capture
    if ($script:MjStatus -ne 0) { Stop-MjStep $script:MjStatus '' }
    if ($identity -cne "true|$Session") {
        Stop-MjStep 2 'refusing to operate on a Podman container Mjolnir does not own for this session'
    }
    return $true
}

function Remove-MjOwnedVolume([string]$Volume, [string]$Session, [string]$What) {
    switch (Test-MjResource 'volume' $Volume) {
        'present' { }
        'absent' { return }
        default { Stop-MjStep 1 "could not determine whether the $What exists" }
    }
    $identity = Invoke-MjProgram @('podman', 'volume', 'inspect', '--format', $MjIdentityLabels, $Volume) capture
    if ($script:MjStatus -ne 0) { Stop-MjStep 1 '' }
    if ($identity -cne "true|$Session") { Stop-MjStep 2 "refusing to remove foreign $What $Volume" }
    Invoke-MjChecked @('podman', 'volume', 'rm', '--force', $Volume) discard
}

function Initialize-MjTemporaryVolume([string]$Volume, [string]$Session) {
    if (-not $Volume) { return }
    $identity = Invoke-MjProgram @('podman', 'volume', 'inspect', '--format', $MjIdentityLabels, $Volume) capture -Quiet
    if ($script:MjStatus -ne 0) {
        Invoke-MjChecked @('podman', 'volume', 'create', '--driver', 'local', '--label', 'dev.mj.managed=true', '--label', "dev.mj.session=$Session", $Volume) discard
        # Another process may have created the name between the two commands;
        # the engine then succeeds without applying these labels.
        $identity = Invoke-MjProgram @('podman', 'volume', 'inspect', '--format', $MjIdentityLabels, $Volume) capture
        if ($script:MjStatus -ne 0) { Stop-MjStep $script:MjStatus '' }
    }
    if ($identity -cne "true|$Session") { Stop-MjStep 1 "refusing foreign podman temporary volume $Volume" }
}

function Initialize-MjWorkspaceVolume([string]$Volume, [string]$Session) {
    $identity = Invoke-MjProgram @('podman', 'volume', 'inspect', '--format', $MjIdentityLabels, $Volume) capture -Quiet
    if ($script:MjStatus -eq 0) {
        if ($identity -cne "true|$Session") { Stop-MjStep 1 "refusing foreign Podman volume $Volume" }
        return
    }
    Invoke-MjChecked @('podman', 'volume', 'create', '--label', 'dev.mj.managed=true', '--label', "dev.mj.session=$Session", $Volume) discard
    $identity = Invoke-MjProgram @('podman', 'volume', 'inspect', '--format', $MjIdentityLabels, $Volume) capture
    if ($script:MjStatus -ne 0) { Stop-MjStep $script:MjStatus '' }
    if ($identity -cne "true|$Session") { Stop-MjStep 1 "Podman volume $Volume does not carry the expected Mjolnir identity" }
}

# Get-MjHelperState asks a host workspace helper about a resource.
function Get-MjHelperState([string[]]$Helper, [string]$Resource) {
    $state = Invoke-MjProgram ($Helper + @('status', $Resource)) capture
    if ($script:MjStatus -ne 0) { Stop-MjStep $script:MjStatus '' }
    return $state
}

# Undo-MjLaunch removes what a failed launch created: the container, then the
# storage it owned. It reports what it could not remove and never fails.
function Undo-MjLaunch($Step) {
    $session = [string]$Step.session
    $container = [string]$Step.container
    try {
        $identity = Invoke-MjProgram @('podman', 'container', 'inspect', '--format', $MjContainerIdentity, $container) capture -Quiet
        if ($script:MjStatus -eq 0) {
            if ($identity -cne "true|$session") { Stop-MjStep 1 "refusing to remove foreign podman container $container" }
            Invoke-MjChecked @('podman', 'rm', '--force', $container) discard
        } else {
            Invoke-MjChecked @('podman', 'info') discard
        }
    } catch {
        if ($_.Exception.Message) { Write-MjError $_.Exception.Message }
        Write-MjError "Podman container cleanup failed; retained storage for session $session"
        return
    }
    try {
        $temporary = [string]$Step.temporaryVolume
        if ($temporary) {
            $identity = Invoke-MjProgram @('podman', 'volume', 'inspect', '--format', $MjIdentityLabels, $temporary) capture -Quiet
            if ($script:MjStatus -eq 0) {
                if ($identity -cne "true|$session") { Stop-MjStep 1 "refusing to remove foreign podman temporary volume $temporary" }
                Invoke-MjChecked @('podman', 'volume', 'rm', '--force', $temporary) discard
            } else {
                Invoke-MjChecked @('podman', 'info') discard
            }
        }
    } catch {
        if ($_.Exception.Message) { Write-MjError $_.Exception.Message }
        Write-MjError "Podman temporary storage cleanup failed for session $session"
    }
    try {
        if ($Step.helper) {
            Invoke-MjChecked (@($Step.helper) + @('destroy', [string]$Step.resource)) discard
        } elseif ($Step.volume) {
            $identity = Invoke-MjProgram @('podman', 'volume', 'inspect', '--format', $MjIdentityLabels, [string]$Step.volume) capture -Quiet
            if ($script:MjStatus -eq 0 -and $identity -ceq "true|$session") {
                Invoke-MjChecked @('podman', 'volume', 'rm', '--force', [string]$Step.volume) discard
            }
        }
    } catch {
        if ($_.Exception.Message) { Write-MjError $_.Exception.Message }
        Write-MjError "Podman workspace cleanup failed for session $session"
    }
}

function Start-MjSessionContainer($Step) {
    $session = [string]$Step.session
    $container = [string]$Step.container
    if ($Step.image) {
        # A launch that may not download its image reports an absent one, and
        # creates nothing.
        Invoke-MjProgram @('podman', 'image', 'exists', [string]$Step.image)
        if ($script:MjStatus -eq 1) { Stop-MjStep ([int]$Step.missingStatus) ([string]$Step.missingMarker) }
        if ($script:MjStatus -ne 0) { Stop-MjStep $script:MjStatus '' }
    }
    $started = $false
    try {
        Initialize-MjTemporaryVolume ([string]$Step.temporaryVolume) $session
        if ($Step.helper) {
            $helper = @($Step.helper)
            $resource = [string]$Step.resource
            $state = Get-MjHelperState $helper $resource
            if ($state -ceq 'absent') {
                Invoke-MjChecked ($helper + @('create', $resource))
            } elseif ($state -cne 'present') {
                Stop-MjStep 1 "workspace helper returned invalid status $state for $resource"
            }
            if ((Get-MjHelperState $helper $resource) -cne 'present') { Stop-MjStep 1 "workspace helper did not create $resource" }
        } elseif ($Step.volume) {
            Initialize-MjWorkspaceVolume ([string]$Step.volume) $session
        }
        Invoke-MjChecked (@('podman') + @($Step.run))
        if ($Step.temporaryVolume) {
            Invoke-MjChecked @('podman', 'exec', $container, 'sh', '-c', 'set -eu; chown 0:0 /tmp; chmod 1777 /tmp')
        }
        $started = $true
    } finally {
        if (-not $started) { Undo-MjLaunch $Step }
    }
}

# Initialize-MjContainerHome makes the configured user's HOME exist with the
# right owner; the commands run inside the Linux container.
function Initialize-MjContainerHome($Step) {
    $engine = [string]$Step.engine
    $container = [string]$Step.container
    $owner = Invoke-MjProgram @($engine, 'exec', $container, 'sh', '-c', 'printf "%s:%s" "$(id -u)" "$(id -g)"') capture
    if ($script:MjStatus -ne 0) { Stop-MjStep $script:MjStatus '' }
    # The slash keeps a HOME ending in newlines intact.
    $containerHome = Invoke-MjProgram @($engine, 'exec', $container, 'sh', '-c', 'printf "%s/" "${HOME:?container HOME is unset}"') capture
    if ($script:MjStatus -ne 0) { Stop-MjStep $script:MjStatus '' }
    if ($containerHome.EndsWith('/')) { $containerHome = $containerHome.Substring(0, $containerHome.Length - 1) }
    Invoke-MjChecked @($engine, 'exec', '--user', '0', $container, 'sh', '-c', 'set -eu; mkdir -p -- "$1"; chown -- "$2" "$1"', 'mj-home', $containerHome, $owner)
}

function Stop-MjSessionContainer($Step) {
    $container = [string]$Step.container
    if (-not (Assert-MjOwnContainer $container ([string]$Step.session))) { return }
    Invoke-MjProgram @('podman', 'stop', '--time', '0', '--ignore', $container) discard
    # A second successful listing must still show the container before it is read.
    switch (Test-MjResource 'container' $container) {
        'present' {
            $running = Invoke-MjProgram @('podman', 'container', 'inspect', '--format', '{{.State.Running}}', $container) capture
            if ($script:MjStatus -ne 0) { Stop-MjStep $script:MjStatus '' }
            if ($running -cne 'false') { Stop-MjStep 1 'Podman session container is still running' }
        }
        'absent' { }
        default { Stop-MjStep 1 'could not determine whether the Podman session container stopped' }
    }
}

function Remove-MjSessionContainer($Step) {
    $container = [string]$Step.container
    if (-not (Assert-MjOwnContainer $container ([string]$Step.session))) { return }
    Invoke-MjProgram @('podman', 'rm', '--force', '--ignore', $container) discard
    # Confirm engine health before accepting absence.
    switch (Test-MjResource 'container' $container) {
        'absent' { }
        'present' { Stop-MjStep 1 'Podman session container is still present' }
        default { Stop-MjStep 1 'could not determine whether the Podman session container was removed' }
    }
}

function Remove-MjHostWorkspace($Step) {
    $helper = @($Step.helper)
    $resource = [string]$Step.resource
    $state = Get-MjHelperState $helper $resource
    if ($state -ceq 'present') {
        Invoke-MjChecked ($helper + @('destroy', $resource))
    } elseif ($state -cne 'absent') {
        Stop-MjStep 1 "workspace helper returned invalid status $state for $resource"
    }
    if ((Get-MjHelperState $helper $resource) -cne 'absent') { Stop-MjStep 1 "workspace helper did not destroy $resource" }
}

# Confirm-MjAbsent ends with status 0 when the session's resources are all
# gone, 1 when one is present, and 2 when the engine cannot say.
function Confirm-MjAbsent($Step) {
    $check = {
        param($state)
        if ($state -eq 'present') { Stop-MjStep 1 '' }
        if ($state -ne 'absent') { Stop-MjStep 2 '' }
    }
    & $check (Test-MjResource 'container' ([string]$Step.container))
    & $check (Test-MjResource 'volume' ([string]$Step.temporaryVolume))
    if ($Step.helper) {
        $state = Invoke-MjProgram (@($Step.helper) + @('status', [string]$Step.resource)) capture
        if ($script:MjStatus -ne 0) { Stop-MjStep 2 '' }
        if ($state -ceq 'present') { Stop-MjStep 1 '' }
        if ($state -cne 'absent') { Stop-MjStep 2 '' }
    } elseif ($Step.volume) {
        & $check (Test-MjResource 'volume' ([string]$Step.volume))
    }
}

# Remove-MjTree removes a directory and what it holds, like rm -rf: read-only
# files too, paths past 260 characters, and a link itself rather than what it
# points at.
function Remove-MjTree([string]$Path) {
    if (-not $Path.StartsWith('\\?\')) {
        $Path = [IO.Path]::GetFullPath($Path)
        if ($Path.StartsWith('\\')) { $Path = '\\?\UNC\' + $Path.Substring(2) } else { $Path = '\\?\' + $Path }
    }
    if (-not [IO.Directory]::Exists($Path)) { return }
    foreach ($entry in [IO.Directory]::GetFileSystemEntries($Path)) {
        $attributes = [IO.File]::GetAttributes($entry)
        if (($attributes -band [IO.FileAttributes]::Directory) -and -not ($attributes -band [IO.FileAttributes]::ReparsePoint)) {
            Remove-MjTree $entry
            continue
        }
        if ($attributes -band [IO.FileAttributes]::Directory) { [IO.Directory]::Delete($entry); continue }
        [IO.File]::SetAttributes($entry, [IO.FileAttributes]::Normal)
        [IO.File]::Delete($entry)
    }
    [IO.Directory]::Delete($Path)
}

function Invoke-MjStep([string]$Op, $Step) {
    switch -CaseSensitive ($Op) {
        'launch' { Start-MjSessionContainer $Step }
        'init-home' { Initialize-MjContainerHome $Step }
        'exists' {
            switch (Test-MjResource 'container' ([string]$Step.container)) {
                'present' { }
                'absent' { Stop-MjStep 1 '' }
                default { Stop-MjStep 125 '' }
            }
        }
        'stop' { Stop-MjSessionContainer $Step }
        'remove-container' { Remove-MjSessionContainer $Step }
        'remove-volume' { Remove-MjOwnedVolume ([string]$Step.volume) ([string]$Step.session) ([string]$Step.what) }
        'remove-host-workspace' { Remove-MjHostWorkspace $Step }
        'remove-tree' { Remove-MjTree ([string]$Step.path) }
        'confirm-absent' { Confirm-MjAbsent $Step }
        'require-directory' { if (-not [IO.Directory]::Exists([string]$Step.path)) { Stop-MjStep 1 '' } }
        'read-secrets' {
            foreach ($name in @($Step.names)) {
                $value = Read-MjLine
                if ($null -eq $value) { Stop-MjStep 1 '' }
                [Environment]::SetEnvironmentVariable($name, $value)
            }
        }
        'exec' { Invoke-MjChecked @($Step.run) }
        default { Stop-MjStep 2 "unknown host step $Op" }
    }
}

try {
    $steps = (ConvertFrom-Json $env:MJ_HOST_STEPS).steps
    Remove-Item Env:MJ_HOST_STEPS
    foreach ($step in $steps) { Invoke-MjStep $step.op $step.args }
} catch {
    $status = $_.Exception.Data['status']
    if ($null -eq $status) { $status = 1 }
    if ($_.Exception.Message) { Write-MjError $_.Exception.Message }
    exit $status
}
exit 0
