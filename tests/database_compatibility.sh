#!/usr/bin/env bash
# shellcheck shell=bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  YYYYMMDDHHMM-git
# @@Author           :  Jason Hempstead
# @@Contact          :  git-admin@casjaysdev.pro
# @@License          :  WTFPL
# @@ReadME           :  README.md
# @@Copyright        :  Copyright: (c) 2026 Jason Hempstead, Casjays Developments
# @@Created          :  Monday, December 28, 2026 12:00 EST
# @@File             :  database_compatibility.sh
# @@Description      :  Run database boundary tests for every supported SQL driver.
# @@Changelog        :  Add the manual cross-database compatibility test runner.
# @@TODO             :  None
# @@Other            :  Requires Docker and reachable test database endpoints.
# @@Resource         :  AI.md PART 10
# @@Terminal App     :  yes
# @@sudo/root        :  no
# @@Template         :  shell/bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
# shellcheck disable=SC1001,SC1003,SC2001,SC2003,SC2016,SC2031,SC2090,SC2115,SC2120,SC2155,SC2199,SC2229,SC2317,SC2329
# - - - - - - - - - - - - - - - - - - - - - - - - -
VERSION="YYYYMMDDHHMM-git"

set -eo pipefail

APPNAME="${0##*/}"
PROJECT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
PROJECT_NAME="$(awk -F': *' '/^project_name:/ {print $2; exit}' "$PROJECT_DIR/IDEA.md")"
PROJECT_NAME="${PROJECT_NAME:-jokes}"
DOCKER_TIMEOUT="${DOCKER_TIMEOUT:-1800}"
TOOLCHAIN_IMAGE="${GO_TOOLCHAIN_IMAGE:-casjaysdev/go:latest}"
PROJECT_TMP_DIR="${PROJECT_TMP_DIR:-${TMPDIR:-$HOME/.local/tmp}/apimgr/jokes}"
GO_CACHE="$PROJECT_TMP_DIR/go/mod"
GO_BUILD="$PROJECT_TMP_DIR/go/build"

printf 'Running %s %s\n' "$APPNAME" "$VERSION"

if ! command -v docker &>/dev/null; then
  printf 'ERROR: Docker is required to run database compatibility checks\n' >&2
  exit 69
fi

RUN_ID="$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
NETWORK="${PROJECT_NAME}-database-compat-${RUN_ID}"
TEST_PASSWORD="Jk9!$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
LIBSQL_TOKEN="compat-${RUN_ID}"
mkdir -p "$GO_CACHE" "$GO_BUILD"
CONTAINERS=(
  "${PROJECT_NAME}-compat-libsql-${RUN_ID}"
  "${PROJECT_NAME}-compat-postgres-${RUN_ID}"
  "${PROJECT_NAME}-compat-mysql-${RUN_ID}"
  "${PROJECT_NAME}-compat-mariadb-${RUN_ID}"
  "${PROJECT_NAME}-compat-mssql-${RUN_ID}"
)

__cleanup() {
  local container
  for container in "${CONTAINERS[@]}"; do
    if docker container inspect "$container" >/dev/null 2>&1; then
      timeout -k 5 30 docker stop --time 10 "$container" >/dev/null 2>&1 || true
      timeout -k 5 30 docker rm "$container" >/dev/null 2>&1 || true
    fi
  done
  if docker network inspect "$NETWORK" >/dev/null 2>&1; then
    docker network rm "$NETWORK" >/dev/null
  fi
}
trap __cleanup EXIT INT TERM

docker network create "$NETWORK" >/dev/null

docker run --detach --network "$NETWORK" --network-alias libsql \
  --name "${CONTAINERS[0]}" --memory=1g --cpus=1 --cpu-shares=128 \
  ghcr.io/tursodatabase/libsql-server:latest \
  sqld --http-listen-addr 0.0.0.0:8080 --grpc-listen-addr 0.0.0.0:5001 >/dev/null
docker run --detach --network "$NETWORK" --network-alias postgres \
  --name "${CONTAINERS[1]}" --memory=1g --cpus=1 --cpu-shares=128 \
  --health-cmd 'pg_isready -U postgres -d compatibility' --health-interval 2s --health-retries 120 \
  -e POSTGRES_PASSWORD="$TEST_PASSWORD" -e POSTGRES_DB=compatibility \
  postgres:16-alpine >/dev/null
docker run --detach --network "$NETWORK" --network-alias mysql \
  --name "${CONTAINERS[2]}" --memory=1g --cpus=1 --cpu-shares=128 \
  --health-cmd 'mysqladmin ping -h 127.0.0.1 -uroot -p"$MYSQL_ROOT_PASSWORD" --silent' --health-interval 2s --health-retries 120 \
  -e MYSQL_ROOT_PASSWORD="$TEST_PASSWORD" -e MYSQL_DATABASE=compatibility \
  mysql:8.4 >/dev/null
