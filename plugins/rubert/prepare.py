"""Produce a pinned RuBERT encoder with 4-bit token embeddings and 8-bit linear maps."""
import array
import hashlib
import json
import os
from pathlib import Path
import shutil
import struct
import subprocess
import sys

REV = "5441c5ea8026d4f6d7505ec004845409f1259fb1"
SHA = {
    "model.safetensors": "69a21c123d486ce14f4d466a4a8966cd96c40d05e1fd961acd3e1373d1637e6a",
    "vocab.txt": "f23c30b6a1f1b21926ef659a07c1bfaddd2fce80fbfd388226c5c10a0b8d80be",
}


def fetch(root, name):
    path = root / name
    if os.getenv("RUBERT_SOURCE"):
        shutil.copyfile(Path(os.environ["RUBERT_SOURCE"]) / name, path)
    else:
        url = f"https://huggingface.co/cointegrated/rubert-tiny/resolve/{REV}/{name}"
        subprocess.run(["curl", "-fsSL", "--retry", "3", "--max-time", "180", "-o", path, url], check=True)
    if hashlib.sha256(path.read_bytes()).hexdigest() != SHA[name]:
        raise ValueError("Unexpected RuBERT input: " + name)
    return path


def convert(src, out):
    header = json.loads(src.read(int.from_bytes(src.read(8), "little")))
    start = src.tell()
    out.write(b"QBERT01\n")

    def tensor(key, bits=32):
        info = header["bert." + key]
        if info["dtype"] != "F32":
            raise ValueError(key)
        a, b = info["data_offsets"]
        src.seek(start + a)
        if bits == 32:
            out.write(src.read(b - a))
            return
        rows, width = info["shape"]
        limit = 2 ** (bits - 1) - 1
        for _ in range(rows):
            row = array.array("f", src.read(4 * width))
            if sys.byteorder != "little":
                row.byteswap()
            scale = max(map(abs, row)) / limit or 1
            out.write(struct.pack("<f", scale))
            q = [round(x / scale) for x in row]
            if bits == 4:
                out.write(bytes((x + 8) | ((y + 8) << 4) for x, y in zip(q[::2], q[1::2])))
            else:
                out.write(bytes(x + 128 for x in q))

    def layer(key, bits=32):
        tensor(key + ".weight", bits)
        tensor(key + ".bias")

    tensor("embeddings.word_embeddings.weight", 4)
    tensor("embeddings.position_embeddings.weight")
    tensor("embeddings.token_type_embeddings.weight")
    layer("embeddings.LayerNorm")
    for i in range(3):
        prefix = f"encoder.layer.{i}."
        for name in ("query", "key", "value"):
            layer(prefix + "attention.self." + name, 8)
        layer(prefix + "attention.output.dense", 8)
        layer(prefix + "attention.output.LayerNorm")
        layer(prefix + "intermediate.dense", 8)
        layer(prefix + "output.dense", 8)
        layer(prefix + "output.LayerNorm")


def main(root):
    fetch(root, "vocab.txt")
    with fetch(root, "model.safetensors").open("rb") as src, (root / "model.bin").open("wb") as out:
        convert(src, out)
    env = {k: v for k, v in os.environ.items() if k not in ("GOARCH", "GOOS", "GOARM")}
    sources = sorted(str(p) for p in Path(".").glob("*.go") if not p.name.endswith("_test.go"))
    subprocess.run(["go", "run", *sources, "-index", str(root)], env=env, check=True)
    env["RUBERT_TEST_MODEL"] = str(root)
    subprocess.run(["go", "test", *sources, "main_test.go"], env=env, check=True)
    for target in json.loads(Path("bundle.json").read_text()):
        dest = root / target
        dest.mkdir()
        for name in ("model.bin", "vocab.txt", "index.bin"):
            os.link(root / name, dest / name)


if __name__ == "__main__":
    main(Path(sys.argv[1]))
