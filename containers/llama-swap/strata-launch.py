#!/usr/bin/env python3
"""Start Strata's server for one .strata pack.

llama-swap runs this as the command of a Strata model. Qwen4 needs a
one-time conversion in the persistent cache, as does NemoChonk's tokenizer.
The work directory holds the per-instance configuration and engine log.
"""
import argparse
import fcntl
import hashlib
import json
import os
import resource
import shutil
import struct
import sys
from pathlib import Path

# The image keeps the engines and the server under this directory.
ROOT = "/opt/strata"

# Each family: the engine directory under the root, the binary, and the
# server's arch name. Each engine tarball holds its own HIP runtime, so
# lib_dirs is the engine directory, not /opt/rocm/lib.
FAMILIES = {
    "inkling": {"dir": "inkling", "exe": "strata-inkling", "arch": "inkling2_loop",
                "kv": ("fp16", "fp8")},
    "qwen4": {"dir": "q4-lite", "exe": "strata", "arch": "qwen4exp_q4_lite",
              "kv": ("int8", "fp16", "k8v4", "q4_0")},
    "nemochonk": {"dir": "nemochonk", "exe": "strata-nemochonk", "arch": "nemochonk",
                  "kv": ("int8",)},
}
# The PLE tables of Qwen4-35B-A3B, in the order of choice. The same list is
# in internal/models (StrataPLEFiles).
QWEN4_PLE = ("Qwen4-35B-A3B-PLE-Q4.gguf", "Qwen4-35B-A3B-PLE-Q8_0.gguf")
QWEN4_MTP = "Qwen4-35B-A3B-MTP.strata"
# Keep room beyond the model for concurrent voice and embedding work. This
# is the main engine's native reserve, not the retired lite-engine flag.
QWEN4_VRAM_RESERVE_MIB = 1536
NEMOCHONK_VRAM_RESERVE_MIB = 1536
# The engine keeps the PLE table in system RAM, plus about this much.
RAM_OVERHEAD = 2 << 30


def ram_short(need, meminfo="/proc/meminfo"):
    """Return (needed, available) in bytes when RAM is short, else None."""
    try:
        with open(meminfo, encoding="ascii") as f:
            for line in f:
                if line.startswith("MemAvailable:"):
                    avail = int(line.split()[1]) << 10
                    return (need, avail) if avail < need else None
    except (OSError, ValueError, IndexError):
        pass
    return None  # the memory figure cannot be read


def no_core_dumps():
    """Stop this process and its children from writing a core dump."""
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))


def first_file(folder, names):
    """Return the path of the first name that is a file in folder, or None."""
    for name in names:
        path = os.path.join(folder, name)
        if os.path.isfile(path):
            return path
    return None


