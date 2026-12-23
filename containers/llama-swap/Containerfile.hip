# llama.cpp (HIP/ROCm) + llama-swap, for the Radeon and Ryzen GPUs that ROCm
# supports. GPU_TARGETS must match hardware.HIPTargets, which a test checks.
# The image also holds a Vulkan build of llama-server in /opt/llama-vulkan,
# for a model whose backend setting is vulkan (hardware.ModelBackends).


FROM docker.io/rocm/dev-ubuntu-24.04:7.2.4-complete AS build

ARG LLAMA_CPP_REF=b13082
# RDNA2 (RX 6800/6900, PRO W6800), RDNA3 (RX 7000, PRO W7000), RDNA3.5
# (Ryzen AI 300 and Strix Halo APUs), RDNA4 (RX 9000, AI PRO R9700). The same
# list as llama.cpp's own ROCm image, without the Instinct cards.
ARG GPU_TARGETS="gfx1030;gfx1100;gfx1101;gfx1102;gfx1150;gfx1151;gfx1200;gfx1201"
ARG GGML_HIP_RCCL=OFF

RUN apt-get update \
    && apt-get install -y --no-install-recommends build-essential cmake git ca-certificates libssl-dev \
    && rm -rf /var/lib/apt/lists/*

RUN git clone --depth 1 --branch "${LLAMA_CPP_REF}" https://github.com/ggml-org/llama.cpp /src

# Fixes that llama.cpp did not merge yet. patches/README.md gives the source
# of each file and says when to remove it.
COPY patches/ /patches/
# With no patch in the directory, the loop applies nothing.
RUN for p in /patches/*.patch; do [ -e "$p" ] || continue; git -C /src apply --verbose "$p"; done

WORKDIR /src
RUN HIPCXX="$(hipconfig -l)/clang" HIP_PATH="$(hipconfig -R)" \
    cmake -S . -B build \
        -DCMAKE_BUILD_TYPE=Release \
        -DGGML_HIP=ON \
        -DGPU_TARGETS="${GPU_TARGETS}" \
        -DGGML_HIP_RCCL="${GGML_HIP_RCCL}" \
        -DGGML_NATIVE=OFF \
        -DLLAMA_BUILD_TESTS=OFF \
        -DLLAMA_BUILD_EXAMPLES=OFF \
        -DLLAMA_BUILD_UI=OFF \
        -DLLAMA_USE_PREBUILT_UI=OFF \
    && cmake --build build --config Release -j"$(nproc)" --target llama-server llama-bench llama-batched-bench

# Collect the binaries, their shared libraries, and only the rocBLAS and
# hipBLASLt kernel files for GPU_TARGETS. The full ROCm tree is ~20 GB.
COPY collect-rocm-libs.sh /usr/local/bin/collect-rocm-libs.sh
RUN /usr/local/bin/collect-rocm-libs.sh /out "${GPU_TARGETS}" build/bin/llama-server build/bin/llama-bench build/bin/llama-batched-bench

# Edge0 (edge0-strata) for Radeon RX 7900 cards. The engine is not llama.cpp:
# it runs an Edge0 latent MoE model from a model folder, and its Python server
# gives the OpenAI API. llama-swap starts it through edge0-launch.py.
#
# EDGE0_REF is a commit of the sibyl-main branch of github.com/diffsec/Edge0:
# upstream Edge0-AI/Edge0 main plus the layer split and HIP link commits. EDGE0_GPU_TARGETS must stay gfx1100: the kernels and
# the hipBLASLt tuning table are for that architecture only.
FROM docker.io/rocm/dev-ubuntu-24.04:7.2.4-complete@sha256:92f309c51b52cef8762867848f1529dee821624f23cd5df38455e819538f762f AS edge0-build

ARG EDGE0_REF=668e5d81db2dac5ecaf5feddc062fc47f7880a9e
# The llama.cpp commit that edge0-strata/EDGE0.md names. It gives ggml to the build.
ARG LLAMA_CPP_REF=3cf03257f219afbe7334045ff7c6a06ac68c627d
ARG EDGE0_GPU_TARGETS="gfx1100"
# ROCm 7.2.4 has hipBLASLt 1.2.2, which is tuning table 100202.
ARG HIPBLASLT_TABLE=gfx1100-hipblaslt-100202.txt

RUN apt-get update \
    && apt-get install -y --no-install-recommends build-essential cmake ninja-build git ca-certificates curl \
    && rm -rf /var/lib/apt/lists/*

RUN git init -q /edge0 \
    && git -C /edge0 fetch -q --depth 1 https://github.com/diffsec/Edge0 "${EDGE0_REF}" \
    && git -C /edge0 checkout -q FETCH_HEAD \
    && mkdir -p /edge0/edge0-strata/third_party/llama.cpp \
    && curl -fsSL "https://github.com/ggml-org/llama.cpp/archive/${LLAMA_CPP_REF}.tar.gz" \
        | tar -xz --strip-components=1 -C /edge0/edge0-strata/third_party/llama.cpp \
    && ln -s /edge0/edge0-strata /src

# STRATA_PREFILL_MMQ=ON is required: without it the link stops with undefined
# symbols such as strata::prefill::fused_q3k::experts_latent_q3k.
WORKDIR /src
RUN HIP_PATH="$(hipconfig -R)" \
    cmake -S . -B build -G Ninja \
        -DCMAKE_BUILD_TYPE=Release \
        -DSTRATA_ENABLE_HIP=ON \
        -DSTRATA_ENABLE_CUDA=OFF \
        -DCMAKE_HIP_ARCHITECTURES="${EDGE0_GPU_TARGETS}" \
        -DCMAKE_HIP_COMPILER="$(hipconfig -l)/clang++" \
        -DCMAKE_PREFIX_PATH=/opt/rocm \
        -DSTRATA_PREFILL_MMQ=ON \
        -DSTRATA_NATIVE_EXPERTS=ON \
        -DSTRATA_GGML_DIR=/src/third_party/llama.cpp \
    && cmake --build build --target strata -j"$(nproc)"

# The engine, its shared libraries, and only the rocBLAS and hipBLASLt kernel
# files for GPU_TARGETS. The engine reads the tuning table from tuning/ beside
# its binary. Without the table a 5.3K prompt ran at 725 tok/s, not 1150.
COPY collect-rocm-libs.sh /usr/local/bin/collect-rocm-libs.sh
RUN /usr/local/bin/collect-rocm-libs.sh /out "${EDGE0_GPU_TARGETS}" build/strata \
    && mkdir -p /out/opt/edge0 /out/opt/llama/bin/tuning \
    && cp "tools/hip/${HIPBLASLT_TABLE}" /out/opt/llama/bin/tuning/ \
    && cp -r serve strata_control strata_cli tools requirements.txt /out/opt/edge0/ \
    && find /out/opt/edge0 -name '__pycache__' -prune -exec rm -rf {} +

# Strata (github.com/Niko1221/Strata) engines for .strata packs, and the
# project's Python server. The project publishes prebuilt engines for the RX
# 7900 cards (gfx1100 to gfx1102). Each tarball holds the engine and
# its own HIP runtime. A release ships only the engines that changed, so each
# engine has its own release tag. llama-swap starts them through
# strata-launch.py.
FROM docker.io/ubuntu:24.04 AS strata-dl

# Strata 0.2.35 reuses the 0.2.33 Inkling package. The q4-lite package
# contains the main `strata` program and separate image readers.
ARG STRATA_INKLING=v0.2.33/strata-inkling-0.1.83-linux-x86_64-hip-rx7900.tar.gz
ARG STRATA_INKLING_SHA256=c5cf87f2140573d1b0e33fcfc914cadf47b52ed5efbd32f714b8471f65d8edba
ARG STRATA_Q4_LITE=v0.2.35/strata-q4-lite-0.1.85-linux-x86_64-hip-rx7900.tar.gz
ARG STRATA_Q4_LITE_SHA256=4cbae6f237f2743205b81242712ecf49fb681a8082daff6509346dbeb5bf3267
ARG STRATA_NEMOCHONK=v0.2.35/strata-nemochonk-0.1.85-linux-x86_64-hip-rx7900.tar.gz
ARG STRATA_NEMOCHONK_SHA256=149d099c5fba5a69d3ef47fd7d376aead912cc55686f82c5223b6905301ba50e
ARG STRATA_REF=1503ce9f3b2b175c7b1feb74c1f2dd5cf58656e2
ARG STRATA_SRC_SHA256=23806e98ed22d45a1ac15c50409c9c676ca53eb58a6ad5d6278c045da161d749

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /dl
RUN set -eu; \
    base=https://github.com/Niko1221/Strata; \
    curl -fsSL -o inkling.tgz "$base/releases/download/${STRATA_INKLING}"; \
    curl -fsSL -o q4.tgz "$base/releases/download/${STRATA_Q4_LITE}"; \
    curl -fsSL -o nemochonk.tgz "$base/releases/download/${STRATA_NEMOCHONK}"; \
    curl -fsSL -o src.tgz "$base/archive/${STRATA_REF}.tar.gz"; \
    printf '%s  %s\n' "${STRATA_INKLING_SHA256}" inkling.tgz "${STRATA_Q4_LITE_SHA256}" q4.tgz \
        "${STRATA_NEMOCHONK_SHA256}" nemochonk.tgz "${STRATA_SRC_SHA256}" src.tgz \
        | sha256sum -c -; \
    mkdir -p /out/opt/strata/inkling /out/opt/strata/q4-lite /out/opt/strata/nemochonk; \
    tar -xzf inkling.tgz -C /out/opt/strata/inkling; \
    tar -xzf q4.tgz -C /out/opt/strata/q4-lite; \
    tar -xzf nemochonk.tgz -C /out/opt/strata/nemochonk; \
    tar -xzf src.tgz -C /out/opt/strata --strip-components=1 --wildcards \
        '*/terminal' '*/engine/third_party/strata-gguf-py' '*/LICENSE'; \
    mkdir -p /out/opt/strata/components/shapes/q4_lite/engine; \
    ln -s ../../../../q4-lite /out/opt/strata/components/shapes/q4_lite/engine/hip; \
    test -x /out/opt/strata/inkling/strata-inkling; \
    test -x /out/opt/strata/q4-lite/strata; \
    test -x /out/opt/strata/q4-lite/strata-vision; \
    test -x /out/opt/strata/nemochonk/strata-nemochonk; \
    test -f /out/opt/strata/terminal/serve/server.py

