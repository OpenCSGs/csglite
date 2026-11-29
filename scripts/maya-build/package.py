"""Generate the installed support matrix and immutable compressed release."""
import ast
import gzip
import hashlib
import json
from pathlib import Path
import sys
import tarfile

work, tag, commit, llama, target = sys.argv[1:]
architectures = {"ampere": ["8.0", "8.6"], "sm120": ["12.0"]}[target]
work = Path(work)
stage = work / "stage"
out = work / "out"
out.mkdir(exist_ok=True)
tree = ast.parse((work / "maya/maya.py").read_text())
models = next(ast.literal_eval(n.value) for n in tree.body if isinstance(n, ast.Assign)
              and any(isinstance(t, ast.Name) and t.id == "MODELS" for t in n.targets))
glm = models["Maya-S-v2-IQ2_XXS"]
sizes = [47835993056, 47797478080, 835121120]
shards = []
for i, size in enumerate(sizes, 1):
    name = glm["file"].format(i=i, n=len(sizes))
    hashes = glm["sha256"][name]
    shards.append(dict(name=name, size=size, digests=hashes if isinstance(hashes, list) else [hashes]))
artifact = dict(schema_version=1, tag=tag, commit=commit, llama_commit=llama, os="linux", arch="amd64", cuda="12.9",
                sm=architectures, min_driver_major=575, cpu="avx2", cpu_features=["avx2", "bmi2", "f16c", "fma"], python="3.11.18", cuda_image="nvidia/cuda:12.9.1-devel-ubuntu22.04", tasks=["text-generation"],
                model="GLM-5.3-Flash", quant="IQ2_XXS", shards=shards)
(stage / "runtime.json").write_text(json.dumps(artifact, indent=2) + "\n")
suffix = "-sm120" if target == "sm120" else ""
archive = out / f"maya-{tag}-linux-amd64-cu129{suffix}.tar.gz"


def normalize(entry):
    if "__pycache__" in Path(entry.name).parts or entry.name.endswith((".pyc", ".DS_Store")):
        return None
    entry.uid = entry.gid = entry.mtime = 0
    entry.uname = entry.gname = ""
    return entry


pending = archive.with_suffix(".part")
with pending.open("wb") as dst, gzip.GzipFile(filename="", fileobj=dst, mode="wb", mtime=0) as zipped:
    with tarfile.open(fileobj=zipped, mode="w|") as tar:
        for path in sorted(stage.iterdir()):
            tar.add(path, arcname=path.name, filter=normalize)
        unpacked_size = sum(member.size for member in tar.members if member.isfile())
pending.replace(archive)
digest = hashlib.sha256()
with archive.open("rb") as f:
    for chunk in iter(lambda: f.read(1 << 20), b""):
        digest.update(chunk)
artifact.update(file=archive.name, size=archive.stat().st_size, unpacked_size=unpacked_size, sha256=digest.hexdigest())
pending = out / "manifest.tmp"
pending.write_text(json.dumps(artifact, indent=2) + "\n")
pending.replace(out / "manifest.json")
print(archive, artifact["size"], "bytes compressed;", unpacked_size, "bytes unpacked")
