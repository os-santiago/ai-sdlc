# Examples

This directory contains contract archetypes that consumers can use as starting points for their own `.ai-sdlc.yaml` files.

- [onboarding.ai-sdlc.yaml](onboarding.ai-sdlc.yaml) — fresh onboarding — shadow-first, self-accrediting: `shadow` ceiling plus pre-declared promotion/demotion evidence gates.
- [internal-app.ai-sdlc.yaml](internal-app.ai-sdlc.yaml) — internal app — aggressive ceiling. Full autonomy up to auto-merge-all.
- [library.ai-sdlc.yaml](library.ai-sdlc.yaml) — public library — conservative ceiling. Trust never exceeds auto-merge-low.
- [org-baseline.ai-sdlc.yaml](org-baseline.ai-sdlc.yaml) — org-wide floor template. Sets the autonomy ceiling at auto-merge-low for repositories.

Other examples:

- [vulnerability-intake/lightwell-sample-csaf-vex.json](vulnerability-intake/lightwell-sample-csaf-vex.json) — a SIMULATED Lightwell export in the standard CSAF 2.0 VEX format for the [vulnerability intake](../docs/architecture/vulnerability-intake.md#lightwell-provider-simulated). Not a real advisory and not a real Lightwell format.
- [integrations/lightwell-sim/](integrations/lightwell-sim/) — a SIMULATED Lightwell advisory service (stdlib Python): CSAF 2.0 VEX, a ROLIE feed and OSV 1.6 built from a catalog that restates real upstream advisories, with Kubernetes/OpenShift manifests. Not Lightwell, Red Hat or IBM software. See [inventory-driven remediation](../docs/operations/inventory-driven-remediation.md).
- [integrations/remediation-trigger/](integrations/remediation-trigger/) — the reviewed release-to-repository mapping, intake policy and CronJob of the [remediation trigger](../docs/operations/inventory-driven-remediation.md#remediation-trigger).
- [otel-example-quarkus.project.json](otel-example-quarkus.project.json) — a project manifest for a single-module Quarkus repository (`pom.xml` at the root) with a `delivery` section that builds the root module, `"path": "."`, into the image `otel-example-quarkus` ([another repository](../docs/operations/production-delivery.md#another-repository)).
- [openshift-beta.json](openshift-beta.json) — the OpenShift beta in one file for `./install.sh openshift up|down|status --config` ([quick start](../docs/operations/openshift.md#quick-start-one-command)); credentials are named by path only.
