#!/bin/sh
# An isolated fake workflow verifies installation and routing without consuming API credits.
set -eu
uio_binary=${1:?pass the installed binary}
uio_binary=$(cd "$(dirname "$uio_binary")" && pwd)/$(basename "$uio_binary")
uio_tmp=$(mktemp -d)
uio_tmp=$(cd "$uio_tmp" && pwd -P)
trap 'rm -rf "$uio_tmp"' EXIT HUP INT TERM
export UIO_DATA_DIR="$uio_tmp/data" XDG_CONFIG_HOME="$uio_tmp/config" UIO_SHELL_KEY=release-smoke
unset UIO_PARENT UIO_TOOLS
cd "$uio_tmp"
"$uio_binary" --version --verbose
"$uio_binary" --help > help.txt
"$uio_binary" settings set model fake/echo > /dev/null
"$uio_binary" --tools=off hello > first.txt
"$uio_binary" --tools=off 'what did I say?' > second.txt
rg_check=hello
case $(cat second.txt) in *"$rg_check"*) ;; *) exit 1 ;; esac
"$uio_binary" name smoke
"$uio_binary" clear
"$uio_binary" continue -
"$uio_binary" history --json > history.json
