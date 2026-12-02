#!/usr/bin/env bash
# Run from the repository root. Requires tools/quality-requirements.txt.
set -euo pipefail
python3 - <<'PY'
import json
from jsonschema import Draft202012Validator
with open("spec/component-authority.schema.json", encoding="utf-8") as source:
    schema = json.load(source)
Draft202012Validator.check_schema(schema)
with open("spec/fixtures/component-authority.v1.json", encoding="utf-8") as source:
    Draft202012Validator(schema).validate(json.load(source))
with open("spec/local-install.schema.json", encoding="utf-8") as source:
    schema = json.load(source)
Draft202012Validator.check_schema(schema)
with open("examples/homedir.local-install.json", encoding="utf-8") as source:
    Draft202012Validator(schema).validate(json.load(source))
with open("spec/evaluation.schema.json", encoding="utf-8") as source:
    schema = json.load(source)
Draft202012Validator.check_schema(schema)
with open("examples/evaluation.json", encoding="utf-8") as source:
    Draft202012Validator(schema).validate(json.load(source))
with open("spec/flow-event.schema.json", encoding="utf-8") as source:
    schema = json.load(source)
Draft202012Validator.check_schema(schema)
validator = Draft202012Validator(schema)
with open("runtime/k8s/components/flow-console/fixtures/evaluation-batteries-29-30.jsonl", encoding="utf-8") as source:
    events = [json.loads(line) for line in source if line.strip() and not line.startswith("#")]
assert events
for event in events:
    validator.validate(event)
for invalid in ({**events[0], "prompt": "x"}, {**events[0], "kind": "succeeded"}, {**events[0], "attributes": {"token": "x"}}):
    assert not validator.is_valid(invalid)
# v2 recordings carry the work class; v1 recordings above stay valid.
current = []
for fixture in ("reopened-issue.jsonl", "refused-then-withdrawn.jsonl", "factory-live-2026-12-01.jsonl"):
    with open("runtime/k8s/components/flow-console/fixtures/" + fixture, encoding="utf-8") as source:
        current += [json.loads(line) for line in source if line.strip() and not line.startswith("#")]
assert current and all(event["version"] == "ai-sdlc.flow-event/v2" for event in current)
for event in current:
    validator.validate(event)
v2 = current[0]
call = {**v2, "component": "worker", "stage": "execution", "step": "model-call", "kind": "progressed", "work": "generative", "attributes": {"sequence": "1"}}
validator.validate(call)
validator.validate({**v2, "component": "release-manager", "stage": "external-review", "step": "round", "kind": "started", "work": "automated", "attributes": {"round": "1"}})
for invalid in ({k: v for k, v in v2.items() if k != "work"}, {**v2, "work": "generative"}, {**call, "work": "automated"}, {**v2, "work": "manual"},
                {**events[0], "work": "automated"}, {**events[0], "stage": "external-review", "component": "release-manager"}):
    assert not validator.is_valid(invalid), invalid
PY
for contract in examples/*.ai-sdlc.yaml; do
  bash tools/validate-ai-sdlc-config.sh "$contract"
done
tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT
printf 'version: invalid\n' > "$tmpdir/invalid.yaml"
if bash tools/validate-ai-sdlc-config.sh "$tmpdir/invalid.yaml"; then
  echo 'Invalid schema unexpectedly accepted' >&2
  exit 1
fi
printf 'token: synthetic-credential-fixture\n' > "$tmpdir/secret.yaml"
if bash tools/validate-ai-sdlc-config.sh "$tmpdir/secret.yaml"; then
  echo 'Inline credential unexpectedly accepted' >&2
  exit 1
fi
