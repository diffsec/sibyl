#!/usr/bin/env python3
"""Start Strata's server for one .strata pack.

llama-swap runs this as the command of a Strata model. The family picks the
engine: strata-inkling for Inkling 2 Mini, strata-q4-lite for Qwen4-35B-A3B.
This script writes the server configuration to a work directory, prepares
the tokenizer, and replaces itself with the server.
"""
import argparse
import json
import os
import resource
import shutil
import subprocess
import sys

# The image keeps the engines and the server under this directory.
ROOT = "/opt/strata"

# Each family: the engine directory under the root, the binary, and the
# server's arch name. Each engine tarball holds its own HIP runtime, so
# lib_dirs is the engine directory, not /opt/rocm/lib.
FAMILIES = {
    "inkling": {"dir": "inkling", "exe": "strata-inkling", "arch": "inkling2_loop"},
    "qwen4": {"dir": "q4-lite", "exe": "strata-q4-lite", "arch": "qwen4exp_q4_lite"},
}
# The PLE tables of Qwen4-35B-A3B, in the order of choice. The same list is
# in internal/models (StrataPLEFiles).
QWEN4_PLE = ("Qwen4-35B-A3B-PLE-Q4.gguf", "Qwen4-35B-A3B-PLE-Q8_0.gguf")
QWEN4_MTP = "Qwen4-35B-A3B-MTP.strata"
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


def configure(family, pack, alias, gpus, context, work, root=ROOT, vision=None, parallel=0):
    """Return the server configuration and its system RAM budget."""
    fam = FAMILIES[family]
    max_parallel = 64 if family == "inkling" else 8
    if parallel < 0 or parallel > max_parallel:
        raise SystemExit("strata: --parallel for %s must be 0 (default) or between 1 and %d"
                         % (family, max_parallel))
    engine_dir = os.path.join(root, fam["dir"])
    folder = os.path.dirname(pack)
    tokenizer = os.path.join(work, "tokenizer")
    ram = 0
    if family == "inkling":
        # The server builds the tokenizer in this directory from
        # tokenizer.json and chat_template.jinja beside the pack.
        args = ["--native", pack, "--max-context", str(context)]
    else:
        ple = first_file(folder, QWEN4_PLE)
        if ple is None:
            raise SystemExit("strata: %s needs %s beside the pack" % (alias, QWEN4_PLE[0]))
        ram = os.path.getsize(ple) + RAM_OVERHEAD
        args = ["--model", pack, "--ple-gguf", ple, "--max-ctx", str(context)]
        # The MTP head drafts tokens. On the test host it raised decode from
        # 79 to 92 tokens per second.
        mtp = first_file(folder, (QWEN4_MTP,))
        if mtp:
            args += ["--mtp", mtp, "--spec", "2"]
    if vision:
        if not os.path.isabs(vision) or not os.path.isfile(vision):
            raise SystemExit("strata: --vision needs an existing absolute native Vision.strata path")
        # Both engines read their own family's native shard in-process, not
        # a GGUF mmproj through the server's separate "vision" reader.
        args += ["--vision", vision]
        # Leave room for image buffers and a CPU reader (Inkling widens BF16
        # weights to F32), including when the GPU reader cannot take a picture.
        ram = max(ram, RAM_OVERHEAD) + 2 * os.path.getsize(vision)
    cfg = {
        "model_name": alias,
        # llama-swap forwards Host: llama-swap:8080. Strata matches the name without the port.
        "allowed_hosts": ["llama-swap"],
        "backend": "hip",
        "arch": fam["arch"],
        "exe": os.path.join(engine_dir, fam["exe"]),
        "args": args,
        "cwd": work,
        "log": os.path.join(work, "engine.log"),
        "tokenizer": tokenizer,
        "gpus_asked": True,
        # A list gives strata-inkling dual-GPU expert parallelism.
        "gpu": gpus if len(gpus) > 1 else gpus[0],
        "lib_dirs": [engine_dir],
    }
    if parallel:
        cfg["parallel"] = parallel
    return cfg, ram


