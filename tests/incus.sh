#!/usr/bin/env bash
# shellcheck shell=bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  202612260041-git
# @@Author           :  Jason Hempstead
# @@Contact          :  git-admin@casjaysdev.pro
# @@License          :  WTFPL
# @@ReadME           :  README.md
# @@Copyright        :  Copyright: (c) 2026 Jason Hempstead, Casjays Developments
# @@Created          :  Monday, November 23, 2026 18:24 EST
# @@File             :  incus.sh
# @@Description      :  Exercise the application and native services in disposable Incus containers.
# @@Changelog        :  Add full systemd and OpenRC integration coverage.
# @@TODO             :  None
# @@Other            :  Incus is required; containers are deleted by exact instance name.
# @@Resource         :  AI.md PART 28
# @@Terminal App     :  yes
# @@sudo/root        :  no
# @@Template         :  shell/bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
# shellcheck disable=SC1001,SC1003,SC2001,SC2003,SC2016,SC2031,SC2090,SC2115,SC2120,SC2155,SC2199,SC2229,SC2317,SC2329
# - - - - - - - - - - - - - - - - - - - - - - - - -
APPNAME="${0##*/}"
VERSION="202612260041-git"
RUN_USER="${USER:-$(id -un)}"
SET_UID="${UID:-$(id -u)}"
SCRIPT_SRC_DIR="${BASH_SOURCE[0]%/*}"
if [ "$SCRIPT_SRC_DIR" = "${BASH_SOURCE[0]}" ]; then SCRIPT_SRC_DIR="."; fi
SCRIPT_SRC_DIR="$(cd "$SCRIPT_SRC_DIR" && pwd)"

set -eo pipefail

PROJECT_DIR=$(cd "$SCRIPT_SRC_DIR/.." && pwd)
cd "$PROJECT_DIR"
printf '%s %s: Incus test run for uid %s as %s\n' "$APPNAME" "$VERSION" "$SET_UID" "$RUN_USER"

# Check if incus is available
if ! command -v incus &>/dev/null; then
  echo "ERROR: incus not found. Install incus or use tests/docker.sh" >&2
  exit 69
fi

# Usage: tests/incus.sh [systemd|openrc|all]   (default: all)
# systemd runs in a Debian container, openrc in an Alpine container; each gets the full test run
MODE="${1:-all}"
case "$MODE" in
  systemd | openrc) MODES="$MODE" ;;
  all) MODES="systemd openrc" ;;
  *)
    echo "Usage: $0 [systemd|openrc|all]" >&2
    exit 2
    ;;
esac

# Detect project info
REMOTE_URL=$(git config --get remote.origin.url 2>/dev/null || true)
if [ -n "$REMOTE_URL" ]; then
  case "$REMOTE_URL" in
    *://*) ;;
    *:*) REMOTE_URL="${REMOTE_URL#*:}" ;;
  esac
  REMOTE_PATH="${REMOTE_URL%.git}"
  PROJECT_NAME="${REMOTE_PATH##*/}"
  PROJECT_ORG="${REMOTE_PATH%/*}"
  PROJECT_ORG="${PROJECT_ORG##*/}"
else
  PROJECT_NAME="${PWD##*/}"
  PROJECT_ORG="${PWD%/*}"
  PROJECT_ORG="${PROJECT_ORG##*/}"
fi
INTERNAL_NAME="${INTERNAL_NAME:-$PROJECT_NAME}"
INTERNAL_ORG="${INTERNAL_ORG:-$PROJECT_ORG}"
CONTAINERS=()
BUILD_CONTAINER="${PROJECT_NAME}-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
TMP_ROOT=${TMP_ROOT:-${TMPDIR:-$HOME/.local/tmp}}
PROJECT_TMP_DIR=${PROJECT_TMP_DIR:-$TMP_ROOT/$PROJECT_ORG/$INTERNAL_NAME}
BIN_DIR="$PROJECT_TMP_DIR/go/bin"
mkdir -p "$BIN_DIR" "$PROJECT_TMP_DIR/runs"

# Incus images, one per init system: systemd uses the latest Debian stable, OpenRC uses the
# latest stable Alpine release (update both when new stable releases ship)
INCUS_IMAGE_SYSTEMD="images:debian/trixie"
INCUS_IMAGE_OPENRC="images:alpine/3.24"

# Resource caps for every instance (the counterparts of DOCKER_CPUS and DOCKER_MEM); override from the environment
INCUS_CPUS="${INCUS_CPUS:-2}"
INCUS_MEM="${INCUS_MEM:-4GiB}"
INCUS_CPU_PRIORITY="${INCUS_CPU_PRIORITY:-2}"

# Ceilings in seconds: one quick exec step, a package install, and the whole remote test run; override from the environment
INCUS_OP_TIMEOUT="${INCUS_OP_TIMEOUT:-60}"
INCUS_INSTALL_TIMEOUT="${INCUS_INSTALL_TIMEOUT:-900}"
INCUS_RUN_TIMEOUT="${INCUS_RUN_TIMEOUT:-3600}"
DOCKER_TIMEOUT="${DOCKER_TIMEOUT:-3600}"

__cleanup() {
  local c leftovers
  if docker container inspect "$BUILD_CONTAINER" >/dev/null 2>&1; then
    timeout -k 5 30 docker stop --time 10 "$BUILD_CONTAINER" >/dev/null 2>&1 || true
    timeout -k 5 30 docker rm -v "$BUILD_CONTAINER" >/dev/null 2>&1 || true
  fi
  for c in "${CONTAINERS[@]}"; do timeout "$INCUS_OP_TIMEOUT" incus delete "$c" --force 2>/dev/null || true; done
  for c in "${CONTAINERS[@]}"; do
    leftovers=$(timeout "$INCUS_OP_TIMEOUT" incus list "^${c}$" -c n --format csv) || {
      echo "ERROR: could not verify Incus cleanup for '$c'" >&2
      return 1
    }
    if [ -n "$leftovers" ]; then
      echo "ERROR: Incus instance remains after cleanup: $c" >&2
      return 1
    fi
  done
}
trap __cleanup EXIT INT TERM

