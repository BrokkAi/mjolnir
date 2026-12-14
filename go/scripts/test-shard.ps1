# Runs one shard of a package's tests (the PowerShell port of test-shard.sh).
#
# usage: scripts/test-shard.ps1 SHARD SHARDS PACKAGE [go test flags...]
$ErrorActionPreference = 'Stop'
if ($args.Count -lt 3) {
    [Console]::Error.WriteLine('usage: test-shard.ps1 SHARD SHARDS PACKAGE [go test flags...]')
    exit 2
}
$shard = [int]$args[0]
$shards = [int]$args[1]
$package = $args[2]
$testArgs = @()
if ($args.Count -gt 3) { $testArgs = @($args[3..($args.Count - 1)]) }
$listArgs = @('test')
foreach ($arg in $testArgs) { if ($arg -ne '-json') { $listArgs += $arg } }
$listArgs += @('-list', '^(Test|Example)', $package)
$names = @(go @listArgs | Where-Object { $_ -match '^(Test|Example)' } | Sort-Object)
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
$selected = @(for ($i = 0; $i -lt $names.Count; $i++) {
    if ($i % $shards -eq $shard) { $names[$i] }
})
if ($selected.Count -eq 0) {
    [Console]::Error.WriteLine("shard $shard of $shards has no tests in $package")
    exit 1
}
# Windows limits a process command line to 32767 characters, so a shard whose
# names make a longer -run expression is split across go test invocations.
$runs = @()
$chunk = @()
$chars = 0
foreach ($name in $selected) {
    if ($chunk.Count -gt 0 -and $chars + $name.Length + 1 -gt 24000) {
        $runs += '^(' + ($chunk -join '|') + ')$'
        $chunk = @()
        $chars = 0
    }
    $chunk += $name
    $chars += $name.Length + 1
}
$runs += '^(' + ($chunk -join '|') + ')$'
$status = 0
foreach ($run in $runs) {
    $runArgs = @('test') + $testArgs + @('-run', $run, $package)
    go @runArgs
    if ($LASTEXITCODE -ne 0) { $status = $LASTEXITCODE }
}
exit $status
