#!/usr/bin/env bash
# shellcheck shell=bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  YYYYMMDDHHMM-git
# @@Author           :  Jason Hempstead
# @@Contact          :  git-admin@casjaysdev.pro
# @@License          :  MIT
# @@ReadME            :  README.md
# @@Copyright        :  Copyright: (c) 2026 Jason Hempstead, Casjays Developments
# @@Created          :  Saturday, November 28, 2026 07:59 PM EST
# @@File             :  verify-licenses.sh
# @@Description      :  Verify shipped Go dependency licenses and save a temporary report.
# @@Changelog        :  Add automated license verification for the project dependencies.
# @@TODO             :  None
# @@Other            :  Requires go-licenses from casjaysdev/go:latest.
# @@Resource         :  AI.md PART 2 license verification requirements.
# @@Terminal App     :  no
# @@sudo/root        :  no
# @@Template         :  shell/bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
# shellcheck disable=SC1001,SC1003,SC2001,SC2003,SC2016,SC2031,SC2090,SC2115,SC2120,SC2155,SC2199,SC2229,SC2317,SC2329
# - - - - - - - - - - - - - - - - - - - - - - - - -
VERSION="YYYYMMDDHHMM-git"

set -eo pipefail

APPNAME="${0##*/}"
RUN_USER="${USER}"
SET_UID="${UID}"
SCRIPT_SRC_DIR="$(cd -- "${BASH_SOURCE[0]%/*}" && pwd)"
VERIFY_LICENSES_PROJECT_ROOT="$(cd -- "$SCRIPT_SRC_DIR/.." && pwd)"
source "$SCRIPT_SRC_DIR/project-vars.sh"
resolve_project_vars "$VERIFY_LICENSES_PROJECT_ROOT"

cd "$VERIFY_LICENSES_PROJECT_ROOT"

if ! command -v go-licenses >/dev/null 2>&1; then
  printf 'ERROR: go-licenses not found; run inside casjaysdev/go:latest\n' >&2
  exit 69
fi

VERIFY_LICENSES_IGNORE="$(awk 'NF && $1 !~ /^#/ { printf " --ignore %s", $1 }' .github/license-overrides.txt 2>/dev/null || true)"
VERIFY_LICENSES_LICENSES="$(go-licenses csv ./src/... $VERIFY_LICENSES_IGNORE)"
VERIFY_LICENSES_LICENSES+=$'\n'"$(awk 'NF && $1 !~ /^#/ { print $1 "," $2 }' .github/license-overrides.txt 2>/dev/null || true)"

if grep -iE 'GPL|AGPL|LGPL' <<<"$VERIFY_LICENSES_LICENSES"; then
  printf 'ERROR: incompatible copyleft license detected.\nRemove or replace the dependency.\n' >&2
  exit 1
fi

printf 'All discovered licenses are compatible.\nGenerating temporary license report...\n'
mkdir -p "$PROJECT_TMP_DIR/runs"
VERIFY_LICENSES_TMPDIR="$(mktemp -d "$PROJECT_TMP_DIR/runs/$INTERNAL_NAME-XXXXXX")"
trap 'rm -rf -- "$VERIFY_LICENSES_TMPDIR"' EXIT
go-licenses csv ./src/... $VERIFY_LICENSES_IGNORE >"$VERIFY_LICENSES_TMPDIR/licenses.csv"
go-licenses save ./src/... $VERIFY_LICENSES_IGNORE --save_path="$VERIFY_LICENSES_TMPDIR/third_party_licenses"

printf 'License report generated in a temporary directory and will be removed on exit:\n'
cat "$VERIFY_LICENSES_TMPDIR/licenses.csv"
printf '\nReview the report and update LICENSE.md for dependency changes.\n'

# ex: ts=2 sw=2 et filetype=sh
