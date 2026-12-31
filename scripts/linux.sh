#!/usr/bin/env bash
# @@License          :  MIT
#===============================================================================
# Linux Installation Script
#===============================================================================

set -eo pipefail

# Colors
GREEN='\033[0;32m'
NC='\033[0m'

SCRIPT_DIR="$(cd -- "${BASH_SOURCE[0]%/*}" && pwd)"
PROJECT_ROOT="$(cd -- "$SCRIPT_DIR/.." && pwd)"
source "$SCRIPT_DIR/project-vars.sh"
resolve_project_vars "$PROJECT_ROOT"
SERVICE_NAME="$INTERNAL_NAME"
SERVICE_ACCOUNT_NAME="$(tr '[:upper:]' '[:lower:]' <<<"$INTERNAL_NAME")"
INSTALL_DIR="/usr/local/bin"
DATA_DIR="/var/lib/$INTERNAL_ORG/$INTERNAL_NAME"
CONFIG_DIR="/etc/$INTERNAL_ORG/$INTERNAL_NAME"
LOG_DIR="/var/log/$INTERNAL_ORG/$INTERNAL_NAME"
SERVICE_FILE="/etc/systemd/system/$SERVICE_NAME.service"
BINDIR="${BINDIR:-$PROJECT_TMP_DIR/go/bin}"
OFFICIAL_SITE="${OFFICIAL_SITE:-}"
if [ -z "$OFFICIAL_SITE" ] && [ -r "$PROJECT_ROOT/site.txt" ]; then
  OFFICIAL_SITE="$(tr -d '\r\n' <"$PROJECT_ROOT/site.txt")"
fi
DOCS_URL="${DOCS_URL:-https://github.com/$PROJECT_ORG/$PROJECT_NAME/tree/main/docs}"

case "$(uname -s)" in
  Linux*) OS=linux ;;
  *)
    echo "Unsupported operating system: $(uname -s)" >&2
    exit 1
    ;;
esac
case "$(uname -m)" in
  x86_64) ARCH=amd64 ;;
  aarch64 | arm64) ARCH=arm64 ;;
  *)
    echo "Unsupported architecture: $(uname -m)" >&2
    exit 1
    ;;
esac

# Find unused UID/GID between 100-999
find_unused_uid() {
  local uid
  for ((uid = 899; uid >= 200; uid--)); do
    if ! service_uid_exists "$uid" && ! service_gid_exists "$uid"; then
      printf '%s\n' "$uid"
      return
    fi
  done
  printf 'ERROR: no unused service UID/GID in 200-899\n' >&2
  return 1
}

service_uid_exists() {
  if command -v getent >/dev/null 2>&1; then
    getent passwd "$1" >/dev/null
  else
    awk -F: -v id="$1" '$3 == id { found = 1 } END { exit !found }' /etc/passwd
  fi
}

service_gid_exists() {
  if command -v getent >/dev/null 2>&1; then
    getent group "$1" >/dev/null
  else
    awk -F: -v id="$1" '$3 == id { found = 1 } END { exit !found }' /etc/group
  fi
}

# Create system user
create_user() {
  echo -e "${GREEN}→${NC} Creating system user..."

  if id -u "$SERVICE_ACCOUNT_NAME" >/dev/null 2>&1; then
    local uid gid shell
    uid="$(id -u "$SERVICE_ACCOUNT_NAME")"
    gid="$(id -g "$SERVICE_ACCOUNT_NAME")"
    shell="$(getent passwd "$SERVICE_ACCOUNT_NAME" 2>/dev/null | cut -d: -f7)"
    if [ -z "$shell" ]; then
      shell="$(awk -F: -v name="$SERVICE_ACCOUNT_NAME" '$1 == name {print $7}' /etc/passwd)"
    fi
    if [ "$uid" -lt 1 ] || [ "$uid" -gt 999 ] || [ "$gid" -lt 1 ] || [ "$gid" -gt 999 ] ||
      { [ "$shell" != /sbin/nologin ] && [ "$shell" != /usr/sbin/nologin ] && [ "$shell" != /bin/false ] && [ "$shell" != /usr/bin/false ]; }; then
      printf 'ERROR: existing account %s is not a safe service account\n' "$SERVICE_ACCOUNT_NAME" >&2
      exit 1
    fi
    SERVICE_GROUP_NAME="$(id -gn "$SERVICE_ACCOUNT_NAME")"
  else
    UID_GID="$(find_unused_uid)"
    SERVICE_GROUP_NAME="$SERVICE_ACCOUNT_NAME"
    SERVICE_SHELL="$(command -v nologin || printf '%s' /bin/false)"
    if command -v groupadd >/dev/null 2>&1 && command -v useradd >/dev/null 2>&1; then
      groupadd --system --gid "$UID_GID" "$SERVICE_ACCOUNT_NAME"
      useradd --system --uid "$UID_GID" --gid "$SERVICE_ACCOUNT_NAME" --home-dir "$DATA_DIR" --shell "$SERVICE_SHELL" --comment "$INTERNAL_NAME service account" "$SERVICE_ACCOUNT_NAME"
    elif command -v addgroup >/dev/null 2>&1 && command -v adduser >/dev/null 2>&1; then
      addgroup -S -g "$UID_GID" "$SERVICE_ACCOUNT_NAME"
      adduser -S -D -H -u "$UID_GID" -G "$SERVICE_ACCOUNT_NAME" -h "$DATA_DIR" -s "$SERVICE_SHELL" -g "$INTERNAL_NAME service account" "$SERVICE_ACCOUNT_NAME"
    else
      printf 'ERROR: no supported system account tools found\n' >&2
      exit 69
    fi
  fi
}

# Create directories
create_directories() {
  echo -e "${GREEN}→${NC} Creating directories..."

  mkdir -p "$INSTALL_DIR"
  mkdir -p "$DATA_DIR"
  mkdir -p "$CONFIG_DIR"
  mkdir -p "$LOG_DIR"

  chown -R "$SERVICE_ACCOUNT_NAME:$SERVICE_GROUP_NAME" "$DATA_DIR"
  chown -R "$SERVICE_ACCOUNT_NAME:$SERVICE_GROUP_NAME" "$CONFIG_DIR"
  chown -R "$SERVICE_ACCOUNT_NAME:$SERVICE_GROUP_NAME" "$LOG_DIR"
}

# Install binary
install_binary() {
  echo -e "${GREEN}→${NC} Installing binary..."

  PLATFORM_BINARY="$BINDIR/$PROJECT_NAME-$OS-$ARCH"
  if [ -f "$BINDIR/$BINARY_NAME" ]; then
    cp "$BINDIR/$BINARY_NAME" "$INSTALL_DIR/$BINARY_NAME"
  elif [ -f "$PLATFORM_BINARY" ]; then
    cp "$PLATFORM_BINARY" "$INSTALL_DIR/$BINARY_NAME"
  elif [ -f "$PROJECT_ROOT/$BINARY_NAME" ]; then
    cp "$PROJECT_ROOT/$BINARY_NAME" "$INSTALL_DIR/$BINARY_NAME"
  else
    echo "Error: Binary not found"
    exit 1
  fi

  chmod +x "$INSTALL_DIR/$BINARY_NAME"
}

# Install data files
install_data() {
  echo -e "${GREEN}→${NC} Installing data files..."

  if [ -d "$PROJECT_ROOT/src/data" ]; then
    cp -r "$PROJECT_ROOT"/src/data/* "$DATA_DIR"/
  fi

  chown -R "$SERVICE_ACCOUNT_NAME:$SERVICE_GROUP_NAME" "$DATA_DIR"
}

# Create systemd service
create_service() {
  echo -e "${GREEN}→${NC} Creating systemd service..."

  cat >"$SERVICE_FILE" <<EOF
[Unit]
Description=$APP_NAME Service
After=network.target
Documentation=$DOCS_URL

[Service]
Type=simple
WorkingDirectory=$DATA_DIR
ExecStart=$INSTALL_DIR/$BINARY_NAME
Restart=on-failure
RestartSec=10
StandardOutput=journal
StandardError=journal
SyslogIdentifier=$BINARY_NAME

# Security
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=$DATA_DIR $CONFIG_DIR $LOG_DIR

[Install]
WantedBy=multi-user.target
EOF

  systemctl daemon-reload
  systemctl enable "$SERVICE_NAME"
  systemctl start "$SERVICE_NAME"
}

# Main installation
main() {
  echo "📦 Installing $APP_NAME for Linux..."

  create_user
  create_directories
  install_binary
  install_data
  create_service

  echo -e "${GREEN}✓${NC} Service installed and started"
  echo ""
  echo "Service commands:"
  echo "  Status:  sudo systemctl status $SERVICE_NAME"
  echo "  Stop:    sudo systemctl stop $SERVICE_NAME"
  echo "  Start:   sudo systemctl start $SERVICE_NAME"
  echo "  Restart: sudo systemctl restart $SERVICE_NAME"
  echo "  Logs:    sudo journalctl -u $SERVICE_NAME -f"
}

main "$@"