def qwen4_tokenizer(folder, work, server_dir):
    """Convert the Hugging Face tokenizer of a Qwen4 pack for the server.

    The server reads vocab.json, merges.txt and token_type.json, which the
    repository does not ship. The conversion takes a few seconds, so it runs
    once for each work directory.
    """
    out = os.path.join(work, "tokenizer")
    if os.path.isfile(os.path.join(out, "vocab.json")):
        return
    src = os.path.join(folder, "tokenizer")
    if not os.path.isfile(os.path.join(src, "tokenizer.json")):
        raise SystemExit("strata: %s has no tokenizer/tokenizer.json" % folder)
    code = ("import sys; sys.path.insert(0, %r); import strata_tokenizer as t; "
            "t.extract_hf(sys.argv[1], sys.argv[2], pre='qwen35')") % os.path.join(server_dir, "tools")
    subprocess.run([sys.executable, "-I", "-c", code, src, work], check=True)
    gen = os.path.join(src, "generation_config.json")
    if os.path.isfile(gen):
        shutil.copy(gen, out)


def main():
    ap = argparse.ArgumentParser(description="Start Strata's server for one .strata pack.")
    ap.add_argument("--pack", required=True, help="the path of the .strata pack")
    ap.add_argument("--family", required=True, choices=sorted(FAMILIES))
    ap.add_argument("--vision", help="the absolute path of this family's native Vision.strata companion; omit for text only")
    ap.add_argument("--alias", required=True, help="the model name that the server answers to")
    ap.add_argument("--gpus", required=True, help="GPU numbers as HIP numbers them here, such as 0 or 0,1")
    ap.add_argument("--context", required=True, type=int)
    ap.add_argument("--parallel", type=int, default=0, help="concurrent requests: 0 uses the server default (1); Inkling supports 1..64 and Qwen4 1..8")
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
    ap.add_argument("--root", default=ROOT, help="the directory that holds the engines and the server")
    ap.add_argument("--print-config", action="store_true", help="print the configuration and stop")
    opt = ap.parse_args()

    server_dir = os.path.join(opt.root, "terminal")
    gpus = [int(g) for g in opt.gpus.split(",")]
    if opt.family != "inkling" and len(gpus) > 1:
        gpus = gpus[:1]  # strata-q4-lite runs on one GPU
    work = os.path.join(opt.work, opt.alias)
    cfg, ram = configure(opt.family, opt.pack, opt.alias, gpus, opt.context, work, opt.root, opt.vision, opt.parallel)
    defaults = {key: getattr(opt, key) for key in ("temperature", "top_k", "top_p", "min_p",
                                                   "repeat_penalty", "presence_penalty")
                if getattr(opt, key) is not None}
    if defaults:
        cfg["sampling"] = defaults
    if opt.print_config:
        json.dump(cfg, sys.stdout, indent=1)
        return
    # Without the RAM, the engine pushes the host into swap or the kernel
    # stops a process. Refuse the load with a message that says why.
    short = ram_short(ram) if ram else None
    if short:
        sys.exit("strata: %s keeps %.1f GiB of system RAM, and %.1f GiB is available"
                 % (opt.alias, short[0] / (1 << 30), short[1] / (1 << 30)))
    os.makedirs(work, exist_ok=True)
    if opt.family == "qwen4":
        if opt.vision:
            # v0.2.29 also checks the installed component manifest before
            # keeping --vision, even when the executable reports vision=1.
            # The image registers its pinned q4-lite package read-only here.
            os.environ["STRATA_COMPONENTS_DIR"] = os.path.join(opt.root, "components")
        qwen4_tokenizer(os.path.dirname(opt.pack), work, server_dir)
    # The image sets GPU_MAX_HW_QUEUES=1 for idle llama-server processes.
    # Strata engines wait on the GPU in one stream for a copy in another
    # stream, and on one hardware queue the copy never starts.
    os.environ.pop("GPU_MAX_HW_QUEUES", None)
    # A core dump of the engine is as large as its memory.
    no_core_dumps()
    path = os.path.join(work, "config.json")
    with open(path, "w", encoding="utf-8") as f:
        json.dump(cfg, f, indent=1)
    os.chdir(server_dir)
    os.execv(sys.executable, [sys.executable, os.path.join(server_dir, "serve", "server.py"), "--engine", "strata", "--config", path,
                              "--host", "127.0.0.1", "--port", str(opt.port), "--no-api-key"])


if __name__ == "__main__":
    main()
