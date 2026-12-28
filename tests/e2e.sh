#!/usr/bin/env bash
# shellcheck shell=bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  202612260041-git
# @@Author           :  Jason Hempstead
# @@Contact          :  git-admin@casjaysdev.pro
# @@License          :  MIT
# @@ReadME            :  README.md
# @@Copyright         :  Copyright: (c) 2026 Jason Hempstead, Casjays Developments
# @@Created           :  Monday, November 23, 2026 20:00 EST
# @@File              :  e2e.sh
# @@Description       :  Run the on-demand SSR, no-JavaScript, and full-browser E2E tiers.
# @@Changelog         :  Add the project's standalone browser beta-testing entry point.
# @@TODO              :  None
# @@Other             :  Requires Docker and the project's Go build image.
# @@Resource          :  AI.md PART 28
# @@Terminal App      :  yes
# @@sudo/root         :  no
# @@Template          :  shell/bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
# shellcheck disable=SC1001,SC1003,SC2001,SC2003,SC2016,SC2031,SC2090,SC2115,SC2120,SC2155,SC2199,SC2229,SC2317,SC2329
# - - - - - - - - - - - - - - - - - - - - - - - - -
set -eo pipefail

SCRIPT_SRC_DIR="${BASH_SOURCE%/*}"
PROJECT_DIR="$(cd -- "${SCRIPT_SRC_DIR}/.." && pwd)"
PROJECT_NAME="${PROJECT_NAME:-}"
PROJECT_ORG="${PROJECT_ORG:-}"
INTERNAL_NAME="${INTERNAL_NAME:-}"
TMP_ROOT="${TMP_ROOT:-${TMPDIR:-${HOME}/.local/tmp}}"
PROJECT_TMP_DIR="${PROJECT_TMP_DIR:-}"
GO_CACHE="${GO_CACHE:-}"
GO_BUILD="${GO_BUILD:-}"
E2E_NETWORK=""
E2E_BUILD_CONTAINER=""
E2E_TEST_CONTAINER=""
E2E_CHROME_CONTAINER=""
E2E_TEMP_DIR=""

__detect_project() {
  local repo_url
  repo_url="$(git -C "${PROJECT_DIR}" config --get remote.origin.url || true)"
  if [[ -z "${PROJECT_NAME}" && -n "${repo_url}" ]]; then
    PROJECT_NAME="${repo_url##*/}"
    PROJECT_NAME="${PROJECT_NAME%.git}"
  fi
  if [[ -z "${PROJECT_ORG}" && -n "${repo_url}" ]]; then
    repo_url="${repo_url%/*}"
    PROJECT_ORG="${repo_url##*/}"
  fi
  PROJECT_NAME="${PROJECT_NAME:-$(basename -- "${PROJECT_DIR}")}"
  PROJECT_ORG="${PROJECT_ORG:-$(basename -- "$(dirname -- "${PROJECT_DIR}")")}"
  if [[ -z "${INTERNAL_NAME}" ]]; then
    INTERNAL_NAME="$(awk -F': *' '/^internal_name:/ {print $2; exit}' "${PROJECT_DIR}/IDEA.md")"
  fi
  INTERNAL_NAME="${INTERNAL_NAME:-${PROJECT_NAME}}"
  PROJECT_TMP_DIR="${PROJECT_TMP_DIR:-${TMP_ROOT}/${PROJECT_ORG}/${INTERNAL_NAME}}"
  GO_CACHE="${GO_CACHE:-${PROJECT_TMP_DIR}/go/mod}"
  GO_BUILD="${GO_BUILD:-${PROJECT_TMP_DIR}/go/build}"
}

__cleanup() {
  local container
  for container in "${E2E_BUILD_CONTAINER}" "${E2E_TEST_CONTAINER}" "${E2E_CHROME_CONTAINER}"; do
    if [[ -n "${container}" ]] && docker container inspect "${container}" >/dev/null 2>&1; then
      timeout -k 5 30 docker stop --time 10 "${container}" >/dev/null 2>&1 || true
      timeout -k 5 30 docker rm -v "${container}" >/dev/null 2>&1 || true
    fi
  done
  if [[ -n "${E2E_NETWORK}" ]]; then timeout -k 5 30 docker network rm "${E2E_NETWORK}" >/dev/null 2>&1 || true; fi
  if [[ -n "${E2E_TEMP_DIR}" ]]; then
    if [[ "${E2E_KEEP_ARTIFACTS:-0}" == "1" ]]; then
      chmod 0700 "${E2E_TEMP_DIR}"
      printf 'E2E artifacts retained at %s\n' "${E2E_TEMP_DIR}"
    elif [[ -d "${E2E_TEMP_DIR}" ]]; then
      rm -r -- "${E2E_TEMP_DIR}"
    elif [[ -e "${E2E_TEMP_DIR}" || -L "${E2E_TEMP_DIR}" ]]; then
      printf 'ERROR: E2E artifact path is not a directory: %s\n' "${E2E_TEMP_DIR}" >&2
      return 1
    fi
  fi
}

