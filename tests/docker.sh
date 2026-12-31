#!/usr/bin/env bash
# shellcheck shell=bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  202612260041-git
# @@Author           :  Jason Hempstead
# @@Contact          :  git-admin@casjaysdev.pro
# @@License           :  MIT
# @@ReadME             :  README.md
# @@Copyright          :  Copyright: (c) 2026 Jason Hempstead, Casjays Developments
# @@Created            :  Monday, November 23, 2026 18:24 EST
# @@File               :  docker.sh
# @@Description        :  Build binaries and run the basic application suite in Alpine.
# @@Changelog           :  Add Docker binary validation for the repository.
# @@TODO                :  None
# @@Other               :  Runtime state is isolated in a project-scoped temporary directory.
# @@Resource            :  AI.md PART 28
# @@Terminal App        :  yes
# @@sudo/root           :  no
# @@Template            :  shell/bash
# - - - - - - - - - - - - - - - - - - - - - - - - -

set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
PROJECT_DIR=$(cd "$SCRIPT_DIR/.." && pwd)
cd "$PROJECT_DIR"

PROJECT_NAME=$(git remote get-url origin 2>/dev/null | sed -E 's|.*/([^/]+)(\.git)?$|\1|' || basename "$PROJECT_DIR")
PROJECT_ORG=$(git remote get-url origin 2>/dev/null | sed -E 's|.*/([^/]+)/[^/]+(\.git)?$|\1|' || basename "$(dirname "$PROJECT_DIR")")
INTERNAL_NAME=$(awk -F': ' '/^internal_name:/ {print $2; exit}' IDEA.md)
INTERNAL_NAME=${INTERNAL_NAME:-$PROJECT_NAME}
TMP_ROOT=${TMP_ROOT:-${TMPDIR:-$HOME/.local/tmp}}
PROJECT_TMP_DIR=${PROJECT_TMP_DIR:-$TMP_ROOT/$PROJECT_ORG/$INTERNAL_NAME}
BIN_DIR=${BINDIR:-$PROJECT_TMP_DIR/go/bin}
[[ "$BIN_DIR" = /* ]] || BIN_DIR="$PROJECT_DIR/$BIN_DIR"
GO_CACHE=${GO_CACHE:-$PROJECT_TMP_DIR/go/mod}
GO_BUILD=${GO_BUILD:-$PROJECT_TMP_DIR/go/build}
BUILD_CONTAINER="${PROJECT_NAME}-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
TEST_CONTAINER="${PROJECT_NAME}-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
DOCKER_TIMEOUT=${DOCKER_TIMEOUT:-3600}

mkdir -p "$PROJECT_TMP_DIR/runs" "$GO_CACHE" "$GO_BUILD"
TEST_DIR=$(mktemp -d "$PROJECT_TMP_DIR/runs/docker-XXXXXX")
chmod 711 "$TEST_DIR"
BIN_DIR="$TEST_DIR/bin"
mkdir -p "$BIN_DIR"
__cleanup() {
  local container
  for container in "$BUILD_CONTAINER" "$TEST_CONTAINER"; do
    if docker container inspect "$container" >/dev/null 2>&1; then
      timeout -k 5 30 docker stop --time 10 "$container" >/dev/null 2>&1 || true
      timeout -k 5 30 docker rm -v "$container" >/dev/null 2>&1 || true
    fi
  done
  rm -r -- "$TEST_DIR"
}
trap __cleanup EXIT INT TERM

BIN_TARGET="/out/$PROJECT_NAME"
# The variables in the command are expanded inside the build container.
# shellcheck disable=SC2016
timeout -k 30 "$DOCKER_TIMEOUT" docker run --rm --no-healthcheck --name "$BUILD_CONTAINER" \
  --memory=4g --cpus=2 --cpu-shares=256 \
  -v "$PROJECT_DIR:/app" \
  -v "$BIN_DIR:/out" \
  -v "$GO_CACHE:/usr/local/share/go/pkg/mod" \
  -v "$GO_BUILD:/usr/local/share/go/cache" \
  -w /app -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
  -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false -e BIN_TARGET="$BIN_TARGET" \
  casjaysdev/go:latest sh -c 'go build -buildvcs=false -gcflags "all=-N -l" \
    -o "$BIN_TARGET" ./src && if [ -d src/client ]; then \
    go build -buildvcs=false -gcflags "all=-N -l" \
    -o "${BIN_TARGET}-cli" ./src/client; fi'
test -x "$BIN_DIR/$PROJECT_NAME"
test -x "$BIN_DIR/$PROJECT_NAME-cli"

timeout -k 30 "$DOCKER_TIMEOUT" docker run --rm --no-healthcheck -i --name "$TEST_CONTAINER" \
  -v "$BIN_DIR:/app:ro" \
  -v "$PROJECT_DIR/src/data:/seed:ro" \
  -v "$TEST_DIR:/runtime" \
  -e PROJECT_NAME="$PROJECT_NAME" \
  -e TEST_PORT=64580 \
  -e REQUIRE_OVERLAY="${REQUIRE_OVERLAY:-0}" \
  -e TOR_WAIT="${TOR_WAIT:-300}" \
  -e I2P_WAIT="${I2P_WAIT:-600}" \
  alpine:latest sh -eu -s <<'CONTAINER_SCRIPT'
apk add --no-cache curl bash file jq tor i2pd tzdata ca-certificates >/dev/null
name="$PROJECT_NAME"
base="http://127.0.0.1:$TEST_PORT"
cli="/app/$PROJECT_NAME-cli"
mkdir -p /runtime/data /runtime/config/server.d
cp /seed/jokes.json /runtime/data/jokes.json
cat > /runtime/config/server.d/50-overlay-test.yml <<'YAML'
server:
  mode: debug
  tor:
    expose: true
  i2p:
    expose: true
YAML
chmod 600 /runtime/config/server.d/50-overlay-test.yml
umask 077
FAILURES=0
__fail() { echo "FAIL: $*" >&2; FAILURES=$((FAILURES + 1)); }
__pass() { echo "PASS: $*"; }
__expect_status() {
  want="$1"; label="$2"; shift 2
  got=$(curl -q -LSs --max-time 10 -o /dev/null -w '%{http_code}' "$@") || got=000
  if [ "$got" = "$want" ]; then __pass "$label"; else __fail "$label returned HTTP $got, expected $want"; fi
}
__health_json() { curl -q -LSs --max-time 10 -H 'Accept: application/json' "$base/api/v1/server/healthz"; }
__overlay() { __health_json | jq -r ".features.$1.$2"; }

"/app/$name" --version >/runtime/server-version.txt || __fail "server version"
"/app/$name" --help > /runtime/server-help.txt 2>&1 || __fail "server help"
"/app/$name" --lang es --help > /runtime/server-help-es.txt 2>&1 || __fail "server Spanish help"
grep -q -- '^Uso:' /runtime/server-help-es.txt || __fail "server language flag"
"/app/$name" --lang unsupported --help > /runtime/server-help-fallback.txt 2>&1 || __fail "server unsupported language fallback"
grep -q -- '^Usage:' /runtime/server-help-fallback.txt || __fail "server unsupported language English fallback"
if "/app/$name" --color invalid --help > /runtime/invalid-color.out 2>/runtime/invalid-color.err; then
  __fail "invalid color value was accepted"
else
  status=$?
  [ "$status" -eq 2 ] || __fail "invalid color exit code was $status, expected 2"
  [ ! -s /runtime/invalid-color.out ] || __fail "invalid color diagnostic was written to stdout"
  grep -q -- 'invalid --color value' /runtime/invalid-color.err || __fail "invalid color diagnostic missing from stderr"
fi
"$cli" --version >/runtime/client-version.txt || __fail "CLI version"
"$cli" --help > /runtime/client-help.txt 2>&1 || __fail "CLI help"
file "/app/$name" > /runtime/server-file.txt || __fail "server binary info"
cp "/app/$name" /runtime/renamed-server
chmod +x /runtime/renamed-server
/runtime/renamed-server --help > /runtime/renamed-help.txt 2>&1 || __fail "renamed server help"
grep -q -- "renamed-server" /runtime/renamed-help.txt || __fail "renamed server name"
cp "$cli" /runtime/renamed-cli
chmod +x /runtime/renamed-cli
/runtime/renamed-cli --help > /runtime/renamed-cli-help.txt 2>&1 || __fail "renamed CLI help"
grep -q -- "renamed-cli" /runtime/renamed-cli-help.txt || __fail "renamed CLI name"

export CONFIG_DIR=/runtime/config DATA_DIR=/runtime/data LOG_DIR=/runtime/log BACKUP_DIR=/runtime/backups DATABASE_DIR=/runtime/data/db
"/app/$name" --debug --address 127.0.0.1 --port "$TEST_PORT" >/runtime/server.log 2>&1 &
server_pid=$!
trap 'kill "$server_pid" 2>/dev/null || true; wait "$server_pid" 2>/dev/null || true' EXIT INT TERM
__wait_http() {
  i=0
  until __health_json | jq -e '.status' >/dev/null 2>&1; do
    i=$((i + 1))
    [ "$i" -lt 90 ] || {
      sed -E 's/(First-start operator token \(server.operator_token\): ).*/\1[redacted]/' /runtime/server.log >&2
      id >&2
      ls -ld /runtime /runtime/config /runtime/config/server.d /runtime/data /runtime/log >&2
      __fail "server startup"
      return 1
    }
    sleep 1
  done
}
__wait_http

