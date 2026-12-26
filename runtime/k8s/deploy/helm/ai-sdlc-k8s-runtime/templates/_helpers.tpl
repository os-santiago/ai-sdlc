{{/* A paused or unbound installation requires explicit frozen authority.
PostgreSQL, the schema migrator and the flow console remain available; every
delivery Deployment uses this, as does the delivery controller when unbound.
runtime.unbound (issue #1757) is the disconnect-only end state: the last
policy stays in place, frozen, and no repository is served. */}}
{{- define "ai-sdlc-k8s-runtime.replicas" -}}
{{- if or .Values.runtime.paused .Values.runtime.unbound -}}
{{- $state := ternary "paused" "unbound" (.Values.runtime.paused | default false) -}}
{{- $inner := .Values.authority.policyJSON | fromJson -}}
{{- if ne (toJson $inner.freeze) "true" -}}
{{- fail (printf "%s installation requires explicit frozen inner authority" $state) -}}
{{- end -}}
{{- if .Values.build.enabled -}}
{{- $outer := .Values.build.outerPolicyJSON | fromJson -}}
{{- if ne (toJson $outer.freeze) "true" -}}
{{- fail (printf "%s installation requires explicit frozen outer authority" $state) -}}
{{- end -}}
{{- end -}}
0
{{- else -}}
1
{{- end -}}
{{- end -}}

{{/* The repository the installation serves, for the flow console: the
authority policy's repository, or "" when the installation is unbound (or
has no policy). */}}
{{- define "ai-sdlc-k8s-runtime.boundRepository" -}}
{{- if not .Values.runtime.unbound -}}
{{- $policy := .Values.authority.policyJSON | default "{}" | fromJson -}}
{{- $policy.repository | default "" -}}
{{- end -}}
{{- end -}}

