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
$run = '^(' + ($selected -join '|') + ')$'
$runArgs = @('test') + $testArgs + @('-run', $run, $package)
go @runArgs
exit $LASTEXITCODE