operator_token=$(awk '
  /^server:/ {inside=1; next}
  /^[^[:space:]#]/ {inside=0}
  inside && /^[[:space:]]+operator_token:/ {
    sub(/^[[:space:]]+operator_token:[[:space:]]*/, "")
    gsub(/"/, "")
    print
    exit
  }
' /runtime/config/secrets.yml)
[ -n "$operator_token" ] || __fail "server.operator_token was not present in secrets.yml"
printf 'header = "Authorization: Bearer %s"\n' "$operator_token" > /runtime/operator-auth.conf
base="http://127.0.0.1:$TEST_PORT"

__check_health_api() {
  code=$(curl -q -LSs --max-time 10 -o /runtime/health.json -w '%{http_code}' -H 'Accept: application/json' "$base/api/v1/server/healthz") || code=000
  status=$(jq -er '.status' /runtime/health.json 2>/dev/null || true)
  jq -e '.project.name != null and .checks.database != null' /runtime/health.json >/dev/null || __fail "health endpoint fields"
  case "$status" in
    unhealthy|maintenance|shutting_down) [ "$code" = 503 ] || __fail "$status health returned HTTP $code" ;;
    healthy|degraded|restart_required) [ "$code" = 200 ] || __fail "$status health returned HTTP $code" ;;
    *) __fail "unknown API health status: $status" ;;
  esac
  __pass "API server/healthz"
}
__check_health_api
for endpoint in server/swagger jokes/random jokes/random/3 jokes/categories jokes/count jokes/all; do
  curl -q -LSsf --max-time 10 -H 'Accept: application/json' "$base/api/v1/$endpoint" >/dev/null || __fail "API $endpoint"
