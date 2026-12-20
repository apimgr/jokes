#!/usr/bin/env bash
# shellcheck shell=bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  YYYYMMDDHHMM-git
# @@Author           :  Jason Hempstead
# @@Contact          :  git-admin@casjaysdev.pro
# @@License           :  MIT
# @@ReadME             :  README.md
# @@Copyright          :  Copyright: (c) 2026 Jason Hempstead, Casjays Developments
# @@Created            :  Monday, November 23, 2026 18:24 EST
# @@File               :  run_tests.sh
# @@Description        :  Run the basic Docker binary and server smoke tier.
# @@Changelog           :  Add the repository test entry point.
# @@TODO                :  None
# @@Other               :  Requires the project's Docker toolchain.
# @@Resource            :  AI.md PART 28
# @@Terminal App        :  yes
# @@sudo/root           :  no
# @@Template            :  shell/bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
# shellcheck disable=SC1001,SC1003,SC2001,SC2003,SC2016,SC2031,SC2090,SC2115,SC2120,SC2155,SC2199,SC2229,SC2317,SC2329
# - - - - - - - - - - - - - - - - - - - - - - - - -
VERSION="YYYYMMDDHHMM-git"

set -eo pipefail

printf 'Running %s %s\n' "${BASH_SOURCE[0]##*/}" "$VERSION"

if command -v docker &>/dev/null; then
  echo "Docker detected - running the basic tests..."
  exec "$(dirname "$0")/docker.sh"
else
  echo "ERROR: docker not found: every test script builds with Docker" >&2
  echo "Install Docker: https://docker.com/" >&2
  exit 69
fi
