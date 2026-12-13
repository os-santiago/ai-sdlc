#!/usr/bin/env bash
# kubectl-read-retry.sh KUBECTL [ARG...]: run kubectl; a side-effect-free
# read (get, diff, api-versions, version, auth can-i/whoami) that fails with a
# transient connectivity error is retried with backoff (#1245). No new attempt
# starts once the elapsed time plus the next backoff exceeds 90 s; each attempt
# is itself bounded by the caller's --request-timeout. Every other command is
# exec'd unchanged, so signals, port-forwards and exit codes behave exactly as
# kubectl's. kubectl diff exits 1 for "differences", which is not a failure and
# is never retried. A change (apply, create, patch, delete, ...) is retried the
# same way only while its request never reached the API server: kubectl could
# not open a connection ("dial tcp", no "Error from server") and printed
# nothing on stdout, where it reports each object it changed. Streaming and
# interactive verbs are always exec'd. KUBECTL_READ_RETRY_BACKOFFS overrides
# the backoffs (tests).
set -uo pipefail
kubectl=$1
shift
verb='' sub='' skip=0
for arg in "$@"; do
  if [ "$skip" = 1 ]; then skip=0; continue; fi
  case "$arg" in
    --kubeconfig|--context|--request-timeout|-n|--namespace|--as|--cluster|--user|-s|--server) skip=1 ;;
    -*) [ -z "$verb" ] && case "$arg" in *=*) ;; *) exec "$kubectl" "$@" ;; esac ;;
    *) if [ -z "$verb" ]; then verb=$arg; elif [ -z "$sub" ]; then sub=$arg; fi ;;
  esac
done
change=0
case "$verb" in
  get|diff|api-versions|api-resources|version) ;;
  auth) case "$sub" in can-i|whoami) ;; reconcile) change=1 ;; *) exec "$kubectl" "$@" ;; esac ;;
  apply|create|patch|delete|label|annotate|replace|scale|set|taint) change=1 ;;
  *) exec "$kubectl" "$@" ;;
esac
# Only stderr goes to a private temp directory (memory-backed when /dev/shm
# exists), removed on exit.
work=$(mktemp -d -p /dev/shm 2>/dev/null || mktemp -d) || exec "$kubectl" "$@"
trap 'rm -rf "$work"' EXIT
chmod 700 "$work"
# Only a command reading "-f -" consumes stdin (a manifest, a Secret for a
# change). It is held in memory, never written to disk, to be sent again; a
# failed read fails closed. Other commands get no stdin, so a caller's open
# pipe cannot block them.
reads_stdin=0
prev=''
for arg in "$@"; do
  case "$prev/$arg" in -f/-|--filename/-|*/-f-|*/-f=-|*/--filename=-) reads_stdin=1 ;; esac
  prev=$arg
done
manifest=''
if [ "$reads_stdin" = 1 ]; then
  if ! manifest=$(cat; rc=$?; printf x; exit "$rc"); then
    echo 'kubectl-read-retry: cannot read the manifest on stdin' >&2
    exit 1
  fi
  manifest=${manifest%x}
fi
attempt() {
  if [ "$reads_stdin" = 1 ]; then
    printf '%s' "$manifest" | "$kubectl" "$@"
    return "${PIPESTATUS[1]}"
  fi
  "$kubectl" "$@" < /dev/null
}
# Some patterns (service unavailable, too many requests) can also describe a
# lasting fault, such as a broken aggregated API; those fail after the budget.
transient='server misbehaving|no such host|temporary failure in name resolution|connection refused|connection reset|i/o timeout|tls handshake timeout|the server is currently unable to handle the request|etcdserver: request timed out|http2: client connection lost|context deadline exceeded|unexpected eof|net/http: request canceled|no route to host|network is unreachable|unable to connect to the server: eof|etcdserver: leader changed|too many requests|service unavailable|the server was unable to return a response in the time allotted'
start=$SECONDS
# stdout is held in memory, not a file, so a full disk cannot turn a read
# into an empty "success"; a failed stderr redirect stops kubectl (rc 1).
backoffs='2 5 10 20 30'
[[ "${KUBECTL_READ_RETRY_BACKOFFS:-}" =~ ^[0-9]+( [0-9]+)*$ ]] && backoffs=$KUBECTL_READ_RETRY_BACKOFFS
for backoff in $backoffs ''; do
  out=$(attempt "$@" 2> "$work/err"; rc=$?; printf x; exit "$rc")
  rc=$?
  failed=$rc
  [ "$verb" = diff ] && [ "$rc" = 1 ] && failed=0
  if [ "$change" = 1 ]; then
    # Retried only when nothing was sent: no object reported, a client-side
    # connection error, no answer from the server.
    if [ -z "${out%x}" ] && grep -qi 'dial tcp' "$work/err" && ! grep -qi 'error from server' "$work/err"; then
      retryable=1
    else
      retryable=0
    fi
  elif grep -qiE "$transient" "$work/err"; then
    retryable=1
  else
    retryable=0
  fi
  if [ "$failed" = 0 ] || [ -z "$backoff" ] || [ $((SECONDS - start + backoff)) -gt 90 ] || [ "$retryable" = 0 ]; then
    printf '%s' "${out%x}"
    cat "$work/err" >&2
    exit "$rc"
  fi
  if [ "$change" = 1 ]; then what='the unsent request'; else what='the read'; fi
  echo "transient API error, retrying $what: $(tail -n 1 "$work/err")" >&2
  sleep "$backoff"
done
