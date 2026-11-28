"""Exercise the packaged GGUF packer and tokenizer without model weights or a GPU."""
from pathlib import Path
import struct
import subprocess
import sys
import tempfile


def string(value):
    data = value.encode()
    return struct.pack("<Q", len(data)) + data


def tiny_model(original):
    # Upstream's GLM fixture contains tensors but omits the tokenizer. Insert
    # BPE metadata ahead of its existing keys, keeping tensor alignment intact.
    def strings(key, values):
        return string(key) + struct.pack("<IIQ", 9, 8, len(values)) + b"".join(map(string, values))

    extra = strings("tokenizer.ggml.tokens", ["a", "b", "ab"])
    extra += strings("tokenizer.ggml.merges", ["a b"])
    extra += string("tokenizer.ggml.model") + struct.pack("<I", 8) + string("gpt2")
    extra += string("tokenizer.chat_template") + struct.pack("<I", 8)
    template = "{{ messages }}"
    extra += string(template + " " * (-(len(extra) + 8 + len(template)) % 32))
    data = original.read_bytes()
    count, = struct.unpack_from("<Q", data, 16)
    return data[:16] + struct.pack("<Q", count + 4) + extra + data[24:]


if __name__ == "__main__":
    stage, original = map(Path, sys.argv[1:])
    with tempfile.TemporaryDirectory() as directory:
        fixture = Path(directory) / "tiny.gguf"
        fixture.write_bytes(tiny_model(original))
        pack = Path(directory) / "pack"
        subprocess.run([sys.executable, str(stage / "tools/iq_pack.py"), "--gguf", str(fixture),
                        "--out", str(pack), "--compat-bf16"], check=True)
        for name in ("index.txt", "dense.bin", "tokenizer/vocab.json", "tokenizer/chat_template.jinja"):
            if not (pack / name).stat().st_size:
                raise RuntimeError(f"empty pack output: {name}")