def configure(opt, gpus, work):
    """Build the server configuration, preparing the pack only for a real start."""
    family, pack, parallel = opt.family, opt.pack, opt.parallel
    fam = FAMILIES[family]
    if opt.kv and opt.kv not in fam["kv"]:
        raise SystemExit("strata: --kv for %s must be one of %s" % (family, ", ".join(fam["kv"])))
    if opt.prefill and family != "nemochonk":
        raise SystemExit("strata: --prefill is only supported for nemochonk")
    if opt.dynamic_prefill and family != "nemochonk":
        raise SystemExit("strata: --dynamic-prefill is only supported for nemochonk")
    if (opt.no_weighted_prefill or opt.no_tail_cache or opt.batch_moe) and not (opt.dynamic_prefill and parallel == 2):
        raise SystemExit("strata: --no-weighted-prefill, --no-tail-cache and --batch-moe require --dynamic-prefill and --parallel 2")
    if opt.persistent_cache and not (family == "nemochonk" and opt.dynamic_prefill and parallel == 2):
        raise SystemExit("strata: --persistent-cache requires two Dynamic NemoChonk slots")
    max_parallel = 64 if family == "inkling" else 2 if family == "nemochonk" else 8
    if parallel < 0 or parallel > max_parallel:
        raise SystemExit("strata: --parallel for %s must be 0 (default) or between 1 and %d"
                         % (family, max_parallel))
    engine_dir = os.path.join(opt.root, fam["dir"])
    vision = opt.vision
    ple = None
    ram = 0
    if family == "qwen4":
        folder = os.path.dirname(pack)
        ple = first_file(folder, QWEN4_PLE)
        if ple is None:
            raise SystemExit("strata: %s needs %s beside the pack" % (opt.alias, QWEN4_PLE[0]))
        ram = os.path.getsize(ple) + RAM_OVERHEAD
    if vision:
        if not os.path.isabs(vision) or not os.path.isfile(vision):
            raise SystemExit("strata: --vision needs an existing absolute native Vision.strata path")
        # Leave room for image buffers and a CPU reader (Inkling widens BF16
        # weights to F32), including when the GPU reader cannot take a picture.
        ram = max(ram, RAM_OVERHEAD) + 2 * os.path.getsize(vision)
    if ram and not opt.print_config:
        short = ram_short(ram)
        if short:
            sys.exit("strata: %s keeps %.1f GiB of system RAM, and %.1f GiB is available"
                     % (opt.alias, short[0] / (1 << 30), short[1] / (1 << 30)))
    cfg = {
        "model_name": opt.alias,
        # llama-swap forwards Host: llama-swap:8080. Strata matches the name without the port.
        "allowed_hosts": ["llama-swap"],
        "backend": "hip",
        "arch": fam["arch"],
        "exe": os.path.join(engine_dir, fam["exe"]),
        "cwd": work,
        "log": os.path.join(work, "engine.log"),
        "gpus_asked": True,
        # A list gives strata-inkling dual-GPU expert parallelism.
        "gpu": gpus if len(gpus) > 1 else gpus[0],
        "lib_dirs": [engine_dir],
    }
    if parallel:
        cfg["parallel"] = parallel
    if family == "inkling":
        cfg["tokenizer"] = os.path.join(work, "tokenizer")
        cfg["args"] = ["--native", pack, "--max-context", str(opt.context)]
        if opt.kv:
            cfg["args"] += ["--kv", opt.kv]
        if vision:
            cfg["args"] += ["--vision", vision]
    elif family == "qwen4":
        configure_qwen4(cfg, opt, Path(ple))
    else:
        configure_nemochonk(cfg, opt)
    return cfg


def configure_nemochonk(cfg, opt):
    from strata_control import nemochonk_family as nc

    if not 4096 <= opt.context <= nc.MAX_CONTEXT:
        raise SystemExit("strata: --context for nemochonk must be between 4096 and %d" % nc.MAX_CONTEXT)
    pack = Path(opt.pack).absolute()
    cache = Path(opt.cache) / hashlib.sha256(os.fsencode(pack)).hexdigest()
    tokenizer = cache / nc.SERVE_TOKENIZER_DIR
    cfg["tokenizer"] = str(tokenizer)
    cfg["parallel"] = opt.parallel or 1
    cfg["args"] = ["--model", str(pack), "--ctx", str(opt.context),
                   "--vram-reserve-mib", str(NEMOCHONK_VRAM_RESERVE_MIB)]
    # NCX bypasses the generic server parallel flags. Keep these native
    # options in args so engine_args preserves them at every start.
    if opt.parallel > 1:
        cfg["args"] += ["--slots", str(opt.parallel)]
    if opt.kv:
        cfg["args"] += ["--kv-type", opt.kv]
    if opt.prefill:
        cfg["args"] += ["--tmax", str(opt.prefill)]
    if opt.dynamic_prefill:
        cfg["args"].append("--dynamic-prefill")
    # Use the native reserve against live free VRAM, not the server's
    # vram_reserve_mib key (which becomes a cap based on total card memory).
    # No peer flags: the shipped HIP NCX peer implementation is a stub.
    cfg[nc.RESOURCE_PROFILE_KEY] = "work"
    cfg["env"] = {"NCX_RAM_KEEP_GIB": str(nc.RAM_KEEP_MAX_GIB)}
    cfg["env"]["NCX_TOOL_TOKENIZER"] = str(tokenizer / "tool-vocab-v1.bin")
    if opt.no_weighted_prefill:
        cfg["env"]["NCX_WEIGHTED_PREFILL"] = "0"
    if opt.no_tail_cache:
        cfg["env"]["NCX_TAIL_CACHE"] = "0"
    if opt.batch_moe:
        cfg["env"]["NCX_BATCH_MOE"] = "1"
    if opt.hip_peer:
        if cfg["gpu"] != 0 or opt.parallel != 2 or not opt.dynamic_prefill:
            raise SystemExit("strata: --hip-peer requires Dynamic on GPU 0 with two slots")
        cfg["gpu"] = [0, 1]
        cfg["env"].update(NCX_HIP_PEER_DEVICE="1", NCX_HIP_PEER_MIB="8192")
    cfg["drafting"] = "off"
    if opt.vision:
        cfg[nc.VISION_CONFIG_KEY] = opt.vision
        cfg[nc.VISION_DEVICE_KEY] = "cpu"
        # Leave space for widened CPU weights and image buffers before
        # serve computes the expert-pinning budget from available host RAM.
        cfg[nc.VISION_RAM_KEY] = (2 * os.path.getsize(opt.vision) + RAM_OVERHEAD) / (1 << 30)
    if not opt.print_config:
        prepare_nemochonk(cache, tokenizer, pack)
        if opt.persistent_cache:
            # Scope by alias, file generation and engine ABI. A pack can be
            # tens of GB: use its immutable mount's change stamp, not a full
            # second scan of the weights at every load.
            files = [Path(cfg["exe"]), tokenizer / "tokenizer.json", tokenizer / "chat_template.jinja"]
            identity = hashlib.sha256(json.dumps([opt.alias, opt.kv, opt.context, source_key(pack),
                                                   pack.stat().st_ino]).encode())
            for file in files:
                with file.open("rb") as f:
                    identity.update(hashlib.file_digest(f, "sha256").digest())
            cfg["env"]["NCX_SNAPSHOT_ID"] = identity.hexdigest()
            cfg["env"]["NCX_SNAPSHOT_DIR"] = str(Path(opt.cache).absolute() / "snapshots")


