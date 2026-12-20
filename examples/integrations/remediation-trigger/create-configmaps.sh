#!/bin/sh
# Create or replace the remediation trigger's code and configuration ConfigMaps.
# Usage: create-configmaps.sh NAMESPACE   (run from the repository root)
# The code ConfigMap holds the reviewed tools the CronJob runs; the configuration ConfigMap holds
# the reviewed mapping, the intake policy and every project manifest the mapping names. Review
# mapping.json before running: it decides which repositories the trigger may file issues in.
set -eu
if [ "$#" -ne 1 ]; then
  echo "usage: $0 NAMESPACE" >&2
  exit 2
fi
namespace=$1
here=examples/integrations/remediation-trigger
kubectl -n "$namespace" create configmap remediation-trigger-code \
  --from-file=tools/remediation_trigger.py --from-file=tools/ortelius_client.py \
  --from-file=tools/vulnerability_intake.py --from-file=tools/vuln_fetch.py --from-file=tools/vuln_parsers.py \
  --from-file=tools/vuln_schema.py --from-file=tools/vuln_triage.py --from-file=tools/vuln_issues.py \
  --from-file=tools/vuln_platform.py --from-file=tools/github_client.py \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl -n "$namespace" create configmap remediation-trigger-config \
  --from-file="$here/mapping.json" --from-file="$here/lightwell-policy.json" \
  --from-file=examples/otel-example-quarkus.project.json \
  --dry-run=client -o yaml | kubectl apply -f -