docker run --detach --network "$NETWORK" --network-alias mariadb \
  --name "${CONTAINERS[3]}" --memory=2g --cpus=1 --cpu-shares=128 \
  --health-cmd 'mariadb-admin ping -h 127.0.0.1 -uroot -p"$MARIADB_ROOT_PASSWORD" --silent' --health-interval 2s --health-retries 120 \
  -e MARIADB_ROOT_PASSWORD="$TEST_PASSWORD" -e MARIADB_DATABASE=compatibility \
  mariadb:11.8 >/dev/null
docker run --detach --network "$NETWORK" --network-alias mssql \
  --name "${CONTAINERS[4]}" --memory=3g --cpus=2 --cpu-shares=256 \
  --health-cmd 'bash -c "</dev/tcp/127.0.0.1/1433"' --health-interval 2s --health-retries 120 \
  -e ACCEPT_EULA=Y -e MSSQL_SA_PASSWORD="$TEST_PASSWORD" \
  mcr.microsoft.com/mssql/server:2022-latest >/dev/null

LIBSQL_IP="$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "${CONTAINERS[0]}")"
POSTGRES_IP="$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "${CONTAINERS[1]}")"
MYSQL_IP="$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "${CONTAINERS[2]}")"
MARIADB_IP="$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "${CONTAINERS[3]}")"
MSSQL_IP="$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "${CONTAINERS[4]}")"

JOKES_TEST_LIBSQL_URL="http://${LIBSQL_IP}:8080"
JOKES_TEST_LIBSQL_TOKEN="$LIBSQL_TOKEN"
JOKES_TEST_POSTGRES_DSN="postgres://postgres:${TEST_PASSWORD}@${POSTGRES_IP}:5432/compatibility?sslmode=disable"
JOKES_TEST_MYSQL_DSN="mysql://root:${TEST_PASSWORD}@${MYSQL_IP}:3306/compatibility?parseTime=true"
JOKES_TEST_MARIADB_DSN="mysql://root:${TEST_PASSWORD}@${MARIADB_IP}:3306/compatibility?parseTime=true"
JOKES_TEST_MSSQL_DSN="sqlserver://sa:${TEST_PASSWORD}@${MSSQL_IP}:1433?database=master&encrypt=disable"

for container in "${CONTAINERS[@]}"; do
  SECOND=0
  while [[ "$SECOND" -lt 300 ]]; do
    read -r STATE HEALTH < <(docker inspect --format '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}' "$container")
    if [[ "$STATE" != running ]]; then
      printf 'ERROR: database service %s stopped during startup (state: %s)\n' "$container" "$STATE" >&2
      exit 1
    fi
    if [[ "$HEALTH" == healthy ]]; then
      break
    fi
    if [[ "$HEALTH" == unhealthy ]]; then
      printf 'ERROR: database service %s failed its health check\n' "$container" >&2
      exit 1
    fi
    if [[ -z "$HEALTH" && "$SECOND" -ge 15 ]]; then
      break
    fi
    sleep 1
    SECOND=$((SECOND + 1))
  done
done
sleep 15

timeout -k 30 "$DOCKER_TIMEOUT" docker run --rm --no-healthcheck \
  --network "$NETWORK" --name "${PROJECT_NAME}-database-test-${RUN_ID}" \
  --memory=4g --cpus=2 --cpu-shares=256 \
  -v "$PROJECT_DIR:/app" -v "$GO_CACHE:/usr/local/share/go/pkg/mod" \
  -v "$GO_BUILD:/usr/local/share/go/cache" -w /app \
  -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false \
  -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
  -e GOMEMLIMIT=4GiB \
  -e "JOKES_TEST_LIBSQL_URL=$JOKES_TEST_LIBSQL_URL" \
  -e "JOKES_TEST_LIBSQL_TOKEN=$JOKES_TEST_LIBSQL_TOKEN" \
  -e "JOKES_TEST_POSTGRES_DSN=$JOKES_TEST_POSTGRES_DSN" \
  -e "JOKES_TEST_MYSQL_DSN=$JOKES_TEST_MYSQL_DSN" \
  -e "JOKES_TEST_MARIADB_DSN=$JOKES_TEST_MARIADB_DSN" \
  -e "JOKES_TEST_MSSQL_DSN=$JOKES_TEST_MSSQL_DSN" \
  "$TOOLCHAIN_IMAGE" go test -v ./src/server/store -run '^TestDatabaseCompatibilityBoundaries$' -count=1

# ex: ts=2 sw=2 et filetype=sh
