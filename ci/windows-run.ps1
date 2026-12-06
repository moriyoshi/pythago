# Runs the Windows test binaries that ci/windows-build.sh made, on Windows: the py, aio,
# asgi (inline and with Options.LoopThread), wsgi, workers, asgiserve and wsgiserve
# (internal/tools) tests, py's, aio's and asgi's with the binary wheels in DIR\run\wheels;
# with -Fusion, py's and asgi's (both loop modes) again with the fusion on
# (PYTHAGO_TEST_FUSION=1), as ci/windows-wine.sh does. PowerShell, so that it also runs
# in a Windows Server Core container, which has no bash.
#
#   powershell -File ci/windows-run.ps1 DIR\run [-Fusion]
param([Parameter(Mandatory = $true)][string]$Run, [switch]$Fusion)
$ErrorActionPreference = "Stop"
# py's, aio's and asgi's tests load the binary wheels ci/windows-build.sh put in DIR\run\wheels
# (internal/testwheels). Without them those tests would skip, so a missing directory fails.
$wheels = Join-Path (Resolve-Path $Run) "wheels"
if (-not (Test-Path (Join-Path $wheels "*.whl"))) {
    Write-Host "== no wheels in $wheels (ci/windows-build.sh puts them there)"
    exit 1
}
$env:PYTHAGO_TEST_WHEELS = $wheels
$failed = @()
$runs = @("py", "aio", "asgi", "asgi:1", "wsgi", "workers", "asgiserve", "wsgiserve")
# +f: with the fusion on (py.Config.FusedBytes).
if ($Fusion) { $runs += @("py+f", "asgi+f", "asgi:1+f") }
foreach ($t in $runs) {
    $name, $f = $t.Split("+")
    $pkg, $loop = $name.Split(":")
    if (-not $loop) { $loop = "0" }
    $env:PYTHAGO_ASGI_LOOP_THREAD = $loop
    $env:PYTHAGO_TEST_FUSION = $(if ($f -eq "f") { "1" } else { "0" })
    Write-Host "== $pkg tests$(if ($loop -eq '1') { ', loop thread (Options.LoopThread)' })$(if ($f -eq 'f') { ', fusion on' })"
    Push-Location $Run
    try {
        # One token: PowerShell splits a bare -test.timeout at the dot ("flag provided but
        # not defined: -test").
        & ".\$pkg.test.exe" "-test.timeout=15m"
        if ($LASTEXITCODE -ne 0) { $failed += $t }
    } finally {
        Pop-Location
    }
}
if ($failed.Count -gt 0) {
    Write-Host "== failed: $($failed -join ', ')"
    exit 1
}
Write-Host "== windows tests passed"
