#!/bin/sh
# Create or replace the remediation trigger's code and configuration ConfigMaps.
# Usage: create-configmaps.sh NAMESPACE   (run from the repository root)
# The code ConfigMap holds the reviewed tools the CronJob runs; the configuration ConfigMap holds
# the reviewed mapping, the intake policy and every project manifest the mapping names. Review
# mapping.json before running: it decides which repositories the trigger may file issues in.
# Server-side apply: the code ConfigMap (about 360 KB) is larger than the 262,144-byte
# kubectl.kubernetes.io/last-applied-configuration annotation that a client-side apply writes.
# --force-conflicts takes over the data keys from an earlier client-side apply or a manual edit.
set -eu
if [ "$#" -ne 1 ]; then
  echo "usage: $0 NAMESPACE" >&2
  exit 2
fi
namespace=$1
here=examples/integrations/remediation-trigger
manager=ai-sdlc-remediation-trigger
kubectl -n "$namespace" create configmap remediation-trigger-code \
  --from-file=tools/remediation_trigger.py --from-file=tools/ortelius_client.py \
  --from-file=tools/vulnerability_intake.py --from-file=tools/vuln_fetch.py --from-file=tools/vuln_parsers.py \
  --from-file=tools/vuln_schema.py --from-file=tools/vuln_triage.py --from-file=tools/vuln_issues.py \
  --from-file=tools/vuln_platform.py --from-file=tools/github_client.py \
  --dry-run=client -o yaml |
  kubectl apply --server-side --field-manager="$manager" --force-conflicts -f -
kubectl -n "$namespace" create configmap remediation-trigger-config \
  --from-file="$here/mapping.json" --from-file="$here/lightwell-policy.json" \
  --from-file=examples/otel-example-quarkus.project.json \
  --dry-run=client -o yaml |
  kubectl apply --server-side --field-manager="$manager" --force-conflicts -f -
