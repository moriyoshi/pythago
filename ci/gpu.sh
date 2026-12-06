#!/usr/bin/env bash
# GPU tier (needs an NVIDIA GPU): torch and Triton, and vLLM and SGLang on the GIL build, in
# environments provisioned by pythago-env. Each check runs twice, under pythago
# (internal/tools/pyrun, embedded stdlib, Config.Environment) and with the environment's
# stock Python as the control, so failures caused by packages or the machine are told apart
# from pythago's. Every run gets a new, empty HOME and TMPDIR (and the JIT cache variables
# pointing into them), so Triton, inductor, vLLM and FlashInfer compile under the
# interpreter being checked instead of loading what an earlier run built; the Hugging Face
# cache stays shared.
#
#   ci/gpu.sh gil|ft
#
#   PYTHAGO_GPU_VLLM    set to 0 to skip vLLM checks (default: 1)
#   PYTHAGO_GPU_SGLANG  set to 0 to skip SGLang checks (default: 1). Provisioning builds
#                       outlines_core from source where it has no wheel (cp313 aarch64),
#                       which needs Rust: ~/.cargo/bin is put on PATH when it exists.
#   PYTHAGO_GPU_WHEELS  space-separated wheel directories for offline installs (pip --no-index
#                       --find-links); default: the PyTorch and PyPI indexes
#
# Logs: $CACHE/gpu-<check>.{pythago,stock}.log. A failed run's HOME and TMPDIR stay in
# $CACHE/gpu-run/<check>.{pythago,stock} until the next run of that check; a passing run's
# are removed (up to 270 MB each, mostly the CUDA driver's PTX cache in ~/.nv).
#
# Exit status 1 if a check fails under pythago while its control passes, or a
# pythago-only check fails, or an SGLang environment cannot be provisioned.
. "$(dirname "$0")/lib.sh"
variant=${1:?usage: ci/gpu.sh gil|ft}
nvidia-smi -L >/dev/null 2>&1 || { echo "no NVIDIA GPU" >&2; exit 1; }
case $variant in
  gil) envflags=(-python 3.13) ;;
  ft) envflags=(-python 3.14 -freethreaded) ;;
esac
gen_image "$variant" "$HOST_ARCH"
cd "$ROOT"
go build -o "$CACHE/bin/pyrun-$variant" ./internal/tools/pyrun
go build -o "$CACHE/bin/pythago-env" ./cmd/pythago-env
pyrun=$CACHE/bin/pyrun-$variant
hf_home=${HF_HOME:-${XDG_CACHE_HOME:-$HOME/.cache}/huggingface}

# provision NAME PIP-REQUIREMENTS... -- ONLINE-INDEX-ARGS...
provision() {
  local name=$1 venv reqs=() idx=()
  venv=$CACHE/venv-$name-$variant
  shift
  while [ $# -gt 0 ] && [ "$1" != -- ]; do reqs+=("$1"); shift; done
  [ $# -gt 0 ] && shift && idx=("$@")
  if [ -n "${PYTHAGO_GPU_WHEELS:-}" ]; then
    idx=(--no-index)
    for d in $PYTHAGO_GPU_WHEELS; do idx+=(--find-links "$d"); done
  fi
  log "provision $name ($variant): ${reqs[*]}"
  # Explicit return: set -e does not apply where the caller tests the result.
  "$CACHE/bin/pythago-env" "${envflags[@]}" -env "$venv" install -q "${idx[@]}" "${reqs[@]}" >&2 || return 1
  echo "$venv"
}

# The stock interpreter's prefix: its headers serve torch.compile and vLLM's JIT kernels.
stock_home() { sed -n 's/^home = \(.*\)\/bin$/\1/p' "$1/pyvenv.cfg"; }

# runenv NAME MODE VENV sets cmd (the interpreter), envs (its environment) and rundir (its
# HOME and TMPDIR) for one run of check NAME under MODE (pythago or stock): a new, empty
# HOME and TMPDIR, with every JIT cache in them. pythago activates the venv itself
# (Config.Environment: bin/ first on PATH, VIRTUAL_ENV); the stock run gets the same, as an
# activated venv would, or FlashInfer's JIT finds no ninja.
runenv() {
  local d=$CACHE/gpu-run/$1.$2
  rundir=$d
  rm -rf "$d"
  (umask 077 && mkdir -p "$d/home" "$d/tmp")
  envs=(HOME="$d/home" TMPDIR="$d/tmp" XDG_CACHE_HOME="$d/home/.cache" HF_HOME="$hf_home"
    TRITON_CACHE_DIR="$d/home/.triton/cache" TORCHINDUCTOR_CACHE_DIR="$d/tmp/torchinductor"
    VLLM_CACHE_ROOT="$d/home/.cache/vllm" FLASHINFER_WORKSPACE_BASE="$d/home")
  case $2 in
    pythago) envs+=(PYRUN_ENV="$3" PYTHONHOME="$(stock_home "$3")"); cmd=("$pyrun") ;;
    stock) envs+=(PATH="$3/bin:$PATH" VIRTUAL_ENV="$3"); cmd=("$3/bin/python") ;;
  esac
}