COPY strata-ncx-vision.patch strata-ncx-server.patch strata-ncx-prefill.patch strata-ncx-tool-prefill.patch /dl/
RUN apt-get update && apt-get install -y --no-install-recommends patch \
    && patch --batch --fuzz=0 -p1 -d /out/opt/strata < /dl/strata-ncx-vision.patch \
    && patch --batch --fuzz=0 -p1 -d /out/opt/strata < /dl/strata-ncx-server.patch \
    && patch --batch --fuzz=0 -p1 -d /out/opt/strata < /dl/strata-ncx-prefill.patch \
    && patch --batch --fuzz=0 -p1 -d /out/opt/strata < /dl/strata-ncx-tool-prefill.patch
COPY ncx_tools.py ncx_tool_schema.py /out/opt/strata/terminal/serve/

# Build the pack runtime (ncx, not the GGUF target) against the same source
# as the server. Keep the release's isolated HIP libraries and kernel tables.
FROM docker.io/rocm/dev-ubuntu-24.04:7.2.4-complete@sha256:92f309c51b52cef8762867848f1529dee821624f23cd5df38455e819538f762f AS ncx-build

RUN apt-get update \
    && apt-get install -y --no-install-recommends build-essential cmake ninja-build patch libssl-dev \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY --from=strata-dl /dl/src.tgz /tmp/src.tgz