# Build host-platform debug binaries directly in the toolchain container.
GO_CACHE=${GO_CACHE:-$PROJECT_TMP_DIR/go/mod}
GO_BUILD=${GO_BUILD:-$PROJECT_TMP_DIR/go/build}
mkdir -p "$GO_CACHE" "$GO_BUILD"
BIN_TARGET="/out/$PROJECT_NAME"
timeout -k 30 "$DOCKER_TIMEOUT" docker run --rm --no-healthcheck --name "$BUILD_CONTAINER" \
  --memory=4g --cpus=2 --cpu-shares=256 \
  -v "$PROJECT_DIR:/app" \
  -v "$BIN_DIR:/out" \
  -v "$GO_CACHE:/usr/local/share/go/pkg/mod" \
  -v "$GO_BUILD:/usr/local/share/go/cache" \
  -w /app -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache \
  -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false -e BIN_TARGET="$BIN_TARGET" \
  casjaysdev/go:latest sh -c 'go build -buildvcs=false -gcflags "all=-N -l" -o "$BIN_TARGET" ./src \
    && if [ -d src/client ]; then go build -buildvcs=false -gcflags "all=-N -l" -o "${BIN_TARGET}-cli" ./src/client; fi'

REMOTE_LIB=$(
  cat <<'REMOTE_LIB_EOF'
INTERNAL_NAME="${INTERNAL_NAME:-$PROJECT_NAME}"
INTERNAL_ORG="${INTERNAL_ORG:-$PROJECT_ORG}"
FAILURES=0
__fail() { echo "✗ FAILED: $*" >&2; FAILURES=$((FAILURES + 1)); }
__pass() { echo "✓ $*"; }
__check() { local d="$1"; shift; if "$@" >/dev/null 2>&1; then __pass "$d"; else __fail "$d"; fi; }
__check_not() { local d="$1"; shift; if "$@" >/dev/null 2>&1; then __fail "$d"; else __pass "$d"; fi; }
__wait_for() { local n="$1" i; shift; for i in $(seq 1 "$n"); do "$@" >/dev/null 2>&1 && return 0; sleep 1; done; return 1; }

# A native service listens on the port the server saved in server.yml (a random 64xxx port; 80 is only the container default), so read it there
CONFIG_FILE="/etc/${INTERNAL_ORG}/${INTERNAL_NAME}/server.yml"
CONF_ROOT="/etc/${INTERNAL_ORG}/${INTERNAL_NAME}"
DATA_ROOT="/var/lib/${INTERNAL_ORG}/${INTERNAL_NAME}"
# server.port is read inside the server: section at ANY indentation; a dual port such as "8090,8443" yields its first number
__port() {
    awk '
        /^server:/ {s=1; next}
        /^[^[:space:]#]/ {s=0}
        s && /^[[:space:]]+port:/ {v=$2; gsub(/[^0-9,]/, "", v); sub(/,.*/, "", v); print v; exit}
    ' "$CONFIG_FILE" 2>/dev/null
}
__api() { echo "http://localhost:$(__port)/api/v1/server/healthz"; }
__base() { echo "http://localhost:$(__port)"; }
# The health helper asks for JSON: without an Accept header a curl client gets plain text and every jq check below would fail
__healthz() { curl -q -LSsf --max-time 10 -H 'Accept: application/json' "$(__api)"; }
__healthz_raw() { curl -q -LSs --max-time 10 -H 'Accept: application/json' "$(__api)"; }
__healthz_up() { __healthz | jq -e '.status' >/dev/null; }
__overlay() { __healthz | jq -r ".features.$1.$2"; }
__health_diagnostic() {
    __healthz_raw | jq -c '{
        status,
        maintenance: .maintenance.reason,
        checks: {database: .checks.database, disk: .checks.disk, cache: .checks.cache, scheduler: .checks.scheduler},
        i2p: {status: .features.i2p.status, state: .features.i2p.state}
    }' >&2 || true
}
__http_status() {
    local output="$1" expected="$2" description="$3"
    shift 3
    local status
    status=$(curl -q -LSs --max-time 15 -o "$output" -w '%{http_code}' "$@") || status=000
    if [ "$status" = "$expected" ]; then __pass "$description"; else __fail "$description returned HTTP $status, expected $expected"; fi
}
__api_get() { curl -q -LSsf --max-time 15 -H 'Accept: application/json' "$(__base)/api/v1/$1"; }
__page_html() { curl -q -LSsf --max-time 15 -H 'Accept: text/html' "$(__base)/$1"; }
__page_text() { curl -q -LSsf --max-time 15 -H 'Accept: text/plain' "$(__base)/$1"; }
PROJECT_TMP_DIR="${PROJECT_TMP_DIR:-${TMPDIR:-$HOME/.local/tmp}/${INTERNAL_ORG}/${INTERNAL_NAME}}"
mkdir -p "$PROJECT_TMP_DIR/runs"
TEST_TMP=$(mktemp -d "$PROJECT_TMP_DIR/runs/incus-XXXXXX")
HIDDEN_BIN_PATHS=()
__hide_binaries() {
    local path backup backup_dir
    for path in "$@"; do
        if [ -e "$path" ] || [ -L "$path" ]; then
            backup="$TEST_TMP/hidden$path"
            backup_dir="${backup%/*}"
            mkdir -p "$backup_dir"
            mv "$path" "$backup"
            HIDDEN_BIN_PATHS+=("$path")
        fi
    done
}
__restore_binaries() {
    local i path backup path_dir
    for ((i=${#HIDDEN_BIN_PATHS[@]}-1; i>=0; i--)); do
        path="${HIDDEN_BIN_PATHS[$i]}"
        backup="$TEST_TMP/hidden$path"
        path_dir="${path%/*}"
        mkdir -p "$path_dir"
        mv "$backup" "$path"
    done
    HIDDEN_BIN_PATHS=()
}
__cleanup_remote_test() {
    __restore_binaries
    rm -r -- "$TEST_TMP"
}
trap __cleanup_remote_test EXIT INT TERM

# One set of service helpers per init system; the test steps are identical for both
if [ "$INIT_MODE" = "systemd" ]; then
    UNIT_FILE="/etc/systemd/system/${INTERNAL_NAME}.service"
    __svc_active()  { systemctl is-active --quiet "$INTERNAL_NAME"; }
    __svc_enabled() { systemctl is-enabled --quiet "$INTERNAL_NAME"; }
    __svc_pid()     { systemctl show -p MainPID --value "$INTERNAL_NAME"; }
else
    UNIT_FILE="/etc/init.d/${INTERNAL_NAME}"
    __svc_active()  { rc-service "$INTERNAL_NAME" status 2>&1 | grep -q -- started; }
    __svc_enabled() { rc-update show default | grep -qw -- "$INTERNAL_NAME"; }
    __svc_pid()     { cat "/var/run/${INTERNAL_ORG}/${INTERNAL_NAME}/${INTERNAL_NAME}.pid"; }
fi
__svc_stopped() { ! __svc_active; }
REMOTE_LIB_EOF
)

REMOTE_MAIN=$(
  cat <<'REMOTE_MAIN_EOF'
echo "=== [$INIT_MODE] Init system identity ==="
if [ "$INIT_MODE" = "systemd" ]; then
    __check "PID 1 is systemd" test "$(cat /proc/1/comm)" = "systemd"
else
    __check "OpenRC is running" test -d /run/openrc
    __check "no systemd in this container" test ! -d /run/systemd/system
fi

echo "=== Version Check ==="
${PROJECT_NAME} --version

echo "=== Help Check ==="
${PROJECT_NAME} --help

echo "=== Binary Info ==="
ls -lh /usr/local/bin/${PROJECT_NAME}
file /usr/local/bin/${PROJECT_NAME}

echo "=== Seed test dataset ==="
install -D -m 0644 "/tmp/${PROJECT_NAME}-incus-jokes.json" "/var/lib/${INTERNAL_ORG}/${INTERNAL_NAME}/jokes.json"
rm -f "/tmp/${PROJECT_NAME}-incus-jokes.json"

echo "=== [$INIT_MODE] Service install (--service --install also enables and starts) ==="
${PROJECT_NAME} --service --install
__check "service file installed at ${UNIT_FILE}" test -f "$UNIT_FILE"
if [ "$INIT_MODE" = "openrc" ]; then
    __check "init script starts with #!/sbin/openrc-run" sh -c "head -1 '$UNIT_FILE' | grep -- '^#!/sbin/openrc-run' >/dev/null"
    __check "init script is executable" test -x "$UNIT_FILE"
    __check_not "init script is not a SysV script" grep -q -- 'BEGIN INIT INFO' "$UNIT_FILE"
    __check "OpenRC service HOME matches data directory" grep -Fxq "export HOME=\"/var/lib/${INTERNAL_ORG}/${INTERNAL_NAME}\"" "$UNIT_FILE"
else
    __check "systemd service HOME matches data directory" grep -Fxq "Environment=\"HOME=/var/lib/${INTERNAL_ORG}/${INTERNAL_NAME}\"" "$UNIT_FILE"
fi
__check "service enabled at boot" __svc_enabled
__check "service active after install" __wait_for 30 __svc_active
__check "health endpoint answers after install" __wait_for 60 __healthz_up
__check "service account exists" getent passwd "$INTERNAL_NAME"
__check "server runs as the service account after the privilege drop" test "$(stat -c %U /proc/$(__svc_pid))" = "$INTERNAL_NAME"
service_home="$(tr '\000' '\n' < "/proc/$(__svc_pid)/environ" | sed -n 's/^HOME=//p')"
__check "service HOME remains the data directory after the privilege drop" test "$service_home" = "/var/lib/${INTERNAL_ORG}/${INTERNAL_NAME}"

echo "=== Enable debug-only operator route for authentication coverage ==="
mkdir -p "${CONF_ROOT}/server.d"
cat > "${CONF_ROOT}/server.d/50-test-debug.yml" <<'TEST_DEBUG_CONFIG_EOF'
server:
  mode: debug
  maintenance:
    cleanup:
      disk_threshold: 100
  rate_limit:
    read:
      requests: 100000
      window: 60
    write:
      requests: 100000
      window: 60
    health:
      requests: 100000
      window: 60
    strict:
      requests: 100000
      window: 900
    auth_failures:
      requests: 100000
      window: 900
    global_burst: 100000
TEST_DEBUG_CONFIG_EOF
chown "${INTERNAL_NAME}:${INTERNAL_NAME}" "${CONF_ROOT}/server.d" "${CONF_ROOT}/server.d/50-test-debug.yml"
chmod 0700 "${CONF_ROOT}/server.d"
chmod 0600 "${CONF_ROOT}/server.d/50-test-debug.yml"
if [ "$INIT_MODE" = "systemd" ]; then
    systemctl set-environment DEBUG=1
else
    printf '\nexport DEBUG=1\n' >> "$UNIT_FILE"
fi
${PROJECT_NAME} --service restart
__check "debug service active" __wait_for 30 __svc_active
__check "debug health endpoint answers" __wait_for 60 __healthz_up

echo "=== [$INIT_MODE] Service restart ==="
OLD_PID=$(__svc_pid)
${PROJECT_NAME} --service restart
__check "service active after restart" __wait_for 30 __svc_active
__check "health endpoint answers after restart" __wait_for 60 __healthz_up
__check "restart replaced the process" test "$(__svc_pid)" != "$OLD_PID"

echo "=== [$INIT_MODE] Service stop and start ==="
${PROJECT_NAME} --service stop
__check "service stopped" __wait_for 30 __svc_stopped
__check_not "health endpoint is down while stopped" curl -q -LSsf --max-time 3 "$(__api)"
${PROJECT_NAME} --service start
__check "service active after start" __wait_for 30 __svc_active
__check "health endpoint answers after start" __wait_for 60 __healthz_up

echo "=== API Endpoint Tests ==="
__check "versioned API root" __api_get ""
__check "unversioned API health alias" curl -q -LSsf --max-time 15 -H 'Accept: application/json' "$(__base)/api/healthz"
__check "unversioned API Swagger alias" curl -q -LSsf --max-time 15 -H 'Accept: application/json' "$(__base)/api/swagger"
__check "versioned health API JSON" __api_get server/healthz
__check "versioned health API text extension" sh -c "curl -q -LSsf --max-time 15 '$(__base)/api/v1/server/healthz.txt' | grep -q -- '^status: '"
__check "versioned health API text negotiation" sh -c "curl -q -LSsf --max-time 15 -H 'Accept: text/plain' '$(__api)' | grep -q -- '^status: '"
__check "OpenAPI JSON API" __api_get server/swagger
__check "GraphQL JSON API" curl -q -LSsf --max-time 15 -H 'Accept: application/json' \
    -H 'Content-Type: application/json' -d '{"query":"{ categories }"}' "$(__base)/api/v1/server/graphql"
__check "GraphQL compatibility alias" curl -q -LSsf --max-time 15 -H 'Accept: application/json' \
    -H 'Content-Type: application/json' -d '{"query":"{ categories }"}' "$(__base)/api/graphql"
__check "random joke API JSON" __api_get jokes/random
__check "random joke API text negotiation" curl -q -LSsf --max-time 15 -H 'Accept: text/plain' "$(__base)/api/v1/jokes/random"
__check "random joke API text extension" curl -q -LSsf --max-time 15 "$(__base)/api/v1/jokes/random.txt"
__check "multiple random jokes API" __api_get jokes/random/3
__check "joke search API" __api_get 'jokes/search?q=joke'
__check "category list API" __api_get jokes/categories
__check "joke count API" __api_get jokes/count
__check "joke list API" __api_get 'jokes/all?limit=1'

CATEGORY=$(__api_get jokes/categories | jq -r '.value[0].category // empty')
if [ -n "$CATEGORY" ]; then
    CATEGORY_PATH=$(jq -rn --arg value "$CATEGORY" '$value|@uri')
    __check "category joke API" __api_get "jokes/categories/$CATEGORY_PATH"
    __check "category page SSR HTML" __page_html "categories/$CATEGORY_PATH"
    __check "category page text negotiation" __page_text "categories/$CATEGORY_PATH"
fi
JOKE_ID=$(__api_get 'jokes/all?limit=1' | jq -r '.value.jokes[0].id // empty')
if [ -n "$JOKE_ID" ]; then
    __check "joke by ID API" __api_get "jokes/$JOKE_ID"
fi

__check "home page SSR HTML" __page_html ""
__check "home page text negotiation" __page_text ""
__check "browse page SSR HTML" __page_html browse
__check "browse page text negotiation" __page_text browse
__check "search page SSR HTML" __page_html 'search?q=joke'
__check "search page text negotiation" __page_text 'search?q=joke'
__check "random page SSR HTML" __page_html random
__check "random page text negotiation" __page_text random
__check "category directory SSR HTML" __page_html categories
__check "category directory text negotiation" __page_text categories
for page in \
    server/about server/help server/healthz server/privacy server/terms server/dpo server/contact \
    server/security server/security/policy server/security/thanks server/help/mcp server/preferences \
    server/preferences/sync server/docs/swagger server/docs/graphql; do
    __check "$page SSR HTML" __page_html "$page"
    __check "$page text negotiation" __page_text "$page"
done
__check "owner token management SSR page" __page_html server/preferences/tokens
for page in about help contact help/mcp privacy terms dpo security security/policy security/thanks; do
    __check "server/$page API mirror" __api_get "server/$page"
done
__check "preferences API mirror" __api_get server/preferences
__check "preferences sync API mirror" __api_get server/preferences/sync
__check "preferences sync import API route" __api_get server/preferences/sync/import
__check "robots.txt" curl -q -LSsf --max-time 15 "$(__base)/robots.txt"
__check "sitemap.xml" curl -q -LSsf --max-time 15 "$(__base)/sitemap.xml"
__check "well-known security.txt" curl -q -LSsf --max-time 15 "$(__base)/.well-known/security.txt"
__check "well-known llms.txt" curl -q -LSsf --max-time 15 "$(__base)/.well-known/llms.txt"
__check "API autodiscover" curl -q -LSsf --max-time 15 -H 'Accept: application/json' "$(__base)/api/autodiscover"
__check "manifest.json" curl -q -LSsf --max-time 15 "$(__base)/manifest.json"
__check "service worker" curl -q -LSsf --max-time 15 "$(__base)/sw.js"
__check "server root redirects" sh -c "curl -q -LSs --max-redirs 0 -o /dev/null -w '%{http_code}' --max-time 10 '$(__base)/server' 2>/dev/null | grep -q -- '^301$'"

echo "=== Owner-token and MCP access ==="
TOKEN_STATUS=$(curl -q -LSs --max-time 15 -o "$TEST_TMP/owner-token.json" -w '%{http_code}' -X POST \
    -H 'Accept: application/json' "$(__base)/api/v1/server/preferences/tokens/primary")
__check "anonymous primary owner-token issue returns 201" test "$TOKEN_STATUS" = 201
OWNER_TOKEN=$(jq -r '.data.owner_token // empty' "$TEST_TMP/owner-token.json")
case "$OWNER_TOKEN" in
    own_*) __pass "primary token has the owner prefix" ;;
    *)
        __fail "primary token has the owner prefix"
        printf 'Primary-token response diagnostics: bytes=%s type=%s prefix_hex=%s\n' \
            "$(wc -c < "$TEST_TMP/owner-token.json")" \
            "$(file -b "$TEST_TMP/owner-token.json")" \
            "$(od -An -tx1 -N16 "$TEST_TMP/owner-token.json" | tr -d ' \n')" >&2
        ;;
esac
umask 077
printf 'header = "Authorization: Bearer %s"\n' "$OWNER_TOKEN" > "$TEST_TMP/curl-auth.conf"
OPERATOR_TOKEN=$(awk '
    /^server:/ {inside=1; next}
    /^[^[:space:]#]/ {inside=0}
    inside && /^[[:space:]]+operator_token:/ {sub(/^[[:space:]]+operator_token:[[:space:]]*/, ""); gsub(/"/, ""); print; exit}
' "${CONF_ROOT}/secrets.yml")
if [ -z "$OPERATOR_TOKEN" ]; then __fail "server.operator_token was not present in secrets.yml"; fi
printf 'header = "Authorization: Bearer %s"\n' "$OPERATOR_TOKEN" > "$TEST_TMP/operator-auth.conf"
__http_status "$TEST_TMP/operator-no-token.json" 401 "operator route rejects missing token" "$(__base)/debug/components"
__http_status "$TEST_TMP/operator-wrong-token.json" 401 "operator route rejects wrong token" -H 'Authorization: Bearer wrong' "$(__base)/debug/components"
__http_status "$TEST_TMP/operator-owner-token.json" 403 "operator route rejects owner token with 403" --config "$TEST_TMP/curl-auth.conf" "$(__base)/debug/components"
__http_status "$TEST_TMP/operator-valid-token.json" 200 "operator route accepts server.operator_token" --config "$TEST_TMP/operator-auth.conf" "$(__base)/debug/components"
__http_status "$TEST_TMP/operator-query-token.json" 401 "operator route ignores query-string token" "$(__base)/debug/components?token=${OPERATOR_TOKEN}"
OWNER_TOKENS=$(curl -q -LSsf --max-time 15 --config "$TEST_TMP/curl-auth.conf" -H 'Accept: application/json' "$(__base)/api/v1/server/preferences/tokens")
__check "owner token management API mirror" test "$(printf '%s' "$OWNER_TOKENS" | jq -r '.data.primary.kind // empty')" = primary
__check "owner token mirror reports linked-token limit" test "$(printf '%s' "$OWNER_TOKENS" | jq -r '.data.max_linked // 0')" = 25
TOKEN_STATUS=$(curl -q -LSs --max-time 15 -o "$TEST_TMP/owner-token-conflict.json" -w '%{http_code}' \
    -X POST --config "$TEST_TMP/curl-auth.conf" "$(__base)/api/v1/server/preferences/tokens/primary")
__check "valid owner cannot issue a second primary token" test "$TOKEN_STATUS" = 409
TOKEN_STATUS=$(curl -q -LSs --max-time 15 -o "$TEST_TMP/auth-check-anonymous.json" -w '%{http_code}' "$(__base)/api/v1/server/auth/check")
__check "anonymous token check returns 401" test "$TOKEN_STATUS" = 401
OWNER_KIND=$(curl -q -LSsf --max-time 15 --config "$TEST_TMP/curl-auth.conf" -H 'Accept: application/json' "$(__base)/api/v1/server/auth/check" | jq -r '.data.kind // empty')
__check "valid primary token check returns owner kind" test "$OWNER_KIND" = owner
printf '{"name":"incus-smoke-cli","scope":"read","expires":"never"}\n' > "$TEST_TMP/linked-token-request.json"
TOKEN_STATUS=$(curl -q -LSs --max-time 15 -o "$TEST_TMP/linked-token.json" -w '%{http_code}' \
    -X POST -H 'Accept: application/json' -H 'Content-Type: application/json' \
    --config "$TEST_TMP/curl-auth.conf" --data-binary "@$TEST_TMP/linked-token-request.json" \
    "$(__base)/api/v1/server/preferences/tokens") || TOKEN_STATUS=000
__check "linked CLI token creation returns 201" test "$TOKEN_STATUS" = 201
LINKED_TOKEN=$(jq -r '.data.linked_token // empty' "$TEST_TMP/linked-token.json")
case "$LINKED_TOKEN" in
    own_*) __pass "linked token has the owner prefix" ;;
    *) __fail "linked token has the owner prefix" ;;
esac
printf '%s\n' "$LINKED_TOKEN" > "$TEST_TMP/linked-token"
chmod 0600 "$TEST_TMP/linked-token"
TOKEN_STATUS=$(curl -q -LSs --max-time 15 -o "$TEST_TMP/mcp-anonymous.json" -w '%{http_code}' \
    -X POST -H 'MCP-Protocol-Version: 2026-07-28' -H 'Mcp-Method: tools/list' \
    -H 'Content-Type: application/json' \
    -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}' \
    "$(__base)/api/v1/server/mcp")
__check "MCP tools/list without token returns 401" test "$TOKEN_STATUS" = 401
__check "MCP tools/list accepts owner Bearer token" curl -q -LSsf --max-time 15 \
    --config "$TEST_TMP/curl-auth.conf" -H 'MCP-Protocol-Version: 2026-07-28' \
    -H 'Mcp-Method: tools/list' -H 'Content-Type: application/json' -H 'Accept: application/json' \
    -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}' \
    "$(__base)/api/v1/server/mcp"

echo "=== Binary Rename Tests ==="
# Binaries show the ACTUAL name in --help/--version (not hardcoded)
cp "/usr/local/bin/${PROJECT_NAME}" "$TEST_TMP/renamed-server"
chmod +x "$TEST_TMP/renamed-server"
if "$TEST_TMP/renamed-server" --help 2>&1 | grep -q -- 'renamed-server'; then
    __pass "Server binary rename works (--help shows actual name)"
else
    __fail "Server --help does not show renamed binary name"
fi

echo "=== Client Tests (if exists) ==="
if [ -f /usr/local/bin/${PROJECT_NAME}-cli ]; then
    ${PROJECT_NAME}-cli --version || __fail "CLI --version"
    ${PROJECT_NAME}-cli --help || __fail "CLI --help"

    cp "/usr/local/bin/${PROJECT_NAME}-cli" "$TEST_TMP/renamed-cli"
    chmod +x "$TEST_TMP/renamed-cli"
    if "$TEST_TMP/renamed-cli" --help 2>&1 | grep -q -- 'renamed-cli'; then __pass "CLI binary rename works"; else __fail "CLI --help does not show renamed binary name"; fi

    echo '--- CLI Authenticated Full Functionality Tests ---'
    CLI_BASE="http://localhost:$(__port)"
    CLI_HEALTH=$(${PROJECT_NAME}-cli --server "$CLI_BASE" --token-file "$TEST_TMP/linked-token" health 2>"$TEST_TMP/cli-health.err") || {
        __fail "CLI health command"
        sed -n '1,3p' "$TEST_TMP/cli-health.err" >&2
    }
    case "$CLI_HEALTH" in *healthy*|*degraded*|*restart_required*) __pass "CLI health command output" ;; *) __fail "CLI health output was unexpected" ;; esac
    CLI_CATEGORIES=$(${PROJECT_NAME}-cli --server "$CLI_BASE" --token-file "$TEST_TMP/linked-token" categories 2>"$TEST_TMP/cli-categories.err") || {
        __fail "CLI categories command"
        sed -n '1,3p' "$TEST_TMP/cli-categories.err" >&2
    }
    if [ -z "$CLI_CATEGORIES" ]; then
        __fail "CLI categories returned no data"
    elif printf '%s' "$CLI_CATEGORIES" | grep -qi -- '<html'; then
        __fail "CLI categories returned browser HTML instead of formatted text"
    else
        __pass "CLI authenticated category read"
    fi
    if ${PROJECT_NAME}-cli --server "$CLI_BASE" --token-file "$TEST_TMP/linked-token" get \
        00000000-0000-4000-8000-000000000000 >"$TEST_TMP/cli-missing.out" 2>"$TEST_TMP/cli-missing.err"; then
        __fail "CLI unknown-joke failure unexpectedly succeeded"
    fi
    grep -qi -- 'not found\|no joke' "$TEST_TMP/cli-missing.err" && __pass "CLI unknown-resource failure is clear" || __fail "CLI unknown-resource failure was unclear"
else
    echo 'client not installed - skipping'
fi

echo "=== Agent Tests (if exists) ==="

echo "=== [$INIT_MODE] Tor hidden service (tor is installed in this container) ==="
DATA_ROOT="/var/lib/${INTERNAL_ORG}/${INTERNAL_NAME}"
CONF_ROOT="/etc/${INTERNAL_ORG}/${INTERNAL_NAME}"
__check "tor binary is installed" command -v tor
__check "features.tor.enabled is true" test "$(__overlay tor enabled)" = "true"
case "$(__overlay tor status)" in
    disabled|starting|healthy|unavailable) __pass "features.tor.status is one of the four contract words" ;;
    *) __fail "features.tor.status is not one of the four contract words" ;;
