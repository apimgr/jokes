#!/usr/bin/env bash
# @@License          :  MIT

resolve_project_vars() {
  local project_root="$1"
  local remote=""
  local remote_name=""
  local remote_org=""
  local directory_name=""
  local directory_org=""
  local idea_file="$project_root/IDEA.md"
  idea_value() {
    awk -F: -v key="$1" '$1 == key { sub(/^[^:]*:[[:space:]]*/, ""); print; exit }' "$idea_file" 2>/dev/null
  }

  remote="$(git -C "$project_root" remote get-url origin 2>/dev/null || true)"
  remote_name="$(basename -- "${remote%.git}")"
  remote_org="$(sed -E 's#^.*[:/]([^/:]+)/[^/:]+$#\1#' <<<"$remote")"
  directory_name="$(basename -- "$project_root")"
  directory_org="$(basename -- "$(dirname -- "$project_root")")"

  PROJECT_NAME="$(idea_value project_name | tr -d '[:space:]')"
  PROJECT_NAME="${PROJECT_NAME:-${remote_name:-$directory_name}}"
  PROJECT_ORG="$(idea_value project_org | tr -d '[:space:]')"
  PROJECT_ORG="${PROJECT_ORG:-${remote_org:-$directory_org}}"
  INTERNAL_NAME="$(idea_value internal_name | tr -d '[:space:]')"
  INTERNAL_NAME="${INTERNAL_NAME:-$PROJECT_NAME}"
  INTERNAL_ORG="$(idea_value internal_org | tr -d '[:space:]')"
  INTERNAL_ORG="${INTERNAL_ORG:-$PROJECT_ORG}"
  BINARY_NAME="$(idea_value binary | tr -d '[:space:]')"
  BINARY_NAME="${BINARY_NAME:-$PROJECT_NAME}"
  APP_NAME="$(idea_value app_name)"
  APP_NAME="${APP_NAME:-$PROJECT_NAME}"
  PROJECT_TMP_DIR="${PROJECT_TMP_DIR:-${TMPDIR:-$HOME/.local/tmp}/$PROJECT_ORG/$INTERNAL_NAME}"
}
