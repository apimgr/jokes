#!/usr/bin/env bash
# @@License          :  MIT
#===============================================================================
# macOS Installation Script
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
BINDIR="${BINDIR:-$PROJECT_TMP_DIR/go/bin}"
DATA_DIR="/Library/Application Support/$INTERNAL_ORG/$INTERNAL_NAME/data"
CONFIG_DIR="/Library/Application Support/$INTERNAL_ORG/$INTERNAL_NAME"
LOG_DIR="/Library/Logs/$INTERNAL_ORG/$INTERNAL_NAME"
PLIST_FILE="/Library/LaunchDaemons/io.github.$INTERNAL_ORG.$INTERNAL_NAME.plist"

# Find an unused UID/GID in macOS's safe 200-399 range.
find_unused_uid() {
  local uid
  local used_uids
  local used_gids
  used_uids="$(dscl . -list /Users UniqueID | awk '{print $2}')"
  used_gids="$(dscl . -list /Groups PrimaryGroupID | awk '{print $2}')"
  for ((uid = 399; uid >= 200; uid--)); do
    if ! grep -qx "$uid" <<<"$used_uids" && ! grep -qx "$uid" <<<"$used_gids"; then
      printf '%s\n' "$uid"
      return 0
    fi
  done
  printf 'ERROR: no unused macOS service UID/GID in 200-399\n' >&2
  return 1
}

# Create system user
create_user() {
  echo -e "${GREEN}→${NC} Creating system user..."

  USERNAME="$SERVICE_ACCOUNT_NAME"
  if dscl . -read "/Users/$USERNAME" >/dev/null 2>&1; then
    UID_GID="$(dscl . -read "/Users/$USERNAME" UniqueID | awk '{print $2}')"
    local gid shell
    gid="$(dscl . -read "/Users/$USERNAME" PrimaryGroupID | awk '{print $2}')"
    shell="$(dscl . -read "/Users/$USERNAME" UserShell | awk '{print $2}')"
    if [ "$UID_GID" -lt 1 ] || [ "$UID_GID" -gt 999 ] || [ "$gid" -lt 1 ] || [ "$gid" -gt 999 ] ||
      { [ "$shell" != /usr/bin/false ] && [ "$shell" != /bin/false ] && [ "$shell" != /sbin/nologin ] && [ "$shell" != /usr/sbin/nologin ]; }; then
      printf 'ERROR: existing account %s is not a safe service account\n' "$USERNAME" >&2
      exit 1
    fi
    SERVICE_GROUP_NAME="$(dscl . -search /Groups PrimaryGroupID "$gid" | awk 'NR == 1 {print $1}')"
    if [ -z "$SERVICE_GROUP_NAME" ]; then
      printf 'ERROR: existing service account has no primary group\n' >&2
      exit 1
    fi
    return
  fi

  UID_GID="$(find_unused_uid)"
  SERVICE_GROUP_NAME="$SERVICE_ACCOUNT_NAME"
  if dscl . -read "/Groups/$SERVICE_GROUP_NAME" >/dev/null 2>&1; then
    printf 'ERROR: service group already exists without its user\n' >&2
    exit 1
  fi
  sudo dscl . -create "/Groups/$SERVICE_GROUP_NAME"
  sudo dscl . -create "/Groups/$SERVICE_GROUP_NAME" PrimaryGroupID "$UID_GID"
  sudo dscl . -create "/Groups/$SERVICE_GROUP_NAME" Password "*"
  sudo dscl . -create "/Users/$USERNAME"
  sudo dscl . -create "/Users/$USERNAME" UserShell /usr/bin/false
  sudo dscl . -create "/Users/$USERNAME" UniqueID "$UID_GID"
  sudo dscl . -create "/Users/$USERNAME" PrimaryGroupID "$UID_GID"
  sudo dscl . -create "/Users/$USERNAME" RealName "$INTERNAL_NAME service account"
  sudo dscl . -create "/Users/$USERNAME" NFSHomeDirectory "$DATA_DIR"
  sudo dscl . -create "/Users/$USERNAME" Password "*"
  sudo dscl . -create "/Users/$USERNAME" IsHidden 1
}

