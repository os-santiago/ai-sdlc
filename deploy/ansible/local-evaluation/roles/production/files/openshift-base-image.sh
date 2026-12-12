#!/bin/bash
# Make the runtime base image present in the OpenShift integrated registry,
# under the production namespace, and print its digest: "present sha256:..."
# when the registry already serves the tag at the recorded digest, else
# "pushed sha256:..." after a podman build, a podman push in Docker schema 2
# (v2s2, which the integrated registry accepts on every version; it may
# refuse OCI manifests) into a local dir: copy, which fixes the manifest
# digest, and a skopeo copy that preserves that digest; the registry must
# then serve exactly it.
#
# KEEP (a digest, or empty): the base an existing installation binds. The
# registry must serve REPOSITORY@KEEP (looked up by digest, not by tag);
# nothing is built or copied, and the script prints "kept sha256:... current"
# when TAG serves that digest too, else "kept sha256:... stale" (the current
# Containerfile would build another base). The registry no longer serving it
# is an error.
#
# Usage: openshift-base-image.sh NAMESPACE REPOSITORY TAG RECORDED_DIGEST CONTEXT ENDPOINT CA_FILE PUSHER KEEP -- KUBECTL...
#
# Authentication: a short-lived token (TokenRequest, 10 minutes) for the
# PUSHER ServiceAccount (namespace/name) with system:image-builder in the
# production namespace: the chart's delivery pusher
# (ai-sdlc-ci/ai-sdlc-delivery-pusher) after the installer, or the dedicated
# account ./install.sh openshift up creates and removes around its seed
# before the installer (production-seed.yml). It goes
# from kubectl's standard output into a shell variable and from there to
# skopeo login on standard input, whose auth file lives in a private
# temporary directory removed on exit. It is never printed or written
# elsewhere. The token is requested only when the registry is used: before
# the served-digest check, and again after the build, right before the copy,
# so a slow first build cannot outlive it. A SIGKILL skips the cleanup and leaves that directory (auth file
# with a token valid for at most 10 minutes) under $TMPDIR.
#
# ENDPOINT empty: a kubectl port-forward to service/image-registry in
# openshift-image-registry on the loopback interface. That hop runs inside
# the API server's authenticated tunnel and skips TLS verification, since the
# registry certificate names the Service, not 127.0.0.1. Otherwise ENDPOINT is
# the registry's exposed route host, verified against the system roots or
# CA_FILE.
set -euo pipefail
[ "$#" -ge 11 ] && [ "${10}" = -- ] || {
  echo 'usage: openshift-base-image.sh NAMESPACE REPOSITORY TAG RECORDED CONTEXT ENDPOINT CA_FILE PUSHER KEEP -- KUBECTL...' >&2
  exit 2
}
namespace="$1" repository="$2" tag="$3" recorded="$4" context="$5" endpoint="$6" ca_file="$7" keep="$9"
pusher_namespace="${8%%/*}" pusher="${8#*/}"
shift 10
printf '%s/%s' "$pusher_namespace" "$pusher" | grep -Eqx '[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9]*[a-z0-9])?' \
  || { echo 'PUSHER must be namespace/serviceaccount' >&2; exit 2; }
[ -z "$keep" ] || printf '%s' "$keep" | grep -Eqx 'sha256:[0-9a-f]{64}' || { echo 'KEEP must be sha256:<64 hex>' >&2; exit 2; }

work="$(mktemp -d)"
forward=''
cleanup() {
  if [ -n "$forward" ]; then kill "$forward" 2>/dev/null || true; wait "$forward" 2>/dev/null || true; fi
  rm -rf "$work"
}
trap cleanup EXIT
chmod 700 "$work"

# Reach the registry (a fresh port-forward each time) and log in with a
# fresh short-lived token.
connect() {
  if [ -z "$endpoint" ]; then
    if [ -n "$forward" ]; then kill "$forward" 2>/dev/null || true; wait "$forward" 2>/dev/null || true; forward=''; fi
    "$@" port-forward --address 127.0.0.1 -n openshift-image-registry service/image-registry :5000 > "$work/forward.log" 2>&1 &
    forward=$!
    port=''
    for _ in $(seq 1 60); do
      port="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]\{1,5\}\) -> 5000$/\1/p' "$work/forward.log" | head -n1)"
      [ -n "$port" ] && break
      kill -0 "$forward" 2>/dev/null || { echo "port-forward to the integrated registry failed: $(tail -n1 "$work/forward.log")" >&2; exit 1; }
      sleep 1
    done
    [ -n "$port" ] || { echo 'port-forward to the integrated registry did not start' >&2; exit 1; }
    registry="127.0.0.1:$port"
    read_tls=(--tls-verify=false)
    dest_tls=(--dest-tls-verify=false)
  else
    registry="$endpoint"
    read_tls=(--tls-verify=true)
    dest_tls=(--dest-tls-verify=true)
    if [ -n "$ca_file" ]; then
      mkdir -p "$work/certs"
      cp -- "$ca_file" "$work/certs/ca.crt"
      read_tls+=(--cert-dir "$work/certs")
      dest_tls+=(--dest-cert-dir "$work/certs")
    fi
  fi
  local token
  token="$("$@" create token "$pusher" -n "$pusher_namespace" --duration 600s)" \
    || { echo "cannot request a token for $pusher_namespace/$pusher (install with --delivery --delivery-registry internal)" >&2; exit 1; }
  [ -n "$token" ] || { echo "empty token for $pusher_namespace/$pusher" >&2; exit 1; }
  printf '%s' "$token" | skopeo login --authfile "$work/auth.json" "${read_tls[@]}" --username "$pusher" --password-stdin "$registry" > /dev/null
  unset token
  target="$registry/$namespace/$repository:$tag"
}
served() {
  skopeo inspect --authfile "$work/auth.json" "${read_tls[@]}" --format '{{.Digest}}' "docker://${1:-$target}" 2>/dev/null || true
}

if [ -n "$keep" ]; then
  connect "$@"
  [ "$(served "$registry/$namespace/$repository@$keep")" = "$keep" ] || {
    echo "the registry no longer serves the installed base $keep; reinstall (./install.sh openshift down, then up)" >&2
    exit 1
  }
  if [ "$(served)" = "$keep" ]; then echo "kept $keep current"; else echo "kept $keep stale"; fi
  exit 0
fi

if [ -n "$recorded" ]; then
  connect "$@"
  if [ "$(served)" = "$recorded" ]; then
    echo "present $recorded"
    exit 0
  fi
fi

podman build --quiet --pull=missing --tag "localhost/$repository:$tag" --file "$context/Containerfile" "$context" > /dev/null
podman push --quiet --format v2s2 --digestfile "$work/digest" "localhost/$repository:$tag" "dir:$work/image"
digest="$(cat "$work/digest")"
printf '%s' "$digest" | grep -Eqx 'sha256:[0-9a-f]{64}' || { echo 'podman reported no digest' >&2; exit 1; }
connect "$@"
skopeo copy --quiet --preserve-digests --authfile "$work/auth.json" "${dest_tls[@]}" "dir:$work/image" "docker://$target"
observed="$(served)"
[ "$observed" = "$digest" ] || { echo "the registry serves ${observed:-nothing} for $tag, not the copied $digest" >&2; exit 1; }
echo "pushed $digest"