__require_docker() {
  if ! command -v docker >/dev/null 2>&1; then
    printf 'ERROR: Docker is required for browser E2E testing.\n' >&2
    exit 69
  fi
}

__random_id() {
  od -An -N4 -tx1 /dev/urandom | tr -d ' \n'
}

trap '__cleanup' EXIT INT TERM

# Main application
__detect_project
__require_docker
mkdir -p -- "${PROJECT_TMP_DIR}/runs" "${GO_CACHE}" "${GO_BUILD}"
E2E_TEMP_DIR="$(mktemp -d "${PROJECT_TMP_DIR}/runs/e2e-XXXXXX")"
chmod 700 "${E2E_TEMP_DIR}"
mkdir -p -- "${E2E_TEMP_DIR}/bin"
E2E_NETWORK="${PROJECT_NAME}-$(__random_id)"
E2E_BUILD_CONTAINER="${PROJECT_NAME}-$(__random_id)"
E2E_TEST_CONTAINER="${PROJECT_NAME}-$(__random_id)"
E2E_CHROME_CONTAINER="${PROJECT_NAME}-browser-$(__random_id)"

cd -- "${PROJECT_DIR}"
timeout -k 30 600 docker run --rm --no-healthcheck --name "${E2E_BUILD_CONTAINER}" \
  --memory=4g --cpus=2 --cpu-shares=256 \
  -v "${PROJECT_DIR}:/app:ro" -v "${E2E_TEMP_DIR}:/artifacts" \
  -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" \
  -v "${GO_BUILD}:/usr/local/share/go/cache" -w /app \
  -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
  -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false \
  -e E2E_BINARY="/artifacts/bin/${PROJECT_NAME}" casjaysdev/go:latest \
  sh -ec 'go mod download && go build -buildvcs=false -gcflags "all=-N -l" -o "$E2E_BINARY" ./src'

# Keep the mounted run root traversable during the server's privilege drop.
chmod 0711 "${E2E_TEMP_DIR}"
timeout -k 30 300 docker pull chromedp/headless-shell:latest
timeout -k 5 30 docker network create --internal "${E2E_NETWORK}" >/dev/null
timeout -k 30 600 docker run --detach --rm --name "${E2E_TEST_CONTAINER}" --network "${E2E_NETWORK}" \
  --no-healthcheck --memory=4g --cpus=2 --cpu-shares=256 \
  -v "${PROJECT_DIR}:/app:ro" -v "${E2E_TEMP_DIR}/bin:/binaries:ro" \
  -v "${E2E_TEMP_DIR}:/artifacts" -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" \
  -v "${GO_BUILD}:/usr/local/share/go/cache" -w /app \
  -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
  -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false -e E2E_PORT=64000 -e TEST_BINARY="/binaries/${PROJECT_NAME}" \
  -e TEST_ARTIFACT_DIR=/artifacts -e E2E_BROWSER_HOST=localhost \
  -e E2E_TEST_PATTERN="${E2E_TEST_PATTERN:-}" \
  -e E2E_ACCESSIBILITY_PATH="${E2E_ACCESSIBILITY_PATH:-}" \
  -e CHROME_CDP_URL=ws://127.0.0.1:9222 \
  casjaysdev/go:latest sh -ec 'if [ -n "$E2E_TEST_PATTERN" ]; then set -- -run "$E2E_TEST_PATTERN"; else set --; fi; timeout -k 30 3000 go test -timeout=45m -tags=e2e -count=1 -v "$@" ./tests/e2e/... > /artifacts/e2e.log 2>&1'
timeout -k 30 600 docker run --detach --rm --no-healthcheck --name "${E2E_CHROME_CONTAINER}" \
  --network "container:${E2E_TEST_CONTAINER}" \
  --memory=2g --cpus=2 --cpu-shares=256 \
  --shm-size=1g chromedp/headless-shell:latest \
  --no-sandbox --disable-dev-shm-usage --remote-debugging-address=0.0.0.0 >/dev/null
E2E_EXIT_CODE="$(timeout -k 30 3100 docker wait "${E2E_TEST_CONTAINER}")" || {
  E2E_EXIT_CODE=$?
  if [[ -f "${E2E_TEMP_DIR}/e2e.log" ]]; then tail -n 80 "${E2E_TEMP_DIR}/e2e.log"; fi
  docker logs "${E2E_CHROME_CONTAINER}" >&2 || true
  exit "${E2E_EXIT_CODE}"
}
if [[ -f "${E2E_TEMP_DIR}/e2e.log" ]]; then tail -n 80 "${E2E_TEMP_DIR}/e2e.log"; fi
if [[ "${E2E_EXIT_CODE}" -ne 0 ]]; then
  docker logs "${E2E_CHROME_CONTAINER}" >&2 || true
  exit "${E2E_EXIT_CODE}"
fi
