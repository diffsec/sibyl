# Model stacks design

Model stacks are named sets of models that stay loaded together, such as a chat model with its voice models.

Every setting in this document is configurable from the TUI Models screen and from the web console. Both of them change the configuration through the System API, so the two front ends cannot drift apart.

## Purpose and limits

Today Sibyl keeps one kind of companion next to a chat model: the embedding models. The llama-swap matrix allows one chat model per GPU, or one spanning model, and every embedding model with either (`matrix` in `internal/llamaswap/generate.go`). The fit reserves the memory of the embedding models first, and gives the chat model the rest as context (`effectiveAll` in `internal/api/api.go`).

A voice model does not fit this shape. If a client asks for speech, llama-swap evicts the chat model, because no set holds both. The fit also leaves no free VRAM, because it fills the free memory with context. For example, `qwen4-35b-a3b-q8_0` gets 176,128 tokens, and the two cards are then full.

An agent such as Hermes needs a chat model, a speech model and a transcription model at the same time. A spoken reply that first evicts the chat model takes tens of seconds, and the next chat turn reloads the chat model.

Goals:

- One name for a set of models, such as `hermes`. A client sends chat, speech and transcription requests to that name.
- Every member of a stack stays loaded while the stack is in use. A request to one member never evicts another member.
- The fit reserves the memory of the voice models first, and the chat model gets the rest as context.
- A stack can hold more than one speech model, for example a voice-design model and an expressive model.
- A stack can use a Strata chat model, with a fit from a measurement.

Limits:

- A stack reserves its memory while it is loaded. Another chat model that needs the same GPUs evicts the whole stack.
- The voice models run in llama.cpp. A voice model that llama.cpp cannot run, such as Caramel-2, is out of scope.
- The fit of a voice model comes from a measurement on the host. Until the measurement runs, the System API uses an estimate, which can be wrong for the audio decoders.

## Voice models in llama.cpp

The llama.cpp build that Sibyl pins, `b13082` (`containers/llama-swap/Containerfile.hip`), serves speech and transcription. `llama-server` registers `/v1/audio/speech`, `/tts` and `/v1/audio/transcriptions` (`tools/server/server.cpp`, lines 201 to 205 at `b13082`). llama-swap v266 proxies `/v1/audio/speech`, `/v1/audio/transcriptions` and `/v1/audio/voices` by the `model` field (its README at `v266`). The router already passes every other `/v1/` request to llama-swap unchanged (`s.passthrough` in `internal/router/server.go`).

A voice model is a GGUF file with a projector, like a vision model. The same image, the same llama-swap entries and the same HIP and Vulkan builds run it. Sibyl needs no new engine and no new container.

### Speech models

The sizes are the `Q8_0` files of the `ggml-org` repositories on Hugging Face, with the projector in the type that the repository ships. The licenses are those of the source models.

| Model | Weights and projector | License | Voices | Expressive control |
|---|---|---|---|---|
| VoxCPM2 (2B) | 1.56 GB + 2.00 GB | Apache 2.0 | A voice designed from a description, such as `(A calm male narrator)`, or cloned from a clip with no transcript | Tone, emotion and pace through the description. 48 kHz output |
| Chatterbox Turbo (350M) | 0.48 GB + 0.55 GB | MIT | One built-in voice, or cloned from a clip | Tags such as `[laugh]`, `[cough]` and `[chuckle]`, per its model card. English only |
| Fish Audio S2 Pro (4B) | 4.29 GB + 2.04 GB | Fish Audio Research License, non-commercial only | Speaker tags `<\|speaker:0\|>`, `<\|speaker:1\|>`, and cloning | Inline `[laughing]`, `[whisper]` and `[pause]` |
| ZONOS3 Mini (800M, 100M active) | 0.85 GB + 1.14 GB | Apache 2.0 | Predefined voices, or cloned from a clip | Speaking rate and loudness |
| Qwen3-TTS 1.7B Base | 1.84 GB + 0.44 GB | Apache 2.0 | Cloned from a clip, with or without its transcript | None in llama.cpp |