done
joke_id=$(curl -q -LSsf -H 'Accept: application/json' "$base/api/v1/jokes/all?limit=1" | jq -r '.data.jokes[0].id // empty')
[ -n "$joke_id" ] || __fail "could not read opaque joke ID from API"
curl -q -LSsf -H 'Accept: application/json' "$base/api/v1/jokes/$joke_id" >/dev/null || __fail "API joke by ID"
curl -q -LSsf -H 'Accept: application/json' "$base/api/v1/jokes/search?q=joke" >/dev/null || __fail "API joke search"
category=$(curl -q -LSsf -H 'Accept: application/json' "$base/api/v1/jokes/categories" | jq -r '.data[0].category // empty')
if [ -n "$category" ]; then
  encoded=$(printf '%s' "$category" | sed 's/ /%20/g')
  curl -q -LSsf -H 'Accept: application/json' "$base/api/v1/jokes/categories/$encoded" >/dev/null || __fail "API jokes by category"
fi

for page in '' browse 'search?q=joke' random categories server/about server/help \
  server/healthz server/privacy server/terms server/dpo server/contact server/security \
  server/preferences; do
  curl -q -LSsf --max-time 10 -H 'Accept: text/html' "$base/$page" >/dev/null || __fail "SSR page /$page"
done
curl -q -LSsf -H 'Accept: text/plain' "$base/api/v1/jokes/$joke_id.txt" > /runtime/joke.txt || __fail "plain-text joke endpoint"
[ -s /runtime/joke.txt ] || __fail "plain-text joke endpoint returned no content"
curl -q -LSsf --max-time 10 -H 'Accept: application/json' "$base/api/v1/server/healthz.txt" > /runtime/health-api.txt || __fail "plain-text health API"
grep -q -- '^status: ' /runtime/health-api.txt || __fail "plain-text health API contract"
curl -q -LSsf -H 'Accept: text/plain' "$base/server/healthz" > /runtime/health.txt || __fail "frontend plain-text health"
grep -q -- '^Status: ' /runtime/health.txt || __fail "frontend plain-text health contract"
curl -q -LSsf -D /runtime/health-headers -o /dev/null -H 'Accept: text/html' "$base/server/healthz" || __fail "frontend HTML health"
grep -qi -- 'content-type: text/html' /runtime/health-headers || __fail "frontend HTML health negotiation"
not_found_status=$(curl -q -LSs --max-time 10 -o /runtime/not-found.html -w '%{http_code}' -H 'Accept: text/html' "$base/jokes/999999") || not_found_status=000
[ "$not_found_status" = 404 ] || __fail "unknown joke page returned HTTP $not_found_status"
grep -q -- 'Page not found' /runtime/not-found.html || __fail "unknown joke page was not themed"
__pass "themed unknown joke page"

