#!/usr/bin/env python3
"""Build first-party plugins. Only the publish subcommand writes to GitHub."""
import argparse
import hashlib
import html
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]
REPO = "skrashevich/quasar-bridge-plugins"
BRANCH = "plugin-catalog"
CATALOG = ROOT / "plugins/catalog"
OFFICIAL = json.loads((CATALOG / "official.json").read_text())
# These two releases included their old directory names in the source stamp.
# Only the path used for hashing changes. Always hash the actual current files.
LEGACY_SOURCE_ROOTS = {
    "yt-music-v1.1.0": "plugins/examples/yt-music",
    "soundcloud-v1.1.0": "plugins/examples/soundcloud",
}
DIST = ROOT / "dist/plugins"
CHECKER = ROOT / "dist/catalog"


def output(*args, cwd=ROOT):
    return subprocess.check_output(args, cwd=cwd, text=True).strip()


def run(*args, **kwargs):
    subprocess.run(args, check=True, **kwargs)


def sha(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def build():
    if set(OFFICIAL) & {p.stem for p in (CATALOG / "entries").glob("*.json")}:
        raise ValueError("A community entry uses a first-party plugin ID")
    DIST.mkdir(parents=True)
    run("go", "build", "-o", CHECKER, ".", cwd=CATALOG)
    for plugin, directory in OFFICIAL.items():
        print(f"Building {plugin}", flush=True)
        dst = DIST / plugin
        if plugin == "tinyasr":
            src = ROOT / "plugins" / directory
            run("python3", src / "build.py", dst)
        elif plugin == "airplay":
            run("python3", "scripts/build-airplay-plugin.py", "--upx", "--output", dst)
            run("python3", "scripts/build-source-package.py")
            for name in ("quasar-bridge-source.tar.gz", "quasar-bridge-source.tar.gz.sha256"):
                shutil.copyfile(ROOT / "dist" / name, dst / name)
            src = ROOT
        else:
            src = ROOT / "dist" / ("src-" + plugin)
            run("sh", "plugins/export.sh", Path(directory).name, src)
            dst.mkdir()
            ready = src
            if (src / "build.sh").exists():
                # Explicit file lists ignore the _linux.go suffix on macOS.
                test = "go test ." if (src / "go.mod").exists() else "go test ./*.go"
                run("sh", "-ec", test + " && sh build.sh", cwd=src)
                ready = src / "dist"
            manifest = json.loads((ready / "plugin.json").read_text())
            for name in ["plugin.json", *(a["file"] for a in manifest["artifacts"].values())]:
                shutil.copyfile(ready / name, dst / name)
        for name in ("LICENSE", "NOTICE"):
            shutil.copyfile(src / name, dst / name)
        if json.loads((dst / "plugin.json").read_text())["id"] != plugin:
            raise ValueError(f"{plugin}: unexpected manifest ID")
        run(CHECKER, "--check", dst)


def source_digest(plugin, tag):
    # Pin the packaged inputs, including helper patches and device profiles.
    src = ROOT / "plugins" / OFFICIAL[plugin]
    if not src.is_dir():
        raise ValueError(f"Missing plugin source directory: {src}")
    legacy = LEGACY_SOURCE_ROOTS.get(tag)

    def stamp_path(path):
        if legacy:
            return Path(legacy) / path.relative_to(src)
        return path.relative_to(ROOT)

    files = [p for p in src.rglob("*") if p.is_file() and "dist" not in p.parts
             and not p.name.endswith("_test.go") and (p.suffix in (".go", ".sh", ".json", ".patch", ".py")
             or "resources" in p.parts)]
    if plugin == "tinyasr":
        files.extend([ROOT / "plugins/template/go/bundle.py", src / "inputs.sha256",
                      src / "service/Cargo.toml", src / "service/Cargo.lock",
                      *sorted((src / "service/src").rglob("*.rs"))])
    if plugin == "as09a":
        files.extend([src / "go.mod", src / "go.sum", src / "NOTICE", ROOT / "plugins/template/go/build.sh"])
    if plugin == "rubert":
        files.extend([ROOT / "plugins/template/go/bundle.py", ROOT / "plugins/template/go/build.sh",
                      src / "LICENSE", src / "NOTICE"])
    if plugin == "airplay":
        files.extend([ROOT / "go.mod", ROOT / "go.sum", ROOT / "scripts/build-airplay-plugin.py"])
    return hashlib.sha256("".join(f"{stamp_path(p)} {sha(p)}\\n" for p in sorted(files)).encode()).hexdigest()


def release(plugin, commit, previous):
    directory = DIST / plugin
    manifest = json.loads((directory / "plugin.json").read_text())
    tag = f"{plugin}-v{manifest['version']}"
    if previous and tuple(map(int, manifest["version"].split("."))) < tuple(map(int, previous["version"].split("."))):
        raise ValueError(f"{tag} is older than the catalog version")
    print(f"Checking {tag}", flush=True)
    source = source_digest(plugin, tag)
    stamp = f"<!-- plugin-source {source} -->"
    imported = json.loads((CATALOG / "imported.json").read_text()).get(tag)
    if imported and imported["source"] != source:
        raise ValueError(f"{tag} differs from its imported version. Increase version.")
    # Never overwrite a published version, even on a retry or a scheduled refresh.
    query = ["gh", "release", "view", tag, "-R", REPO, "--json", "isDraft,isPrerelease,body"]
    result = subprocess.run(query, capture_output=True, text=True)
    if result.returncode:
        if imported or "release not found" not in result.stderr.lower() or (previous and previous["tag"] == tag):
            raise RuntimeError(f"Failed to inspect {tag}: {result.stderr}")
        notes = (f"{manifest['summary']}\n\nУстановка в Quasar Bridge через **Расширения → Каталог**. "
                 f"[Исходный код](https://github.com/{REPO}/tree/{commit}/plugins).\n\n{stamp}")
        run("gh", "release", "create", tag, "-R", REPO, "--target", commit, "--latest=false",
            "--title", f"{manifest['name']} · {manifest['version']}", "--notes", notes,
            *sorted(directory.iterdir()))
    meta = json.loads(output(*query) if result.returncode else result.stdout)
    if meta["isDraft"] or meta["isPrerelease"]:
        raise ValueError(f"{tag} is not a stable release")
    if not imported and stamp not in meta["body"]:
        raise ValueError(f"{tag} sources changed. Increase the plugin version.")
    with tempfile.TemporaryDirectory() as tmp:
        run("gh", "release", "download", tag, "-R", REPO, "--pattern", "plugin.json", "--dir", tmp)
        published = Path(tmp) / "plugin.json"
        digest = sha(published)
        remote = json.loads(published.read_text())
    if imported and digest != imported["manifest_sha256"]:
        raise ValueError(f"{tag} no longer matches the imported manifest")
    if previous and previous["tag"] == tag and digest != previous["manifest_sha256"]:
        raise ValueError(f"{tag} was replaced")
    if not result.returncode:
        # A compiler upgrade can change binaries. Reuse the original release.
        if "linux-sh" not in manifest["artifacts"]:
            manifest["artifacts"] = remote["artifacts"]
        if manifest != remote:
            raise ValueError(f"{tag} changed. Increase the plugin version.")
    elif digest != sha(directory / "plugin.json"):
        raise ValueError(f"{tag} manifest upload failed")
    return {"repository": REPO, "tag": tag, "manifest_sha256": digest}


def catalog_indexes(index):
    # Older clients reject unknown fields. The full index must also be newer
    # than its legacy sibling when a client migrates its cached sequence.
    legacy = {**index, "entries": [c for c in index["entries"] if "ecosystems" not in c]}
    return {**index, "sequence": index["sequence"] + 1}, legacy


def readme(index, commit):
    def label(text):
        # Titles and descriptions from community manifests are plain text.
        return re.sub(r"([\\|`*_\[\]~@])", r"\\\1", html.escape(text))

    root = f"https://github.com/{REPO}/blob/{commit}"
    lines = [
        "# Расширения Quasar Bridge", "",
        "В веб-панели откройте **Расширения → Каталог**, выберите **Подробнее** и подтвердите установку. "
        "На колонку загружается только программа для её архитектуры.", "",
        "**Программы работают с правами Bridge.** Устанавливайте расширения только из источников, которым доверяете.", "",
        f"[Установка и обновление](https://github.com/skrashevich/quasar-bridge/blob/5e659dd9dd98ce08c1d6080f17b62b2e268cab8d/docs/plugins.md) · [Предложить расширение]({root}/plugins/catalog/README.md) · "
        "[Индекс JSON](catalog-platforms.json) · [Для старых версий](catalog.json)", "",
    ]
    plugins, community, examples = [], [], []
    for card in index["entries"]:
        if card["repository"] != REPO:
            community.append(card)
        elif OFFICIAL.get(card["id"], "").startswith(("examples/", "template/")):
            examples.append(card)
        else:
            plugins.append(card)
    for title, cards in (("Плагины для колонки", plugins), ("Плагины сообщества", community),
                         ("Примеры для разработчиков", examples)):
        if not cards:
            continue
        lines.extend([f"## {title}", ""])
        if cards is examples:
            lines.extend(["Тестовые плагины для изучения протокола и разработки собственных расширений.", ""])
        lines.extend(["| Расширение | Экосистемы | Описание | Выпуск |", "| --- | --- | --- | --- |"])
        for card in cards:
            link = f"https://github.com/{card['repository']}/releases/tag/{card['tag']}"
            ecosystems = label(", ".join(card.get("ecosystems", [])) or "все")
            lines.append(f"| {label(card['name'])} | {ecosystems} | {label(card['summary'])} | [{card['version']}]({link}) |")
        lines.append("")
    return "\n".join(lines)


def publish():
    if (os.getenv("GITHUB_REPOSITORY") != REPO or os.getenv("GITHUB_REF") != "refs/heads/main" or
            os.getenv("GITHUB_EVENT_NAME") not in ("push", "schedule", "workflow_dispatch")):
        raise RuntimeError("Publication is restricted to the plugin repository main workflow")
    commit = output("git", "rev-parse", "HEAD")
    run("go", "build", "-o", CHECKER, ".", cwd=CATALOG)
    for plugin in OFFICIAL:
        run(CHECKER, "--check", DIST / plugin)
    if output("gh", "api", f"repos/{REPO}/commits/main", "--jq", ".sha") != commit:
        raise RuntimeError("Superseded build. Publish the current main commit instead.")
    with tempfile.TemporaryDirectory() as tmp:
        checkout = Path(tmp) / "index"
        def git(*args):
            return output("git", "-c", "credential.helper=", "-c", "credential.helper=!gh auth git-credential",
                          *args, cwd=checkout)

        checkout.mkdir()
        git("init", "-q", "-b", BRANCH)
        git("remote", "add", "origin", f"https://github.com/{REPO}.git")
        path = checkout / "catalog-platforms.json"
        legacy = checkout / "catalog.json"
        old = {"entries": [], "revocations": [], "sequence": 0}
        if git("ls-remote", "--heads", "origin", f"refs/heads/{BRANCH}"):
            git("fetch", "-q", "--depth=1", "origin", f"refs/heads/{BRANCH}")
            git("checkout", "-q", "-B", BRANCH, "FETCH_HEAD")
            old = json.loads((path if path.exists() else legacy).read_text())
        previous = {c["id"]: c for c in old["entries"]}
        staging = Path(tmp) / "inputs"
        for kind in ("entries", "revocations"):
            shutil.copytree(CATALOG / kind, staging / kind)
        for plugin in OFFICIAL:
            entry = staging / "entries" / (plugin + ".json")
            if entry.exists():
                raise ValueError(f"Conflicting entry: {plugin}")
            entry.write_text(json.dumps(release(plugin, commit, previous.get(plugin))))
        # Verify every release using the same parser and download checks as Bridge.
        index = json.loads(output(CHECKER, staging))
        if index["sequence"] <= old["sequence"] or not {r["sha256"] for r in old["revocations"]}.issubset(
                {r["sha256"] for r in index["revocations"]}):
            raise ValueError("Catalog rollback or removed revocation")
        index, compatible = catalog_indexes(index)
        path.write_text(json.dumps(index, indent=2, ensure_ascii=False) + "\n")
        legacy.write_text(json.dumps(compatible, indent=2, ensure_ascii=False) + "\n")
        (checkout / "README.md").write_text(readme(index, commit))
        git("add", path.name, legacy.name, "README.md")
        if os.getenv("GITHUB_ACTIONS"):
            git("config", "user.name", "github-actions[bot]")
            git("config", "user.email", "41898282+github-actions[bot]@users.noreply.github.com")
        git("commit", "-qm", f"Publish catalog from {commit[:12]} [skip ci]")
        git("push", "origin", f"HEAD:refs/heads/{BRANCH}")
        print(f"Published {len(index['entries'])} plugins from {commit}", flush=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["build", "publish"])
    os.chdir(ROOT)
    {"build": build, "publish": publish}[parser.parse_args().action]()