{{/*
Expand the name of the chart.
*/}}
{{- define "ai-sdlc-k8s-runtime.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
*/}}
{{- define "ai-sdlc-k8s-runtime.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Namespace to render every namespaced resource into.
*/}}
{{- define "ai-sdlc-k8s-runtime.namespace" -}}
{{- .Values.namespace.name | default .Release.Namespace }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "ai-sdlc-k8s-runtime.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "ai-sdlc-k8s-runtime.labels" -}}
helm.sh/chart: {{ include "ai-sdlc-k8s-runtime.chart" . }}
{{ include "ai-sdlc-k8s-runtime.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: ai-sdlc
{{- end }}

{{/*
Selector labels
*/}}
{{- define "ai-sdlc-k8s-runtime.selectorLabels" -}}
app.kubernetes.io/name: {{ include "ai-sdlc-k8s-runtime.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Create the name of the service account to use
*/}}
{{- define "ai-sdlc-k8s-runtime.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "ai-sdlc-k8s-runtime.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{/*
ADR-0005: name of the Secret every component's DATABASE_URL env var reads
from. When postgres.cloudNativePG.enabled is true this is the Secret
CloudNativePG itself generates for the Cluster (<clusterName>-app);
otherwise it is databaseURLSecret.name, pointing at an existing instance.
*/}}
{{- define "ai-sdlc-k8s-runtime.databaseSecretName" -}}
{{- if .Values.postgres.cloudNativePG.enabled }}
{{- printf "%s-app" .Values.postgres.cloudNativePG.clusterName }}
{{- else }}
{{- .Values.postgres.databaseURLSecret.name }}
{{- end }}
{{- end }}

{{/*
ADR-0005: key within the database Secret holding a ready-to-use
postgresql:// connection string. CloudNativePG's generated Secret calls
this key "uri"; databaseURLSecret.key overrides it for an existing
instance whose Secret uses a different key name.
*/}}
{{- define "ai-sdlc-k8s-runtime.databaseSecretKey" -}}
{{- if .Values.postgres.cloudNativePG.enabled }}
{{- "uri" }}
{{- else }}
{{- .Values.postgres.databaseURLSecret.key }}
{{- end }}
{{- end }}

{{/* The immutable project manifest ConfigMap is named by its content digest,
so installing a different manifest creates a new object instead of failing
on immutable data. */}}
{{- define "ai-sdlc-k8s-runtime.projectConfigName" -}}
{{- printf "%s-project-%s" (include "ai-sdlc-k8s-runtime.fullname" .) (.Values.project.manifestJSON | sha256sum | trunc 12) -}}
{{- end }}

{{/*
OpenShift DNS egress: the cluster DNS pods run in openshift-dns and listen on
5353 behind the dns-default Service's port 53. Network policy matches the
pod port, so kube-system:53 never applies there.
*/}}
{{- define "ai-sdlc-k8s-runtime.openshiftDNSEgress" -}}
- to:
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: openshift-dns}}
      podSelector: {matchLabels: {dns.operator.openshift.io/daemonset-dns: default}}
  ports: [{protocol: UDP, port: 5353}, {protocol: TCP, port: 5353}]
{{- end }}

{{/*
Sandbox pod overhead headroom. RuntimeClass admission adds the class's
overhead.podFixed to every pod, and ResourceQuota counts it. When
sandbox.podOverhead is set, each sandbox namespace quota grows by that overhead
for every pod it admits; the worker and verifier refuse a class whose overhead
exceeds it. Input: dict "root" $ "pods" N "quota" (dict of the four fields).
Without an overhead the caller renders its original quota unchanged.
*/}}
{{- define "ai-sdlc-k8s-runtime.sandboxQuota" -}}
{{- $o := .root.Values.sandbox.podOverhead | default dict -}}
{{- $cpu := mul .pods (trimSuffix "m" ($o.cpu | default "0m") | atoi) -}}
{{- $mem := mul .pods (trimSuffix "Mi" ($o.memory | default "0Mi") | atoi) -}}
{{- $out := list -}}
{{- range $key := list "requests.cpu" "requests.memory" "limits.cpu" "limits.memory" -}}
{{- $q := toString (index $.quota $key) -}}
{{- if hasSuffix ".cpu" $key -}}
{{- $m := 0 -}}
{{- if regexMatch "^[0-9]+m$" $q -}}{{- $m = trimSuffix "m" $q | atoi -}}
{{- else if regexMatch "^[0-9]+$" $q -}}{{- $m = mul (atoi $q) 1000 -}}
{{- else -}}{{- fail (printf "quota %s %s must be whole cores or millicores to add sandbox.podOverhead" $key $q) -}}{{- end -}}
{{- $out = append $out (printf "%s: %q" $key (printf "%dm" (add $m $cpu))) -}}
{{- else -}}
{{- $mi := 0 -}}
{{- if regexMatch "^[0-9]+Mi$" $q -}}{{- $mi = trimSuffix "Mi" $q | atoi -}}
{{- else if regexMatch "^[0-9]+Gi$" $q -}}{{- $mi = mul (trimSuffix "Gi" $q | atoi) 1024 -}}
{{- else -}}{{- fail (printf "quota %s %s must be whole Mi or Gi to add sandbox.podOverhead" $key $q) -}}{{- end -}}
{{- $out = append $out (printf "%s: %q" $key (printf "%dMi" (add $mi $mem))) -}}
{{- end -}}
{{- end -}}
{{- join ", " $out -}}
{{- end -}}

{{/*
configMapQuota is the ConfigMap count of a workload namespace's quota: the
workload's own bound (.count, which already covers kube-root-ca.crt), plus,
on OpenShift, the ConfigMaps the platform injects into every namespace:
openshift-service-ca.crt, and OpenShift Pipelines' config-service-cabundle and
config-trusted-cabundle. Without them a fresh namespace's quota is already
full and every create of the workload's ConfigMap is refused (issue #1186).
*/}}
{{- define "ai-sdlc-k8s-runtime.configMapQuota" -}}
{{- $n := int .count -}}
{{- if .root.Values.openshift.enabled -}}{{- $n = add $n 3 -}}{{- end -}}
{{- $n | toString | quote -}}
{{- end -}}

{{- define "ai-sdlc-k8s-runtime.sandboxOverheadSet" -}}
{{- $o := .Values.sandbox.podOverhead | default dict -}}
{{- if or $o.cpu $o.memory }}true{{ end -}}
{{- end -}}

{{/*
jsonFieldKey folds a configuration key as Go's encoding/json matches it to a
field name: case-insensitively, with U+017F (long s) as "s" and U+212A (Kelvin
sign) as "k", the only non-ASCII runes that fold onto ASCII letters. Sprig's
lower also maps U+0130 (dotted capital I) to "i", which Go does not fold, so
that rune is first replaced by a character no field name contains. Input:
the key.
*/}}
{{- define "ai-sdlc-k8s-runtime.jsonFieldKey" -}}
{{- . | replace (printf "%c" 304) "?" | replace (printf "%c" 383) "s" | replace (printf "%c" 8490) "k" | lower -}}
{{- end -}}

{{/*
The sandbox RuntimeClass a configuration document selects, matching the field
name case-insensitively as the runtime's JSON decoding does. Absent means the
default; more than one spelling fails, and so does a non-ASCII spelling the
runtime would fold onto the field name. Input: dict "doc" map "field" label.
*/}}
{{- define "ai-sdlc-k8s-runtime.sandboxClassField" -}}
{{- $found := list -}}
{{- range $key, $value := .doc -}}
{{- if eq (include "ai-sdlc-k8s-runtime.jsonFieldKey" $key) "runtimeclass" -}}
{{- if not (regexMatch "^[[:ascii:]]*$" $key) -}}{{- fail (printf "the %s field has a non-ASCII spelling" $.field) -}}{{- end -}}
{{- $found = append $found $value -}}
{{- end -}}
{{- end -}}
{{- if gt (len $found) 1 -}}{{- fail (printf "the %s field appears more than once with different capitalization" .field) -}}{{- end -}}
{{- if $found -}}{{- first $found | default "ai-sdlc-offline" -}}{{- else -}}ai-sdlc-offline{{- end -}}
{{- end -}}

{{/*
The execution configuration's placement object as JSON, matching the field
name case-insensitively as the runtime does. Absent means an empty object;
more than one spelling, or a non-ASCII one, fails. Input: the decoded
configuration document.
*/}}
{{- define "ai-sdlc-k8s-runtime.placementField" -}}
{{- $found := list -}}
{{- range $key, $value := . -}}
{{- if eq (include "ai-sdlc-k8s-runtime.jsonFieldKey" $key) "placement" -}}
{{- if not (regexMatch "^[[:ascii:]]*$" $key) -}}{{- fail "the execution configuration placement field has a non-ASCII spelling" -}}{{- end -}}
{{- $found = append $found $value -}}
{{- end -}}
{{- end -}}
{{- if gt (len $found) 1 -}}{{- fail "the execution configuration placement field appears more than once with different capitalization" -}}{{- end -}}
{{- $placement := dict -}}
{{- if $found -}}{{- if not (kindIs "invalid" (first $found)) -}}{{- $placement = first $found -}}{{- end -}}{{- end -}}
{{- if not (kindIs "map" $placement) -}}{{- fail "the execution configuration placement must be an object" -}}{{- end -}}
{{- toJson $placement -}}
{{- end -}}

{{/*
generationToolchain renders "true" when project.manifestJSON declares a
generation.toolchain object, else nothing. The executor quota uses it.
*/}}
{{- define "ai-sdlc-k8s-runtime.generationToolchain" -}}
{{- with .Values.project.manifestJSON -}}
{{- $m := fromJson . -}}
{{- /* fromJson reports malformed or non-object JSON as an "Error" key, which a
       strict manifest can never contain: refuse rather than size 4Gi. */ -}}
{{- if or (hasKey $m "Error") (not (hasKey $m "version")) -}}
{{- fail "project.manifestJSON must be the installer's canonical manifest JSON object" -}}
{{- end -}}
{{- if kindIs "map" (get $m "generation") -}}
{{- if kindIs "map" (get (get $m "generation") "toolchain") -}}true{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
dependencyCache renders "true" when project.manifestJSON declares a
verification.dependencies object, else nothing. The verification controller
then may read (only read) the sealed dependency cache claims.
*/}}
{{/*
The format step (issue #1512): "true" in verification mode when the installed
project manifest declares verification.format and candidate.formatStep is not
false. Only then does the execution controller get its Role in
ai-sdlc-verifiers and the variable that enables format pods.
*/}}
{{- define "ai-sdlc-k8s-runtime.formatStep" -}}
{{- if and (eq .Values.runtime.mode "verification") (ne (toString .Values.candidate.formatStep) "false") -}}
{{- with .Values.project.manifestJSON -}}
{{- $m := fromJson . -}}
{{- if and (kindIs "map" (get $m "verification")) (kindIs "map" (get (get $m "verification") "format")) -}}true{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "ai-sdlc-k8s-runtime.dependencyCache" -}}
{{- with .Values.project.manifestJSON -}}
{{- $m := fromJson . -}}
{{- if or (hasKey $m "Error") (not (hasKey $m "version")) -}}
{{- fail "project.manifestJSON must be the installer's canonical manifest JSON object" -}}
{{- end -}}
{{- if kindIs "map" (get $m "verification") -}}
{{- if kindIs "map" (get (get $m "verification") "dependencies") -}}true{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
storageClass resolves the StorageClass of one claim (docs/operations/storage.md):
the claim's own value when set, else storage.storageClass, else nothing (the
cluster's default class). Call with (list $ .ownStorageClass).
*/}}
{{- define "ai-sdlc-k8s-runtime.storageClass" -}}
{{- $root := index . 0 -}}
{{- index . 1 | default ($root.Values.storage).storageClass | default "" -}}
{{- end -}}

