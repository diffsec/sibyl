# System API reference

The System API is the management API of a Sibyl host. The `sibyl` TUI, the web console and the setup wizard use it, and you can call it from your own scripts. This page lists every route. The code is in `cmd/sibyl-api` and `internal/api`, and the routes are registered in `Handler()` in `internal/api/api.go`.

The design of the System API, the host agent and `sibyl-hostd` is in [the design overview](../design/overview.md). The router's own design is in [the router design](../design/router.md).

## Contents

1. [Base URL and authentication](#base-url-and-authentication)
2. [Requests, responses and errors](#requests-responses-and-errors)
3. [Host actions and the 202 queued response](#host-actions-and-the-202-queued-response)
4. [Status and services](#status-and-services)
5. [Hardware](#hardware)
6. [Models](#models)
7. [Stacks and voice clips](#stacks-and-voice-clips)
8. [Downloads and Hugging Face](#downloads-and-hugging-face)
9. [Host and pools](#host-and-pools)
10. [Updates](#updates)
11. [Router](#router)
12. [Calibration](#calibration)
13. [Integrations](#integrations)
14. [Other endpoints on port 8443](#other-endpoints-on-port-8443)

## Base URL and authentication

Send every request to this base URL:

```
https://<address>:8443/system
```

Caddy, the TLS proxy of the host, removes the `/system` prefix and sends the request to the System API container. For example, `GET https://<address>:8443/system/status` reaches the route `GET /status`.

Every route except `GET /health` needs the System API key as a bearer token:

```bash
curl --cacert ca.crt -H "Authorization: Bearer $(cat api.key)" https://<address>:8443/system/status
```

- The key is in `/var/lib/sibyl-operator/api.key` on the host. Members of the `sibyl-operators` group can read it.
- The CA certificate of the host is in `/var/lib/sibyl-operator/ca.crt`. [First boot](../getting-started/first-boot.md) explains how to trust it.
- A missing or wrong key returns `401` with `{"error": "missing or invalid API key"}`.
- The System API key gives full control of the host. It is not an inference key. The router refuses it on `/v1`, and the Ollama shim refuses it on `/api`. [API clients](../guides/api-clients.md) explains the inference keys.

The web console is also served by the System API, under `/console/`. Its pages are not API routes. They use a session cookie, not the API key. [Consoles](../guides/consoles.md) describes it.

## Requests, responses and errors

Request and response bodies are JSON.

- The System API refuses a body with an unknown field, and a body over 1 MiB. Both return `400` with `invalid JSON body: ...`.
- A route that takes a body needs a body, even when every field is optional. Send `{}` in that case.
- An error is a JSON object with one field: `{"error": "<message>"}`. The message says what to change.

| Status | Meaning |
|---|---|
| `200` | Done. The body holds the result. |
| `201` | Created. Only `POST /router/clients` returns it. |
| `202` | Accepted. The work continues in the background. See [the next section](#host-actions-and-the-202-queued-response). |
| `400` | The body is not valid JSON, has an unknown field, or a query parameter is wrong. |
| `401` | The API key is missing or wrong. |
| `404` | The model, download, client, provider, proposal or benchmark does not exist. |
| `409` | The request conflicts with the current state, such as a built-in client or a download that cannot be canceled. |
| `422` | A value failed a check. The host was not changed. |
| `500` | The System API failed to read or write its files. |
| `502` | An upstream service failed: Hugging Face, a provider, Open WebUI, the router or models.dev. |
| `503` | A part is not configured or not ready, such as `sibyl-hostd` before it writes its state. |

## Host actions and the 202 queued response

Some routes change the host itself: the hostname, the network, accounts, pools, updates and reboots. These changes need root. The System API runs as the unprivileged `sibyl` user, so it queues a request for `sibyl-hostd`, the root agent of the host.

1. The System API checks the request with the same rules as `sibyl-hostd`. A request that fails the check returns `422` and is not queued.
2. The System API writes the request to the queue and waits up to 45 seconds for the result.
3. If the result arrives in time, the route returns `200` with the result. If the action failed, the route returns `422` with the result.
4. If the result does not arrive in time, the route returns `202` with `{"id": "<request id>", "status": "queued"}`. Call `GET /host/requests/{id}` later to read the result.

A host action result has these fields:

| Field | Content |
|---|---|
| `id` | The request ID |
| `action` | The action, such as `hostname`, `network` or `pool-create` |
| `ok` | `true` if the action succeeded |
| `error` | The reason for a failure |
| `message` | Extra information for the user |
| `secret` | A value that is shown once and never logged |
| `finished` | The time the action finished |

If host actions are not configured, these routes return `503` with `host actions are not configured`.

Service restarts and benchmarks use a different agent, the host agent. These routes return `202` at once and do not wait. `POST /services/{name}/restart` returns `{"status": "queued"}`. `POST /models/{id}/benchmark` returns `{"status": "queued"}`, and `GET /models/{id}/benchmark` shows the progress.

## Status and services

| Method and path | Body | Response | What it does |
|---|---|---|---|
| `GET /health` | None | `{"status": "ok"}` | Liveness check. Needs no API key. |
| `GET /status` | None | `version`, `image_tag`, `variant`, `backends`, `gpus` (count), `hardware`, `services`, and `errors` if a part failed | The overview that the Status screens show. |
| `GET /services` | None | `updated` and `units`: a map of unit name to `active`, `sub` and `since` | The states of the Sibyl units. The host writes them every 15 seconds. |
| `POST /services/{name}/restart` | None | `202`, `{"status": "queued"}` | Asks the host agent to restart one unit. `{name}` is one of `llama-swap`, `router`, `open-webui`, `caddy`, `arcane` or `system-api`. Another name returns `400`. |
| `POST /apply` | None | The apply result (see below) | Regenerates the llama-swap configuration and the backend drop-in from the current files. |

An apply returns this result. `PUT /hardware`, `PUT /models/{id}`, `DELETE /models/{id}` and `POST /apply` return it.

| Field | Content |
|---|---|
| `models` | The number of models in the llama-swap configuration |
| `issues` | Models with a problem, and whether they were skipped |
| `config_changed` | `true` if the llama-swap configuration changed. llama-swap reloads it by itself. |
| `backend_changed` | `true` if the backend or the GPU set changed. The host agent then reloads systemd and restarts `llama-swap`. |

After each apply, the System API also updates Open WebUI in the background. See [Integrations](#integrations).

## Hardware

| Method and path | Body | Response | What it does |
|---|---|---|---|
| `GET /gpus` | None | A list of GPUs in PCI order | The GPUs that the System API detects in sysfs. |
| `GET /hardware` | None | `backend`, `gpus`, `layout` | The current hardware choice. |
| `PUT /hardware` | `{"backend", "gpus", "layout"}` | The apply result | Saves the hardware choice and applies it. |

Each GPU in `GET /gpus` has these fields: `index`, `pci_address`, `vendor`, `vendor_id`, `device_id`, `driver`, `vram_total_bytes`, `vram_used_bytes`, `visible_vram_bytes`, `pcie_link_width`, `pcie_link_speed` and `arch`. Some fields are missing when sysfs does not report them.

The hardware fields:

| Field | Values |
|---|---|
| `backend` | `hip`, `vulkan` or `cuda`. The host image variant decides which backends exist. `GET /status` lists them in `backends`. |
| `gpus` | The selected GPUs, as indexes into the `GET /gpus` list |
| `layout` | `span` or `pin`: the default way to place a model on the selected GPUs |

A value that does not fit the variant or the detected GPUs returns `422`.

## Models

| Method and path | Body | Response | What it does |
|---|---|---|---|
| `GET /models` | None | A list of installed models | Every model in the models directory and in the model pools, with its settings. |
| `PUT /models/{id}` | The model settings | The apply result | Replaces the settings of one model and applies them. |
| `DELETE /models/{id}` | None | The apply result | Deletes the model file and all of its shards, or the folder of an Edge0 model or a Strata pack, removes its settings, and applies. A folder that holds other Strata packs keeps them. |
| `POST /models/{id}/benchmark` | None | `202`, `{"status": "queued"}` | Asks the host agent to run `llama-bench` on the model with each backend image. `422` for an Edge0 or a Strata model, which llama.cpp cannot run. |
| `GET /models/{id}/benchmark` | None | The benchmark state | The progress or the result of the last benchmark. `404` if no benchmark ran. |
| `POST /models/{id}/optimize` | `{"profile": "single"}` or `"throughput"`, and an optional `"advisor": {"provider": "...", "model": "..."}` | `202`, the optimizer state | Starts the optimizer for a chat model. It unloads the models while it runs. The advisor must be a provider of the router. `409` while another run goes. |
| `GET /models/{id}/optimize` | None | The optimizer state | The stage, every measured result, and the recommendation when the run is done. `404` if no run took place. |
| `DELETE /models/{id}/optimize` | None | `202` | Cancels the run. The tool that runs on the host finishes first. |
| `POST /models/{id}/optimize/apply` | `{"backend": true}` or `false` | The apply result | Writes the recommended settings. With `backend` true, it also switches the backend when the run found a faster one. If the running image holds that backend's build, only this model switches, through its `backend` setting. Otherwise the hardware backend changes, for every model. `409` if the settings did not load at the model's context. |
| `GET /running` | None | The running models | The models that llama-swap runs, the loads that wait, and the last failed load of each model. `502` when llama-swap does not answer. |
| `POST /models/{id}/load` | None | `202`, `{"status": "loading"}` | Starts the model in the background, through llama-swap. llama-swap first stops the models that cannot run with it. `409` while the model is loading, `422` for a drafter or a LoRA adapter, and `422` when the host lacks the free system RAM needed for Edge0, a Strata PLE table or the Strata image reader. |
| `POST /models/{id}/unload` | None | `{"status": "unloaded"}` | Stops the model. `422` for a drafter or a LoRA adapter, which stops with its model. |
| `GET /models/{id}/drafters?refresh=1` | None | The drafter search | Searches Hugging Face for DFlash and EAGLE-3 drafters of the model. A search is cached for 6 hours. `refresh=1` skips the cache. `422` for a drafter, `502` when Hugging Face fails. |
| `GET /models/{id}/adapters?refresh=1` | None | The adapter search | Searches Hugging Face for GGUF LoRA adapters of the model and of the models that it was made from. A search is cached for 6 hours. `refresh=1` skips the cache. `422` for a drafter, an adapter, or an Edge0 or Strata model, `502` when Hugging Face fails. |
| `POST /models/{id}/drafter-test` | The `speculative` settings to try | `202`, `{"status": "running"}` | Measures the model without and with the drafter, then restores the model's `speculative` settings. It unloads the running models. `409` while another test runs. |
| `GET /models/{id}/drafter-test` | None | The drafter test | The progress or the result of the last drafter test. `404` if no test ran. |
| `POST /models/{id}/measure` | None | `202`, `{"status": "running", "contexts": [...]}` | Loads the model alone and records the peak VRAM on each GPU while it answers one request. Strata Qwen4, NemoChonk and voice models run once at their own context. Other chat models run at 4,096 and 16,384 tokens, or at their native context when smaller. It unloads the running models and restores `ctx_size`. `422` for a drafter, an adapter or an embedding model. `409` while a measurement or a drafter test runs. |
| `GET /models/{id}/measure` | None | The measurement | `status` is `running` (with `step`), `failed` (with `error`) or `done` (with `measurement`). `404` if no measurement ran. |

Each model in `GET /models` has these fields:

| Field | Content |
|---|---|
| `id`, `path`, `pool`, `size_bytes`, `shards` | The model, its file, its pool (empty for the models directory), its size and its number of shard files |
| `vision`, `vision_path`, `vision_bytes` | Whether image input is enabled. If a companion is installed, its path relative to the model root or pool, and its size, separate from `size_bytes` and `shards`. |
| `engine`, `family`, `context`, `ram_bytes` | `engine` is `edge0` for an Edge0 model folder, `strata` for a Strata pack, and missing for a GGUF model. A Strata pack has a `family`, `inkling` or `qwen4`, its `size_bytes` counts the PLE table and the MTP head, and its `ram_bytes` is the PLE table that it keeps in RAM. For an Edge0 model, `path` is the folder, `size_bytes` is the size of all its files, `context` is the context length that the folder declares, and `ram_bytes` is the system RAM that the model keeps while it runs on one GPU. An Edge0 model that spans GPUs keeps less. Edge0 and Strata models have no `meta` and no `fit`. |
| `settings` | The settings that the owner chose |
| `fit` | The context size and KV cache types that the model runs with, where Sibyl chooses them |
| `meta` | What the model file says about its context, and `base_repos`, the Hugging Face repositories in its `general.base_model.*` keys. Missing if the file header cannot be read. |
| `benchmark` | The last benchmark, if one ran |
| `measured` | The last measurement, if one ran: `image_tag`, `parallel` (if set), `strata_kv` (the effective format, including `bf16` for default NemoChonk, omitted for automatic Inkling), `contexts`, `bytes` (peak VRAM on each detected GPU at each context), and `bytes_per_token` for two-context measurements. NemoChonk records `strata_prefill`, the effective base token width from `engine.chunk`, `strata_prefill_requested` when explicitly set, and `strata_dynamic_prefill: true` for validated dynamic mode. Dynamic mode requires `engine.dynamic_prefill: 1` and a 2048-token base; other modes require the dynamic metric to be zero or absent. Mode or explicit-width mismatches fail measurement. Strata Qwen4 and NemoChonk record `vision` when enabled. Qwen4 also records `expert_cache_mib` within the peak. `stale` is `true` when the running image differs from `image_tag`. |
| `drafter` | `true` for a DFlash or EAGLE-3 drafter. llama-swap, the router and the Ollama list do not serve it, and it has no `fit`. |
| `drafters` | The number of drafters on Hugging Face, from the last search. Missing until a search finishes. `GET /models` starts the searches in the background. |
| `kind` | `speech` or `transcription` for a voice model, which Sibyl reads from its `mmproj` file. Missing for a chat or embedding model. A voice model has no `fit`, and it reports `vision` as `false`. |
| `adapter` | `true` for a GGUF file with `general.type` `adapter`. llama-swap, the router and the Ollama list do not serve it alone, and it has no `fit` and no settings. `meta.adapter` gives its `type`, its `alpha`, and `alora` for an activated LoRA. |

The settings body of `PUT /models/{id}` has these fields: `layout`, `ctx_size`, `embedding`, `hidden`, `vision`, `sampling`, `speculative`, `kv_cache`, `strata_kv`, `strata_prefill`, `strata_dynamic_prefill`, `moe`, `fit`, `preset`, `reasoning`, `parallel`, `tensor_split`, `batch`, `ubatch`, `split_mode`, `backend`, `lora` and `args`. `strata_prefill` selects NemoChonk's native prefill chunk width: `2048` or `4096` tokens. Omitted or `0` leaves the native engine default unchanged; it does not select a fixed hardware default. Alternatively, `strata_dynamic_prefill: true` with `strata_prefill` omitted/`0` enables a 2048-token base that can temporarily borrow hot-expert VRAM for 4096-token long text-only reads, falling back to the base on allocation failure and retaining smaller mixed-image reads. Dynamic mode supports one or two slots. Stacks inherit both settings and require a measurement matching the prefill mode and width. [Configuration](configuration.md) describes each field and its range. The route returns `404` for a model that is not installed. It returns `422` in these cases:

- A value is out of range.
- `strata_kv` is set on a non-Strata model or names a format unsupported by the pack's family.
- `strata_prefill` is nonzero on anything except Strata NemoChonk, or is not `2048` or `4096`.
- `strata_dynamic_prefill` is `true` on anything except native Strata NemoChonk, or is combined with nonzero `strata_prefill`.
- `vision` is `true` without a matching companion, or for an embedding model, a drafter or a voice model.
- `embedding` is `true` for a voice model.
- `moe` is set, but the model file has no experts.
- `reasoning` does not match what the model's chat template reads.
- `speculative.draft_model` names the model itself, a model that is not installed, or a LoRA adapter.
- The model is a LoRA adapter. An adapter has no settings of its own.
- A `lora` entry names an adapter that is not installed, a file that is not a LoRA adapter, or an adapter whose architecture or tensor shapes do not match the model. The error names the entry, as in `lora qwen-pi: ...`.
- `lora` is set on an Edge0 or Strata model, a drafter, or an embedding model.
- An extra argument in `args` does not match `^[A-Za-z0-9_.,:=/+-]+$`, or sets a flag that Sibyl sets, such as `--model`, `--port` or `--device`.

The benchmark state has these fields:

| Field | Content |
|---|---|
| `status` | `queued`, `running`, `done` or `failed` |
| `updated` | The time of the last status change |
| `results` | Per backend: `prompt_tokens_per_second`, `generation_tokens_per_second`, or `error` |
| `recommended` | The backend with the fastest token generation |

`GET /running` returns `models`, a list of `id` and `state` (llama-swap's process state, such as `starting` or `ready`), and `loading`, the IDs that a load still waits for. `errors` maps each model to the error of its last failed load. An error goes away when the model loads again.

The drafter search has these fields:

| Field | Content |
|---|---|
| `model` | The model ID |
| `source` | The repository that the search started from: the model's download record, or else the first `base_repos` of its file |
| `lineage` | Each repository in the search, with its number of `base_model` steps above the source |
| `drafters` | Each drafter: `repo`, `spec_type` (`draft-dflash` or `draft-eagle3`), `base` (the repository that its card names), `depth`, `downloads`, `likes`, `match` and `installed` |
| `searched` | The time of the search |

`match` is `model` when the drafter's card names the source or the repository one step above it, and `base` for a model further up. `installed` is the ID of the installed model that came from the drafter's repository.

The adapter search has the fields `model`, `source`, `lineage` and `searched` of the drafter search. `adapters` lists each repository: `repo`, `base`, `depth`, `downloads`, `likes`, `harness`, `match` and `installed`. `harness` is `true` for a repository with the `harness-adapter` tag. `match` and `installed` have the same meaning as in the drafter search.

The drafter test has these fields: `status` (`running`, `done` or `failed`), `updated`, `speculative`, `without` and `with`, `speedup` and `error`. `without` and `with` each have `tokens_per_second`, `tokens`, `drafted` and `accepted`. `speedup` is `with` over `without`.

The benchmark leaves out HIP when a selected GPU has a ROCm target that the HIP image does not support. That backend then shows the error `not run: the HIP image does not support a selected GPU`.

## Stacks and voice clips

A stack is a chat model and its voice models, which run together under one name. A client names the stack, and the router sends each request to the member for its path. [Model stacks](../guides/models.md#run-a-model-stack) shows how to make one, and `docs/design/model-stacks.md` has the design.

| Method and path | Body | Response | What it does |
|---|---|---|---|
| `GET /stacks` | None | A list of stack fits | Each stack with its members, their GPUs and memory, and the context of the chat model. |
| `PUT /stacks/{name}` | The stack | The apply result | Checks the stack and its fit, saves it in `stacks.yaml`, and applies. `422` when a check or the fit fails, with the reason. A failed `PUT` leaves `stacks.yaml` as it was. |
| `DELETE /stacks/{name}` | None | The apply result | Removes the stack and its llama-swap entries. `404` if it does not exist. |
| `POST /stacks/{name}/fit` | The stack | A stack fit | Runs the checks and the fit of the stack, and saves nothing. A stack that fails a check comes back with `fits: false` and the reason, not `422`. The TUI and the console show it before the save. |
| `POST /stacks/{name}/load` | None | `202`, `{"status": "loading", "members"}` | Loads members sequentially. For Strata Qwen4 and NemoChonk, embedding and voice models load before chat. `409` while the stack loads, `422` when it no longer fits. |
| `GET /voices` | None | A list of clips | Each reference clip: `name`, `format`, `bytes`, `seconds` and `used_by` (the stacks that speak with it). |
| `PUT /voices/{name}` | The WAV or MP3 file | The clip | Stores a reference clip. `422` for a file that is not WAV or MP3, or that is shorter than 1 second or longer than 60 seconds. The body is at most 16 MiB. |
| `DELETE /voices/{name}` | None | `{"status": "deleted"}` | Deletes a clip. `409` while a stack speaks with it. |

A stack has these fields:

| Field | Content |
|---|---|
| `chat` | The ID of the chat model. Required. |
| `parallel` | Chat slots. Empty or 0 inherits the model setting, as for each voice member. [Model limits](configuration.md#model-settings-modelsyaml) apply. |
| `preset`, `sampling` | Optional chat defaults. Explicit stack fields override the stack preset, then the model defaults. A client can still override each field. |
| `min_ctx` | The smallest chat context per request. The fit fails below it. |
| `speech` | A list of voices: `name`, `model` (a speech model), optional `speaker` (a clip name) and optional `parallel`. The first voice is the default. |
| `transcription` | The ID of a transcription model, optional. |
| `transcription_parallel` | Optional slot override for `transcription`. Requires a transcription model. |
| `voice_cloning` | `true` lets a client send its own reference clip, when the client allows it too. The default is `false`. A `speaker` that the owner sets is not affected. |

The stack name and the voice names use 1 to 32 lowercase letters, digits and dashes. A stack name cannot be `auto`, a routing profile, or the ID of an installed model.

The fit runs in three steps:

1. The embedding models keep their memory. For NemoChonk, the fit also reserves the measured chat peak on its GPU before placing voices.
2. Each voice member goes to the GPU with the most free memory. Its memory is its measurement (`POST /models/{id}/measure`), or else twice its files and 1 GiB.
3. Other chat models fit in what is left. A GGUF model gets the context fit, as when it runs alone. A Strata or Edge0 model needs a measurement. Strata checks the KV cache format. Qwen4 and NemoChonk require a matching context, slot count, GPU and vision setting. NemoChonk also requires a recorded effective prefill width matching the requested mode and, when explicit, the requested width. Changing the width or switching between automatic and explicit requires remeasurement; missing or mismatched engine widths fail measurement rather than saving a peak. Only Qwen4 reports a measured expert cache size that the fit can shrink.

The fit leaves 512 MiB free on each GPU. A stack fit has the fields `name`, `stack`, `members` (each with `entry`, `model`, `role`, `voice`, `speaker`, `parallel`, `slots`, `gpus`, `bytes` and `measured`), `gpus` (each with `index`, `total_bytes`, `embedding_bytes`, `voice_bytes` and `chat_bytes`), `chat_ctx`, `fits`, `error` and `notes`. `parallel` is the optional override; `slots` includes inheritance (0 for an engine-selected count). These are settings, not live occupancy. `chat_ctx` is per request. Notes flag missing measurements, a different image or slot count, and the extra memory concurrent Strata requests can use.

`DELETE /models/{id}` returns `409` while a stack uses the model.

## Downloads and Hugging Face

| Method and path | Body | Response | What it does |
|---|---|---|---|
| `GET /hf/search?q=<term>&limit=<n>` | None | A list of repositories | Searches Hugging Face for GGUF and Strata repositories, most downloaded first. `q` must be 1 to 200 characters. `limit` is 1 to 100, and the default is 30. |
| `GET /hf/repos/{owner}/{name}?revision=<sha>` | None | `repo`, `revision`, `vram_bytes`, `ram_bytes`, `variants` | The complete GGUF variants of a repository at one commit, each with its size and `fit`. An Edge0 repository has one variant, the whole folder, with `engine` set to `edge0` and `ram_bytes`. Its `fit` is `split` when the host's RAM holds the model, and `no` when it does not. A Strata repository has one variant for each pack, with `engine` set to `strata`. Without `revision`, the System API uses the current commit. A given `revision` must be a 40-character commit SHA. |
| `GET /downloads` | None | A list of download jobs | Every download job. |
| `POST /downloads` | `{"repo", "variant", "revision", "pool"}` or `{"model_id", "repo", "revision"}` | `202` and the new job | Queues a model download or adds only a vision companion to an installed model. `revision` and `pool` are optional. For a new model the default is the models directory. |
| `GET /downloads/{id}` | None | One job | The progress of one job. `404` if it does not exist. |
| `DELETE /downloads/{id}` | None | `{"status": "canceled"}` | Cancels a job. `409` if the job cannot be canceled. |
| `POST /downloads/{id}/retry` | None | `202`, `{"status": "queued"}` | Resumes a failed job. `409` if the job cannot be retried. |

For a variant with image input, `vision_bytes` is the companion's share of the total download `size_bytes`. Requesting the same variant and pool again can add the missing companion to a previous Sibyl download whose base files match. That job lists and counts only the new file.

To install a companion without a managed download record, send `{"model_id":"<installed ID>","repo":"owner/name"}`. Omit `repo` to use the recorded source or, for a manual Strata pack, the official repository for its family. The model ID selects the folder and pool; do not send `variant` or `pool`. A missing model returns `404`; an unsupported model, a companion already installed, or no matching source returns `422`. The job reports `model_id` and `companion_only: true`. Before fetching the companion it checks the SHA-256 of the installed Strata pack or every GGUF shard against the pinned revision. A mismatch fails the job without modifying the installation. The job never downloads the base model or changes its settings.

The `fit` of a variant is one of these values:

| Value | Meaning |
|---|---|
| `gpu` | The weights that llama.cpp puts on the GPUs fit in the VRAM of the selected GPUs, less 2 GiB per GPU for the KV cache. When the file is larger than that VRAM, the System API reads the tensor index of each GGUF file with a range request. It does not count the input layer, which llama.cpp keeps in system RAM. |
| `split` | The model needs system RAM as well. |
| `no` | The model exceeds the memory budget. For NemoChonk this includes the 10 GB minimum on the first card; a second card does not add to it. |
| `unknown` | A selected GPU does not report its VRAM, or the system RAM needed for the estimate is unknown. |

A download job has these fields: `id`, `repo`, `revision`, `variant`, `dir`, `pool`, `files`, `status`, `bytes_done`, `bytes_total`, `error`, `created` and `updated`. `status` is `queued`, `downloading`, `verifying`, `done`, `failed` or `canceled`. A job that fails a check returns `422` from `POST /downloads`. When a job finishes, the System API applies the configuration.

The Hugging Face token routes are under [Integrations](#integrations). [Models](../guides/models.md) explains downloads and gated models.

## Host and pools

All routes in this section except `GET /host` and `GET /pools` are host actions. They return `200`, `202` or `422` as [host actions](#host-actions-and-the-202-queued-response) describes.

| Method and path | Body | Response | What it does |
|---|---|---|---|
| `GET /host` | None | The host state (see below) | What `sibyl-hostd` last saw on the host. `503` before `sibyl-hostd` writes its first state. |
| `GET /host/requests/{id}` | None | A host action result, or `202` with `{"id", "status": "queued"}` | The result of a host action that took longer than 45 seconds. |
| `PUT /host/hostname` | `{"hostname"}` | A host action result | Sets the static hostname. |
| `PUT /host/network/{iface}` | `{"method", "address", "gateway", "dns", "rollback_seconds"}` | A host action result | Sets DHCP or a static IPv4 address on one ethernet interface. The change rolls back by itself unless a confirm follows. |
| `POST /host/network/confirm` | None | A host action result | Keeps the last network change. |
| `PUT /host/users/{name}` | `{"keys", "github"}` | A host action result | Creates an operator account, or replaces its SSH keys. |
| `DELETE /host/users/{name}` | None | A host action result | Deletes an operator account that `sibyl-hostd` created, and its home directory. |
| `GET /pools` | None | `{"pools", "disks"}` | The model pools, and the disks that can become a pool. |
| `POST /pools` | `{"disk", "confirm"}` | A host action result | Erases a disk and makes it a model pool. |
| `DELETE /pools/{name}` | None | A host action result | Unmounts a pool and keeps its data. |

The host state of `GET /host` has these fields:

| Field | Content |
|---|---|
| `updated` | The time `sibyl-hostd` wrote the state |
| `hostname` | The hostname |
| `interfaces` | Per interface: `name`, `type`, `mac`, `state`, `connection`, `method`, `addresses`, `gateway`, `dns` |
| `users` | Per account: `name`, `uid`, `groups`, `managed`, `operator`, `admin`, `keys` (the number of SSH keys) |
| `pending_network` | A network change that waits for a confirm: `interface`, `checkpoint`, `expires` |
| `pools` | The model pools |
| `update` | The host image versions. See [Updates](#updates). |
| `disks` | The disks that can become a pool |
| `errors` | Parts of the state that `sibyl-hostd` failed to read |

The fields of the network body:

| Field | Content |
|---|---|
| `method` | `dhcp` or `static` |
| `address` | The IPv4 address with its prefix length, such as `192.168.1.26/24`. Only for `static`. |
| `gateway` | The IPv4 gateway. Only for `static`. |
| `dns` | A list of DNS servers. Only for `static`. |
| `rollback_seconds` | The time to wait for a confirm before the old configuration comes back: 30 to 600. The default is 120. |

After a network change, connect at the new address and call `POST /host/network/confirm` before the time runs out.

The fields of the user body:

| Field | Content |
|---|---|
| `keys` | SSH public keys. The key types are `ssh-ed25519`, ECDSA, security-key types, or RSA of 2048 bits or more. Key options such as `command=` are refused. |
| `github` | Optional. A GitHub user name. The System API adds the keys from `https://github.com/<user>.keys`. If it cannot read them, the route returns `422`. |

`sibyl-hostd` adds accounts only to the `sibyl-operators` group, never to `wheel`. It refuses `root`, `admin`, `sibyl` and other system names.

The fields of the pool body:

| Field | Content |
|---|---|
| `disk` | A whole disk, such as `/dev/sdb` or `/dev/nvme1n1` |
| `confirm` | The serial number of the disk, or `erase` if the disk has none |

`{name}` of `DELETE /pools/{name}` has the form `pool-1`. The System API first asks llama-swap to unload its models, because a loaded model keeps its file open and the pool cannot be unmounted.

[Host](../guides/host.md) explains operators, the network and pools.

## Updates

These routes are host actions. They return `200`, `202` or `422` as [host actions](#host-actions-and-the-202-queued-response) describes.

| Method and path | Body | Response | What it does |
|---|---|---|---|
| `POST /host/update/check` | None | A host action result | Asks the registry for a newer host image. The result is in `update.available` of `GET /host`. |
| `PUT /host/update/window` | `{"enabled", "start", "end"}` | A host action result | Sets the nightly update window, in host time. `start` and `end` are `HH:MM` on the hour or the half hour, and the update runs every 30 minutes from `start` to `end`. `"enabled": false` turns nightly updates off. |
| `POST /host/update/apply` | `{"reboot": false}` or `{"reboot": true}` | A host action result | Downloads and stages the newer host image. With `"reboot": true`, the host then reboots into it. The body is required. Send `{}` to stage without a reboot. |
| `POST /host/reboot` | None | A host action result | Reboots the host after 5 seconds, for example into a staged update. |

`update` in `GET /host` has these fields: `image`, `booted`, `booted_digest`, `staged`, `available`, and `window` with `enabled`, `start` and `end`. [Updates](../guides/updates.md) explains the update and the rollback.

## Tailscale

These routes are host actions. They return `200`, `202` or `422` as [host actions](#host-actions-and-the-202-queued-response) describes.

| Method and path | Body | Response | What it does |
|---|---|---|---|
| `POST /host/tailscale` | `{}` or `{"auth_key": "tskey-…"}` | A host action result | Starts Tailscale and joins a tailnet. With an auth key, the host logs in with it. Without one, the result message and `tailscale.auth_url` of `GET /host` hold a login link. A key that does not start with `tskey-` gets `422`. |
| `DELETE /host/tailscale` | None | A host action result | Logs out and stops Tailscale. |

`tailscale` in `GET /host` has these fields: `enabled`, `backend` (`NeedsLogin`, `NeedsMachineAuth`, `Starting`, `Running`, `Stopped` or empty), `auth_url`, `host_name`, `dns_name`, `tailnet`, `ips` and `error`. It is missing on a host image without Tailscale. [Host](../guides/host.md#tailscale) explains how to use the tailnet.

## Router

These routes manage the model router: its clients, providers and profiles. The System API writes the router's files in `/var/lib/sibyl/config/router/`, and the router reloads them within two seconds. [Router](../guides/router.md) explains how to use them, and [Configuration](configuration.md) lists the fields of each file.

| Method and path | Body | Response | What it does |
|---|---|---|---|
| `GET /router` | None | `{"clients", "providers", "profiles"}` | The router configuration. Providers show `key_set` and never the key. |
| `POST /router/clients` | `{"name", "policy", "allow_hint", "budget", "calibrate", "voice_cloning"}` | `201`, `{"name", "policy", "key"}` | Creates a client. The key is shown only in this response. The router stores only its hash. |
| `PUT /router/clients/{name}` | `{"policy", "allow_hint", "budget", "calibrate", "voice_cloning"}` | The client list | Changes the policy, hint permission, budget and calibration of a client. This also works for a built-in client. |
| `POST /router/clients/{name}/key` | None | `{"name", "policy", "key"}` | Gives a client a new key, shown once. The old key stops working within two seconds. |
| `DELETE /router/clients/{name}` | None | The client list | Deletes a client. |
| `PUT /router/providers/{name}` | The provider fields and `api_key` | The router configuration | Adds or changes a provider. |
| `DELETE /router/providers/{name}` | None | The router configuration | Deletes a provider and its key. |
| `PUT /router/profiles` | The profiles file as JSON | The router configuration | Replaces the routing profiles after the router's own checks. |
| `POST /router/explain` | `{"client", "format", "hint", "request"}` | The routing decision | Shows the route for a request without sending it. |
| `POST /router/classify` | `{"text"}` | `{"index", "classification"}` | The classifier's task and difficulty labels for a text, with the nearest examples, and the state of the example index. |
| `GET /router/examples` | None | `{"examples", "starter"}` | The owner's classifier examples, and the number of starter examples. |
| `PUT /router/examples` | A list of `{"text", "task", "difficulty"}` | `{"examples", "starter"}` | Replaces the owner's classifier examples. |
| `GET /router/stats` | None | The statistics (see below) | Totals from the decision log since it last rotated, the spend per client, and the last 50 decisions. |
| `GET /router/catalog` | None | `fetched`, `source`, `enabled`, `error`, `providers` | The local copy of the models.dev index: the providers and their number of models. |
| `GET /router/catalog/{id}?q=<text>` | None | `id`, `name`, `type`, `base_url`, `doc`, `env`, `models` | One provider of the index, with its models, prices and limits. `q` filters the models by ID or name. |
| `POST /router/catalog/refresh` | None | The same as `GET /router/catalog` | Fetches the models.dev index now. `503` if the index is turned off, `502` if the fetch fails. |

Rules for clients:

- `policy` is `local-only` or `hybrid`. A new client without a policy is `local-only`. A `local-only` client never reaches a provider.
- `budget` has `daily_usd` and `monthly_usd`.
- `calibrate: true` lets the router keep samples of the client's requests. See [Calibration](#calibration).
- `voice_cloning: true` lets the client send its own reference clip in a speech request (`speaker_ref_b64` or a `speaker_ref` file). The router refuses such a request with `403` otherwise. A request to a stack also needs `voice_cloning` on the stack.
- The built-in clients are `default` and `open-webui`. `POST /router/clients` and `DELETE /router/clients/{name}` return `409` for them. Their keys are Podman secrets on the host, so `POST /router/clients/{name}/key` also returns `409`.
- A name that exists returns `409`. A client that does not exist returns `404`. A value that fails a check returns `422`.

Rules for providers:

- The provider fields are `type`, `base_url`, `models`, `prices` and `catalog`.
- A new provider needs `api_key`. A change without `api_key` keeps the stored key.
- The System API checks the key with the provider before it stores it. A refused key returns `422`.
- Keys are stored in files with mode `0600`, never in the configuration file.
- `DELETE /router/providers/{name}` returns `409` while a profile still names the provider. Change the profiles first.

The body of `POST /router/explain`:

| Field | Content |
|---|---|
| `client` | The name of the client whose policy applies |
| `format` | `chat` (the default) or `messages` |
| `hint` | The `X-Sibyl-Route` header value to test with |
| `request` | The request body, in the OpenAI chat or the Anthropic Messages form |

The decision has these fields: `requested`, `profile`, `rule`, `route`, `fallback`, `features`, `rules` (every rule, with match or no match), `classification`, `price` (for a provider route) and `preset`.

The statistics of `GET /router/stats`:

| Field | Content |
|---|---|
| `requests` | The number of requests |
| `by_client`, `by_route` | Requests per client and per route |
| `errors` | Requests that failed |
| `unpriced` | Provider requests whose cost is not known |
| `regenerated` | Per route, the answers that the client asked for again within a minute |
| `spend` | Per client, `today_usd` and `month_usd`, in UTC |
| `last` | The last 50 decisions, newest first |

## Calibration

Calibration compares sampled answers of local models with provider answers, and proposes routing rules. [Router](../guides/router.md) explains it.

| Method and path | Body | Response | What it does |
|---|---|---|---|
| `GET /router/calibration` | None | The report (see below) | The local win-or-tie rate per local model, task and difficulty, from the judged samples, with the rule proposals. |
| `DELETE /router/calibration` | None | `{"deleted": <n>}` | Deletes every calibration sample. The samples are the only message content that Sibyl keeps. |
| `POST /router/calibration/apply` | `{"id"}` | The applied proposal | Adds the rule of one proposal to its profile. `404` if the proposal no longer exists. Read `GET /router/calibration` again in that case. |

The report has these fields:

| Field | Content |
|---|---|
| `samples`, `pending`, `judged`, `failed` | The number of samples: all, waiting for an answer or a verdict, judged, and failed three times |
| `oldest` | The time of the oldest sample |
| `cells` | The results per local model, task and difficulty |
| `status` | The state of the comparison worker |
| `spent_today_usd` | The provider spend of calibration today |
| `daily_usd` | The daily provider budget of calibration |
| `auto_apply` | `true` if the profiles apply allowed proposals by themselves |
| `proposals` | The rule proposals |

 When the profiles set `auto_apply`, the System API applies the allowed proposals every 10 minutes by itself.

## Integrations

| Method and path | Body | Response | What it does |
|---|---|---|---|
| `GET /integrations/huggingface` | None | `configured`, `user`, `set_at` | The Hugging Face account that the token belongs to. |
| `PUT /integrations/huggingface` | `{"token": "hf_..."}` | `configured`, `user`, `set_at` | Checks the token with Hugging Face and stores it. Searches and downloads use it at once. A refused token returns `422`. |
| `DELETE /integrations/huggingface` | None | `{"configured": false}` | Deletes the token. |
| `GET /integrations/open-webui` | None | `configured`, `embedding_model`, `last_sync`, `last_sync_at`, `error` | The Open WebUI connection and the result of the last sync. |
| `PUT /integrations/open-webui` | `{"api_key"}` | The same as `GET` | Stores an Open WebUI admin API key, after a check against an admin-only endpoint, and syncs. |
| `DELETE /integrations/open-webui` | None | The same as `GET` | Deletes the stored Open WebUI key. |
| `POST /integrations/open-webui/connect` | `{"email", "password", "create_admin", "name"}` | The same as `GET` | Signs in to Open WebUI as an admin, or creates the first admin when `create_admin` is `true`. It turns on API keys, gets the admin's key and stores only the key. The password is not stored. |
| `GET /integrations/arcane` | None | `user`, `password`, `error` | The Arcane admin account. The password shows only while it still works. |

The Open WebUI sync points the model connection of Open WebUI at the router, and its document embeddings at the first installed embedding model. It runs after every configuration change, when a key is stored.

At the first start, the System API replaces Arcane's default password with a random one. `GET /integrations/arcane` shows it. After the owner changes the password in Arcane, the System API deletes its copy and shows no password.

## Other endpoints on port 8443

Port 8443 also serves the inference APIs. They take a router client key, not the System API key. [API clients](../guides/api-clients.md) explains how to call them.

| Path | Served by | Content |
|---|---|---|
| `GET /health` | Caddy | Returns `OK`. |
| `GET /v1/models` | Router | The models and profiles that the calling client can use. Local models report image input as `capabilities.vision`. |
| `POST /v1/chat/completions` | Router | OpenAI chat completions |
| `POST /v1/embeddings` | Router | OpenAI embeddings |
| `POST /v1/messages` | Router | Anthropic Messages |
| `POST /v1/messages/count_tokens` | Router | The router's own token estimate |
| Other `/v1/*` paths | Router | Sent to llama-swap. These requests name a local model and never leave the host. |
| `/api/*` | System API (Ollama shim) | The Ollama-compatible API: `version`, `tags`, `show`, `ps`, `chat`, `generate`, `embed`, `embeddings`. `show` includes `vision` in `capabilities` for a model with image input enabled. |
| `/console/*` | System API | The web console |

The router also has three routes that only the System API key can call: `POST /sibyl/explain`, `POST /sibyl/classify` and `POST /sibyl/advise`. Caddy does not expose them. Call `POST /router/explain` and `POST /router/classify` on the System API instead. The optimizer's advisor uses `/sibyl/advise`.
