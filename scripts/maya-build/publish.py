"""Publish a complete Maya release, checking the stored bytes before promotion."""
import fcntl
import hashlib
import json
from pathlib import Path
import sys

import oss2

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from oss_mirror import release_bucket, upload


def remote_hash(bucket, key):
    try:
        response = bucket.get_object(key)
    except oss2.exceptions.NoSuchKey:
        return None
    digest = hashlib.sha256()
    for chunk in iter(lambda: response.read(1 << 20), b""):
        digest.update(chunk)
    return digest.hexdigest()


def ensure_object(bucket, file, key, digest, mime):
    existing = remote_hash(bucket, key)
    if existing is None:
        try:
            upload(bucket, file, key, mime, immutable=True)
        except oss2.exceptions.ServerError as error:
            if error.status != 409:
                raise
        existing = remote_hash(bucket, key)
    if existing != digest:
        raise ValueError(f"immutable object checksum mismatch: {key}")


def publish(directory, version, target):
    manifest = directory / "manifest.json"
    data = json.loads(manifest.read_text())
    if data["tag"] != version:
        raise ValueError("release tag mismatch")
    expected_sm = {"ampere": ["8.0", "8.6"], "sm120": ["12.0"]}[target]
    if data["sm"] != expected_sm:
        raise ValueError("release GPU target mismatch")
    prefix = "maya-releases/sm120" if target == "sm120" else "maya-releases"
    bucket = release_bucket()
    base = f"{prefix}/{version}"
    archive = directory / data["file"]
    with archive.open("rb") as source:
        actual = hashlib.sha256()
        for chunk in iter(lambda: source.read(1 << 20), b""):
            actual.update(chunk)
    if actual.hexdigest() != data["sha256"] or archive.stat().st_size != data["size"]:
        raise ValueError("local release checksum or size mismatch")
    ensure_object(bucket, archive, f"{base}/{archive.name}", data["sha256"], "application/gzip")
    ensure_object(bucket, manifest, f"{base}/manifest.json", hashlib.sha256(manifest.read_bytes()).hexdigest(),
                  "application/json")
    # The release machine can build multiple tags concurrently. Serialize only
    # their pointer updates, including retries from --publish-only.
    with (directory.parent.parent / ".maya-publish.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        latest = f"{prefix}/latest"
        try:
            old = bucket.get_object(latest).read().decode().strip()
        except oss2.exceptions.NoSuchKey:
            old = "v0.0.0"
        if tuple(map(int, version[1:].split("."))) > tuple(map(int, old[1:].split("."))):
            bucket.put_object(latest, version + "\n", headers={"Content-Type": "text/plain", "Cache-Control": "no-cache"})
            if bucket.get_object(latest).read().decode().strip() != version:
                raise ValueError("Maya latest pointer verification failed")
    print(f"Published and verified {base}/{archive.name}")


if __name__ == "__main__":
    try:
        publish(Path(sys.argv[1]), sys.argv[2], sys.argv[3])
    except oss2.exceptions.OssError as exc:
        sys.exit(f"OSS publish failed: HTTP {exc.status} {exc.code}")
