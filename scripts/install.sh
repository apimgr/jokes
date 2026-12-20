#!/usr/bin/env bash
# @@License          :  MIT
#===============================================================================
# Installation Script (OS-agnostic)
# Supports: Linux, macOS
#===============================================================================

set -eo pipefail

# Colors
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m' # No Color

SCRIPT_DIR="$(cd -- "${BASH_SOURCE[0]%/*}" && pwd)"
PROJECT_ROOT="$(cd -- "$SCRIPT_DIR/.." && pwd)"
source "$SCRIPT_DIR/project-vars.sh"
resolve_project_vars "$PROJECT_ROOT"
VERSION="$(cat "$PROJECT_ROOT/release.txt" 2>/dev/null || printf 'unknown')"

# Detect OS
detect_os() {
  case "$(uname -s)" in
    Linux*) OS="linux" ;;
    Darwin*) OS="macos" ;;
    FreeBSD*) OS="freebsd" ;;
    OpenBSD*) OS="openbsd" ;;
    *) OS="unknown" ;;
  esac

  case "$(uname -m)" in
    x86_64) ARCH="amd64" ;;
    aarch64) ARCH="arm64" ;;
    arm64) ARCH="arm64" ;;
    *) ARCH="unknown" ;;
  esac

  echo -e "${GREEN}✓${NC} Detected: $OS/$ARCH"
}

# Check if running as root/sudo
check_root() {
  if [ "$EUID" -ne 0 ] && [ "$OS" != "macos" ]; then
    echo -e "${RED}✗${NC} Please run as root or with sudo"
    exit 1
  fi
}

# Delegate to OS-specific script
delegate_install() {
  case "$OS" in
    linux)
      bash "$SCRIPT_DIR/linux.sh"
      ;;
    macos)
      bash "$SCRIPT_DIR/macos.sh"
      ;;
    freebsd | openbsd)
      echo -e "${YELLOW}BSD service installation is not supported by this installer yet.${NC}"
      echo "Install the release binary and configure the native service manager."
      exit 2
      ;;
    *)
      echo -e "${RED}✗${NC} Unsupported OS: $OS"
      exit 1
      ;;
  esac
}

# Main installation
main() {
  echo "$APP_NAME Installer v$VERSION"
  echo "=============================="
  echo ""

  detect_os
  check_root
  delegate_install

  echo ""
  echo -e "${GREEN}✅ Installation complete!${NC}"
  echo ""
  echo "Next steps:"
  echo "1. Check service status"
  echo "2. Visit the configured site URL (random 64xxx port outside containers; 80 in containers)"
  echo "3. View API docs at /server/docs/swagger"
}

main "$@"
