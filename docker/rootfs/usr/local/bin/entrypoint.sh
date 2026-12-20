#!/usr/bin/env bash
# @@License          :  MIT
set -euo pipefail

APP_NAME="${PROJECT_NAME:?PROJECT_NAME must be set by the image}"
APP_BIN="/usr/local/bin/${APP_NAME}"

export TZ="${TZ:-America/New_York}"
export CONFIG_DIR="${CONFIG_DIR:-/config/${APP_NAME}}"
export DATA_DIR="${DATA_DIR:-/data/${APP_NAME}}"
export CACHE_DIR="${CACHE_DIR:-/data/${APP_NAME}/cache}"
export LOG_DIR="${LOG_DIR:-/data/log/${APP_NAME}}"
export BACKUP_DIR="${BACKUP_DIR:-/data/backups/${APP_NAME}}"
export DATABASE_DIR="${DATABASE_DIR:-/data/db/sqlite}"

if (($# > 0)) && [[ "$1" == /* ]]; then
  exec "$@"
fi

exec "$APP_BIN" --address "${LISTEN:-[::]}" --port "${PORT:-80}" "$@"