The parameters of each model are in `docs/multimodal/tts.md` of llama.cpp.

Caramel-2 has six tones, pauses, hesitations, laughs and two voices. Of the models above, Fish Audio S2 Pro has the nearest set of controls, but its license allows non-commercial use only. Chatterbox Turbo has the laugh tags with an MIT license, in English only. VoxCPM2 has no inline tags, but it designs a voice and its tone from a description, with an Apache 2.0 license.

Caramel-2 itself runs only in MLX on Apple Silicon. Its model card says that nobody has tested it on other hardware, and that a port means rewriting the MLX parts in PyTorch. A port to llama.cpp, or a PyTorch engine with ROCm, is a separate project.

Three more Apache 2.0 models have inline emotion tags, but llama.cpp does not list them. They are Dia2 (1B and 2B, dialogue), Maya1 (3B, more than 20 emotion tags) and Orpheus (3B). Each one needs an engine of its own.

### Transcription models

| Model | Weights and projector | License | Route |
|---|---|---|---|
| Qwen3-ASR 0.6B | 0.80 GB + 0.21 GB | Apache 2.0 | `/v1/audio/transcriptions`, and realtime transcription on `/v1/realtime` |
| Qwen3-ASR 1.7B | 2.16 GB + 0.35 GB | Apache 2.0 | The same |

