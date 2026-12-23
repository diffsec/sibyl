# Models

This guide shows you how to download models, change their settings, compare the backends, and add disks for models. Sibyl runs GGUF models with llama.cpp. llama-swap (the model loader) loads a model when a request asks for it, and unloads models when the GPUs need room for another.

You can manage models in two places:

- The web console: the Models page and the Downloads page.
- The `sibyl` TUI (the text console): the Models screen (`3`) and the Download screen (`4`).

[Consoles](consoles.md) describes both. The steps below give the TUI keys. The web console has a button or a form for each action.

## Download a model

1. Open the Download screen (`4`) and press `/`. In the web console, open the Downloads page.
2. Type a search, such as `qwen3 gguf`, and press Enter.
3. If you know the full name, such as `Qwen/Qwen3-Embedding-0.6B-GGUF`, paste it instead to open that repository.
4. Choose a repository.
5. Choose a variant. A variant is one quantization of the model, such as `Q4_K_M` or `Q8_0`. Smaller quantizations need less memory and lose some quality. The fit column tells you how the variant suits your GPUs (see the table below).
6. If the host has model pools, choose where the model goes.
7. Confirm.

| Fit | Meaning |
|---|---|
| `gpu` | The weights that llama.cpp puts on the GPUs fit in the VRAM of the selected GPUs, with room for the context. |
| `split` | The model needs system RAM as well, and it runs slower. |
| `no` | The model is too large for this host. |
| `?` | The GPU does not report its VRAM. This is normal on NVIDIA and Intel. |

The fit estimate compares the file size with the VRAM of the selected GPUs, less 2 GiB per GPU for the context. When the file is larger, Sibyl reads the list of tensors in each file. llama.cpp keeps the token embedding tables in system RAM, so Sibyl does not count them against VRAM.

The download runs in the background, and you can leave the screen. Sibyl does these things for each download:

- It checks that the disk has room for the rest of the download plus 2 GiB.
- It takes every file from one commit of the repository, even if the repository changes during the download.
- It checks each file against the SHA-256 checksum from Hugging Face, and deletes a file that does not match.
- It resumes a download that stops, and it resumes downloads after a restart.

The model appears on the Models screen when the download is complete. To retry a failed download, press `R`. To cancel a download, press `c`.

## Use images in chat

Sibyl downloads one matching image file with the model when the repository offers it. The download size includes it. Open the model's settings in the web console or the TUI and check **Image input**. Auto uses the companion when one is present. Choose Off to keep the file on disk but run text only. This frees memory for the context. Embedding models and drafters do not use image files.

### Add image input to an installed model

1. In **Models**, choose **Install vision companion** for the model. In the TUI press `3`, select the model and press `v`.
2. For a model Sibyl downloaded, leave the source blank to use its original repository. For a manually copied Strata pack, leave it blank for the official Inkling, Qwen4 or NemoChonk repository. For a manually copied GGUF or a custom Strata pack, enter the Hugging Face `owner/name` that supplied the weights.
3. Confirm, then check **Downloads**. Sibyl checks the local pack or all GGUF shards against the repository before downloading the companion. Reading a large model can take a while. A different filename, changed weights or a missing companion can prevent a match.
4. When the job finishes, check **Image input** in Models. Sibyl applies the configuration automatically, keeping the model ID, pool and settings. If image input was explicitly off, select **Automatic (on)** and save.

This needs no `sudo` and downloads no base weights. It never replaces an existing file. For older Sibyl downloads, choosing the same repository, variant and pool again on the Downloads screen also works when the recorded source still matches.

If you already have a companion and manage the files yourself, put it alongside the model and apply the configuration:

- **llama.cpp:** use the `mmproj` GGUF from the same model repository. Keep each model in its own folder. Quantizations of one model can share a projector, but Sibyl does not assign a generic `mmproj-F16.gguf` to unrelated models in a shared folder.
- **Strata on AMD:** use `Inkling-2-Mini-Vision-v2.strata` (the original `Inkling-2-Mini-Vision.strata` also works), `Qwen4-35B-A3B-Vision.strata` or `NemoChonk-Nano-95B-A7B-Vision.strata`. The vision file is not a separate model.

Select the local model in Open WebUI and attach a picture to a chat message. With the OpenAI-compatible API, send an `image_url` content part with a `data:image/png;base64,…` URL alongside your text. An image uses context tokens as well as memory for the image encoder. A router profile with a `has_images` rule can send pictures to a different model; use a local-only client to keep them on the host.

## Speech and transcription models

