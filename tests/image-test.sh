#!/usr/bin/env bash
# Start-up refusals the smoke harness cannot express: containers that must
# stop at start with a given exit status.
# Usage: tests/image-test.sh [IMAGE] (default: docker-fclones-scheduler:smoke)
set -euo pipefail

IMAGE="${1:-docker-fclones-scheduler:smoke}"
C1="smoke-docker-fclones-scheduler-cache-$$"

cleanup() {
  timeout -k 5s 30s docker rm -f "$C1" >/dev/null 2>&1 || true
}
trap cleanup EXIT

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  exit 1
}

timeout -k 5s 30s docker image inspect "$IMAGE" >/dev/null 2>&1 || fail "image $IMAGE not found (docker build -t docker-fclones-scheduler:smoke . first)"

# A /cache that root owns, as a mode 1777 tmpfs: uid 65532 can write to it
# but does not own it, so the start must stop with exit 1 and filesafe's
# owner refusal on its one log line, never scan. The kill after 5 more
# seconds bounds a client that waits on a hung start.
rc=0
out=$(timeout -k 5s 60s docker run --name "$C1" --network none -e SCAN_INTERVAL=off \
  --tmpfs /cache:size=8m,mode=1777 "$IMAGE" 2>&1) || rc=$?
[ "$rc" = 1 ] || fail "a /cache that root owns ended the start with exit $rc, want 1: $out"
grep -qE 'cache directory verification failed.*not owned by the expected uid' <<<"$out" \
  || fail "the refused start did not log the cache owner refusal: $out"
printf 'docker-fclones-scheduler image smoke: ok (a /cache that root owns stopped the start with exit 1 and the owner refusal)\n'
