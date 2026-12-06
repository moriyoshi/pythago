# SGLang offline generation: sglang.Engine (tokenizer manager in this process, scheduler and
# detokenizer in spawned subprocesses), FlashInfer attention JIT-built at startup, CUDA
# graphs; deterministic at temperature 0.
import time


def main():
    import sglang as sgl

    t0 = time.time()
    llm = sgl.Engine(
        model_path="Qwen/Qwen2.5-0.5B-Instruct",
        mem_fraction_static=0.25,
        context_length=2048,
        # Without it the second batch can be scheduled differently (prefix-cache hits,
        # another batch split) and bf16 results drift: the equality below then fails now
        # and then, under stock Python too.
        enable_deterministic_inference=True,
    )
    t1 = time.time()
    params = {"temperature": 0.0, "max_new_tokens": 24}
    prompts = ["The capital of France is", "1 + 1 =", "Go is a programming language that"]
    first = [o["text"] for o in llm.generate(prompts, params)]
    again = [o["text"] for o in llm.generate(prompts, params)]
    t2 = time.time()
    llm.shutdown()
    assert "Paris" in first[0], first
    assert first == again, (first, again)
    print(f"startup {t1 - t0:.1f}s generate {t2 - t1:.2f}s")
    print("ok", repr(first[0]))


if __name__ == "__main__":  # the scheduler subprocesses re-import __main__ (spawn)
    main()
