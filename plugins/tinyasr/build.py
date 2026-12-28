"""Build the ARM64 service and redistribute matching sources next to the package."""
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
import gzip
import hashlib
import json
import os
import runpy
import shutil
import subprocess
import sys
import tarfile
import tempfile

HERE = Path(__file__).resolve().parent
REV = "39021c5372df3d311c9968583c60331e03ab097b"
BUNDLE = HERE / "bundle.py"
if not BUNDLE.is_file():
    BUNDLE = HERE.parent / "template/go/bundle.py"
TARGET = "aarch64-unknown-linux-musl"


def fetch(line):
    digest, name = line.split()
    path = Path(name)
    path.parent.mkdir(exist_ok=True, parents=True)
    url = f"https://raw.githubusercontent.com/dkaraush/tinyasr/{REV}/{name}"
    subprocess.run(["curl", "-fsSL", "--retry", "4", "-o", path, url], check=True)
    if hashlib.sha256(path.read_bytes()).hexdigest() != digest:
        raise ValueError(f"Upstream file changed: {name}")
    if name.startswith("models/"):
        model = Path("resources") / path.with_suffix("")
        model.parent.mkdir(exist_ok=True, parents=True)
        with gzip.open(path, "rb") as src, model.open("wb") as dst:
            shutil.copyfileobj(src, dst)


def build(output):
    with ThreadPoolExecutor(max_workers=5) as pool:
        list(pool.map(fetch, (HERE / "inputs.sha256").read_text().splitlines()))
    shutil.copytree(HERE / "service", "service", ignore=shutil.ignore_patterns("target"))
    # Expose the pre-segmented paths only after verifying the pinned engine.
    with Path("src/file.rs").open("a") as engine:
        engine.write('\ninclude!("../service/src/segment.rs");\n')
    for name in ("LICENSE", "NOTICE"):
        shutil.copyfile(HERE / name, name)
    Path(".cargo").mkdir()
    Path(".cargo/config.toml").write_text(f'''[target.{TARGET}]
linker = "rust-lld"
rustflags = ["-C","target-cpu=cortex-a53","-C","strip=symbols"]
''')
    args = ["--locked", "--manifest-path", "service/Cargo.toml"]
    subprocess.run(["cargo", "test", *args], check=True)
    subprocess.run(["cargo", "build", "--release", "--target", TARGET, *args], check=True)
    with open("vendor.toml", "w") as config:
        subprocess.run(["cargo", "vendor", *args], stdout=config, check=True)
    with tarfile.open(output / "tinyasr-source.tar.gz", "w:gz") as tar:
        for path in ("Cargo.toml", "src", ".cargo", "LICENSE", "NOTICE", "vendor", "vendor.toml"):
            tar.add(path)
        tar.add("service", filter=lambda f: None if "target" in f.name.split("/") else f)
        for path in ("inputs.sha256", "build.py", "plugin.base.json", "README.md"):
            tar.add(HERE / path, path)
        tar.add(BUNDLE, "bundle.py")
    Path("dist").mkdir()
    shutil.copy2(Path("service/target") / TARGET / "release/tiny-stt", "dist/tinyasr-linux-arm64")
    package = runpy.run_path(str(BUNDLE))["package"]
    manifest = json.loads((HERE / "plugin.base.json").read_text())
    profile = dict(storage="unpacked", min_memory=96 << 20)
    artifact = package("linux-arm64", profile, "tinyasr", Path("platform"))
    manifest["artifacts"] = {"linux-arm64": artifact}
    shutil.move(Path("dist") / artifact["file"], output)
    (output / "plugin.json").write_text(json.dumps(manifest, ensure_ascii=False, indent=2) + "\n")


if __name__ == "__main__":
    output = Path(sys.argv[1]).resolve()
    output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory() as work:
        os.chdir(work)
        build(output)
