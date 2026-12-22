#!/bin/sh
# Pin a small synthetic deployment so protocol acceptance can be repeated without hosted billing.
set -eu
cd "$(dirname "$0")/.."
uio_model_root="$PWD/temp/local-model-cache"
uio_model_run="$PWD/temp/local-model-$(date +%Y%m%dT%H%M%S)-$$"
uio_model_machine=${UIO_TEST_MACHINE:-uio-spike-applehv}
uio_ollama_image='localhost/uio-ollama-cpu:0.6.8'
uio_llama_base_image='ghcr.io/ggml-org/llama.cpp@sha256:559ac229adefe0f7e2d4e32f5222f26927b6bb8ba44b9db08e2544afebf41984'
uio_llama_image='localhost/uio-llama-cpu:11fe02151-stream-completion'
uio_model_blob='7f4030143c1c477224c5434f8272c662a8b042079a0a584f0a27a1684fe2e1fa'
uio_model_manifest='7df6b6e09427a769808717c0a93cadc4ae99ed4eb8bf5ca557c90846becea435'
mkdir -p "$uio_model_root" "$uio_model_run"
chmod 700 "$uio_model_root" "$uio_model_run"
uio_llama_archive="$uio_model_root/llama-source-11fe02151.tar.gz"
if [ ! -f "$uio_llama_archive" ]; then
  curl -fL --retry 2 --output "$uio_llama_archive.part" https://codeload.github.com/ggml-org/llama.cpp/tar.gz/11fe02151f79c41d0d4af7da708755d73b9c0da6
  mv "$uio_llama_archive.part" "$uio_llama_archive"
fi
test "$(shasum -a 256 "$uio_llama_archive" | cut -d ' ' -f 1)" = 4ef7e528696d85abf4d3943c1b6754b0d39f77df180e2a47ad3594d798726e16
mkdir -p "$uio_model_root/llama-build"
cp "$uio_llama_archive" tools/local-model-server/Containerfile tools/local-model-server/stream-completion.patch "$uio_model_root/llama-build/"
cp tools/local-model-server/stream-completion.patch "$uio_model_run/"
uio_ollama_archive="$uio_model_root/ollama-linux-arm64.tgz"
if [ ! -f "$uio_ollama_archive" ]; then
  curl -fL --retry 2 --output "$uio_ollama_archive.part" https://github.com/ollama/ollama/releases/download/v0.6.8/ollama-linux-arm64.tgz
  mv "$uio_ollama_archive.part" "$uio_ollama_archive"
