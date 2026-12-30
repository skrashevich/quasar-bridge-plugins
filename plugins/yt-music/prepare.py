"""Rebuild ytm-alice from pinned sources, using only the media helpers from YAM."""
import hashlib
import os
import shutil
from pathlib import Path
import subprocess
import sys
import tarfile

REPO = "SPAWNRYS-ban/ytm-alice"
COMMIT = "6ac9a4277120cb4f5a68ce385f2e77974602bbe7"
WORK = Path(sys.argv[1]).resolve()
DEST = WORK / "linux-arm64@yandexstation_2"


def fetch(name, url, digest):
    path = Path(os.environ.get("YTM_BUILD_CACHE", WORK)) / name
    if not path.is_file():
        subprocess.run(["curl", "-fsSL", "--proto", "=https", "--retry", "3", "--max-time", "120",
                        "-o", str(path), url], check=True)
    if hashlib.sha256(path.read_bytes()).hexdigest() != digest:
        raise ValueError(f"Checksum mismatch for {name}")
    return path


src = fetch(f"ytm-alice-{COMMIT}.tar.gz", f"https://api.github.com/repos/{REPO}/tarball/{COMMIT}",
            "d12841321146137180744519f42e2be652ee3914b31cf93b1011169db88f4ed5")
asset = fetch("player.yampkg",
              f"https://github.com/{REPO}/releases/download/v0.7.8/ytm-alice-0.7.8-yandexstation_2.yampkg",
              "5b9df9bf2de74e6e3f686a9b2040624867af7c7c4cd636e1b2bb95ecf7a75f7f")
source = WORK / "src"
source.mkdir()
subprocess.run(["tar", "xzf", str(src), "-C", str(source), "--strip-components=1"], check=True)
go = source / "source"
subprocess.run(["patch", "-p1", "-i", str(Path("disable-voice.patch").resolve())], cwd=go, check=True)
(DEST / "bin").mkdir(parents=True)
env = dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOARCH="arm64", GOWORK="off")
subprocess.run(["go", "mod", "download"], cwd=go, env=env, check=True)
subprocess.run(["go", "mod", "verify"], cwd=go, env=env, check=True)
subprocess.run(["go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-ldflags=-s -w",
                "-o", str(DEST / "bin/ytm-alice"), "."], cwd=go, env=env, check=True)

helpers = {"ytm-alice-player", "ytm-alice-player-armhf", "ytm-alice-player-arm64", "ytm-alice-resolver"}
with subprocess.Popen(["zstd", "-dc", str(asset)], stdout=subprocess.PIPE) as proc:
    with tarfile.open(mode="r|", fileobj=proc.stdout) as tar:
        for item in tar:
            if not item.isfile():
                continue
            name = item.name.removeprefix("files/")
            if name.startswith("bin/") and name[4:] in helpers:
                helpers.remove(name[4:])
                dest = DEST / name
                dest.write_bytes(tar.extractfile(item).read())
                dest.chmod(0o700)
            elif name.startswith("share/local.ytm-alice/"):
                suffix = name.removeprefix("share/local.ytm-alice/")
                if suffix.startswith("licenses/") or suffix in ("LICENSE", "THIRD_PARTY_NOTICES.md"):
                    dest = DEST / "share/ytm-alice" / suffix.replace("+", "_")
                    dest.parent.mkdir(parents=True, exist_ok=True)
                    dest.write_bytes(tar.extractfile(item).read())
    proc.stdout.read()
    if proc.wait() or helpers:
        raise ValueError("Missing player helpers")

# Keep the original queue and local relay. The Station helper links to
# GStreamer, so the AS09A package gets a Platform API helper instead.
marusia = WORK / "linux-arm64@as09a"
(marusia / "bin").mkdir(parents=True)
subprocess.run(["patch", "-p1", "-i", str(Path("platform-stop.patch").resolve())], cwd=go, check=True)
subprocess.run(["go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-ldflags=-s -w",
                "-o", str(marusia / "bin/ytm-alice"), "."], cwd=go, env=env, check=True)
shutil.copy2(DEST / "bin/ytm-alice-resolver", marusia / "bin/ytm-alice-resolver")
shutil.copytree(DEST / "share", marusia / "share")
subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w",
                "-o", str(marusia / "bin/ytm-alice-player"), "helper/main.go"],
               env=env, check=True)
