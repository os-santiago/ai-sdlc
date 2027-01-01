#!/usr/bin/env bash
# One command for the inventory-driven remediation demo stack (#1572):
#   deploy/inventory-remediation/install.sh plan|apply|status|uninstall --platform kubernetes|openshift [options]
# It resolves the pinned kubectl through the repository installer (./install.sh tools, verified
# downloads) and runs tools/inventory_remediation_install.py (standard library only).
# docs/operations/inventory-driven-remediation.md#install-the-demo-stack-as-code explains every option.
set -euo pipefail
repo_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
if [[ -z "${AI_SDLC_KUBECTL:-}" ]]; then
  tools_json="$("$repo_dir/install.sh" tools)"
  AI_SDLC_KUBECTL="$(printf '%s' "$tools_json" | python3 -c 'import json, sys; print(json.load(sys.stdin)["kubectl"])')"
  export AI_SDLC_KUBECTL
fi
exec python3 "$repo_dir/tools/inventory_remediation_install.py" "$@"
