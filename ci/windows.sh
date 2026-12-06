#!/usr/bin/env bash
# Native Windows tier for one variant (gil: CPython 3.13, ft: 3.14t, gil315: 3.15, ft315:
# 3.15t), run from Linux: build the windows/amd64 test binaries in
# $CACHE/windows-native-<variant> (ci/windows-build.sh, with the prebuilt glue, as users
# get it), copy them to a Windows host over ssh and run ci/windows-run.ps1 there with
# -Fusion: the py, aio, asgi (inline and loop thread), wsgi, workers, asgiserve and
# wsgiserve (internal/tools) tests natively, and py's and asgi's again with the fusion
# on. The host needs OpenSSH,
# PowerShell and tar.exe (Windows 10 1803 and later), not Go: the binaries embed their
# image. Its default ssh shell may be PowerShell or cmd.
#
#   PYTHAGO_WINDOWS_AMD64_HOST  ssh host for windows/amd64 (required)
#   PYTHAGO_WINDOWS_DIR         directory on the host, under its home (default:
#                               pythago-work); each run replaces DIR\<variant>
#
#   ci/windows.sh gil|ft|gil315|ft315
. "$(dirname "$0")/lib.sh"
variant=${1:?usage: ci/windows.sh gil|ft|gil315|ft315}
case $variant in gil|ft|gil315|ft315) ;; *) echo "usage: ci/windows.sh gil|ft|gil315|ft315" >&2; exit 2 ;; esac
arch=amd64
host=${PYTHAGO_WINDOWS_AMD64_HOST:?set PYTHAGO_WINDOWS_AMD64_HOST to the ssh host for windows/amd64}
remote=${PYTHAGO_WINDOWS_DIR:-pythago-work}/$variant
dir=$CACHE/windows-native-$variant

"$ROOT/ci/windows-build.sh" "$variant" "$arch" "$dir"
cp "$ROOT/ci/windows-run.ps1" "$dir/windows-run.ps1"
log "copy to $host:$remote"
# One gzipped tarball: the binaries are about 230 MB and compress to about 40%.
tar -C "$dir" -czf "$dir/run.tgz" run windows-run.ps1
# Runs a PowerShell script on the host. -EncodedCommand (UTF-16LE, base64) passes it
# through the host's default ssh shell, cmd or PowerShell, without either quoting it.
# Progress records and errors come back as text, not CLIXML.
rsh() {
  local s="\$ProgressPreference = 'SilentlyContinue'
$1"
  ssh -o BatchMode=yes "$host" "pwsh -NoProfile -NonInteractive -OutputFormat Text -EncodedCommand $(printf '%s' "$s" | iconv -t UTF-16LE | base64 -w0)"
}
rsh "\$ErrorActionPreference = 'Stop'
if (Test-Path '$remote') { Remove-Item -Recurse -Force '$remote' }
New-Item -ItemType Directory -Force '$remote' | Out-Null"
scp -q "$dir/run.tgz" "$host:$remote/run.tgz"
rsh "\$ErrorActionPreference = 'Stop'
tar -xzf '$remote/run.tgz' -C '$remote'
if (\$LASTEXITCODE -ne 0) { exit 1 }
Remove-Item '$remote/run.tgz'"
log "windows/$arch tests on $host, $variant"
rsh "Set-Location '$remote'
& ./windows-run.ps1 -Run run -Fusion
exit \$LASTEXITCODE"
log "windows tier ($variant) passed: $arch on $host"
