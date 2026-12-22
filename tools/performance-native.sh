#!/bin/sh
# Measures uio on slow storage. Two private macFUSE mounts of tools/delayfs hold the
# data: "fast" adds no delay, so it isolates the cost of FUSE itself, and "slow" sleeps
# before read and fsync callbacks.
#
# Writes stay undelayed by default. The macFUSE kernel extension passes every
# write call straight to the filesystem, about 240 per invocation, whereas a real disk
# sits behind a page cache and pays its latency once per flush. A 5 ms write delay
# would therefore model a far slower device than a slow disk.
# Reads reach the filesystem only on page cache misses, as on a block device.
# Open and getattr stay undelayed because FUSE sends them on every lookup,
# whereas a block device only sees metadata cache misses.
#
# The kernel extension backend is required: the FSKit backend completes fsync
# without calling the filesystem, so the fsync delay would never apply.
set -eu
cd "$(dirname "$0")/.."
uio_run="$PWD/temp/performance/native-$(date +%Y%m%dT%H%M%S)-$$"
mkdir -p "$uio_run"
chmod 700 "$uio_run"
# mount prints resolved paths, and /tmp is a symbolic link on macOS.
uio_root=$(cd "$(mktemp -d /tmp/uio-perf-native.XXXXXX)" && pwd -P)
cleanup() {
 for mode in fast slow; do
  if mount | grep -q " on $uio_root/$mode-mount "; then umount "$uio_root/$mode-mount" || diskutil unmount force "$uio_root/$mode-mount" || true; fi
 done
 rm -rf "$uio_root"
}
trap cleanup EXIT
uio_read_us=${UIO_PERF_READ_US:-5000}
uio_write_us=${UIO_PERF_WRITE_US:-0}
uio_fsync_us=${UIO_PERF_FSYNC_US:-5000}

make darwin-arm64
go build -tags sqlite_omit_load_extension -o "$uio_root/bench" ./tools/bench
cc -O2 -o "$uio_root/fs-control" tools/fs-control/main.c
cc -O2 -Wall -D_FILE_OFFSET_BITS=64 -I/usr/local/include/fuse tools/delayfs/main.c -L/usr/local/lib -lfuse -o "$uio_root/delayfs"
mkdir "$uio_root/seed"
for mode in fast slow; do
 read_us=0 write_us=0 fsync_us=0
 if [ "$mode" = slow ]; then read_us=$uio_read_us write_us=$uio_write_us fsync_us=$uio_fsync_us; fi
 mkdir "$uio_root/$mode-backing" "$uio_root/$mode-mount"
 DELAY_READ_US=$read_us DELAY_WRITE_US=$write_us DELAY_FSYNC_US=$fsync_us \
  "$uio_root/delayfs" "$uio_root/$mode-backing" "$uio_root/$mode-mount" -o "backend=kext,noappledouble,volname=uio-$mode"
 printf '%s delay us: read %s write %s fsync %s\n' "$mode" "$read_us" "$write_us" "$fsync_us" >> "$uio_run/platform.txt"
done
{
 sw_vers
 uname -a
 mount | grep "$uio_root" || true
} >> "$uio_run/platform.txt"

uio_batches=${UIO_PERF_BATCHES:-3}
uio_samples=${UIO_PERF_SAMPLES:-10}
uio_warmups=${UIO_PERF_WARMUPS:-3}
for batch in $(seq 1 "$uio_batches"); do
 for protocol in openai-chat openai-responses anthropic; do
  for storage in fast slow; do
   for cache in warm cold-sqlite; do
    uio_case="$batch-$protocol-$storage-$cache"
    mkdir "$uio_run/$uio_case"
    TMPDIR="$uio_root/$storage-mount" "$uio_root/bench" --binary dist/uio-darwin-arm64 \
     --protocol "$protocol" --turns "${UIO_PERF_TURNS:-100}" --seed-data-root "$uio_root/seed" --samples "$uio_samples" --warmups "$uio_warmups" --instrument --storage-growth \
     --filesystem "$cache" --filesystem-helper "$uio_root/fs-control" --out "$uio_run/$uio_case"
   done
  done
 done
done
printf 'Artifacts: %s\n' "$uio_run"