esac
# Bootstrap needs outbound network. REQUIRE_OVERLAY=1 makes a missing network a failure instead of a SKIP.
for _ in $(seq 1 "${TOR_WAIT:-300}"); do [ "$(__overlay tor status)" = "healthy" ] && break; sleep 1; done
if [ "$(__overlay tor status)" = "healthy" ]; then
    if [[ "$(__overlay tor hostname)" =~ ^[a-z2-7]{56}\.onion$ ]]; then __pass "tor hostname is a v3 onion address"; else __fail "tor hostname is not a v3 onion address"; fi
    __check "features.tor.running is true" test "$(__overlay tor running)" = "true"
    __check "checks.tor is ok" test "$(__healthz | jq -r '.checks.tor')" = "ok"
    __check "onion hostname file persisted" test -s "${DATA_ROOT}/tor/site/hostname"
    for d in "${CONF_ROOT}/tor" "${DATA_ROOT}/tor" "${DATA_ROOT}/tor/site"; do
        __check "$d is mode 700" test "$(stat -c %a "$d")" = "700"
    done
elif [ "${REQUIRE_OVERLAY:-0}" = "1" ]; then
    __fail "Tor did not become healthy within ${TOR_WAIT:-300}s"
else
    echo "SKIP: Tor did not bootstrap within ${TOR_WAIT:-300}s (no outbound network?). The contract is still checked." >&2
    case "$(__overlay tor status)" in
        starting) __check "starting maps to checks.tor ok" test "$(__healthz | jq -r '.checks.tor')" = "ok" ;;
        unavailable) __check "unavailable maps to checks.tor degraded" test "$(__healthz | jq -r '.checks.tor')" = "degraded" ;;
        *) __fail "Tor is neither starting nor unavailable while not healthy" ;;
    esac
