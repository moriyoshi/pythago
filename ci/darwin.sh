#!/usr/bin/env bash
# darwin tier for one variant (gil: CPython 3.13, ft: 3.14t, gil315: 3.15, ft315: 3.15t),
# run from any host: for each architecture, sync the tree to a macOS host over ssh and run
# ci/darwin-host.sh there, which generates a darwin test image and runs py's,
# py/internal/extshim's, aio's, asgi's and wsgi's tests natively (py's and asgi's again with
# the fusion on).
# glue checks the darwin glue objects in glue/prebuilt on the arm64 host (LLVM publishes
# macOS builds for arm64 only); glue-update rebuilds them there and copies them back.
# GitHub Actions runs the same tiers on its macOS runners without ssh (ci/darwin-gha.sh).
#
#   PYTHAGO_DARWIN_ARM64_HOST  ssh host for darwin/arm64 (no default)
#   PYTHAGO_DARWIN_AMD64_HOST  ssh host for darwin/amd64 (no default)
#   PYTHAGO_DARWIN_DIR         directory on the hosts (default: pythago-work, under $HOME)
#   PYTHAGO_DARWIN_BAO         bao executable on the hosts, passed as PYTHAGO_BAO (default:
#                              the bao built into pythago-dist)
#
#   ci/darwin.sh gil|ft|gil315|ft315 [arm64] [amd64]
#   ci/darwin.sh glue|glue-update
#
# Without architectures, a variant runs on each architecture whose host is set. An
# architecture named, or glue's arm64, without its host set is an error.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
variant=${1:?usage: ci/darwin.sh gil|ft|gil315|ft315|glue|glue-update [arm64] [amd64]}
shift
arches=("$@")
case $variant in
  glue|glue-update) arches=(arm64) ;;
  *)
    if [ ${#arches[@]} -eq 0 ]; then
      [ -z "${PYTHAGO_DARWIN_ARM64_HOST:-}" ] || arches+=(arm64)
      [ -z "${PYTHAGO_DARWIN_AMD64_HOST:-}" ] || arches+=(amd64)
      [ ${#arches[@]} -gt 0 ] || { echo "set PYTHAGO_DARWIN_ARM64_HOST or PYTHAGO_DARWIN_AMD64_HOST (ssh hosts of the Macs)" >&2; exit 1; }
    fi ;;
esac
dir=${PYTHAGO_DARWIN_DIR:-pythago-work}

for arch in "${arches[@]}"; do
  case $arch in
    arm64) host=${PYTHAGO_DARWIN_ARM64_HOST:?set PYTHAGO_DARWIN_ARM64_HOST (ssh host of the arm64 Mac)} ;;
    amd64) host=${PYTHAGO_DARWIN_AMD64_HOST:?set PYTHAGO_DARWIN_AMD64_HOST (ssh host of the Intel Mac)} ;;
    *) echo "unknown architecture $arch" >&2; exit 1 ;;
  esac
  printf '== darwin/%s on %s: sync\n' "$arch" "$host" >&2
  # The host keeps its own .work (test image) and caches; the tree is otherwise mirrored.
  rsync -a --delete --exclude .git --exclude /.work --exclude /.agents-workspace \
    --exclude /examples/hello/pydist "$ROOT/" "$host:$dir/src/"
  ssh -o BatchMode=yes "$host" "${PYTHAGO_DARWIN_BAO:+PYTHAGO_BAO=$PYTHAGO_DARWIN_BAO }bash $dir/src/ci/darwin-host.sh $variant $arch"
  if [ "$variant" = glue-update ]; then
    rsync -a --include '*-darwin_*.o' --include SHA256SUMS --exclude '*' "$host:$dir/ci/glue/" "$ROOT/glue/prebuilt/"
    printf '== glue/prebuilt: darwin objects and SHA256SUMS updated from %s\n' "$host" >&2
    exit 0
  fi
done
printf '== darwin tier (%s) passed: %s\n' "$variant" "${arches[*]}" >&2
