#!/usr/bin/env bash
# shellcheck shell=bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  YYYYMMDDHHMM-git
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
E2E_BINDIR="${BINDIR:-}"
E2E_NETWORK=""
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
  if [[ -n "${E2E_TEST_CONTAINER}" ]]; then docker rm -f "${E2E_TEST_CONTAINER}" >/dev/null 2>&1 || true; fi
  if [[ -n "${E2E_CHROME_CONTAINER}" ]]; then docker rm -f "${E2E_CHROME_CONTAINER}" >/dev/null 2>&1 || true; fi
  if [[ -n "${E2E_NETWORK}" ]]; then docker network rm "${E2E_NETWORK}" >/dev/null 2>&1 || true; fi
  if [[ -n "${E2E_TEMP_DIR}" ]]; then
    if [[ "${E2E_KEEP_ARTIFACTS:-0}" == "1" ]]; then
      printf 'E2E artifacts retained at %s\n' "${E2E_TEMP_DIR}"
    else
      rm -rf -- "${E2E_TEMP_DIR}"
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
E2E_BINDIR="${E2E_BINDIR:-${PROJECT_TMP_DIR}/go/bin}"
E2E_NETWORK="${PROJECT_NAME}-e2e-$(__random_id)"
E2E_TEST_CONTAINER="${PROJECT_NAME}-e2e-test-$(__random_id)"
E2E_CHROME_CONTAINER="${PROJECT_NAME}-e2e-chrome-$(__random_id)"

cd -- "${PROJECT_DIR}"
if [[ "${E2E_SKIP_BUILD:-0}" != "1" ]]; then
  make build PROJECT_TMP_DIR="${PROJECT_TMP_DIR}" BINDIR="${E2E_BINDIR}" RELDIR="${PROJECT_TMP_DIR}/go/release" GO_CACHE="${GO_CACHE}" GO_BUILD="${GO_BUILD}"
fi

# Populate module caches before starting the isolated network used by the suite.
docker run --rm --no-healthcheck --name "${PROJECT_NAME}-e2e-modules-$(__random_id)" \
  --memory=4g --cpus=2 \
  -v "${PROJECT_DIR}:/app:ro" -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" \
  -v "${GO_BUILD}:/usr/local/share/go/cache" -w /app \
  -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false casjaysdev/go:latest go mod download

if [[ "${E2E_BINDIR}" = /* ]]; then
  E2E_BINARY_DIR="${E2E_BINDIR}"
else
  E2E_BINARY_DIR="${PROJECT_DIR}/${E2E_BINDIR}"
fi
if [[ ! -x "${E2E_BINARY_DIR}/${PROJECT_NAME}" ]]; then
  printf 'ERROR: built server binary is missing: %s\n' "${E2E_BINARY_DIR}/${PROJECT_NAME}" >&2
  exit 1
fi

docker pull chromedp/headless-shell:latest
docker network create --internal "${E2E_NETWORK}" >/dev/null
docker run --detach --rm --name "${E2E_TEST_CONTAINER}" --network "${E2E_NETWORK}" \
  --no-healthcheck --memory=4g --cpus=2 \
  -v "${PROJECT_DIR}:/app:ro" -v "${E2E_BINARY_DIR}:/binaries:ro" \
  -v "${E2E_TEMP_DIR}:/artifacts" -v "${GO_CACHE}:/usr/local/share/go/pkg/mod" \
  -v "${GO_BUILD}:/usr/local/share/go/cache" -w /app \
  -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false -e E2E_PORT=64000 -e TEST_BINARY="/binaries/${PROJECT_NAME}" \
  -e TEST_ARTIFACT_DIR=/artifacts -e E2E_BROWSER_HOST=localhost \
  -e CHROME_CDP_URL=ws://127.0.0.1:9222 \
  casjaysdev/go:latest sleep infinity >/dev/null
docker run --detach --rm --no-healthcheck --name "${E2E_CHROME_CONTAINER}" \
  --network "container:${E2E_TEST_CONTAINER}" \
  --shm-size=1g chromedp/headless-shell:latest \
  --no-sandbox --disable-dev-shm-usage --remote-debugging-address=0.0.0.0 >/dev/null
if ! docker exec "${E2E_TEST_CONTAINER}" sh -ec 'go test -timeout=20m -tags=e2e -count=1 -v ./tests/e2e/...'; then
  docker logs "${E2E_CHROME_CONTAINER}" >&2 || true
  exit 1
fi
