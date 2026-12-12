#!/usr/bin/env bash
# Optional DuckDNS updater for the remote model bridge (development only;
# issue #1163). Guide: docs/operations/remote-model-bridge.md#optional-duckdns-updater
#
# Run by ai-sdlc-duckdns.service (a oneshot started every 5 minutes by
# ai-sdlc-duckdns.timer). It points DUCKDNS_DOMAIN at the address the request
# comes from (IPv4 only: the guide publishes an A record only).
#
# Inputs:
#   DUCKDNS_DOMAIN               the subdomain(s), without .duckdns.org,
#                                comma-separated (e.g. ai-sdlc-model)
#   $CREDENTIALS_DIRECTORY/token the DuckDNS account token, a systemd
#                                credential (LoadCredential=token:...)
#
# The token never reaches a command line, an environment variable, standard
# output or the journal: it is read from the credential and handed to curl
# through a configuration on standard input. Only the domain and DuckDNS's
# OK/KO answer are logged.
set -euo pipefail

endpoint="${DUCKDNS_ENDPOINT:-https://www.duckdns.org/update}"
domain="${DUCKDNS_DOMAIN:-}"
if [[ ! "$domain" =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?(,[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$ ]]; then
  echo "duckdns: DUCKDNS_DOMAIN must be one or more subdomains (letters, digits, hyphens; comma-separated) without .duckdns.org" >&2
  exit 2
fi
if [[ ! "$endpoint" =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?/[A-Za-z0-9/_-]*$ ]]; then
  echo "duckdns: DUCKDNS_ENDPOINT must be an https URL without a query" >&2
  exit 2
fi
token_file="${CREDENTIALS_DIRECTORY:-}/token"
if [[ -z "${CREDENTIALS_DIRECTORY:-}" || ! -r "$token_file" ]]; then
  echo "duckdns: no token credential; set LoadCredential=token:/etc/ai-sdlc-duckdns/token in the unit" >&2
  exit 2
fi
token="$(<"$token_file")"
token="${token%$'\n'}"
# A DuckDNS token is a UUID; refusing anything else also keeps the value
# from breaking out of the quoted curl configuration below.
if [[ ! "$token" =~ ^[A-Za-z0-9-]{8,128}$ ]]; then
  unset token
  echo "duckdns: the token credential is not a DuckDNS token (letters, digits and hyphens only)" >&2
  exit 2
fi

# printf is a shell builtin: the token is never in any process's argv.
status=0
answer="$(printf 'url = "%s?domains=%s&token=%s&ip="\n' "$endpoint" "$domain" "$token" \
  | curl --config - --ipv4 --silent --fail --max-time 30 --proto '=https' --tlsv1.2 2>/dev/null)" || status=$?
unset token
if [[ "$status" -ne 0 ]]; then
  # curl's own message is discarded: it is never needed and could echo the request.
  echo "duckdns: update of $domain failed (curl exit $status)" >&2
  exit 1
fi
case "$answer" in
  OK*) echo "duckdns: $domain updated (OK)" ;;
  *) echo "duckdns: DuckDNS refused the update of $domain (KO): check the domain and the token" >&2; exit 1 ;;
esac