RUN tar -xzf /tmp/src.tgz --strip-components=1 --wildcards '*/engine'
COPY strata-ncx-engine.patch strata-ncx-checkpoints.patch strata-ncx-peer.patch /tmp/
COPY ncx_store.hpp ncx_tool_json.hpp engine/src/nemochonk/ncx/
# Host translation units include HIP's BF16 types and need Clang builtins too.
RUN patch --batch --fuzz=0 -p1 < /tmp/strata-ncx-engine.patch \
    && patch --batch --fuzz=0 -p1 < /tmp/strata-ncx-checkpoints.patch \
    && patch --batch --fuzz=0 -p1 < /tmp/strata-ncx-peer.patch \
    && HIP_PATH="$(hipconfig -R)" cmake -G Ninja -S engine/src/nemochonk/hip -B build \
       -DCMAKE_BUILD_TYPE=Release -DNC_HIP_ARCH='gfx1100;gfx1101;gfx1102' \
       -DCMAKE_CXX_COMPILER="$(hipconfig -l)/clang++" \
       -DCMAKE_HIP_COMPILER="$(hipconfig -l)/clang++" -DCMAKE_PREFIX_PATH=/opt/rocm \
       -DCMAKE_BUILD_WITH_INSTALL_RPATH=ON -DCMAKE_INSTALL_RPATH='$ORIGIN' \
    && cmake --build build --target ncx -j2

