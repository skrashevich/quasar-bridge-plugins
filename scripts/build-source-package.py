#!/usr/bin/env python3
"""Bundle corresponding source and vendored Go dependencies for relinking."""
import argparse
import hashlib
from pathlib import Path
import re
import subprocess
import tarfile
import tempfile

ROOT = Path(__file__).resolve().parents[1]


def build(output=None, tag=None):
    if tag is not None and not re.fullmatch(r"v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)", tag):
        raise ValueError("release tag must be vMAJOR.MINOR.PATCH")
    version = tag[1:] if tag else "dev"
    output = Path(output or ROOT / "dist/quasar-bridge-source.tar.gz").resolve()
    with tempfile.TemporaryDirectory(prefix="quasar-source-") as tmp:
        source = Path(tmp) / "quasar-bridge-source"
        source.mkdir()
        names = subprocess.check_output(
            ["git", "ls-files", "--cached", "--others", "--exclude-standard", "-z"], cwd=ROOT).split(b"\0")
        for raw in sorted(set(filter(None, names))):
            relative = Path(raw.decode())
            if relative.parts[0] in ("dist", "work", "vendor"):
                continue
            path = ROOT / relative
            if path.is_file() and not path.is_symlink():
                target = source / relative
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_bytes(path.read_bytes())
                target.chmod(path.stat().st_mode & 0o777)
        # Vendoring includes the exact linked dependency sources and notices;
        # users can modify go-aac and relink without downloading Go modules.
        subprocess.run(["go", "mod", "vendor", "-o", str(source / "vendor")], cwd=ROOT, check=True)
        (source / "REBUILD.md").write_text("""# Rebuilding AirPlay for Quasar Bridge

The source archive includes Go dependencies and their notices in vendor/.
To relink the receiver with a modified AAC decoder, edit vendor/github.com/skrashevich/go-aac/
and use the toolchain version in go.mod with Python 3.

```sh
GOPROXY=off GOSUMDB=off GOFLAGS=-mod=vendor python3 scripts/build-airplay-plugin.py
```

The station-pcm-package tool adds the PCM players. Install plugin.json and the
matching program from dist/airplay in the Extensions panel after removing the
old plugin, or use a new version. ALSA is provided by the speaker.
""")
        output.parent.mkdir(parents=True, exist_ok=True)
        with tarfile.open(output, "w:gz") as archive:
            archive.add(source, arcname=source.name)
    output.with_suffix(output.suffix + ".sha256").write_text(
        f"{hashlib.sha256(output.read_bytes()).hexdigest()}  {output.name}\n")
    print(output)
    return output


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output")
    parser.add_argument("--tag")
    args = parser.parse_args()
    build(args.output, args.tag)
