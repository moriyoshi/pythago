# vLLM offline generation: V1 engine process, torch.compile, CUDA graphs.
from vllm import LLM, SamplingParams
# A fixed KV cache size (2 GiB): vLLM then skips the assertion that free memory did not grow
# while it loaded, compiled and profiled, which other processes' memory on a shared
# unified-memory host (GB10) trips. It still checks gpu_memory_utilization (default 0.92)
# against the free memory at startup.
llm = LLM(model="Qwen/Qwen2.5-0.5B-Instruct", gpu_memory_utilization=0.25, kv_cache_memory_bytes=2 << 30,
          max_model_len=2048)
params = SamplingParams(temperature=0.0, max_tokens=24)
prompts = ["The capital of France is", "1 + 1 =", "Go is a programming language that"]
first = [o.outputs[0].text for o in llm.generate(prompts, params)]
again = [o.outputs[0].text for o in llm.generate(prompts, params)]
assert "Paris" in first[0], first
assert first == again, (first, again)
print("ok", repr(first[0]))
