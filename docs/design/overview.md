# Sibyl design overview

This document gives contributors the design of Sibyl: what it is for, how its parts fit together, why each choice was made, and what is built. It records the design decisions from October 2026 and the delivery phases. Two parts have their own design documents: the [model router](router.md) and the [web console](web-console.md).

## Purpose and limits

Sibyl is an all-in-one inference server. It is a hardened, immutable Linux host that boots from USB or installs to disk. It serves OpenAI-, Anthropic- and Ollama-compatible APIs from llama.cpp, with a chat UI, a model manager and a container platform.

- Each GPU vendor has its own host image variant: `-amd`, `-nvidia` and `-intel`.
- The AMD variant is tested on a host with two Radeon RX 7900 XTX cards (the "test host" in this document).
- The NVIDIA and Intel variants build and pass the same checks, but no one has run them on hardware yet.
- Models are GGUF files, quantized to fit consumer GPUs. The exceptions are Edge0 model folders and Strata packs on the AMD variant. Sibyl does not use vLLM.

## Decisions

| Area | Decision | Reason |
|---|---|---|
| Host OS | Fedora bootc (`quay.io/fedora/fedora-bootc:45`) | The OS is a Containerfile. Updates are atomic, with rollback. The kernel is current for new GPUs. |
| Container runtime | Podman with Quadlet, rootless | Fedora default. Quadlet units start at boot without a daemon. |
| Container UI | Arcane (BSD-3-Clause) | Compose editor, Git Sync, native Podman and Quadlet pages. Dockhand is source-available (BSL 1.1), so it is out. |
| Inference engine | llama.cpp `llama-server` behind llama-swap | One engine for every GPU vendor, with fast single-stream GGUF inference. llama-swap swaps models and places them on GPUs. |
| Second engine | edge0-strata for Edge0 model folders, HIP image only, as a llama-swap model | llama.cpp cannot run the Edge0 latent MoE models. llama-swap starts the engine like any other model, so the swap rules, the router and the load routes do not change. |
| Third engine | Strata engines for `.strata` packs, HIP image only, as llama-swap models | The packs of Inkling 2 Mini and Qwen4-35B-A3B run faster in Strata than the GGUF files in llama.cpp. Strata ships prebuilt engines for the RX 7900 cards. |
| GPU backends | HIP (ROCm) and Vulkan for AMD, CUDA and Vulkan for NVIDIA, Vulkan for Intel | The fastest backend differs by GPU, quant and context size. The benchmark compares the variant's backends. |
| Model format | GGUF, Edge0 model folders, and Strata packs | Quantized models fit consumer GPUs. No vLLM. |
| Multi-GPU | Per-model layout through the llama-swap matrix router | One model can span both cards, or two models can run on one card each. |
| GPU vendors | Separate image variants: `-amd`, `-nvidia`, `-intel` | Only the NVIDIA variant carries out-of-tree kernel modules, signed with the project MOK key. NVIDIA and Intel are untested on hardware. |
| Base for service images | Wolfi where possible | Smaller images with fewer CVEs. The inference images use the vendors' bases, because Wolfi does not package ROCm or CUDA. |
| Boot | Live USB with persistence, and install to disk | Try it from USB, then install. |
| Disks | Guided installer, LUKS with TPM2 unlock, model storage pools, USB persistence | See [Storage](#storage). |
| Hardening | SELinux enforcing, Secure Boot, signed images, CIS-style lockdown | See [Security](#security). |
| Updates | GHCR registry, plus offline bundles | `bootc upgrade` online. `bootc switch` to an OCI archive offline. |
| CI | GitHub Actions, SHA-pinned actions, cosign keyless and key signing | Images and ISOs build in CI. The host verifies the key signature. |
| Model download | Hugging Face GGUF picker in the System API and TUI, plus an Ollama-compatible API shim | Clients written for Ollama work unchanged. |

## Architecture

### Repository layout

```
os/
  Containerfile              # bootc host image, ARG GPU_VARIANT=amd|nvidia|intel
  packages/                  # dnf package lists per variant
  rootfs/                    # files copied into / of the host image
containers/
  llama-swap/                # Containerfile.hip, Containerfile.vulkan
  llama-swap-cuda/           # Containerfile (from llama.cpp's CUDA image)
  caddy/                     # Wolfi-based TLS front door
  system-api/                # Wolfi-based management API
  tui/                       # Wolfi-based console TUI and setup wizard
  live/                      # live boot layer for the ISO
cmd/, internal/              # Go services: System API, router, TUI, hostd, installer, update, eval
scripts/                     # local build helpers, ISO creation, benchmark
docs/                        # documentation
.github/workflows/bootc.yml  # build, sign, push
```

### Runtime layout

All Sibyl containers run rootless under one system user, `sibyl` (UID 1001). Rootless Podman confines each container to that user's subordinate UID range. A container escape gives an unprivileged user, not root.

systemd owns the core services. The Quadlet files are in the OS image under `/etc/containers/systemd/users/1001/`. Arcane can stop a core container, but the next boot or `systemctl --user restart` brings it back from the image definition. User stacks that Arcane creates live under `/var/lib/sibyl/stacks`. Podman has no daemon, so a restart policy alone does nothing at boot. The image enables the `podman-restart.service` user unit for every user, and it starts the containers whose policy is `always` or `unless-stopped`. The Quadlet containers have no restart policy, because systemd starts them.

Arcane uses the same user's Podman socket, so it sees and controls the core containers. It runs with `SecurityLabelDisable=true`, because the Arcane docs require it on SELinux hosts. The filtering socket proxy from the earlier design is not used. A proxy cannot filter the Quadlet and D-Bus calls that Arcane needs, and rootless Podman already removes root from the blast radius.

Arcane builds images with BuildKit only. It needs the `/session` and `/grpc` endpoints of the Docker API, and Podman has neither. `sibyl-docker-shim` (`cmd/sibyl-docker-shim`, `internal/dockershim`) runs as the `sibyl` user, and Arcane mounts its socket, `%t/sibyl-docker.sock`, as `/var/run/docker.sock`. The shim sends every other call to Podman unchanged, so it filters nothing and adds no privilege. It keeps the build session as dockerd does. For a `/grpc` build it pulls the context through the session and builds it with Podman's `/build`, which runs Buildah. Only Dockerfile builds into the local image store work. Other frontends, other exporters, build secrets, SSH forwarding and cache import or export do not. `sibyl-docker-shim.socket` owns the socket file, so a restart of the shim does not break the mount in Arcane.

| Container | Image | Port on the `sibyl` network | Exposed on the host |
|---|---|---|---|
| `llama-swap` | `ghcr.io/diffsec/sibyl-llama-swap:<ver>-hip`, `-vulkan` or `-cuda` | 8080 | No |
| `router` | `ghcr.io/diffsec/sibyl-router` | 8080 | No |
| `open-webui` | `ghcr.io/open-webui/open-webui` (pinned digest) | 8080 | No |
| `system-api` | `ghcr.io/diffsec/sibyl-system-api` | 3001 | No |
| `arcane` | `ghcr.io/getarcaneapp/manager` (pinned digest) | 3552 | No |
| `caddy` | `ghcr.io/diffsec/sibyl-caddy` | 10443, 18443, 19443 | Yes, through nftables redirect |

The TUI is not a service. Each operator starts it on demand in their own rootless Podman (see [Consoles](#consoles)).

### Request flow

nftables redirects three host ports to Caddy:

| Host port | Caddy port | Serves |
|---|---|---|
| 443 | 10443 | Open WebUI |
| 8443 | 18443 | The router's OpenAI and Anthropic API (`/v1/*`), the Ollama shim (`/api/*`), the System API (`/system/*`) and the web console (`/console/*`) |
| 9443 | 19443 | Arcane |

The input chain accepts the high ports only for redirected connections. This keeps `net.ipv4.ip_unprivileged_port_start` at its default of 1024.

Caddy sends `/v1/*` to the model router. The router checks each client's key and policy, and then forwards the request to llama-swap or to a provider. Open WebUI and the Ollama shim also call the router. The [router design](router.md) describes it.

## Components

### Host image

`os/Containerfile` starts from `quay.io/fedora/fedora-bootc:45` and adds:

- The packages in `os/packages/common.txt` and `os/packages/<variant>.txt`.
- The `sibyl` user, its subordinate ID ranges, and lingering so its user manager starts at boot.
- Quadlet units, the Podman network, sysctl and nftables rules.
- The container signature policy in `/etc/containers/policy.json`.
- Host-only tools that cannot run in a container: GPU detection, the installer and disk management.

The AMD variant needs no extra kernel modules. `amdgpu` is in the Fedora kernel and is signed for Secure Boot. The host needs only the firmware (`amd-gpu-firmware`) and device access. The ROCm userspace is in the HIP image only. The image sets the kernel argument `iommu=pt` in `/usr/lib/bootc/kargs.d/50-sibyl-amd.toml`. DMA from the GPUs then skips IOMMU address translation, which AMD's ROCm docs recommend for multi-GPU hosts. The cost is that a rogue PCIe or Thunderbolt device can read all memory.

The Intel variant also uses in-kernel drivers (`i915` and `xe`) and only adds the firmware (`intel-gpu-firmware`). It adds `intel-compute-runtime` to the host for device nodes. Its inference image is the Vulkan one, with Mesa ANV. SYCL was named as a second choice and is not built.

The NVIDIA variant runs `os/variants/nvidia.sh` during the image build:

1. It adds RPM Fusion and the NVIDIA Container Toolkit repository.
2. It builds the driver's open kernel modules (`akmod-nvidia`) with `akmods` for the image's kernel. NVIDIA recommends the open modules for Turing and newer GPUs.
3. akmods signs the modules with the project MOK key. CI passes the key as the build secret `mok_key` (the `MOK_PRIVATE_KEY` repository secret). The key exists only inside that one build step, so no image layer holds it. The public certificate is in the image at `/usr/share/sibyl/sibyl-mok.der`.
4. It enables `nvidia-cdi-refresh`, which writes the CDI devices at boot. It sets kernel arguments in `/usr/lib/bootc/kargs.d` that keep `nouveau` off the GPU.

Secure Boot loads the NVIDIA modules only after the host enrolls the MOK certificate once with `mokutil`. [First boot](../getting-started/first-boot.md) gives the steps. The model fit estimate shows `unknown` on NVIDIA and Intel, because their drivers do not report VRAM in sysfs the way `amdgpu` does.

CI builds the NVIDIA and Intel host images only for release tags or with `gh workflow run bootc.yml -f variants=true`, to save runner minutes. The CUDA inference image builds with the others.

#### GPU access from rootless containers

The `sibyl` user is in the `render` and `video` groups. Quadlet passes `/dev/kfd` and `/dev/dri` with `AddDevice=` and keeps the groups with `GroupAdd=keep-groups`. SELinux blocks device access by `container_t` unless the `container_use_devices` boolean is on. `sibyl-selinux.service` sets it at each boot.

#### GPU clocks

A model split across two cards leaves each card idle while the other card works. In auto mode, the amdgpu power firmware drops the shader clock to its lowest level in each of those gaps. On the AMD test host, which has two RX 7900 XTX cards, this cost a third of the generation speed:

| Model | auto (tokens/s) | Level 1 minimum (tokens/s) |
|---|---|---|
| flint-q8_0 | 41 | 61 |
| ornith-1.5-35b-q8_0 | 49 | 71 to 72 |
| qwen3.8-flash-next-reap-288-fn-r1 | 24 to 25 | 31 |

`70-sibyl-amdgpu-clocks.rules` runs `/usr/libexec/sibyl/gpu-clocks` when an amdgpu card appears. The script sets `power_dpm_force_performance_level` to `manual` and `pp_dpm_sclk` to `1 2`, so the shader clock stays between the middle and the top level while the card works. The memory clock stays automatic. An idle card still gates its clocks, so idle power does not change: 17 and 20 W per card with a model loaded, the same as auto. `high` gives the same speed but holds about 75 W per card at idle.

The setting stays through a runtime suspend and through a GPU reset. A reset sends a `change` event with `WEDGED` set, and the rule applies the setting again on that event. The script holds the card awake while it writes, because a suspended card refuses sysfs reads and writes with `EBUSY`. `llama-bench` shows no difference between the two modes, because it sends tokens with no gap. Only `llama-server` shows the gain.

### Inference images

`containers/llama-swap/Containerfile.hip` builds llama.cpp on `rocm/dev-ubuntu-24.04:<ROCm>-complete`. It builds for the Radeon and Ryzen targets that llama.cpp's own ROCm image builds, without the Instinct cards. The runtime stage keeps only the HIP runtime libraries that `llama-server` links against, and the rocBLAS and hipBLASLt kernel files for those targets. The build fails if ROCm has no rocBLAS kernels for a target, because else rocBLAS fails at run time on that card. One target took about 15 minutes to compile on a GitHub runner.

`hardware.HIPTargets` holds the same target list, and a test keeps it in step with `GPU_TARGETS`. `gpu.Detect` reads each AMD card's target from the amdkfd topology in sysfs (`gfx_target_version`, matched to the card by its render node). `PUT /hardware` refuses HIP for a card outside the list. With no `hardware.yaml`, the default backend is Vulkan when GPU 0 is outside the list. The benchmark runs only the backends that every selected card supports. A card whose target is unknown counts as supported.

`containers/llama-swap/Containerfile.vulkan` builds llama.cpp with `GGML_VULKAN=ON` on Ubuntu 26.04. Mesa is the Vulkan driver for AMD (RADV) and Intel (ANV). The image has no ROCm userspace. It uses Ubuntu, not Wolfi, to match the upstream llama.cpp Vulkan build.

`containers/llama-swap-cuda/Containerfile` starts from llama.cpp's own CUDA image (`ghcr.io/ggml-org/llama.cpp:full-cuda-<release>`, pinned by digest), so CI compiles no CUDA. It moves llama.cpp to `/opt/llama`, like the other images. The NVIDIA driver and `libcuda` come from the host through CDI, so the library check allows only `libcuda.so.1` to be missing at build time.

All the images add the llama-swap release binary and run as UID 10001 inside the container.

For a GGUF chat model with [image input](../guides/models.md#use-images-in-chat), Sibyl passes the matching projector to `llama-server` with `--mmproj`. The projector is a companion, not another model or a shard. The automatic context fit counts its weights separately from the language model's tensors. On a layer split the first GPU holds the projector, so it gets fewer layers. Turning image input off removes the projector from both the command and the memory estimate.

The HIP image sets `GPU_MAX_HW_QUEUES=1`. With the default of 4 hardware queues per process, two idle `llama-server` processes on one card kept it 100% busy at its top clock, at 60 to 120 W. With 1 queue, the card idles at 20 W. `llama-bench` on flint-q8_0 gave 61.7 tokens per second generation with 1 queue and with 4. Prompt speed at 512 tokens was about 3% higher with 1 queue.

| Build argument | Default | Purpose |
|---|---|---|
| `LLAMA_CPP_REF` | pinned `bNNNNN` tag | llama.cpp release |
| `LLAMA_SWAP_VERSION` | pinned release | llama-swap release |
| `GPU_TARGETS` | `gfx1030;gfx1100;gfx1101;gfx1102;gfx1150;gfx1151;gfx1200;gfx1201` | RDNA2 (RX 6800 and 6900, PRO W6800), RDNA3 (RX 7000, PRO W7000), RDNA3.5 (Ryzen AI 300, Strix Halo), RDNA4 (RX 9000, AI PRO R9700) |
| `GGML_HIP_RCCL` | `OFF` | RCCL helps only `--split-mode tensor`. Upstream disables it by default. |
| `EDGE0_REF` | pinned commit of `diffsec/Edge0` | The Edge0 engine, HIP image only |
| `STRATA_INKLING`, `STRATA_Q4_LITE`, `STRATA_REF` | pinned release tarballs and commit of `Niko1221/Strata`, each with a SHA-256 | The Strata engines and their server, HIP image only |

### Edge0 models

An Edge0 model is a folder, not a GGUF file. The folder holds a `model.json` with `"family": "Edge0"`, an expert file, and the rest of the pack. The scanner lists the folder as one model with `engine` set to `edge0` (`models.Scan`). llama.cpp cannot run it. The engine is edge0-strata, from the fork `github.com/diffsec/Edge0`. Upstream `Edge0-AI/Edge0` has the kernels for the Radeon RX 7900 matrix cores since PR #224. The fork's `sibyl-main` branch is upstream `main` plus the commits that Sibyl needs and upstream did not merge yet.

The HIP image builds the engine in a stage of its own, for `gfx1100` only, and adds its Python server. `EDGE0_REF` pins the fork's commit. The model's llama-swap command is `containers/llama-swap/edge0-launch.py`. It reads the folder's `model.json`, which is a server configuration for a start from inside the folder, and changes these parts:

- The paths become absolute, and the work directory and the engine log go to `/tmp/edge0/<model>`. The container's root is read-only.
- `--max-context` comes from the model's `ctx_size`. With no setting it is 131072, the value in `model.json` and the value that the engine was measured with.
- `--pool-workers` is removed. The engine then takes the count from the CPU.
- It removes `GPU_MAX_HW_QUEUES` from the engine's environment. The engine waits on the GPU in one stream for a copy in another stream. On one hardware queue the copy never starts, and the first request stops with `verify: timed out at layer 1`.
- On more than one GPU it adds `--resident-experts`, the engine's low-RAM mode: RAM keeps only the experts that no GPU holds. It also adds `--vram-reserve-later-mib 1400`.
- When `model.json` names the 4-bit dense latent file and the folder holds `latent_dense_q8.bin`, it selects the 8-bit file. The engine's fast Radeon kernels for those weights read the 8-bit file only. Edge0 120B names the 4-bit file.
- It sets `STRATA_VERIFY_ALL_RESIDENT=0`. When every expert fits in VRAM, the engine runs a decode window with no call to the CPU. Across two cards that path stopped the first request of Edge0 120B: the first card finished layer 0's router and never started the experts.

The model's layout works as for a GGUF model. A model that spans the selected GPUs runs as a layer split, in a matrix set of its own. A model pinned to one GPU shares the `pinned` set, so a GGUF model on another GPU runs beside it. The other llama-server settings do not apply, and the TUI and the console show only the layout, the context size and the hidden flag. The benchmark and the optimizer refuse an Edge0 model, because both measure llama.cpp.

On one GPU the engine keeps the whole expert file in system RAM and copies experts from there to the GPU. Sibyl counts the size of `experts.bin` plus 6 GiB as the model's RAM (`models.Edge0RAM`), which is 43.3 GiB for Edge0 145B. On the test host that model took 41 GiB of RAM, beside 22.6 GB of VRAM on one card. A model that spans GPUs keeps less, because the cards hold more of the experts: on two 24 GB cards, 28.8 GiB of the 37.3 GiB of experts were in VRAM, 19.6 GiB stayed in RAM, and the process took 30.6 GB. For a span Sibyl counts 65% of the expert file plus 6 GiB (`Model.Edge0RAMOn`), which is 30.3 GiB for Edge0 145B. `POST /models/{id}/load` refuses the load with `422` when `MemAvailable` in `/proc/meminfo` is lower, unless the model already runs. The launcher makes the same check, because a chat request also starts a load, and llama-swap then answers the request with the launcher's message.

On the test host, Edge0 145B (Q3_K) on one RX 7900 XTX in this image, with the Quadlet's restrictions, decoded chat answers at 44.1 to 56.1 tokens per second. It read a 5.3K-token prompt at 1029 to 1201 tokens per second and a 21K-token prompt at 1291. The idle card drew 17 W with the model loaded. A layer split across both cards decoded at 38.1 to 54.6 tokens per second, and it read a 5.3K-token prompt at 317 to 329 tokens per second and a 21K-token prompt at 487. One of the test host's cards is on a PCIe 3.0 x1 link, and the prompt path streams experts to it.

Edge0 120B (Q3_K) has a 26.7 GiB expert file, and two 24 GB cards hold all of it. On one card it decoded at 70.5 to 78.7 tokens per second and read a 6K-token prompt at 1284, with 34 GB of host RAM in use. Across both cards it decoded at 65.4 to 67.1 tokens per second and read a 6K-token prompt at 403, with 19 GB of host RAM in use. The 120B and 145B repositories share five large files with the same SHA-256, 59.6 GB in total. The download does not link them, so each folder holds its own copy.

The span needs each card to read only its own latent weights. Before fork commit `49d5def`, the second card of a split got pointers to the first card's latent weights and token embedding table. A card cannot read another card's VRAM, so the first request never finished. Upstream `main` now gives each stage its own weights. The `sibyl-main` branch adds two commits on top:

- Each card stores the latent D/U weights of its own layers only (upstream PR #326, open).
- The HIP build links `src/core/latent_tables.cpp` (upstream PR #332, open).

On 2026-11-21, Edge0 120B on the test host stopped with `an illegal memory access was encountered` (in `dequant launch` or `prefill copy_i32`) on some requests. The old engine (`7777bc6`) and the engine at upstream `main` both did it, on one card and across two cards. llama-swap starts the engine again on the next request. The cause is not known.

The download picker offers an Edge0 repository as one variant, the whole folder (`hf.Client.Edge0Variant`). A repository counts as Edge0 when `model.json` and `experts.bin` are at its root. The variant leaves out the `assets` folder and hidden files, and its fit is `split` when the host's total RAM holds the model, or `no`. The download keeps the subfolders. Hugging Face gives a SHA-256 for LFS files only, so the download checks each small file against its Git blob ID, which is the SHA-1 of `blob <size>`, a zero byte, and the content. The commit pins both kinds of file.

Only the Q3_K folders run. The NVFP4 folders need kernels that the fork has for CUDA only, and Sibyl does not stop a download of one.

### Strata models

A Strata model is one `.strata` pack from the Strata project (`github.com/Niko1221/Strata`, MIT). The `strata-engine` organization on Hugging Face publishes the packs. llama.cpp cannot run them. Sibyl runs three families:

| Family | Repository | Engine | Packs |
|---|---|---|---|
| `inkling` | `strata-engine/Inkling-2-Mini-Strata` | `strata-inkling` | `Inkling-2-Mini-SQ-10`, `-SQ-15`, `-SQ-20` |
| `qwen4` | `strata-engine/Qwen4-35B-A3B-Strata` | `strata` | `Qwen4-35B-A3B-Compact`, `-Balanced`, `-Ultra` |
| `nemochonk` | `strata-engine/NemoChonk-Nano-95B-A7B-Preview-Strata` | `strata-nemochonk` | `NemoChonk-Nano-95B-A7B-Compact`, `-Ultra` |

Hy4-Flash is not supported. Its engine needs 64 GiB of RAM and a 67.6 GB Engram file, and the test host has 62 GiB. The DFlash2 drafter for Inkling (`strata-engine/Inkling-2-Mini-DFlash2`) is not wired in yet.

The scanner lists each pack as one model, with `engine` set to `strata` and `family` set to the family (`models.Scan`, `models.StrataFamily`). The file name decides the family. The other `.strata` files of a repository, such as Vision, MTP and Engram, are parts of a model and are not listed. A GGUF file in a folder that holds a pack is also a part, such as the Qwen4 PLE table, so the scanner does not list it as a llama.cpp model.

Sibyl uses the project's prebuilt engines for RX 7900 cards. The `strata-dl` stage of `Containerfile.hip` downloads one tarball for each engine and the server source, and checks their SHA-256 digests. A Strata release ships only the engines that changed, so each package has its own release tag. `STRATA_REF` pins the server's commit. Each tarball holds its own HIP runtime. The server has its own venv in `/opt/strata/venv`, from the project's `terminal/requirements.txt`.

The model's llama-swap command is `containers/llama-swap/strata-launch.py`. It writes the server configuration to `/tmp/strata/<model>` and replaces itself with `serve/server.py --engine strata`:

- The server listens on loopback. Its `allowed_hosts` includes `llama-swap` because llama-swap forwards `Host: llama-swap:8080` from the router and the System API.
- `inkling` runs `strata-inkling --native <pack> --max-context <ctx>`. The server builds the tokenizer from `tokenizer.json` and `chat_template.jinja` beside the pack.
- `qwen4` uses the main `strata` engine. On first load Strata converts the dense weights, tokenizer and any MTP head for that engine. It reads experts from the original pack and the n-gram table from the PLE file. The conversion runs offline in `/app/.cache/strata`, not in the read-only model folder or the small `/tmp` filesystem. Stack aliases share the conversion.
- Inkling reads the native vision pack directly. For Qwen4 the launcher converts the vision pack for Strata's CPU image reader. Neither family needs a separate projector download.
- `nemochonk` uses one GPU with cold experts in host RAM or on disk. It reads the Tekken tokenizer beside the pack and uses the CPU for images. Sibyl builds the native HIP pack engine with support for two interleaved chats and optional INT8 keys and values. Each chat has its own cache, recurrent state and prefix checkpoints.
- With two NemoChonk slots, short background requests such as command approvals prefer a spare slot over a long chat. A continuation that matches at least half the saved history prefers the longest matching slot. Otherwise the server replaces the smaller idle cache first. A retry can wait up to five seconds for its own disconnect to drain. It can reuse committed checkpoints, not a half-read chunk. For images only the exact text before the first image is reusable in memory. Streaming chat clients can request `sibyl_progress: true` for separate cached, newly read and total prompt counts. Progress frames have empty `choices` and are not assistant messages.
- To reuse text across engine restarts, add `--persistent-cache` to the model arguments for two Dynamic NemoChonk slots. After idle time Sibyl saves a checkpoint just before the prompt ends. It can reuse an exact prefix for the same alias, pack, tokenizer, engine and cache settings. Image requests and speculative summaries are not saved. A missing, damaged or incompatible snapshot falls back to normal prompt reading.
- Snapshots share an 8 GiB budget in the llama-swap cache volume under `strata/snapshots`. Allow extra space for one temporary snapshot. The directory also holds the encryption key: treat the volume like conversation history, not a public model download. Removing the directory while the engine is stopped clears the cache. Removing the option stops future use but does not delete old snapshots.
- A client can ask `GET /v1/models?sibyl_prepare=<stack>` for `sibyl_prepare.version=1` on the stack entry before sending `sibyl_prepare: true` on a speculative chat request. It uses a spare slot only, never a long parked conversation. Foreground work can interrupt it. A conflict, interruption or unavailable capability means the client should skip preparation and keep the original history.
- NemoChonk constrains tool arguments to JSON while generating, then checks the tool names and arguments against the tools offered for that turn. Streaming clients receive a parallel group only after the whole group passes. If a call fails validation and there is room, Strata asks for one correction within the original output limit. A second failure returns a rejection instead of raw tool syntax. Truncated calls never run. Tool schemas must be self-contained; use local `$ref` fragments rather than external references.
- If NemoChonk prints a tool call as ordinary text, Strata withholds it rather than executing it. A standalone call gets one fresh generation using the native tool opener. A call-like suffix after prose is not enough to force an action. The engine's `/metrics` reports `tool_native_calls` (validated calls), `tool_literal_markup` (withheld attempts), `tool_validation_failures`, `tool_markup_retries` and `tool_recoveries` (successful retries) per request and in `totals`. These counters contain no tool arguments.
- `strata_kv` selects a single cache format. Unlike llama.cpp, Strata does not take independent K and V settings.
- `strata_prefill` sets NemoChonk's fixed prompt chunk in tokens. The model form offers Automatic (the engine's GPU default), 2048, 4096 and Dynamic. Dynamic sets `strata_dynamic_prefill` instead of a fixed width. The engine shares one temporary workspace across prompt readers and returns it to the expert cache before decoding. Stacks inherit the choice and need a matching measurement.
- The context comes from the model's `ctx_size`. With no setting it is 32768 (`models.StrataDefaultContext`).
- It removes `GPU_MAX_HW_QUEUES` from the environment, for the same reason as for Edge0.
- On two GPUs, `inkling` gets a list of GPUs for expert parallelism. Qwen4 and NemoChonk run on one GPU, so the generator places a spanning model on GPU 0 and reports it.

The Strata load check budgets for the Qwen4 PLE table and, with image input, twice the vision file size for the CPU reader. It leaves another 2 GiB free. The load route and the launcher refuse a load when `MemAvailable` is lower. The TUI and the console offer the layout, context size, KV cache format, parallel requests, sampling defaults, hidden flag and, when the vision pack is installed, image input. The benchmark and the optimizer refuse a Strata model.

The download picker offers one variant for each pack at the root of a Strata repository (`hf.strataVariants`). A variant holds the pack, the JSON and Jinja files at the root and in `tokenizer/`, the matching vision pack if present and, for `qwen4`, the Q4 PLE table and the MTP head. A Qwen4 pack without the table or MTP head is not offered. The fit estimate budgets for the vision weights and the reader's working memory. The search asks Hugging Face for the `gguf` and the `strata` tags.

On the test host, before the move to the main Qwen4 engine, at 32768 tokens of context:

| Model | GPUs | Prompt | Decode |
|---|---|---|---|
| Inkling-2-Mini-SQ-20 | 1 | 4825 tokens at 2174 tok/s | 67.7 to 79.6 tok/s |
| Inkling-2-Mini-SQ-20 | 2 | 24 tokens | 66.4 tok/s |
| Qwen4-35B-A3B-Balanced with MTP | 1 | 4233 tokens at 2114 tok/s | 90.1 to 106.0 tok/s |

For comparison, the GGUF `Inkling-2-Mini-IQ4_NL` in llama.cpp on one card read the same 4825-token prompt at 702 tok/s and decoded at 26.2 tok/s.

The base images are plain `FROM` lines, so Dependabot can update them. The HIP build uses `docker.io/rocm/dev-ubuntu-24.04:7.2.4-complete`. Upstream llama.cpp tests ROCm 7.2.x, and ROCm 7.14 is a benchmark candidate. Dependabot leaves the ROCm and Ubuntu major and minor releases alone, because a new release changes the llama.cpp build. A maintainer moves them by hand after a benchmark.

### Multi-GPU

llama-swap uses the `matrix` router. The matrix lists the model combinations that can run at the same time. Models pinned to different cards form one set, and a model that spans both cards forms a set on its own. When a request arrives, llama-swap evicts the models outside the cheapest set that contains the requested model. The System API generates the sets from the layout of each model.

The `capacity` router, which tracks VRAM per card, is on llama-swap `main` but not in release v266. A v266 binary rejects it with `unknown router "capacity" (valid: group, matrix)`. When a release includes it, the System API can switch to it.

| Layout | llama-server flags | Pools used |
|---|---|---|
| Span both cards | `--split-mode layer --device ROCm0,ROCm1` | `gpu0` and `gpu1` |
| Pin to card 0 | `--split-mode none --device ROCm0` | `gpu0` |
| Pin to card 1 | `--split-mode none --device ROCm1` | `gpu1` |
| Tensor parallel (experimental) | `--split-mode tensor -fa on -ctk f16 -ctv f16` | `gpu0` and `gpu1` |

The table uses HIP device names, from the AMD test host. The other backends work the same way. Device names differ per backend: `ROCm0` for HIP, `CUDA0` for CUDA and `Vulkan0` for Vulkan. The System API writes the llama-swap configuration, so it fills in the right names.

The System API also writes the backend drop-in (`internal/llamaswap` `DropIn`). The drop-in picks the image, the GPU devices and the variable that limits the visible GPUs:

| Backend | Devices | Visibility variable |
|---|---|---|
| HIP | `/dev/kfd` and `/dev/dri` | `HIP_VISIBLE_DEVICES` |
| Vulkan (AMD and Intel) | `/dev/dri` | `GGML_VK_VISIBLE_DEVICES` |
| CUDA | CDI device `nvidia.com/gpu=all` | `CUDA_VISIBLE_DEVICES` |

The System API learns the variant from `SIBYL_GPU_VARIANT`, and accepts only that variant's backends.

The HIP image also holds a Vulkan build of `llama-server` in `/opt/llama-vulkan`, so each model on an AMD host can use either backend (`hardware.ModelBackends`). A model with `backend: vulkan` runs `/opt/llama-vulkan/bin/llama-server` with `Vulkan` device names. Its llama-swap entry sets `LD_LIBRARY_PATH=/opt/llama-vulkan/lib`, because the ggml libraries of both builds have the same names. The HIP drop-in sets `GGML_VK_VISIBLE_DEVICES` as well as `HIP_VISIBLE_DEVICES`. The final stage of the HIP image is Ubuntu 26.04 for Mesa 26.2. On two RX 7900 XTX, the b13082 Vulkan build generated 87.6 tokens per second on Qwen4-35B-A3B `Q8_0` with Mesa 26.2, and 80.2 with the Mesa 25.2 of Ubuntu 24.04. The HIP build gave 64.9. The ROCm, Edge0 and Strata binaries come from Ubuntu 24.04 stages and run on 26.04.

`--split-mode tensor` is experimental upstream, and upstream gives no performance guarantee outside CUDA (`docs/multi-gpu.md` in llama.cpp). The benchmark decides if it beats `layer` on two 7900 XTX cards.

### System API

The System API is a Go service (`cmd/sibyl-api`, `internal/`). It runs in a container with no access to the systemd bus, so SELinux confinement stays on. It reads and writes only these directories:

| Host path | In the container | Content |
|---|---|---|
| `/var/lib/sibyl/config` | `/config` | `hardware.yaml`, `models.yaml`, `llama-swap/config.yaml` |
| `/var/lib/sibyl/models` | `/models` | GGUF files |
| `/var/lib/sibyl/run` | `/run/sibyl` | Request queue and `status.json` |
| `/var/lib/sibyl/home/.config/containers/systemd/llama-swap.container.d` | `/quadlet` | `backend.conf`, which overrides the image default |

Each change to the hardware or to model settings runs an apply. The apply regenerates the llama-swap configuration, and llama-swap reloads it without a restart. llama-swap polls the file with `stat`, so the configuration is mounted as a directory. A single-file bind mount keeps the old inode after an atomic rename. If the backend or the GPU set changes, the apply also rewrites `backend.conf` and queues a reload and a restart.

Extra llama-server arguments must match `^[A-Za-z0-9_.,:=/+-]+$`. Flags that Sibyl sets, such as `--model`, `--port` and `--device`, are rejected.

The [System API reference](../reference/system-api.md) lists every route.

### Host agent

The host agent (`/usr/libexec/sibyl/agent`) is the only path from a container to systemd. It runs as the `sibyl` user.

1. The System API creates an empty file named `<timestamp>.<action>.<unit>` in the request queue.
2. The `sibyl-agent.path` user unit starts the agent.
3. The agent accepts `restart` for one of the six Sibyl units (`llama-swap`, `router`, `open-webui`, `caddy`, `arcane`, `system-api`), `reload.all` (a `systemctl --user daemon-reload`), and `bench.<model>` (see [Benchmark](#benchmark)). It deletes every request.

The `sibyl-status.timer` writes the unit states to `status.json` every 15 seconds.

### Privileged host actions

The setup wizard changes the hostname, the network and the login accounts. Model pools and host updates also need root. The System API runs as `sibyl`, so a second agent, `sibyl-hostd` (`cmd/sibyl-hostd`, `internal/hostd`), runs as root and does these actions.

1. The System API writes one JSON request per file into `/var/lib/sibyl/run/host`. It checks the request with the same rules as `sibyl-hostd` first, and returns 422 for a bad request.
2. `sibyl-hostd.path` starts `sibyl-hostd.service`. The agent reads each request without following symlinks, deletes it, and checks it again. Only the agent's checks protect the host.
3. The agent runs fixed commands with arguments, never a shell string. The account and network actions use `hostnamectl`, `nmcli`, `busctl`, `useradd`, `usermod`, `userdel`, `runuser` and `restorecon`. The pool, update and password actions use commands such as `cryptsetup`, `systemd-cryptenroll`, `mkfs.xfs`, `mount`, `umount`, `systemctl` and `unix_chkpwd`.
4. It writes a result to `/var/lib/sibyl-host/out/results/<id>.json` and the host state to `/var/lib/sibyl-host/out/state.json`. The System API mounts that directory read-only, and waits up to 45 seconds for the result. A request that takes longer returns an ID, and the System API reports the result later.

The rules keep root out of reach of the System API. Any process that runs as `sibyl` can queue requests, and that includes Arcane and the containers it starts.

- Accounts go into `sibyl-operators` only, never into `wheel`. An operator can run `sibyl`, but not `sudo`.
- The agent changes and deletes only the accounts that it created. It records them in `/var/lib/sibyl-host/managed-users.json`, which only root can read. `root`, `admin`, `sibyl` and other system names are refused.
- The agent refuses to change or delete an account in `wheel`, even one on its managed list.
- SSH keys must be `ssh-ed25519`, ECDSA, security-key types, or RSA of 2048 bits or more. Key options such as `command=` are refused. The account itself writes its `authorized_keys` through `runuser`, so a symlink in its home cannot redirect a write by root.
- `PUT /host/users/{name}` can also take keys from `https://github.com/<user>.keys`.
- Deleting an operator also deletes its home directory.

A network change runs inside a NetworkManager checkpoint. If no confirm arrives in 120 seconds (30 to 600 can be set), NetworkManager restores the old configuration by itself. A wrong address therefore cannot lock out a remote user. The user reconnects at the new address and confirms the change (`POST /host/network/confirm`). Only IPv4 on ethernet interfaces is supported. The NetworkManager dispatcher then starts `sibyl-tls.service`, which issues a new server certificate for the new address (see [Security](#security)).

`sibyl-hostd-state.timer` rewrites the state every 5 minutes, so accounts added by hand also show.

The web console's password check uses a second, in-memory queue of `sibyl-hostd`. The [web console design](web-console.md#the-password-check) describes it.

### Online updates

A host updates from the registry through three `sibyl-hostd` actions. The `sibyl-hostd` unit has no network, so each action starts a unit that runs bootc:

| Unit | Command |
|---|---|
| `sibyl-upgrade-check.service` | `bootc upgrade --check` |
| `sibyl-upgrade.service` | `bootc upgrade` |
| `sibyl-upgrade-reboot.service` | `bootc upgrade --apply` |

Each unit rewrites the host state when it ends. The state holds the booted, staged and available versions from `bootc status`, and the state of each unit. The update keeps the image and the signature policy of the booted deployment, and the request cannot name another image. The TUI Status screen and the web console Status page have the same controls. [Updates](../guides/updates.md) tells the owner how to use them.

### Model downloads

The download manager (`internal/download`) runs one job at a time. Each job pins a commit, so every file comes from one revision even if the repository changes during the download.

1. The job checks that the disk has room for the rest of the download plus 2 GiB.
2. Files go to `/models/.partial-<job>/`. The model scanner skips hidden folders, so a half-downloaded model is never listed.
3. A dropped transfer resumes with an HTTP Range request. An attempt that receives no data for 2 minutes is retried, up to 10 times.
4. Each file must match the SHA-256 that Hugging Face records for it. A file that fails is deleted.
5. The folder is renamed to `/models/<variant>/`, with a `.sibyl-source.json` that records the repository, commit and digests. The API then regenerates the llama-swap configuration.

Jobs are saved in `/config/downloads.json` and resume after a restart.

Gated and private repositories need a Hugging Face access token. The System API checks the token with Hugging Face's `/api/whoami-v2`. It stores the token in `/config/hf-token` with mode 0600, and the account name in `/config/huggingface.json`. Searches, repository listings and downloads use it at once, with no restart. A gated model also needs its terms accepted on huggingface.co with the same account. When Hugging Face refuses a request, the error says so. The download then fails at once instead of retrying, so a retry resumes it after the fix. [Models](../guides/models.md) tells the owner how to sign in.

The fit estimate first compares the file size with the VRAM of the selected GPUs, less 2 GiB per GPU for the KV cache. When the file does not fit, the System API reads the tensor index of each GGUF file with one range request (`hf.Client.Weights`). llama.cpp keeps the input layer in system RAM, so only the other tensors count against VRAM (`models.SplitTensors`). A model with a large embedding table can then rate `gpu`. An example is the per-layer table of Qwen4, which `unsloth/Qwen4-35B-A3B-GGUF` keeps in a second file. Its `Q8_0` has 37.7 GB of GPU weights and a 22.3 GB table. A table larger than half of the system RAM rates `no`. If the index cannot be read, the file size decides. `split` means the model needs system RAM as well.

### Model settings

Each model has typed settings in `models.yaml`. The System API checks every value, and the generator turns the settings into llama-server flags. The TUI, the web console and any other client edit these fields through `PUT /models/{id}`. They never edit flags. The [configuration reference](../reference/configuration.md) lists every field.

| Setting | llama-server flag | Allowed values |
|---|---|---|
| `layout` | `--split-mode`, `--device` | `span` or `gpu:N` |
| `ctx_size` | `--ctx-size` | 0 (Sibyl fits it to the GPUs) or more |
| `fit` | `--ctx-size`, `--cache-type-k`, `--cache-type-v` | `quality` (default) or `context` |
| `preset` | `--temp`, `--top-k`, `--top-p`, `--min-p` | `general`, `coding`, `agentic`, `writing` |
| `sampling.temperature` | `--temp` | 0 to 5 |
| `sampling.top_k` | `--top-k` | 0 to 1000 |
| `sampling.top_p` | `--top-p` | 0 to 1 |
| `sampling.min_p` | `--min-p` | 0 to 1 |
| `sampling.repeat_penalty` | `--repeat-penalty` | 0 to 5 |
| `sampling.presence_penalty` | `--presence-penalty` | -2 to 2 |
| `speculative.types` | `--spec-type` | `none`, `draft-simple`, `draft-eagle3`, `draft-mtp`, `draft-dflash`, `draft-dspark`, `ngram-simple`, `ngram-map-k`, `ngram-map-k4v`, `ngram-mod`, `ngram-cache` |
| `speculative.draft_model` | `--spec-draft-model` | The ID of another installed model |
| `speculative.draft_max`, `draft_min` | `--spec-draft-n-max`, `--spec-draft-n-min` | 1 to 64, and 0 to 64 |
| `speculative.ngram_mod_min`, `ngram_mod_max` | `--spec-ngram-mod-n-min`, `--spec-ngram-mod-n-max` | 1 to 64 |
| `kv_cache.type_k`, `type_v` | `--cache-type-k`, `--cache-type-v` | `f32`, `f16`, `bf16`, `q8_0`, `q4_0`, `q4_1`, `iq4_nl`, `q5_0`, `q5_1` |
| `moe.cpu_layers` | `--n-cpu-moe`, or `--cpu-moe` for -1 | -1 (all layers), 0 (off), or 1 to 4096 |
| `moe.cache_mib` | `--moe-cache-mib` | 0 (off) to 1,048,576, and only with `moe.cpu_layers` |
| `parallel` | `--parallel` | See [Context size and memory estimate](#context-size-and-memory-estimate) |
| `tensor_split` | `--tensor-split` | The share of the layers on each GPU of a spanning model |
| `backend` | The `llama-server` build | `hip` or `vulkan` on the HIP image. Empty uses the hardware backend. |
| `reasoning` | `--chat-template-kwargs` | A value of the variable that the model's chat template reads |
| `lora` | `--lora`, then `--lora-init-without-apply` | Up to 8 installed LoRA adapters, each with a scale from 0 to 4. See [LoRA adapters](#lora-adapters). |

The flag names and the `--spec-type` values come from llama.cpp b11889, and llama.cpp b13082 still takes each of them. A llama.cpp upgrade must recheck them, because llama.cpp renames speculative flags between releases.

- Sampling settings are server defaults. A client can still override them per request through the OpenAI API.
- The types `draft-simple`, `draft-eagle3`, `draft-dflash` and `draft-dspark` need `draft_model`. `draft-mtp` uses the model's own multi-token prediction layer, and the `ngram-*` types need no second model.
- If a draft model is deleted, the generator turns speculative decoding off for the models that used it, and reports an issue. The model itself keeps running.
- Raw `args` cannot set a flag that has a typed setting, so each value has one source.
- The sampling fields show the model file's recommendation, or llama.cpp's default, as their placeholder. llama-server applies the file's values when a setting is empty. `/props` on the test host reported the file's temperature 1.0 and top-k 20.
- `reasoning` follows the model's chat template. The variable and its values differ by model family, so Sibyl reads them from the template in the GGUF file (`internal/models/reasoning.go`). An empty setting leaves the template's default.

### Drafters

A DFlash or EAGLE-3 drafter is trained to draft tokens for one target model. It has its own GGUF architecture (`dflash` or `eagle3` in llama.cpp b11889), and llama-server loads it with `--spec-draft-model` inside the target's process. The System API marks a model with one of these architectures as a drafter (`Meta.DraftOnly`). llama-swap, the router and the Ollama list leave it out, so no client can call it alone.

The finder (`GET /models/{id}/drafters`, `internal/api/drafters.go`) starts from the model's download record, or else from `general.base_model.*.repo_url` in its file. It follows `base_model` on the model cards, up to six repositories, and tries the source name without `-GGUF`, because many GGUF repositories have no `base_model`. For each repository, it asks Hugging Face for GGUF repositories whose card names it as a base model and whose name matches `dflash` or `eagle3`. A drafter one step or less above the source is a `model` match. One further up is a `base` match.

Sibyl tests a drafter before the owner turns it on (`POST /models/{id}/drafter-test`). On the AMD test host, with the Q8_0 file of `z-lab/Qwen3.8-27B-DFlash2-GGUF`, `draft_max` 7, and a context of 131,072 tokens:

| Target, Q8_0 | Prompt | Without (tokens/s) | With (tokens/s) | Drafted tokens kept |
|---|---|---|---|---|
| `unsloth/Qwen3.8-27B-GGUF` (the base model) | code | 24.2 | 93.4 to 93.7 | 499 of 694 |
| `unsloth/Qwen3.8-27B-GGUF` | prose | 24.2 | 46.3 | 395 of 1428 |
| A finetune of Qwen3.8-27B (TURBO-Fable-Cold-Fusion NEO-CODER) | code | 23.4 | 20.2 | 149 of 3122 |
| The same finetune | prose | 23.5 | 18.5 | 108 of 3409 |

A drafter for the base model made this finetune slower, so the finder labels `base` matches, and the result of the test decides.

The drafter shares the target's GPUs. The fit takes its GPU weights and `DraftOverhead` (1 GiB) off the budget, and reports the sum as `draft_bytes`. With the DFlash2 drafter at 4 slots, llama-server logged 1,951 MiB of weights, a 170 MiB cache (a 2,048-token window in all 5 layers) and 870 MiB of compute buffers. The drafter put most of its weights on the first GPU and most of its compute buffer on the last, so the tensor split holds the weights on the first GPU and the overhead on the last.

#### Recurrent state

A hybrid model such as qwen35 keeps a recurrent state for each sequence in its recurrent layers, as well as a KV cache in its attention layers. The state does not grow with the context. Each recurrent layer keeps (`ssm.conv_kernel` - 1) x (`ssm.inner_size` + 2 x `ssm.group_count` x `ssm.state_size`) f32 elements of convolution state and `ssm.state_size` x `ssm.inner_size` of SSM state (`Meta.RecurrentElems`). llama-server runs 4 sequences when `--parallel` is not set. The draft types `draft-mtp`, `draft-eagle3`, `draft-dflash` and `draft-dspark` keep `draft_max` more copies of each state, so that a rejected draft can be undone (`need_n_rs_seq` in llama.cpp `common/common.h`, 3 by default). The fit takes the state off the budget and reports it as `recurrent_bytes`.

On Qwen3.8-27B (48 recurrent layers), the state is 598 MiB with 4 sequences, and 4,788 MiB with DFlash at `draft_max` 7. llama-server logged "R (f32): 180.00 MiB, S (f32): 4608.00 MiB" for the second case. Before the fit counted the state and the drafter's overhead, it gave the model 217,088 tokens with the drafter, and the load failed with `cudaMalloc failed: out of memory`. It now gives 131,072 tokens and a split of 20644,20007. With the embedding model also loaded, the GPUs then had 1,768 and 1,166 MiB free, and generation ran at 91.8 tokens per second.

### LoRA adapters

A LoRA adapter is a GGUF file with `general.type` `adapter` and `adapter.type` `lora`. It holds a pair of small matrices, `<tensor>.lora_a` and `<tensor>.lora_b`, for each base tensor that it changes. The System API marks such a file as an adapter (`Model.Adapter`). Like a drafter, it is a part of another model, so llama-swap, the router and the Ollama list do not serve it alone.

A model's `lora` settings list its adapters. The generator gives llama-server one `--lora <path>` for each adapter, in the order of the list, and then `--lora-init-without-apply`, so every adapter starts at scale 0. llama-server in b13082 reads a request's `lora` field, `[{"id": N, "scale": S}]`, and runs each adapter that the field leaves out at 0. The System API writes each adapter's position and scale to the router's `models.json`. The router turns a request for `<model>+<adapter>` into that field. One loaded model can therefore serve each agent harness with its own adapter, and no reload is necessary. llama-server does not batch together requests with different adapters.

`--lora` splits its value at commas, and a quote or a space breaks the llama-swap command line. The generator drops all the adapters of a model if one path has such a character, if one adapter is missing, or if the model runs on an engine other than llama.cpp. It drops all of them so that a position in `models.json` never points at the wrong adapter.

llama.cpp refuses to load a model with an adapter that does not match it (`llama_adapter_lora_init_impl` in `src/llama-adapter.cpp`), and a failed load takes the whole model down. `Meta.CheckLoRA` (`internal/models/lora.go`) runs the same checks from the file headers before a save. The architectures must be equal. Each tensor name must end in `.lora_a` or `.lora_b`, and each pair must be complete. The shapes must match the base tensor, with `token_embd` the other way round. `PUT /models/{id}` refuses an adapter that fails a check with `422`. The configuration drops an adapter that fails later, for example after the model file changes, and reports an issue.

The finder (`GET /models/{id}/adapters`, `internal/api/lora.go`) follows the model's lineage like the drafter finder. For each repository, it asks Hugging Face for GGUF repositories with `base_model:adapter:<repo>`, most downloaded first. Hugging Face takes this relation from the card's `base_model_relation`, which the author sets. Some of these repositories also hold full models with the adapter merged in, so `general.type` in the downloaded file decides. A repository with the `harness-adapter` tag holds an adapter that was trained inside an agent harness, such as Pi or Hermes Agent.

The adapters share the model's GPUs. The fit takes their GPU weights off the budget and reports the sum as `adapter_bytes`.

### Context size and memory estimate

`GET /models` includes each model's GGUF metadata (`internal/gguf`, `models.ReadMeta`): the architecture, the native context, the per-token KV cache elements, and the sampling defaults in `general.sampling.*`. The System API caches it by file size and modification time. The reader reads only the header, and refuses lengths over fixed limits.

#### The automatic context

With no `ctx_size`, Sibyl fits the context to the GPUs that the model's layout uses (`models.FitContext`, called from the apply).

- The budget is 92% of their VRAM less the weights on the GPUs.
- The weights on the GPUs are the tensors of every shard except the input layer (`token_embd`, `per_layer_token_embd`, `position_embd`, `token_types`), because llama.cpp keeps the input layer in system RAM. A model with no `output.weight` gets a GPU copy of `token_embd`, so that copy counts.
- The sizes come from the tensor offsets in the GGUF header (`gguf.Tensors`). When a shard cannot be read, the fit uses the file size.
- With `fit: quality`, the fit keeps the KV cache types (f16 by default). It takes the native context if it fits, else the largest multiple of 4,096 tokens that fits.
- With `fit: context` and no cache types set, it tries f16, then `q8_0`, then `q4_0`. It takes the first that reaches the native context, or else the one that gives the most tokens.
- A `ctx_size` or cache type that the owner sets is kept.

The chosen values go into the llama-swap command line and the router's `models.json`, and `GET /models` reports them as `fit`. `models.yaml` keeps only the owner's choices, so a GPU change refits. Before 2026-10-29, an empty `ctx_size` meant the native context. That is often 262,144 tokens, and it often spilled into system RAM.

#### Embedding models

Embedding models stay loaded next to every chat model (see [Multi-GPU](#multi-gpu)), so the fit reserves their memory first (`effectiveAll` in `internal/api`). An embedding model with no `ctx_size` gets 8,192 tokens (`models.EmbeddingContext`) instead of its native context. On the test host, `qwen3-embedding-0.6b-q8_0` used 4.8 GB of VRAM at its native 32,768 tokens. The estimate of weights plus 32,768 tokens of context gave 4.6 GB.

The fit subtracts each embedding model's weights and context from the budget of its GPU. A model that spans GPUs then gets a `--tensor-split` in proportion to what each GPU has left, in MiB (`models.SplitFor`). Without a fixed split, llama.cpp splits by the free memory at load time. If the chat model loads before the embedding model, the split is even and the embedding model's GPU overflows. On 2026-10-30, flint-q8_0 failed to load at 135,168 tokens with `cudaMalloc failed: out of memory` on GPU 0, because the fit did not count the 4.8 GB on GPU 1. An owner's `tensor_split` is kept.

#### Parallel slots

Strata defaults to one slot. Sibyl accepts up to 64 slots for Inkling, 8 for Qwen4 and 2 for NemoChonk. Context is per request, not divided by the number of slots. A stack can override each member's slot count and the chat member's sampling defaults independently of the model's own settings.

`parallel` sets llama-server's `--parallel`: the number of requests that it answers at once. The slots share one KV cache, so `--ctx-size` is the context of all slots together. With `parallel` set and no `ctx_size`, the fit aims for the native context for each slot, and else the largest multiple of 4,096 tokens per slot that fits. `GET /models` reports `slots` and `slot_ctx`. The router's `models.json` gets `slot_ctx` as the local context, because a request is sure of only its share when every slot is busy. With no `parallel`, llama-server picks its own slot count, and the router uses the whole context.

#### The memory estimate

The TUI's context field shows what Sibyl chooses and an estimate of the GPU memory for the context and KV cache types. It says when the total passes 92% of the VRAM of the GPUs that the model's layout uses. llama.cpp then keeps the rest in system RAM.

On the test host, the 63.3 GB FN-R1 quant of Qwen3.8-Flash-Next REAP-288 runs fully on two 24 GB GPUs at 262,144 tokens with a `q8_0` cache, and uses 44.5 GB of VRAM. Its `per_layer_token_embd` table is 26.8 GiB and stays in system RAM, so 31.6 GiB of weights go to the GPUs.

The estimate per token is the sum of:

- the K and V elements of every layer that keeps a full-length cache, at the cache type's size (recurrent layers, sliding-window layers and multi-token prediction layers are left out),
- the same elements again for each extra pass of a looped layer, because each pass keeps its own cache (`loop.start`, `loop.end` and `loop.count` of `inkling2_loop`),
- the sparse attention indexer, if the model has one, in f16,
- 8 KiB of compute buffer, or for a model with a relative-position bias (`Meta.MaskHeads`), 8 bytes for each attention head plus 6, times the micro-batch size,
- for a quantized cache, 4 bytes for each K and V element of the largest layer. A model with a relative-position bias does not pay this term.

These terms come from measurements on the test host (llama.cpp b11889, ROCm): the VRAM change between a 32,768 and a 131,072 token context. The estimate matched six of seven measurements within 0.4%, across a dense model, a hybrid model, and a sliding-window model at f16, q8_0 and q4_0. It was 3% low on a model with compressed attention layers. `internal/models/meta_test.go` holds the measured values.

Inkling 2 Mini (`inkling2_loop`) gave the looped-layer term and the mask term, on llama.cpp b12600 with one RX 7900 XTX. llama.cpp gives each of its 24 attention heads its own mask, so the compute buffer grows with the context and with the micro-batch. The measured cost was 133,978 bytes per token at f16 and 118,616 at q8_0 with the default micro-batch of 512. It was 83,350 at a micro-batch of 256 and 235,206 at 1,024. The estimate is within 0.2% of each. A 65,536-token context at f16 did not load on a 24 GB GPU.

### Mixture of Experts offload

A Mixture of Experts (MoE) model routes each token through a few of its experts, so most expert weights sit idle at any time. The `moe` settings keep the expert weights in system RAM and give the GPUs the rest of the model. A MoE model that is larger than the VRAM then runs with its attention layers and KV cache on the GPUs. The setting names and flags come from llama.cpp b11889 (`common/arg.cpp`).

- `moe.cpu_layers` keeps the routed experts of the first N layers in system RAM, and -1 keeps all of them there. The expert tensors are those that match `blk.N.ffn_(up|down|gate|gate_up)_(ch|)exps`. Shared experts stay on the GPUs. A looped model takes only the layers before its loop (`Meta.CheckMoE`). On the test host, Inkling 2 Mini, which loops from layer 6, answered correctly with the experts of 4, 5 and 6 layers in system RAM. At 7 and 8 layers it answered with a line of question marks, with and without the cache. At 12 layers and at all layers it did not load, because the compute buffer took 10,218 MiB and 18,250 MiB.
- `moe.cache_mib` is a GPU cache for the experts in system RAM. llama.cpp copies each expert that a token picks into the cache, and keeps the most used ones there (`src/llama-moe-cache.cpp`, a segmented LRU). An expert that is in the cache runs on the GPU. One that is not runs on the CPU. With two GPUs, llama.cpp splits the cache like the layers.

The experts in system RAM stay memory-mapped from the model file. llama.cpp reads the whole file once at load, but the pages are clean, so the kernel can drop them. When RAM is short, the kernel drops the experts that go unused, and reads an expert back from disk when the router picks it again. A model larger than the RAM then still runs, at the speed of the disk for the experts that miss. A `--load-mode` of `mlock` or `none` in `args` turns this off. Every expert then stays in RAM.

The context fit counts the moved experts out of the GPU weights, and counts the cache in (`models.Meta.VRAMWeights`). The cache counts up to the size of the experts in system RAM, because llama.cpp gives it no more slots than that. A larger cache therefore gives a shorter automatic context. `GET /models` reports each model's `expert_count` and the expert bytes of each layer (`expert_layer_bytes`).

The System API refuses `moe` settings for a model file with no `expert_count`, because llama.cpp fails to load a dense model with a MoE cache. The TUI shows the Mixture of Experts group only for a MoE model, and its description gives the size of the experts that stay in system RAM. llama.cpp turns off pipeline parallelism with a MoE cache, and refuses a cache with `--split-mode tensor`, which Sibyl does not use.

### Benchmark

`POST /models/{id}/benchmark` compares the backends on one model.

1. The host agent unloads llama-swap's models.
2. It runs `llama-bench` on the selected GPUs, in the image of each backend that the variant ships and that every selected GPU supports.
3. Each run uses 512 prompt tokens and 128 generated tokens, twice each.
4. `GET /models/{id}/benchmark` and the model list report tokens per second for each backend, and recommend the faster one by generation speed.

The recommendation is advice. On an AMD host, the owner can set the backend of one model in its settings, because the HIP image holds both builds. On the other variants, llama-swap runs one image, and the backend on the Hardware screen applies to every model.

### Embeddings for Open WebUI

Open WebUI's document search uses an embedding model from llama-swap through its OpenAI engine. The matrix router keeps the embedding model loaded beside a chat model.

Open WebUI stores its embedding settings in its database (`rag.embedding_model` is persistent configuration in v0.12.4), so environment variables apply on the first start only. Sibyl sets them through Open WebUI's admin API instead:

1. The admin gives the System API an Open WebUI admin login or an API key (`POST /integrations/open-webui/connect` or `PUT /integrations/open-webui`). On a fresh install, the login creates the first admin.
2. With a login, the System API signs in, or signs up when no account exists, which Open WebUI makes the admin. It turns on API keys in the admin config if they are off, and reads the admin's API key. It creates a key only when the account has none, because creating one replaces the old key. The password is used for that request only and is never stored.
3. The System API checks the key against an admin-only endpoint, then stores it in `/config/open-webui.key` with mode 0600.
4. After each configuration change, and at startup, the System API points Open WebUI at the first installed model marked as an embedding model, through `POST /api/v1/retrieval/embedding/update`. It changes nothing when Open WebUI already uses that model.

### Ollama-compatible API

Many clients speak only the Ollama API, and llama-swap has none. The System API serves `/api/version`, `/api/tags`, `/api/show`, `/api/ps`, `/api/chat`, `/api/generate`, `/api/embed` and `/api/embeddings` (`internal/ollama`). Each call translates to the OpenAI API and goes to the router.

Caddy routes `/api/*` on port 8443 to the System API. The shim checks the caller's key with the router (`GET /v1/models`, kept for a minute) and sends it on, so the caller's router policy applies. The shim refuses the System API key.

- Streaming turns OpenAI server-sent events into Ollama's NDJSON frames, with `thinking` from llama-server's `reasoning_content`.
- Tool calls convert in both directions. Ollama sends arguments as a JSON object, and OpenAI as a JSON string.
- Ollama `options` map to OpenAI and llama-server fields: `temperature`, `top_p`, `top_k`, `min_p`, `repeat_penalty`, `presence_penalty`, `seed`, `num_predict`, `stop`. `format` maps to JSON mode or a JSON schema.
- `/api/pull`, `/api/create` and the other model management calls return 501, because Sibyl downloads models through its own picker.

### Model router

The router (`cmd/sibyl-router`, `internal/router`) is a gateway in front of llama-swap. It owns the inference keys, applies each client's policy and the owner's rules, and sends a request to a local model or to a frontier provider. The [router design](router.md) covers it in full.

### Consoles

Sibyl has two consoles. Both talk only to the System API, so neither has host privileges.

The TUI (`cmd/sibyl-tui`, `internal/tui`) is a container image, `sibyl-tui`. Members of the `sibyl-operators` group run it with `sibyl`, with no sudo. The command starts the TUI in the caller's own rootless Podman, read-only with all capabilities dropped. The TUI connects through Caddy on `127.0.0.1:18443` and verifies the host certificate as `sibyl.local`.

| Screen | Purpose |
|---|---|
| Status | GPUs with VRAM in use, service states with restarts, and host updates |
| Hardware | The GPU part of the setup wizard: GPUs for inference, backend, default layout |
| Models | Installed models, the settings editor, the benchmark, and delete |
| Download | Hugging Face search, variants with fit, confirmation, and download jobs |
| Host | Hostname, network with rollback, model pools, and operator accounts with SSH keys |
| Router | Router clients, providers, profiles and rules, calibration, and the last decisions |

At each boot, `sibyl-operator-export.service` copies the System API key, the `default` inference key and the CA certificate to `/var/lib/sibyl-operator/`, readable by `sibyl-operators` only. Membership gives full control of the System API, so only trusted users belong in the group. [Host](../guides/host.md) tells the owner how to add an operator.

The web console is a browser view of the same screens, served by the System API at `/console/`. The [web console design](web-console.md) covers it. [Consoles](../guides/consoles.md) is the user guide for both.

### Setup wizard

The setup wizard configures the hardware and the services. It runs in the TUI with `sibyl setup`, and the web console has a Setup page with the same steps. The installer's last message and the live menu both point to `sibyl setup`. Every step can run again later without a reinstall.

`sibyl setup` starts the TUI in wizard mode (`internal/tui/wizard.go`). Each step opens the normal screen for it and says which key to press. `]` and `[` move between steps.

| Step | Screen | What it sets |
|---|---|---|
| 1. GPUs, backend and layout | Hardware | The GPUs for inference (a card that drives a display can be left out), the backend, and the default layout: span one model across all GPUs, or pin one model per card. A model can override the layout later. |
| 2. Hostname and network | Host | The hostname, and DHCP or a static address |
| 3. Operator accounts and SSH keys | Host | Operators who can run `sibyl` over SSH |
| 4. Open WebUI administrator | Status | The first Open WebUI admin |
| 5. First model | Download | A first model, with the fit for the selected GPUs |
| 6. API keys for your programs | Router | One router client key for each program |
| Done | Status | The client URLs, where the keys are, and the SHA-256 fingerprint of the Sibyl CA certificate |

The GPU detection reads sysfs and lists each card with its vendor, ROCm target on AMD, VRAM, and PCIe link width. To pick the backend by measurement, the owner runs the benchmark from the Models screen. It needs an installed model.

The Hardware step writes `/var/lib/sibyl/config/hardware.yaml`. The System API reads that file and generates three outputs:

- The llama-swap configuration, with device names and matrix sets for the chosen layout.
- The backend drop-in `llama-swap.container.d/backend.conf`, with the image and the GPU visibility variable (see [Multi-GPU](#multi-gpu)).
- The model size limits that the model picker uses.

[First boot](../getting-started/first-boot.md) walks the owner through the wizard.

## Storage

| Mode | Root | Models and data | Unlock |
|---|---|---|---|
| Live USB | Read-only squashfs on the USB, with a RAM overlay | Persistence partition on the USB, XFS label `SIBYLPERSIST`, mounted at `/var/lib/sibyl` | None |
| Installed | bootc on internal disk, A/B deployments | `/var` on the root disk, plus pools under `/var/lib/sibyl-pools/pool-N` | TPM2 with PCR 7, and a recovery key |

### Live USB

`containers/live/Containerfile` adds a live boot to the host image: `dmsquash-live` in the initramfs, shim and GRUB for an ISO, and `iso.yaml`. CI turns that image into an ISO with image-builder's `generic-iso` type. The ISO also holds the host image in its container storage (`--bootc-installer-payload-ref`), so the installer works offline. CI pushes the ISO to `ghcr.io/diffsec/sibyl-iso:<tag>-<variant>` as a signed OCI artifact, because it is larger than the 2 GiB limit for release assets. [Install](../getting-started/install.md) tells the owner how to get it.

- image-builder boots the live system with `enforcing=0`, because the squashfs has no SELinux labels. The installed system runs enforcing.
- The first console logs in as root and shows a menu: install, make a persistence partition, shell, reboot.
- Without persistence, the Sibyl services do not start, because their images do not fit in RAM. `sibyl-install persist` adds an XFS partition in the free space after the ISO on the USB. At the next boot it mounts at `/var/lib/sibyl`, and the services start from it.

### Guided installer

`sibyl-install` (`cmd/sibyl-install`, `internal/install`) runs as root from the live menu. bootc's own `--block-setup tpm2-luks` keeps no recovery key. The installer therefore sets up LUKS itself and then runs `bootc install to-filesystem`, as the bootc documentation recommends.

1. The user picks a disk. The installer lists disks with `lsblk -J`, and refuses the boot USB, disks under 64 GiB, read-only disks, and disks with a mount or an open LUKS or LVM device.
2. The user names the administrator, with a password and optional SSH keys or a GitHub user. Without a TPM2, a disk passphrase is required.
3. The user types the disk's serial number to confirm the wipe.
4. The installer makes three partitions: a 600 MiB ESP, a 2 GiB `/boot`, and LUKS2 for the rest. A random key file starts the LUKS header. The installer enrolls the TPM2 with PCR 7, a systemd recovery key, and the optional passphrase, and then removes the key file's slot.
5. `bootc install to-filesystem` runs on the live system itself, with `--source-imgref containers-storage:<embedded image>`, `--karg rd.luks.uuid=...` and `--target-imgref ghcr.io/diffsec/sibyl-os:latest-<variant>`, so `bootc upgrade` follows the registry afterwards.
6. The installer writes the administrator to `/var/lib/sibyl-install/admin.json` on the new disk. At the first boot, `sibyl-provision.service` creates the account in `wheel` and `sibyl-operators`, and deletes the file.
7. The installer prints the recovery key.

Notes on step 5:

- bootc runs under `unshare --mount`, so its mounts go away when it exits. While bootc runs, the live system's `/var/tmp` is a bind mount of a directory on the target's boot partition, because containers/image writes each layer that it reads from container storage to `/var/tmp`, and the live system keeps `/var/tmp` in RAM. With skopeo 1.25 on Fedora 45, the VM install test failed with `no space left on device` there, on a layer of 107,270,144 bytes. The mount must be in the live system's namespace, because bootc mounts the host's `/var/tmp` over its own.
- It cannot run in a container of the embedded image. That image sits in a read-only image store on the squashfs, and crun cannot find `/tmp` in the nested overlay.
- bootc remounts the target read-only at the end, so the installer remounts it read-write for step 6.

### Unattended install and the VM test

`sibyl-autoinstall.service` in the live image runs the installer with no questions when the system credential `sibyl.install.json` exists, in the `sibyl-install -config` format. `tools/pxe/live-netboot.sh` network-boots the live system and passes that credential on the kernel command line. This installed the target host on 2026-10-28. The disk unlocks with the TPM2 and no passphrase, and the checks in `tools/vmtest/check-installed.sh` pass.

`tools/vmtest/install-test.sh` tests the installer in a VM with UEFI Secure Boot and a software TPM2. A systemd credential starts the installer with no questions. The test passes when all of these hold:

- the installed disk boots without a passphrase,
- the root has a TPM2 and a recovery slot and no other,
- SELinux is enforcing,
- the administrator logs in over SSH.

The CI ISO job runs the test with KVM and pushes the ISO only when it passes. That job runs only on request (`gh workflow run bootc.yml -f iso=true`), because it uses about 45 runner minutes. The target host cannot run it, because SVM is off in its firmware.

### Model pools

A model pool is an extra whole disk for models. `POST /pools` asks `sibyl-hostd` to make one:

1. The request must carry the disk's serial number. The agent refuses a disk under 16 GiB, the root disk, a disk with a mount or an open LUKS or LVM device, and a disk with active swap.
2. The disk gets one partition with LUKS2. The key file is `/etc/sibyl/pools/pool-N.key`, mode 0400, on the TPM2-unlocked root disk. A systemd recovery key is the second way in, for a move to another host. The API returns it once, and the agent never logs it.
3. XFS is mounted at `/var/lib/sibyl-pools/pool-N` through `/etc/crypttab` and `/etc/fstab`, with `nofail` and the `container_file_t` SELinux context. Root owns `/var/lib/sibyl-pools`, so the `sibyl` user cannot swap a mount point for a symlink.

The key file avoids TPM2 retries at boot. The root disk already gives the TPM2 protection, and the root holds the key.

llama-swap and the System API mount `/var/lib/sibyl-pools` at `/pools` with `rslave`. A pool that is mounted or detached later shows in the containers without a restart. The model scanner, the llama-swap generator, downloads (`"pool"` in `POST /downloads`) and the benchmark know about pools. A model ID that is in two places resolves to the models folder first, then to the lowest pool. `DELETE /pools/{name}` unloads llama-swap's models, unmounts the pool and removes it from `crypttab` and `fstab`. The data and the key file stay.

[Recovery](../guides/recovery.md) covers the disk encryption from the owner's side.

## Offline updates

A host with no internet updates from a bundle. CI builds one only for release tags or on request (`gh workflow run bootc.yml -f bundle=true`), because a bundle is about 4 GB (3.8 GB for the amd variant at sha-93a977a). It pushes the bundle to `ghcr.io/diffsec/sibyl-bundle:<tag>-<variant>`.

A bundle is a directory:

| File | Content |
|---|---|
| `manifest.json` | The tag, the variant, and each image with its reference, archive name, size and SHA-256 |
| `manifest.json.sig` | `cosign sign-blob` signature of `manifest.json` with the project key |
| `*.oci.tar` | One OCI archive per image |

`scripts/bundle/make.sh` writes the archives with `skopeo copy --preserve-digests`. The images are the host image, every Sibyl service image for the same tag (both llama-swap backends, so the backend can change offline), and the third-party images that the Quadlet units pin by digest. An OCI archive cannot hold sigstore signatures, so the signed manifest carries the trust: it lists the SHA-256 of every archive.

`sibyl-update` (`cmd/sibyl-update`, `internal/bundle`) checks the manifest's signature against `/etc/pki/containers/sibyl-cosign.pub` and the SHA-256 of every archive before it changes anything. It refuses a bundle for another GPU variant. Then:

- It loads each service image into the `sibyl` user's storage with `skopeo copy --preserve-digests`, so the digests that the Quadlet units pin still match. Each archive is first copied to `/var/lib/sibyl-update`, because the `sibyl` user cannot read the USB drive, and skopeo cannot read an archive from a pipe.
- It keeps the TUI archive in `/var/lib/sibyl-update`. The `sibyl` command loads it into the caller's own storage when the image is missing.
- It runs `bootc switch --enforce-container-sigpolicy --transport oci-archive` on the host image archive. After that, bootc follows the archive until the host switches back to the registry.

`sibyl-update verify <directory>` only checks a bundle. [Updates](../guides/updates.md) gives the procedure to apply a bundle and to return to online updates.

## Security

### Boot and host

- SELinux stays enforcing. Only Arcane runs with `SecurityLabelDisable=true`.
- Secure Boot uses the Fedora shim and kernel. The NVIDIA variant adds the project MOK key.
- nftables default-deny. Only 443, 8443, 9443 and rate-limited 22 are open on the LAN. When the owner joins a tailnet, every port is open on `tailscale0`, and the tailnet's access rules decide who gets in. UDP 41641 is open for direct Tailscale connections. An administrator opens more LAN ports with rule files in `/etc/nftables/sibyl.d/`, which `sibyl.nft` includes in its input chain. The image ships no files there, so a local file does not block updates to `sibyl.nft`. At boot, `/usr/libexec/sibyl/nft-load` loads the base rules alone if a rule file fails. The reload loads only the `sibyl` table, not a flush of the whole ruleset, so the rules of other programs such as tailscaled stay.
- Tailscale comes from its own Fedora repository, `os/repos/tailscale.repo`, because Fedora's package lags the security releases. The repository key is in `os/repos/tailscale.gpg`, so the build does not trust a downloaded key.
- A Tailscale auth key goes from the System API to `sibyl-hostd` through `/run/sibyl-secret`, in memory. The request in the disk queue names only the key file. `sibyl-hostd` reads it without following a symlink, removes it, and gives `tailscale` the key in a file in its private `/tmp`, not on the command line.
- SSH accepts keys only. Root login is off.
- `bootc` and Podman auto-update are off by default. Updates are explicit, from the TUI, the web console, the System API, or `bootc upgrade`.
- `sibyl-image-prune.timer` removes each `ghcr.io/diffsec/sibyl-*` tag that no deployment lists in `/usr/share/sibyl/image-tag`, 15 minutes after boot and daily. The booted, rollback and staged deployments keep their images, so a rollback works offline. The script then runs `podman image prune`, which removes only untagged images that no container uses.
- Every Quadlet container drops all capabilities, sets `NoNewPrivileges=true` and `ReadOnly=true`, and gets a tmpfs for `/tmp`. Writable state goes to named volumes only.
- `sibyl-hostd` refuses to change or delete an account in `wheel`. Pool creation refuses a disk with active swap, as it refuses a mounted disk.

### Image signing

- CI signs every image twice (`scripts/ci/sign.sh`). The keyless signature carries the workflow identity, for anyone who checks with `cosign verify`. The key signature is what the host checks.
- The host's `/etc/containers/policy.json` requires a signature from the project key (`/etc/pki/containers/sibyl-cosign.pub`) for every image under `ghcr.io/diffsec`. podman, the Quadlet units and bootc refuse an image without it. Third-party images in the Quadlet files are pinned by digest.
- The project moved from `ghcr.io/ihavespoons` on 2026-10-28. A bridge image trusted both namespaces with the same key while hosts switched, and the old packages are deleted.
- The policy's default is `reject`, because bootc refuses a verified image reference when the default is `insecureAcceptAnything`. Common public registries are allowed as before, so Arcane can still run their images: `docker.io`, `quay.io`, `ghcr.io`, `registry.fedoraproject.org`, `gcr.io`, `registry.k8s.io`, `mcr.microsoft.com`, `public.ecr.aws`, `nvcr.io`, `registry.gitlab.com`, `cgr.dev` and `lscr.io`. The owner's Depot project registry, `xtc6g4dmzn.registry.depot.dev`, is allowed too, so Arcane can run images that Depot builds. Local transports such as `containers-storage` are allowed too. For any other registry, an administrator adds an entry under `docker` in `/etc/containers/policy.json`.
- podman and bootc verify only key-based sigstore signatures, and only in the older `.sig` attachment format. Keyless policies need a `subjectEmail`, which a GitHub workflow certificate does not have. CI therefore signs with `--new-bundle-format=false`. It also signs with `--recursive`, because podman checks the platform image that it picks, not only the index.
- The private key is in the `COSIGN_PRIVATE_KEY` and `COSIGN_PASSWORD` repository secrets, with an offline backup held by the maintainer. A new key needs a new public key in the image, and a host must have that image before images signed with the new key reach it.
- `/usr/lib/bootc/install/50-sibyl.toml` sets `enforce-container-sigpolicy`, so every install records a verified image reference and `bootc upgrade` checks the policy. A host installed before this change needs `bootc switch --enforce-container-sigpolicy <image>` once.
- If signing ever breaks, running containers keep running. To pull an unsigned image on purpose, an administrator changes the `ghcr.io/diffsec` entry in `/etc/containers/policy.json` on that host.
- The ISO carries the same two signatures as the images, so `cosign verify --key sibyl-cosign.pub` checks it.

### Services and accounts

- Caddy refuses Open WebUI's sign-up route on port 443. Open WebUI makes the first account the admin, so on a new install the first visitor on the LAN gets that role. The setup wizard creates the first admin through the System API instead.
- The System API replaces Arcane's default `arcane` / `arcane-admin` password with a random one when Arcane first answers. It shows the new password on the Status screen until the owner changes it in Arcane.
- Inference clients get router keys, and only operators get the System API key. The [router design](router.md#security) gives the router's own controls.

### TLS

The host has its own CA in `/var/lib/sibyl-ca` (root only). `/usr/libexec/sibyl/tls-cert` issues the server certificate from it for the current names and private IPv4 addresses, valid for 397 days.

- It runs at boot, from the NetworkManager dispatcher (`90-sibyl-tls`) on an address or hostname change, and daily (`sibyl-tls.timer`).
- It reissues only when something changed or the certificate expires within 30 days.
- The CA's name constraints limit it to local names and private ranges. The server certificate leaves out any name or address outside them.
- Clients trust `ca.crt` once.

## Diagnostics and watchdog

`sibyl-diag` (`cmd/sibyl-diag`, `internal/diag`) runs as root on the host. It samples GPU, host and llama-server metrics with tokens per second per request, watches inference, and climbs a recovery ladder: restart llama-swap, reset AMD GPUs, reboot, then stop and report. A hardware watchdog, kernel panic settings, pstore and a persistent journal cover a full lockup. After a boot loop the host comes up in safe mode, without llama-swap. Each failure leaves an incident on the box. A redacted bundle with a diagnostic ID such as `SBL-7K2M-9QXD` carries one to support, and upload is opt-in. [Diagnostics design](diagnostics.md) describes it, with the ingest API and the plan for a fleet service.

## Delivery

| Phase | Scope | Exit check | Status |
|---|---|---|---|
| 1 | Inference images, host Containerfile, Quadlets, Caddy image, CI build and signing | The AMD host image boots in a VM. llama-swap serves a GGUF model on the 7900 XTX. | Built |
| 2 | System API and TUI in containers. Unit control from the System API. Setup wizard with GPU selection and layout. TUI editor for model settings: sampling, speculative decoding, KV cache, context and layout. Hugging Face picker. Ollama shim. Benchmark. | The API test suite passes against a running host. The wizard configures one card and two cards on the target host. | Built. The plan named the systemd D-Bus API for unit control. The built design uses the [host agent](#host-agent) and its file queue instead, so the System API container has no bus access. |
| 3 | Live ISO, persistence, guided disk installer that ends in the setup wizard, LUKS with TPM2, model pools. Privileged host changes for the wizard (network, accounts, SSH keys) as allowlisted host agent actions | Install from USB to disk on the target host, and unlock without a passphrase. | Built. The target host install passed on 2026-10-28. |
| 4 | NVIDIA and Intel variants, offline update bundles, signature policy enforced | Each variant boots. An unsigned image fails to pull. | Built. NVIDIA and Intel are not run on hardware. |
| 5 | User guide and developer guide | A new user installs Sibyl on a fresh host from the guide alone. | Built. The guides now live under `docs/getting-started/`, `docs/guides/` and `docs/development.md` (see [the docs map](../index.md)). |
| 6 | Smart model router: a gateway in front of llama-swap that serves local requests that fit and routes others to frontier providers (Anthropic, OpenAI, OpenRouter and similar), using request profiles and customisable rules, optionally decided by a small local classifier model | Exit checks per step in the [router design](router.md#delivery). | Steps 6.1 to 6.4 built, except the Open WebUI feedback signal and the `llm` classifier. |
| 7 | Web console: a browser view of the TUI, served by the System API | Exit checks per step in the [web console design](web-console.md#delivery). | Steps 7.1 to 7.4 built. |
| 8 | Diagnostics, inference watchdog, opt-in upload, then the ingest and fleet services | Phases D1 to D5 in the [diagnostics design](diagnostics.md#phases). | D1 built, except the checks on the test host. |

## Open items

- The MoE offload settings have no measurements on the test host yet. A benchmark must compare `moe.cpu_layers` and `moe.cache_mib` values on a MoE model larger than the VRAM, and record the tokens per second and the VRAM in use.
- The benchmark uses one short context. Longer contexts, such as 8192 or 32768 tokens, are a later addition.
- The `capacity` router of llama-swap can replace `matrix` when a llama-swap release includes it.
- The design says that the System API detects a change of the GPU set at boot and asks the owner to run the GPU steps again. No such check is in `internal/api` yet.
- Arcane Git Sync polls and has no webhooks. Compose files pulled from Git are read-only in the Arcane UI.
- The [router](router.md#open-items) and the [web console](web-console.md#open-items) have their own open items.