The first stack for Hermes is VoxCPM2 and Fish Audio S2 Pro for speech, and Qwen3-ASR 1.7B for transcription. On HIP they take 19.5 GiB at their peaks (see [Measurements](#measurements)). Chatterbox Turbo in place of S2 Pro takes 13.4 GiB.

### Measurements

These figures come from the test host on 2026-12-17: two RX 7900 XTX cards, the image `sibyl-llama-swap:sha-0e3012d-hip`, and llama.cpp `b13082` (commit `5c28615`). Each model ran alone on one card in `llama-server`, with `--n-gpu-layers all` and the `Q8_0` files above. The VRAM is the peak of `mem_info_vram_used` in sysfs while the model generated, minus the idle card. The test script is `voice-test.sh`, outside the repository.

| Model | Backend | Peak VRAM at `-c 4096` | Peak VRAM at the default context | One clip of 5 to 8 s took | First audio, streamed, at the default context |
|---|---|---|---|---|---|
| VoxCPM2 | HIP | 6.8 GiB | 7.5 GiB | 1.31 s (0.25 of real time) | 0.07 s |
| VoxCPM2 | Vulkan | 7.9 GiB | 8.7 GiB | 1.82 s (0.36) | 0.09 s |
| Chatterbox Turbo | HIP | 2.7 GiB | 3.1 GiB | 1.26 s (0.16) | 0.15 s |
| Chatterbox Turbo | Vulkan | 2.4 GiB | 2.8 GiB | 0.96 s (0.15) | 0.16 s |
| Fish Audio S2 Pro | HIP | 8.8 GiB | 12.8 GiB | 3.68 s (0.54) | 0.05 s |
| Fish Audio S2 Pro | Vulkan | 9.3 GiB | 13.3 GiB | 3.50 s (0.53) | 0.06 s |
| Qwen3-ASR 1.7B, `-c 8192` | HIP | 3.9 GiB | Not measured | Not measured | Not applicable |

- Every model loaded in 4 s or less, on both backends.
- Qwen3-ASR transcribed every clip with the right words. It wrote "Sybil" for "Sibyl" in the VoxCPM2 and Chatterbox clips.
- Chatterbox spoke the "um" in the prompt on HIP. The `[chuckle]` and `[laughing]` tags were not spoken as words, but nobody listened to the clips yet.
- The default context costs 4 GiB more for S2 Pro. A stack must set a small context for each voice member.

## Stacks

A stack has a name, one chat model, and its voice members. Each member is an installed model.

```yaml
# /var/lib/sibyl/config/stacks.yaml
stacks:
  hermes:
    chat: inkling-2-mini-sq-20-abliterated
    min_ctx: 64000          # the apply fails when the fit gives less
    speech:
      - {name: default, model: voxcpm2-q8_0, speaker: shadow}
      - {name: expressive, model: chatterbox-turbo-q8_0, speaker: shadow}
    transcription: qwen3-asr-1.7b-q8_0
    voice_cloning: false    # see Security
```

- `chat` is required. A stack has one chat model.
- `parallel` sets the chat slots, `speech[].parallel` the slots of one voice and `transcription_parallel` the transcription slots. Missing or zero inherits that model's slot setting. The fit checks `min_ctx` against one request's share of the llama.cpp context. Strata takes its context per request.
- `preset` and `sampling` set the stack's chat defaults. Explicit stack values take precedence over the stack preset, then the model defaults. Only the stack entry changes.
- `speech` lists the voices: a name, a speech model and an optional `speaker`. It is a list, so that the first voice is the default. A YAML map has no order.
- `transcription` is optional.
- `min_ctx` is optional. Hermes refuses a model with less than 64,000 tokens of context (`MINIMUM_CONTEXT_LENGTH` in `agent/model_metadata.py` of Hermes), so the Hermes stack sets it.
- NemoChonk stacks inherit the model's `strata_prefill`: `2048` or `4096` tokens, or omitted/`0` for the native engine default. Alternatively, `strata_dynamic_prefill: true` with `strata_prefill` omitted/`0` uses a 2048-token base and temporarily borrows hot-expert VRAM for 4096-token long text-only reads. It falls back to the base if borrowing fails and uses smaller mixed-image reads. Dynamic mode supports one or two slots. Neither setting has a stack override.
- `speaker` on a speech member names a reference clip in `/var/lib/sibyl/config/voices/`. The member then always speaks with that voice. The System API puts the clip, as base64, in the router's `stacks.json`, and the router adds it to each speech request as `speaker_ref_b64`. `llama-server` does not read `--tts-speaker-file`: in llama.cpp `b13082`, only `llama-tts` reads that flag (`set_examples({LLAMA_EXAMPLE_TTS})` in `common/arg.cpp`). The router container then needs no new mount.

A stack name must not be the ID of an installed model, `auto`, or the name of a routing profile. The System API refuses such a name.

### Model kinds

The scanner lists a voice model like any GGUF model, and finds its projector as it finds a vision projector. The System API then marks the model as `speech` or `transcription` from the projector (`ProjectorKind` in `internal/models/voice.go`). A projector with `clip.has_gen_audio_encoder` makes a speech model. A projector with `clip.has_audio_encoder` and no image encoder makes a transcription model. The architecture of the model file cannot tell, because Chatterbox Turbo is `gpt2` and Fish Audio S2 Pro is `qwen3`.

A speech model has no chat template and no context fit of its own. Its context is the smallest that the model card allows, and the fit treats it as a fixed reservation. A transcription model can also answer chat requests, but a stack uses it for `/v1/audio/transcriptions` only.

### Fit

The fit of a stack runs in three steps:

1. It reserves the embedding models on their GPUs. For NemoChonk, it also reserves the measured chat peak on the selected GPU because the engine reports no reclaimable cache size.
2. It places each voice on the GPU with the most remaining memory. A voice never spans GPUs.
3. It fits other chat models in the memory that is left, with the existing per-GPU split (`effective` in `internal/api/api.go`). Reservation order does not change load order: NemoChonk still starts after the companions.

The reservation of a voice member is its measured memory when a measurement exists (see [Measurement](#measurement)). Otherwise it is twice the size of its files, and 1 GiB (`voiceEstimate` in `internal/api/stacks.go`). The file sizes miss the compute buffers of the audio decoders: VoxCPM2 used 2.1 times its files at 4,096 tokens, Chatterbox Turbo 2.8 times, and Fish Audio S2 Pro 1.5 times.

A GGUF chat model gets the context fit of `effective` with the voice members held on their GPUs. A Strata or Edge0 chat model needs a measurement. Where the engine has a fixed weight budget, the context beyond the measured one adds `bytes_per_token`, shared by the GPUs that the measurement used. The fit leaves 512 MiB free on each GPU.

Strata Qwen4 uses spare GPU memory as an expert cache. Increasing the context can evict experts without changing the measured peak. Sibyl measures the configured context and records the engine's expert cache separately from that peak. The stack fit can reclaim only cache memory, keeping up to 1 GiB of the measured cache for prompt processing and allowing 1,536 MiB for the engine's reserve. The resulting reservation is an estimate, not a measurement of concurrent requests.

On Sibyl on 2026-12-18, `inkling-2-mini-sq-20-abliterated` measured 7.7 GiB on GPU 0 and 10.8 GiB on GPU 1, at both 4,096 and 16,384 tokens. Its context costs 93 bytes per token, so the Strata engine allocates its cache when it starts.

If the chat model gets less than `min_ctx`, the apply fails. The error names the stack, the context that fits, and the members that take the most memory.

A chat model can be in more than one stack, and it can also run alone. Each use gets its own fit, because each one reserves different companions.

### Measurement

Strata packs have no `meta` and no `fit` (`docs/reference/system-api.md`). The audio decoders of the voice models allocate compute buffers that the estimate does not see. A measurement gives both of them a figure.

`POST /models/{id}/measure` (`internal/api/measure.go`) runs the model through llama-swap, as the drafter test does, so the measurement uses the same command line as production. The host agent is not involved. For each context, the System API does these steps:

1. It sets the model's `ctx_size` and applies the configuration.
2. It unloads llama-swap's models, and reads `mem_info_vram_used` of each GPU from sysfs until the value stops falling.
3. It sends one request of the model's kind and samples the VRAM every 100 ms: a short chat completion, a speech request of about 7 s of audio, or a transcription of a 2 s tone.
4. It records the peak less the first reading, for each GPU.

Qwen4, NemoChonk and voice models run once at their own context. NemoChonk reports expert counts but no reclaimable byte count, so its fit keeps the measured peak. Its measurement records the effective base token width from `/metrics` → `engine.chunk` as `strata_prefill`, and an explicit model choice as `strata_prefill_requested`. Dynamic mode is recorded as `strata_dynamic_prefill: true` and requires `engine.dynamic_prefill: 1` with `engine.chunk: 2048`; fixed or automatic mode requires `engine.dynamic_prefill` to be zero or absent. A wrong mode, missing width or width different from an explicit request fails the measurement without saving a peak. Automatic leaves the native engine default unchanged and records what actually ran, rather than assuming a hardware default. Other chat models run at 4,096 and 16,384 tokens, or at their native context when that is smaller. Afterwards the model's `ctx_size` setting comes back, and llama-swap unloads the model.

The result is `/var/lib/sibyl/config/measurements/<id>.json`, not `models.yaml`, because `PUT /models/{id}` replaces the whole settings entry of a model:

```json
{
  "model": "inkling-2-mini-strata--inkling-2-mini-sq-20",
  "image_tag": "sha-0e3012d",
  "contexts": [4096, 16384],
  "bytes": [[8100000000, 13900000000], [8500000000, 14200000000]],
  "bytes_per_token": 56000
}
```

The numbers above show the shape only. They are not measured values. `bytes[i][g]` is the VRAM on detected GPU `g` at `contexts[i]`, and `bytes_per_token` is the growth over all GPUs. Other processes that use a GPU during the measurement, such as ComfyUI, add to the figure.

After an image update most models can use the old figure with a warning. NemoChonk needs a new measurement on the current image, including its effective prefill width and mode. A Strata stack needs a measurement for its model's KV cache format. For Qwen4 and NemoChonk, set the model to the stack's context, slots, GPU and vision settings before measuring. Changing NemoChonk's `strata_prefill` or `strata_dynamic_prefill`, including switching between automatic, explicit and dynamic modes at the same width, requires a matching measurement so a changed reservation cannot reuse a stale peak. Qwen4 also needs a measurement that includes the expert cache size.

The measurement stops the models that llama-swap runs, like the benchmark. The TUI (`m`) and the console (Measure memory) start it, and the console says so on the Models page. One measurement or drafter test runs at a time.

### llama-swap entries

For each stack, the System API writes one llama-swap entry for each member, under an ID of the stack:

| Entry | Model | Settings |
|---|---|---|
| `hermes.chat` | The chat model | The context from the stack fit |
| `hermes.speech.default` | VoxCPM2 | Pinned to its GPU, with its `speaker` if set |
| `hermes.speech.expressive` | Chatterbox Turbo | Pinned to its GPU |
| `hermes.transcription` | Qwen3-ASR 1.7B | Pinned to its GPU |

The matrix gets one set for each stack: every member entry, and every embedding model. The members of a stack get the same high evict cost as the embedding models. llama-swap then evicts a member only when another set needs its GPU.

The plain entries of the same models stay, so a client can still name a model directly. A plain entry and a stack entry of the same file never run together, because no set holds both. The stack entries are unlisted in llama-swap, and the router lists the stack name instead.

A stack whose fit fails, or that loses a member, gets no entries and no set. The apply reports it as an issue, and the other models still run.

### Loading

The matrix router loads a model when a request names it. A stack must load all of its members, so that the first spoken reply does not wait for a load.

- `POST /stacks/{name}/load` loads every member, through the same llama-swap path as `POST /models/{id}/load`.
- For Qwen4 and NemoChonk, both the load route and the first routed request wait for embedding and voice models to be ready before starting chat. Otherwise the router loads the other members in the background.

## Router

The router resolves a stack name to a member entry by the path of the request:

| Path | `model` in the request | Entry |
|---|---|---|
| `/v1/chat/completions`, `/v1/messages` | `hermes` | `hermes.chat` |
| `/v1/audio/speech` | `hermes` | `hermes.speech.default`, or the voice that the `voice` field names |
| `/v1/audio/speech` | `hermes:expressive` | `hermes.speech.expressive` |
| `/v1/audio/transcriptions` | `hermes` | `hermes.transcription` |
| `/v1/audio/voices` | `hermes` | The voice names of the stack |

A speech request has `model` in a JSON body. A transcription request has it as a field of a multipart form. The router rewrites the field in both, and passes the rest of the request unchanged. A speech request for a stack must be JSON, because the owner's clip goes into the JSON body.

The `voice` field can also pick a stack voice. Hermes sends `model` and `voice` from its configuration and nothing else (`speech/synthesis/openai_compatible.py` of Hermes), so `voice: expressive` is how Hermes picks the second voice. A voice name that the stack does not know passes to the model unchanged. The router drops `voice` when it adds a clip, because `llama-server` refuses both.

`llama-server` makes only `wav` and `pcm`, and returns `400` for any other `response_format`. Hermes asks for `opus` and then `mp3`, so both requests failed on Sibyl. The router now sends `wav` for any other format. Hermes then finds WAV bytes in its `.ogg` file and converts them to Ogg Opus with ffmpeg (`_repair_ogg_container` in `speech/synthesis/delivery.py` of Hermes).

A stack is local by nature. The rules and the providers do not apply to a stack name, and the router records the decision as `stack`.

`GET /v1/models` lists each stack that the client can use, with its voice names.

## Clients

- Hermes: the `hermes` stack becomes `model.default` in the Hermes configuration, with the router as its base URL. Hermes's `openai` speech provider takes a custom base URL (`config_defaults.py` of Hermes). Its transcription provider is an open item.
- Open WebUI: the System API already sets Open WebUI's embedding configuration through its admin API. The same path can set its speech and transcription engine to the router, with a stack name.

## Security

`/v1/audio/speech` takes the `/tts` options of `llama-server`, which include a reference clip in `speaker_ref_b64`. Any client with a key can then clone a voice from any clip. Voice cloning makes convincing impersonation easy, so it is off by default:

- `voice_cloning` on a stack, and on a router client, default `false`. The router refuses a speech request with a reference clip unless both allow it.
- A `speaker` clip that the owner sets on a member is not a per-request clone. It is allowed with `voice_cloning: false`. The router adds it after the refusal check, so a client cannot replace it.
- The reference clips in `/var/lib/sibyl/config/voices/` have mode 0640. The System API takes a clip through `PUT /voices/{name}` and checks that it is a WAV or MP3 file of 1 to 60 seconds. It reads the length from the WAV header, or walks the MP3 frames.
- `/tts` is outside `/v1/`, so the router and Caddy never expose it.

The reference implementation of Chatterbox adds Resemble AI's PerTh watermark to its audio. The llama.cpp port is not known to do the same.

## System API routes

| Route | Body | Response | Description |
|---|---|---|---|
| `GET /stacks` | None | The stacks with their fits | Each stack with its members, their GPUs and reservations, and the chat context |
| `PUT /stacks/{name}` | The stack | The apply result | Checks the name and the members, runs the fit, and applies |
| `DELETE /stacks/{name}` | None | The apply result | Removes the stack and its entries |
| `POST /stacks/{name}/fit` | The stack | The fit | The fit of an edit, saved nowhere |
| `POST /stacks/{name}/load` | None | `202` | Loads every member |
| `POST /models/{id}/measure` | None | `202` | Starts a measurement |
| `GET /models/{id}/measure` | None | The measurement job | Status and result |
| `GET /voices`, `PUT /voices/{name}`, `DELETE /voices/{name}` | A clip for `PUT` | The clips | Reference clips for `speaker` |

## TUI and web console

The Models screen gets a Stacks tab. It lists each stack with a bar per GPU for the embedding models, the voice members and the chat model. It also shows the context that the chat model gets. Editing a member shows the new fit before the apply. A stack that fails `min_ctx` shows the shortfall in place of the apply button.

The model list shows `speech` and `transcription` models, and a Measure action for Strata packs and voice models.

## Delivery

1. Make sure that `b13082` runs the voice models on HIP and on Vulkan on the test host, and record their VRAM. Done on 2026-12-17, see [Measurements](#measurements).
2. Mark speech and transcription models in the scan, and serve each one alone through llama-swap and the router. Done on 2026-12-17. A voice model runs on one GPU in place of the chat models pinned there, with a context of 4,096 or 8,192 tokens.
3. Add the measurement job, for Strata packs and voice models. Done on 2026-12-18.
4. Add `stacks.yaml`, the stack fit, the llama-swap entries and sets, and the System API routes. Done on 2026-12-18.
5. Add stack names, the audio rewrite, the cloning policy and the background load to the router. Done on 2026-12-18.
6. Add the Stacks tab to the TUI and the web console. Done on 2026-12-18. The TUI has a seventh screen, Stacks, and the console a Stacks page, because a stack spans models. `POST /stacks/{name}/fit` gives the fit of an edit before the save.
7. Point Hermes at the `hermes` stack, in the `sibyl-agent` repository. Set Open WebUI's audio engine through the System API.

## Open items

- The quality of each voice, and whether the expressive tags work, by listening.
- The VRAM of Qwen3-ASR with long audio, and of each speech model with a reference clip for cloning.
- Whether streamed speech (`stream_format: audio`) passes through the router without buffering.
- Whether Hermes's transcription provider takes a custom base URL.
- How the Strata engines report their memory, and whether one measurement at two contexts predicts a third.
- Whether the llama.cpp port of Chatterbox keeps the watermark.