echo "=== Operator-token route checks ==="
__expect_status 401 "operator route rejects missing token" "$base/debug/components"
__expect_status 401 "operator route rejects wrong token" -H 'Authorization: Bearer wrong' "$base/debug/components"
owner_status=$(curl -q -LSs --max-time 10 -o /runtime/owner-token.json -w '%{http_code}' \
  -X POST -H 'Accept: application/json' "$base/api/v1/server/preferences/tokens/primary") || owner_status=000
[ "$owner_status" = 201 ] || __fail "primary owner-token setup returned HTTP $owner_status"
owner_token=$(jq -r '.data.owner_token // empty' /runtime/owner-token.json 2>/dev/null || true)
case "$owner_token" in
  own_*) ;;
  *)
    jq '{ok, error, data_keys: (.data | if type == "object" then keys else [] end), owner_token_type: (.data.owner_token | type), owner_token_prefix: (.data.owner_token[0:4])}' /runtime/owner-token.json 2>/dev/null || true
    __fail "primary token prefix was invalid"
    ;;
esac
printf 'header = "Authorization: Bearer %s"\n' "$owner_token" > /runtime/owner-auth.conf
__expect_status 403 "operator route rejects owner token with forbidden" --config /runtime/owner-auth.conf "$base/debug/components"
__expect_status 200 "operator route accepts server.operator_token" --config /runtime/operator-auth.conf "$base/debug/components"
__expect_status 401 "operator route ignores query token" "$base/debug/components?token=$operator_token"

cat > /runtime/linked-token-request.json <<'JSON'
{"name":"docker-smoke-cli","scope":"read","expires":"never"}
JSON
linked_status=$(curl -q -LSs --max-time 15 -o /runtime/linked-token.json \
  -w '%{http_code}' -X POST -H 'Accept: application/json' -H 'Content-Type: application/json' \
  --config /runtime/owner-auth.conf --data-binary @/runtime/linked-token-request.json \
  "$base/api/v1/server/preferences/tokens") || linked_status=000
[ "$linked_status" = 201 ] || __fail "linked CLI token setup returned HTTP $linked_status"
linked_token=$(jq -r '.data.linked_token // empty' /runtime/linked-token.json 2>/dev/null || true)
case "$linked_token" in
  own_*) ;;
  *)
    jq '{ok, error, data_keys: (.data | if type == "object" then keys else [] end), token_type: (.data.linked_token | type), token_prefix: (.data.linked_token[0:4])}' /runtime/linked-token.json 2>/dev/null || true
    __fail "linked token prefix was invalid"
    ;;
esac
printf '%s\n' "$linked_token" > /runtime/linked-token
chmod 600 /runtime/linked-token

