#!/usr/bin/env bash
# kubectl-read-retry.sh KUBECTL [ARG...]: run kubectl; a side-effect-free
# read (get, diff, api-versions, version, auth can-i/whoami) that fails with a
# transient connectivity error is retried with backoff for at most ~90 s
# (#1245). Every other command is exec'd unchanged, so signals, port-forwards
# and exit codes behave exactly as kubectl's. kubectl diff exits 1 for
# "differences", which is not a failure and is never retried.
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
case "$verb" in
  get|diff|api-versions|api-resources|version) ;;
  auth) case "$sub" in can-i|whoami) ;; *) exec "$kubectl" "$@" ;; esac ;;
  *) exec "$kubectl" "$@" ;;
esac
work=$(mktemp -d) || exec "$kubectl" "$@"
trap 'rm -rf "$work"' EXIT
chmod 700 "$work"
# The read's stdin (a manifest for diff) is kept to be sent again.
if [ ! -t 0 ]; then cat > "$work/in"; else : > "$work/in"; fi
transient='server misbehaving|no such host|temporary failure in name resolution|connection refused|connection reset|i/o timeout|tls handshake timeout|the server is currently unable to handle the request|etcdserver: request timed out|http2: client connection lost|context deadline exceeded|unexpected eof|net/http: request canceled|no route to host|network is unreachable|unable to connect to the server: eof|etcdserver: leader changed|too many requests|service unavailable|the server was unable to return a response in the time allotted'
start=$SECONDS
for backoff in 2 5 10 20 30 ''; do
  "$kubectl" "$@" < "$work/in" > "$work/out" 2> "$work/err"
  rc=$?
  failed=$rc
  [ "$verb" = diff ] && [ "$rc" = 1 ] && failed=0
  if [ "$failed" = 0 ] || [ -z "$backoff" ] || [ $((SECONDS - start + backoff)) -gt 90 ] \
      || ! grep -qiE "$transient" "$work/err"; then
    cat "$work/out"
    cat "$work/err" >&2
    exit "$rc"
  fi
  echo "transient API error, retrying the read: $(tail -n 1 "$work/err")" >&2
  sleep "$backoff"
done
