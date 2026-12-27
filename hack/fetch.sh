# shellcheck shell=bash
# SPDX-FileCopyrightText: The jaas Authors
# SPDX-License-Identifier: 0BSD
#
# fetch URL FILE downloads URL into FILE. Source this file; it runs nothing on
# its own.

fetch() {
  curl --fail --silent --show-error --location "$1" -o "$2"
}