Sibyl serves llama.cpp voice models through the OpenAI audio routes. A speech model turns text into audio at `/v1/audio/speech`. A transcription model turns audio into text at `/v1/audio/transcriptions`. These models ran on the test host with llama.cpp `b13082`:

| Model | Kind | Repository | Peak VRAM at its default context |
|---|---|---|---|
| VoxCPM2 | speech | `ggml-org/VoxCPM2-GGUF` | 6.8 GiB |
| Chatterbox Turbo | speech | `ggml-org/chatterbox-turbo-GGUF` | 2.7 GiB |
| Fish Audio S2 Pro | speech | `ggml-org/s2-pro-GGUF` | 8.8 GiB |
| Qwen3-ASR 1.7B | transcription | `ggml-org/Qwen3-ASR-1.7B-GGUF` | 3.9 GiB |

The license of Fish Audio S2 Pro does not allow commercial use.

Download the model and its `mmproj` file into one folder. The `mmproj` file holds the audio weights, and Sibyl reads the kind of the model from it. The Models screen shows `speech` or `transcription` next to the model.

A voice model runs on one GPU, the last selected GPU unless its layout names another. It runs in place of the chat models that are pinned to that GPU, and a model that spans the GPUs stops it. A speech model gets 4,096 tokens of context and a transcription model gets 8,192, unless its settings give a context size. Image input, drafters, adapters and reasoning do not apply to a voice model, and it cannot be an embedding model. The Ollama API does not list voice models.

Make speech:

```bash
curl --cacert sibyl-ca.crt -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
  https://<address>:8443/v1/audio/speech -o reply.wav \
  -d '{"model":"<speech model id>","input":"Hello from Sibyl."}'
```

`llama-server` makes only `wav` and `pcm`. The router sends `wav` when a request asks for another `response_format`, such as `mp3` or `opus`, so convert the file if you need another format.

Add `"stream_format":"audio"` to the body to get the audio as the model makes it. On the test host, the first audio arrived in 0.05 to 0.16 s.

Transcribe a file:

```bash
curl --cacert sibyl-ca.crt -H "Authorization: Bearer $KEY" \
  https://<address>:8443/v1/audio/transcriptions -F model=<transcription model id> -F file=@reply.wav
```

The first request to a voice model loads it, which took 1 to 4 s on the test host.

## Run a model stack

A stack runs a chat model and its voice models together under one name. A voice model alone runs in place of the chat models on its GPU. In a stack, every member stays loaded, so a spoken reply does not wait for a load. The System API places each member and checks that they fit before it applies the stack.

