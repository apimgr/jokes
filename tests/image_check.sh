#!/bin/sh
# shellcheck shell=sh
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  202612260041-git
# @@License          :  MIT
# @@ReadME           :  README.md
# @@File             :  image_check.sh
# @@Description      :  Verify shipped image runtime commands and Tor health.
# @@Changelog        :  Add a reusable container image contract check.
# @@TODO             :  None
# @@Resource         :  AI.md PART 26
# @@Terminal App     :  yes
# @@sudo/root        :  no
# @@Template         :  shell/sh
# - - - - - - - - - - - - - - - - - - - - - - - - -
# shellcheck disable=SC1001,SC1003,SC2001,SC2003,SC2016,SC2031,SC2090,SC2115,SC2120,SC2155,SC2199,SC2229,SC2317,SC2329
set -e

if [ "$#" -ne 1 ] || [ -z "$1" ]; then
  printf 'Usage: %s IMAGE\n' "${0##*/}" >&2
  exit 2
fi

IMAGE_CHECK_IMAGE="$1"
IMAGE_CHECK_SCRIPT_DIR="$(cd -- "$(dirname -- "$0")" && pwd)"
IMAGE_CHECK_PROJECT_ROOT="$(cd -- "$IMAGE_CHECK_SCRIPT_DIR/.." && pwd)"
IMAGE_CHECK_PROJECT_NAME="$(awk -F': *' '/^project_name:/ {print $2; exit}' "$IMAGE_CHECK_PROJECT_ROOT/IDEA.md")"
if [ -z "$IMAGE_CHECK_PROJECT_NAME" ]; then
  IMAGE_CHECK_REMOTE="$(git -C "$IMAGE_CHECK_PROJECT_ROOT" remote get-url origin 2>/dev/null || true)"
  IMAGE_CHECK_PROJECT_NAME="$(basename -- "${IMAGE_CHECK_REMOTE%.git}")"
fi
IMAGE_CHECK_PROJECT_NAME="${IMAGE_CHECK_PROJECT_NAME:-$(basename -- "$IMAGE_CHECK_PROJECT_ROOT")}"
IMAGE_CHECK_CONTAINER="${IMAGE_CHECK_PROJECT_NAME}-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
IMAGE_CHECK_RUN_TIMEOUT=600

__cleanup() {
  if docker container inspect "${IMAGE_CHECK_CONTAINER}" >/dev/null 2>&1; then
    timeout -k 5 30 docker stop --time 10 "${IMAGE_CHECK_CONTAINER}" >/dev/null 2>&1 || true
    timeout -k 5 30 docker rm -v "${IMAGE_CHECK_CONTAINER}" >/dev/null 2>&1 || true
  fi
}
trap '__cleanup' EXIT INT TERM

timeout -k 30 "${IMAGE_CHECK_RUN_TIMEOUT}" docker run --rm --no-healthcheck \
  --name "${IMAGE_CHECK_CONTAINER}" --memory=512m --cpus=1 --cpu-shares=256 \
  --entrypoint sh "${IMAGE_CHECK_IMAGE}" -c 'for c in bash curl tor i2pd tini; do command -v "$c" >/dev/null || exit 1; done'
timeout -k 30 "${IMAGE_CHECK_RUN_TIMEOUT}" docker run --detach --rm --no-healthcheck \
  --name "${IMAGE_CHECK_CONTAINER}" --memory=512m --cpus=1 --cpu-shares=256 \
  --publish 127.0.0.1::80 \
  "${IMAGE_CHECK_IMAGE}" >/dev/null
IMAGE_CHECK_PORT="$(timeout -k 2 10 docker port "${IMAGE_CHECK_CONTAINER}" 80/tcp)"
IMAGE_CHECK_PORT="${IMAGE_CHECK_PORT##*:}"

IMAGE_CHECK_TOR_STATUS=""
IMAGE_CHECK_SECOND=1
while [ "${IMAGE_CHECK_SECOND}" -le 180 ]; do
  IMAGE_CHECK_BODY="$(curl -q -LSsf --max-time 5 -H 'Accept: application/json' "http://127.0.0.1:${IMAGE_CHECK_PORT}/api/v1/server/healthz" 2>/dev/null | tr -d '\n' || true)"
  IMAGE_CHECK_TOR_STATUS="$(printf '%s' "${IMAGE_CHECK_BODY}" | sed -nE 's/.*"features"[[:space:]]*:[[:space:]]*\{.*"tor"[[:space:]]*:[[:space:]]*\{[^}]*"status"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p')"
  if [ "${IMAGE_CHECK_TOR_STATUS}" = healthy ]; then
    exit 0
  fi
  if [ "${IMAGE_CHECK_TOR_STATUS}" = error ]; then
    printf 'ERROR: Tor health status is error\n' >&2
    exit 1
  fi
  sleep 1
  IMAGE_CHECK_SECOND=$((IMAGE_CHECK_SECOND + 1))
done

case "${IMAGE_CHECK_TOR_STATUS}" in
  starting | unavailable)
    if [ "${REQUIRE_OVERLAY:-0}" = 1 ]; then
      printf 'ERROR: Tor did not become healthy within the 180-second image-check timeout (status: %s)\n' "${IMAGE_CHECK_TOR_STATUS}" >&2
      exit 1
    fi
    printf 'SKIP: no outbound network (Tor status: %s)\n' "${IMAGE_CHECK_TOR_STATUS}" >&2
    ;;
  *)
    printf 'ERROR: Tor did not report a valid health state (status: %s)\n' "${IMAGE_CHECK_TOR_STATUS:-missing}" >&2
    exit 1
    ;;
esac