fi
if __healthz | grep -Eq -- '/(etc|var|home|config|data)/'; then __fail "health response leaks a filesystem path"; else __pass "health response carries no filesystem path"; fi

echo "=== [$INIT_MODE] Tor missing binary (must be disabled, never an error) ==="
__hide_binaries /usr/bin/tor /usr/sbin/tor /usr/local/bin/tor /opt/homebrew/bin/tor
${PROJECT_NAME} --service restart
__wait_for 60 __healthz_up
__check "enabled is false without the binary" test "$(__overlay tor enabled)" = "false"
__check "running is false" test "$(__overlay tor running)" = "false"
__check "status is disabled" test "$(__overlay tor status)" = "disabled"
__check "hostname is empty" test -z "$(__overlay tor hostname)"
__check "checks.tor is omitted" test "$(__healthz | jq '(.checks | has("tor"))')" = "false"
__restore_binaries
${PROJECT_NAME} --service restart
__wait_for 60 __healthz_up

echo "=== [$INIT_MODE] I2P (off by default in a system container, i2pd is installed) ==="
__check "i2pd binary is installed" command -v i2pd
__check "server.yml is 0600 after start" test "$(stat -c %a "${CONF_ROOT}/server.yml")" = "600"
__check "features.i2p.enabled is false by default in a system container" test "$(__overlay i2p enabled)" = "false"
__check "status is disabled by default" test "$(__overlay i2p status)" = "disabled"
__check "checks.i2p is omitted by default" test "$(__healthz | jq '(.checks | has("i2p"))')" = "false"

