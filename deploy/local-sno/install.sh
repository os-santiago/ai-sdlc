#!/usr/bin/env bash
# Local Single Node OpenShift on libvirt/KVM, as code (#1593):
#   deploy/local-sno/install.sh up|status|verify|handoff|down [--plan] [--pull-secret FILE] [options]
# Runs tools/local_sno.py (standard library only) with an isolated interpreter.
# docs/operations/local-sno.md explains prerequisites, every option and the design.
set -euo pipefail
repo_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
exec python3 -I "$repo_dir/tools/local_sno.py" "$@"
