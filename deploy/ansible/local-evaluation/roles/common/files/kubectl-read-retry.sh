#!/usr/bin/env bash
# kubectl-read-retry.sh KUBECTL [ARG...]: run kubectl; a side-effect-free
# read (get, diff, describe, api-versions, api-resources, version, auth
# can-i/whoami, and the read-only waits rollout status/history and wait, #1271)
# that fails with a transient connectivity error is retried with backoff
# (#1245). A retried wait starts its own --timeout again; it re-reads the
# current state, so its answer stays right, and only a failure inside the
# 90 s budget (a lookup before the watch) is retried at all. No new attempt
# starts once the elapsed time plus the next backoff exceeds 90 s; each attempt
# is itself bounded by the caller's --request-timeout. kubectl diff exits 1 for
# "differences", which is not a failure and is never retried. A change (apply,
# create, patch, delete, ...) without an output format is retried the same way
# only while its request never reached the API server: kubectl printed nothing
# on stdout, where it reports each object it changed, no "Error from server",
# and every error line says it could not open a connection ("dial tcp" or
# "The connection to the server ... was refused"), so that a multi-document
# change whose first object may have landed is not sent again (#1405). The
# residual cases are documented beside unsent() in tools/install.py. Reads
# and changes run as a
# child that receives TERM/INT/HUP sent to the wrapper; every other command
# (streaming, interactive, port-forward), and every command when /dev/shm is
# missing, is exec'd unchanged. Exit codes are
# kubectl's. KUBECTL_READ_RETRY_BACKOFFS overrides the backoffs (tests).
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
  get|diff|api-versions|api-resources|version|describe|wait) ;;
  # Waits that only read (#1271): a lookup failure before the watch starts is
  # retried; a failure after a long wait is past the 90 s budget and is not.
  rollout) case "$sub" in status|history) ;; *) exec "$kubectl" "$@" ;; esac ;;
  auth) case "$sub" in can-i|whoami) ;; reconcile) change=1 ;; *) exec "$kubectl" "$@" ;; esac ;;
  apply|create|patch|delete|label|annotate|replace|scale|set|taint) change=1 ;;
  *) exec "$kubectl" "$@" ;;
esac
# An output format defers or reshapes stdout, which then no longer proves
# that nothing changed: such a change runs once, unchanged.
if [ "$change" = 1 ]; then
  for arg in "$@"; do
    case "$arg" in -o|-o*|--output|--output=*|--edit|--watch|-w) exec "$kubectl" "$@" ;; esac
  done
fi
# Each attempt's stdout and stderr go to a private directory in memory
# (/dev/shm), never on disk: a change's output can hold a token. Without
# /dev/shm the command runs once, unchanged.
work=$(mktemp -d -p /dev/shm 2> /dev/null) || exec "$kubectl" "$@"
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
# kubectl runs in the background and the wrapper waits for it, so a TERM, INT
# or HUP sent to the wrapper (an Ansible timeout) reaches kubectl at once.
pid='' running=0
forward() {
  if [ -n "$pid" ]; then
    kill -TERM "$pid" 2> /dev/null
    wait "$pid" 2> /dev/null
  fi
  if [ "$running" = 1 ]; then
    # What kubectl printed before it stopped (objects it changed) still
    # reaches the caller.
    cat "$work/out" 2> /dev/null
    cat "$work/err" >&2 2> /dev/null
  fi
  exit "$1"
}
trap 'forward 143' TERM
trap 'forward 130' INT
trap 'forward 129' HUP
attempt() {
  if [ "$reads_stdin" = 1 ]; then
    printf '%s' "$manifest" 2> /dev/null | "$kubectl" "$@" > "$work/out" 2> "$work/err" &
  else
    "$kubectl" "$@" < /dev/null > "$work/out" 2> "$work/err" &
  fi
  pid=$! running=1
  wait "$pid"
  rc=$?
  pid='' running=0
  # A sentinel appended after kubectl exits: a write that fails here (a full
  # temp file system) fails the command closed instead of passing on a
  # truncated stdout as success.
  if ! printf x >> "$work/out"; then
    echo 'kubectl-read-retry: cannot keep the command output' >&2
    exit 1
  fi
  out=$(cat "$work/out") || { echo 'kubectl-read-retry: cannot read the command output' >&2; exit 1; }
  return "$rc"
}
# kubectl reports a refused connection to the API server as "The connection
# to the server HOST was refused - did you specify the right host or port?",
# without the "dial tcp ... connection refused" cause (#1402). [^ ]+ keeps the
# match inside that one message (#1405).
refused='the connection to the server [^ ]+ was refused - did you specify'
unsent="dial tcp|$refused"
# The lines of apply's multi-line "error when retrieving current
# configuration of:" message that carry no error of their own; its last line,
# "from server for: ...", holds the error (k8s.io/kubectl/pkg/cmd/apply/apply.go,
# resource.Info.String in k8s.io/cli-runtime/pkg/resource/visitor.go). As
# kubectl's only error it starts with "error: " (helpers.go checkErr).
frame='^((error: )?error when retrieving current configuration of:|Resource: "[^"]*", GroupVersionKind: "[^"]*"|Name: "[^"]*", Namespace: "[^"]*")$'
# Some patterns (service unavailable, too many requests) can also describe a
# lasting fault, such as a broken aggregated API; those fail after the budget.
transient="server misbehaving|no such host|temporary failure in name resolution|connection refused|$refused|connection reset|i/o timeout|tls handshake timeout|the server is currently unable to handle the request|etcdserver: request timed out|http2: client connection lost|context deadline exceeded|unexpected eof|net/http: request canceled|no route to host|network is unreachable|unable to connect to the server: eof|etcdserver: leader changed|too many requests|service unavailable|the server was unable to return a response in the time allotted"
start=$SECONDS
backoffs='2 5 10 20 30'
[[ "${KUBECTL_READ_RETRY_BACKOFFS:-}" =~ ^[0-9]+( [0-9]+)*$ ]] && backoffs=$KUBECTL_READ_RETRY_BACKOFFS
for backoff in $backoffs ''; do
  attempt "$@"
  rc=$?
  failed=$rc
  [ "$verb" = diff ] && [ "$rc" = 1 ] && failed=0
  if [ "$change" = 1 ]; then
    # Retried only when nothing was sent: no object reported, no answer from
    # the server, and every non-blank line a client-side connection error or
    # a frame line of one (one grep -v, no pipe whose SIGPIPE could pass).
    if [ -z "${out%x}" ] && grep -qiE "$unsent" "$work/err" && ! grep -qi 'error from server' "$work/err" &&
      ! grep -qviE -e "$unsent" -e "$frame" -e '^[[:space:]]*$' "$work/err"; then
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
  # Waited in the background, so a signal during the backoff ends it at once.
  sleep "$backoff" &
  pid=$!
  wait "$pid"
  pid=''
done