echo "=== [$INIT_MODE] I2P enabled by a drop-in (opt-in, i2pd is installed) ==="
mkdir -p "${CONF_ROOT}/server.d"
printf 'server:\n  i2p:\n    enabled: true\n' > "${CONF_ROOT}/server.d/50-i2p.yml"
chown "${INTERNAL_NAME}:${INTERNAL_NAME}" "${CONF_ROOT}/server.d" "${CONF_ROOT}/server.d/50-i2p.yml"
chmod 0700 "${CONF_ROOT}/server.d"
chmod 0600 "${CONF_ROOT}/server.d/50-i2p.yml"
${PROJECT_NAME} --service restart
__wait_for 60 __healthz_up
__check "features.i2p.enabled is true after opting in" test "$(__overlay i2p enabled)" = "true"
__check "features.i2p.provider is i2pd" test "$(__overlay i2p provider)" = "i2pd"
case "$(__overlay i2p status)" in
    starting|healthy|unavailable) __pass "features.i2p.status is a contract word for an enabled network" ;;
    *) __fail "features.i2p.status is not valid for an enabled network" ;;
esac
for _ in $(seq 1 "${I2P_WAIT:-600}"); do [ "$(__overlay i2p status)" = "healthy" ] && break; sleep 1; done
if [ "$(__overlay i2p status)" = "healthy" ]; then
    if [[ "$(__overlay i2p hostname)" =~ ^[a-z2-7]{52}\.b32\.i2p$ ]]; then __pass "i2p hostname is a .b32.i2p address"; else __fail "i2p hostname is not a .b32.i2p address"; fi
    __check "features.i2p.running is true" test "$(__overlay i2p running)" = "true"
    __check "checks.i2p is ok" test "$(__healthz | jq -r '.checks.i2p')" = "ok"
    __check "destination key persisted" sh -c "find '${DATA_ROOT}/i2p/site' -type f -size +0 | grep -- . >/dev/null"
