"""Prepare a private GLM pack and replace this process with Maya's HTTP service."""
import argparse
import fcntl
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parent


def prepare_pack(directory, cache, shards):
    # The native engine opens weights relative to the pack's parent directory.
    cache.mkdir(parents=True, exist_ok=True)
    with (cache / "prepare.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        stamp = []
        for shard in shards:
            source = directory / shard["name"]
            stat = source.stat()
            if stat.st_size != shard["size"]:
                raise ValueError(f"wrong size for {source}")
            stamp.append([str(source.resolve()), stat.st_dev, stat.st_ino, stat.st_ctime_ns, stat.st_size])
        generation = hashlib.sha256(json.dumps(stamp).encode()).hexdigest()
        ready = cache / generation
        if (ready / "complete").is_file():
            return ready / "pack"
        with tempfile.TemporaryDirectory(dir=cache) as tmp:
            working = Path(tmp) / "generation"
            working.mkdir()
            for shard in shards:
                source = directory / shard["name"]
                with source.open("rb") as f:
                    digest = hashlib.file_digest(f, "sha256").hexdigest()
                if digest not in shard["digests"]:
                    raise ValueError(f"SHA256 mismatch for {source}")
                (working / source.name).symlink_to(source.resolve())
            pack = working / "pack"
            subprocess.run([sys.executable, str(ROOT / "tools/iq_pack.py"), "--gguf",
                            str(working / shards[0]["name"]), "--out", str(pack), "--compat-bf16"], check=True)
            template = pack / "tokenizer/chat_template.jinja"
            if not template.exists():
                shutil.copy(ROOT / "serve/glm5_chat_template.jinja", template)
            (working / "complete").touch()
            working.rename(ready)
        return ready / "pack"


def main():
    parser = argparse.ArgumentParser()
    for name in ("model-dir", "cache", "session", "model", "port", "context", "parallel"):
        parser.add_argument("--" + name, required=True)
    args = parser.parse_args()
    manifest = json.loads((ROOT / "runtime.json").read_text())
    pack = prepare_pack(Path(args.model_dir), Path(args.cache), manifest["shards"])
    session = Path(args.session).resolve()
    conf = session / "maya.json"
    engine_args = ["--glm-pack", str(pack), "--max-context", args.context, "--expert-cache", "auto",
                   "--prefill", "auto", "--kv-streaming", "on", "--parallel", args.parallel,
                   "--expert-profile", str(ROOT / "data/expert-profile-glm.bin")]
    if len(os.environ["CUDA_VISIBLE_DEVICES"].split(",")) > 1:
        engine_args.extend(["--layer-split", "auto"])
    conf.write_text(json.dumps({"exe": str(ROOT / "bin/maya"), "args": engine_args,
                                "cwd": str(session), "tokenizer": str(pack / "tokenizer"),
                                "model_name": args.model}))
    os.execv(sys.executable, [sys.executable, str(ROOT / "serve/server.py"), "--engine", "maya",
                              "--config", str(conf), "--host", "127.0.0.1", "--port", args.port, "--parent-pipe"])


if __name__ == "__main__":
    main()
