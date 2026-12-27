# shellcheck shell=bash
# SPDX-FileCopyrightText: The jaas Authors
# SPDX-License-Identifier: 0BSD
#
# fetch URL FILE downloads URL into FILE and rides out short outages of the
# server. Source this file; it runs nothing on its own.
#
# A transport error, a 5xx and a 429 are retried. Any other HTTP error returns at
# once, because asking again cannot repair it. The status of a failed fetch is
# the exit code of the last curl call, whose message is the last line on stderr.

# Requests per file, the first one included.
fetch_attempts=5
# Seconds before the second request; every further pause is twice as long.
fetch_pause=2
# Seconds one request may take, so that a stalled one leaves time for another.
fetch_request_limit=20
# Seconds all requests and pauses for one file may take together.
fetch_total_limit=60

fetch() {
  local url="$1" file="$2"
  local attempt=1 pause="${fetch_pause}" deadline=$((SECONDS + fetch_total_limit))
  local limit status code
  while true; do
    # curl reads --max-time 0 as "no limit", so the limit never drops below 1.
    limit=$((deadline - SECONDS))
    if ((limit > fetch_request_limit)); then limit="${fetch_request_limit}"; fi
    if ((limit < 1)); then limit=1; fi

    status=0
    code="$(curl --fail --silent --show-error --location --max-time "${limit}" \
      --output "${file}" --write-out '%{http_code}' "${url}")" || status=$?
    if ((status == 0)); then return 0; fi

    if ! fetch_retryable "${status}" "${code}" ||
      ((attempt >= fetch_attempts || SECONDS + pause >= deadline)); then
      return "${status}"
    fi
    attempt=$((attempt + 1))
    echo "    retrying ${url} in ${pause}s (request ${attempt} of ${fetch_attempts})" >&2
    sleep "${pause}"
    pause=$((pause * 2))
  done
}

# fetch_retryable STATUS CODE tells whether a failed curl call is worth
# repeating. An HTTP error is judged by its code, whatever exit code curl gives it.
fetch_retryable() {
  case "$2" in
    429 | 5??) return 0 ;;
    4??) return 1 ;;
  esac
  case "$1" in
    # DNS (5, 6), connect (7), HTTP/2 framing (16), partial body (18), timeout
    # (28), TLS handshake (35), empty reply (52), send (55), receive (56),
    # HTTP/2 stream (92).
    5 | 6 | 7 | 16 | 18 | 28 | 35 | 52 | 55 | 56 | 92) return 0 ;;
  esac
  return 1
}
