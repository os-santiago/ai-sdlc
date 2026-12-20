#!/bin/sh
# Create or replace the bearer token Secret of the SIMULATED Lightwell service from a file.
# Usage: create-token-secret.sh NAMESPACE TOKEN_FILE
# A missing or empty TOKEN_FILE is first filled with a new random token (mode 0600). The token is
# never printed; keep the file outside the repository and pass the same file to the intake and the
# remediation trigger (--lightwell-token-file).
set -eu
if [ "$#" -ne 2 ]; then
  echo "usage: $0 NAMESPACE TOKEN_FILE" >&2
  exit 2
fi
namespace=$1
token_file=$2
if [ ! -s "$token_file" ]; then
  (umask 077 && python3 -c 'import secrets; print(secrets.token_urlsafe(32))' > "$token_file")
  echo "Generated a new token in $token_file" >&2
fi
kubectl -n "$namespace" create secret generic lightwell-sim-token --from-file=token="$token_file" \
  --dry-run=client -o yaml | kubectl apply -f -