fi
test "$(shasum -a 256 "$uio_ollama_archive" | cut -d ' ' -f 1)" = cd5849a12c20ab5e363f57a09ceabd2c388f1bd71391a1336033fd067da51788
mkdir -p "$uio_model_root/ollama-cpu"
tar -xzf "$uio_ollama_archive" -C "$uio_model_root/ollama-cpu" bin/ollama lib/ollama/libggml-base.so lib/ollama/libggml-cpu.so
cat > "$uio_model_root/ollama-cpu/Containerfile" <<CPU_IMAGE
FROM $uio_llama_base_image
COPY bin/ollama /usr/bin/ollama
COPY lib/ollama /usr/lib/ollama
ENV OLLAMA_HOST=0.0.0.0:11434
ENTRYPOINT ["/usr/bin/ollama"]
CMD ["serve"]
CPU_IMAGE
go build -tags sqlite_omit_load_extension -o "$uio_model_run/local-model" ./tools/local-model
uio_model_started=0
uio_ollama_container=''
uio_llama_container=''
cleanup() {
  if [ -n "$uio_ollama_container" ]; then
    podman --url "$uio_model_url" logs "$uio_ollama_container" > "$uio_model_run/ollama.log" 2>&1 || :
    podman --url "$uio_model_url" rm -f "$uio_ollama_container" >/dev/null 2>&1 || :
  fi
  if [ -n "$uio_llama_container" ]; then
    podman --url "$uio_model_url" logs "$uio_llama_container" > "$uio_model_run/llama.log" 2>&1 || :
    podman --url "$uio_model_url" rm -f "$uio_llama_container" >/dev/null 2>&1 || :
  fi
  if [ "$uio_model_started" = 1 ]; then podman machine stop "$uio_model_machine"; fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP
if [ "$(podman machine inspect "$uio_model_machine" --format '{{.State}}')" != running ]; then
  podman --ssh=native machine start "$uio_model_machine"
  uio_model_started=1
fi
uio_model_socket=$(podman machine inspect "$uio_model_machine" --format '{{.ConnectionInfo.PodmanSocket.Path}}')
uio_model_url="unix://$uio_model_socket"
wait_ready() {
  uio_ready_attempt=0
  until curl -fsS "$1" >/dev/null; do
    uio_ready_attempt=$((uio_ready_attempt + 1))
    if [ "$uio_ready_attempt" -ge 120 ]; then echo 'local model readiness timed out' >&2; return 1; fi
    sleep 1
  done
}
run_local_check() {
  if [ -n "${UIO_LOCAL_BENCH_BINARY:-}" ]; then
    "$uio_model_run/local-model" --endpoint "$1" --model uio-qwen3-0.6b --out "$2" \
      --binary "$UIO_LOCAL_BENCH_BINARY" --memory-launcher "${UIO_LOCAL_MEMORY_LAUNCHER:-}"
  else
    "$uio_model_run/local-model" --endpoint "$1" --model uio-qwen3-0.6b --out "$2"
  fi
}
test "$(podman --url "$uio_model_url" info --format '{{.Host.Arch}}')" = arm64
podman --url "$uio_model_url" pull "$uio_llama_base_image"
podman --url "$uio_model_url" build --memory 1500m -t "$uio_llama_image" "$uio_model_root/llama-build"
podman --url "$uio_model_url" build -t "$uio_ollama_image" "$uio_model_root/ollama-cpu"
podman --url "$uio_model_url" image inspect "$uio_ollama_image" "$uio_llama_image" > "$uio_model_run/images.json"
podman machine inspect "$uio_model_machine" > "$uio_model_run/machine.json"
uio_ollama_container=$(podman --url "$uio_model_url" run -d --memory 1600m --cpus 2 -p 127.0.0.1::11434 \
  -e OLLAMA_CONTEXT_LENGTH=4096 -e OLLAMA_NUM_PARALLEL=1 -e OLLAMA_MAX_LOADED_MODELS=1 \
  -v "$uio_model_root:/root/.ollama" "$uio_ollama_image")
uio_ollama_port=$(podman --url "$uio_model_url" port "$uio_ollama_container" 11434/tcp)
uio_ollama_base="http://$uio_ollama_port"
wait_ready "$uio_ollama_base/api/version"
podman --url "$uio_model_url" exec "$uio_ollama_container" ollama pull qwen3:0.6b > "$uio_model_run/ollama-pull.log" 2>&1
uio_manifest_path="$uio_model_root/models/manifests/registry.ollama.ai/library/qwen3/0.6b"
test "$(shasum -a 256 "$uio_manifest_path" | cut -d ' ' -f 1)" = "$uio_model_manifest"
uio_blob_path="$uio_model_root/models/blobs/sha256-$uio_model_blob"
test "$(shasum -a 256 "$uio_blob_path" | cut -d ' ' -f 1)" = "$uio_model_blob"
cp "$uio_manifest_path" "$uio_model_run/model-manifest.json"
printf 'FROM qwen3:0.6b\nPARAMETER num_ctx 4096\nPARAMETER temperature 0\n' > "$uio_model_root/Modelfile"
podman --url "$uio_model_url" exec "$uio_ollama_container" ollama create uio-qwen3-0.6b -f /root/.ollama/Modelfile > "$uio_model_run/ollama-create.log" 2>&1
podman --url "$uio_model_url" exec "$uio_ollama_container" ollama show uio-qwen3-0.6b --modelfile > "$uio_model_run/ollama-modelfile.txt"
curl -fsS "$uio_ollama_base/api/version" > "$uio_model_run/ollama-version.json"
uio_model_failed=0
if ! run_local_check "$uio_ollama_base/v1" "$uio_model_run/ollama"; then uio_model_failed=1; fi
podman --url "$uio_model_url" exec "$uio_ollama_container" cat /sys/fs/cgroup/memory.peak > "$uio_model_run/ollama-container-memory-peak.txt"
podman --url "$uio_model_url" logs "$uio_ollama_container" > "$uio_model_run/ollama.log" 2>&1
podman --url "$uio_model_url" rm -f "$uio_ollama_container" >/dev/null
uio_ollama_container=''
uio_llama_container=$(podman --url "$uio_model_url" run -d --memory 1600m --cpus 2 -p 127.0.0.1::8080 \
  -v "$uio_model_root/models/blobs:/models:ro" "$uio_llama_image" \
  -m "/models/sha256-$uio_model_blob" --alias uio-qwen3-0.6b -c 4096 -np 1 -t 2 \
  --host 0.0.0.0 --port 8080 --jinja --reasoning off --temp 0 --seed 1)
uio_llama_port=$(podman --url "$uio_model_url" port "$uio_llama_container" 8080/tcp)
uio_llama_base="http://$uio_llama_port"
wait_ready "$uio_llama_base/health"
curl -fsS "$uio_llama_base/props" > "$uio_model_run/llama-props.json"
if ! run_local_check "$uio_llama_base/v1" "$uio_model_run/llama"; then uio_model_failed=1; fi
podman --url "$uio_model_url" exec "$uio_llama_container" cat /sys/fs/cgroup/memory.peak > "$uio_model_run/llama-container-memory-peak.txt"
podman --url "$uio_model_url" logs "$uio_llama_container" > "$uio_model_run/llama.log" 2>&1
printf 'Local deployment artifacts: %s\n' "$uio_model_run"
exit "$uio_model_failed"
