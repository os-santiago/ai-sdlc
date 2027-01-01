#!/bin/bash
# Make the runtime base image present in the delivery registry and print its
# digest: "present sha256:..." when the registry already serves the tag at
# the recorded digest, else "pushed sha256:..." after a podman build and push.
#
# Usage: base-image.sh NAMESPACE REPOSITORY TAG RECORDED_DIGEST CONTEXT USER -- KUBECTL...
# The push password arrives on standard input and is written only into a
# podman auth file inside a private temporary directory, removed on exit.
# The registry is reached through a kubectl port-forward on the loopback
# interface, so the host needs no route to the Service network.
set -euo pipefail
[ "$#" -ge 8 ] && [ "$7" = -- ] || { echo 'usage: base-image.sh NAMESPACE REPOSITORY TAG RECORDED CONTEXT USER -- KUBECTL...' >&2; exit 2; }
namespace="$1" repository="$2" tag="$3" recorded="$4" context="$5" user="$6"
shift 7
password="$(cat)"
[ -n "$password" ] || { echo 'no push password on standard input' >&2; exit 2; }

work="$(mktemp -d)"
forward=''
cleanup() {
  if [ -n "$forward" ]; then kill "$forward" 2>/dev/null || true; wait "$forward" 2>/dev/null || true; fi
  rm -rf "$work"
}
trap cleanup EXIT
chmod 700 "$work"

"$@" port-forward --address 127.0.0.1 -n "$namespace" service/registry :5000 > "$work/forward.log" 2>&1 &
forward=$!
port=''
for _ in $(seq 1 60); do
  port="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]\{1,5\}\) -> 5000$/\1/p' "$work/forward.log" | head -n1)"
  [ -n "$port" ] && break
  kill -0 "$forward" 2>/dev/null || { echo "port-forward to the registry failed: $(tail -n1 "$work/forward.log")" >&2; exit 1; }
  sleep 1
done
[ -n "$port" ] || { echo 'port-forward to the registry did not start' >&2; exit 1; }
registry="127.0.0.1:$port"

if [ -n "$recorded" ]; then
  # Anonymous pull is allowed: a HEAD of the tag returns its digest.
  served="$(curl -fsS -I -o /dev/null -w '%header{docker-content-digest}' \
    -H 'Accept: application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
    "http://$registry/v2/$repository/manifests/$tag" 2>/dev/null || true)"
  if [ "$served" = "$recorded" ]; then
    echo "present $recorded"
    exit 0
  fi
fi

podman build --quiet --pull=missing --tag "localhost/$repository:$tag" --file "$context/Containerfile" "$context" > /dev/null
printf '%s' "$password" | podman login --authfile "$work/auth.json" --tls-verify=false --username "$user" --password-stdin "$registry" > /dev/null
podman push --quiet --authfile "$work/auth.json" --tls-verify=false --digestfile "$work/digest" \
  "localhost/$repository:$tag" "$registry/$repository:$tag"
digest="$(cat "$work/digest")"
printf '%s' "$digest" | grep -Eqx 'sha256:[0-9a-f]{64}' || { echo 'podman reported no digest' >&2; exit 1; }
echo "pushed $digest"