results=() status=0
record() { # NAME PYTHAGO-RC STOCK-RC ("-" when not run) PYTHAGO-SECONDS [STOCK-SECONDS]
  local verdict=ok
  if [ "$2" != 0 ] && [ "$3" = 0 -o "$3" = - ]; then verdict="FAIL (pythago)"; status=1
  elif [ "$2" != 0 ]; then verdict="both fail (environment)"; fi
  results+=("$(printf '%-18s pythago=%-3s %6s  stock=%-3s %6s  %s' "$1" "$2" "$4s" "$3" "${5:+$5s}" "$verdict")")
}

# flake LOG: vLLM's startup memory profiling asserts when free GPU memory grows meanwhile,
# which on unified memory (GB10) other processes' page cache and allocations cause. Such a
# run is retried once; the failed run's log is kept as gpu-<check>.<mode>.flake.log.
flake() {
  grep -q 'Error in memory profiling' "$1" || return 1
  cp "$1" "${1%.log}.flake.log"
  log "retry: vLLM memory-profiling flake in $1"
}

# check NAME VENV SCRIPT [ENV=VALUE...]: under pythago and with the venv's python.
check() {
  local name=$1 venv=$2 script=$3; shift 3
  local mode out r try t rc=() secs=()
  log "check $name"
  for mode in pythago stock; do
    out=$CACHE/gpu-$name.$mode.log t=$SECONDS
    rm -f "${out%.log}.flake.log"
    for try in 1 2; do
      runenv "$name" "$mode" "$venv"
      env "${envs[@]}" "$@" timeout 1800 "${cmd[@]}" "ci/gpu/$script" >"$out" 2>&1 && r=0 || r=$?
      [ $r != 0 ] && [ $try = 1 ] && flake "$out" || break
    done
    [ $r != 0 ] || rm -rf "$rundir"
    rc+=("$r") secs+=($((SECONDS - t)))
  done
  record "$name" "${rc[0]}" "${rc[1]}" "${secs[0]}" "${secs[1]}"
}

# descendants PID prints PID's descendant processes.
descendants() { local c; for c in $(pgrep -P "$1"); do echo "$c"; descendants "$c"; done; }

# server NAME MODE VENV MODULE ARGS...: an OpenAI server smoke test, printing 0 when it
# passes: /health, a chat completion answering "blue", exit 0 on SIGTERM within 60 s and no
# surviving descendant processes. Under pythago through py.Main (pyrun --python), as the
# servers install signal handlers. Extra environment comes from the caller's.
server() {
  local name=$1 mode=$2 venv=$3; shift 3
  local port=$((18000 + RANDOM % 1000)) pid rc=1 kids left k out=$CACHE/gpu-$name.$mode.log
  runenv "$name" "$mode" "$venv"
  [ "$mode" = pythago ] && cmd+=(--python)
  env "${envs[@]}" "${cmd[@]}" -m "$@" --port "$port" >"$out" 2>&1 &
  pid=$!
  for _ in $(seq 120); do curl -sf "127.0.0.1:$port/health" >/dev/null && break; kill -0 $pid 2>/dev/null || break; sleep 5; done
  if curl -sf "127.0.0.1:$port/v1/chat/completions" -H 'Content-Type: application/json' \
      -d '{"model":"Qwen/Qwen2.5-0.5B-Instruct","messages":[{"role":"user","content":"Reply with one word: what color is the sky on a clear day?"}],"max_tokens":8,"temperature":0}' |
      grep -qi blue; then rc=0; fi
  kids=$(descendants $pid)
  kill -TERM $pid 2>/dev/null
  for _ in $(seq 60); do kill -0 $pid 2>/dev/null || break; sleep 1; done
  if kill -0 $pid 2>/dev/null; then echo "== ci/gpu.sh: no exit 60 s after SIGTERM" >>"$out"; kill -KILL $pid; fi
  wait $pid || rc=1
  left=""
  for k in $kids; do kill -0 "$k" 2>/dev/null && left="$left $k"; done
  if [ -n "$left" ]; then echo "== ci/gpu.sh: descendants left after exit:$left" >>"$out"; kill -KILL $left 2>/dev/null; rc=1; fi
  [ $rc != 0 ] || rm -rf "$rundir"
  echo $rc
}