echo "=== Authenticated CLI checks ==="
cli_health=$("$cli" --server "$base" --token-file /runtime/linked-token health 2>/runtime/cli-health.err) || __fail "authenticated CLI health command"
case "$cli_health" in *healthy*|*degraded*|*restart_required*) __pass "authenticated CLI health output" ;; *) __fail "CLI health output was unexpected" ;; esac
cli_categories=$("$cli" --server "$base" --token-file /runtime/linked-token categories 2>/runtime/cli-categories.err) || __fail "authenticated CLI categories command"
[ -n "$cli_categories" ] || __fail "CLI categories returned no data"
if printf '%s' "$cli_categories" | grep -qi -- '<html'; then __fail "CLI categories returned browser HTML instead of formatted text"; fi
__pass "authenticated CLI category read"
if "$cli" --server "$base" --token-file /runtime/linked-token get 00000000-0000-4000-8000-000000000000 >/runtime/cli-missing.out 2>/runtime/cli-missing.err; then
  __fail "CLI unknown-joke failure unexpectedly succeeded"
fi
grep -qi -- 'not found\|no joke' /runtime/cli-missing.err || __fail "CLI unknown-joke failure was unclear"
__pass "authenticated CLI unknown-resource failure"

echo "=== Tor and I2P health ==="
for overlay_name in tor i2p; do
  enabled=$(__overlay "$overlay_name" enabled)
  [ "$enabled" = true ] || __fail "$overlay_name is not enabled in the application container"
  case "$(__overlay "$overlay_name" status)" in
    disabled|starting|healthy|unavailable) __pass "$overlay_name status is a contract value" ;;
    *) __fail "$overlay_name status is invalid" ;;
  esac
  wait=${TOR_WAIT:-300}
  [ "$overlay_name" = i2p ] && wait=${I2P_WAIT:-600}
  for _ in $(seq 1 "$wait"); do
    overlay_status=$(__overlay "$overlay_name" status)
    [ "$overlay_status" = healthy ] && break
    [ "$overlay_status" = starting ] || break
    sleep 1
  done
  if [ "$(__overlay "$overlay_name" status)" = healthy ]; then
    if [ "$overlay_name" = tor ]; then
      echo "$(__overlay tor hostname)" | grep -Eq -- '^[a-z2-7]{56}\.onion$' || __fail "Tor hostname format"
      [ "$(__overlay tor running)" = true ] || __fail "Tor running state"
      [ -s /runtime/data/tor/site/hostname ] || __fail "Tor hostname persistence"
      for directory in /runtime/config/tor /runtime/data/tor /runtime/data/tor/site; do
        [ "$(stat -c %a "$directory" 2>/dev/null)" = 700 ] || __fail "Tor directory permissions"
      done
    else
      echo "$(__overlay i2p hostname)" | grep -Eq -- '^[a-z2-7]{52}\.b32\.i2p$' || __fail "I2P hostname format"
      [ "$(__overlay i2p provider)" = i2pd ] || __fail "I2P provider"
      [ "$(__overlay i2p running)" = true ] || __fail "I2P running state"
      find /runtime/data/i2p/site -type f -size +0 | grep . >/dev/null || __fail "I2P destination-key persistence"
    fi
    [ "$(__health_json | jq -r ".checks.$overlay_name")" = ok ] || __fail "$overlay_name health check"
  elif [ "${REQUIRE_OVERLAY:-0}" = 1 ]; then
    __fail "$overlay_name did not become healthy within ${wait}s"
  else
    echo "SKIP: $overlay_name did not bootstrap within ${wait}s (network unavailable)" >&2
    case "$(__overlay "$overlay_name" status)" in
      starting) [ "$(__health_json | jq -r ".checks.$overlay_name")" = ok ] || __fail "$overlay_name starting health mapping" ;;
      unavailable) [ "$(__health_json | jq -r ".checks.$overlay_name")" = degraded ] || __fail "$overlay_name unavailable health mapping" ;;
      *) __fail "$overlay_name status did not describe a pending network" ;;
    esac
  fi
done
if __health_json | grep -E -- '/(etc|var|home|config|data)/' >/dev/null; then
  __fail "health response leaks a filesystem path"
fi

kill "$server_pid" 2>/dev/null || true
wait "$server_pid" 2>/dev/null || true
trap - EXIT INT TERM
[ "$FAILURES" -eq 0 ] || { echo "$FAILURES check(s) failed" >&2; exit 1; }
echo "All Docker binary smoke checks passed"
CONTAINER_SCRIPT