# Create directories
create_directories() {
  echo -e "${GREEN}→${NC} Creating directories..."

  sudo mkdir -p "$INSTALL_DIR"
  sudo mkdir -p "$DATA_DIR"
  sudo mkdir -p "$CONFIG_DIR"
  sudo mkdir -p "$LOG_DIR"

  sudo chown -R "$USERNAME:$SERVICE_GROUP_NAME" "$DATA_DIR"
  sudo chown -R "$USERNAME:$SERVICE_GROUP_NAME" "$CONFIG_DIR"
  sudo chown -R "$USERNAME:$SERVICE_GROUP_NAME" "$LOG_DIR"
}

# Install binary
install_binary() {
  echo -e "${GREEN}→${NC} Installing binary..."

  ARCH="$(uname -m)"
  case "$ARCH" in
    x86_64) ARCH=amd64 ;;
    arm64 | aarch64) ARCH=arm64 ;;
    *)
      echo "Unsupported architecture: $ARCH" >&2
      exit 1
      ;;
  esac
  PLATFORM_BINARY="$BINDIR/$PROJECT_NAME-darwin-$ARCH"
  if [ -f "$BINDIR/$BINARY_NAME" ]; then
    sudo cp "$BINDIR/$BINARY_NAME" "$INSTALL_DIR/$BINARY_NAME"
  elif [ -f "$PLATFORM_BINARY" ]; then
    sudo cp "$PLATFORM_BINARY" "$INSTALL_DIR/$BINARY_NAME"
  elif [ -f "$PROJECT_ROOT/$BINARY_NAME" ]; then
    sudo cp "$PROJECT_ROOT/$BINARY_NAME" "$INSTALL_DIR/$BINARY_NAME"
  else
    echo "Error: Binary not found"
    exit 1
  fi

  sudo chmod +x "$INSTALL_DIR/$BINARY_NAME"
}

# Install data files
install_data() {
  echo -e "${GREEN}→${NC} Installing data files..."

  if [ -d "$PROJECT_ROOT/src/data" ]; then
    sudo cp -r "$PROJECT_ROOT"/src/data/* "$DATA_DIR"/
  fi

  sudo chown -R "$USERNAME:$SERVICE_GROUP_NAME" "$DATA_DIR"
}

# Create LaunchDaemon
create_service() {
  echo -e "${GREEN}→${NC} Creating LaunchDaemon..."

  sudo tee "$PLIST_FILE" >/dev/null <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>io.github.$INTERNAL_ORG.$INTERNAL_NAME</string>
    <key>ProgramArguments</key>
    <array>
        <string>$INSTALL_DIR/$BINARY_NAME</string>
    </array>
    <key>WorkingDirectory</key>
    <string>$DATA_DIR</string>
    <key>StandardOutPath</key>
    <string>$LOG_DIR/stdout.log</string>
    <key>StandardErrorPath</key>
    <string>$LOG_DIR/stderr.log</string>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
</dict>
</plist>
EOF

  sudo chown root:wheel "$PLIST_FILE"
  sudo chmod 644 "$PLIST_FILE"
  sudo launchctl load "$PLIST_FILE"
}

# Main installation
main() {
  echo "📦 Installing $APP_NAME for macOS..."

  create_user
  create_directories
  install_binary
  install_data
  create_service

  echo -e "${GREEN}✓${NC} Service installed and started"
  echo ""
  echo "Service commands:"
  echo "  Status:  sudo launchctl list | grep $SERVICE_NAME"
  echo "  Stop:    sudo launchctl unload $PLIST_FILE"
  echo "  Start:   sudo launchctl load $PLIST_FILE"
  echo "  Logs:    tail -f $LOG_DIR/stdout.log"
}

main "$@"
