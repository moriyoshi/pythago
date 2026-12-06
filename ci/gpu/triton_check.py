# Triton under a fresh cache: a hand-written @triton.jit kernel (Triton's compiler and its
# C launcher, built against Python's headers, run now under this interpreter), and
# torch.compile, which must generate Triton kernels itself rather than fall back or load
# them from a cache. ci/gpu.sh gives every run an empty TRITON_CACHE_DIR.
import os, sys

cache = os.environ["TRITON_CACHE_DIR"]
stale = [f for _, _, fs in os.walk(cache) for f in fs]
assert not stale, f"TRITON_CACHE_DIR {cache} is not empty ({len(stale)} files): nothing would be compiled"

import torch, triton, triton.language as tl

@triton.jit
def add(x_ptr, y_ptr, out_ptr, n, BLOCK: tl.constexpr):
    i = tl.program_id(0) * BLOCK + tl.arange(0, BLOCK)
    m = i < n
    tl.store(out_ptr + i, tl.load(x_ptr + i, mask=m) + tl.load(y_ptr + i, mask=m), mask=m)

n = 98432
x, y = torch.rand(n, device="cuda"), torch.rand(n, device="cuda")
out = torch.empty_like(x)
add[(triton.cdiv(n, 1024),)](x, y, out, n, BLOCK=1024)
assert torch.allclose(out, x + y)

from torch._inductor import metrics
metrics.reset()
f = lambda a, b: torch.nn.functional.gelu(a @ b) * 2 + 1
a, b = torch.randn(256, 256, device="cuda"), torch.randn(256, 256, device="cuda")
assert torch.allclose(torch.compile(f)(a, b), f(a, b), atol=1e-3, rtol=1e-3)
assert metrics.generated_kernel_count > 0, "torch.compile generated no Triton kernel"

files = [f for _, _, fs in os.walk(cache) for f in fs]
assert any(f.endswith(".cubin") for f in files), "no cubin compiled"
assert any(f.endswith(".so") for f in files), "no launcher module built"
print("ok triton", triton.__version__, "kernels", metrics.generated_kernel_count, "cache files", len(files), "python", sys.version.split()[0])
