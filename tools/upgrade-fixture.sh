#!/bin/sh
# Capture with an actual older executable; reconstructed SQL cannot prove compatibility with a shipped renderer.
set -eu
uio_revision=${1:?pass the previous commit or release tag}
uio_label=${2:?pass the fixture label}
case "$uio_label" in *[!a-zA-Z0-9._-]*|'') exit 2 ;; esac
uio_root=$(pwd)
uio_capture=$(mktemp -d)
uio_capture=$(cd "$uio_capture" && pwd -P)
trap 'rm -rf "$uio_capture"' EXIT HUP INT TERM
mkdir "$uio_capture/source"
git archive "$uio_revision" | tar -x -C "$uio_capture/source"
(cd "$uio_capture/source" && go build -tags sqlite_omit_load_extension -o "$uio_capture/uio" ./cmd/uio)
# Root exists on every machine, so the pinned fixture directory remains usable everywhere.
(cd / && env -u UIO_PARENT -u UIO_TOOLS UIO_DATA_DIR="$uio_capture/data" XDG_CONFIG_HOME="$uio_capture/config" UIO_SHELL_KEY=upgrade-fixture "$uio_capture/uio" --model fake/echo --set=tools.enabled=false 'upgrade fixture: <hello> & goodbye')
(cd / && env -u UIO_PARENT -u UIO_TOOLS UIO_DATA_DIR="$uio_capture/data" XDG_CONFIG_HOME="$uio_capture/config" UIO_SHELL_KEY=upgrade-fixture "$uio_capture/uio" --model fake/echo --set=tools.enabled=false 'keep the previous request bytes')
uio_fixture="$uio_root/testdata/upgrades/$uio_label.db"
sqlite3 "$uio_capture/data/uio.db" ".backup '$uio_fixture'"
chmod 600 "$uio_fixture"
git rev-parse "$uio_revision" > "$uio_root/testdata/upgrades/$uio_label.revision"