# The Vulkan build of llama-server. It builds on the same Ubuntu release as
# the final stage, so that it links against the final stage's libraries.
FROM docker.io/ubuntu:26.04 AS vulkan-build

ARG LLAMA_CPP_REF=b13082

RUN apt-get update \
    && apt-get install -y --no-install-recommends build-essential cmake git ca-certificates libssl-dev \
        libvulkan-dev glslc spirv-headers \
    && rm -rf /var/lib/apt/lists/*

RUN git clone --depth 1 --branch "${LLAMA_CPP_REF}" https://github.com/ggml-org/llama.cpp /src

COPY patches/ /patches/
RUN for p in /patches/*.patch; do [ -e "$p" ] || continue; git -C /src apply --verbose "$p"; done

WORKDIR /src
RUN cmake -S . -B build \
        -DCMAKE_BUILD_TYPE=Release \
        -DGGML_VULKAN=ON \
        -DGGML_NATIVE=OFF \
        -DLLAMA_BUILD_TESTS=OFF \
        -DLLAMA_BUILD_EXAMPLES=OFF \
        -DLLAMA_BUILD_UI=OFF \
        -DLLAMA_USE_PREBUILT_UI=OFF \
    && cmake --build build --config Release -j"$(nproc)" --target llama-server \
    && mkdir -p /out/opt/llama-vulkan/bin /out/opt/llama-vulkan/lib \
    && cp build/bin/llama-server /out/opt/llama-vulkan/bin/ \
    && find build -name '*.so*' -exec cp -P {} /out/opt/llama-vulkan/lib/ \;

FROM docker.io/ubuntu:24.04 AS llama-swap-dl

ARG LLAMA_SWAP_VERSION=266
ARG LLAMA_SWAP_SHA256=
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/*
COPY fetch-llama-swap.sh /usr/local/bin/fetch-llama-swap.sh
RUN /usr/local/bin/fetch-llama-swap.sh "${LLAMA_SWAP_VERSION}" "${LLAMA_SWAP_SHA256}" /out

# Ubuntu 26.04 for Mesa 26.2. On two RX 7900 XTX, its Vulkan driver
# generated 87.6 tokens per second on Qwen4-35B-A3B Q8_0, and the Mesa 25.2
# of Ubuntu 24.04 gave 80.2. The ROCm, Edge0 and Strata binaries from the
# 24.04 stages run on it.
FROM docker.io/ubuntu:26.04

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates libgomp1 libssl3t64 curl \
        libdrm2 libdrm-amdgpu1 libelf1t64 libnuma1 python3 python3-venv \
        libvulkan1 mesa-vulkan-drivers \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --system --gid 10001 app \
    && useradd --system --uid 10001 --gid 10001 --home /app --no-create-home app

COPY --from=build /out/ /
COPY --from=vulkan-build /out/ /
COPY --from=llama-swap-dl /out/llama-swap /app/llama-swap
# The Edge0 engine, its server, and the server's Python packages at the
# versions that the engine pins.
COPY --from=edge0-build /out/ /
RUN python3 -m venv /opt/venv \
    && /opt/venv/bin/pip install --no-cache-dir -r /opt/edge0/requirements.txt
COPY edge0-launch.py /opt/edge0/launch.py
# The Strata engines, their server, and the server's Python packages at the
# versions that the project pins.
COPY --from=strata-dl /out/ /
COPY --from=ncx-build /src/build/strata-nemochonk /opt/strata/nemochonk/strata-nemochonk
RUN LD_LIBRARY_PATH=/opt/strata/nemochonk /opt/strata/nemochonk/strata-nemochonk --version
RUN python3 -m venv /opt/strata/venv \
    && /opt/strata/venv/bin/pip install --no-cache-dir -r /opt/strata/terminal/requirements.txt \
       jsonschema==4.26.0 jsonschema-specifications==2025.9.1 referencing==0.37.0 attrs==26.1.0 rpds-py==2026.9.1 \
    && STRATA_COMPONENTS_DIR=/opt/strata/components /opt/strata/venv/bin/python -I -c \
       "import sys; sys.path.insert(0, '/opt/strata/terminal'); import setup; from serve import server; \
        from strata_control import qwen4_family as f, nemochonk_fit as n; from _paths import add_gguf_py; add_gguf_py(); import gguf; \
        from tools import nemochonk_tokenizer; \
        from serve.nemochonk_kind import expand_images; from PIL import Image; import tempfile; \
        pic = tempfile.NamedTemporaryFile(suffix='.png'); Image.new('RGB', (56, 29)).save(pic.name); \
        assert expand_images([1, 10, 2], [pic.name]) == [1, 10, 10, 12, 10, 10, 13, 2]; \
        assert n.PACK_ENGINE_FLAGS['vision'] == '--vision'; \
        assert f.engine_has('hip_linux_kv_grow'); assert all((setup.ROOT / p).is_file() for p in f.MAIN_TOOLS.values())" \
    && LD_LIBRARY_PATH=/opt/strata/inkling /opt/strata/inkling/strata-inkling --help \
       | grep -q -- '--vision-reader auto|gpu|cpu.*--kv auto|fp16|fp8'
COPY strata-launch.py /opt/strata/launch.py
COPY config.yaml /app/config/config.yaml
COPY check-libs.sh /usr/local/bin/check-libs.sh
# Fail the build if any binary or library has an unresolved dependency.
RUN LD_LIBRARY_PATH=/opt/rocm/lib:/opt/llama/lib /usr/local/bin/check-libs.sh /opt/llama/bin /opt/llama/lib /opt/rocm/lib \
    && LD_LIBRARY_PATH=/opt/llama-vulkan/lib /usr/local/bin/check-libs.sh /opt/llama-vulkan/bin /opt/llama-vulkan/lib \
    && LD_LIBRARY_PATH=/opt/strata/inkling /usr/local/bin/check-libs.sh /opt/strata/inkling \
    && LD_LIBRARY_PATH=/opt/strata/q4-lite /usr/local/bin/check-libs.sh /opt/strata/q4-lite \
    && LD_LIBRARY_PATH=/opt/strata/nemochonk /usr/local/bin/check-libs.sh /opt/strata/nemochonk

# GPU_MAX_HW_QUEUES=1: with the default of 4 queues per process, two idle
# llama-server processes on one RX 7900 XTX kept it 100% busy at its top
# clock (60 to 120 W). With 1, it idles at 20 W, at the same speed.
ENV PATH=/app:/opt/llama/bin:${PATH} \
    LD_LIBRARY_PATH=/opt/rocm/lib:/opt/llama/lib \
    ROCBLAS_TENSILE_LIBPATH=/opt/rocm/lib/rocblas/library \
    HIPBLASLT_TENSILE_LIBPATH=/opt/rocm/lib/hipblaslt/library \
    GPU_MAX_HW_QUEUES=1 \
    SIBYL_GPU_BACKEND=ROCm \
    PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1

USER 10001:10001
WORKDIR /app
# Podman copies image /tmp into the runtime tmpfs. Exercise vision as the
# service user and leave no build-time image directory for it to inherit.
RUN --mount=type=bind,source=tests,target=/ncx-tests \
    set -eu; \
    TMPDIR="$(mktemp -d)"; export TMPDIR; \
    trap 'rm -rf "$TMPDIR"' EXIT; \
    /opt/strata/venv/bin/python /ncx-tests/test_strata_ncx_slots.py; \
    /opt/strata/venv/bin/python /ncx-tests/test_ncx_tools.py; \
    test ! -e /tmp/strata-nemochonk-images
EXPOSE 8080
HEALTHCHECK CMD ["curl", "-fsS", "http://127.0.0.1:8080/health"]
ENTRYPOINT ["/app/llama-swap", "-listen", ":8080", "-config", "/app/config/config.yaml", "-watch-config"]