1. Install the chat model and the voice models.
2. Measure each model that the stack uses. A Strata chat model needs a measurement. A voice model without one gets an estimate of twice its files and 1 GiB. See [Measure a model's memory](#measure-a-models-memory).
3. If a voice must always speak with one person's voice, store a reference clip of 10 to 30 seconds of that voice:

   ```bash
   curl --cacert sibyl-ca.crt -H "Authorization: Bearer $API_KEY" -X PUT \
     --data-binary @shadow.mp3 https://<address>:8443/system/voices/shadow
   ```

4. Save the stack on the TUI Stacks screen (`7`), on the console Stacks page, or with the API. The TUI and the console show the fit before they save. The first voice is the default:

   ```bash
   curl --cacert sibyl-ca.crt -H "Authorization: Bearer $API_KEY" -X PUT \
     https://<address>:8443/system/stacks/hermes -d '{
       "chat": "inkling-2-mini-sq-20-abliterated",
       "parallel": 2,
       "preset": "agentic",
       "sampling": {"temperature": 0.3},
       "min_ctx": 64000,
       "speech": [
         {"name": "default", "model": "voxcpm2-q8_0", "speaker": "shadow"},
         {"name": "expressive", "model": "chatterbox-turbo-q8_0", "speaker": "shadow"}
       ]
     }'
   ```

   If the members do not fit, the System API returns `422` with the reason, and keeps the old stack.

5. Load the stack with `POST /system/stacks/hermes/load`. For Strata Qwen4 and NemoChonk, Sibyl loads embeddings and voice models before chat so the expert cache uses only the remaining space. A first request also waits for these loads. Other stacks load their remaining members in the background.

A client then sends the stack name as `model`:

| Request | `model` | Goes to |
|---|---|---|
| `/v1/chat/completions`, `/v1/messages` | `hermes` | The chat model |
| `/v1/audio/speech` | `hermes` | The default voice, or the voice that the `voice` field names |
| `/v1/audio/speech` | `hermes:expressive` | The `expressive` voice |
| `/v1/audio/transcriptions` | `hermes` | The transcription model |

A voice with a `speaker` always speaks with that clip. The router adds the clip to the request and drops the `voice` field, which `llama-server` refuses next to a clip. A client cannot send its own clip unless both the client and the stack have `voice_cloning: true`.

The plain model IDs still work, but a plain entry and a stack entry of one model never run together. `GET /system/stacks` shows where each member runs and the context that the chat model gets.

`GET /v1/models` lists the stack with `context_length`, its voices, and the image input of its chat model. A client such as Hermes reads the context from there.

### Set stack slots and sampling

In **Stacks**, edit the stack and set **Parallel requests** separately for chat, each speech voice and transcription. Empty or `0` follows the model's setting, including later changes. Enter `1` to serialize requests to just that member. In the TUI, append `:slots` to a speech voice, for example `default=vox@shadow:2` or `default=vox:2`.

Set a chat preset or individual sampling fields for this stack. A request's own value wins, then the stack's explicit value, then its preset, then the model's defaults. A temperature of `0` is a value, not an empty field. Clear the stack preset and the fields to go back to the model's defaults. Saving a stack does not edit the model or any other stack.

Check the fit before saving. The minimum chat context is **per request**. With 4 explicit slots and a context size of 65,536, llama.cpp gives each request 16,384 tokens. Strata keeps 65,536 per request and can use more memory as slots fill. Measurement sends one request, not a full set of simultaneous requests. **For Strata Qwen4, set the model's context, slots, GPU, KV format and image input before measuring.** Measure again if you change them. For other models a different slot count flags the fit as an estimate.

## Download a gated or private model

A gated model needs a Hugging Face account that accepted the model's terms. A private model needs an account that can read it.

1. On huggingface.co, accept the model's terms with your account.
2. Create an access token with read access at [huggingface.co/settings/tokens](https://huggingface.co/settings/tokens).
3. On the Download screen, press `t` and paste the token. In the web console, paste it under "Hugging Face token" on the Downloads page.

Sibyl checks the token with Hugging Face and shows the account name. Searches and downloads use the token at once, with no restart. In the web console, "Remove the Hugging Face token" signs out.

If Hugging Face refuses a request, the error says so, and the download stops at once. After you fix the cause, press `R` to resume the download.

## Load and unload a model

llama-swap loads a model when a request asks for it. A model that spans the GPUs runs alone, with the embedding models. Models pinned to different GPUs run together. The Status screen of `sibyl` and the Status page of the web console list the loaded models.

1. To load a model before a request needs it, select it on the Models screen and press `l`. In the web console, choose Load on the Models page. llama-swap first stops the models that cannot run with it.
2. To free its GPU memory, press `l` again, or choose Unload on the Models page or the Status page.

A large model takes a minute or more to load. The Status screen shows "loading" until it is ready. If the load fails, the Status screen shows the error.

## Change a model's settings

1. On the Models screen, select a model and press Enter. In the web console, open the model from the Models page.
2. Change the settings.
3. Save. The settings apply as soon as you save them.

The table lists the settings in the form. [Configuration](../reference/configuration.md#model-settings-modelsyaml) lists every field with its type and its allowed values.

| Setting | Effect |
|---|---|
| Layout | Span the model across all selected GPUs, or pin it to one GPU. |
| When VRAM is short | What an automatic context gives up. Quality (the default) keeps the KV cache at f16 and shortens the context. Context quantizes the KV cache only as far as it must, to `q8_0` and then `q4_0`, to keep the native context. |
| Context size | The longest conversation in tokens. See [Context size](#context-size). |
| Embedding | Marks a model for embeddings. Open WebUI uses the first embedding model for document search. |
| Hidden | Leaves the model out of the model lists. |
| Preset | A sampling preset for the model's main use: `general`, `coding`, `agentic` or `writing`. See [Sampling presets](#sampling-presets). |
| Sampling | Default temperature, top-k, top-p, min-p and penalties. An empty field shows in grey the value that applies: the preset's, the model file's recommendation, or llama.cpp's default. A value that you enter wins over the preset. A client can still override the values in each request. |
| Reasoning | The default reasoning of the model. See [Reasoning](#reasoning). |
| Parallel requests | How many requests the model can answer at once. Blank or `0` uses the engine default. llama.cpp (1–64, default automatic) shares the context across slots. Strata (Inkling 1–64, Qwen4 1–8, NemoChonk 1–2, default 1) takes the context size per request. Requests wait when all slots are busy. |
| Tensor split | For a model that spans GPUs, the share of its layers on each GPU, such as `3,2`. Empty lets Sibyl split by the memory that each GPU has left after the embedding models. |
| KV cache | The precision of the context memory. In llama.cpp, `q8_0` roughly halves its size and an automatic context fits around the selected types. Strata has one setting for both keys and values. |
| Speculative decoding | Speeds up generation with a small draft model or with n-gram lookup. |
| Experts in system RAM | Mixture of Experts models only. See [Mixture of Experts models](#mixture-of-experts-models). |
| Expert GPU cache | Mixture of Experts models only. See [Mixture of Experts models](#mixture-of-experts-models). |

For **Strata** on AMD, choose the KV cache on the model. Stacks inherit that choice. Inkling supports automatic, `fp16` and `fp8`. NemoChonk defaults to BF16 and offers `int8`. Qwen4 defaults to `int8` and also offers `fp16`, `k8v4` (8-bit keys and 4-bit values) and `q4_0` (4-bit keys and values). Lower precision can free memory at the cost of accuracy. It does not raise the configured context size.

Changing the cache format makes stacks that use the model unavailable until you [measure the model again](#measure-a-models-memory). The measurement stops running models. Sibyl restores stacks that fit when the measurement finishes. Qwen4 also needs a new measurement after the move from the old engine.

### Context size

If you leave the context size empty, Sibyl chooses it:

- Sibyl takes the native context of the model if it fits on the model's GPUs.
- Otherwise, Sibyl takes the largest multiple of 4,096 tokens that fits in 92% of their VRAM, less the memory of the embedding models on them.
- An embedding model with no context size gets 8,192 tokens.
- A looped model, such as Inkling 2 Mini, runs some layers more than once for each token. Each pass keeps its own context memory, and Sibyl counts every pass.
- A model with an attention mask for each head, such as Inkling 2 Mini, needs more memory for each token when the micro-batch size is larger. Sibyl counts the micro-batch size that you set.

The field shows what Sibyl chooses and its memory estimate. A number that you enter is kept even when it does not fit. The field then says that llama.cpp keeps part of the model in system RAM, which is slower. Sibyl chooses again after a GPU change, because it saves only the values that you enter.

### Speculative decoding

Speculative decoding guesses the next tokens cheaply and lets the model check them. You choose one or more types, which Sibyl tries in order.

- The types `draft-simple`, `draft-eagle3`, `draft-dflash` and `draft-dspark` need a draft model. The Draft model list shows the installed drafters, each with the type that it needs, such as `draft-dflash`. Tick that type too. `draft-simple` uses a plain installed model that is smaller than this one, so the list shows the plain models only when `draft-simple` is ticked.
- If a draft model is set but no type that loads it is ticked, the save fails and names the type to tick. The form stays open with your changes.
- `draft-mtp` uses the model's own multi-token prediction layer.
- The `ngram-*` types need no second model.

A model cannot be its own draft model. If you delete a draft model, Sibyl turns speculative decoding off for the models that used it and reports an issue. Those models keep running.

#### Find a drafter

A drafter is a small model that is trained to draft tokens for one model, such as a DFlash or EAGLE-3 drafter. It runs inside its model's llama-server, and it cannot answer requests by itself. Sibyl does not list it as a model that clients can call. The model list shows it under the model that uses it.

1. On the Models screen, select a model and press `f`. In the web console, choose Drafters on the Models page.
2. Sibyl searches Hugging Face for drafters of the model and of the models that it was made from. A drafter marked "for the base model" was trained for a model further up. It accepts fewer of its tokens on a finetune, and it can make the finetune slower.
3. Choose a drafter. If it is not installed, choose a file to download. Q8_0 is the default. When the download finishes, open the drafter list again.
4. Choose the installed drafter, and confirm the test. Sibyl runs two prompts without and with the drafter. The test unloads the running models and takes a few minutes.
5. Read the result. It gives the speed without and with the drafter, and how many drafted tokens the model kept. If the drafter makes the model faster, turn it on.

The drafter's weights use GPU memory, so the automatic context of its model gets shorter when you turn it on.

### LoRA adapters

A LoRA adapter is a small file of weight changes that is trained for one model. For example, an adapter can teach a model the tools and the prompt format of one agent harness, such as Pi or Hermes Agent. llama-server loads each adapter with its model, and the adapter stays off until a request names it. One loaded model can then serve several harnesses, each with its own adapter, and no reload is necessary.

Sibyl loads GGUF adapters only. A repository with PEFT files, such as `adapter_model.safetensors`, needs a conversion first. The GGUF-my-LoRA Space on Hugging Face (`ggml-org/gguf-my-lora`) and llama.cpp's `convert_lora_to_gguf.py` do the conversion.

#### Find an adapter

1. On the Models screen, select a model and press `A`. In the web console, choose Adapters on the Models page.
2. Sibyl searches Hugging Face for GGUF repositories whose card names the model, or a model that it was made from, as the base of an adapter. "agent harness" marks a repository with the `harness-adapter` tag. An adapter "for the base model" was trained for a model further up, and it can work less well on a finetune.
3. Choose an adapter. If it is not installed, choose a file to download. The smallest file is the default, because some repositories also hold full models with the adapter merged in. When the download finishes, open the adapter list again.
4. Choose the installed adapter. Sibyl adds it to the model's adapters and applies the configuration.

An adapter file with a general name, such as `adapter.gguf`, takes the name of its repository. For example, `adapter.gguf` from `AtomicChat/Qwen4-35B-A3B-Pi-LoRA` becomes the model ID `qwen4-35b-a3b-pi-lora-adapter`.

#### Call a model with an adapter

A client asks for `<model>+<adapter>`, for example `qwen4-35b-a3b+qwen4-35b-a3b-pi-lora-adapter`. A preset can follow, as in `<model>+<adapter>:coding`. A request for the model alone runs without an adapter. `GET /v1/models` and the Ollama model list name each model and adapter pair. The model list in the TUI and the web console shows the name to call under each adapter.

The LoRA adapters section of the model settings form lists the installed adapters for the model's architecture. Tick an adapter to load it with the model. The scale multiplies the adapter's change. It goes from 0 to 4, and empty means 1.

- Sibyl compares each adapter with the model file before it saves the settings. The architecture and the shape of every adapter tensor must match, because llama.cpp refuses to load the model with an adapter that does not match.
- If you delete an adapter, or a new model file no longer matches it, Sibyl drops the adapter and reports an issue. The model keeps running without it.
- A model can load 8 adapters at most.
- llama-server does not batch requests that use different adapters together. Traffic that mixes adapters is slower than traffic for one adapter.
- Edge0 models, Strata packs and embedding models cannot load adapters.
- The adapters use GPU memory, so the automatic context of the model gets shorter when you add one.

### Mixture of Experts models

A Mixture of Experts (MoE) model sends each token through a few of its experts, so most expert weights are idle at any time. The form shows the Mixture of Experts settings only for a MoE model, and its description gives the size of the experts that stay in system RAM.

- Experts in system RAM keeps the expert weights of the first N layers, or `all` of them, in system RAM. The GPUs then hold the rest of the model and a longer context, and the CPU computes the experts.
- Expert GPU cache is GPU memory, in MiB, that keeps the most used experts so that the GPUs compute them. It needs experts in system RAM. The automatic context counts the cache, so a larger cache gives a shorter context.

A model larger than the RAM still runs. The kernel reads unused experts back from disk when a token needs them, which is slow. If you set `--load-mode` to `mlock` or `none` in the extra arguments, every expert stays in RAM instead.

## Reasoning

The Reasoning setting sets how much a reasoning model thinks before it answers, when a request does not say.

Model families use different names and values for this:

- gpt-oss reads `reasoning_effort` with levels such as `low` and `high`.
- Qwen3 reads `enable_thinking` as on or off.
- DeepSeek reads `thinking` as on or off.

Sibyl reads the chat template in the GGUF file to find the name and the values. The form then offers these choices:

- "Template default", which leaves the template's own default.
- The values that the template compares the variable with, such as `xhigh`. Sibyl also finds them when the template copies the variable into another name first, or looks the variable up in a map of levels. For example, Inkling 2 Mini maps `none`, `minimal`, `low`, `medium`, `high`, `xhigh` and `max` to numbers.
- If the template reads both levels and a switch, the levels and `off`. For example, Qwen3.8 reads `reasoning_effort` and `enable_thinking`.
- A text field, if the template lists no values.

The field is hidden when the template has no reasoning control that Sibyl knows. The System API refuses a value that the template does not take.

Sibyl passes the value to llama-server as `--chat-template-kwargs`. A request's own `reasoning_effort` or `chat_template_kwargs` wins over the setting.

## Sampling presets

A preset sets the sampling values for one use of a model. It starts from the model's recommended sampling:

1. The values in the model file (`general.sampling`).
2. If the file has none, the model family's published values (Qwen, Gemma, Llama, DeepSeek, Mistral, gpt-oss).
3. If the family is not known, llama.cpp's defaults.

The preset then adjusts them for a use:

| Preset | Change |
|---|---|
| `general` | None: the recommendation as it is. |
| `coding` | Temperature at most 0.6, so code is more consistent. |
| `agentic` | Temperature at most 0.6, so tool calls are more consistent. |
| `writing` | Temperature at least 0.8, and min-p at least 0.05, which keeps a higher temperature coherent. |

gpt-oss keeps OpenAI's one setting, temperature 1.0 and top-p 1.0, for every preset. These adjustments are Sibyl's own defaults, not the model vendors'.

### Pick a preset in a request

A client can pick a preset for one request without a model reload. Ask for the model name `<model>:<preset>`, such as `qwen3.8-flash-next-reap-288-fn-r1:coding`. The model lists show each model with each preset. The preset fills only the fields that the request leaves out. [API clients](api-clients.md) shows how to call the APIs.

## Inkling 2 Mini

Inkling 2 Mini is a looped Mixture of Experts model from Thinking Machines Lab. Its middle 12 layers run 3 times for each token. Sibyl runs it from llama.cpp b13082.

1. Download a variant from `unsloth/Inkling-2-Mini-GGUF` or from `ggml-org/Inkling-2-Mini-GGUF`. For the Unsloth repository, Sibyl downloads the file from its `Mainline_Support` folder, because llama.cpp cannot load the file of the same name at the top of the repository.
2. Open the model's settings and set Layout to one GPU, if the file fits on one GPU. The loop sends each token across the GPUs many times, so a model that spans GPUs is slow.
3. Leave the context size empty. Sibyl chooses the largest context that fits.

On the test host, the IQ4_NL variant (17.6 GB) gave these results on one Radeon RX 7900 XTX:

| Measurement | Result |
|---|---|
| Prompt speed, 512 tokens | 1,448 tokens per second |
| Generation speed | 29.9 tokens per second |
| Generation speed across two GPUs | 10.6 tokens per second |
| Memory for each context token, f16 KV cache | 134 KB |
| Memory for each context token, `q8_0` KV cache | 119 KB |

The context costs about four times as much as on a dense model of the same size, so a 24 GB GPU holds about 45,000 tokens. A micro-batch of 256 and a `q8_0` KV cache gave 69,632 tokens. With the experts of 6 layers in system RAM and an expert GPU cache of 1,024 MiB, the same GPU gave 106,496 tokens, and generation ran at 26.1 tokens per second. One GPU of the test host is on a slow PCIe link, which makes the result across two GPUs worse than on most hosts.

These limits apply:

- Experts in system RAM takes the first 6 layers at most. The model loops from layer 6, and llama.cpp gives wrong output with the experts of a looped layer in system RAM. Sibyl refuses a larger number.
- The Unsloth files need a llama.cpp fix that the AMD and Intel images of Sibyl have. The NVIDIA image does not have it.
- The `draft-mtp` type does not apply, and llama.cpp b12600 cannot run the model's DSpark drafter.
- The Reasoning setting offers `none`, `minimal`, `low`, `medium`, `high`, `xhigh` and `max`. The template refuses any other value.

### Inkling 2 Mini in Strata

On the AMD variant, the Strata engine runs the `.strata` packs of `strata-engine/Inkling-2-Mini-Strata`. Download `Inkling-2-Mini-SQ-20` from that repository. On one RX 7900 XTX it read a 4,825-token prompt at 2,174 tokens per second and generated at 67.7 to 79.6 tokens per second. The same prompt in llama.cpp with the IQ4_NL file ran at 702 and 26.2. A Strata model that spans the GPUs splits its experts across them. [The design](../design/overview.md#strata-models) gives the details.

## NemoChonk Nano 95B

On AMD, choose `Compact` (35.53 GiB) or `Ultra` (47.22 GiB) from [the Strata repository](https://huggingface.co/strata-engine/NemoChonk-Nano-95B-A7B-Preview-Strata). Start with Compact for less traffic between RAM and the GPU. The download includes the tokenizer and vision companion. The optional DMTP5 drafter is not enabled.

With the vision companion, chat requests can include screenshots in tool results as well as images in user messages. Send screenshots as `image_url` parts alongside the tool's text, not as base64 inside a JSON string.

The HIP engine uses one GPU. **Span does not pool the cards**: it selects GPU 0. Pin the model to choose another GPU. Experts that do not fit use system RAM or disk. Context defaults to 32,768 tokens per request; an explicit size must be between 4,096 and 1,048,576.

For two active chats, set **Parallel requests** to `2`. The chats share weights, not context. Long prompts normally take turns reading full chunks. When the shorter prompt has at most one base chunk left to read, it normally goes first. This includes a short follow-up to a cached conversation. Once one chat starts replying, the other reads smaller chunks between bursts of reply tokens. Two replies alternate tokens. A third request waits.

This favors responsiveness over total throughput. Two long prompts can both take longer to reach their first token than a single prompt. Image encoding still runs one request at a time.

**Prefill chunk** sets how many prompt tokens the engine normally reads at a time. **Automatic** uses the GPU default. Try `2048` or `4096` for long prompts. A larger chunk can reduce transfers from system RAM but needs more GPU memory, leaving room for fewer experts. It can also make a second chat wait longer. The engine still uses smaller chunks while another chat is replying. Measure again after changing this setting, including when returning to **Automatic**.

**Dynamic** keeps the 2048-token workspace and borrows up to a quarter of the GPU expert pool for 4096-token chunks when at least 8192 uncached text tokens remain. If there is not enough space, it stays at 2048. Both prompt readers can share the temporary space. The engine restores the displaced experts before replying, when a read is cancelled or when an image arrives. This trades extra copy time for more space for experts during replies. It does not change the context limit.

With two slots, Dynamic can pause a large text chunk between layers to let a short request reply sooner. The first interruption allocates 144 MiB of host RAM for the paused work. Long replies share time with the original read. A request that arrives during an image read still waits for the current chunk.

Two Dynamic text readers give the chat with less uncached work up to three reads before the other gets a turn. The engine also saves a checkpoint 64 tokens before the end of a long prompt if there is no nearby checkpoint. This costs an extra step on the first read but can avoid rereading thousands of tokens when the last message changes. It keeps the two most recent turn boundaries within the existing checkpoint limit.

To compare these policies independently, add `--no-weighted-prefill` or `--no-tail-cache` to the model's `args` list. Both switches apply only to two-slot Dynamic mode. Remove both for the defaults.

Add `--batch-moe` to `args` to run two text replies or two similarly sized prompt reads in one expert batch. Each request keeps its own attention cache, recurrent state and sampler. The two readers share the existing chunk budget, not two full chunks. Images, interrupted chunks and a reply competing with a prompt use the normal scheduler. With weighted reads on, substantially different prompt lengths still favor the shorter read. Batching is off by default; remove the flag to switch it off.

On a two-card HIP host, `--hip-peer` in `args` lets two-slot Dynamic NemoChonk on GPU 0 use up to 8 GiB on GPU 1 for prompt processing. Both cards must have the same GPU architecture. Attention, KV and decoding stay on GPU 0. GPU 1 computes a subset of the missing experts; the host still supplies the remainder. Stack fitting reserves the full allowance before placing voices. Check `hip_peer_experts` and increasing `hip_peer_pairs` in the engine metrics: if the peer cannot start, the primary continues alone. Remove the flag to disable it.

An opted-in Hermes gateway can prepare the text prefix of a partially completed tool batch. The router only advertises this for a resident local stack. Strata won't replace another chat's cache for this work. Ordinary requests interrupt it, and the final request reuses only matching token checkpoints.

Each slot reserves a full cache. Choose `int8` under **Strata KV cache** to reduce key and value storage; the attention index stays at BF16. Two INT8 slots still use more memory than one BF16 slot and can displace experts from the GPU. Measure again after an image update or a change to context, slot count, GPU, vision or cache format before using a stack.

## Qwen4-35B-A3B

Qwen4-35B-A3B is a Mixture of Experts model with a 20B n-gram embedding table, which the GGUF files keep in a second file. Sibyl runs it in two ways:

- llama.cpp b13082 or later runs the GGUF files, such as `Q8_0` from `unsloth/Qwen4-35B-A3B-GGUF`. The model can span the GPUs. Older llama.cpp releases stop with `unknown pre-tokenizer type: 'qwen4'`.
- On the AMD variant, the Strata engine runs a pack from `strata-engine/Qwen4-35B-A3B-Strata` on one GPU. The first load prepares the model locally and needs several GB of cache space plus 5 GB of free space. It leaves the original weights in place. Later loads, including changes to the KV cache format, reuse the conversion.

The second file holds the n-gram table, and llama.cpp keeps it in system RAM. The download picker rates `Q8_0` as "fits in VRAM" on two 24 GB GPUs, because 37.7 GB of its weights go to the GPUs.

On the test host, at temperature 0 with reasoning off:

| Engine | GPUs | Prompt, 4,233 tokens | Generation |
|---|---|---|---|
| llama.cpp b13082 Vulkan, `Q8_0` | 2 | 2,255 tokens per second | 76.5 to 77.4 tokens per second |
| llama.cpp b13082 HIP, `Q8_0` | 2 | 4,235 tokens per second (4,148 tokens) | 63.6 tokens per second |
| Strata (previous engine), `Balanced` with MTP | 1 | 2,114 tokens per second | 90.1 to 106.0 tokens per second |

The benchmark on the same host gave Vulkan 3,278 prompt and 87.7 generated tokens per second, and HIP 2,332 and 64.9. On the AMD variant, set the model's Backend to `vulkan` to run the `Q8_0` file on the Vulkan build. The Strata models stay on HIP.

## Measure a model's memory

Sibyl estimates the GPU memory of a GGUF model from its file. It cannot estimate a Strata pack, or the audio buffers of a voice model. A measurement gives a figure for both.

1. On the Models screen, select the model and press `m`. In the web console, choose Measure memory on the Models page.
2. Wait. Sibyl unloads the running models and loads this model alone. Strata Qwen4, NemoChonk and voice models load once at their configured context. Other chat models load at 4,096 and 16,384 tokens or their smaller native limit.
3. Read the result on the `Measured` line of the model's details, or at the top of its settings page in the web console.

The result names the image that ran the model. After an update, the line says to measure again. Stop other GPU programs, such as ComfyUI, before you measure, because their memory counts too.

## Benchmark the backends

A backend is the GPU library that llama.cpp uses: `hip` (ROCm), `cuda` or `vulkan`. The benchmark tells you which backend of your image is faster on one model.

1. On the Models screen, select a model and press `b`. In the web console, choose Benchmark on the Models page.
2. Wait a few minutes. Sibyl unloads the running models and measures each backend of your variant on that model.
3. Read the result in the model's details on the Models screen. The TUI names a faster backend only when it generates at least 5% faster. A smaller gap is within the noise of one run, so it says that the backends are within 5% of each other.
4. If you want the faster backend, set it for the model:
   - On an AMD host, open the model's settings and set Backend. The HIP image holds a Vulkan build too, so the other models keep their backend.
   - On an NVIDIA or Intel host, change the backend on the Hardware screen. It applies to every model, because those images hold one build.

## Optimize a model

The optimizer measures llama.cpp settings for one model on your hardware, and recommends the fastest that loads. It covers the backend, the split mode across GPUs, the KV cache type, the batch sizes, the MoE layers in system RAM and, for throughput, the number of parallel requests. [The optimizer design](../design/optimizer.md) describes each stage.

1. On the Models screen, select a model and press `o`. In the web console, open the model's page and use the Optimizer section.
2. Choose what to optimize for:
   - One user: generation speed, then prompt speed. Use this for one person or one agent.
   - Throughput: the total speed over parallel requests, where each request keeps at least half the speed of one alone.
3. Wait 5 to 15 minutes. Sibyl unloads the running models while the optimizer runs. Press `o` again to cancel.
4. Read the result in the model's details: the speed now, the best speed, and each setting that changes.
5. Press `a` to apply the settings. In the web console, use "Apply these settings". If a different backend was faster, Sibyl asks whether to switch the backend too. On an AMD host, only this model switches. On the other variants, the backend applies to every model.

If the router has a provider with a key, you can choose an advisor when you start. The advisor is a provider model that proposes more settings after the fixed stages, and the optimizer measures them like the others. It gets the GPUs, the system RAM, the model facts and the measurements. It gets no prompts, no user data and no file paths. Each run makes one call, and the router counts its cost under `@optimizer`.

A setting wins only when it beats the settings now by more than 3 percent and by more than the noise of the runs. The optimizer applies nothing by itself. A result is for the hardware and the llama.cpp version of the run, so run it again after an update.

## Model pools

A model pool is an extra disk for models. Sibyl encrypts it and mounts it under `/var/lib/sibyl-pools`. The disk must be at least 16 GiB. It cannot be the system disk, or a disk that is mounted or in use.

### Make a pool

1. On the Host screen, press `p`. In the web console, open the Host page and use "Make a pool from a disk".
2. Choose the disk. The disk is erased.
3. Type the disk's serial number to confirm.
4. Write down the recovery key that Sibyl shows. Sibyl shows it once. You need it to move the pool to another computer.

Downloads can then go to the pool. If a model with the same ID is in two places, Sibyl uses the copy in the models folder first, then the copy in the lowest pool.

### Detach a pool

1. On the Host screen, select the pool and press `x`. In the web console, use Detach on the Host page.

llama-swap unloads its models first. The data and the key file stay on the disk.

## Related

- [Configuration](../reference/configuration.md): every model setting field and its allowed values.
- [System API](../reference/system-api.md): the routes for models, downloads and pools.
- [Design](../design/overview.md): how the downloads, the context fit and the MoE offload work.