elif [ "${REQUIRE_OVERLAY:-0}" = "1" ]; then
    __fail "I2P did not become healthy within ${I2P_WAIT:-600}s"
else
    echo "SKIP: I2P did not build tunnels within ${I2P_WAIT:-600}s (no outbound network?). The contract is still checked." >&2
    case "$(__overlay i2p status)" in
        starting) __check "starting maps to checks.i2p ok" test "$(__healthz | jq -r '.checks.i2p')" = "ok" ;;
        unavailable) __check "unavailable maps to checks.i2p degraded" test "$(__healthz | jq -r '.checks.i2p')" = "degraded" ;;
        *) __fail "I2P is neither starting nor unavailable while not healthy"; __health_diagnostic ;;
    esac
fi
if __healthz | grep -Eq -- '/(etc|var|home|config|data)/'; then __fail "health response leaks a filesystem path"; else __pass "health response carries no filesystem path"; fi

echo "=== [$INIT_MODE] I2P missing provider (enabled by the drop-in, no i2pd: disabled, never an error) ==="
__hide_binaries /usr/bin/i2pd /usr/sbin/i2pd /usr/local/bin/i2pd
${PROJECT_NAME} --service restart
__wait_for 60 __healthz_up
__check "enabled is false without a provider" test "$(__overlay i2p enabled)" = "false"
__check "status is disabled" test "$(__overlay i2p status)" = "disabled"
__check "provider is none" test "$(__overlay i2p provider)" = "none"
__check "checks.i2p is omitted" test "$(__healthz | jq '(.checks | has("i2p"))')" = "false"
__restore_binaries
rm -f "${CONF_ROOT}/server.d/50-i2p.yml"
rm -f "${CONF_ROOT}/server.d/50-test-debug.yml"
${PROJECT_NAME} --service restart
__wait_for 60 __healthz_up