{{/*
modelUpstreamEgress renders the model gateways' egress rule to their upstream,
the same for the worker (execution.yaml) and verifier (verification.yaml)
pods in every installation mode: one rule to modelGateway.upstream.cidr and
every modelGateway.upstream.cidrs entry (an HTTPS name behind load-balanced
DNS, #1603) on modelGateway.upstream.port. An HTTPS upstream with neither
uses the public TCP 443 rule; plain HTTP requires an address. Nothing for the
agent-cli adapter.
*/}}
{{- define "ai-sdlc-k8s-runtime.modelUpstreamEgress" -}}
{{- $gateway := .Values.modelGateway -}}
{{- $upstream := $gateway.upstream -}}
{{- if ne $gateway.adapter "agent-cli" -}}
{{- $cidrs := list -}}
{{- with $upstream.cidr -}}{{- $cidrs = append $cidrs . -}}{{- end -}}
{{- range ($upstream.cidrs | default list) -}}{{- if not (has . $cidrs) -}}{{- $cidrs = append $cidrs . -}}{{- end -}}{{- end -}}
{{- if and (not $cidrs) (not (hasPrefix "https://" $upstream.url)) -}}
{{- fail "modelGateway.upstream.cidr is required" -}}
{{- end -}}
{{- if $cidrs -}}
- to: [{{ range $i, $cidr := $cidrs }}{{ if $i }}, {{ end }}{ipBlock: {cidr: {{ $cidr | quote }}}}{{ end }}]
  ports: [{protocol: TCP, port: {{ required "modelGateway.upstream.port is required" $upstream.port }}}]
{{- end -}}
{{- end -}}
{{- end -}}