# server_check NAME VENV MODULE ARGS...: server under pythago and with the venv's python.
server_check() {
  local name=$1 mode r try t rc=() secs=(); shift
  log "check $name"
  for mode in pythago stock; do
    t=$SECONDS
    rm -f "$CACHE/gpu-$name.$mode.flake.log"
    for try in 1 2; do
      r=$(server "$name" "$mode" "$@")
      [ "$r" != 0 ] && [ $try = 1 ] && flake "$CACHE/gpu-$name.$mode.log" || break
    done
    rc+=("$r") secs+=($((SECONDS - t)))
  done
  record "$name" "${rc[0]}" "${rc[1]}" "${secs[0]}" "${secs[1]}"
}

torch_venv=$(provision torch "torch==2.14.1+cu130" -- --index-url https://download.pytorch.org/whl/cu130 --extra-index-url https://pypi.org/simple)
check torch_basic "$torch_venv" torch_basic.py
check torch_workers "$torch_venv" torch_workers.py
check torch_compile "$torch_venv" torch_compile.py
check torch_threads "$torch_venv" torch_threads.py
log "check torch_goroutines (pythago only)"
runenv torch_goroutines pythago "$torch_venv"; t=$SECONDS
env "${envs[@]}" PYRUN_GO=16 timeout 900 "${cmd[@]}" ci/gpu/torch_goroutines.py >"$CACHE/gpu-torch_goroutines.log" 2>&1 && g=0 || g=$?
record torch_goroutines "$g" - $((SECONDS - t))
[ $g != 0 ] || rm -rf "$rundir"
check triton "$torch_venv" triton_check.py

if [ "$variant" = gil ] && [ "${PYTHAGO_GPU_VLLM:-1}" = 1 ]; then # vLLM requires the GIL build
  vllm_venv=$(provision vllm "vllm==0.32.0" "torch==2.13.0+cu132" "torchaudio==2.11.0+cpu" -- \
    --extra-index-url https://download.pytorch.org/whl/cu132 --extra-index-url https://download.pytorch.org/whl/cpu)
  # flashinfer's JIT sampler fails to compile with this package set under stock Python too.
  # vllm_generate and vllm_server fix the KV cache size (see vllm_generate.py).
  check vllm_generate "$vllm_venv" vllm_generate.py VLLM_USE_FLASHINFER_SAMPLER=0
  check vllm_embed "$vllm_venv" vllm_embed.py VLLM_USE_FLASHINFER_SAMPLER=0
  VLLM_USE_FLASHINFER_SAMPLER=0 server_check vllm_server "$vllm_venv" vllm.entrypoints.openai.api_server \
    --model Qwen/Qwen2.5-0.5B-Instruct --gpu-memory-utilization 0.25 --kv-cache-memory-bytes $((2 << 30)) \
    --max-model-len 2048 --host 127.0.0.1
fi

if [ "$variant" = gil ] && [ "${PYTHAGO_GPU_SGLANG:-1}" = 1 ]; then # sglang-kernel is abi3 too
  # outlines_core has no cp313 aarch64 wheel; pip builds it with Rust.
  [ -d "$HOME/.cargo/bin" ] && PATH=$HOME/.cargo/bin:$PATH
  rust=yes
  command -v cargo >/dev/null && command -v rustc >/dev/null || rust=no
  [ $rust = yes ] || log "no Rust toolchain (cargo, rustc) on PATH or in ~/.cargo/bin: SGLang's outlines_core cannot be built where it has no wheel"
  # sglang 1.0.0 pins torch 2.14.1, PyPI's build of which is cu130 on aarch64.
  if sglang_venv=$(provision sglang "sglang==1.0.0" --); then
    check sglang_generate "$sglang_venv" sglang_generate.py
    server_check sglang_server "$sglang_venv" sglang.launch_server \
      --model-path Qwen/Qwen2.5-0.5B-Instruct --mem-fraction-static 0.25 --context-length 2048 --host 127.0.0.1
  else
    results+=("sglang: provisioning $CACHE/venv-sglang-$variant failed$([ $rust = yes ] || echo " (no Rust toolchain found: install one, e.g. with rustup, for outlines_core)")")
    status=1
  fi
fi

printf '%s\n' "${results[@]}"
exit $status