[ "$FAILURES" -eq 0 ] || { echo "$FAILURES check(s) failed" >&2; exit 1; }
echo "=== [$INIT_MODE] Main tests passed ==="
REMOTE_MAIN_EOF
)

REMOTE_AFTER=$(
  cat <<'REMOTE_AFTER_EOF'
echo "=== [$INIT_MODE] Boot persistence (container was restarted) ==="
__check "service still enabled after reboot" __svc_enabled
__check "service came back after reboot" __wait_for 120 __svc_active
__check "health endpoint answers after reboot" __wait_for 120 __healthz_up

echo "=== [$INIT_MODE] Service disable (keeps the service file) ==="
${PROJECT_NAME} --service --disable
__check_not "service not enabled after --disable" __svc_enabled
__check "service not active after --disable" __wait_for 30 __svc_stopped
__check "service file kept after --disable" test -f "$UNIT_FILE"

echo "=== [$INIT_MODE] Service re-install ==="
${PROJECT_NAME} --service --install
__check "service enabled again" __svc_enabled
__check "service active again" __wait_for 30 __svc_active
__check "health endpoint answers again" __wait_for 60 __healthz_up

echo "=== [$INIT_MODE] Service uninstall (confirmation prompt answered with y) ==="
if [ "$INIT_MODE" = "systemd" ]; then systemctl unset-environment DEBUG; fi
printf 'y\n' | ${PROJECT_NAME} --service --uninstall
__check_not "service file removed" test -e "$UNIT_FILE"
__check_not "service not enabled" __svc_enabled
__check "service not active" __wait_for 30 __svc_stopped
__check_not "data directory removed" test -d "/var/lib/${INTERNAL_ORG}/${INTERNAL_NAME}"

[ "$FAILURES" -eq 0 ] || { echo "$FAILURES check(s) failed" >&2; exit 1; }
echo "=== [$INIT_MODE] All tests passed ==="
REMOTE_AFTER_EOF
)

# Every exec step has a ceiling: iexec SECONDS CONTAINER COMMAND...
__iexec() {
  local secs="$1" container="$2"
  shift 2
  timeout "$secs" incus exec "$container" -- "$@"
}