def write_tool_vocab(tokenizer, vocab):
    """Share Strata's exact byte pieces with the native JSON decoder."""
    from strata_control import nemochonk_family as nc

    for token in (nc.EOS_ID, nc.TOOL_CALLS_ID, nc.ARGS_ID, nc.THINK_ID, nc.THINK_END_ID):
        if vocab.tokens[token] != nc.TOKEN_TEXTS[token] or vocab.token_types[token] != 3:
            raise ValueError("Unexpected NemoChonk control token")
    with (tokenizer / "tool-vocab-v1.bin").open("wb") as out:
        out.write(struct.pack("<8sII", b"NCXTV1", len(vocab.tokens), nc.SPECIAL_TOKENS))
        out.write(bytes(4 * nc.SPECIAL_TOKENS))
        for token in range(nc.SPECIAL_TOKENS, len(vocab.tokens)):
            piece = vocab.token_bytes(token)
            out.write(struct.pack("<I", len(piece)))
            out.write(piece)


def prepare_nemochonk(cache, tokenizer, pack):
    """Convert the model's tokenizer offline, never writing beside the pack."""
    from tools import nemochonk_tokenizer as tok

    source = pack.parent / "tokenizer"
    files = [source / "tokenizer.json", source / "chat_template.jinja"]
    for path in files:
        if not path.is_file():
            raise SystemExit("strata: %s needs %s" % (pack, path))
    files.append(Path(tok.__file__))
    cache.mkdir(parents=True, exist_ok=True)
    with (cache / "prepare.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        stamp = cache / "tokenizer-inputs.json"
        inputs = json.dumps([source_key(p) for p in files])
        outputs = ("vocab.json", "merges.txt", "token_type.json", "tokenizer.json", "chat_template.jinja",
                   "tool-vocab-v1.bin")
        if (stamp.is_file() and stamp.read_text() == inputs
                and all((tokenizer / name).is_file() for name in outputs)):
            return
        stamp.unlink(missing_ok=True)
        if tokenizer.exists():
            shutil.rmtree(tokenizer)
        tok.convert_files(files[0], files[1], tokenizer)
        write_tool_vocab(tokenizer, tok.load_dir(tokenizer))
        stamp.write_text(inputs)


def configure_qwen4(cfg, opt, ple):
    from strata_control import qwen4_family as q4

    pack = Path(opt.pack).absolute()
    # Upstream recognizes the converted route by its tier filename. Keep
    # custom packs distinct even when the same tier has several variants.
    build = next((b for b in q4.BUILDS if pack.stem.lower().startswith(q4.TAG + b.lower())),
                 q4.DEFAULT_BUILD)
    cache = Path(opt.cache) / hashlib.sha256(os.fsencode(pack)).hexdigest()
    paths = q4.main_paths(cache, build)
    mtp = pack.with_name(QWEN4_MTP)
    if not mtp.is_file():
        mtp = None
    vision = Path(opt.vision) if opt.vision else None
    if not opt.print_config:
        prepare_qwen4(cache, paths, build, pack, ple, mtp, vision)

    cfg["args"] = q4.main_engine_args(paths, ple, ctx=opt.context, kv=opt.kv or "int8",
                                      vision=bool(vision), build=build, backend="hip")
    # An explicit native reserve also prevents the engine from shrinking its
    # default reserve to fit more experts. Keep any larger upstream setting.
    args = cfg["args"]
    if "--vram-reserve-mib" in args:
        reserve = args.index("--vram-reserve-mib") + 1
        args[reserve] = str(max(QWEN4_VRAM_RESERVE_MIB, int(args[reserve])))
    else:
        args += ["--vram-reserve-mib", str(QWEN4_VRAM_RESERVE_MIB)]
    cfg["tokenizer"] = str(paths["pack"] / "tokenizer")
    cfg["env"] = dict(q4.MAIN_ENV)
    cfg["drafting"] = "off"  # Qwen4's own MTP head is separate from the generic drafter.
    if mtp:
        cfg[q4.MTP_CONFIG_KEY] = str(paths["mtp_rt"])
        cfg[q4.MTP_MODE_KEY] = "auto"
        cfg[q4.MTP_SPEC_CONFIG_KEY] = 2
    if vision:
        reader = Path(cfg["exe"]).with_name("strata-vision")
        cfg["vision"] = q4.main_vision_section(reader, paths, 1024, gpu=False)


def source_key(path):
    stat = path.stat()
    return [str(path), stat.st_size, stat.st_mtime_ns, stat.st_ctime_ns]


def prepare_qwen4(cache, paths, build, pack, ple, mtp, vision):
    """Run Strata's offline converter, sharing the output across stack aliases."""
    import setup
    from strata_control import qwen4_family as q4

    tok = {}
    for name in q4.HF_DIR_LAYOUT:
        # Manual installs may only ship tokenizer.json. Strata bundles the
        # three small companion files, but not the vocabulary itself.
        for folder in (pack.parent / "tokenizer", pack.parent, setup.ROOT / "tests/data/qwen4"):
            if (folder / name).is_file():
                tok[name] = folder / name
                break
        else:
            raise SystemExit("strata: %s needs tokenizer/%s" % (pack, name))

    cache.mkdir(parents=True, exist_ok=True)
    with (cache / "prepare.lock").open("a") as lock, setup.qwen4_move_no_network():
        fcntl.flock(lock, fcntl.LOCK_EX)
        # Upstream reuses its copied tokenizer indefinitely and can accept
        # unstamped partial files. Trust only a completed conversion of these
        # inputs. Vision is optional and can be toggled without rebuilding.
        sources = [pack, ple, *tok.values()]
        if mtp:
            sources.append(mtp)
        stamp = cache / "inputs.json"
        inputs = json.dumps([source_key(p) for p in sources])
        if paths["dir"].exists() and (not stamp.exists() or stamp.read_text() != inputs):
            shutil.rmtree(paths["dir"])
        stamp.unlink(missing_ok=True)
        if vision:
            vision_stamp = cache / "vision.json"
            vision_key = json.dumps(source_key(vision))
            if not vision_stamp.exists() or vision_stamp.read_text() != vision_key:
                paths["mmproj"].unlink(missing_ok=True)
        result = setup.qwen4_main_prepare(paths, pack, ple, tok, mtp, vision, build=build)
        if not result["ok"]:
            raise SystemExit("strata: " + result["message"])
        if mtp and not result["mtp_ok"]:
            raise SystemExit("strata: failed to prepare " + str(mtp))
        if vision and not result["vision_ok"]:
            raise SystemExit("strata: failed to prepare " + str(vision))
        stamp.write_text(inputs)
        if vision:
            vision_stamp.write_text(vision_key)


def main():
    ap = argparse.ArgumentParser(description="Start Strata's server for one .strata pack.")
    ap.add_argument("--pack", required=True, help="the path of the .strata pack")
    ap.add_argument("--family", required=True, choices=sorted(FAMILIES))
    ap.add_argument("--vision", help="the absolute path of this family's native Vision.strata companion; omit for text only")
    ap.add_argument("--alias", required=True, help="the model name that the server answers to")
    ap.add_argument("--gpus", required=True, help="GPU numbers as HIP numbers them here, such as 0 or 0,1")
    ap.add_argument("--context", required=True, type=int)
    ap.add_argument("--kv", help="KV cache format; omit for the family default")
    ap.add_argument("--parallel", type=int, default=0, help="concurrent requests: 0 uses the server default (1); Inkling supports 1..64, Qwen4 1..8, NemoChonk 1..2")
    prefill = ap.add_mutually_exclusive_group()
    prefill.add_argument("--prefill", type=int, choices=(2048, 4096), help="NemoChonk prompt chunk in tokens; omit for the GPU default")
    prefill.add_argument("--dynamic-prefill", action="store_true", help="NemoChonk: borrow expert memory for long text prompts")
    ap.add_argument("--no-weighted-prefill", action="store_true", help="Alternate two Dynamic prompt readers equally")
    ap.add_argument("--no-tail-cache", action="store_true", help="Use only periodic and turn checkpoints for Dynamic reads")
    ap.add_argument("--batch-moe", action="store_true", help="Share expert batches between two Dynamic text slots")
    ap.add_argument("--hip-peer", action="store_true", help="NemoChonk: borrow up to 8 GiB on GPU 1 for prefill experts")
    ap.add_argument("--persistent-cache", action="store_true", help="Save encrypted text checkpoints for two Dynamic NemoChonk slots")
    # The same flags as llama-server, but the Strata server takes these
    # defaults in its sampling block, not on the native engine command line.
    sampling = ap.add_argument_group("sampling")
    sampling.add_argument("--temp", dest="temperature", type=float)
    sampling.add_argument("--top-k", type=int)
    sampling.add_argument("--top-p", type=float)
    sampling.add_argument("--min-p", type=float)
    sampling.add_argument("--repeat-penalty", type=float)
    sampling.add_argument("--presence-penalty", type=float)
    ap.add_argument("--port", required=True, type=int)
    ap.add_argument("--work", default="/tmp/strata", help="a writable directory for the configuration, the tokenizer and the engine log")
    ap.add_argument("--cache", default="/app/.cache/strata", help="persistent conversion and tokenizer directory")
    ap.add_argument("--root", default=ROOT, help="the directory that holds the engines and the server")
    ap.add_argument("--print-config", action="store_true", help="print the configuration and stop")
    opt = ap.parse_args()

    server_dir = os.path.join(opt.root, "terminal")
    gpus = [int(g) for g in opt.gpus.split(",")]
    if opt.family in ("qwen4", "nemochonk"):
        gpus = gpus[:1]
        sys.path.insert(0, server_dir)
        os.environ["STRATA_COMPONENTS_DIR"] = os.path.join(opt.root, "components")
        # The bundled HIP libraries need their own tables, not llama.cpp's.
        os.environ.pop("ROCBLAS_TENSILE_LIBPATH", None)
        os.environ.pop("HIPBLASLT_TENSILE_LIBPATH", None)
    work = os.path.join(opt.work, opt.alias)
    if not opt.print_config:
        no_core_dumps()
    cfg = configure(opt, gpus, work)
    defaults = {key: getattr(opt, key) for key in ("temperature", "top_k", "top_p", "min_p",
                                                   "repeat_penalty", "presence_penalty")
                if getattr(opt, key) is not None}
    if defaults:
        cfg["sampling"] = defaults
    if opt.print_config:
        json.dump(cfg, sys.stdout, indent=1)
        return
    os.makedirs(work, exist_ok=True)
    os.environ["STRATA_NO_ACQUIRE"] = "1"
    # The image sets GPU_MAX_HW_QUEUES=1 for idle llama-server processes.
    # Strata engines wait on the GPU in one stream for a copy in another
    # stream, and on one hardware queue the copy never starts.
    os.environ.pop("GPU_MAX_HW_QUEUES", None)
    path = os.path.join(work, "config.json")
    with open(path, "w", encoding="utf-8") as f:
        json.dump(cfg, f, indent=1)
    os.chdir(server_dir)
    os.execv(sys.executable, [sys.executable, os.path.join(server_dir, "serve", "server.py"), "--engine", "strata", "--config", path,
                              "--host", "127.0.0.1", "--port", str(opt.port), "--no-api-key"])


if __name__ == "__main__":
    main()
