#!/bin/bash
# Measure the service's throughput in a container limited to the CPU and memory of the target VM.
# An e2-small guarantees half a CPU and has 2 GB of memory.
#
# Usage: [CPUS=0.5] [MEMORY=1500m] [PORT=18085] ./loadtest.sh [flags for internal/loadtest]
# Settings of the service (WRITERS, MAX_OUTSTANDING_MESSAGES, ...) are passed on when set.
set -euo pipefail
cd "$(dirname "$0")"

build=$(mktemp -d)
server=127.0.0.1:${PORT:-18085}
name=fastly-log-ingest-loadtest-$$
loadtest=
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; [[ -z $loadtest ]] || kill "$loadtest" 2>/dev/null || true; rm -r "$build"' EXIT

CGO_ENABLED=0 go build -o "$build/ingest" .
go build -o "$build/loadtest" ./internal/loadtest

"$build/loadtest" -addr "$server" "$@" >"$build/result" &
loadtest=$!
settings=()
for setting in WRITERS BATCH_MAX_ENTRIES MAX_OUTSTANDING_MESSAGES GOMEMLIMIT GOMAXPROCS GOGC; do
    [[ -v $setting ]] && settings+=(-e "$setting")
done
# The binary is static, so an image with nothing in it that is needed will do.
docker run -d --name "$name" --network host --cpus "${CPUS:-0.5}" --memory "${MEMORY:-1500m}" \
    -v "$build/ingest:/ingest:ro" -e PROJECT_ID=test -e SUBSCRIPTION_ID=s -e LOGGER_NAME=test \
    -e PUBSUB_EMULATOR_HOST="$server" -e LOGGING_EMULATOR_HOST="$server" \
    "${settings[@]}" --entrypoint /ingest "${IMAGE:-busybox}" >/dev/null
sleep 15
docker stats --no-stream --format 'CPU {{.CPUPerc}}, memory {{.MemUsage}}' "$name"
until [[ -s $build/result ]]; do
    if [[ $(docker inspect -f '{{.State.Running}}' "$name") != true ]]; then
        docker logs "$name" 2>&1 | tail -20
        exit 1
    fi
    sleep 1
done
docker stop -t 10 "$name" >/dev/null # SIGTERM while under full load
kill -TERM "$loadtest"
wait "$loadtest"
loadtest=
cat "$build/result"
docker logs "$name" 2>&1 | grep -v '"INFO"' | head -5 || true
docker logs "$name" 2>&1 | grep Shut