# Run a script inside the container with the init mode and project names
# Every script fragment is its own argument: printf puts a newline after each one, because $(cat <<EOF) strips the trailing newline of a heredoc
__remote() {
  local container="$1" init="$2"
  shift 2
  printf '%s\n' "$@" | timeout "$INCUS_RUN_TIMEOUT" incus exec "$container" -- env INIT_MODE="$init" PROJECT_NAME="$PROJECT_NAME" PROJECT_ORG="$PROJECT_ORG" \
    INTERNAL_NAME="$INTERNAL_NAME" INTERNAL_ORG="$INTERNAL_ORG" REQUIRE_OVERLAY="${REQUIRE_OVERLAY:-0}" \
    TOR_WAIT="${TOR_WAIT:-300}" I2P_WAIT="${I2P_WAIT:-600}" bash -s
}

# Wait until the container accepts commands, its init system finished booting and the network is up
__wait_boot() {
  local container="$1" init="$2" state ready
  ready=0
  for _ in $(seq 1 60); do
    if __iexec "$INCUS_OP_TIMEOUT" "$container" true 2>/dev/null; then
      ready=1
      break
    fi
    sleep 1
  done
  [ "$ready" -eq 1 ] || {
    echo "ERROR: Incus container '$container' did not finish booting" >&2
    return 1
  }
  if [ "$init" = "systemd" ]; then
    # "degraded" is normal in a container; only "starting" means boot is unfinished
    ready=0
    for _ in $(seq 1 90); do
      state=$(__iexec "$INCUS_OP_TIMEOUT" "$container" systemctl is-system-running 2>/dev/null || true)
      if [ -n "$state" ] && [ "$state" != "starting" ]; then
        ready=1
        break
      fi
      sleep 1
    done
    [ "$ready" -eq 1 ] || {
      echo "ERROR: systemd did not finish booting in '$container'" >&2
      return 1
    }
  else
    ready=0
    for _ in $(seq 1 60); do
      if __iexec "$INCUS_OP_TIMEOUT" "$container" test -d /run/openrc 2>/dev/null; then
        ready=1
        break
      fi
      sleep 1
    done
    [ "$ready" -eq 1 ] || {
      echo "ERROR: OpenRC did not finish booting in '$container'" >&2
      return 1
    }
  fi
  ready=0
  for _ in $(seq 1 60); do
    if __iexec "$INCUS_OP_TIMEOUT" "$container" sh -c 'ip route | grep -- "^default" >/dev/null' 2>/dev/null; then
      ready=1
      break
    fi
    sleep 1
  done
  [ "$ready" -eq 1 ] || {
    echo "ERROR: network did not become ready in '$container'" >&2
    return 1
  }
}

__run_mode() {
  local init="$1" image container
  if [ "$init" = "systemd" ]; then image="$INCUS_IMAGE_SYSTEMD"; else image="$INCUS_IMAGE_OPENRC"; fi
  container="${PROJECT_NAME}-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"

  echo "=== [$init] Launching Incus container ($image) ==="
  if timeout "$INCUS_OP_TIMEOUT" incus info "$container" >/dev/null 2>&1; then
    echo "ERROR: refusing to use existing Incus instance '$container'" >&2
    return 73
  fi
  CONTAINERS+=("$container")
  timeout "$INCUS_INSTALL_TIMEOUT" incus launch "$image" "$container" -c limits.cpu="$INCUS_CPUS" -c limits.memory="$INCUS_MEM" -c limits.cpu.priority="$INCUS_CPU_PRIORITY"
  __wait_boot "$container" "$init"

  echo "=== [$init] Installing test tools, tor and i2pd ==="
  if [ "$init" = "systemd" ]; then
    __iexec "$INCUS_INSTALL_TIMEOUT" "$container" bash -c 'apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq curl jq file tor i2pd' >/dev/null
    # The distro tor/i2pd services are NOT what is tested: the server runs its own dedicated, isolated instances (PART 31)
    __iexec "$INCUS_OP_TIMEOUT" "$container" systemctl disable --now tor.service tor@default.service i2pd.service 2>/dev/null || true
  else
    __iexec "$INCUS_INSTALL_TIMEOUT" "$container" sh -c 'apk add --no-cache bash curl jq file tor i2pd tzdata ca-certificates' >/dev/null
    __iexec "$INCUS_OP_TIMEOUT" "$container" sh -c 'rc-service tor stop; rc-service i2pd stop; rc-update del tor; rc-update del i2pd' 2>/dev/null || true
  fi

  echo "=== [$init] Copying binaries to container ==="
  timeout "$INCUS_OP_TIMEOUT" incus file push "${BIN_DIR}/${PROJECT_NAME}" "$container/usr/local/bin/"
  __iexec "$INCUS_OP_TIMEOUT" "$container" chmod +x "/usr/local/bin/${PROJECT_NAME}"
  timeout "$INCUS_OP_TIMEOUT" incus file push "${PROJECT_DIR}/src/data/jokes.json" "$container/tmp/${PROJECT_NAME}-incus-jokes.json"
  if [ -f "${BIN_DIR}/${PROJECT_NAME}-cli" ]; then
    timeout "$INCUS_OP_TIMEOUT" incus file push "${BIN_DIR}/${PROJECT_NAME}-cli" "$container/usr/local/bin/"
    __iexec "$INCUS_OP_TIMEOUT" "$container" chmod +x "/usr/local/bin/${PROJECT_NAME}-cli"
  fi

  echo "=== [$init] Running tests in Incus ==="
  __remote "$container" "$init" "$REMOTE_LIB" "$REMOTE_MAIN"

  echo "=== [$init] Restarting the container (boot persistence) ==="
  timeout "$INCUS_OP_TIMEOUT" incus restart "$container"
  __wait_boot "$container" "$init"
  __remote "$container" "$init" "$REMOTE_LIB" "$REMOTE_AFTER"
}

# One container per init system, run one after the other (never in parallel)
__run_mode_list() {
  local init
  for init in $MODES; do
    __run_mode "$init"
  done
}
__run_mode_list

echo "Incus tests completed successfully ($MODES)"

# ex: ts=2 sw=2 et filetype=sh
