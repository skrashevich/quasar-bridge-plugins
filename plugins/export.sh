#!/bin/sh
# Copy a standalone plugin or a collection without build outputs or local state.
set -eu
if [ "$#" -ne 2 ]; then
    echo "usage: sh plugins/export.sh PLUGIN|collection NEW_DIRECTORY" >&2
    exit 1
fi
root=$(CDPATH='' cd "$(dirname "$0")" && pwd)

copy_plugin() {
    case "$1" in
        sh|go) src="$root/template/$1" ;;
        tinyasr)
            mkdir -p "$2/service/src"
            cp "$root/tinyasr/service"/Cargo.* "$2/service/"
            cp "$root/tinyasr/service/src/"*.rs "$2/service/src/"
            for file in build.py inputs.sha256 plugin.base.json LICENSE NOTICE README.md; do
                cp "$root/tinyasr/$file" "$2/"
            done
            cp "$root/template/go/bundle.py" "$2/"
            return ;;
        yt-music|soundcloud|subsonic|rubert|as09a) src="$root/$1" ;;
        counter|station-status|shopping-list|stopwatch) src="$root/examples/$1" ;;
        *) echo "unknown plugin: $1" >&2; exit 1 ;;
    esac
    dest=$2
    mkdir -- "$dest"
    if [ -f "$src/plugin.base.json" ]; then
        cp "$src"/*.go "$src/plugin.base.json" "$root/template/go/build.sh" "$root/template/go/.gitignore" "$dest/"
        for file in go.mod go.sum install.json configure.example.json configure.stock.json quasar-bridge.cron .gitignore; do
            if [ -f "$src/$file" ]; then cp "$src/$file" "$dest/"; fi
        done
        if [ "$1" = as09a ]; then
            mkdir -p "$dest/speech"
            cp "$src/speech/"*.go "$src/speech/"*.proto "$dest/speech/"
            cp "$src/configure.grpc.json" "$dest/"
            # A local build can precede the release of the SDK it uses.
            # Keep the export self-contained without copying the Bridge tree.
            sdk=${QUASAR_BRIDGE_SOURCE:-}
            if [ -z "$sdk" ]; then
                sdk=$(cd "$src" && go list -f '{{.Module.Dir}}' github.com/skrashevich/quasar-bridge/pkg/platform/v1)
            fi
            if [ ! -f "$sdk/pkg/platform/v1/player.go" ]; then
                echo "Set QUASAR_BRIDGE_SOURCE to a Bridge checkout with the player API" >&2
                exit 1
            fi
            mkdir -p "$dest/sdk/pkg/platform/v1" "$dest/sdk/pkg/platform/audio"
            cp "$sdk/pkg/platform/v1/"*.go "$dest/sdk/pkg/platform/v1/"
            cp "$sdk/pkg/platform/audio/"*.go "$dest/sdk/pkg/platform/audio/"
            cp "$sdk/LICENSE" "$dest/sdk/"
            printf 'module github.com/skrashevich/quasar-bridge\n\ngo 1.27.3\n' >"$dest/sdk/go.mod"
            (cd "$dest" && GOWORK=off go mod edit -replace github.com/skrashevich/quasar-bridge=./sdk)
        fi
        if [ "$1" = yt-music ]; then cp -R "$src/helper" "$dest/"; fi
        if [ -f "$src/bundle.json" ]; then
            cp "$root/template/go/bundle.py" "$src/bundle.json" "$dest/"
            for file in "$src/prepare.py" "$src"/*.patch; do
                if [ -f "$file" ]; then cp "$file" "$dest/"; fi
            done
            if [ -d "$src/resources" ]; then cp -R "$src/resources" "$dest/"; fi
        fi
        if [ "$3" = standalone ]; then
            mkdir -p "$dest/.github/workflows"
            cp "$root/template/go/release.yml" "$dest/.github/workflows/"
        fi
    else
        cp "$src"/*.sh "$src/plugin.json" "$dest/"
        printf '*.sh text eol=lf\n' > "$dest/.gitattributes"
    fi
    for file in LICENSE NOTICE; do
        if [ -f "$src/$file" ]; then
            cp "$src/$file" "$dest/"
        else
            cp "$root/../$file" "$dest/"
        fi
    done
    if [ -f "$src/README.md" ]; then
        cp "$src/README.md" "$dest/"
    fi
}

if [ "$1" = collection ]; then
    mkdir -- "$2"
    mkdir -p "$2/plugins" "$2/.github/workflows"
    cp "$root/template/collection/release.yml" "$2/.github/workflows/"
    cp "$root/template/collection/build.py" "$root/template/collection/README.md" "$2/"
    printf '/dist/\n' > "$2/.gitignore"
    for plugin in counter station-status shopping-list yt-music soundcloud subsonic stopwatch; do
        copy_plugin "$plugin" "$2/plugins/$plugin" collection
    done
else
    copy_plugin "$1" "$2" standalone
fi
