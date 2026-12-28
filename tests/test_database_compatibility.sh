#!/usr/bin/env bash
# shellcheck shell=bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  YYYYMMDDHHMM-git
# @@License          :  WTFPL
# @@ReadME           :  README.md
# @@File             :  test_database_compatibility.sh
# @@Description      :  Run the manual cross-database compatibility suite.
# @@Changelog        :  Add a gate-recognized entry point for the manual suite.
# @@TODO             :  None
# @@Resource         :  AI.md PART 10
# @@Terminal App     :  yes
# @@sudo/root        :  no
# @@Template         :  shell/bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
# shellcheck disable=SC1001,SC1003,SC2001,SC2003,SC2016,SC2031,SC2090,SC2115,SC2120,SC2155,SC2199,SC2229,SC2317,SC2329
# - - - - - - - - - - - - - - - - - - - - - - - - -
VERSION="YYYYMMDDHHMM-git"

set -eo pipefail

printf 'Running %s %s\n' "${BASH_SOURCE[0]##*/}" "$VERSION"

exec "$(dirname -- "${BASH_SOURCE[0]}")/database_compatibility.sh" "$@"

# ex: ts=2 sw=2 et filetype=sh
