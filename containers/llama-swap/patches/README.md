# llama.cpp patches

The HIP and Vulkan images apply each `.patch` file in this directory to llama.cpp at `LLAMA_CPP_REF`. The NVIDIA image takes llama.cpp's own CUDA build, so it does not have them.

Keep a patch only while llama.cpp does not have the fix. When you move `LLAMA_CPP_REF` to a release that has it, delete the file. `git apply` fails the build if a patch does not apply.

No patch is open now. llama.cpp `b13082` has the fix of the last patch, ggml-org/llama.cpp#32704 for `inkling2_loop`.

When you add a patch, list it here with its file, its source pull request or commit, and what it fixes.
