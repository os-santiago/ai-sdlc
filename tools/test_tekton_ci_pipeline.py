"""Render and validate the reviewed Tekton task catalog and its run tool."""
import argparse
import base64
import contextlib
import copy
import functools
import hashlib
import inspect
import io
import ipaddress
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time
import unittest
import urllib.parse
from unittest.mock import Mock, patch

import yaml

import tekton_ci_install as tekton
import tekton_ci_run as runner
import vuln_disposition as disposition_tool

PROJECT = tekton.DESIRED / 'projects/quarkus-super-heroes.json'
PROJECTS_DIR = tekton.DESIRED / 'projects'
SHA = 'ae00455c01a7a50d89ae8f1db99483abd27abe25'
FETCH_TASKS = {'source-checkout', 'maven-dependencies', 'npm-lock-update', 'dependency-audit'}
OVERLAY_PIPELINE = 'ai-sdlc-maven-dependency-overlay'
CACHE_PIPELINE = 'ai-sdlc-maven-dependency-cache'
OVERLAY_VECTORS = tekton.ROOT / 'runtime/k8s/internal/project/testdata/overlay-artifacts.json'


@functools.lru_cache(maxsize=1)
def _documents_template():
    docs = []
    for name in tekton.CI_FILES:
        docs.extend(d for d in yaml.safe_load_all((tekton.CI_DIR / name).read_text()) if d)
    return tuple(docs)


def documents():
    return copy.deepcopy(list(_documents_template()))


def by_kind(kind):
    return {d['metadata']['name']: copy.deepcopy(d) for d in _documents_template() if d['kind'] == kind}


def containers(task):
    template = task['spec'].get('stepTemplate', {})
    for container in task['spec']['steps']:
        merged = dict(template, **container)
        merged['securityContext'] = dict(template.get('securityContext', {}), **container.get('securityContext', {}))
        yield 'step', merged
    for sidecar in task['spec'].get('sidecars', []):
        yield 'sidecar', sidecar


def step(task, name):
    return copy.deepcopy(next(s for d in _documents_template()
                              if d['kind'] == 'Task' and d['metadata']['name'] == task
                              for s in d['spec']['steps'] if s['name'] == name))


def execute(text, env, path_prefix=''):
    """Run a reviewed script with the interpreter its shebang names."""
    interpreter = 'bash' if text.startswith('#!/bin/bash') else 'sh'
    return subprocess.run([interpreter, '-c', text], env=dict(env, PATH=path_prefix + '/usr/local/bin:/usr/bin:/bin'),
                          capture_output=True, text=True, timeout=60)


def isolated(text, directory):
    """The script with its /tmp files moved into a test's own directory, so
    concurrent test runs never share a listing or log."""
    Path(directory, 'tmp').mkdir(exist_ok=True)
    return text.replace('/tmp/', str(directory) + '/tmp/')


def go_marshal_string(value):
    """Encode a string exactly as Go's encoding/json does (HTML escaping on)."""
    out = ['"']
    for ch in value:
        if ch == '"':
            out.append('\\"')
        elif ch == '\\':
            out.append('\\\\')
        elif ch == '\n':
            out.append('\\n')
        elif ch == '\r':
            out.append('\\r')
        elif ch == '\t':
            out.append('\\t')
        elif ord(ch) < 0x20 or ch in '<>&\u2028\u2029':
            out.append('\\u%04x' % ord(ch))
        else:
            out.append(ch)
    return ''.join(out) + '"'


def termination_message(summary):
    """The step's termination message bytes as Tekton writes them for one result."""
    return ('[{"key":"summary","value":' + go_marshal_string(summary) + ',"type":1},'
            '{"key":"StartedAt","value":"2026-11-27T21:18:36.996Z","type":3}]').encode()


def kind_nodes_module():
    import kind_nodes
    return kind_nodes


class GoMarshalEmulationTests(unittest.TestCase):
    def test_emulation_matches_known_go_output(self):
        # Reference encodings of encoding/json.Marshal for these strings.
        self.assertEqual(go_marshal_string('a"b\\c<d>&e\n'), '"a\\"b\\\\c\\u003cd\\u003e\\u0026e\\n"')
        self.assertEqual(go_marshal_string('\u2028\u00e9'), '"\\u2028\u00e9"')


class ManifestTests(unittest.TestCase):
    def test_inventory_and_namespace_scope(self):
        kinds = sorted((d['kind'], d['metadata']['name']) for d in documents())
        self.assertEqual(kinds, sorted([
            ('Namespace', 'ai-sdlc-ci'), ('ServiceAccount', 'ai-sdlc-ci-runner'),
            ('ServiceAccount', 'default'), ('NetworkPolicy', 'ai-sdlc-ci-default-deny'), ('ResourceQuota', 'ai-sdlc-ci-candidate-pods'), ('ResourceQuota', 'ai-sdlc-ci-fetch-pods'),
            ('PriorityClass', 'ai-sdlc-ci-candidate'),
            ('ValidatingAdmissionPolicy', 'ai-sdlc-ci-pipelineruns'), ('ValidatingAdmissionPolicyBinding', 'ai-sdlc-ci-pipelineruns'),
            ('ValidatingAdmissionPolicy', 'ai-sdlc-ci-pipelinerun-labels'),
            ('ValidatingAdmissionPolicyBinding', 'ai-sdlc-ci-pipelinerun-labels'),
            ('ValidatingAdmissionPolicy', 'ai-sdlc-ci-candidate-configmaps'),
            ('ValidatingAdmissionPolicyBinding', 'ai-sdlc-ci-candidate-configmaps'),
            ('ValidatingAdmissionPolicy', 'ai-sdlc-ci-candidate-configmap-deletes'),
            ('ValidatingAdmissionPolicyBinding', 'ai-sdlc-ci-candidate-configmap-deletes'),
            ('ValidatingAdmissionPolicy', 'ai-sdlc-ci-taskrun-step-images'),
            ('ValidatingAdmissionPolicyBinding', 'ai-sdlc-ci-taskrun-step-images'),
            ('ValidatingAdmissionPolicy', 'ai-sdlc-ci-taskrun-task-labels'),
            ('ValidatingAdmissionPolicyBinding', 'ai-sdlc-ci-taskrun-task-labels'),
            ('NetworkPolicy', 'ai-sdlc-ci-fetch-dns'), ('NetworkPolicy', 'ai-sdlc-ci-fetch-https'),
            ('NetworkPolicy', 'ai-sdlc-ci-dependency-proxy'), ('NetworkPolicy', 'ai-sdlc-ci-registry'),
            ('NetworkPolicy', 'ai-sdlc-ci-repository-manager'),
            ('Task', 'oci-image-append'), ('Task', 'source-checkout'), ('Task', 'apply-candidate'), ('Task', 'maven-build-test'), ('Task', 'maven-dependencies'),
            ('Task', 'npm-lock-update'), ('Task', 'dependency-audit'), ('Task', 'maven-dependency-overlay'),
            ('Task', 'dependency-overlay-claim'), ('Task', 'maven-update'), ('Task', 'maven-dependency-disposition')]
            + [('Pipeline', p) for p in tekton.PIPELINES]))
        for doc in documents():
            if doc['kind'] not in ('Namespace', 'ValidatingAdmissionPolicy', 'ValidatingAdmissionPolicyBinding', 'PriorityClass'):
                self.assertEqual(doc['metadata']['namespace'], 'ai-sdlc-ci', doc['metadata']['name'])
        for account in by_kind('ServiceAccount').values():
            self.assertIs(account['automountServiceAccountToken'], False, account['metadata']['name'])
        binding = by_kind('ValidatingAdmissionPolicyBinding')['ai-sdlc-ci-pipelineruns']['spec']
        self.assertEqual((binding['validationActions'], binding['matchResources']['namespaceSelector']),
                         (['Deny'], {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-ci'}}))
        policy = by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelineruns']['spec']
        self.assertEqual(policy['failurePolicy'], 'Fail')
        rules = ' '.join(v['expression'] for v in policy['validations'])
        for pipeline in tekton.PIPELINES:
            self.assertIn(pipeline, rules)
        self.assertIn("'ai-sdlc-ci-runner'", rules)
        self.assertIn("object.metadata.labels.exists(k, k in ['ai-sdlc.io/ci-egress', 'tekton.dev/task'])", rules,
                      'labels propagate to pods; tekton.dev/task marks the Task label merge')
        self.assertIn('s.metadata.labels', rules)
        self.assertIn('request.userInfo.groups', rules, 'cache writers are administrators')
        self.assertIn("['accessModes', 'resources']", rules, 'source claims allow no selector, class, data source or volume')
        self.assertIn("['automountServiceAccountToken', 'securityContext', 'runtimeClassName', 'priorityClassName', 'dnsPolicy', 'dnsConfig']", rules,
                      'pod template allowlist')
        # Per-task name resolution is loopback only (issue 1198).
        self.assertIn("s.podTemplate.dnsPolicy == 'None'", rules)
        self.assertIn("s.podTemplate.dnsConfig == {'nameservers': ['127.0.0.1']}", rules)
        self.assertIn('has(s.podTemplate.dnsPolicy) == has(s.podTemplate.dnsConfig)', rules)
        self.assertIn("['name', 'computeResources']", rules, 'step and sidecar overrides')
        self.assertIn('readOnly == true', rules)
        namespace = by_kind('Namespace')['ai-sdlc-ci']['metadata']['labels']
        self.assertEqual(namespace['pod-security.kubernetes.io/enforce'], 'restricted')
        self.assertIs(by_kind('ServiceAccount')['ai-sdlc-ci-runner']['automountServiceAccountToken'], False)

    def test_egress_label_cannot_change_on_update(self):
        policy = by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelinerun-labels']['spec']
        self.assertEqual(policy['matchConstraints']['resourceRules'][0]['operations'], ['UPDATE'])
        self.assertEqual([v['expression'] for v in policy['validations']],
                         ['variables.egress == variables.oldEgress', 'variables.task == variables.oldTask'])
        binding = by_kind('ValidatingAdmissionPolicyBinding')['ai-sdlc-ci-pipelinerun-labels']['spec']
        self.assertEqual((binding['policyName'], binding['validationActions']), ('ai-sdlc-ci-pipelinerun-labels', ['Deny']))

    def test_configmaps_in_the_ci_namespace_are_only_immutable_candidates(self):
        policy = by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-candidate-configmaps']['spec']
        self.assertEqual(policy['matchConstraints']['resourceRules'], [{'apiGroups': [''], 'apiVersions': ['*'],
                                                                        'operations': ['CREATE', 'UPDATE'], 'resources': ['configmaps']}])
        # The root CA bundle is exempt only for its publisher; the CEL verdicts
        # are in runtime/k8s/internal/tektontasks/admission_cel_test.go.
        self.assertEqual({c['name']: c['expression'] for c in policy['matchConditions']}, {
            'not-root-ca-publisher': "!(object.metadata.name == 'kube-root-ca.crt' && request.userInfo.username in "
                                     "['system:serviceaccount:kube-system:root-ca-cert-publisher', 'system:kube-controller-manager'])",
            'not-cluster-admin': "!request.userInfo.groups.exists(g, g in ['system:masters', 'kubeadm:cluster-admins'])"})
        rules = ' '.join(v['expression'] for v in policy['validations'])
        for required in ('^ai-sdlc-candidate-[0-9a-f]{16}-[0-9a-z]{6}$', 'object.immutable == true', '!has(object.binaryData)',
                         'object.data.size() == 2', "'ai-sdlc.io/candidate'"):
            self.assertIn(required, rules)
        binding = by_kind('ValidatingAdmissionPolicyBinding')['ai-sdlc-ci-candidate-configmaps']['spec']
        self.assertEqual((binding['policyName'], binding['validationActions']), ('ai-sdlc-ci-candidate-configmaps', ['Deny']))
        self.assertEqual(binding['matchResources'], {'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-ci'}}})

    def test_configmap_deletes_in_the_ci_namespace_remove_only_candidates(self):
        # The execution controller's Role may delete ConfigMaps there; RBAC
        # cannot name them in advance, so admission limits deletes to candidates.
        policy = by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-candidate-configmap-deletes']['spec']
        self.assertEqual(policy['failurePolicy'], 'Fail')
        self.assertEqual(policy['matchConstraints']['resourceRules'], [{'apiGroups': [''], 'apiVersions': ['*'],
                                                                        'operations': ['DELETE'], 'resources': ['configmaps']}])
        # Exact expressions; their CEL verdicts are tested in
        # runtime/k8s/internal/tektontasks/admission_cel_test.go.
        self.assertEqual({c['name']: c['expression'] for c in policy['matchConditions']}, {
            'not-kube-system-controller': "!request.userInfo.username.startsWith('system:serviceaccount:kube-system:') && "
                                          "request.userInfo.username != 'system:kube-controller-manager'",
            'not-cluster-admin': "!request.userInfo.groups.exists(g, g in ['system:masters', 'kubeadm:cluster-admins'])"})
        self.assertEqual([v['expression'] for v in policy['validations']], [
            "oldObject.metadata.name.matches('^ai-sdlc-candidate-[0-9a-f]{16}-[0-9a-z]{6}$') && "
            "has(oldObject.metadata.labels) && 'ai-sdlc.io/candidate' in oldObject.metadata.labels && "
            "oldObject.metadata.labels['ai-sdlc.io/candidate'] == 'true'"])
        binding = by_kind('ValidatingAdmissionPolicyBinding')['ai-sdlc-ci-candidate-configmap-deletes']['spec']
        self.assertEqual((binding['policyName'], binding['validationActions']), ('ai-sdlc-ci-candidate-configmap-deletes', ['Deny']))
        self.assertEqual(binding['matchResources'], {'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-ci'}}})

    def test_candidate_and_fetch_pods_fit_beside_the_measured_node_baseline(self):
        quotas = by_kind('ResourceQuota')
        candidate, fetch = quotas['ai-sdlc-ci-candidate-pods']['spec'], quotas['ai-sdlc-ci-fetch-pods']['spec']
        self.assertEqual(candidate['scopeSelector']['matchExpressions'],
                         [{'scopeName': 'PriorityClass', 'operator': 'In', 'values': ['ai-sdlc-ci-candidate']}])
        self.assertEqual(fetch['scopeSelector']['matchExpressions'],
                         [{'scopeName': 'PriorityClass', 'operator': 'NotIn', 'values': ['ai-sdlc-ci-candidate']}])
        priority = by_kind('PriorityClass')['ai-sdlc-ci-candidate']
        self.assertEqual((priority['value'], priority['preemptionPolicy'], priority['globalDefault']), (0, 'Never', False))
        pods = json.loads((tekton.ROOT / 'runtime/k8s/deploy/local/offline-runtime/kubelet-pods.json').read_text())['podPidsLimit']
        node_limit, baseline_peak, fetch_peak = 2048, 1100, 150  # measured on the existing kind nodes and a Maven pod with tests
        total = baseline_peak + int(candidate['hard']['pods']) * pods + int(fetch['hard']['pods']) * fetch_peak
        self.assertLessEqual(total, node_limit, total)
        self.assertIn('podPidsLimit: %d' % pods, (tekton.ROOT / 'runtime/k8s/deploy/local/kind.yaml').read_text())
        rules = ' '.join(v['expression'] for v in by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelineruns']['spec']['validations'])
        self.assertIn("s.podTemplate.priorityClassName == 'ai-sdlc-ci-candidate'", rules, 'build-test must use the candidate quota')
        # Only build-test may claim the single candidate slot: a checkout or
        # npm task with the class would hold it without running candidate code.
        flat = ' '.join(' '.join(v['expression'] for v in by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelineruns']['spec']['validations']).split())
        self.assertIn("(s.podTemplate.priorityClassName == 'ai-sdlc-ci-candidate' && "
                      "object.spec.pipelineRef.name in ['ai-sdlc-maven-build-test', 'ai-sdlc-maven-build-test-browser', 'ai-sdlc-maven-image'] "
                      "&& s.pipelineTaskName == 'build-test')", flat)

    def test_every_container_is_pinned_non_root_and_unprivileged(self):
        for task in by_kind('Task').values():
            for _, container in containers(task):
                where = task['metadata']['name'] + '/' + container['name']
                image = container['image']
                if image == tekton.STEP_IMAGE_REFERENCE:
                    # The maven step's reviewed image parameter: its default
                    # and every pipeline value are pinned
                    # (test_step_image_is_a_reviewed_pinned_parameter).
                    self.assertEqual(container['name'], 'maven', where)
                    image = next(p['default'] for p in task['spec']['params'] if p['name'] == 'step-image')
                self.assertRegex(image, tekton.PINNED_IMAGE.pattern, where)
                context = container['securityContext']
                self.assertIs(context.get('runAsNonRoot'), True, where)
                self.assertGreater(context.get('runAsUser', 0), 0, where)
                self.assertIs(context.get('allowPrivilegeEscalation'), False, where)
                self.assertIs(context.get('readOnlyRootFilesystem'), True, where)
                self.assertNotIn('privileged', context, where)
                self.assertEqual(context.get('capabilities'), {'drop': ['ALL']}, where)
                self.assertEqual(context.get('seccompProfile'), {'type': 'RuntimeDefault'}, where)
                self.assertIn('limits', container.get('computeResources', {}), where)
                self.assertNotIn('envFrom', container, where)
                for env in container.get('env', []):
                    self.assertNotIn('valueFrom', env, where + ': no Secret or API-derived values')

    def test_step_image_is_a_reviewed_pinned_parameter(self):
        # #992: the maven step of both Maven tasks runs in step-image, which
        # defaults to the Maven image; only the -browser pipelines set it, to
        # the pinned Playwright image, and no pipeline lets a run set it.
        tasks, pipelines = by_kind('Task'), by_kind('Pipeline')
        for name in ('maven-build-test', 'maven-dependencies', 'maven-update'):
            spec = tasks[name]['spec']
            param = next(p for p in spec['params'] if p['name'] == 'step-image')
            self.assertEqual((param['type'], param['default']), ('string', tekton.MAVEN_IMAGE), name)
            self.assertEqual([s['name'] for s in spec['steps'] if s['image'] == tekton.STEP_IMAGE_REFERENCE], ['maven'], name)
            if name != 'maven-update':  # its edit and summarize steps run in the pinned Python image
                self.assertEqual({s['image'] for s in spec['steps'] if s['name'] != 'maven'}, {tekton.MAVEN_IMAGE}, name)
            env = {e['name']: e['value'] for e in step(name, 'maven')['env']}
            self.assertEqual((env['PLAYWRIGHT_BROWSERS_PATH'], env['PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD']), ('/ms-playwright', '1'), name)
            # The Playwright driver and the Chromium profile go to /tmp.
            self.assertEqual(next(v for v in spec['volumes'] if v['name'] == 'tmp')['emptyDir'], {'sizeLimit': '4Gi'}, name)
        for name in tekton.PIPELINES:
            spec = pipelines[name]['spec']
            self.assertNotIn('step-image', {p['name'] for p in spec['params']}, name + ': a run must not choose the image')
            set_images = {(t['taskRef']['name'], p['value']) for t in spec['tasks'] for p in t.get('params', []) if p['name'] == 'step-image'}
            if name == 'ai-sdlc-maven-build-test-browser':
                self.assertEqual(set_images, {('maven-build-test', tekton.BROWSER_IMAGE)})
            elif name in ('ai-sdlc-maven-dependencies-browser', CACHE_PIPELINE):
                self.assertEqual(set_images, {('maven-dependencies', tekton.BROWSER_IMAGE)})
            elif name == 'ai-sdlc-maven-update-browser':
                self.assertEqual(set_images, {('maven-update', tekton.BROWSER_IMAGE)})
            else:
                self.assertEqual(set_images, set(), name)
        # A browser pipeline is its plain pipeline plus the pinned image.
        for plain in ('ai-sdlc-maven-build-test', 'ai-sdlc-maven-dependencies', 'ai-sdlc-maven-update'):
            browser = copy.deepcopy(pipelines[plain + '-browser'])
            for task in browser['spec']['tasks']:
                task['params'] = [p for p in task.get('params', []) if p['name'] != 'step-image'] or task.get('params')
                if not task['params']:
                    del task['params']
            browser['metadata']['name'] = plain
            browser['spec']['description'] = pipelines[plain]['spec']['description']
            self.assertEqual(browser, pipelines[plain], plain)
        policy = by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-taskrun-step-images']['spec']
        self.assertEqual(policy['failurePolicy'], 'Fail')
        self.assertEqual(policy['matchConstraints']['resourceRules'], [{'apiGroups': ['tekton.dev'], 'apiVersions': ['*'],
                                                                        'operations': ['CREATE', 'UPDATE'], 'resources': ['taskruns']}])
        self.assertNotIn('matchConditions', policy, 'no identity is exempt')
        [rule] = [v['expression'] for v in policy['validations']]
        self.assertEqual(sorted(re.findall(r"'([^']*@sha256:[^']*)'", rule)), sorted(tekton.STEP_IMAGES))
        binding = by_kind('ValidatingAdmissionPolicyBinding')['ai-sdlc-ci-taskrun-step-images']['spec']
        self.assertEqual((binding['policyName'], binding['validationActions'], binding['matchResources']),
                         ('ai-sdlc-ci-taskrun-step-images', ['Deny'], {'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-ci'}}}))
        runs = ' '.join(v['expression'] for v in by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelineruns']['spec']['validations'])
        self.assertIn("p.name != 'step-image'", runs, 'a run cannot set step-image')

    def test_tasks_mount_only_bounded_empty_dirs(self):
        for name, task in by_kind('Task').items():
            for volume in task['spec'].get('volumes', []):
                if (name, volume['name']) == ('oci-image-append', 'registry-auth'):
                    continue
                self.assertEqual(set(volume) - {'name'}, {'emptyDir'}, name)
                self.assertIn('sizeLimit', volume['emptyDir'])

    def test_only_the_push_and_attach_steps_mount_the_registry_credential(self):
        # The one Secret in the catalog: the delivery registry push
        # credential, as a Docker config file, read-only, in the push and
        # attach steps alone; the layer step reads the candidate-written
        # workspace and the sbom step runs syft over the pulled image.
        task = by_kind('Task')['oci-image-append']['spec']
        secret = next(v for v in task['volumes'] if v['name'] == 'registry-auth')
        self.assertEqual(secret, {'name': 'registry-auth', 'secret': {
            'secretName': 'ai-sdlc-registry-push', 'defaultMode': 0o440,
            'items': [{'key': '.dockerconfigjson', 'path': 'config.json'}]}})
        mounts = {s['name']: [m for m in s.get('volumeMounts', []) if m['name'] == 'registry-auth'] for s in task['steps']}
        auth = [{'name': 'registry-auth', 'mountPath': '/registry-auth', 'readOnly': True}]
        self.assertEqual(mounts, {'layer': [], 'push': auth, 'sbom': [], 'normalize': [], 'attach': auth})
        self.assertEqual([s['name'] for s in task['steps']], ['layer', 'push', 'sbom', 'normalize', 'attach'])
        for name in ('sbom', 'normalize'):
            self.assertNotIn('DOCKER_CONFIG', json.dumps(step('oci-image-append', name)), name)
            self.assertNotIn('registry-auth', json.dumps(step('oci-image-append', name)), name)
        self.assertNotIn('registry-auth', json.dumps(task['stepTemplate']))
        self.assertEqual({w['name']: w.get('readOnly') for w in task['workspaces']}, {'source': True})
        for name, other in by_kind('Task').items():
            if name != 'oci-image-append':
                self.assertNotIn('secret', json.dumps(other['spec'].get('volumes', [])), name)

    def test_parameters_never_reach_script_text(self):
        # Parameters enter through env or argv; script substitution would let
        # a value inject shell syntax.
        for task in by_kind('Task').values():
            for _, container in containers(task):
                self.assertNotRegex(container.get('script', ''), r'\$\((params|workspaces|results)\.', task['metadata']['name'])

    def test_pipelines_reference_reviewed_tasks_with_declared_inputs(self):
        tasks = by_kind('Task')
        self.assertEqual(set(by_kind('Pipeline')), set(tekton.PIPELINES))
        for pipeline in by_kind('Pipeline').values():
            spec = pipeline['spec']
            params = {p['name'] for p in spec['params']}
            workspaces = {w['name'] for w in spec['workspaces']}
            overlay = pipeline['metadata']['name'] == OVERLAY_PIPELINE
            cache = pipeline['metadata']['name'] == CACHE_PIPELINE
            # Every pipeline but the overlay and cache ones starts from a
            # checkout; the overlay pipeline reads no repository at all, and
            # the cache pipeline prepares its work claim first.
            self.assertEqual(spec['tasks'][0]['taskRef'], {'name': 'dependency-overlay-claim' if overlay or cache else 'source-checkout'})
            for entry in spec['tasks']:
                self.assertEqual(set(entry['taskRef']), {'name'}, 'installed tasks only, no resolvers or bundles')
                task = tasks[entry['taskRef']['name']]['spec']
                declared = {p['name']: p for p in task.get('params', [])}
                self.assertLessEqual({p['name'] for p in entry.get('params', [])}, set(declared))
                required = {name for name, p in declared.items() if 'default' not in p}
                self.assertLessEqual(required, {p['name'] for p in entry.get('params', [])})
                for param in entry.get('params', []):
                    for reference in re.findall(r'\$\(params\.([a-z0-9-]+)', json.dumps(param['value'])):
                        self.assertIn(reference, params)
                bound = {w['name'] for w in entry.get('workspaces', [])}
                self.assertLessEqual({w['name'] for w in task.get('workspaces', []) if not w.get('optional')}, bound)
                self.assertLessEqual(bound, {w['name'] for w in task.get('workspaces', [])})
                for w in entry.get('workspaces', []):
                    # Tekton refuses an optional pipeline workspace bound to a required task workspace.
                    if next(p for p in spec['workspaces'] if p['name'] == w['workspace']).get('optional'):
                        self.assertTrue(next(t for t in task['workspaces'] if t['name'] == w['name']).get('optional'), w)
                self.assertLessEqual({w['workspace'] for w in entry.get('workspaces', [])}, workspaces)
            candidate = any(w['name'] == 'candidate' for w in spec['workspaces'])
            image = pipeline['metadata']['name'] == 'ai-sdlc-maven-image'
            self.assertEqual({r['name'] for r in spec['results']}, {'summary', 'claim'} if overlay else {'claim'} if cache else
                             {'commit', 'summary'} | ({'tree', 'candidate-sha256'} if candidate else set())
                             | ({'image', 'sbom', 'sbom-sha256', 'sbom-components'} if image else set()))
            # Only the image pipeline reaches the push task, and only after
            # the sandboxed build.
            uses_push = [t['name'] for t in spec['tasks'] if t['taskRef']['name'] == 'oci-image-append']
            self.assertEqual(uses_push, ['image'] if image else [], pipeline['metadata']['name'])
            # npm resolves URL specs and lockfile hosts from the diff under the
            # fetch egress; it takes no candidate until proxy-only egress.
            self.assertEqual(candidate, pipeline['metadata']['name'] in ('ai-sdlc-maven-build-test', 'ai-sdlc-maven-build-test-browser'),
                             pipeline['metadata']['name'])
            if candidate:
                apply = next(t for t in spec['tasks'] if t['name'] == 'apply')
                self.assertEqual(apply['when'], [{'input': '$(workspaces.candidate.bound)', 'operator': 'in', 'values': ['true']}])
                self.assertEqual(next(w for w in spec['workspaces'] if w['name'] == 'candidate'), {'name': 'candidate', 'optional': True})
        build = {w['name']: w for w in tasks['maven-build-test']['spec']['workspaces']}
        self.assertIs(build['maven-cache']['readOnly'], True, 'candidate code never writes the shared cache')
        self.assertNotIn('readOnly', {w['name']: w for w in tasks['maven-dependencies']['spec']['workspaces']}['maven-cache'])

    def test_build_test_and_dependencies_share_services_gate_and_summary(self):
        build, deps = by_kind('Task')['maven-build-test']['spec'], by_kind('Task')['maven-dependencies']['spec']
        for key in ('sidecars', 'volumes', 'stepTemplate'):
            self.assertEqual(build[key], deps[key], key)
        for name in ('egress-gate', 'summarize'):
            self.assertEqual(step('maven-build-test', name), step('maven-dependencies', name), name)
        self.assertEqual([s['name'] for s in build['steps']], ['egress-gate', 'maven', 'summarize'])
        self.assertNotIn('onError', build['steps'][0], 'a failed gate stops the task before Maven')
        self.assertEqual(build['steps'][1]['onError'], 'continue', 'the summary step must still publish a result')
        self.assertIn(' -o ', step('maven-build-test', 'maven')['script'], 'build-test is offline')
        self.assertIn('maven.repo.local.tail', step('maven-build-test', 'maven')['script'])
        self.assertIn('-Dmaven.test.failure.ignore=true', step('maven-dependencies', 'maven')['script'])

    def test_network_policy_denies_by_default_and_fetch_tasks_get_dns_and_public_https_only(self):
        policies = by_kind('NetworkPolicy')
        self.assertEqual(policies['ai-sdlc-ci-default-deny']['spec'], {'podSelector': {}, 'policyTypes': ['Ingress', 'Egress']})
        for name, task in by_kind('Task').items():
            labels = task['metadata']['labels']
            if name in FETCH_TASKS:
                self.assertEqual(labels.get('ai-sdlc.io/ci-egress'), 'fetch', name)
            elif name == 'oci-image-append':
                self.assertEqual(labels.get('ai-sdlc.io/ci-egress'), 'registry', name)
            elif name in ('maven-dependency-overlay', 'maven-update', 'maven-dependency-disposition'):
                # Trusted inputs only (coordinates, no repository; or a
                # trusted revision with a deterministic edit or listing):
                # the repository manager alone.
                self.assertEqual(labels.get('ai-sdlc.io/ci-egress'), 'repository-manager', name)
            elif name == 'dependency-overlay-claim':
                # The sealer tasks: the Kubernetes API alone (the chart's
                # ai-sdlc-ci-kube-api policy, tools/test_helm.py).
                self.assertEqual(labels.get('ai-sdlc.io/ci-egress'), 'kube-api', name)
            else:
                self.assertNotIn('ai-sdlc.io/ci-egress', labels, name + ' runs candidate code with no network')
        ports = set()
        for name in ('ai-sdlc-ci-fetch-dns', 'ai-sdlc-ci-fetch-https'):
            spec = policies[name]['spec']
            self.assertEqual(spec['policyTypes'], ['Egress'])
            self.assertNotIn('ingress', spec)
            self.assertEqual(spec['podSelector'], {'matchLabels': {'ai-sdlc.io/ci-egress': 'fetch'}})
            for rule in spec['egress']:
                ports |= {(p['protocol'], p['port']) for p in rule['ports']}
        self.assertEqual(ports, {('UDP', 53), ('TCP', 53), ('TCP', 443)})
        https = policies['ai-sdlc-ci-fetch-https']['spec']['egress'][0]['to'][0]['ipBlock']
        excluded = [ipaddress.ip_network(c) for c in https['except']]
        for address in ('10.96.0.1', '10.244.0.5', '172.18.0.2', '192.168.1.1', '169.254.169.254', '127.0.0.1', '100.64.0.1'):
            self.assertTrue(any(ipaddress.ip_address(address) in n for n in excluded), address)
        self.assertEqual(https['cidr'], '0.0.0.0/0')
        # The proxy contract: only the proxy pods (Maven, npm) and DNS, and no
        # task carries the label until the proxy is installed.
        proxy = policies['ai-sdlc-ci-dependency-proxy']['spec']
        self.assertEqual(proxy['podSelector'], {'matchLabels': {'ai-sdlc.io/ci-egress': 'dependency-proxy'}})
        self.assertEqual(proxy['egress'][0]['to'], [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-dependencies'}},
                                                     'podSelector': {'matchLabels': {'app.kubernetes.io/component': 'dependency-proxy'}}}])
        self.assertEqual({p['port'] for p in proxy['egress'][0]['ports']}, {8080, 8081})
        self.assertEqual(len(proxy['egress']), 1, 'no DNS: callers pass the proxy cluster IP')
        # The repository manager contract: only the in-cluster manager pods on
        # 8081, no DNS (callers use the published cluster IP); only the
        # overlay resolution and the maven-update tasks carry the label.
        self.assertEqual(policies['ai-sdlc-ci-repository-manager']['spec'], {
            'podSelector': {'matchLabels': {'ai-sdlc.io/ci-egress': 'repository-manager'}}, 'policyTypes': ['Egress'],
            'egress': [{'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-dependencies'}},
                                'podSelector': {'matchLabels': {'app.kubernetes.io/component': 'repository-manager'}}}],
                        'ports': [{'protocol': 'TCP', 'port': 8081}]}]})
        # The image push: the delivery registry pods on TCP 5000 only, no DNS.
        self.assertEqual(policies['ai-sdlc-ci-registry']['spec'], {
            'podSelector': {'matchLabels': {'ai-sdlc.io/ci-egress': 'registry'}}, 'policyTypes': ['Egress'],
            'egress': [{'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-delivery'}},
                                'podSelector': {'matchLabels': {'app.kubernetes.io/component': 'delivery-registry'}}}],
                        'ports': [{'protocol': 'TCP', 'port': 5000}]}]})

    def test_sidecars_start_only_when_requested_and_bind_loopback(self):
        for sidecar in by_kind('Task')['maven-build-test']['spec']['sidecars']:
            self.assertIn('127.0.0.1', sidecar['script'], sidecar['name'])
            self.assertIn('readinessProbe', sidecar)
            self.assertFalse(any('PASSWORD' in e['name'] for e in sidecar.get('env', [])))

    def test_sidecar_scripts_have_no_long_running_idle_branch(self):
        # Issue #1172: Tekton stops a sidecar by swapping in its nop image; a
        # nop image with a shell (OpenShift Pipelines) reruns the script, and an
        # idle branch (sleep) then held the pod Running, and its CI pod quota,
        # until activeDeadlineSeconds. Every sidecar of every catalog Task must
        # exit at once when its service is not selected, and when its service
        # is selected but the service binary is absent (the nop image).
        sidecars = [(name, s) for name, task in by_kind('Task').items() for s in task['spec'].get('sidecars', [])]
        self.assertTrue(sidecars)
        with tempfile.TemporaryDirectory() as directory:
            empty = str(Path(directory, 'empty-bin'))
            os.mkdir(empty)
            for task, sidecar in sidecars:
                label = task + '/' + sidecar['name']
                script = sidecar['script']
                self.assertNotRegex(script, r'\bsleep\b|\bwhile\b|\buntil\b|\btail\s+-f\b|\bwait\b', label)
                self.assertIn('SERVICES', script, label)
                # A probe on a sidecar that does not run its service passes.
                probe = sidecar['readinessProbe']['exec']['command']
                for services in ('', 'other', sidecar['name'] + 'x'):
                    env = {'SERVICES': services, 'HOME': directory}
                    started = time.monotonic()
                    result = execute(script, env)
                    self.assertEqual(result.returncode, 0, (label, services, result.stderr))
                    self.assertLess(time.monotonic() - started, 5, label)
                    self.assertEqual(subprocess.run(probe, env=dict(env, PATH='/usr/bin:/bin'),
                                                    capture_output=True, timeout=10).returncode, 0, label)
                # Selected, but on a nop image without the service binary.
                result = subprocess.run([shutil.which('sh'), '-c', script],
                                        env={'SERVICES': 'a,' + sidecar['name'] + ',b', 'PATH': empty},
                                        capture_output=True, text=True, timeout=10)
                self.assertEqual(result.returncode, 0, (label, result.stderr))
                self.assertIn('sidecar stopped', result.stderr, label)

    def test_selected_sidecar_execs_its_service(self):
        # The nop-image guard must not weaken a normal start: with the service
        # binary on PATH, the selected branch execs it with the reviewed
        # loopback arguments (the stub's own exit status comes back, not the
        # guard's exit 0).
        services = {'postgres': 'docker-entrypoint.sh', 'mongodb': 'mongod'}
        sidecars = [(name, s) for name, task in by_kind('Task').items() for s in task['spec'].get('sidecars', [])]
        self.assertEqual({s['name'] for _, s in sidecars}, set(services))
        with tempfile.TemporaryDirectory() as directory:
            stubs = Path(directory, 'bin')
            stubs.mkdir()
            record = Path(directory, 'args')
            for binary in services.values():
                stub = stubs / binary
                stub.write_text('#!/bin/sh\nprintf "%s\\n" "$0" "$@" > "$RECORD"\nexit 7\n')
                stub.chmod(0o755)
            for task, sidecar in sidecars:
                label = task + '/' + sidecar['name']
                record.unlink(missing_ok=True)
                result = execute(sidecar['script'], {'SERVICES': 'a,' + sidecar['name'] + ',b', 'RECORD': str(record)},
                                 path_prefix=str(stubs) + ':')
                self.assertEqual(result.returncode, 7, (label, result.stderr))
                self.assertNotIn('sidecar stopped', result.stderr, label)
                argv = record.read_text().splitlines()
                self.assertEqual(Path(argv[0]).name, services[sidecar['name']], label)
                self.assertTrue(any('127.0.0.1' in a for a in argv[1:]), (label, argv))
                if sidecar['name'] == 'postgres':
                    self.assertEqual(argv[1:3], ['postgres', '-c'], label)
                    self.assertIn('listen_addresses=127.0.0.1', argv, label)
                else:
                    self.assertEqual(argv[1:3], ['--bind_ip', '127.0.0.1'], label)


class ScriptTests(unittest.TestCase):
    """Run the reviewed scripts locally against input checks, stubs and synthetic reports."""

    def test_checkout_refuses_mutable_or_malformed_inputs_before_network(self):
        text = step('source-checkout', 'clone')['script']
        with tempfile.TemporaryDirectory() as directory:
            base = {'DESTINATION': directory + '/src', 'RESULT': directory + '/result', 'HOME': directory}
            for repository, revision in (('os-santiago/x', 'main'), ('os-santiago/x', SHA[:12]),
                                         ('os-santiago/x', SHA.upper()), ('../x', SHA), ('a/b;id', SHA),
                                         ('a/..', SHA), ('https://evil/x', SHA), ('os-santiago/x', SHA + '\nextra'),
                                         ('os-santiago/x\n../../y', SHA)):
                result = execute(text, dict(base, REPOSITORY=repository, REVISION=revision))
                self.assertEqual(result.returncode, 2, (repository, revision, result.stderr))
                self.assertFalse(Path(directory, 'src').exists())

    def apply_candidate(self, diff, digest=None):
        text = step('apply-candidate', 'apply')['script']
        directory = tempfile.mkdtemp()
        source = Path(directory, 'source')
        source.mkdir()
        git = lambda *a: subprocess.run(['git', '-C', str(source), *a], check=True, capture_output=True, text=True,
                                        env={'HOME': directory, 'GIT_CONFIG_NOSYSTEM': '1', 'PATH': '/usr/bin:/bin'})
        git('init', '-q')
        source.joinpath('A.java').write_text('class A {}\n')
        git('add', '-A')
        git('-c', 'user.name=t', '-c', 'user.email=t@e', 'commit', '-qm', 'base')
        candidate = Path(directory, 'candidate')
        candidate.mkdir()
        candidate.joinpath('candidate.diff').write_bytes(diff)
        candidate.joinpath('candidate.sha256').write_text(digest or hashlib.sha256(diff).hexdigest())
        result = execute(text, {'SOURCE': str(source), 'CANDIDATE': str(candidate), 'RESULT': directory + '/tree',
                                'DIGEST_RESULT': directory + '/digest', 'HOME': directory, 'GIT_CONFIG_NOSYSTEM': '1'})
        tree = Path(directory, 'tree').read_text() if Path(directory, 'tree').exists() else None
        return result, tree, source

    def test_apply_candidate_verifies_digest_and_paths_and_publishes_the_tree(self):
        good = b'--- a/A.java\n+++ b/A.java\n@@ -1 +1 @@\n-class A {}\n+class A { int x; }\n'
        result, tree, source = self.apply_candidate(good)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertRegex(tree, '^[0-9a-f]{40}$')
        self.assertEqual(source.joinpath('A.java').read_text(), 'class A { int x; }\n')
        self.assertEqual(Path(source.parent, 'digest').read_text(), hashlib.sha256(good).hexdigest())
        cases = {
            'digest mismatch': (good, '0' * 64, 'candidate diff digest mismatch'),
            'parent path': (b'--- a/../x\n+++ b/../x\n@@ -0,0 +1 @@\n+x\n', None, 'outside the tree'),
            'git metadata': (b'--- /dev/null\n+++ b/.git/hooks/pre-commit\n@@ -0,0 +1 @@\n+x\n', None, 'outside the tree'),
            'binary': (b'diff --git a/b.bin b/b.bin\nGIT binary patch\nliteral 1\nIcmZ?d00001\n\n', None, 'binary candidate changes'),
            'symlink': (b'diff --git a/l b/l\nnew file mode 120000\nindex 0000000..e69de29\n--- /dev/null\n+++ b/l\n@@ -0,0 +1 @@\n+/etc/passwd\n\\ No newline at end of file\n',
                        None, 'symbolic link or submodule'),
            'symlink index line': (b'diff --git a/l b/l\nindex 0000000..e69de29 120000\n--- a/l\n+++ b/l\n@@ -1 +1 @@\n-a\n+b\n', None, 'symbolic link or submodule'),
            'submodule': (b'diff --git a/m b/m\nnew file mode 160000\nindex 0000000..1111111\n--- /dev/null\n+++ b/m\n@@ -0,0 +1 @@\n+Subproject commit 1111111111111111111111111111111111111111\n',
                          None, 'symbolic link or submodule'),
            'does not apply': (b'--- a/A.java\n+++ b/A.java\n@@ -1 +1 @@\n-class B {}\n+class C {}\n', None, 'does not apply'),
            'size bound': (b'x' * (786432 + 1), None, 'exceeds 768 KiB'),
            'symlink deletion': (b'diff --git a/l b/l\ndeleted file mode 120000\nindex e69de29..0000000\n--- a/l\n+++ /dev/null\n@@ -1 +0,0 @@\n-x\n',
                                 None, 'adds, changes or deletes a symbolic link'),
        }
        for name, (diff, digest, message) in cases.items():
            result = self.apply_candidate(diff, digest)[0]
            self.assertEqual(result.returncode, 2, (name, result.stderr))
            self.assertIn(message, result.stderr, name)

    def test_apply_candidate_accepts_a_staged_rename(self):
        diff = (b'diff --git a/A.java b/Moved.java\nsimilarity index 100%\nrename from A.java\nrename to Moved.java\n')
        result, tree, source = self.apply_candidate(diff)
        self.assertEqual(result.returncode, 0, result.stderr)
        listed = subprocess.run(['git', '-C', str(source), 'ls-tree', '--name-only', tree], capture_output=True, text=True, check=True).stdout.split()
        self.assertEqual(listed, ['Moved.java'])
        delete_add = (b'diff --git a/A.java b/A.java\ndeleted file mode 100644\nindex 1111111..0000000\n--- a/A.java\n+++ /dev/null\n'
                      b'@@ -1 +0,0 @@\n-class A {}\n'
                      b'diff --git a/Moved.java b/Moved.java\nnew file mode 100644\nindex 0000000..1111111\n--- /dev/null\n+++ b/Moved.java\n'
                      b'@@ -0,0 +1 @@\n+class A {}\n')
        result, tree, source = self.apply_candidate(delete_add)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_apply_candidate_tree_includes_files_a_gitignore_in_the_diff_hides(self):
        diff = (b'diff --git a/.gitignore b/.gitignore\nnew file mode 100644\nindex 0000000..1111111\n--- /dev/null\n+++ b/.gitignore\n'
                b'@@ -0,0 +1 @@\n+Helper.java\n'
                b'diff --git a/Helper.java b/Helper.java\nnew file mode 100644\nindex 0000000..2222222\n--- /dev/null\n+++ b/Helper.java\n'
                b'@@ -0,0 +1 @@\n+class Helper {}\n')
        result, tree, source = self.apply_candidate(diff)
        self.assertEqual(result.returncode, 0, result.stderr)
        listed = subprocess.run(['git', '-C', str(source), 'ls-tree', '--name-only', tree], capture_output=True, text=True, check=True).stdout.split()
        self.assertEqual(sorted(listed), ['.gitignore', 'A.java', 'Helper.java'], 'the tree must describe what the build compiles')

    def apply_after_remount(self, diff, touch):
        """The checkout and apply run in different pods; remounting the
        source volume can rewrite every file's ctime (fsGroup ownership
        change, SELinux relabel). touch(source) emulates that between the
        checkout's index and the apply step."""
        text = step('apply-candidate', 'apply')['script']
        directory = tempfile.mkdtemp()
        source = Path(directory, 'source')
        source.mkdir()
        env = {'HOME': directory, 'GIT_CONFIG_NOSYSTEM': '1', 'PATH': '/usr/bin:/bin'}
        source.joinpath('A.java').write_text('class A {}\n')
        source.joinpath('B.java').write_text('class B {}\n')
        for args in (['init', '-q'], ['add', '-A'], ['-c', 'user.name=t', '-c', 'user.email=t@e', 'commit', '-qm', 'base']):
            subprocess.run(['git', '-C', str(source), *args], check=True, capture_output=True, env=env)
        time.sleep(1.1)  # past the index's racy-git window, so stat data decides
        touch(source)
        candidate = Path(directory, 'candidate')
        candidate.mkdir()
        candidate.joinpath('candidate.diff').write_bytes(diff)
        candidate.joinpath('candidate.sha256').write_text(hashlib.sha256(diff).hexdigest())
        result = execute(text, {'SOURCE': str(source), 'CANDIDATE': str(candidate), 'RESULT': directory + '/tree',
                                'DIGEST_RESULT': directory + '/digest', 'HOME': directory, 'GIT_CONFIG_NOSYSTEM': '1'})
        return result, source

    def test_apply_candidate_tolerates_a_remount_that_changes_only_stat_data(self):
        diff = b'--- a/A.java\n+++ b/A.java\n@@ -1 +1 @@\n-class A {}\n+class A { int x; }\n'

        def remount(source):
            # chmod and a same-content rewrite change ctime (and mtime, inode
            # for the rewrite) but not content: what a new pod's mount does.
            for name in ('A.java', 'B.java'):
                path = source / name
                path.chmod(0o664)
                content = path.read_bytes()
                path.unlink()
                path.write_bytes(content)
        result, source = self.apply_after_remount(diff, remount)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(source.joinpath('A.java').read_text(), 'class A { int x; }\n')

        # A real content change after the checkout is still refused, even on
        # a path the diff does not touch: the refresh keeps it modified.
        def tamper(source, name):
            remount(source)
            source.joinpath(name).write_text('class Tampered {}\n')
        for name, message in (('A.java', 'does not apply'), ('B.java', 'differs from the applied index')):
            result, _ = self.apply_after_remount(diff, lambda s: tamper(s, name))
            self.assertEqual(result.returncode, 2, (name, result.stderr))
            self.assertIn(message, result.stderr, name)

    def test_apply_candidate_refuses_a_work_tree_the_index_does_not_describe(self):
        diff = b'--- a/A.java\n+++ b/A.java\n@@ -1 +1 @@\n-class A {}\n+class A { int x; }\n'
        text = step('apply-candidate', 'apply')['script'].replace('cd "$SOURCE"', 'cd "$SOURCE"; echo stray > Stray.java')
        directory = tempfile.mkdtemp()
        source = Path(directory, 'source')
        source.mkdir()
        env = {'HOME': directory, 'GIT_CONFIG_NOSYSTEM': '1', 'PATH': '/usr/bin:/bin'}
        for args in (['init', '-q'], ['add', '-A'], ['-c', 'user.name=t', '-c', 'user.email=t@e', 'commit', '-qm', 'base', '--allow-empty']):
            subprocess.run(['git', '-C', str(source), *args], check=True, capture_output=True, env=env)
        source.joinpath('A.java').write_text('class A {}\n')
        subprocess.run(['git', '-C', str(source), 'add', 'A.java'], check=True, env=env)
        subprocess.run(['git', '-C', str(source), '-c', 'user.name=t', '-c', 'user.email=t@e', 'commit', '-qm', 'a'], check=True, env=env)
        candidate = Path(directory, 'candidate')
        candidate.mkdir()
        candidate.joinpath('candidate.diff').write_bytes(diff)
        candidate.joinpath('candidate.sha256').write_text(hashlib.sha256(diff).hexdigest())
        result = execute(text, {'SOURCE': str(source), 'CANDIDATE': str(candidate), 'RESULT': directory + '/tree',
                                'DIGEST_RESULT': directory + '/digest', 'HOME': directory, 'GIT_CONFIG_NOSYSTEM': '1'})
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn('differs from the applied index', result.stderr)

    def test_maven_steps_refuse_unsafe_module_services_and_mirror(self):
        for task in ('maven-build-test', 'maven-dependencies'):
            text = step(task, 'maven')['script']
            with tempfile.TemporaryDirectory() as directory:
                Path(directory, 'source/app').mkdir(parents=True)
                Path(directory, 'source/app/pom.xml').write_text('<project/>')
                base = {'SOURCE': directory + '/source', 'HOME': directory + '/home', 'CACHE': directory + '/cache',
                        'MAVEN_MIRROR_URL': ''}
                cases = [('../app', 'none', ''), ('app/../..', 'none', ''), ('/etc', 'none', ''), ('app', 'redis', ''),
                         ('app\n../x', 'none', ''), ('app', 'none\npostgres', ''),
                         ('app', 'postgres;id', ''), ('missing', 'none', '')]
                if task == 'maven-dependencies':
                    cases += [('app', 'none', 'http://x/<y>'), ('app', 'none', 'file:///etc')]
                for module, services, mirror in cases:
                    result = execute(text, dict(base, MODULE=module, SERVICES=services, MAVEN_MIRROR_URL=mirror))
                    self.assertEqual(result.returncode, 2, (task, module, services, mirror, result.stderr))
                # A module directory reached through a symbolic link (here to a
                # module outside the checkout) is refused before Maven starts.
                outside = Path(directory, 'outside')
                outside.mkdir()
                outside.joinpath('pom.xml').write_text('<project/>')
                Path(directory, 'source/linked').symlink_to(outside)
                Path(directory, 'source/nested').mkdir()
                Path(directory, 'source/nested/inner').symlink_to(outside)
                for module in ('linked', 'nested/inner'):
                    result = execute(text, dict(base, MODULE=module, SERVICES='none'))
                    self.assertEqual(result.returncode, 2, (task, module, result.stderr))
                    self.assertIn('crosses a symbolic link', result.stderr)
                    self.assertNotIn('Offline Maven verify', result.stdout)
                    self.assertNotIn('Resolving dependencies', result.stdout)
                # Names a command substitution would normalize: a link to a
                # sibling whose physical name only adds a trailing newline (or
                # a control character), and a checkout whose own name has one.
                # None of them reaches Maven.
                for module, suffix in (('nl', '\n'), ('nls', '\n\n'), ('bel', '\x07')):
                    real = Path(directory, 'source', module + suffix)
                    real.mkdir()
                    real.joinpath('pom.xml').write_text('<project/>')
                    Path(directory, 'source', module).symlink_to(real.name)
                    result = execute(text, dict(base, MODULE=module, SERVICES='none'))
                    self.assertEqual(result.returncode, 2, (task, module, result.stderr))
                    self.assertIn('crosses a symbolic link or has a control character', result.stderr)
                    self.assertNotIn('Offline Maven verify', result.stdout)
                    self.assertNotIn('Resolving dependencies', result.stdout)
                for name in ('checkout\n', 'check\x01out'):
                    Path(directory, name, 'app').mkdir(parents=True)
                    Path(directory, name, 'app/pom.xml').write_text('<project/>')
                    result = execute(text, dict(base, SOURCE=directory + '/' + name, MODULE='app', SERVICES='none'))
                    self.assertEqual(result.returncode, 2, (task, name, result.stderr))
                    self.assertIn('unusual name', result.stderr)
                    self.assertNotIn('Offline Maven verify', result.stdout)
                    self.assertNotIn('Resolving dependencies', result.stdout)

    def test_dependencies_resolve_through_the_repository_manager_when_installed(self):
        committed = by_kind('Task')['maven-dependencies']
        self.assertEqual(committed['metadata']['labels']['ai-sdlc.io/ci-egress'], 'fetch')
        self.assertEqual(tekton.repository_manager_task(documents(), None), documents())
        for selection in ({'mode': 'nexus', 'credential': False}, {'mode': 'external', 'credential': False},
                          {'mode': 'external', 'credential': True}):
            items = tekton.repository_manager_task(documents(), selection)
            task = next(i for i in items if i['kind'] == 'Task' and i['metadata']['name'] == 'maven-dependencies')
            self.assertEqual(task['metadata']['labels']['ai-sdlc.io/ci-egress'], 'repository-manager')
            volume = next(v for v in task['spec']['volumes'] if v['name'] == 'repository-manager-settings')
            self.assertEqual(volume['configMap'], {'name': 'ai-sdlc-maven-settings', 'optional': True, 'defaultMode': 0o444,
                                                   'items': [{'key': 'settings.xml', 'path': 'settings.xml'}]})
            steps = {s['name']: s for s in task['spec']['steps']}
            # Only the maven step mounts the settings, read-only.
            self.assertEqual([m for m in steps['maven']['volumeMounts'] if m['name'] == 'repository-manager-settings'],
                             [{'name': 'repository-manager-settings', 'mountPath': '/etc/ai-sdlc/repository-manager', 'readOnly': True}])
            self.assertFalse([n for n, s in steps.items() if n != 'maven'
                              and any(m['name'] == 'repository-manager-settings' for m in s.get('volumeMounts', []))])
            env = {e['name']: e for e in steps['maven']['env']}
            self.assertEqual(env['MAVEN_SETTINGS_FILE']['value'], '/etc/ai-sdlc/repository-manager/settings.xml')
            credential = {n: e for n, e in env.items() if n.startswith('AI_SDLC_REPOSITORY_MANAGER_')}
            if selection['credential']:
                self.assertEqual({n: e['valueFrom']['secretKeyRef'] for n, e in credential.items()}, {
                    'AI_SDLC_REPOSITORY_MANAGER_USERNAME': {'name': 'ai-sdlc-repository-manager-credential', 'key': 'username', 'optional': True},
                    'AI_SDLC_REPOSITORY_MANAGER_PASSWORD': {'name': 'ai-sdlc-repository-manager-credential', 'key': 'password', 'optional': True}})
            else:
                self.assertEqual(credential, {})
            # Nothing else changes: other Tasks keep their bytes, the build
            # Task keeps no network, and the -browser pipelines reuse the Task.
            self.assertEqual([i for i in items if i is not task], [d for d in documents() if not (
                d['kind'] == 'Task' and d['metadata']['name'] == 'maven-dependencies')])
        for bad in ({'mode': 'proxy', 'credential': False}, {'mode': 'nexus', 'credential': True}, {'mode': 'external'}):
            with self.assertRaises(ValueError):
                tekton.repository_manager_task(documents(), bad)
        # A Task that is not the reviewed fetch Task is refused, not rewritten twice.
        once = tekton.repository_manager_task(documents(), {'mode': 'nexus', 'credential': False})
        with self.assertRaises(ValueError):
            tekton.repository_manager_task(once, {'mode': 'nexus', 'credential': False})

    def test_dependencies_script_uses_only_the_repository_manager_settings(self):
        text = step('maven-dependencies', 'maven')['script']
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, 'source/app').mkdir(parents=True)
            script = isolated(text, directory)
            Path(directory, 'source/app/pom.xml').write_text('<project/>')
            Path(directory, 'bin').mkdir()
            Path(directory, 'bin/mvn').write_text('#!/bin/sh\nprintf "%s\\n" "$@" > "$HOME/mvn-args"\n')
            Path(directory, 'bin/mvn').chmod(0o755)
            settings = Path(directory, 'settings.xml')
            base = {'SOURCE': directory + '/source', 'HOME': directory + '/home', 'CACHE': directory + '/cache',
                    'MODULE': 'app', 'SERVICES': 'none', 'MAVEN_MIRROR_URL': '', 'MAVEN_SETTINGS_FILE': str(settings)}
            # The settings are missing (the contract was not published yet).
            result = execute(script, base, directory + '/bin:')
            self.assertEqual(result.returncode, 2, result.stderr)
            self.assertIn('ai-sdlc-maven-settings', result.stderr)
            settings.write_text('<settings/>')
            # A run-chosen mirror is refused next to the manager.
            result = execute(script, dict(base, MAVEN_MIRROR_URL='http://10.0.0.1:8080/maven2'), directory + '/bin:')
            self.assertEqual(result.returncode, 2, result.stderr)
            result = execute(script, base, directory + '/bin:')
            self.assertEqual(result.returncode, 0, result.stderr)
            args = Path(directory, 'home/mvn-args').read_text().split('\n')
            self.assertEqual(args[args.index('-s') + 1], str(settings))
            # Without the variable the committed behavior stays: a written
            # settings file (empty, or the proxy mirror).
            result = execute(script, dict(base, MAVEN_SETTINGS_FILE=''), directory + '/bin:')
            self.assertEqual(result.returncode, 0, result.stderr)
            args = Path(directory, 'home/mvn-args').read_text().split('\n')
            self.assertEqual(args[args.index('-s') + 1], directory + '/home/.m2/settings.xml')

    def test_no_tests_resolution_never_runs_tests_and_resolves_test_time_artifacts(self):
        text = step('maven-dependencies', 'maven')['script']
        for pipeline in ('ai-sdlc-maven-dependencies', 'ai-sdlc-maven-dependencies-browser'):
            spec = by_kind('Pipeline')[pipeline]['spec']
            self.assertIn({'name': 'resolution', 'type': 'string', 'default': 'verify'}, spec['params'])
            task = next(t for t in spec['tasks'] if t['name'] == 'dependencies')
            self.assertIn({'name': 'resolution', 'value': '$(params.resolution)'}, task['params'])
        dep = 'org.apache.maven.plugins:maven-dependency-plugin:3.8.1'

        def fill(frameworks, quarkus=True):
            """Run the no-tests script with a stub Maven of a two-project
            reactor: each listing goal writes one block per project, the
            second project (a pom module) empty, appending only with
            -DappendOutput=true as maven-dependency-plugin 3.8.1 does."""
            with tempfile.TemporaryDirectory() as directory:
                Path(directory, 'source/app').mkdir(parents=True)
                pom = '<project><artifactId>quarkus-maven-plugin</artifactId></project>' if quarkus else '<project/>'
                Path(directory, 'source/app/pom.xml').write_text(pom)
                Path(directory, 'bin').mkdir()
                Path(directory, 'plugins').write_text('The following plugins have been resolved:\n'
                                                      '   org.apache.maven.plugins:maven-surefire-plugin:maven-plugin:3.6.0\n'
                                                      '      org.apache.maven.surefire:surefire-api:jar:3.6.0\n'
                                                      '   org.apache.maven.plugins:maven-failsafe-plugin:maven-plugin:3.5.4:runtime\n')
                Path(directory, 'frameworks').write_text(''.join('   %s -- module x\n' % f for f in frameworks))
                Path(directory, 'bin/mvn').write_text(
                    '#!/bin/sh\nprintf "%%s\\n" "$*" >> "$HOME/calls"\nout=; append=\n'
                    'for a in "$@"; do case "$a" in -DoutputFile=*) out="${a#-DoutputFile=}";; -DappendOutput=true) append=1;; esac; done\n'
                    '[ -n "$out" ] || exit 0\nsrc=%s/$(basename "$out" .txt)\n'
                    'if [ -n "$append" ]; then cat "$src" >> "$out"; else cat "$src" > "$out"; fi\n'
                    '# The empty second project of the reactor.\n'
                    'if [ -n "$append" ]; then : >> "$out"; else : > "$out"; fi\n' % directory)
                Path(directory, 'bin/mvn').chmod(0o755)
                script = isolated(text, directory)
                # A stale listing from an earlier run must not count.
                Path(directory, 'tmp/frameworks.txt').write_text('   org.testng:testng:jar:7.0.0:test\n')
                base = {'SOURCE': directory + '/source', 'HOME': directory + '/home', 'CACHE': directory + '/cache',
                        'MODULE': '.' if not quarkus else 'app', 'SERVICES': 'none', 'MAVEN_MIRROR_URL': '', 'RESOLUTION': 'no-tests'}
                if base['MODULE'] == '.':
                    Path(directory, 'source/pom.xml').write_text(pom)
                result = execute(script, base, directory + '/bin:')
                self.assertEqual(result.returncode, 0, result.stderr)
                calls = Path(directory, 'home/calls').read_text().splitlines()
                # A failing step fails the step with its exit code.
                Path(directory, 'bin/mvn').write_text('#!/bin/sh\nexit 3\n')
                self.assertEqual(execute(script, base, directory + '/bin:').returncode, 3)
                self.assertEqual(execute(script, dict(base, RESOLUTION='all'), directory + '/bin:').returncode, 2)
                self.assertEqual(execute(script, dict(base, CACHE_LAYOUT='other'), directory + '/bin:').returncode, 2)
                return calls, sorted(c.rsplit('-Dartifact=', 1)[1] for c in calls if dep + ':get' in c)

        calls, gets = fill(['org.junit.platform:junit-platform-engine:jar:6.1.3:test', 'junit:junit:jar:4.13.2:test'])
        self.assertTrue(calls[0].endswith('-DskipTests -DskipITs verify'), calls[0])
        self.assertTrue(calls[1].endswith(dep + ':resolve'), calls[1])
        self.assertIn('-DappendOutput=true ' + dep + ':resolve-plugins', calls[2])
        self.assertIn('-DappendOutput=true -DincludeArtifactIds=junit-platform-engine,junit,testng ' + dep + ':list', calls[3])
        self.assertTrue(calls[4].endswith('quarkus:go-offline'), calls[4])
        # JUnit Platform wins over JUnit 4, as surefire selects it.
        self.assertEqual(gets, ['org.apache.maven.surefire:surefire-junit-platform:3.5.4',
                                'org.apache.maven.surefire:surefire-junit-platform:3.6.0',
                                'org.junit.platform:junit-platform-launcher:6.1.3'])
        # Every invocation skips tests or runs only resolution goals.
        for call in calls:
            self.assertTrue('-DskipTests' in call or dep in call or call.endswith('quarkus:go-offline'), call)
        # JUnit 4 only (a reactor, module "."): its providers, no launcher.
        calls, gets = fill(['junit:junit:jar:4.13.2:test'], quarkus=False)
        self.assertFalse([c for c in calls if 'go-offline' in c])
        self.assertEqual(gets, sorted(['org.apache.maven.surefire:surefire-junit4:3.5.4', 'org.apache.maven.surefire:surefire-junit4:3.6.0',
                                       'org.apache.maven.surefire:surefire-junit47:3.5.4', 'org.apache.maven.surefire:surefire-junit47:3.6.0']))
        # TestNG next to JUnit Platform.
        _, gets = fill(['org.junit.platform:junit-platform-engine:jar:6.1.3:test', 'org.testng:testng:jar:7.10.2:test'])
        self.assertIn('org.apache.maven.surefire:surefire-testng:3.6.0', gets)
        # No test framework (an old default surefire, no tests): no provider
        # is requested, so a missing one never blocks the fill.
        _, gets = fill([])
        self.assertEqual(gets, [])

    def test_cache_layout_puts_a_verifier_cache_at_the_claim_root(self):
        text = step('maven-dependencies', 'maven')['script']
        for pipeline in ('ai-sdlc-maven-dependencies', 'ai-sdlc-maven-dependencies-browser'):
            spec = by_kind('Pipeline')[pipeline]['spec']
            self.assertIn({'name': 'cache-layout', 'type': 'string', 'default': 'nested'}, spec['params'])
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, 'source/app').mkdir(parents=True)
            script = isolated(text, directory)
            Path(directory, 'source/app/pom.xml').write_text('<project/>')
            Path(directory, 'bin').mkdir()
            # A stub Maven that resolves two artifacts into its local repository.
            Path(directory, 'bin/mvn').write_text(
                '#!/bin/sh\nprintf "%s\\n" "$@" > "$HOME/mvn-args"\n'
                'for a in "$@"; do case "$a" in -Dmaven.repo.local=*) r="${a#-Dmaven.repo.local=}";; esac; done\n'
                'mkdir -p "$r/org/junit/junit/4" "$r/io/quarkus/quarkus-core/3"\n')
            Path(directory, 'bin/mvn').chmod(0o755)
            base = {'SOURCE': directory + '/source', 'HOME': directory + '/home', 'CACHE': directory + '/cache',
                    'MODULE': 'app', 'SERVICES': 'none', 'MAVEN_MIRROR_URL': ''}
            # The sealed verifier cache is flat: org/ and io/ at the claim root.
            claim = Path(directory, 'claim')
            claim.mkdir()
            self.assertEqual(execute(script, dict(base, CACHE=str(claim), CACHE_LAYOUT='flat'), directory + '/bin:').returncode, 0)
            self.assertEqual(sorted(p.name for p in claim.iterdir()), ['io', 'org'])
            for layout, expected in ((None, directory + '/cache/repository'), ('nested', directory + '/cache/repository'),
                                     ('flat', directory + '/cache')):
                env = dict(base, **({'CACHE_LAYOUT': layout} if layout else {}))
                self.assertEqual(execute(script, env, directory + '/bin:').returncode, 0)
                args = Path(directory, 'home/mvn-args').read_text().split('\n')
                self.assertIn('-Dmaven.repo.local=' + expected, args, layout)

    def gate(self, outcomes):
        """Replay connect outcomes: 'timeout' (exit 124), 'refused', 'open' or 'other'."""
        text = step('maven-build-test', 'egress-gate')['script']
        with tempfile.TemporaryDirectory() as directory:
            plan = Path(directory, 'plan')
            plan.write_text('\n'.join(outcomes) + '\n')
            # Stubs: timeout replays the next outcome (repeating the last), sleep returns at once.
            Path(directory, 'timeout').write_text(
                '#!/bin/sh\no=$(head -n1 "%s")\n[ "$(wc -l < "%s")" -gt 1 ] && sed -i 1d "%s"\n'
                'case "$o" in timeout) exit 124;; refused) echo "bash: connect: Connection refused" >&2; exit 1;;'
                ' unreachable) echo "bash: connect: Network is unreachable" >&2; exit 1;;'
                ' open) exit 0;; *) echo "bash: unknown host" >&2; exit 1;; esac\n' % (plan, plan, plan))
            Path(directory, 'sleep').write_text('#!/bin/sh\nexit 0\n')
            for stub in ('timeout', 'sleep'):
                Path(directory, stub).chmod(0o755)
            return execute(text, {'KUBERNETES_SERVICE_HOST': '10.96.0.1', 'KUBERNETES_SERVICE_PORT': '443'}, directory + ':')

    def test_egress_gate_requires_repeated_denial(self):
        self.assertEqual(self.gate(['timeout', 'timeout', 'timeout']).returncode, 0)
        self.assertEqual(self.gate(['open', 'open', 'refused', 'timeout', 'refused']).returncode, 0, 'enforcement may start late')
        self.assertEqual(self.gate(['timeout', 'timeout', 'open', 'timeout', 'timeout', 'open']).returncode, 1,
                         'an established connection resets the count, however slow the server is')
        self.assertEqual(self.gate(['unreachable', 'unreachable', 'unreachable']).returncode, 0, 'the gVisor sandbox has no network')
        self.assertEqual(self.gate(['open']).returncode, 1)
        self.assertEqual(self.gate(['other']).returncode, 1, 'a resolution or tool failure is not a denial')
        text = step('maven-build-test', 'egress-gate')['script']
        self.assertEqual(execute(text, {}).returncode, 1, 'no address to probe is not a denial')

    def test_summary_reports_counts_failing_tests_compiler_errors_and_missing_dependencies(self):
        text = step('maven-build-test', 'summarize')['script']
        with tempfile.TemporaryDirectory() as directory:
            reports = Path(directory, 'source/app/target')
            Path(reports, 'surefire-reports').mkdir(parents=True)
            Path(reports, 'failsafe-reports').mkdir(parents=True)
            Path(reports, 'surefire-reports/TEST-a.xml').write_text(
                '<?xml version="1.0"?>\n<testsuite xmlns:xsi="x" name="a" time="1.2" tests="70" errors="0" skipped="1" failures="2">\n'
                '<testcase name="ok" classname="org.a.ATests" time="0.1"/>\n'
                '<testcase name="breaks" classname="org.a.ATests" time="0.1">\n<failure message="x" type="y">trace</failure>\n</testcase>\n'
                '<testcase name="quo&quot;te" classname="org.a.ATests" time="0.1">\n<failure message="x"/>\n</testcase>\n</testsuite>\n')
            Path(reports, 'failsafe-reports/TEST-b.xml').write_text(
                '<testsuite name="b" tests="5" errors="1" skipped="0" failures="0">\n'
                '<testcase name="it" classname="org.b.BIT" time="2">\n<error message="boom"/>\n</testcase>\n</testsuite>\n')
            Path(reports, 'surefire-reports/TEST-broken.xml').write_text('not xml')
            log = Path(directory, 'maven.log')
            code = Path(directory, 'exit')
            env = {'SOURCE': directory + '/source', 'MODULE': 'app', 'MAVEN_EXIT_CODE_PATH': str(code),
                   'RESULT': directory + '/result'}
            code.write_text('1')
            text = text.replace('/tmp/maven.log', str(log))
            log.write_text(
                '[INFO] x\n[ERROR] ' + directory + '/source/app/src/main/java/A.java:[12,5] cannot find symbol\n'
                '[ERROR] ' + directory + '/source/app/src/main/java/A.java:[12,5] cannot find symbol\n'
                '[ERROR] \tCannot access central in offline mode and the artifact a:b:jar:1 has not been downloaded from it before.\n')
            result = execute(text, env)
            self.assertEqual(result.returncode, 0, 'Tekton publishes no results from a failed step; the verdict is mavenExitCode')
            summary = json.loads(Path(directory, 'result').read_text())
            self.assertEqual(summary, {'module': 'app', 'mavenExitCode': 1, 'reports': 2, 'tests': 75, 'failures': 2,
                                       'errors': 1, 'skipped': 1,
                                       'failingTests': ['org.a.ATests.breaks', 'org.a.ATests.quo"te', 'org.b.BIT.it'],
                                       'compilerErrors': ['A.java:[12,5] cannot find symbol'],
                                       'failureMessages': [{'test': 'org.a.ATests.breaks', 'type': 'y', 'message': 'x'},
                                                           {'test': 'org.a.ATests.quo"te', 'type': '', 'message': 'x'},
                                                           {'test': 'org.b.BIT.it', 'type': '', 'message': 'boom'}],
                                       'missingDependencies': True, 'truncated': False})
            # The Quarkus bootstrap's form, for an extension's deployment
            # artifact (issue #1082), counts the same.
            log.write_text(
                '[ERROR] Failed to execute goal io.quarkus.platform:quarkus-maven-plugin:3.40.1:generate-code (default) on project app: '
                'Failed to collect dependencies of io.q:x-deployment:jar:2.25.0: either its POM could not be resolved from the available '
                'Maven repositories or the artifact does not have any dependencies\n')
            self.assertEqual(execute(text, env).returncode, 0)
            self.assertTrue(json.loads(Path(directory, 'result').read_text())['missingDependencies'])
            log.write_text('[INFO] ok\n')
            code.write_text('0')
            self.assertEqual(execute(text, env).returncode, 0)
            self.assertFalse(json.loads(Path(directory, 'result').read_text())['missingDependencies'])
            code.unlink()
            self.assertEqual(execute(text, env).returncode, 0)
            self.assertEqual(json.loads(Path(directory, 'result').read_text())['mavenExitCode'], 255)
            env['MODULE'] = 'a"b'
            code.write_text('0')
            execute(text, env)
            self.assertEqual(json.loads(Path(directory, 'result').read_text())['module'], 'invalid')

    # A surefire report as Quarkus' RestAssured, AssertJ and an unexpected
    # exception write it (issue 1019).
    SUREFIRE_FAILURES = (
        '<?xml version="1.0" encoding="UTF-8"?>\n'
        '<testsuite name="io.v.VillainTest" tests="4" errors="1" skipped="0" failures="2">\n'
        '  <testcase name="shouldGetStrongest" classname="io.v.VillainTest" time="0.5">\n'
        '    <failure message="1 expectation failed.&#10;JSON path name doesn&apos;t match.&#10;Expected: is &quot;Darth Vader&quot;&#10;'
        '  Actual: Palpatine&#10;" type="java.lang.AssertionError"><![CDATA[java.lang.AssertionError: \n'
        '1 expectation failed.\nJSON path name doesn\'t match.\nExpected: is "Darth Vader"\n  Actual: Palpatine\n\n'
        '\tat java.base/jdk.internal.reflect.DirectConstructorHandleAccessor.newInstance(DirectConstructorHandleAccessor.java:62)\n'
        '\tat io.restassured.internal.ResponseSpecificationImpl.assertThat(ResponseSpecificationImpl.groovy:1)\n'
        '\tat io.v.VillainTest.shouldGetStrongest(VillainTest.java:26)\n'
        '\tat java.base/java.lang.reflect.Method.invoke(Method.java:580)\n'
        ']]></failure>\n'
        '    <system-out><![CDATA[2026-12-06 INFO \x1b[31mred\x1b[0m output]]></system-out>\n'
        '  </testcase>\n'
        '  <testcase name="assertj" classname="io.v.VillainTest" time="0.1">\n'
        '    <failure message="&#10;expected: 3&#10; but was: 2" type="org.opentest4j.AssertionFailedError">'
        'org.opentest4j.AssertionFailedError: \nexpected: 3\n but was: 2\n\tat io.v.VillainTest.assertj(VillainTest.java:40)\n</failure>\n'
        '  </testcase>\n'
        '  <testcase name="boom" classname="io.v.VillainTest" time="0.1">\n'
        '    <error type="java.lang.NullPointerException"><![CDATA[java.lang.NullPointerException: Cannot invoke "String.length()" because "s" is null\n'
        + ''.join('\tat a.b.C.m%d(C.java:%d)\n' % (i, i) for i in range(30)) +
        '\tat io.v.VillainTest.boom(VillainTest.java:51)\nCaused by: java.lang.IllegalStateException: inner\n\t... 3 more\n'
        ']]></error>\n'
        '  </testcase>\n'
        '  <testcase name="ok" classname="io.v.VillainTest" time="0.1"/>\n'
        '</testsuite>\n')

    def run_summary(self, report, task='maven-build-test'):
        text = step(task, 'summarize')['script']
        with tempfile.TemporaryDirectory() as directory:
            reports = Path(directory, 'source/app/target/surefire-reports')
            reports.mkdir(parents=True)
            Path(reports, 'TEST-a.xml').write_text(report)
            log = Path(directory, 'maven.log')
            log.write_text('[INFO] x\n')
            Path(directory, 'exit').write_text('1')
            result = execute(text.replace('/tmp/maven.log', str(log)),
                             {'SOURCE': directory + '/source', 'MODULE': 'app', 'MAVEN_EXIT_CODE_PATH': directory + '/exit',
                              'RESULT': directory + '/result'})
            self.assertEqual(result.returncode, 0, result.stderr)
            raw = Path(directory, 'result').read_text()
            self.assertLessEqual(len(termination_message(raw)), 1755)
            return json.loads(raw)

    def test_summary_carries_bounded_failure_messages(self):
        for task in ('maven-build-test', 'maven-dependencies'):
            summary = self.run_summary(self.SUREFIRE_FAILURES, task)
            self.assertEqual(summary['failingTests'], ['io.v.VillainTest.assertj', 'io.v.VillainTest.boom',
                                                       'io.v.VillainTest.shouldGetStrongest'])
            self.assertEqual(summary['failureMessages'], [
                {'test': 'io.v.VillainTest.assertj', 'type': 'org.opentest4j.AssertionFailedError',
                 'message': 'expected: 3\nbut was: 2\nat io.v.VillainTest.assertj(VillainTest.java:40)'},
                {'test': 'io.v.VillainTest.boom', 'type': 'java.lang.NullPointerException',
                 'message': 'java.lang.NullPointerException: Cannot invoke "String.length()" because "s" is null\n'
                            'Caused by: java.lang.IllegalStateException: inner\nat io.v.VillainTest.boom(VillainTest.java:51)'},
                {'test': 'io.v.VillainTest.shouldGetStrongest', 'type': 'java.lang.AssertionError',
                 'message': '1 expectation failed.\nJSON path name doesn\'t match.\nExpected: is "Darth Vader"\nActual: Palpatine\n'
                            'at io.v.VillainTest.shouldGetStrongest(VillainTest.java:26)'}], task)
            self.assertFalse(summary['truncated'])
        passing = self.run_summary('<testsuite tests="1" failures="0"><testcase name="ok" classname="a.B"/></testsuite>\n')
        self.assertNotIn('failureMessages', passing, 'the field is present only with an entry')

    def test_failure_messages_are_cleaned_and_bounded(self):
        hostile = '\x1b[31mred\x1b[0m &#27;[1mbold&#27;[0m é\\`tab&#9;x' + 'y' * 2000
        lines = '&#10;'.join('line %d' % i for i in range(20))
        cases = ''.join('<testcase name="t%02d" classname="a.B">\n<failure message="%s" type="T"/>\n</testcase>\n' % (i, hostile) for i in range(20))
        cases += '<testcase name="many" classname="a.C">\n<failure message="%s" type="T"/>\n</testcase>\n' % lines
        summary = self.run_summary('<testsuite tests="21" failures="21">\n' + cases + '</testsuite>\n')
        self.assertTrue(summary['truncated'])
        messages = summary['failureMessages']
        self.assertGreater(len(messages), 0, 'messages are trimmed, not dropped, while one fits')
        self.assertLessEqual(len(messages), 10)
        for m in messages:
            self.assertLessEqual(len(m['message']), 600)
            self.assertTrue(m['message'].startswith('red bold ??tab x'), m['message'])
            self.assertTrue(all(' ' <= c <= '~' or c == '\n' for c in m['message']))
            self.assertIn(m['test'], summary['failingTests'])
        only = self.run_summary('<testsuite tests="1" failures="1">\n<testcase name="many" classname="a.C">\n'
                                '<failure message="%s" type="T"/>\n</testcase>\n</testsuite>\n' % lines)
        self.assertEqual(only['failureMessages'][0]['message'], '\n'.join('line %d' % i for i in range(6)), 'at most 6 lines')
        self.assertTrue(only['truncated'], 'dropped lines mark the summary truncated')

    def test_failure_messages_follow_the_kept_names_and_mark_every_loss(self):
        def report(*cases):
            return ('<testsuite tests="%d" failures="%d">\n' % (len(cases), len(cases))
                    + ''.join('<testcase name="%s" classname="a.B">\n%s\n</testcase>\n' % c for c in cases) + '</testsuite>\n')
        whole = self.run_summary(report(('t', '<failure message="expected 1 but was 2" type="T"/>')))
        self.assertEqual((whole['failureMessages'][0]['message'], whole['truncated']), ('expected 1 but was 2', False))
        accent = self.run_summary(report(('t', '<failure message="expected caf&#233;" type="T"/>')))
        self.assertEqual((accent['failureMessages'][0]['message'], accent['truncated']), ('expected caf', True))
        body = self.run_summary(report(('t', '<failure>' + '\n'.join(str(i) for i in range(7)) + '</failure>')))
        self.assertEqual((body['failureMessages'][0]['message'], body['truncated']), ('0\n1\n2\n3\n4\n5', True))
        spaced = self.run_summary(report(('case  one', '<failure message="x" type="T"/>')))
        self.assertEqual(spaced['failureMessages'][0]['test'], spaced['failingTests'][0], 'test is written as in failingTests')
        # t00 has no message and t10 is not among the ten kept names.
        cases = [('t00', '<failure/>')] + [('t%02d' % i, '<failure message="m%d" type="T"/>' % i) for i in range(1, 11)]
        kept = self.run_summary(report(*cases))
        self.assertEqual(kept['failingTests'], ['a.B.t%02d' % i for i in range(10)])
        self.assertEqual([m['test'] for m in kept['failureMessages']], ['a.B.t%02d' % i for i in range(1, 10)])

    def test_failure_messages_survive_a_tab_in_the_test_name(self):
        # A literal tab byte in a name is written as a space in failingTests,
        # exactly as the message pass writes it, so the case keeps its message
        # and the name still matches a kept failingTests entry.
        for task in ('maven-build-test', 'maven-dependencies'):
            summary = self.run_summary('<testsuite tests="1" failures="1">\n'
                                       '<testcase name="ta\tb" classname="a.B">\n<failure message="x" type="T"/>\n</testcase>\n'
                                       '</testsuite>\n', task)
            self.assertEqual(summary['failingTests'], ['a.B.ta b'], task)
            self.assertEqual(summary['failureMessages'],
                             [{'test': 'a.B.ta b', 'type': 'T', 'message': 'x'}], task)
            self.assertFalse(summary['truncated'], 'a normalized name loses nothing the summary keeps')

    def test_failure_messages_cap_an_attribute_or_body_line_before_the_list(self):
        text = step('maven-build-test', 'summarize')['script']
        self.assertIn('lost = (length(msg) > 4096); msg = substr(msg, 1, 4096)', text,
                      'an attribute of report size must not enter fmsgs')
        self.assertIn('if (length(t) > 4096) { if (usebody) lost = 1; t = substr(t, 1, 4096) }', text,
                      'a body line is capped for the same reason')
        summary = self.run_summary('<testsuite tests="1" failures="1">\n<testcase name="t" classname="a.B">\n'
                                   '<failure message="%s" type="T"/>\n</testcase>\n</testsuite>\n' % ('y' * 5000))
        self.assertEqual(summary['failureMessages'][0]['message'], 'y' * 600)
        self.assertTrue(summary['truncated'], 'a capped message lost text')
        # The cap itself marks the loss: here only collapsible spaces precede
        # the cut, so the kept text alone would not show that a line was lost.
        for task in ('maven-build-test', 'maven-dependencies'):
            for failure, kept in (('<failure message="a%s&#10;b" type="T"/>' % (' ' * 5000), 'a'),
                                  ('<failure type="T">a%sc\nb</failure>' % (' ' * 5000), 'a\nb')):
                summary = self.run_summary('<testsuite tests="1" failures="1">\n<testcase name="t" classname="a.B">\n'
                                           '%s\n</testcase>\n</testsuite>\n' % failure, task)
                self.assertEqual(summary['failureMessages'][0]['message'], kept, (task, failure[:20]))
                self.assertTrue(summary['truncated'], (task, failure[:20], 'the capped line lost text'))

    def test_summary_stays_within_the_result_bound(self):
        text = step('maven-build-test', 'summarize')['script']
        with tempfile.TemporaryDirectory() as directory:
            reports = Path(directory, 'source/app/target/surefire-reports')
            reports.mkdir(parents=True)
            cases = ''.join('<testcase name="%s" classname="%s">\n<failure/>\n</testcase>\n' % ('n' * 300 + str(i), 'c' * 300)
                            for i in range(50))
            Path(reports, 'TEST-a.xml').write_text('<testsuite tests="50" failures="50">\n' + cases + '</testsuite>\n')
            log = Path(directory, 'maven.log')
            log.write_text(''.join('[ERROR] /x/A%d.java:[1,1] %s\n' % (i, 'e' * 400) for i in range(50)))
            Path(directory, 'exit').write_text('1')
            execute(text.replace('/tmp/maven.log', str(log)),
                    {'SOURCE': directory + '/source', 'MODULE': 'app', 'MAVEN_EXIT_CODE_PATH': directory + '/exit',
                     'RESULT': directory + '/result'})
            raw = Path(directory, 'result').read_text()
            self.assertLessEqual(len(json.dumps(raw)), 1602, 'the kubelet keeps 12288 / 7 containers = 1755 bytes per step')
            summary = json.loads(raw)
            self.assertTrue(summary['truncated'])
            self.assertGreater(len(summary['failingTests']), 0, 'lists are trimmed, not dropped, while some entries fit')

    def test_summary_escaping_cannot_exceed_the_result_bound(self):
        # Names made of characters that double when escaped, plus non-ASCII and
        # control characters: escaping happens after the length bound.
        text = step('maven-build-test', 'summarize')['script']
        hostile = ('\\"' * 200) + '\u00e9\u202e\t'
        with tempfile.TemporaryDirectory() as directory:
            reports = Path(directory, 'source/app/target/surefire-reports')
            reports.mkdir(parents=True)
            cases = ''.join('<testcase name="%s%d" classname="%s">\n<failure/>\n</testcase>\n' % (hostile, i, hostile) for i in range(50))
            Path(reports, 'TEST-a.xml').write_text('<testsuite tests="50" failures="50">\n' + cases + '</testsuite>\n')
            log = Path(directory, 'maven.log')
            log.write_text(''.join('[ERROR] /x/A%d.java:[1,1] %s\n' % (i, hostile) for i in range(50)))
            Path(directory, 'exit').write_text('1')
            execute(text.replace('/tmp/maven.log', str(log)),
                    {'SOURCE': directory + '/source', 'MODULE': 'app', 'MAVEN_EXIT_CODE_PATH': directory + '/exit',
                     'RESULT': directory + '/result'})
            raw = Path(directory, 'result').read_bytes()
            self.assertLessEqual(len(json.dumps(raw.decode())), 1602, 'measured JSON-escaped, as Tekton stores it')
            summary = json.loads(raw)
            self.assertTrue(all(len(name) <= 100 and name.isascii() for name in summary['failingTests']))
            self.assertEqual(summary['mavenExitCode'], 1)

    def test_summary_fits_the_kubelet_budget_after_go_encoding(self):
        # Names decoded from &lt; and generic compiler errors are full of <, >
        # and &, which Go's json.Marshal writes as 6 bytes each.
        text = step('maven-build-test', 'summarize')['script']
        with tempfile.TemporaryDirectory() as directory:
            reports = Path(directory, 'source/app/target/surefire-reports')
            reports.mkdir(parents=True)
            name = '&lt;' * 40 + '&amp;&gt;'
            cases = ''.join('<testcase name="%s%d" classname="%s">\n<failure/>\n</testcase>\n' % (name, i, name) for i in range(10))
            Path(reports, 'TEST-a.xml').write_text('<testsuite tests="10" failures="10">\n' + cases + '</testsuite>\n')
            log = Path(directory, 'maven.log')
            log.write_text(''.join('[ERROR] /x/A%d.java:[1,1] incompatible types: List<Map<String,Set<T>>> & <? extends X>\n' % i for i in range(9)))
            Path(directory, 'exit').write_text('1')
            for task in ('maven-build-test', 'maven-dependencies'):
                result = execute(step(task, 'summarize')['script'].replace('/tmp/maven.log', str(log)),
                                 {'SOURCE': directory + '/source', 'MODULE': 'app', 'MAVEN_EXIT_CODE_PATH': directory + '/exit',
                                  'RESULT': directory + '/result'})
                self.assertEqual(result.returncode, 0, result.stderr)
                raw = Path(directory, 'result').read_text()
                self.assertLessEqual(len(termination_message(raw)), 1755, task)
                summary = json.loads(raw)
                self.assertTrue(summary['truncated'])
                self.assertIn('<', ''.join(summary['failingTests'] + summary['compilerErrors']) or '<')

    def test_npm_lock_update_refuses_unsafe_inputs(self):
        text = step('npm-lock-update', 'update')['script']
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, 'source/web').mkdir(parents=True)
            Path(directory, 'tmp').mkdir()
            base = {'SOURCE': directory + '/source', 'OUTPUT': directory + '/out', 'RESULT': directory + '/r',
                    'HOME': directory, 'REGISTRY_URL': ''}
            for directory_value, mode, packages, registry in (
                    ('../web', 'update', ['vite'], ''), ('/web', 'update', ['vite'], ''), ('web', 'install', ['vite'], ''),
                    ('web', 'update', [], ''), ('web', 'audit-fix', ['vite'], ''), ('web', 'update', ['vite;id'], ''),
                    ('web', 'update', ['../x'], ''), ('web', 'update', ['git+https://x/y'], ''),
                    ('web', 'update', ['vite'], 'file:///x'), ('web', 'update', ['vite'], ''), ('web', 'update', ['vite@6.3.5'], ''),
                    ('web\nother', 'update', ['vite'], ''),
                    ('web', 'update', ['a'] * 17, '')):
                env = dict(base, DIRECTORY=directory_value, MODE=mode, REGISTRY_URL=registry, PATH='/usr/bin:/bin')
                result = subprocess.run(['sh', '-c', text.replace('/tmp/', directory + '/tmp/'), 'npm-lock-update'] + packages, env=env,
                                        capture_output=True, text=True, timeout=30)
                self.assertEqual(result.returncode, 2, (directory_value, mode, packages, registry, result.stderr))

    def npm(self, directory, stub, packages=('vite',), npmrc=True, lock=None):
        """Run the update step against a stub npm, with /tmp mapped into the test directory."""
        text = step('npm-lock-update', 'update')['script'].replace('/tmp/', directory + '/tmp/')
        Path(directory, 'tmp').mkdir(exist_ok=True)
        web = Path(directory, 'source/web')
        web.mkdir(parents=True, exist_ok=True)
        web.joinpath('package.json').write_text('{"name":"w"}')
        override = lock
        lock = {'lockfileVersion': 3, 'packages': {
            '': {'name': 'w'},
            'node_modules/vite': {'version': '6.0.0', 'resolved': 'https://registry.npmjs.org/vite/-/vite-6.0.0.tgz'},
            'node_modules/old': {'version': '1.0.0', 'resolved': 'https://registry.npmjs.org/old/-/old-1.0.0.tgz'},
            'node_modules/same': {'version': '1.0.0', 'resolved': 'https://registry.npmjs.org/same/-/same-1.0.0.tgz'}}}
        web.joinpath('package-lock.json').write_text(json.dumps(override or lock, indent=2))
        if npmrc:
            web.joinpath('.npmrc').write_text('registry=https://evil.example/\n')
        stubs = Path(directory, 'bin')
        stubs.mkdir(exist_ok=True)
        stubs.joinpath('npm').write_text(stub)
        stubs.joinpath('npm').chmod(0o755)
        env = {'SOURCE': directory + '/source', 'OUTPUT': directory + '/out', 'RESULT': directory + '/result',
               'HOME': directory, 'DIRECTORY': 'web', 'MODE': 'update', 'REGISTRY_URL': '',
               'PATH': str(stubs) + ':' + str(Path(shutil.which('node')).parent) + ':/usr/bin:/bin'}
        return subprocess.run(['sh', '-c', text, 'npm-lock-update', *packages], env=env, capture_output=True, text=True, timeout=60)

    def test_npm_lock_update_reports_bounded_changes_without_project_config(self):
        if not shutil.which('node'):
            self.skipTest('node is not installed')
        with tempfile.TemporaryDirectory() as directory:
            # The stub records its argv, working directory listing and registry,
            # then rewrites the lockfile as an update would.
            stub = ('#!/bin/sh\necho "$@" > "%s/argv"\nls -A > "%s/listing"\necho "$NPM_CONFIG_REGISTRY $NPM_CONFIG_GIT $NPM_CONFIG_USERCONFIG $NPM_CONFIG_GLOBALCONFIG" > "%s/config"\n'
                    'node -e \'const f="package-lock.json",j=JSON.parse(require("fs").readFileSync(f));'
                    'j.packages["node_modules/same"].resolved="https://mirror.example/same-1.0.0.tgz";'
                    'j.packages["node_modules/vite"]={version:"6.3.5",resolved:"https://registry.npmjs.org/vite/-/vite-6.3.5.tgz"};'
                    'delete j.packages["node_modules/old"];j.packages["node_modules/new"]={version:"2.0.0",resolved:"https://other.example/new.tgz"};'
                    'require("fs").writeFileSync(f,JSON.stringify(j,null,2))\'\n') % (directory, directory, directory)
            result = self.npm(directory, stub)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(Path(directory, 'argv').read_text().split(),
                             ['update', 'vite', '--package-lock-only', '--ignore-scripts', '--no-audit'])
            self.assertEqual(Path(directory, 'listing').read_text().split(), ['package-lock.json', 'package.json'],
                             'npm runs on copies; the project .npmrc is not there to read')
            self.assertEqual(Path(directory, 'config').read_text().split(),
                             ['https://registry.npmjs.org/', 'false', directory + '/tmp/empty-user-npmrc', directory + '/tmp/empty-global-npmrc'])
            # npm refuses to load one file as both user and global config.
            self.assertEqual(Path(directory, 'tmp/empty-user-npmrc').read_text(), '')
            self.assertEqual(Path(directory, 'tmp/empty-global-npmrc').read_text(), '')
            summary = json.loads(Path(directory, 'result').read_text())
            self.assertEqual(summary['changes'], [{'path': 'new', 'from': None, 'to': '2.0.0'},
                                                  {'path': 'old', 'from': '1.0.0', 'to': None},
                                                  {'path': 'same', 'from': '1.0.0', 'to': '1.0.0', 'resolutionChanged': True},
                                                  {'path': 'vite', 'from': '6.0.0', 'to': '6.3.5'}])
            self.assertEqual((summary['changed'], summary['truncated'], summary['npmExitCode']), (4, False, 0))
            self.assertEqual(summary['resolvedHosts'], ['mirror.example', 'other.example', 'registry.npmjs.org'])
            self.assertEqual(summary['newResolvedHosts'], ['mirror.example', 'other.example'])
            diff = Path(directory, 'out/package-lock.diff').read_bytes()
            self.assertEqual(summary['diffBytes'], len(diff))
            self.assertRegex(summary['diffSHA256'], '^[0-9a-f]{64}$')
            self.assertEqual(json.loads(Path(directory, 'source/web/package-lock.json').read_text())['packages']['node_modules/vite']['version'],
                             '6.0.0', 'the checkout itself is not modified')

    def test_npm_summary_bounds_hosts_and_fits_after_go_encoding(self):
        if not shutil.which('node'):
            self.skipTest('node is not installed')
        with tempfile.TemporaryDirectory() as directory:
            # The stub rewrites the lockfile with 60 packages on long, HTML-heavy
            # hosts and versions.
            stub = ('#!/bin/sh\nnode -e \'const f="package-lock.json",j=JSON.parse(require("fs").readFileSync(f));'
                    'j.packages["node_modules/vite"]={version:"6.0.0-"+"x".repeat(80)+"b",resolved:"https://"+"a".repeat(63)+".new.example/v.tgz"};'
                    'for(let i=0;i<60;i++){j.packages["node_modules/p"+i]={version:"1.0.0-<&>".repeat(20)+i,'
                    'resolved:"https://"+"h".repeat(200)+i+".example/p.tgz"};}'
                    'require("fs").writeFileSync(f,JSON.stringify(j,null,2))\'\n')
            result = self.npm(directory, stub)
            self.assertEqual(result.returncode, 0, result.stderr)
            raw = Path(directory, 'result').read_text()
            self.assertLessEqual(len(termination_message(raw)), 3072, 'four containers keep 3072 bytes each')
            summary = json.loads(raw)
            self.assertTrue(summary['truncated'])
            self.assertLessEqual(len(summary['resolvedHosts']), 10)
            self.assertTrue(all(len(h) <= 64 for h in summary['resolvedHosts'] + summary['newResolvedHosts']))
            self.assertTrue(all(len(c['to'] or '') <= 64 for c in summary['changes']))

    def test_npm_changes_are_compared_before_values_are_bounded(self):
        if not shutil.which('node'):
            self.skipTest('node is not installed')
        long = '1.0.0-' + 'x' * 80
        host = 'a' * 63
        lock = {'lockfileVersion': 3, 'packages': {'': {'name': 'w'}, 'node_modules/p': {
            'version': long + 'a', 'resolved': 'https://' + host + '.old.example/p.tgz', 'integrity': 'sha512-same'}}}
        with tempfile.TemporaryDirectory() as directory:
            stub = ('#!/bin/sh\nnode -e \'const f="package-lock.json",j=JSON.parse(require("fs").readFileSync(f));'
                    'j.packages["node_modules/p"].version=j.packages["node_modules/p"].version.slice(0,-1)+"b";'
                    'j.packages["node_modules/p"].resolved=j.packages["node_modules/p"].resolved.replace(".old.",".new.");'
                    'require("fs").writeFileSync(f,JSON.stringify(j,null,2))\'\n')
            result = self.npm(directory, stub, lock=lock)
            self.assertEqual(result.returncode, 0, result.stderr)
            summary = json.loads(Path(directory, 'result').read_text())
        self.assertEqual(summary['changed'], 1, 'versions that differ after the published bound still count')
        self.assertEqual(len(summary['newResolvedHosts']), 1, 'hosts that share the published prefix still count as new')
        self.assertTrue(all(len(v) <= 64 for c in summary['changes'] for v in (c['from'], c['to'])))

    def test_npm_failure_still_publishes_its_summary(self):
        if not shutil.which('node'):
            self.skipTest('node is not installed')
        with tempfile.TemporaryDirectory() as directory:
            result = self.npm(directory, '#!/bin/sh\necho "npm error E404" >&2\nexit 1\n', npmrc=False)
            self.assertEqual(result.returncode, 0, 'Tekton publishes no results from a failed step; the verdict is npmExitCode')
            summary = json.loads(Path(directory, 'result').read_text())
            self.assertEqual((summary['npmExitCode'], summary['changed']), (1, 0))

    def test_npm_egress_gate_requires_repeated_denial(self):
        if not shutil.which('node'):
            self.skipTest('node is not installed')
        text = step('npm-lock-update', 'egress-gate')['script']
        node = shutil.which('node')
        refused = subprocess.run([node, '-e', text], env={'KUBERNETES_SERVICE_HOST': '127.0.0.1', 'KUBERNETES_SERVICE_PORT': '1'},
                                 capture_output=True, text=True, timeout=30)
        self.assertEqual(refused.returncode, 0, refused.stderr)
        self.assertEqual(subprocess.run([node, '-e', text], env={}, capture_output=True, timeout=30).returncode, 1,
                         'no address to probe is not a denial')
        self.assertTrue(text.startswith('#!/usr/local/bin/node'))


    def audit(self, directory, ecosystem, report, code):
        text = step('dependency-audit', 'summarize')['script']
        Path(directory, 'tmp/audit').mkdir(parents=True, exist_ok=True)
        if report is not None:
            Path(directory, 'tmp/audit/report.json').write_text(json.dumps(report))
        if code is not None:
            Path(directory, 'tmp/audit/exit-code').write_text(str(code))
        result = subprocess.run([shutil.which('node'), '-e', text.replace('/tmp/', directory + '/tmp/')],
                                env={'ECOSYSTEM': ecosystem, 'TARGET': 'web', 'RESULT': directory + '/result'},
                                capture_output=True, text=True, timeout=30)
        self.assertEqual(result.returncode, 0, result.stderr)
        return json.loads(Path(directory, 'result').read_text())

    def test_osv_resolves_natively_through_the_reviewed_registry(self):
        text = step('dependency-audit', 'osv-scanner')['script']
        self.assertIn('--data-source=native', text)
        self.assertIn('--maven-registry="$registry"', text)
        self.assertIn('https://repo.maven.apache.org/maven2', text)

    def test_audit_bounds_oversized_reports_and_reports_coverage(self):
        if not shutil.which('node'):
            self.skipTest('node is not installed')
        text = step('dependency-audit', 'summarize')['script']
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, 'tmp/audit').mkdir(parents=True)
            with open(Path(directory, 'tmp/audit/report.json'), 'wb') as report:
                report.truncate(17 * 1024 * 1024)
            Path(directory, 'tmp/audit/exit-code').write_text('1')
            subprocess.run([shutil.which('node'), '-e', text.replace('/tmp/', directory + '/tmp/')],
                           env={'ECOSYSTEM': 'maven', 'TARGET': 'm', 'RESULT': directory + '/result'}, check=True, timeout=30)
            summary = json.loads(Path(directory, 'result').read_text())
        self.assertEqual((summary['complete'], summary['reason']), (False, 'report larger than 16 MiB'))
        osv = {'results': [{'packages': [{'package': {'name': 'g:a', 'version': '1'}, 'groups': [{'ids': ['X'], 'max_severity': '7'}]}]}]}
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, 'tmp/audit').mkdir(parents=True)
            Path(directory, 'tmp/audit/stderr.txt').write_text('failed resolving org.example:parent:1.0\n')
            summary = self.audit(directory, 'maven', osv, 1)
        self.assertEqual(summary['coverage'], {'resolution': 'native', 'testScope': False, 'resolutionMessages': 1})
        self.assertFalse(summary['complete'], 'a resolution failure leaves the audit incomplete')
        self.assertEqual(summary['reason'], 'dependency resolution reported errors')

    def test_audit_summarizes_npm_and_osv_reports_within_bounds(self):
        if not shutil.which('node'):
            self.skipTest('node is not installed')
        npm = {'metadata': {'dependencies': {'total': 1500}}, 'vulnerabilities': {
            'axios': {'severity': 'high', 'range': '<1.21.1', 'fixAvailable': True,
                      'via': [{'source': 1, 'url': 'https://github.com/advisories/GHSA-aaaa'}]},
            'lodash': {'severity': 'low', 'range': '<4.17.21', 'fixAvailable': False, 'via': ['axios']}}}
        with tempfile.TemporaryDirectory() as directory:
            summary = self.audit(directory, 'npm', npm, 1)
        self.assertEqual((summary['complete'], summary['toolExitCode'], summary['packages'], summary['vulnerable']), (True, 1, 1500, 2))
        self.assertEqual(summary['bySeverity'], {'critical': 0, 'high': 1, 'moderate': 0, 'low': 1, 'unknown': 0})
        self.assertEqual(summary['findings'][0], {'package': 'axios', 'version': '<1.21.1', 'severity': 'high',
                                                  'ids': ['https://github.com/advisories/GHSA-aaaa'], 'fixAvailable': True})
        osv = {'results': [{'source': {'path': '/x/pom.xml'}, 'packages': [
            {'package': {'name': 'g:a%d' % i, 'version': '1.0'},
             'groups': [{'ids': ['GHSA-%d' % i], 'aliases': ['CVE-%d' % i, 'GHSA-%d' % i], 'max_severity': str(i % 10 + 0.5)}]}
            for i in range(60)]}]}
        with tempfile.TemporaryDirectory() as directory:
            summary = self.audit(directory, 'maven', osv, 1)
        self.assertEqual((summary['complete'], summary['packages'], summary['vulnerable'], summary['truncated']), (True, None, 60, True))
        self.assertLessEqual(len(summary['findings']), 20)
        self.assertEqual(summary['findings'][0]['severity'], 'critical')
        self.assertLessEqual(len(json.dumps(json.dumps(summary, separators=(',', ':')))), 1600, 'measured JSON-escaped against the per-container budget')
        with tempfile.TemporaryDirectory() as directory:
            broken = self.audit(directory, 'maven', None, 2)
        self.assertEqual((broken['complete'], broken['toolExitCode'], broken['findings']), (False, 2, []))

    def test_audit_validation_refuses_unsafe_targets_and_registries(self):
        text = step('dependency-audit', 'validate')['script']
        def check(ecosystem, target, registry='', maven=''):
            return subprocess.run(['sh', '-c', text], env={'ECOSYSTEM': ecosystem, 'TARGET': target, 'REGISTRY_URL': registry,
                                                           'MAVEN_REGISTRY_URL': maven, 'PATH': '/usr/bin:/bin'},
                                  capture_output=True, timeout=10).returncode
        for case in (('pip', 'web'), ('npm', '.'), ('npm', '../x'), ('maven', 'a/../b'), ('npm', '/abs'),
                     ('npm', 'evil\n;rm -rf'), ('maven', 'rest-villains\n../x'),
                     ('npm', 'web', 'https://evil.example/'), ('npm', 'web', 'http://10.96.0.12:8081/\nx'),
                     ('maven', 'm', '', 'https://deps.dev/maven2'), ('maven', 'm', '', 'http://evil:8080/maven2')):
            self.assertEqual(check(*case), 2, case)
        for case in (('maven', 'rest-villains'), ('npm', 'web', 'https://registry.npmjs.org/'),
                     ('npm', 'web', 'http://10.96.0.12:8081/'), ('maven', 'm', '', 'http://10.96.0.12:8080/maven2')):
            self.assertEqual(check(*case), 0, case)


class OverlayTaskTests(unittest.TestCase):
    """The dependency overlay pipeline (#1042): coordinates in, a sealed
    overlay claim out, without any repository or candidate input."""
    KEY = 'ab' * 32

    def vectors(self):
        return json.loads(OVERLAY_VECTORS.read_text())

    def resolve(self, artifacts, key=None, fail_on=None, extensions=None, corrupt=(), platform=None, engine='1.12.2'):
        """Run the resolve step with a recording mvn stub; return the result
        and the recorded invocations (argv, working directory listing).

        The stub writes each resolved artifact at its Maven layout path; a
        jar is a real zip, with META-INF/quarkus-extension.properties when
        extensions maps its coordinate to the file's text (or with the
        entries of a name-to-text mapping), and not a zip at all when its
        coordinate is in corrupt. The task's metadata reader runs on the
        real JDK. A call without -Dartifact (the platform goals) is recorded
        with the POM it sees; list writes an extension jar (quarkus-arc,
        naming its deployment artifact) and a JUnit engine jar into the
        local repository and lists them with their paths; a requested BOM
        POM manages its platform properties; fail_on='goal:<goal>' fails
        that goal; engine is the listed JUnit Platform engine version (as a
        BOM managing a versionless engine would select it)."""
        text = step('maven-dependency-overlay', 'resolve')['script']
        with tempfile.TemporaryDirectory() as directory:
            bin_dir, overlay, home, tmp = (Path(directory, n) for n in ('bin', 'overlay', 'home', 'tmp'))
            for d in (bin_dir, overlay, home, tmp):
                d.mkdir()
            Path(directory, 'settings.xml').write_text('<settings/>')
            log = Path(directory, 'mvn.log')
            Path(directory, 'stub.json').write_text(json.dumps({'log': str(log), 'fail_on': fail_on or '',
                                                                'extensions': extensions or {}, 'corrupt': list(corrupt),
                                                                'engine': engine}))
            Path(bin_dir, 'mvn').write_text(
                '#!/usr/bin/python3 -I\n'
                'import json, os, sys, zipfile\n'
                'stub = json.load(open(%r))\n'
                'with open(stub["log"], "a") as f:\n'
                '    f.write(" ".join(sys.argv[1:]) + "\\n")\n'
                '    f.write("cwd=%%s files=%%s\\n" %% (os.getcwd(), " ".join(sorted(os.listdir(".")))))\n'
                'opts = dict(a[2:].split("=", 1) for a in sys.argv[1:] if a.startswith("-D") and "=" in a)\n'
                'if "artifact" not in opts:\n'
                '    goal = sys.argv[-1]\n'
                '    with open(stub["log"], "a") as f:\n'
                '        f.write("pom=%%s\\n" %% (open("pom.xml").read().replace("\\n", "") if os.path.exists("pom.xml") else ""))\n'
                '    if goal.endswith(":list"):\n'
                '        repo = opts["maven.repo.local"]\n'
                '        arc = os.path.join(repo, "io/quarkus/quarkus-arc/3.33.5/quarkus-arc-3.33.5.jar")\n'
                '        engine = os.path.join(repo, "org/junit/platform/junit-platform-engine/%%s/junit-platform-engine-%%s.jar" %% (stub["engine"], stub["engine"]))\n'
                '        for path, props in ((arc, "deployment-artifact=io.quarkus\\\\:quarkus-arc-deployment\\\\:3.33.5\\n"\n'
                '                "conditional-dependencies=io.quarkus\\\\:quarkus-flyway-mysql\\\\:3.33.5 io.quarkus\\\\:x\\\\:\\\\:jar\\\\:3.33.5 bad${x}\\n"), (engine, None)):\n'
                '            os.makedirs(os.path.dirname(path), exist_ok=True)\n'
                '            with zipfile.ZipFile(path, "w") as z:\n'
                '                z.writestr("META-INF/MANIFEST.MF", "Manifest-Version: 1.0\\n")\n'
                '                if props:\n'
                '                    z.writestr("META-INF/quarkus-extension.properties", props)\n'
                '        open(opts["outputFile"], "w").write("The following files have been resolved:\\n"\n'
                '            "   io.quarkus:quarkus-arc:jar:3.33.5:compile:%%s -- module io.quarkus.arc\\n"\n'
                '            "   org.junit.platform:junit-platform-engine:jar:%%s:test:%%s\\n" %% (arc, stub["engine"], engine))\n'
                '    sys.exit(1 if stub["fail_on"] == "goal:" + goal else 0)\n'
                'art = opts["artifact"]\n'
                'g, a, v, p = (art.split(":") + ["jar"])[:4]\n'
                'd = os.path.join(opts["maven.repo.local"], *g.split("."), a, v)\n'
                'os.makedirs(d, exist_ok=True)\n'
                'path = os.path.join(d, "%%s-%%s.%%s" %% (a, v, p))\n'
                'if p == "pom":\n'
                '    open(path, "w").write("<project><artifactId>%%s-quarkus-platform-properties</artifactId></project>" %% a)\n'
                'elif p != "jar" or art in stub["corrupt"]:\n'
                '    open(path, "w").write("not a zip")\n'
                'else:\n'
                '    with zipfile.ZipFile(path, "w") as z:\n'
                '        z.writestr("META-INF/MANIFEST.MF", "Manifest-Version: 1.0\\n")\n'
                '        entries = stub["extensions"].get(art, {})\n'
                '        if isinstance(entries, str):\n'
                '            entries = {"META-INF/quarkus-extension.properties": entries}\n'
                '        for name, data in entries.items():\n'
                '            z.writestr(name, data, compress_type=zipfile.ZIP_DEFLATED)\n'
                'sys.exit(1 if art == stub["fail_on"] else 0)\n' % str(Path(directory, 'stub.json')))
            Path(bin_dir, 'mvn').chmod(0o755)
            result_path = Path(directory, 'result')
            env = {'OVERLAY_KEY': self.KEY if key is None else key, 'ARTIFACTS': artifacts, 'OVERLAY': str(overlay),
                   'SETTINGS': directory + '/settings.xml', 'RESULT': str(result_path), 'HOME': str(home), 'TMPDIR': str(tmp),
                   # A UTF-8 locale, where [A-Za-z] can match non-ASCII
                   # letters unless the script pins LC_ALL=C.
                   'LANG': 'en_US.UTF-8', 'LC_ALL': 'en_US.UTF-8'}
            if platform is not None:
                env['PLATFORM'] = platform
            # mktemp -d /tmp/... in the task: the stub environment maps /tmp to TMPDIR.
            script = text.replace('mktemp -d /tmp/', 'mktemp -d "$TMPDIR"/')
            self.assertNotIn(' /tmp/', script)
            result = execute(script, env, str(bin_dir) + ':')
            calls = log.read_text().splitlines() if log.exists() else []
            summary = json.loads(result_path.read_text()) if result_path.exists() else None
            marker = Path(overlay, '.ai-sdlc-overlay').read_text() if Path(overlay, '.ai-sdlc-overlay').exists() else None
            return result, calls, summary, marker, str(overlay), directory

    def test_resolve_accepts_exactly_the_shared_artifact_grammar(self):
        # project.ValidOverlayArtifactsParam's vectors (the Go test reads the
        # same file): accepted lists resolve, refused ones never reach Maven.
        vectors = self.vectors()
        for artifacts in vectors['accepted']:
            result, calls, summary, _, _, _ = self.resolve(artifacts)
            self.assertEqual(result.returncode, 0, (artifacts, result.stderr))
            self.assertEqual(len(calls), 2 * len(artifacts.split('\n')), artifacts)
            self.assertEqual(summary['artifacts'], len(artifacts.split('\n')))
        for artifacts in vectors['refused']:
            result, calls, summary, _, _, _ = self.resolve(artifacts)
            self.assertEqual(result.returncode, 2, (artifacts, result.stdout, result.stderr))
            self.assertEqual((calls, summary), ([], None), artifacts)
        # Non-ASCII letters are refused under a UTF-8 locale too.
        for artifacts in ('g\u00e9:a:1.0:jar', 'g:\u00e9:1.0:jar', 'g:a:1.0\u00e9:jar'):
            result, calls, summary, _, _, _ = self.resolve(artifacts)
            self.assertEqual((result.returncode, calls, summary), (2, [], None), artifacts)
        many = '\n'.join('g:a%d:1:jar' % i for i in range(33))
        self.assertEqual(self.resolve(many)[0].returncode, 2)
        self.assertEqual(self.resolve('\n'.join(many.split('\n')[:32]))[0].returncode, 0)
        for key in ('', 'AB' * 32, 'ab' * 31, 'ab' * 32 + '\nx'):
            self.assertEqual(self.resolve('a:b:1:jar', key=key)[0].returncode, 2, key)

    def test_resolve_runs_only_the_pinned_plugin_without_a_project(self):
        result, calls, summary, marker, overlay, directory = self.resolve('org.apache.commons:commons-text:1.10.0:jar\nio.quarkus.platform:quarkus-bom:3.15.2:pom')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls[0], '-B -ntp -C -s %s/settings.xml -Dmaven.repo.local=%s '
                                   'org.apache.maven.plugins:maven-dependency-plugin:3.8.1:get '
                                   '-Dartifact=org.apache.commons:commons-text:1.10.0:jar -Dtransitive=true' % (directory, overlay))
        self.assertIn('-Dartifact=io.quarkus.platform:quarkus-bom:3.15.2:pom', calls[2])
        # An empty working directory: no POM, .mvn or extension is read.
        self.assertRegex(calls[1], r'^cwd=\S+/overlay\.\w+ files=$')
        self.assertEqual(marker, 'ai-sdlc.dependency-overlay/v1 %s\norg.apache.commons:commons-text:1.10.0:jar\n'
                                 'io.quarkus.platform:quarkus-bom:3.15.2:pom\n' % self.KEY)
        # Two artifacts and the marker.
        self.assertEqual((summary['overlayKey'], summary['artifacts'], summary['files']), (self.KEY, 2, 3))

    PLATFORM = ('bom:io.quarkus.platform:quarkus-bom:3.33.5\ndep:io.quarkus:quarkus-arc:jar:-:compile:-\n'
                'dep:org.assertj:assertj-core:jar:-:test:3.27.7\ndep:g:t:test-jar:tests:test:-')

    def test_resolve_runs_only_the_pinned_plugin_on_generated_platform_poms(self):
        # #1499: a BOM or platform move resolves the candidate's dependencies
        # under the new BOM, then the deployment artifacts their jars name,
        # from POMs the task writes itself, with the pinned dependency plugin
        # only. The candidate's plugin is downloaded, never run.
        self.require_java()
        result, calls, summary, marker, overlay, directory = self.resolve(
            'io.quarkus.platform:quarkus-bom:3.33.5:pom\nio.quarkus.platform:quarkus-maven-plugin:3.33.5:jar', platform=self.PLATFORM)
        self.assertEqual(result.returncode, 0, result.stderr)
        goals = [c for c in calls if not c.startswith(('cwd=', 'pom='))]
        dep = 'org.apache.maven.plugins:maven-dependency-plugin:3.8.1'
        # Every Maven call runs the pinned plugin; nothing else (no quarkus:
        # goal, no lifecycle phase).
        for g in goals:
            goal = [a for a in g.split() if not a.startswith(('-', '/'))]
            self.assertEqual(len(goal), 1, g)
            self.assertTrue(goal[0].startswith(dep + ':'), g)
        self.assertEqual([g.split()[-1] if 'artifact' not in g else g.split('-Dartifact=')[1].split()[0] for g in goals], [
            'io.quarkus.platform:quarkus-bom:3.33.5:pom', 'io.quarkus.platform:quarkus-maven-plugin:3.33.5:jar',
            dep + ':resolve', dep + ':list', dep + ':resolve', dep + ':list',
            'io.quarkus.platform:quarkus-bom-quarkus-platform-properties:3.33.5:properties',
            'org.junit.platform:junit-platform-launcher:1.12.2:jar'])
        poms = [c[4:] for c in calls if c.startswith('pom=') and c != 'pom=']
        self.assertEqual(len(poms), 4)
        first, second = poms[0], poms[2]
        for pom in (first, second):
            self.assertIn('<dependency><groupId>io.quarkus.platform</groupId><artifactId>quarkus-bom</artifactId><version>3.33.5</version>'
                          '<type>pom</type><scope>import</scope></dependency>', pom)
            for forbidden in ('<build', '<plugin', '<extension', '<profile', '<parent', '<repositor', 'quarkus-maven-plugin'):
                self.assertNotIn(forbidden, pom)
        self.assertIn('<dependency><groupId>io.quarkus</groupId><artifactId>quarkus-arc</artifactId><type>jar</type><scope>compile</scope></dependency>', first)
        self.assertIn('<artifactId>assertj-core</artifactId><type>jar</type><scope>test</scope><version>3.27.7</version>', first)
        self.assertIn('<artifactId>t</artifactId><type>test-jar</type><scope>test</scope><classifier>tests</classifier>', first)
        self.assertIn('<artifactId>quarkus-arc-deployment</artifactId><type>jar</type><scope>compile</scope><version>3.33.5</version>', second)
        # Conditional dependencies in either form; a malformed one is skipped.
        self.assertIn('<artifactId>quarkus-flyway-mysql</artifactId><type>jar</type><scope>compile</scope><version>3.33.5</version>', second)
        self.assertIn('<artifactId>x</artifactId><type>jar</type><scope>compile</scope><version>3.33.5</version>', second)
        self.assertNotIn('bad', second)
        self.assertIn('Skipping conditional dependency bad${x}', result.stdout)
        # Each generated POM is alone in its directory.
        self.assertTrue(all(c.endswith(' files=pom.xml') for c in calls if c.startswith('cwd=') and '/platform.' in c))
        self.assertEqual(marker.splitlines()[3:], ['platform-dependencies 4',
                                                   'platform-deployment-artifact io.quarkus:quarkus-arc-deployment:jar:-:compile:3.33.5',
                                                   'platform-deployment-artifact io.quarkus:quarkus-flyway-mysql:jar:-:compile:3.33.5',
                                                   'platform-deployment-artifact io.quarkus:x:jar:-:compile:3.33.5'])
        self.assertEqual((summary['platformDependencies'], summary['platformDeploymentArtifacts']), (4, 3))
        # Without a list nothing changes.
        result, calls, summary, marker, _, _ = self.resolve('a:b:1:jar', platform='')
        self.assertEqual((result.returncode, len(calls), summary['platformDependencies']), (0, 2, 0))
        self.assertNotIn('platform-', marker)
        # A failing goal fails the task before the marker and the result.
        result, calls, summary, marker, _, _ = self.resolve('a:b:1:pom', platform=self.PLATFORM, fail_on='goal:%s:resolve' % dep)
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual((summary, marker), (None, None))

    def test_every_derived_download_passes_the_release_check_before_any_request(self):
        # #1499 audit: a BOM can manage a versionless JUnit Platform engine,
        # so the launcher version (and every other coordinate the task
        # derives) names no validated input. Whatever the resolution lists,
        # no coordinate the release check refuses is ever requested: the
        # task fails first, before the marker and the result.
        self.require_java()
        dep = 'org.apache.maven.plugins:maven-dependency-plugin:3.8.1'

        def requested(calls):
            return [c.split('-Dartifact=')[1].split()[0] for c in calls if '-Dartifact=' in c]

        artifacts = 'io.quarkus.platform:quarkus-bom:3.33.5:pom'
        # A snapshot or timestamped-snapshot engine: the resolution is
        # refused as listed, so no launcher (or other derived) request.
        for engine in ('1.11.0-SNAPSHOT', '1.11.0-snapshot', '1.11.0-20240101.123456-7'):
            result, calls, summary, marker, _, _ = self.resolve(artifacts, platform=self.PLATFORM, engine=engine)
            self.assertEqual(result.returncode, 1, (engine, result.stderr))
            self.assertIn('resolved a snapshot version', result.stderr)
            self.assertEqual(requested(calls), [artifacts], engine)
            self.assertNotIn('junit-platform-launcher', '\n'.join(calls))
            self.assertEqual((summary, marker), (None, None), engine)
        # A listed engine version the release grammar refuses that is no
        # snapshot (no leading digit): resolve's own check refuses the
        # launcher before Maven sees it.
        result, calls, summary, marker, _, _ = self.resolve(artifacts, platform=self.PLATFORM, engine='v1.11.0')
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn('refused coordinate org.junit.platform:junit-platform-launcher:v1.11.0:jar', result.stderr)
        self.assertNotIn('junit-platform-launcher', '\n'.join(requested(calls)))
        self.assertEqual((summary, marker), (None, None))
        # The platform properties coordinate is derived from a BOM's: one
        # the grammar refuses (an artifactId past 128 characters once
        # suffixed) is never requested.
        long_bom = 'b' * 120
        result, calls, summary, marker, _, _ = self.resolve(
            'g:%s:1.0:pom' % long_bom, platform='bom:g:%s:1.0\ndep:io.quarkus:quarkus-arc:jar:-:compile:-' % long_bom)
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn('refused coordinate g:%s-quarkus-platform-properties:1.0:properties' % long_bom, result.stderr)
        self.assertNotIn('quarkus-platform-properties', '\n'.join(requested(calls)))
        self.assertEqual((summary, marker), (None, None))
        # Control: a release engine resolves its launcher, and every
        # requested coordinate passed the check (Maven saw only those).
        result, calls, summary, _, _, _ = self.resolve(artifacts, platform=self.PLATFORM, engine='1.11.0')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(requested(calls)[-1], 'org.junit.platform:junit-platform-launcher:1.11.0:jar')
        self.assertEqual([c.split()[-1] for c in calls if c.split()[-1].startswith(dep + ':') and '-Dartifact=' not in c],
                         [dep + ':resolve', dep + ':list'] * 2)

    def test_resolve_refuses_an_invalid_platform_list_before_maven(self):
        for value in ('<project/>', 'dep:g:b:jar:-:compile:-', 'bom:g:a:1\nbom:g:a:1', 'bom:g:a:1\n', 'bom:g:a:1-SNAPSHOT',
                      'bom:g:a:1\ndep:g:b:jar:-:system:-', 'bom:g:a:1\nplugin:g:p:1', 'bom:g:a:${v}', 'bom:g:a:1 -Dx=y',
                      'bom:g:a:1\ndep:g:b:jar:-:compile:1.0-20240101.123456-7', 'bom:g\u00e9:a:1',
                      'bom:g:a:1' + '\ndep:g:b:jar:-:compile:-' * 256, 'bom:g:a:' + '1' * 64 + '\n' + 'x' * 65536):
            result, calls, summary, marker, _, _ = self.resolve('a:b:1:pom', platform=value)
            self.assertEqual(result.returncode, 2, (value[:40], result.stderr))
            self.assertEqual((calls, summary, marker), ([], None, None), value[:40])

    def test_resolve_fails_the_task_when_maven_fails(self):
        # Maven fails on the second coordinate after resolving the first:
        # the step fails, with neither the marker nor a success result.
        result, calls, summary, marker, _, _ = self.resolve('a:b:1:jar\nc:d:2:jar\ne:f:3:jar', fail_on='c:d:2:jar')
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual((len(calls), summary, marker), (4, None, None))
        result, _, summary, marker, _, _ = self.resolve('a:b:1:jar\nc:d:2:jar')
        self.assertEqual((result.returncode, summary['artifacts']), (0, 2), 'control')
        text = step('maven-dependency-overlay', 'resolve')['script']
        self.assertIn('set -euo pipefail', text)
        self.assertNotIn('onError', step('maven-dependency-overlay', 'resolve'), 'a failed resolution must stop before seal')

    def require_java(self):
        """The metadata reader runs on the real JDK. Skip only outside CI:
        GitHub's ubuntu runners ship one, so a missing JDK there fails."""
        if shutil.which('java', path='/usr/local/bin:/usr/bin:/bin'):
            return
        if os.environ.get('CI'):
            self.fail('the Quarkus extension metadata tests need a JDK on PATH in CI')
        self.skipTest('the metadata reader needs a JDK')

    SERVER = 'io.quarkiverse.openapi.generator:quarkus-openapi-generator-server:2.25.0:jar'
    SERVER_DEPLOYMENT = 'io.quarkiverse.openapi.generator:quarkus-openapi-generator-server-deployment:2.25.0:jar'
    # As the 2.25.0 jar ships it: java.util.Properties escapes the colons.
    SERVER_PROPERTIES = ('#Generated\ndeployment-artifact=io.quarkiverse.openapi.generator\\:'
                         'quarkus-openapi-generator-server-deployment\\:2.25.0\nrequires-quarkus-version=[3.33,)\n')

    def test_resolve_adds_the_deployment_artifact_of_a_quarkus_extension(self):
        self.require_java()
        # #1080: quarkus-super-heroes #35 sealed an overlay with the runtime
        # jar only, and code generation failed offline on its deployment
        # artifact, which no POM names.
        result, calls, summary, marker, overlay, directory = self.resolve(
            self.SERVER + '\norg.apache.commons:commons-text:1.10.0:jar\nio.quarkus.platform:quarkus-bom:3.40.1:pom',
            extensions={self.SERVER: self.SERVER_PROPERTIES})
        self.assertEqual(result.returncode, 0, result.stderr)
        artifacts = [c.split('-Dartifact=')[1].split()[0] for c in calls[0::2]]
        self.assertEqual(artifacts, [self.SERVER, 'org.apache.commons:commons-text:1.10.0:jar',
                                     'io.quarkus.platform:quarkus-bom:3.40.1:pom', self.SERVER_DEPLOYMENT])
        # The same pinned plugin, transitive, in the same empty directory.
        self.assertEqual(calls[6], '-B -ntp -C -s %s/settings.xml -Dmaven.repo.local=%s '
                                   'org.apache.maven.plugins:maven-dependency-plugin:3.8.1:get '
                                   '-Dartifact=%s -Dtransitive=true' % (directory, overlay, self.SERVER_DEPLOYMENT))
        self.assertRegex(calls[7], r'^cwd=\S+/overlay\.\w+ files=$')
        self.assertEqual(marker.splitlines()[1:], [self.SERVER, 'org.apache.commons:commons-text:1.10.0:jar',
                                                   'io.quarkus.platform:quarkus-bom:3.40.1:pom',
                                                   'deployment-artifact ' + self.SERVER_DEPLOYMENT])
        self.assertEqual((summary['artifacts'], summary['deploymentArtifacts'], summary['files']), (3, 1, 5))
        self.assertIn('deployment artifact ' + self.SERVER_DEPLOYMENT, result.stdout)

    def test_resolve_adds_no_deployment_artifact_twice_or_for_other_artifacts(self):
        self.require_java()
        # Requested already: resolved once. A jar without the metadata, or
        # with an empty value, and a BOM add nothing.
        result, calls, summary, marker, _, _ = self.resolve(
            self.SERVER + '\n' + self.SERVER_DEPLOYMENT + '\na:plain:1:jar\na:empty:1:jar\na:bom:1:pom',
            extensions={self.SERVER: self.SERVER_PROPERTIES, 'a:empty:1:jar': 'deployment-artifact=\n'})
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(calls), 10)
        self.assertEqual(summary['deploymentArtifacts'], 0)
        self.assertNotIn('deployment-artifact ', marker)
        # Two requested extensions with the same deployment artifact.
        other = 'io.quarkiverse.openapi.generator:other:2.25.0:jar'
        result, calls, summary, marker, _, _ = self.resolve(
            self.SERVER + '\n' + other, extensions={self.SERVER: self.SERVER_PROPERTIES, other: self.SERVER_PROPERTIES})
        self.assertEqual((result.returncode, len(calls), summary['deploymentArtifacts']), (0, 6, 1), result.stderr)
        # Every separator and escape of java.util.Properties, as the Quarkus
        # bootstrap reads the file; a repeated key keeps the last value.
        for text in ('deployment-artifact = g\\:a-deployment\\:1.0\n', '  deployment-artifact:g:a-deployment:1.0\r\n',
                     'deployment-artifact g:a-deployment:1.0\n', 'deployment-artifact=g:a-deploy\\\n    ment:1.0\n',
                     'deployment-artifact=g:x:1.0\ndeployment-artifact=g:a-deployment:1.0\n'):
            result, calls, summary, _, _, _ = self.resolve('g:a:1.0:jar', extensions={'g:a:1.0:jar': text})
            self.assertEqual(result.returncode, 0, (text, result.stderr))
            self.assertIn('-Dartifact=g:a-deployment:1.0:jar', calls[2], text)

    def test_resolve_refuses_a_deployment_artifact_outside_the_release_grammar(self):
        self.require_java()
        # The value comes from a downloaded jar: anything a requested
        # coordinate could not be fails the task before Maven sees it, so
        # seal never runs.
        for value in ('g\\:a-deployment\\:1.0-SNAPSHOT', 'g:a-deployment:1.0-20260101.101010-1', 'g:a-deployment:[1.0,)',
                      'g:a-deployment:${quarkus.version}', 'g:a-deployment', 'g:a-deployment:1.0:pom', '../x:a:1.0',
                      'g:a-deployment:1.0 -Dx=y', 'g:a-deployment:1.0\\u000ag:b-deployment:1.0',
                      'g:a-deployment:1.0\\\n  :x', 'g:a-deployment:$(id)', 'g\u00e9:a-deployment:1.0',
                      'g:a-d\u00e9ployment:1.0', 'g:a-deployment:1.0\u00e9', 'g:a-deployment:\uff11.0'):
            text = 'deployment-artifact=%s\n' % value
            result, calls, summary, marker, _, _ = self.resolve('g:a:1.0:jar', extensions={'g:a:1.0:jar': text})
            self.assertNotEqual(result.returncode, 0, value)
            self.assertEqual((len(calls), summary, marker), (2, None, None), value)
        # Only the exact entry is read: jar xf would also extract an entry
        # the name is a prefix of.
        result, calls, summary, _, _, _ = self.resolve('g:a:1.0:jar', extensions={'g:a:1.0:jar': {
            'META-INF/quarkus-extension.properties.bak': 'deployment-artifact=g:bak:1.0\n',
            'META-INF/quarkus-extension.properties/x': 'deployment-artifact=g:dir:1.0\n'}})
        self.assertEqual((result.returncode, len(calls), summary['deploymentArtifacts']), (0, 2, 0), result.stderr)
        # A highly compressible entry is read up to the bound, never in full.
        result, calls, summary, _, _, _ = self.resolve(
            'g:a:1.0:jar', extensions={'g:a:1.0:jar': 'deployment-artifact=g:d:1.0\n' + '#' * (64 << 20)})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('oversized extension metadata', result.stderr)
        self.assertEqual((len(calls), summary), (2, None))
        # Oversized metadata and an unreadable jar fail the same way.
        result, calls, summary, _, _, _ = self.resolve(
            'g:a:1.0:jar', extensions={'g:a:1.0:jar': 'x=' + 'y' * 70000 + '\ndeployment-artifact=g:d:1.0\n'})
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual((len(calls), summary), (2, None))
        result, calls, summary, _, _, _ = self.resolve('g:a:1.0:jar', corrupt=('g:a:1.0:jar',))
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual((len(calls), summary), (2, None))
        # A failed deployment resolution fails the task too.
        result, calls, summary, marker, _, _ = self.resolve(self.SERVER, fail_on=self.SERVER_DEPLOYMENT,
                                                            extensions={self.SERVER: self.SERVER_PROPERTIES})
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual((len(calls), summary, marker), (4, None, None))

    def test_overlay_pipeline_shape(self):
        pipeline = by_kind('Pipeline')[OVERLAY_PIPELINE]['spec']
        tasks = {t['name']: t for t in pipeline['tasks']}
        self.assertEqual(list(tasks), ['prepare', 'resolve', 'seal'])
        self.assertEqual((tasks['resolve']['runAfter'], tasks['seal']['runAfter']), (['prepare'], ['resolve']))
        # busy and sealed skip resolve and seal; the run still succeeds.
        for name in ('resolve', 'seal'):
            self.assertEqual(tasks[name]['when'], [{'input': '$(tasks.prepare.results.state)', 'operator': 'in', 'values': ['prepared']}])
        self.assertNotIn('when', tasks['prepare'])
        # The sealer tasks mount nothing; only resolve sees the work claim
        # and the repository manager settings.
        self.assertNotIn('workspaces', tasks['prepare'])
        self.assertNotIn('workspaces', tasks['seal'])
        self.assertEqual({w['name'] for w in tasks['resolve']['workspaces']}, {'overlay', 'maven-settings'})
        claim = by_kind('Task')['dependency-overlay-claim']['spec']
        self.assertNotIn('workspaces', claim)
        self.assertNotIn('volumes', claim)
        self.assertEqual({p['name']: p['value'] for p in tasks['prepare']['params']}['phase'], 'prepare')
        self.assertEqual({p['name']: p['value'] for p in tasks['seal']['params']}['phase'], 'seal')
        resolve = by_kind('Task')['maven-dependency-overlay']['spec']
        self.assertIs({w['name']: w for w in resolve['workspaces']}['maven-settings'].get('readOnly'), True)
        # The resolve task uses the reviewed Maven image, never step-image.
        self.assertEqual({s['image'] for s in resolve['steps']}, {tekton.MAVEN_IMAGE})

    def test_admission_requires_the_sealer_only_where_the_chart_grants_it(self):
        rules = ' '.join(v['expression'] for v in by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelineruns']['spec']['validations'])
        self.assertIn("s.pipelineTaskName in ['prepare', 'seal']", rules)
        self.assertIn("'ai-sdlc-ci-overlay-sealer'", rules)
        self.assertIn("system:serviceaccount:ai-sdlc-runtime:ai-sdlc-verification-controller", rules)
        self.assertIn("'deps-overlay-' + p.value", rules)

    def claim_module(self):
        text = by_kind('Task')['dependency-overlay-claim']['spec']['steps'][0]['script']
        namespace = {'__name__': 'overlay_claim'}
        exec(compile(text, 'overlay_claim', 'exec'), namespace)
        return namespace


class FakeKubernetes:
    """A fake of the few API paths the overlay claim script uses."""

    def __init__(self):
        self.objects = {}
        self.calls = []
        self.bind_after = 1
        self.reads = {}
        self.fail = {}

    def call(self, method, path, body=None, content_type='application/json'):
        self.calls.append((method, path, body, content_type))
        base = path.split('?')[0]
        if (method, base) in self.fail:
            return self.fail[(method, base)], None
        if method == 'GET' and '?' in path:
            prefix = base + '/'
            selector = dict(p.split('=', 1) for p in path.split('?', 1)[1].split('&')).get('labelSelector', '')
            key, _, value = selector.replace('%3D', '=').replace('%2F', '/').partition('=')
            items = [o for p, o in self.objects.items() if p.startswith(prefix) and p.count('/') == prefix.count('/')
                     and (not key or (o.get('metadata', {}).get('labels') or {}).get(key) == value)]
            return 200, {'items': copy.deepcopy(items)}
        if method == 'GET':
            if base not in self.objects:
                return 404, None
            document = copy.deepcopy(self.objects[base])
            if base.startswith('/api/v1/namespaces/ai-sdlc-verifiers/') and 'status' not in document:
                self.reads[base] = self.reads.get(base, 0) + 1
                if self.reads[base] > self.bind_after:
                    self.objects[base]['status'] = {'phase': 'Bound'}
                    document['status'] = {'phase': 'Bound'}
            return 200, document
        if method == 'POST':
            target = base + '/' + body['metadata']['name']
            if target in self.objects:
                return 409, None
            created = copy.deepcopy(body)
            created['metadata'].setdefault('uid', 'uid-' + body['metadata']['name'][-6:])
            created['metadata']['creationTimestamp'] = '2026-12-07T10:00:00Z'
            if base.startswith('/api/v1/namespaces/ai-sdlc-ci/'):
                created['status'] = {'phase': 'Pending'}
            self.objects[target] = created
            return 201, copy.deepcopy(created)
        if method == 'PATCH':
            volume = self.objects[base]
            test, replace = body
            if volume['spec']['claimRef'].get('uid') != test['value']:
                return 422, None
            volume['spec']['claimRef'] = replace['value']
            return 200, copy.deepcopy(volume)
        if method == 'DELETE':
            if base not in self.objects:
                return 404, None
            uid = ((body or {}).get('preconditions') or {}).get('uid')
            if uid is not None and self.objects[base].get('metadata', {}).get('uid') != uid:
                return 409, None
            self.objects.pop(base)
            return 200, {}
        raise AssertionError(method)


PODS = '/api/v1/namespaces/ai-sdlc-ci/pods/'


def tekton_pod(name, pipeline, task, phase, claim=None):
    """A pod as Tekton creates it for a pipeline task, mounting claim."""
    volumes = [{'name': 'tekton-internal-workspace', 'emptyDir': {}}]
    if claim:
        volumes.append({'name': 'ws-abc', 'persistentVolumeClaim': {'claimName': claim}})
    return {'metadata': {'name': name, 'namespace': 'ai-sdlc-ci', 'uid': 'uid-' + name,
                         'labels': {'tekton.dev/pipeline': pipeline, 'tekton.dev/pipelineTask': task}},
            'spec': {'volumes': volumes}, 'status': {'phase': phase}}


class OverlayClaimScriptTests(unittest.TestCase):
    KEY = 'ab' * 32
    NAME = 'deps-overlay-' + KEY
    WORK = '/api/v1/namespaces/ai-sdlc-ci/persistentvolumeclaims/' + NAME
    SEALED = '/api/v1/namespaces/ai-sdlc-verifiers/persistentvolumeclaims/' + NAME
    VOLUME = '/api/v1/persistentvolumes/pvc-0f9e8d7c-1111-4000-8000-00000000abcd'
    RUN = 'deps-overlay-' + KEY[:32] + '-0a1b2c'
    RUNS = '/apis/tekton.dev/v1/namespaces/ai-sdlc-ci/pipelineruns/'

    def overlay_run(self, name, finished, created='2026-12-07T10:00:00Z'):
        run = {'metadata': {'name': name, 'uid': 'uid-' + name, 'creationTimestamp': created,
                            'labels': {'tekton.dev/pipeline': OVERLAY_PIPELINE}},
               'spec': {'pipelineRef': {'name': OVERLAY_PIPELINE}}, 'status': {}}
        if finished:
            run['status']['completionTime'] = '2026-12-07T09:00:00Z'
        return run

    def setUp(self):
        self.m = OverlayTaskTests.claim_module(self)
        self.api = FakeKubernetes()

    def bound_work_claim(self):
        self.api.objects[self.WORK] = {
            'metadata': {'name': self.NAME, 'namespace': 'ai-sdlc-ci', 'uid': 'work-uid',
                         'labels': {'ai-sdlc.io/dependency-state': 'resolving'},
                         'annotations': {'ai-sdlc.io/dependency-key': self.KEY}, 'creationTimestamp': '2026-12-07T09:00:00Z'},
            'spec': {'volumeName': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd'}, 'status': {'phase': 'Bound'}}
        self.api.objects[self.VOLUME] = {
            'metadata': {'name': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd', 'annotations': {'pv.kubernetes.io/provisioned-by': 'rancher.io/local-path'}},
            'spec': {'capacity': {'storage': '2Gi'}, 'accessModes': ['ReadWriteOnce'], 'storageClassName': 'standard',
                     'claimRef': {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim', 'namespace': 'ai-sdlc-ci',
                                  'name': self.NAME, 'uid': 'work-uid', 'resourceVersion': '7'}}}

    def test_prepare_creates_or_reuses_only_its_own_work_claim(self):
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', self.RUN), (self.NAME, 'prepared'))
        created = self.api.objects[self.WORK]
        self.assertEqual(created['metadata']['labels']['ai-sdlc.io/dependency-state'], 'resolving')
        self.assertEqual(created['metadata']['annotations'], {'ai-sdlc.io/dependency-key': self.KEY})
        self.assertEqual(created['spec'], {'accessModes': ['ReadWriteOnce'], 'resources': {'requests': {'storage': '2Gi'}}})
        # A failed earlier attempt left it: reused, not recreated.
        posts = len([c for c in self.api.calls if c[0] == 'POST'])
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', self.RUN), (self.NAME, 'prepared'))
        self.assertEqual(len([c for c in self.api.calls if c[0] == 'POST']), posts)
        self.api.objects[self.WORK]['metadata']['annotations']['ai-sdlc.io/dependency-key'] = 'cd' * 32
        with self.assertRaises(self.m['Refused']):
            self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', self.RUN)
        api = FakeKubernetes()
        self.m['prepare'](api, self.KEY, '4Gi', 'ai-sdlc-shared', 'ReadWriteMany', self.RUN)
        self.assertEqual(api.objects[self.WORK]['spec'], {'accessModes': ['ReadWriteMany'], 'resources': {'requests': {'storage': '4Gi'}},
                                                          'storageClassName': 'ai-sdlc-shared'})
        # A claim left with other settings is not reused.
        with self.assertRaises(self.m['Refused']):
            self.m['prepare'](api, self.KEY, '8Gi', 'ai-sdlc-shared', 'ReadWriteMany', self.RUN)
        with self.assertRaises(self.m['Refused']):
            self.m['prepare'](api, self.KEY, '4Gi', 'ai-sdlc-shared', 'ReadWriteOnce', self.RUN)

    def test_prepare_refuses_while_another_run_of_the_key_is_unfinished(self):
        # Its own run, finished runs and other keys' runs do not count.
        self.api.objects[self.RUNS + self.RUN] = self.overlay_run(self.RUN, False)
        self.api.objects[self.RUNS + 'deps-overlay-' + self.KEY[:32] + '-000001'] = self.overlay_run('deps-overlay-' + self.KEY[:32] + '-000001', True)
        self.api.objects[self.RUNS + 'deps-overlay-' + 'cd' * 16 + '-000002'] = self.overlay_run('deps-overlay-' + 'cd' * 16 + '-000002', False)
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', self.RUN), (self.NAME, 'prepared'))
        self.api.objects.pop(self.WORK)
        other = 'deps-overlay-' + self.KEY[:32] + '-000003'
        self.api.objects[self.RUNS + other] = self.overlay_run(other, False, created='2026-12-07T09:59:00Z')
        # It yields to the older run (succeeds as busy, so resolve and seal are skipped and the
        # verifier keeps waiting for the other run's claim) without creating
        # anything or holding a pod.
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', self.RUN), (self.NAME, 'busy'))
        self.assertNotIn(self.WORK, self.api.objects, 'nothing created while another run may write')
        # An overlay sealed already: nothing to do.
        self.api.objects[self.SEALED] = {'metadata': {'name': self.NAME, 'labels': {'ai-sdlc.io/dependency-state': 'sealed'},
                                                      'annotations': {'ai-sdlc.io/dependency-key': self.KEY}},
                                         'spec': {'volumeName': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd'}}
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', self.RUN), (self.NAME, 'sealed'))

    def test_of_two_unfinished_runs_only_the_newer_yields(self):
        # Two overlapping runs of the key: each one's prepare sees the other
        # unfinished. The older proceeds, the newer yields, so one resolves.
        older, newer = 'deps-overlay-' + self.KEY[:32] + '-aaaaaa', 'deps-overlay-' + self.KEY[:32] + '-bbbbbb'
        self.api.objects[self.RUNS + older] = self.overlay_run(older, False, created='2026-12-07T10:00:00Z')
        self.api.objects[self.RUNS + newer] = self.overlay_run(newer, False, created='2026-12-07T10:00:05Z')
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', newer), (self.NAME, 'busy'))
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', older), (self.NAME, 'prepared'))
        # Created in the same second: the name breaks the tie, the same way
        # for both.
        self.api.objects.pop(self.WORK)
        self.api.objects[self.RUNS + newer]['metadata']['creationTimestamp'] = '2026-12-07T10:00:00Z'
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', newer), (self.NAME, 'busy'))
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', older), (self.NAME, 'prepared'))
        # A run not listed yet counts as the newest.
        self.api.objects.pop(self.WORK)
        unlisted = 'deps-overlay-' + self.KEY[:32] + '-cccccc'
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', unlisted), (self.NAME, 'busy'))
        # A newer unfinished run never makes an older one yield.
        self.api.objects[self.RUNS + older]['status']['completionTime'] = '2026-12-07T10:01:00Z'
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', older), (self.NAME, 'prepared'))

    def test_seal_moves_the_volume_to_a_claim_created_sealed(self):
        self.bound_work_claim()
        self.assertEqual(self.m['seal'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', sleep=lambda _: None), self.NAME)
        patch = next(c for c in self.api.calls if c[0] == 'PATCH')
        self.assertEqual((patch[1], patch[3]), (self.VOLUME, 'application/json-patch+json'))
        self.assertEqual(patch[2], [
            {'op': 'test', 'path': '/spec/claimRef/uid', 'value': 'work-uid'},
            {'op': 'replace', 'path': '/spec/claimRef', 'value': {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim',
                                                                  'namespace': 'ai-sdlc-verifiers', 'name': self.NAME}}])
        sealed = self.api.objects[self.SEALED]
        self.assertEqual(sealed['metadata']['labels'], {'app.kubernetes.io/part-of': 'ai-sdlc', 'ai-sdlc.io/dependency-state': 'sealed'})
        self.assertEqual(sealed['metadata']['annotations'], {'ai-sdlc.io/dependency-key': self.KEY})
        # The installation's mode and size, the volume's class.
        self.assertEqual(sealed['spec'], {'accessModes': ['ReadWriteOnce'], 'volumeName': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd', 'storageClassName': 'standard',
                                          'volumeMode': 'Filesystem', 'resources': {'requests': {'storage': '2Gi'}}})
        # The patch precedes the claim, and the work claim goes last.
        order = [(c[0], c[1]) for c in self.api.calls if c[0] != 'GET']
        self.assertEqual(order, [('PATCH', self.VOLUME), ('POST', '/api/v1/namespaces/ai-sdlc-verifiers/persistentvolumeclaims'),
                                 ('DELETE', self.WORK)])
        # Idempotent once sealed: nothing is written again.
        self.api.calls.clear()
        self.assertEqual(self.m['seal'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', sleep=lambda _: None), self.NAME)
        self.assertEqual([c[0] for c in self.api.calls], ['GET'])

    def test_seal_resumes_after_the_volume_moved(self):
        self.bound_work_claim()
        self.api.objects[self.VOLUME]['spec']['claimRef'] = {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim',
                                                             'namespace': 'ai-sdlc-verifiers', 'name': self.NAME}
        self.assertEqual(self.m['seal'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', sleep=lambda _: None), self.NAME)
        self.assertNotIn('PATCH', [c[0] for c in self.api.calls])
        self.assertIn(self.SEALED, self.api.objects)

    def test_seal_resumes_after_the_volume_moved_and_the_work_claim_was_lost(self):
        self.bound_work_claim()
        self.api.objects[self.WORK]['status'] = {'phase': 'Lost'}
        self.api.objects[self.VOLUME]['spec']['claimRef'] = {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim',
                                                             'namespace': 'ai-sdlc-verifiers', 'name': self.NAME}
        self.assertEqual(self.m['seal'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', sleep=lambda _: None), self.NAME)
        self.assertNotIn('PATCH', [c[0] for c in self.api.calls])
        self.assertIn(self.SEALED, self.api.objects)
        # A Lost work claim whose volume did not move is refused.
        api = FakeKubernetes()
        self.api = api
        self.bound_work_claim()
        api.objects[self.WORK]['status'] = {'phase': 'Lost'}
        with self.assertRaises(self.m['Refused']):
            self.m['seal'](api, self.KEY, '2Gi', '', 'ReadWriteOnce', sleep=lambda _: None)

    def test_seal_resumes_after_the_claim_was_created(self):
        self.bound_work_claim()
        self.api.objects[self.VOLUME]['spec']['claimRef'] = {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim',
                                                             'namespace': 'ai-sdlc-verifiers', 'name': self.NAME}
        self.api.objects[self.SEALED] = {'metadata': {'name': self.NAME, 'labels': {'ai-sdlc.io/dependency-state': 'sealed'},
                                                      'annotations': {'ai-sdlc.io/dependency-key': self.KEY}},
                                         'spec': {'volumeName': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd'}}
        self.assertEqual(self.m['seal'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', sleep=lambda _: None), self.NAME)
        self.assertEqual([c[0] for c in self.api.calls if c[0] != 'GET'], ['DELETE'], 'only the bind and the work claim were left')
        self.assertNotIn(self.WORK, self.api.objects)

    def test_seal_refuses_what_is_not_this_overlays_work(self):
        cases = {
            'unbound': lambda: self.api.objects[self.WORK].update(status={'phase': 'Pending'}),
            'other key': lambda: self.api.objects[self.WORK]['metadata']['annotations'].update({'ai-sdlc.io/dependency-key': 'cd' * 32}),
            'sealed label': lambda: self.api.objects[self.WORK]['metadata']['labels'].update({'ai-sdlc.io/dependency-state': 'sealed'}),
            'other claim': lambda: self.api.objects[self.VOLUME]['spec']['claimRef'].update(uid='other'),
            'cache volume': lambda: self.api.objects[self.VOLUME]['spec']['claimRef'].update(name='ai-sdlc-ci-maven-cache-0'),
            'pod-exclusive': lambda: self.api.objects[self.VOLUME]['spec'].update(accessModes=['ReadWriteOncePod']),
            'static volume': lambda: self.api.objects[self.VOLUME]['metadata'].pop('annotations'),
            'no class': lambda: self.api.objects[self.VOLUME]['spec'].pop('storageClassName'),
            'other mode': lambda: self.api.objects[self.VOLUME]['spec'].update(accessModes=['ReadWriteMany']),
            'foreign sealed claim': lambda: self.api.objects.update({self.SEALED: {'metadata': {'labels': {}, 'annotations': {}}}}),
            'no work claim': lambda: self.api.objects.pop(self.WORK),
        }
        for label, change in cases.items():
            self.api = FakeKubernetes()
            self.bound_work_claim()
            change()
            with self.assertRaises(self.m['Refused'], msg=label):
                self.m['seal'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', sleep=lambda _: None)
            self.assertNotIn('PATCH', [c[0] for c in self.api.calls], label)

    def test_seal_refuses_a_claim_that_never_binds(self):
        self.bound_work_claim()
        self.api.bind_after = 10 ** 6
        with self.assertRaises(self.m['Refused']):
            self.m['seal'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', wait=0, sleep=lambda _: None)
        self.assertIn(self.WORK, self.api.objects, 'the work claim stays for a rerun')

    def test_seal_releases_the_finished_resolve_pod_before_deleting_the_work_claim(self):
        # Issue #1066: claim protection kept the moved work claim Terminating
        # while the run's finished resolve pod still named it (70-79 minutes
        # live, until the run was collected).
        self.bound_work_claim()
        other = 'deps-overlay-' + 'cd' * 32
        pods = {
            'resolve': tekton_pod('r-resolve-pod', OVERLAY_PIPELINE, 'resolve', 'Succeeded', self.NAME),
            'failed-retry': tekton_pod('r0-resolve-pod', OVERLAY_PIPELINE, 'resolve', 'Failed', self.NAME),
            'prepare': tekton_pod('r-prepare-pod', OVERLAY_PIPELINE, 'prepare', 'Succeeded'),
            'other key': tekton_pod('o-resolve-pod', OVERLAY_PIPELINE, 'resolve', 'Succeeded', other),
            'other running': tekton_pod('p-resolve-pod', OVERLAY_PIPELINE, 'resolve', 'Running', other),
            'build': tekton_pod('b-build-pod', 'ai-sdlc-maven-build-test', 'resolve', 'Succeeded', self.NAME),
        }
        for pod in pods.values():
            self.api.objects[PODS + pod['metadata']['name']] = pod
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(self.m['seal'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', sleep=lambda _: None), self.NAME)
        left = {p.rsplit('/', 1)[1] for p in self.api.objects if p.startswith(PODS)}
        self.assertEqual(left, {'r-prepare-pod', 'o-resolve-pod', 'p-resolve-pod', 'b-build-pod'})
        # Listed by the pipeline's label only; each deletion carries the pod's
        # UID, and the pods go before the work claim.
        listing = next(c for c in self.api.calls if c[0] == 'GET' and c[1].startswith(PODS.rstrip('/') + '?'))
        self.assertIn('labelSelector=tekton.dev%2Fpipeline%3D' + OVERLAY_PIPELINE, listing[1])
        deletes = [c for c in self.api.calls if c[0] == 'DELETE']
        self.assertEqual([c[1] for c in deletes], [PODS + 'r-resolve-pod', PODS + 'r0-resolve-pod', self.WORK])
        self.assertEqual([c[2]['preconditions']['uid'] for c in deletes[:2]], ['uid-r-resolve-pod', 'uid-r0-resolve-pod'])

    def test_seal_still_seals_when_pods_cannot_be_released(self):
        # An installation whose chart does not grant the pod verbs yet: the
        # claim is sealed and the work claim deleted; it goes when the run
        # is collected, as before.
        self.bound_work_claim()
        self.api.fail[('GET', PODS.rstrip('/'))] = 403
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(self.m['seal'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', sleep=lambda _: None), self.NAME)
        self.assertNotIn(self.WORK, self.api.objects)
        self.assertIn('HTTP 403', out.getvalue())
        api = FakeKubernetes()
        self.api = api
        self.bound_work_claim()
        pod = tekton_pod('r-resolve-pod', OVERLAY_PIPELINE, 'resolve', 'Succeeded', self.NAME)
        api.objects[PODS + 'r-resolve-pod'] = pod
        api.fail[('DELETE', PODS + 'r-resolve-pod')] = 403
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(self.m['seal'](api, self.KEY, '2Gi', '', 'ReadWriteOnce', sleep=lambda _: None), self.NAME)
        self.assertIn(self.SEALED, api.objects)

    def test_release_reads_the_pods_in_small_pages(self):
        # Many pods of the pipeline (each with its step scripts): the listing
        # follows metadata.continue in pages far below the response bound.
        self.bound_work_claim()
        for i in range(45):
            pod = tekton_pod('r%02d-resolve-pod' % i, OVERLAY_PIPELINE, 'resolve', 'Succeeded', self.NAME if i == 44 else None)
            self.api.objects[PODS + pod['metadata']['name']] = pod
        real = self.api.call
        pages = []

        def paged(method, path, body=None, content_type='application/json'):
            if method == 'GET' and path.startswith(PODS.rstrip('/') + '?'):
                query = urllib.parse.parse_qs(path.split('?', 1)[1])
                limit, start = int(query['limit'][0]), int(query.get('continue', ['0'])[0])
                status, document = real(method, path, body, content_type)
                items = sorted(document['items'], key=lambda o: o['metadata']['name'])
                pages.append(limit)
                rest = {'continue': str(start + limit)} if start + limit < len(items) else {}
                return status, {'items': items[start:start + limit], 'metadata': rest}
            return real(method, path, body, content_type)
        self.api.call = paged
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(self.m['seal'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', sleep=lambda _: None), self.NAME)
        self.assertEqual(pages, [20, 20, 20])
        self.assertNotIn(PODS + 'r44-resolve-pod', self.api.objects)
        self.assertNotIn(self.WORK, self.api.objects)

    def test_a_sealed_prepare_releases_a_terminating_work_claim_without_waiting(self):
        self.terminating_work_claim()
        self.api.objects[self.SEALED] = {'metadata': {'name': self.NAME, 'labels': {'ai-sdlc.io/dependency-state': 'sealed'},
                                                      'annotations': {'ai-sdlc.io/dependency-key': self.KEY}},
                                         'spec': {'volumeName': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd'}}
        self.api.objects[PODS + 'r-resolve-pod'] = tekton_pod('r-resolve-pod', OVERLAY_PIPELINE, 'resolve', 'Succeeded', self.NAME)
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', self.RUN,
                                               sleep=lambda _: self.fail('no wait')), (self.NAME, 'sealed'))
        self.assertNotIn(PODS + 'r-resolve-pod', self.api.objects)
        self.assertNotIn(self.WORK, self.api.objects)
        self.assertNotIn('POST', [c[0] for c in self.api.calls])

    def terminating_work_claim(self):
        self.bound_work_claim()
        self.api.objects[self.WORK]['metadata']['deletionTimestamp'] = '2026-12-07T09:30:00Z'
        self.api.objects[self.WORK]['metadata']['finalizers'] = ['kubernetes.io/pvc-protection']
        self.api.objects[self.WORK]['status'] = {'phase': 'Lost'}
        real = self.api.call

        def protected(method, path, body=None, content_type='application/json'):
            # Claim protection: the claim goes once no pod names it.
            status, document = real(method, path, body, content_type)
            if method == 'DELETE' and path.startswith(PODS) and self.WORK in self.api.objects and not any(
                    v.get('persistentVolumeClaim', {}).get('claimName') == self.NAME
                    for p, o in self.api.objects.items() if p.startswith(PODS) for v in o['spec']['volumes']):
                self.api.objects.pop(self.WORK)
            return status, document
        self.api.call = protected

    def test_prepare_waits_for_a_terminating_work_claim_after_releasing_its_finished_pod(self):
        self.terminating_work_claim()
        self.api.objects[PODS + 'r-resolve-pod'] = tekton_pod('r-resolve-pod', OVERLAY_PIPELINE, 'resolve', 'Succeeded', self.NAME)
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', self.RUN, sleep=lambda _: None),
                             (self.NAME, 'prepared'))
        # A fresh work claim replaced the Terminating one.
        created = self.api.objects[self.WORK]
        self.assertNotIn('deletionTimestamp', created['metadata'])
        self.assertEqual(created['metadata']['labels']['ai-sdlc.io/dependency-state'], 'resolving')
        self.assertNotIn(PODS + 'r-resolve-pod', self.api.objects)

    def test_prepare_waits_for_a_terminating_work_claim_with_a_bound(self):
        # A pod that is not finished keeps it: never deleted, and prepare
        # refuses after its bound instead of reusing a claim being deleted.
        self.terminating_work_claim()
        self.api.objects[PODS + 'x-resolve-pod'] = tekton_pod('x-resolve-pod', OVERLAY_PIPELINE, 'resolve', 'Running', self.NAME)
        slept = []
        with self.assertRaises(self.m['Refused']) as refused:
            self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', self.RUN, wait=0, sleep=slept.append)
        self.assertIn('still being deleted', str(refused.exception))
        self.assertIn(PODS + 'x-resolve-pod', self.api.objects)
        self.assertNotIn('POST', [c[0] for c in self.api.calls])
        # It polls until the claim goes, then creates the new one.
        reads = []
        real = self.api.call

        def eventually(method, path, body=None, content_type='application/json'):
            if method == 'GET' and path == self.WORK:
                reads.append(path)
                if len(reads) == 4:
                    self.api.objects.pop(self.WORK, None)
            return real(method, path, body, content_type)
        self.api.call = eventually
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', self.RUN, sleep=slept.append),
                         (self.NAME, 'prepared'))
        self.assertEqual(slept, [2, 2])

    def test_prepare_re_releases_while_waiting_for_a_terminating_work_claim(self):
        # Audit L3: a pod that finishes during prepare's wait is released on
        # the next poll, so the claim goes without waiting for the bound.
        self.terminating_work_claim()
        pod = PODS + 'x-resolve-pod'
        self.api.objects[pod] = tekton_pod('x-resolve-pod', OVERLAY_PIPELINE, 'resolve', 'Running', self.NAME)
        slept = []

        def finishes(seconds):
            slept.append(seconds)
            self.api.objects[pod]['status']['phase'] = 'Failed'
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(self.m['prepare'](self.api, self.KEY, '2Gi', '', 'ReadWriteOnce', self.RUN, sleep=finishes),
                             (self.NAME, 'prepared'))
        self.assertEqual(slept, [2])
        self.assertNotIn(pod, self.api.objects)
        self.assertNotIn('deletionTimestamp', self.api.objects[self.WORK]['metadata'])

    def test_collect_bounds_overlays_by_count_and_age_and_removes_finished_runs(self):
        now = self.m['timestamp']('2026-12-07T12:00:00Z')
        prefix = '/api/v1/namespaces/ai-sdlc-verifiers/persistentvolumeclaims/'
        def claim(name, hours, state='sealed', namespace='ai-sdlc-verifiers'):
            stamp = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(now - hours * 3600))
            return {'metadata': {'name': name, 'namespace': namespace, 'creationTimestamp': stamp, 'uid': 'uid-' + name,
                                 'labels': {'ai-sdlc.io/dependency-state': state}}}
        names = ['deps-overlay-%064x' % i for i in range(20)]
        for i, name in enumerate(names):
            self.api.objects[prefix + name] = claim(name, i)
        current = names[19]  # the oldest is the overlay just sealed: never collected
        cache = 'deps-' + 'ef' * 32
        self.api.objects[prefix + cache] = claim(cache, 500)
        stale = 'deps-overlay-' + '01' * 32
        self.api.objects['/api/v1/namespaces/ai-sdlc-ci/persistentvolumeclaims/' + stale] = claim(stale, 200, 'resolving', 'ai-sdlc-ci')
        fresh = 'deps-overlay-' + '02' * 32
        self.api.objects['/api/v1/namespaces/ai-sdlc-ci/persistentvolumeclaims/' + fresh] = claim(fresh, 1, 'resolving', 'ai-sdlc-ci')
        runs = '/apis/tekton.dev/v1/namespaces/ai-sdlc-ci/pipelineruns/'
        def run(name, finished_hours, pipeline=OVERLAY_PIPELINE):
            r = {'metadata': {'name': name, 'uid': 'uid-' + name, 'labels': {'tekton.dev/pipeline': pipeline}}, 'spec': {'pipelineRef': {'name': pipeline}}, 'status': {}}
            if finished_hours is not None:
                r['status']['completionTime'] = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(now - finished_hours * 3600))
            return r
        self.api.objects[runs + 'old'] = run('old', 2)
        self.api.objects[runs + 'recent'] = run('recent', 0.1)
        self.api.objects[runs + 'running'] = run('running', None)
        removed = self.m['collect'](self.api, current, now)
        kept = {p.rsplit('/', 1)[1] for p in self.api.objects if p.startswith(prefix)}
        # 15 newest others plus the current one: KEEP (16) overlays.
        self.assertEqual(kept, set(names[:15]) | {current, cache})
        self.assertNotIn('/api/v1/namespaces/ai-sdlc-ci/persistentvolumeclaims/' + stale, self.api.objects)
        self.assertIn('/api/v1/namespaces/ai-sdlc-ci/persistentvolumeclaims/' + fresh, self.api.objects)
        self.assertEqual({p.rsplit('/', 1)[1] for p in self.api.objects if p.startswith(runs)}, {'recent', 'running'})
        self.assertEqual(len(removed), 4 + 1 + 1)
        # A deletion carries the evaluated object's UID: a newer object of
        # the same name (409) is left alone.
        deletes = [c for c in self.api.calls if c[0] == 'DELETE']
        self.assertTrue(all(c[2]['preconditions']['uid'] == 'uid-' + c[1].rsplit('/', 1)[1] for c in deletes))
        replaced = names[14]
        self.api.objects[prefix + replaced] = claim(replaced, 400)
        real = self.api.call
        def swap(method, path, body=None, content_type='application/json'):
            if method == 'DELETE' and path == prefix + replaced:
                self.api.objects[path]['metadata']['uid'] = 'resealed'
            return real(method, path, body, content_type)
        self.api.call = swap
        self.assertNotIn(prefix + replaced, self.m['collect'](self.api, current, now))
        self.assertIn(prefix + replaced, self.api.objects)
        self.api.call = real
        # Age alone also collects.
        self.api.objects[prefix + names[0]]['metadata']['creationTimestamp'] = '2026-11-01T00:00:00Z'
        self.m['collect'](self.api, current, now)
        self.assertNotIn(prefix + names[0], self.api.objects)

    def test_main_validates_parameters_and_never_prints_bodies(self):
        base = {'PHASE': 'prepare', 'OVERLAY_KEY': self.KEY, 'CLAIM_SIZE': '2Gi', 'STORAGE_CLASS': '', 'ACCESS_MODE': 'ReadWriteOnce',
                'RUN_NAME': self.RUN}
        for key, bad in (('PHASE', 'delete'), ('OVERLAY_KEY', 'x'), ('CLAIM_SIZE', '1024Mi'), ('STORAGE_CLASS', 'Bad'),
                         ('ACCESS_MODE', 'ReadWriteOncePod'), ('RUN_NAME', 'other')):
            with contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(self.m['main'](dict(base, **{key: bad}), api=self.api), 2, key)
        self.assertEqual(self.api.calls, [])
        with tempfile.TemporaryDirectory() as directory:
            env = dict(base, RESULT=directory + '/claim', STATE_RESULT=directory + '/state')
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(self.m['main'](env, api=self.api), 0)
            self.assertEqual(Path(directory, 'claim').read_text(), self.NAME)
            self.assertEqual(Path(directory, 'state').read_text(), 'prepared')
            self.api.fail[('GET', self.WORK)] = 500
            err = io.StringIO()
            with contextlib.redirect_stderr(err):
                self.assertEqual(self.m['main'](env, api=self.api), 1)
            self.assertEqual(err.getvalue().strip(), 'GET ' + self.WORK + ' returned HTTP 500')

    def test_the_script_uses_no_network_but_the_api_and_reads_no_workspace(self):
        text = by_kind('Task')['dependency-overlay-claim']['spec']['steps'][0]['script']
        self.assertIn("'https://' + host + ':' + port", text)
        self.assertNotIn('workspaces', json.dumps(by_kind('Task')['dependency-overlay-claim']['spec']))
        for word in ('subprocess', 'socket.', 'print(document', 'print(raw', 'print(self.token', 'print(token'):
            self.assertNotIn(word, text)


class CachePipelineTests(unittest.TestCase):
    """#1057: the dependency cache pipeline fills a deps-<key> work claim from
    the trusted revision, module slot by module slot, and seals it."""

    def test_cache_pipeline_shape(self):
        spec = by_kind('Pipeline')[CACHE_PIPELINE]['spec']
        tasks = spec['tasks']
        slots = tekton.CACHE_PIPELINE_SLOTS
        fills = [name for i in range(1, slots + 1) for name in ('fill-%d' % i, 'fill-%d-browser' % i)]
        self.assertEqual([t['name'] for t in tasks], ['prepare', 'checkout'] + fills + ['seal'])
        by_name = {t['name']: t for t in tasks}
        # One chain: each task after the one before, so fills never write the
        # work claim concurrently and seal comes last.
        order = [t['name'] for t in tasks]
        for previous, task in zip(order, order[1:]):
            self.assertEqual(by_name[task]['runAfter'], [previous], task)
        prepared = {'input': '$(tasks.prepare.results.state)', 'operator': 'in', 'values': ['prepared']}
        self.assertNotIn('when', by_name['prepare'])
        for name in ['checkout', 'seal'] + fills:
            self.assertEqual(by_name[name]['when'][0], prepared, name)
        # The sealer tasks: the shared claim Task with kind cache, mounting nothing.
        for phase in ('prepare', 'seal'):
            task = by_name[phase]
            self.assertEqual(task['taskRef'], {'name': 'dependency-overlay-claim'})
            self.assertNotIn('workspaces', task)
            params = {p['name']: p['value'] for p in task['params']}
            self.assertEqual((params['phase'], params['kind'], params['overlay-key'], params['run-name']),
                             (phase, 'cache', '$(params.cache-key)', '$(context.pipelineRun.name)'))
        self.assertEqual(by_name['checkout']['taskRef'], {'name': 'source-checkout'})
        self.assertEqual({p['name']: p['value'] for p in by_name['checkout']['params']},
                         {'repository': '$(params.repository)', 'revision': '$(params.revision)'})
        for i in range(1, slots + 1):
            for browser in (False, True):
                task = by_name['fill-%d' % i + ('-browser' if browser else '')]
                self.assertEqual(task['taskRef'], {'name': 'maven-dependencies'})
                params = {p['name']: p['value'] for p in task['params']}
                expected = {'module': '$(params.module-%d)' % i, 'services': '$(params.services-%d)' % i,
                            'maven-args': ['$(params.maven-args-%d[*])' % i], 'maven-mirror-url': '',
                            'resolution': 'no-tests', 'cache-layout': 'flat', 'require-success': 'true'}
                if browser:
                    expected['step-image'] = tekton.BROWSER_IMAGE
                self.assertEqual(params, expected)
                when = task['when'][1:]
                module = {'input': '$(params.module-%d)' % i, 'operator': 'notin', 'values': ['']}
                self.assertEqual(when, [module] + ([{'input': '$(params.browser-%d)' % i, 'operator': 'in', 'values': ['true']}]
                                                   if browser else []))
                self.assertEqual(task['workspaces'], [{'name': 'source', 'workspace': 'source'},
                                                      {'name': 'maven-cache', 'workspace': 'maven-cache'}])
        declared = {p['name']: p for p in spec['params']}
        self.assertEqual(set(declared), {'cache-key', 'repository', 'revision', 'claim-size', 'storage-class', 'access-mode'}
                         | {'%s-%d' % (n, i) for n in ('module', 'services', 'maven-args', 'browser') for i in range(1, slots + 1)})
        for i in range(1, slots + 1):
            self.assertEqual((declared['module-%d' % i]['default'], declared['browser-%d' % i]['default'],
                              declared['maven-args-%d' % i]['default']), ('', 'false', []))
        self.assertNotIn('maven-mirror-url', declared, 'a run cannot choose a mirror')
        # The admission policy and the verifier agree on the slot count.
        go = (tekton.ROOT / 'runtime/k8s/internal/podtransport/dependency_cache_fill.go').read_text()
        self.assertIn('MaxDependencyCacheModules = %d' % slots, go)

    def test_summarize_fails_only_when_success_is_required(self):
        text = step('maven-dependencies', 'summarize')['script']
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, 'source/app').mkdir(parents=True)
            log = Path(directory, 'maven.log')
            log.write_text('[INFO] x\n')
            for code, required, want in (('0', 'true', 0), ('1', 'true', 1), ('1', 'false', 0), ('1', '', 0)):
                Path(directory, 'exit').write_text(code)
                result = execute(text.replace('/tmp/maven.log', str(log)),
                                 {'SOURCE': directory + '/source', 'MODULE': 'app', 'MAVEN_EXIT_CODE_PATH': directory + '/exit',
                                  'RESULT': directory + '/result', 'REQUIRE_SUCCESS': required})
                self.assertEqual(result.returncode, want, (code, required, result.stderr))
                self.assertEqual(json.loads(Path(directory, 'result').read_text())['mavenExitCode'], int(code))

    def test_admission_admits_the_cache_sealer_and_work_claim_only_on_the_cache_pipeline(self):
        rules = ' '.join(v['expression'] for v in by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelineruns']['spec']['validations'])
        self.assertIn("object.spec.pipelineRef.name == 'ai-sdlc-maven-dependency-cache' && s.pipelineTaskName in ['prepare', 'seal']", rules)
        self.assertIn("'ai-sdlc-ci-cache-sealer'", rules)
        self.assertIn("w.persistentVolumeClaim.claimName == 'deps-' + p.value", rules)


class CacheClaimScriptTests(unittest.TestCase):
    """The claim script with kind cache: deps-<key> work claims labelled
    filling, the cache pipeline's runs, its own collection bounds."""
    KEY = 'ab' * 32
    NAME = 'deps-' + KEY
    WORK = '/api/v1/namespaces/ai-sdlc-ci/persistentvolumeclaims/' + NAME
    SEALED = '/api/v1/namespaces/ai-sdlc-verifiers/persistentvolumeclaims/' + NAME
    VOLUME = '/api/v1/persistentvolumes/pvc-0f9e8d7c-1111-4000-8000-00000000abcd'
    RUN = 'deps-cache-' + KEY[:32] + '-0a1b2c'
    RUNS = '/apis/tekton.dev/v1/namespaces/ai-sdlc-ci/pipelineruns/'

    def setUp(self):
        self.m = OverlayTaskTests.claim_module(self)
        self.api = FakeKubernetes()

    def cache_run(self, name, finished, created='2026-12-07T10:00:00Z', pipeline=CACHE_PIPELINE):
        run = {'metadata': {'name': name, 'uid': 'uid-' + name, 'creationTimestamp': created, 'labels': {'tekton.dev/pipeline': pipeline}},
               'spec': {'pipelineRef': {'name': pipeline}}, 'status': {}}
        if finished:
            run['status']['completionTime'] = '2026-12-07T09:00:00Z'
        return run

    def test_prepare_creates_a_filling_cache_work_claim_and_yields_to_an_older_run(self):
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '8Gi', '', 'ReadWriteOnce', self.RUN, 'cache'), (self.NAME, 'prepared'))
        created = self.api.objects[self.WORK]
        self.assertEqual(created['metadata']['labels']['ai-sdlc.io/dependency-state'], 'filling')
        self.assertEqual(created['metadata']['annotations'], {'ai-sdlc.io/dependency-key': self.KEY})
        self.assertEqual(created['spec'], {'accessModes': ['ReadWriteOnce'], 'resources': {'requests': {'storage': '8Gi'}}})
        # Reused after a failed fill, also an operator's prepare (same label).
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '8Gi', '', 'ReadWriteOnce', self.RUN, 'cache'), (self.NAME, 'prepared'))
        # An overlay run of the same key prefix never makes a cache run yield.
        self.api.objects.pop(self.WORK)
        overlay = 'deps-overlay-' + self.KEY[:32] + '-000001'
        self.api.objects[self.RUNS + overlay] = self.cache_run(overlay, False, '2026-12-07T09:00:00Z', OVERLAY_PIPELINE)
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '8Gi', '', 'ReadWriteOnce', self.RUN, 'cache'), (self.NAME, 'prepared'))
        self.api.objects.pop(self.WORK)
        older = 'deps-cache-' + self.KEY[:32] + '-000002'
        self.api.objects[self.RUNS + older] = self.cache_run(older, False, '2026-12-07T09:59:00Z')
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '8Gi', '', 'ReadWriteOnce', self.RUN, 'cache'), (self.NAME, 'busy'))
        self.assertNotIn(self.WORK, self.api.objects)
        # A cache sealed already (by an earlier run or an operator's seal).
        self.api.objects[self.SEALED] = {'metadata': {'name': self.NAME, 'labels': {'ai-sdlc.io/dependency-state': 'sealed'},
                                                      'annotations': {'ai-sdlc.io/dependency-key': self.KEY}},
                                         'spec': {'volumeName': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd'}}
        self.assertEqual(self.m['prepare'](self.api, self.KEY, '8Gi', '', 'ReadWriteOnce', self.RUN, 'cache'), (self.NAME, 'sealed'))
        # An overlay's resolving claim is not a cache work claim.
        api = FakeKubernetes()
        api.objects[self.WORK] = {'metadata': {'name': self.NAME, 'labels': {'ai-sdlc.io/dependency-state': 'resolving'},
                                               'annotations': {'ai-sdlc.io/dependency-key': self.KEY}}, 'spec': {}}
        with self.assertRaises(self.m['Refused']):
            self.m['prepare'](api, self.KEY, '8Gi', '', 'ReadWriteOnce', self.RUN, 'cache')

    def test_seal_moves_the_cache_volume_to_a_claim_created_sealed(self):
        self.api.objects[self.WORK] = {
            'metadata': {'name': self.NAME, 'namespace': 'ai-sdlc-ci', 'uid': 'work-uid', 'labels': {'ai-sdlc.io/dependency-state': 'filling'},
                         'annotations': {'ai-sdlc.io/dependency-key': self.KEY}},
            'spec': {'volumeName': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd'}, 'status': {'phase': 'Bound'}}
        self.api.objects[self.VOLUME] = {
            'metadata': {'name': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd', 'annotations': {'pv.kubernetes.io/provisioned-by': 'rancher.io/local-path'}},
            'spec': {'capacity': {'storage': '8Gi'}, 'accessModes': ['ReadWriteOnce'], 'storageClassName': 'standard',
                     'claimRef': {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim', 'namespace': 'ai-sdlc-ci', 'name': self.NAME, 'uid': 'work-uid'}}}
        self.assertEqual(self.m['seal'](self.api, self.KEY, '8Gi', '', 'ReadWriteOnce', sleep=lambda _: None, kind='cache'), self.NAME)
        patch = next(c for c in self.api.calls if c[0] == 'PATCH')
        self.assertEqual(patch[2][1]['value'], {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim', 'namespace': 'ai-sdlc-verifiers', 'name': self.NAME})
        sealed = self.api.objects[self.SEALED]
        self.assertEqual(sealed['metadata']['labels'], {'app.kubernetes.io/part-of': 'ai-sdlc', 'ai-sdlc.io/dependency-state': 'sealed'})
        self.assertEqual(sealed['spec']['resources'], {'requests': {'storage': '8Gi'}})
        self.assertNotIn(self.WORK, self.api.objects)
        # The overlay kind never seals a cache work claim.
        api = FakeKubernetes()
        api.objects[self.WORK.replace(self.NAME, 'deps-overlay-' + self.KEY)] = dict(self.api.objects.get(self.WORK) or {})
        with self.assertRaises(self.m['Refused']):
            self.m['seal'](api, self.KEY, '8Gi', '', 'ReadWriteOnce', sleep=lambda _: None)

    def test_seal_releases_the_finished_fill_pods_of_the_cache_work_claim(self):
        self.api.objects[self.WORK] = {
            'metadata': {'name': self.NAME, 'namespace': 'ai-sdlc-ci', 'uid': 'work-uid', 'labels': {'ai-sdlc.io/dependency-state': 'filling'},
                         'annotations': {'ai-sdlc.io/dependency-key': self.KEY}},
            'spec': {'volumeName': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd'}, 'status': {'phase': 'Bound'}}
        self.api.objects[self.VOLUME] = {
            'metadata': {'name': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd', 'annotations': {'pv.kubernetes.io/provisioned-by': 'rancher.io/local-path'}},
            'spec': {'capacity': {'storage': '8Gi'}, 'accessModes': ['ReadWriteOnce'], 'storageClassName': 'standard',
                     'claimRef': {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim', 'namespace': 'ai-sdlc-ci', 'name': self.NAME, 'uid': 'work-uid'}}}
        for pod in (tekton_pod('c-fill-1-pod', CACHE_PIPELINE, 'fill-1', 'Succeeded', self.NAME),
                    tekton_pod('c-fill-2-browser-pod', CACHE_PIPELINE, 'fill-2-browser', 'Succeeded', self.NAME),
                    tekton_pod('c-checkout-pod', CACHE_PIPELINE, 'checkout', 'Succeeded', 'pvc-0015d05ccb'),
                    tekton_pod('o-resolve-pod', OVERLAY_PIPELINE, 'resolve', 'Succeeded', 'deps-overlay-' + self.KEY)):
            self.api.objects[PODS + pod['metadata']['name']] = pod
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(self.m['seal'](self.api, self.KEY, '8Gi', '', 'ReadWriteOnce', sleep=lambda _: None, kind='cache'), self.NAME)
        self.assertEqual({p.rsplit('/', 1)[1] for p in self.api.objects if p.startswith(PODS)}, {'c-checkout-pod', 'o-resolve-pod'})
        listing = next(c for c in self.api.calls if c[0] == 'GET' and c[1].startswith(PODS.rstrip('/') + '?'))
        self.assertIn('labelSelector=tekton.dev%2Fpipeline%3D' + CACHE_PIPELINE, listing[1])
        self.assertEqual([c[1] for c in self.api.calls if c[0] == 'DELETE'][-1], self.WORK)

    def cache_work_claim(self):
        self.api.objects[self.WORK] = {
            'metadata': {'name': self.NAME, 'namespace': 'ai-sdlc-ci', 'uid': 'work-uid', 'labels': {'ai-sdlc.io/dependency-state': 'filling'},
                         'annotations': {'ai-sdlc.io/dependency-key': self.KEY}},
            'spec': {'volumeName': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd'}, 'status': {'phase': 'Bound'}}
        self.api.objects[self.VOLUME] = {
            'metadata': {'name': 'pvc-0f9e8d7c-1111-4000-8000-00000000abcd', 'annotations': {'pv.kubernetes.io/provisioned-by': 'rancher.io/local-path'}},
            'spec': {'capacity': {'storage': '8Gi'}, 'accessModes': ['ReadWriteOnce'], 'storageClassName': 'standard',
                     'claimRef': {'apiVersion': 'v1', 'kind': 'PersistentVolumeClaim', 'namespace': 'ai-sdlc-ci', 'name': self.NAME, 'uid': 'work-uid'}}}

    def test_seal_waits_for_a_fill_pod_still_stopping_its_sidecars(self):
        # Live 2026-12-08: seal started while the fill-2-browser pod's steps
        # had ended but its browser and database sidecars still ran (phase
        # Running); the pod turned Failed 31 s later and kept the moved work
        # claim Terminating. Seal now polls it and deletes it once finished.
        self.cache_work_claim()
        browser = PODS + 'c-fill-2-browser-pod'
        self.api.objects[PODS + 'c-fill-1-pod'] = tekton_pod('c-fill-1-pod', CACHE_PIPELINE, 'fill-1', 'Succeeded', self.NAME)
        self.api.objects[browser] = tekton_pod('c-fill-2-browser-pod', CACHE_PIPELINE, 'fill-2-browser', 'Running', self.NAME)
        slept = []

        def sidecars_stop(seconds):
            slept.append(seconds)
            if slept.count(3) == 3:
                self.api.objects[browser]['status']['phase'] = 'Failed'
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(self.m['seal'](self.api, self.KEY, '8Gi', '', 'ReadWriteOnce', sleep=sidecars_stop, kind='cache'), self.NAME)
        self.assertNotIn(browser, self.api.objects)
        self.assertNotIn(PODS + 'c-fill-1-pod', self.api.objects)
        self.assertEqual(slept.count(3), 3)
        deletes = [c for c in self.api.calls if c[0] == 'DELETE']
        # Never deleted while running; deleted with its UID, before the work claim.
        self.assertEqual([c[1] for c in deletes], [PODS + 'c-fill-1-pod', browser, self.WORK])
        self.assertEqual(deletes[1][2]['preconditions']['uid'], 'uid-c-fill-2-browser-pod')
        self.assertIn('Released ' + self.NAME + ' from the finished pod c-fill-2-browser-pod', out.getvalue())

    def test_seal_gives_up_on_a_fill_pod_that_never_finishes_within_its_bound(self):
        self.cache_work_claim()
        browser = PODS + 'c-fill-2-browser-pod'
        self.api.objects[browser] = tekton_pod('c-fill-2-browser-pod', CACHE_PIPELINE, 'fill-2-browser', 'Running', self.NAME)
        slept = []
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(self.m['seal'](self.api, self.KEY, '8Gi', '', 'ReadWriteOnce', sleep=slept.append, kind='cache'), self.NAME)
        # Bounded (within the pipeline timeout), the running pod left alone
        # and the claim still sealed and the work claim deleted: a later
        # prepare's bounded wait releases it once the pod finished.
        polls = [s for s in slept if s == self.m['PENDING_POLL']]
        self.assertEqual(sum(polls), self.m['PENDING_WAIT'])
        self.assertLessEqual(self.m['PENDING_WAIT'], 90)
        self.assertIn(browser, self.api.objects)
        self.assertNotIn(browser, [c[1] for c in self.api.calls if c[0] == 'DELETE'])
        self.assertIn(self.SEALED, self.api.objects)
        self.assertNotIn(self.WORK, self.api.objects)
        self.assertIn('Still running after 90 seconds', out.getvalue())

    def test_seal_continues_when_the_pod_listing_fails_transiently(self):
        # Audit L1: after the volume moved, a 5xx or a failed connection on
        # the pod listing is not a seal failure.
        for failure in (503, 'connection'):
            self.api = FakeKubernetes()
            self.cache_work_claim()
            self.api.objects[PODS + 'c-fill-1-pod'] = tekton_pod('c-fill-1-pod', CACHE_PIPELINE, 'fill-1', 'Succeeded', self.NAME)
            if failure == 'connection':
                real = self.api.call

                def broken(method, path, body=None, content_type='application/json', real=real):
                    if method == 'GET' and path.startswith(PODS.rstrip('/') + '?'):
                        raise self.m['Refused']('GET ' + path.split('?')[0] + ' failed')
                    return real(method, path, body, content_type)
                self.api.call = broken
            else:
                self.api.fail[('GET', PODS.rstrip('/'))] = failure
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                self.assertEqual(self.m['seal'](self.api, self.KEY, '8Gi', '', 'ReadWriteOnce', sleep=lambda _: None, kind='cache'),
                                 self.NAME, failure)
                self.assertEqual(self.m['release'](self.api, self.NAME, 'cache'), -1, failure)
            self.assertIn(self.SEALED, self.api.objects, failure)
            self.assertNotIn(self.WORK, self.api.objects, failure)
            self.assertIn('Could not list the cache pods', out.getvalue(), failure)
        # A transient failure deleting one pod does not stop the others.
        self.api = FakeKubernetes()
        self.cache_work_claim()
        for name in ('c-fill-1-pod', 'c-fill-2-pod'):
            self.api.objects[PODS + name] = tekton_pod(name, CACHE_PIPELINE, name[2:-4], 'Succeeded', self.NAME)
        self.api.fail[('DELETE', PODS + 'c-fill-1-pod')] = 500
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(self.m['seal'](self.api, self.KEY, '8Gi', '', 'ReadWriteOnce', sleep=lambda _: None, kind='cache'), self.NAME)
        self.assertIn(PODS + 'c-fill-1-pod', self.api.objects)
        self.assertNotIn(PODS + 'c-fill-2-pod', self.api.objects)

    def test_collect_keeps_the_current_cache_and_never_touches_overlays(self):
        now = self.m['timestamp']('2026-12-07T12:00:00Z')
        prefix = '/api/v1/namespaces/ai-sdlc-verifiers/persistentvolumeclaims/'
        def claim(name, hours, state='sealed', namespace='ai-sdlc-verifiers'):
            stamp = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(now - hours * 3600))
            return {'metadata': {'name': name, 'namespace': namespace, 'creationTimestamp': stamp, 'uid': 'uid-' + name,
                                 'labels': {'ai-sdlc.io/dependency-state': state}}}
        names = ['deps-%064x' % i for i in range(8)]
        for i, name in enumerate(names):
            self.api.objects[prefix + name] = claim(name, i)
        current = names[7]
        overlay = 'deps-overlay-' + 'ef' * 32
        self.api.objects[prefix + overlay] = claim(overlay, 500)
        ci = '/api/v1/namespaces/ai-sdlc-ci/persistentvolumeclaims/'
        stale, fresh = 'deps-' + '01' * 32, 'deps-' + '02' * 32
        self.api.objects[ci + stale] = claim(stale, 200, 'filling', 'ai-sdlc-ci')
        self.api.objects[ci + fresh] = claim(fresh, 1, 'filling', 'ai-sdlc-ci')
        stale_overlay = 'deps-overlay-' + '03' * 32
        self.api.objects[ci + stale_overlay] = claim(stale_overlay, 200, 'resolving', 'ai-sdlc-ci')
        runs = '/apis/tekton.dev/v1/namespaces/ai-sdlc-ci/pipelineruns/'
        def run(name, finished_hours, pipeline=CACHE_PIPELINE):
            r = {'metadata': {'name': name, 'uid': 'uid-' + name, 'labels': {'tekton.dev/pipeline': pipeline}}, 'spec': {'pipelineRef': {'name': pipeline}}, 'status': {}}
            if finished_hours is not None:
                r['status']['completionTime'] = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(now - finished_hours * 3600))
            return r
        self.api.objects[runs + 'old'] = run('old', 2)
        self.api.objects[runs + 'running'] = run('running', None)
        self.api.objects[runs + 'old-overlay'] = run('old-overlay', 2, OVERLAY_PIPELINE)
        self.m['collect'](self.api, current, now, 'cache')
        kept = {p.rsplit('/', 1)[1] for p in self.api.objects if p.startswith(prefix)}
        # The three newest others plus the current one: 4 caches; overlays untouched.
        self.assertEqual(kept, set(names[:3]) | {current, overlay})
        self.assertNotIn(ci + stale, self.api.objects)
        self.assertIn(ci + fresh, self.api.objects)
        self.assertIn(ci + stale_overlay, self.api.objects)
        self.assertEqual({p.rsplit('/', 1)[1] for p in self.api.objects if p.startswith(runs)}, {'running', 'old-overlay'})

    def test_main_takes_the_cache_kind_and_its_run_names(self):
        base = {'PHASE': 'prepare', 'KIND': 'cache', 'OVERLAY_KEY': self.KEY, 'CLAIM_SIZE': '8Gi', 'STORAGE_CLASS': '',
                'ACCESS_MODE': 'ReadWriteOnce', 'RUN_NAME': self.RUN}
        for key, bad in (('KIND', 'other'), ('RUN_NAME', 'deps-overlay-' + self.KEY[:32] + '-0a1b2c')):
            with contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(self.m['main'](dict(base, **{key: bad}), api=self.api), 2, key)
        # The overlay kind (the default) refuses a cache run name.
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(self.m['main'](dict(base, KIND=''), api=self.api), 2)
        self.assertEqual(self.api.calls, [])
        with tempfile.TemporaryDirectory() as directory:
            env = dict(base, RESULT=directory + '/claim', STATE_RESULT=directory + '/state')
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(self.m['main'](env, api=self.api), 0)
            self.assertEqual(Path(directory, 'claim').read_text(), self.NAME)
            self.assertEqual(Path(directory, 'state').read_text(), 'prepared')
        self.assertEqual(self.api.objects[self.WORK]['metadata']['labels']['ai-sdlc.io/dependency-state'], 'filling')


class ImageTaskTests(unittest.TestCase):
    """The oci-image-append steps, run locally: the layer step with GNU tar, the push step against a stub crane."""
    BASE = runner.DELIVERY_REGISTRY + '/superheroes-jvm-base@sha256:' + 'b' * 64
    OK_SUMMARY = '{"module":"rest-villains","mavenExitCode":0,"reports":0}'

    def app(self, directory, module='rest-villains'):
        app = Path(directory, 'source', module, 'target/quarkus-app')
        for part in ('lib/main', 'app', 'quarkus'):
            app.joinpath(part).mkdir(parents=True)
        app.joinpath('quarkus-run.jar').write_text('run')
        app.joinpath('lib/main/a.jar').write_text('a')
        app.joinpath('app/rest-villains.jar').write_text('b')
        app.joinpath('quarkus/generated-bytecode.jar').write_text('c')
        return app

    def layer(self, directory, **change):
        work = Path(directory, 'work')
        work.mkdir(exist_ok=True)
        env = {'HOME': directory, 'SOURCE': directory + '/source', 'REPOSITORY': 'os-santiago/quarkus-super-heroes',
               'REVISION': SHA, 'MODULE': 'rest-villains', 'MODULE_PATH': 'rest-villains', 'BASE_IMAGE': self.BASE,
               'REGISTRY_ADDRESS': '10.96.200.50:5000', 'BUILD_SUMMARY': self.OK_SUMMARY, 'COMMIT_TIME': '1734660000'}
        env.update(change)
        text = step('oci-image-append', 'layer')['script'].replace('/work/', str(work) + '/')
        return execute(text, env)

    def test_layer_refuses_unsafe_inputs_before_reading_the_workspace(self):
        cases = [dict(MODULE='Rest-Villains'), dict(MODULE='rest/villains'), dict(MODULE='../x'), dict(MODULE='a\nb'),
                 dict(MODULE='.'), dict(MODULE_PATH='..'), dict(MODULE_PATH='../x'), dict(MODULE_PATH='a/../b'),
                 dict(MODULE_PATH='./a'), dict(MODULE_PATH='/srv'), dict(MODULE_PATH=''), dict(MODULE_PATH='a\nb'),
                 dict(MODULE_PATH='a//b'),
                 dict(REVISION='main'), dict(REVISION=SHA.upper()), dict(REPOSITORY='x'), dict(REPOSITORY='a/b;id'),
                 dict(BASE_IMAGE='docker.io/library/x@sha256:' + 'b' * 64),
                 dict(BASE_IMAGE=runner.DELIVERY_REGISTRY + '/base:latest'),
                 dict(BASE_IMAGE=self.BASE + '\nx'), dict(REGISTRY_ADDRESS='registry:5000'),
                 dict(REGISTRY_ADDRESS='10.96.200.256:5000'), dict(REGISTRY_ADDRESS='10.96.200.50'),
                 dict(REGISTRY_ADDRESS='10.96.200.50:5000\n'), dict(COMMIT_TIME=''), dict(COMMIT_TIME='-1'),
                 dict(COMMIT_TIME='01734660000'), dict(COMMIT_TIME='1734660000\n'), dict(COMMIT_TIME='2024-12-20T02:00:00Z'),
                 dict(COMMIT_TIME='17346600001'), dict(COMMIT_TIME='$(date)')]
        with tempfile.TemporaryDirectory() as directory:
            self.app(directory)
            for case in cases:
                result = self.layer(directory, **case)
                self.assertEqual(result.returncode, 2, (case, result.stderr))
            self.assertFalse(Path(directory, 'work/layer.tar').exists())

    def test_layer_refuses_a_failed_build_and_an_incomplete_or_linked_app(self):
        with tempfile.TemporaryDirectory() as directory:
            app = self.app(directory)
            for summary in ('{"module":"rest-villains","mavenExitCode":1,"reports":0}', '', 'mavenExitCode:0',
                            '{"mavenExitCode":10,"x":1}'):
                result = self.layer(directory, BUILD_SUMMARY=summary)
                self.assertEqual(result.returncode, 1, (summary, result.stderr))
                self.assertIn('did not succeed', result.stderr)
            secret = Path(directory, 'secret')
            secret.write_text('credential')
            for plant, remove in ((lambda: app.joinpath('lib/main/x.jar').symlink_to(secret), lambda: app.joinpath('lib/main/x.jar').unlink()),
                                  (lambda: os.mkfifo(app.joinpath('app/fifo')), lambda: app.joinpath('app/fifo').unlink()),
                                  (lambda: app.joinpath('extra.jar').symlink_to(secret), lambda: app.joinpath('extra.jar').unlink())):
                plant()
                result = self.layer(directory)
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn('non-regular', result.stderr)
                remove()
            app.joinpath('quarkus-run.jar').unlink()
            result = self.layer(directory)
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn('quarkus-run.jar is missing', result.stderr)

    def test_layer_packages_a_root_or_nested_module_directory_under_the_module_name(self):
        import tarfile
        for path in ('.', 'services/api'):
            with tempfile.TemporaryDirectory() as directory:
                self.app(directory, module=path)
                result = self.layer(directory, MODULE='otel-example-quarkus', MODULE_PATH=path)
                self.assertEqual(result.returncode, 0, (path, result.stderr))
                with tarfile.open(Path(directory, 'work/layer.tar')) as archive:
                    self.assertIn('deployments/quarkus-run.jar', archive.getnames())
                self.assertIn('Layer for otel-example-quarkus', result.stdout)
        with tempfile.TemporaryDirectory() as directory:
            # The module directory is never reached through a symbolic link.
            outside = Path(directory, 'outside')
            self.app(str(outside), module='.')
            Path(directory, 'source').mkdir()
            Path(directory, 'source/linked').symlink_to(outside / 'source')
            result = self.layer(directory, MODULE='linked', MODULE_PATH='linked')
            self.assertEqual(result.returncode, 1, result.stderr)
            self.assertIn('crosses a symbolic link', result.stderr)
            self.assertFalse(Path(directory, 'work/layer.tar').exists())
            # A directory the build did not produce is refused.
            result = self.layer(directory, MODULE='missing', MODULE_PATH='missing')
            self.assertEqual(result.returncode, 1, result.stderr)
        # The artifact directory under the module is its own: neither target
        # nor target/quarkus-app may lead to another module's build output.
        for linked in ('target', 'target/quarkus-app'):
            with tempfile.TemporaryDirectory() as directory:
                other = self.app(directory, module='rest-heroes')
                Path(directory, 'source/rest-villains').mkdir(parents=True)
                if linked == 'target':
                    Path(directory, 'source/rest-villains/target').symlink_to(other.parent)
                else:
                    Path(directory, 'source/rest-villains/target').mkdir()
                    Path(directory, 'source/rest-villains/target/quarkus-app').symlink_to(other)
                result = self.layer(directory)
                self.assertEqual(result.returncode, 1, (linked, result.stderr))
                self.assertIn('through a symbolic link', result.stderr)
                self.assertFalse(Path(directory, 'work/layer.tar').exists(), linked)
            # The same for a root module.
            with tempfile.TemporaryDirectory() as directory:
                other = self.app(directory, module='elsewhere')
                Path(directory, 'source/target').symlink_to(other.parent)
                result = self.layer(directory, MODULE='otel-example-quarkus', MODULE_PATH='.')
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertFalse(Path(directory, 'work/layer.tar').exists())

    def test_layer_refuses_names_a_command_substitution_would_normalize(self):
        import shutil
        for suffix in ('\n', '\n\n', '\x07'):
            # The module directory is a link to a sibling that differs only by
            # the suffix.
            with tempfile.TemporaryDirectory() as directory:
                real = self.app(directory, module='rest-villains' + suffix)
                Path(directory, 'source/rest-villains').symlink_to('rest-villains' + suffix)
                result = self.layer(directory)
                self.assertEqual(result.returncode, 1, (suffix, result.stderr))
                self.assertIn('crosses a symbolic link or has a control character', result.stderr)
                self.assertFalse(Path(directory, 'work/layer.tar').exists(), suffix)
            # target or target/quarkus-app is a link to such a sibling holding
            # another build output.
            for linked in ('target', 'target/quarkus-app'):
                with tempfile.TemporaryDirectory() as directory:
                    other = self.app(directory, module='rest-heroes')
                    module = Path(directory, 'source/rest-villains')
                    module.joinpath(linked).parent.mkdir(parents=True, exist_ok=True)
                    twin = module.joinpath(linked + suffix)
                    shutil.copytree(other.parent if linked == 'target' else other, twin)
                    module.joinpath(linked).symlink_to(twin.name)
                    result = self.layer(directory)
                    self.assertEqual(result.returncode, 1, (suffix, linked, result.stderr))
                    self.assertIn('through a symbolic link or a control character', result.stderr)
                    self.assertFalse(Path(directory, 'work/layer.tar').exists(), (suffix, linked))
        # A checkout whose own name holds a newline or control character.
        for name in ('source\n', 'sou\x01rce'):
            with tempfile.TemporaryDirectory() as directory:
                self.app(directory)
                Path(directory, 'source').rename(Path(directory, name))
                result = self.layer(directory, SOURCE=directory + '/' + name)
                self.assertEqual(result.returncode, 1, (name, result.stderr))
                self.assertIn('unusual name', result.stderr)
                self.assertFalse(Path(directory, 'work/layer.tar').exists(), name)

    def test_layer_holds_the_fast_jar_under_deployments_owned_by_185_and_is_reproducible(self):
        import tarfile
        with tempfile.TemporaryDirectory() as directory:
            app = self.app(directory)
            result = self.layer(directory)
            self.assertEqual(result.returncode, 0, result.stderr)
            first = Path(directory, 'work/layer.tar').read_bytes()
            with tarfile.open(Path(directory, 'work/layer.tar')) as archive:
                members = archive.getmembers()
            self.assertEqual(sorted(m.name for m in members), sorted([
                'deployments/app', 'deployments/app/rest-villains.jar', 'deployments/lib', 'deployments/lib/main',
                'deployments/lib/main/a.jar', 'deployments/quarkus', 'deployments/quarkus/generated-bytecode.jar',
                'deployments/quarkus-run.jar']))
            self.assertEqual({(m.uid, m.gid, m.mtime) for m in members}, {(185, 185, 0)})
            self.assertEqual({m.mode for m in members if m.isfile()}, {0o644})
            self.assertEqual({m.mode for m in members if m.isdir()}, {0o755})
            # The same build output gives the same bytes, whatever the times.
            os.utime(app.joinpath('quarkus-run.jar'), (1, 1))
            app.joinpath('lib/main/a.jar').chmod(0o600)
            self.assertEqual(self.layer(directory).returncode, 0)
            self.assertEqual(Path(directory, 'work/layer.tar').read_bytes(), first)
        # Entries are sorted by name whatever order the build wrote them in,
        # and setuid, setgid and sticky bits never reach the image.
        names = ['%02d.jar' % n for n in range(24)]
        orders = (names, list(reversed(names)), names[1::2] + names[0::2])
        layers = []
        for order in orders:
            with tempfile.TemporaryDirectory() as directory:
                app = self.app(directory)
                for name in order:
                    app.joinpath('lib/main', name).write_text(name)
                app.joinpath('lib/main/00.jar').chmod(0o4755)
                app.joinpath('lib/main').chmod(0o3775)
                self.assertEqual(self.layer(directory).returncode, 0)
                with tarfile.open(Path(directory, 'work/layer.tar')) as archive:
                    members = archive.getmembers()
                listed = [m.name.rsplit('/', 1)[1] for m in members if m.name.startswith('deployments/lib/main/')]
                self.assertEqual(listed, sorted(listed), order[:3])
                self.assertFalse([m.name for m in members if m.mode & 0o7000], 'special mode bits are cleared')
                layers.append(Path(directory, 'work/layer.tar').read_bytes())
        self.assertEqual(len(set(layers)), 1, 'the creation order does not change the layer')

    def push(self, directory, mutate_out=None, served=None, config=None):
        """Run the push step with a stub crane that logs its arguments."""
        digest = 'sha256:' + 'c' * 64
        log = Path(directory, 'crane.log')
        Path(directory, 'crane').write_text(
            '#!/bin/sh\necho "$*" >> "%s"\nfor a in "$@"; do case "$a" in mutate) echo "%s"; exit 0;; digest) echo "%s"; exit 0;;'
            ' config) printf \'%%s\' \'%s\'; exit 0;; pull) exit 0;; esac; done\nexit 3\n'
            % (log, mutate_out or '10.96.200.50:5000/rest-villains@' + digest, served or digest,
               config if config is not None else '{"config":{"Labels":{"org.opencontainers.image.revision":"%s"}}}' % SHA))
        Path(directory, 'crane').chmod(0o755)
        Path(directory, 'work').mkdir(exist_ok=True)
        text = step('oci-image-append', 'push')['script'].replace('#!/busybox/sh', '#!/bin/sh', 1).replace('/work/', directory + '/work/')
        env = {'HOME': directory, 'REPOSITORY': 'os-santiago/quarkus-super-heroes', 'REVISION': SHA, 'MODULE': 'rest-villains',
               'BASE_IMAGE': self.BASE, 'REGISTRY_ADDRESS': '10.96.200.50:5000', 'RESULT': directory + '/result',
               'DOCKER_CONFIG': directory}
        result = execute(text, env, directory + ':')
        return result, (log.read_text().splitlines() if log.exists() else [])

    def test_push_appends_onto_the_base_by_cluster_ip_and_returns_the_canonical_digest(self):
        with tempfile.TemporaryDirectory() as directory:
            result, calls = self.push(directory)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(Path(directory, 'result').read_text(),
                             runner.DELIVERY_REGISTRY + '/rest-villains@sha256:' + 'c' * 64)
            self.assertEqual(calls[0], '--insecure mutate 10.96.200.50:5000/superheroes-jvm-base@sha256:' + 'b' * 64
                             + ' --append ' + directory + '/work/layer.tar --label org.opencontainers.image.revision=' + SHA
                             + ' --label org.opencontainers.image.source=https://github.com/os-santiago/quarkus-super-heroes'
                             + ' --tag 10.96.200.50:5000/rest-villains:' + SHA)
            self.assertEqual(calls[1:], ['--insecure digest 10.96.200.50:5000/rest-villains:' + SHA,
                                         '--insecure config 10.96.200.50:5000/rest-villains@sha256:' + 'c' * 64,
                                         '--insecure pull --format=oci 10.96.200.50:5000/rest-villains@sha256:' + 'c' * 64
                                         + ' ' + directory + '/work/oci'])
            # The sbom step reads the digest it pulled.
            self.assertEqual(Path(directory, 'work/image.digest').read_text(), 'sha256:' + 'c' * 64)

    def test_push_refuses_a_missing_digest_a_moved_tag_and_a_missing_label(self):
        for case in (dict(mutate_out='pushed'), dict(mutate_out='x@sha256:short'), dict(mutate_out='x@sha256:short', served='sha256:short'), dict(served='sha256:' + 'd' * 64),
                     dict(config='{"config":{"Labels":{}}}'),
                     dict(config='{"config":{"Labels":{"org.opencontainers.image.revision":"%s"}}}' % ('0' * 40))):
            with tempfile.TemporaryDirectory() as directory:
                result, calls = self.push(directory, **case)
                self.assertEqual(result.returncode, 1, (case, result.stderr))
                self.assertFalse(Path(directory, 'result').exists(), case)
                # Nothing is pulled or handed to the sbom step.
                self.assertFalse([c for c in calls if ' pull ' in c], case)
                self.assertFalse(Path(directory, 'work/image.digest').exists(), case)


def cyclonedx(name, version, maven=2, rpm=1, serial='0f8fad5b-d9cb-469f-a165-70867728950e',
              timestamp='2026-12-20T04:10:18Z', spec='1.5', fmt='CycloneDX'):
    """A document shaped like syft's pretty-printed cyclonedx-json output."""
    components = [{'bom-ref': 'pkg:maven/io.quarkus/quarkus-core@3.%d.0?package-id=%d' % (n, n), 'type': 'library',
                   'name': 'quarkus-core', 'version': '3.%d.0' % n, 'purl': 'pkg:maven/io.quarkus/quarkus-core@3.%d.0' % n,
                   'properties': [{'name': 'syft:location:0:path',
                                   'value': '/deployments/lib/main/io.quarkus.quarkus-core-3.%d.0.jar' % n}]}
                  for n in range(maven)]
    components += [{'bom-ref': 'pkg:rpm/redhat/openssl@3.%d' % n, 'type': 'library', 'name': 'openssl', 'version': '3.%d' % n,
                    'purl': 'pkg:rpm/redhat/openssl@3.%d?arch=x86_64' % n} for n in range(rpm)]
    components.append({'bom-ref': 'os:rhel@10.2', 'type': 'operating-system', 'name': 'rhel', 'version': '10.2'})
    document = {'$schema': 'http://cyclonedx.org/schema/bom-%s.schema.json' % spec, 'bomFormat': fmt, 'specVersion': spec,
                'serialNumber': 'urn:uuid:' + serial, 'version': 1,
                'metadata': {'timestamp': timestamp,
                             'tools': {'components': [{'type': 'application', 'author': 'anchore', 'name': 'syft', 'version': '1.58.0'}]},
                             'component': {'bom-ref': 'af58b16047fa45e3', 'type': 'container', 'name': name, 'version': version},
                             'properties': [{'name': 'syft:image:labels:architecture', 'value': 'x86_64'}]},
                'components': components,
                'dependencies': [{'ref': c['bom-ref']} for c in components]}
    return json.dumps(document, indent=2) + '\n'


COORDINATES_TOOL = Path(__file__).resolve().parent / 'sbom_quarkus_coordinates.py'


def syft_jar(name, version, guessed_group, file_name, pom_group=None, lib='main', extra_location=False):
    """A java-archive component as syft v1.58 writes it for a jar in a Quarkus
    fast-jar (observed on rest-villains' quarkus-app/lib): a jar with
    pom.properties carries group and the syft:metadata:-:groupID property, one
    without them only syft's guessed purl."""
    purl = 'pkg:maven/%s/%s@%s' % (pom_group or guessed_group, name, version)
    path = '/deployments/lib/%s/%s' % (lib, file_name)
    component = {'bom-ref': purl + '?package-id=' + hashlib.sha256(path.encode()).hexdigest()[:16], 'type': 'library'}
    if pom_group:
        component['group'] = pom_group
    component.update({'name': name, 'version': version, 'cpe': 'cpe:2.3:a:%s:%s:%s:*:*:*:*:*:*:*' % (name, name, version),
                      'purl': purl,
                      'externalReferences': [{'url': '', 'hashes': [{'alg': 'SHA-1', 'content': 'a' * 40}], 'type': 'build-meta'}]})
    properties = [('syft:package:foundBy', 'java-archive-cataloger'), ('syft:package:language', 'java'),
                  ('syft:package:type', 'java-archive'), ('syft:package:metadataType', 'java-archive'),
                  ('syft:location:0:path', path)]
    if extra_location:
        properties.append(('syft:location:1:path', '/opt/other/' + file_name))
    if pom_group:
        properties += [('syft:metadata:-:artifactID', name), ('syft:metadata:-:groupID', pom_group)]
    properties.append(('syft:metadata:virtualPath', path))
    component['properties'] = [{'name': k, 'value': v} for k, v in properties]
    return component


def fast_jar_cyclonedx(name, version):
    """syft's pretty cyclonedx-json for a Quarkus fast-jar image: the jars the
    issue #1541 run got wrong, ambiguous names, pom-backed jars and an RPM."""
    document = json.loads(cyclonedx(name, version, maven=0))
    document['components'][:0] = [
        syft_jar('opentelemetry-api', '1.57.0', 'io.opentelemetry.api', 'io.opentelemetry.opentelemetry-api-1.57.0.jar'),
        syft_jar('grpc-core', '1.81.0', 'io.grpc.internal', 'io.grpc.grpc-core-1.81.0.jar'),
        syft_jar('opentelemetry-common', '1.62.0', 'common', 'io.opentelemetry.opentelemetry-common-1.62.0.jar'),
        syft_jar('quarkus-bootstrap-runner', '3.40.1', 'io.quarkus.bootstrap.runner',
                 'io.quarkus.quarkus-bootstrap-runner-3.40.1.jar', lib='boot'),
        syft_jar('jackson-core', '2.21.7', None, 'com.fasterxml.jackson.core.jackson-core-2.21.7.jar',
                 pom_group='com.fasterxml.jackson.core'),
        # The file name splits two ways (opentelemetry-micrometer-1.5 2.28.1-alpha).
        syft_jar('opentelemetry-micrometer', '1.5-2.28.1-alpha', 'io.opentelemetry.instrumentation.micrometer_1_5',
                 'io.opentelemetry.instrumentation.opentelemetry-micrometer-1.5-2.28.1-alpha.jar'),
        # A dotted name: the groupId/artifactId boundary is not known.
        syft_jar('org.osgi.util.function', '1.0.0', 'org.osgi', 'org.osgi.org.osgi.util.function-1.0.0.jar'),
        # syft's name is not the file's.
        syft_jar('all', '1.62.0', 'io.opentelemetry', 'io.opentelemetry.opentelemetry-extra-1.62.0.jar'),
        # Outside lib/main and lib/boot, or in more than one place.
        syft_jar('opentelemetry-sdk', '1.62.0', 'io.opentelemetry.sdk', 'io.opentelemetry.opentelemetry-sdk-1.62.0.jar',
                 lib='deployment'),
        syft_jar('opentelemetry-context', '1.62.0', 'io.opentelemetry.context',
                 'io.opentelemetry.opentelemetry-context-1.62.0.jar', extra_location=True),
    ]
    document['dependencies'] = [{'ref': c['bom-ref']} for c in document['components']]
    return json.dumps(document, indent=2) + '\n'


def image_manifest(media_type, config_type):
    """A pushed image manifest as the registry serves it (compact)."""
    return json.dumps({'schemaVersion': 2, 'mediaType': media_type,
                       'config': {'mediaType': config_type, 'size': 1469, 'digest': 'sha256:' + 'a' * 64},
                       'layers': [{'mediaType': 'application/vnd.docker.image.rootfs.diff.tar.gzip', 'size': 2048,
                                   'digest': 'sha256:' + 'b' * 64}]}, separators=(',', ':')).encode()


DOCKER_MANIFEST = 'application/vnd.docker.distribution.manifest.v2+json'
DOCKER_CONFIG = 'application/vnd.docker.container.image.v1+json'
OCI_MANIFEST = 'application/vnd.oci.image.manifest.v1+json'
OCI_CONFIG = 'application/vnd.oci.image.config.v1+json'
STUB_LAYOUT = Path(__file__).resolve().parent / 'oci_layout_stub.py'


class ImageSBOMTests(unittest.TestCase):
    """The oci-image-append sbom and attach steps, run locally against stub syft and oras."""
    IMAGES = {DOCKER_MANIFEST: image_manifest(DOCKER_MANIFEST, DOCKER_CONFIG), OCI_MANIFEST: image_manifest(OCI_MANIFEST, OCI_CONFIG)}
    IMAGE = IMAGES[DOCKER_MANIFEST]
    IMAGE_DIGEST = 'sha256:' + hashlib.sha256(IMAGE).hexdigest()
    IMAGE_SIZE = len(IMAGE)
    NAME = runner.DELIVERY_REGISTRY + '/rest-villains'
    REFERRER = 'sha256:' + 'e' * 64

    def sbom(self, directory, document=None, digest=None, layout=None, **change):
        """Run the sbom step (the stub syft writes document, default a valid
        one, where --output names) and, when it succeeds, the normalize step."""
        work = Path(directory, 'work')
        (work / 'oci').mkdir(parents=True, exist_ok=True)
        (work / 'image.digest').write_text(self.IMAGE_DIGEST if digest is None else digest)
        (work / 'oci/index.json').write_text(layout if layout is not None else json.dumps(
            {'schemaVersion': 2, 'manifests': [{'mediaType': 'application/vnd.docker.distribution.manifest.v2+json',
                                                'digest': self.IMAGE_DIGEST, 'size': 1795}]}, indent=3))
        Path(directory, 'fixture.json').write_text(document if document is not None else cyclonedx(self.NAME, self.IMAGE_DIGEST))
        log = Path(directory, 'syft.log')
        Path(directory, 'syft').write_text(
            '#!/bin/sh\nprintf \'%%s\\n\' "$*" >> "%s"\nfor a in "$@"; do case "$a" in cyclonedx-json@1.5=*) cp "%s" "${a#*=}";; esac; done\n'
            % (log, Path(directory, 'fixture.json')))
        Path(directory, 'syft').chmod(0o755)
        base = {'HOME': directory, 'MODULE': 'rest-villains', 'COMMIT_TIME': '1734660000',
                'SHA256_RESULT': directory + '/sha256', 'COMPONENTS_RESULT': directory + '/components'}
        base.update(change)
        result = None
        for name in ('sbom', 'normalize'):
            task = step('oci-image-append', name)
            text = (task['script'].replace('#!/busybox/sh', '#!/bin/sh', 1).replace('/work/', str(work) + '/')
                    .replace('/syft scan', directory + '/syft scan'))
            env = {e['name']: e['value'] for e in task['env'] if not e['value'].startswith('$(')}
            env.update(base, TMPDIR=str(work / 'tmp'))
            result = execute(text, env)
            if result.returncode:
                break
        return result, (log.read_text().splitlines() if log.exists() else [])

    def assert_refused(self, directory, result, message, label=None):
        self.assertNotEqual(result.returncode, 0, (label, result.stderr))
        self.assertIn(message, result.stderr, label)
        for name in ('sha256', 'components', 'work/sbom.created', 'work/sbom.cdx.json'):
            self.assertFalse(Path(directory, name).exists(), (label, name))

    def test_sbom_inventories_the_pulled_image_offline_and_normalizes_its_volatile_fields(self):
        outputs = []
        for serial, timestamp in (('0f8fad5b-d9cb-469f-a165-70867728950e', '2026-12-20T04:10:18Z'),
                                  ('7c9e6679-7425-40de-944b-e07fc1f90ae7', '2026-12-21T00:00:01Z')):
            with tempfile.TemporaryDirectory() as directory:
                result, calls = self.sbom(directory, cyclonedx(self.NAME, self.IMAGE_DIGEST, serial=serial, timestamp=timestamp))
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(calls, ['scan oci-dir:%s/work/oci --source-name %s --source-version %s --quiet '
                                         '--output cyclonedx-json@1.5=%s/work/sbom.syft.json'
                                         % (directory, self.NAME, self.IMAGE_DIGEST, directory)])
                document = Path(directory, 'work/sbom.cdx.json').read_bytes()
                parsed = json.loads(document)
                self.assertEqual(parsed['metadata']['timestamp'], '2024-12-20T02:00:00Z', 'the commit time')
                self.assertRegex(parsed['serialNumber'], '^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-8[0-9a-f]{3}-[0-9a-f]{12}$')
                expected = hashlib.sha256((self.NAME + '@' + self.IMAGE_DIGEST).encode()).hexdigest()
                self.assertEqual(parsed['serialNumber'].replace('-', '')[9:17], expected[:8])
                # Only the two volatile fields changed, in the canonical form.
                raw = json.loads(cyclonedx(self.NAME, self.IMAGE_DIGEST))
                raw['serialNumber'], raw['metadata']['timestamp'] = parsed['serialNumber'], parsed['metadata']['timestamp']
                self.assertEqual(parsed, raw)
                self.assertEqual(document, (json.dumps(raw, indent=2) + '\n').encode())
                self.assertEqual(Path(directory, 'sha256').read_text(), 'sha256:' + hashlib.sha256(document).hexdigest())
                self.assertEqual(Path(directory, 'components').read_text(), '4')
                self.assertEqual(Path(directory, 'work/sbom.created').read_text(), '2024-12-20T02:00:00Z')
                self.assertFalse(Path(directory, 'work/sbom.syft.json').exists())
                self.assertFalse(Path(directory, 'work/normalize').exists())
                self.assertIn('4 components (2 Maven)', result.stdout)
                outputs.append(document)
        self.assertEqual(outputs[0], outputs[1], 'the same image and commit time give the same bytes')

    def test_normalize_output_does_not_depend_on_syft_formatting(self):
        raw = fast_jar_cyclonedx(self.NAME, self.IMAGE_DIGEST)
        outputs = []
        for document in (raw, json.dumps(json.loads(raw)), json.dumps(json.loads(raw), indent=7)):
            with tempfile.TemporaryDirectory() as directory:
                result, _ = self.sbom(directory, document)
                self.assertEqual(result.returncode, 0, result.stderr)
                outputs.append(Path(directory, 'work/sbom.cdx.json').read_bytes())
        self.assertEqual(len(set(outputs)), 1, 'compact, pretty and re-indented syft output give the same bytes')

    def test_normalize_records_the_image_platform_from_the_pulled_config(self):
        """The normalize step writes the image's os, architecture and variant
        (its config, read by digest from the pulled layout) for an attach
        that needs them (the OpenShift integrated registry's referrers
        index). It is advisory: anything else writes no file, and the SBOM
        is published as before."""
        def image(config, config_bytes=None, manifest_change=None):
            raw = config_bytes if config_bytes is not None else json.dumps(config, separators=(',', ':')).encode()
            manifest = {'schemaVersion': 2, 'mediaType': OCI_MANIFEST,
                        'config': {'mediaType': OCI_CONFIG, 'size': len(raw), 'digest': 'sha256:' + hashlib.sha256(raw).hexdigest()},
                        'layers': []}
            if manifest_change:
                manifest_change(manifest)
            body = json.dumps(manifest, separators=(',', ':')).encode()
            return body, raw

        def run(body, raw, store=None):
            digest = 'sha256:' + hashlib.sha256(body).hexdigest()
            with tempfile.TemporaryDirectory() as directory:
                blobs = Path(directory, 'work/oci/blobs/sha256')
                blobs.mkdir(parents=True)
                blobs.joinpath(digest.split(':')[1]).write_bytes(body)
                config_digest = json.loads(body).get('config', {}).get('digest')
                if isinstance(config_digest, str) and config_digest.startswith('sha256:') and '/' not in config_digest:
                    blobs.joinpath(config_digest.split(':')[1]).write_bytes(raw if store is None else store)
                layout = json.dumps({'schemaVersion': 2, 'manifests': [{'mediaType': OCI_MANIFEST, 'digest': digest,
                                                                       'size': len(body)}]}, indent=3)
                result, _ = self.sbom(directory, cyclonedx(self.NAME, digest), digest=digest, layout=layout)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertTrue(Path(directory, 'sha256').exists(), 'the SBOM is published either way')
                self.assertFalse(Path(directory, 'work/image.platform.new').exists())
                written = Path(directory, 'work/image.platform')
                return (written.read_text() if written.exists() else None), result.stderr

        base = {'architecture': 'amd64', 'os': 'linux', 'rootfs': {'type': 'layers', 'diff_ids': []}}
        self.assertEqual(run(*image(base))[0], 'linux amd64')
        self.assertEqual(run(*image(dict(base, architecture='arm64', variant='v8')))[0], 'linux arm64 v8')
        for label, body_raw, store, message in (
                ('no os', image({'architecture': 'amd64'}), None, 'names no plain os and architecture'),
                ('empty architecture', image(dict(base, architecture='')), None, 'names no plain os and architecture'),
                ('upper case', image(dict(base, os='Linux')), None, 'names no plain os and architecture'),
                ('a space', image(dict(base, architecture='amd 64')), None, 'names no plain os and architecture'),
                ('a line feed', image(dict(base, architecture='amd64\nx')), None, 'names no plain os and architecture'),
                ('a non-string variant', image(dict(base, variant=8)), None, 'names no plain os and architecture'),
                ('a repeated key', image(None, b'{"os":"linux","os":"windows","architecture":"amd64"}'), None, 'a repeated key'),
                ('NaN', image(None, b'{"os":"linux","architecture":"amd64","x":NaN}'), None, 'a non-finite number'),
                ('not an object', image(None, b'["linux"]'), None, 'not a JSON object'),
                ('a config that is not its digest', image(base), b'{"os":"linux","architecture":"s390x"}', 'not its digest'),
                ('a traversing config digest', image(base, manifest_change=lambda m: m['config'].__setitem__(
                    'digest', 'sha256:../../etc/passwd')), None, 'a malformed digest'),
                ('no config', image(base, manifest_change=lambda m: m.pop('config')), None, 'a malformed digest')):
            with self.subTest(label=label):
                platform, stderr = run(*body_raw, store=store)
                self.assertIsNone(platform)
                self.assertIn('No image platform', stderr)
                self.assertIn(message, stderr)
        # No blob at all (the layout of an earlier test): no file, no failure.
        with tempfile.TemporaryDirectory() as directory:
            result, _ = self.sbom(directory)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertFalse(Path(directory, 'work/image.platform').exists())

    def test_sbom_step_holds_no_credential_and_turns_every_lookup_off(self):
        task = by_kind('Task')['oci-image-append']['spec']
        sbom = step('oci-image-append', 'sbom')
        self.assertRegex(sbom['image'], r'^ghcr\.io/anchore/syft:v[0-9.]+-debug-nonroot@sha256:[0-9a-f]{64}$')
        self.assertTrue(tekton.PINNED_IMAGE.fullmatch(sbom['image']))
        env = {e['name']: e['value'] for e in sbom['env']}
        for name in ('SYFT_CHECK_FOR_APP_UPDATE', 'SYFT_JAVA_USE_NETWORK', 'SYFT_GOLANG_SEARCH_REMOTE_LICENSES',
                     'SYFT_JAVASCRIPT_SEARCH_REMOTE_LICENSES', 'SYFT_PYTHON_SEARCH_REMOTE_LICENSES'):
            self.assertEqual(env[name], 'false', name)
        self.assertNotIn('SYFT_JAVA_MAVEN_URL', env)
        self.assertEqual(env['SYFT_FILE_METADATA_SELECTION'], 'none')
        self.assertTrue(env['TMPDIR'].startswith('/work/') and env['SYFT_CACHE_DIR'].startswith('/home/ci/'),
                        'the root filesystem is read-only')
        names = [s['name'] for s in task['steps']]
        self.assertEqual(names[names.index('sbom'):names.index('attach') + 1], ['sbom', 'normalize', 'attach'])
        normalize = step('oci-image-append', 'normalize')
        # The pinned Python image the catalog already uses (dependency-overlay-claim).
        self.assertEqual(normalize['image'], step('dependency-overlay-claim', 'claim')['image'])
        self.assertTrue(tekton.PINNED_IMAGE.fullmatch(normalize['image']))
        for current in (sbom, normalize):
            self.assertNotIn('volumeMounts', current)
            self.assertNotIn('securityContext', current, 'the restricted step template applies')
        self.assertEqual(task['stepTemplate']['securityContext']['runAsNonRoot'], True)
        self.assertEqual(task['stepTemplate']['securityContext']['readOnlyRootFilesystem'], True)
        attach = step('oci-image-append', 'attach')
        self.assertRegex(attach['image'], r'^ghcr\.io/oras-project/oras:v[0-9.]+@sha256:[0-9a-f]{64}$')

    def test_sbom_takes_quarkus_fast_jar_coordinates_from_the_file_name(self):
        with tempfile.TemporaryDirectory() as directory:
            raw = fast_jar_cyclonedx(self.NAME, self.IMAGE_DIGEST)
            result, _ = self.sbom(directory, raw)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('Maven coordinates: 4 from Quarkus fast-jar names, 3 left as syft inferred them', result.stderr)
            parsed = json.loads(Path(directory, 'work/sbom.cdx.json').read_text())
        before = json.loads(raw)['components']
        after = parsed['components']
        self.assertEqual(len(after), len(before))
        purls = [c.get('purl') for c in after]
        for purl in ('pkg:maven/io.opentelemetry/opentelemetry-api@1.57.0', 'pkg:maven/io.grpc/grpc-core@1.81.0',
                     'pkg:maven/io.opentelemetry/opentelemetry-common@1.62.0',
                     'pkg:maven/io.quarkus/quarkus-bootstrap-runner@3.40.1'):
            self.assertIn(purl, purls)
        self.assertNotIn('pkg:maven/io.opentelemetry.api/opentelemetry-api@1.57.0', purls)

        def mark(component):
            return [p['value'] for p in component.get('properties', []) if p['name'] == 'ai-sdlc:maven:coordinates']

        for old, new in zip(before, after):
            verdict = mark(new)
            if verdict == ['quarkus-fast-jar-filename']:
                # Only group, purl and the recorded reason changed.
                self.assertEqual(new['group'], new['purl'].split('/')[1])
                expected = dict(old, group=new['group'], purl=new['purl'],
                                properties=old['properties'] + [{'name': 'ai-sdlc:maven:coordinates',
                                                                 'value': 'quarkus-fast-jar-filename'}])
                self.assertEqual(list(new), ['bom-ref', 'type', 'group', 'name', 'version', 'cpe', 'purl', 'externalReferences',
                                             'properties'], 'group sits where syft writes it')
                self.assertEqual(new, expected)
                self.assertEqual(new['bom-ref'], old['bom-ref'], 'the dependency graph keeps its references')
            elif verdict == ['syft-inferred']:
                self.assertIn(old['name'], ('opentelemetry-micrometer', 'org.osgi.util.function', 'all'))
                self.assertEqual(new, dict(old, properties=old['properties'] + [
                    {'name': 'ai-sdlc:maven:coordinates', 'value': 'syft-inferred'}]))
            else:
                self.assertEqual(verdict, [])
                self.assertEqual(new, old, old['name'])
        unchanged = {c['name'] for o, c in zip(before, after) if o == c}
        self.assertEqual(unchanged, {'jackson-core', 'opentelemetry-sdk', 'opentelemetry-context', 'openssl', 'rhel'},
                         'pom-backed jars, other paths, the RPM and the OS pass through')
        self.assertEqual(parsed['dependencies'], json.loads(raw)['dependencies'])

    def test_pom_evidence_protects_a_jar_whatever_its_json_spelling(self):
        """Equivalent JSON spellings of pom.properties evidence (escapes,
        whitespace) must never let the file name override it."""
        def document(component):
            parsed = json.loads(cyclonedx(self.NAME, self.IMAGE_DIGEST))
            parsed['components'].insert(0, component)
            return json.dumps(parsed, indent=2) + '\n'

        with_group = syft_jar('core', '1.0', 'real', 'other.core-1.0.jar', pom_group='real')
        # Only the groupID property is left as pom.properties evidence.
        without_group = {k: v for k, v in with_group.items() if k != 'group'}
        without_group['properties'] = [q for q in with_group['properties'] if q['name'] != 'syft:metadata:-:artifactID']
        canonical = document(without_group)
        variants = {
            'canonical, with group': document(with_group),
            'canonical, no group': canonical,
            'escaped I in groupID': canonical.replace('"syft:metadata:-:groupID"', '"syft:metadata:-:group\\u0049D"'),
            'space before the name': canonical.replace('"name": "syft:metadata:-:groupID"',
                                                       '"name":  "syft:metadata:-:groupID"'),
            'space before the value': canonical.replace('"name": "syft:metadata:-:groupID",\n          "value"',
                                                        '"name": "syft:metadata:-:groupID",\n           "value"'),
            'escaped slash in the path': canonical.replace('/deployments/lib/main/other', '\\/deployments\\/lib\\/main\\/other'),
        }
        for label, text in variants.items():
            if not label.startswith('canonical'):
                self.assertNotEqual(text, canonical, label)
                self.assertEqual(json.loads(text), json.loads(canonical), label)
            with tempfile.TemporaryDirectory() as directory:
                result, _ = self.sbom(directory, text)
                self.assertEqual(result.returncode, 0, (label, result.stderr))
                core = next(c for c in json.loads(Path(directory, 'work/sbom.cdx.json').read_text())['components']
                            if c.get('name') == 'core')
            self.assertEqual(core['purl'], 'pkg:maven/real/core@1.0', label)
            self.assertNotIn('ai-sdlc:maven:coordinates', [p['name'] for p in core['properties']], label)

    def test_sbom_refuses_a_document_that_is_not_complete_json(self):
        raw = fast_jar_cyclonedx(self.NAME, self.IMAGE_DIGEST)
        components = raw.index('  "components": [')
        dependencies = raw.index('  "dependencies": [')
        grpc = raw.index('"name": "grpc-core"') + len('"name": "grpc-core"')
        cases = {
            'root brace removed': raw.rstrip()[:-1] + '\n',
            'garbage appended': raw + 'garbage\n',
            'bang after the grpc-core name': raw[:grpc] + '!' + raw[grpc:],
            'cut before the components': raw[:components],
            'cut inside the components': raw[:grpc],
            'cut after the components': raw[:dependencies],
            'a second document': raw + raw,
            'a repeated key': raw.replace('  "bomFormat": "CycloneDX",', '  "bomFormat": "CycloneDX",\n  "bomFormat": "CycloneDX",', 1),
            'NaN': raw.replace('"version": 1,', '"version": NaN,', 1),
            'an array': '[' + raw + ']',
        }
        for label, text in cases.items():
            with self.subTest(label), tempfile.TemporaryDirectory() as directory:
                if label not in ('a repeated key', 'NaN', 'an array'):
                    self.assertRaises(ValueError, json.loads, text)
                result, _ = self.sbom(directory, text)
                self.assert_refused(directory, result, 'sbom: ', label)

    def test_coordinates_tool_is_deterministic_and_leaves_other_documents_alone(self):
        raw = fast_jar_cyclonedx(self.NAME, self.IMAGE_DIGEST)
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory, 'in.json')
            source.write_text(raw)
            outputs = []
            for n in range(2):
                run = subprocess.run([sys.executable, '-I', str(COORDINATES_TOOL), str(source), '%s/out%d.json' % (directory, n)],
                                     capture_output=True, text=True, timeout=30)
                self.assertEqual(run.returncode, 0, run.stderr)
                outputs.append(Path(directory, 'out%d.json' % n).read_bytes())
            self.assertEqual(outputs[0], outputs[1])
            corrected = json.loads(outputs[0])
            self.assertEqual(outputs[0], (json.dumps(corrected, indent=2) + '\n').encode())
            self.assertEqual(corrected['serialNumber'], json.loads(raw)['serialNumber'], 'manual runs keep the serial')
            # A document with no Quarkus jar comes out as it went in.
            plain = cyclonedx(self.NAME, self.IMAGE_DIGEST)
            source.write_text(plain)
            run = subprocess.run([sys.executable, '-I', str(COORDINATES_TOOL), str(source), directory + '/plain.json'],
                                 capture_output=True, text=True, timeout=30)
            self.assertEqual(run.returncode, 0, run.stderr)
            self.assertEqual(Path(directory, 'plain.json').read_text(), plain)
            # A refused document writes nothing.
            source.write_text(raw[:-3])
            run = subprocess.run([sys.executable, '-I', str(COORDINATES_TOOL), str(source), directory + '/refused.json'],
                                 capture_output=True, text=True, timeout=30)
            self.assertEqual(run.returncode, 1)
            self.assertIn('sbom: the document is not valid JSON', run.stderr)
            self.assertFalse(Path(directory, 'refused.json').exists())

    def test_encoded_separators_and_surrogate_pairs_count_as_maven_packages(self):
        for purl in ('pkg:maven/g/a@1#sub%23path', 'pkg:maven/g/a@1?type=a%3Db',
                     'pkg:maven/g/a@1?type=\\ud83d\\ude00', 'pkg:maven/g/a@1#\\ud83d\\ude00'):
            parsed = json.loads(cyclonedx(self.NAME, self.IMAGE_DIGEST, maven=0))
            parsed['components'].insert(0, {'type': 'library', 'name': 'a', 'version': '1', 'purl': 'PURL'})
            document = (json.dumps(parsed, indent=2) + '\n').replace('"PURL"', '"%s"' % purl)
            with tempfile.TemporaryDirectory() as directory:
                result, _ = self.sbom(directory, document)
                self.assertEqual(result.returncode, 0, (purl, result.stderr))
                self.assertIn('(1 Maven)', result.stdout, purl)

    def test_a_qualified_maven_purl_counts_as_a_maven_package(self):
        parsed = json.loads(cyclonedx(self.NAME, self.IMAGE_DIGEST, maven=0))
        parsed['components'].insert(0, {'type': 'library', 'name': 'core', 'version': '1.0',
                                        'purl': 'pkg:maven/io.quarkus/core@1.0%2Bbuild?type=jar&classifier=linux-x86_64#sub/path'})
        parsed['metadata']['properties'].append({'name': 'ai-sdlc:test:ratio', 'value': 'x', 'score': 0.5})
        with tempfile.TemporaryDirectory() as directory:
            result, _ = self.sbom(directory, json.dumps(parsed, indent=2) + '\n')
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('3 components (1 Maven)', result.stdout)
            self.assertEqual(json.loads(Path(directory, 'work/sbom.cdx.json').read_text())['metadata']['properties'][-1]['score'], 0.5,
                             'finite numbers pass')

    def test_normalize_step_embeds_the_coordinates_tool_byte_for_byte(self):
        script = step('oci-image-append', 'normalize')['script']
        start = script.index("<<'PY'\n") + len("<<'PY'\n")
        embedded = script[start:script.index('\nPY\n', start) + 1]
        self.assertEqual(embedded, COORDINATES_TOOL.read_text(),
                         'the task embeds tools/sbom_quarkus_coordinates.py unchanged')
        self.assertNotIn('$(', embedded, 'Tekton would substitute it')

    def test_sbom_refuses_an_unexpected_document_and_publishes_nothing(self):
        other = 'sha256:' + 'd' * 64
        big = cyclonedx(self.NAME, self.IMAGE_DIGEST).replace('"value": "x86_64"', '"value": "' + 'x' * (16 << 20) + '"')
        cases = {
            'no digest': dict(digest=''), 'malformed digest': dict(digest='sha256:short'),
            'layout of another image': dict(layout='{"manifests":[{"digest":"%s"}]}' % other),
            'commit time': dict(COMMIT_TIME='x'),
            'spec version': dict(document=cyclonedx(self.NAME, self.IMAGE_DIGEST, spec='1.6')),
            'format': dict(document=cyclonedx(self.NAME, self.IMAGE_DIGEST, fmt='SPDX')),
            'another image': dict(document=cyclonedx(self.NAME, other)),
            'another name': dict(document=cyclonedx(runner.DELIVERY_REGISTRY + '/rest-heroes', self.IMAGE_DIGEST)),
            'no maven package': dict(document=cyclonedx(self.NAME, self.IMAGE_DIGEST, maven=0)),
            'no serial number': dict(document=cyclonedx(self.NAME, self.IMAGE_DIGEST).replace('  "serialNumber"', '  "serial"')),
            'empty output': dict(document=''),
            'oversized': dict(document=big),
        }

        def with_purls(*purls):
            parsed = json.loads(cyclonedx(self.NAME, self.IMAGE_DIGEST, maven=0))
            parsed['components'] = [{'type': 'library', 'name': 'x', 'version': '1', 'purl': purl} for purl in purls]
            return json.dumps(parsed, indent=2) + '\n'

        plain = cyclonedx(self.NAME, self.IMAGE_DIGEST)
        cases.update({
            'infinite version': dict(document=plain.replace('  "version": 1,', '  "version": 1e400,', 1)),
            'negative infinite version': dict(document=plain.replace('  "version": 1,', '  "version": -1e400,', 1)),
            'empty maven purl': dict(document=with_purls('pkg:maven/')),
            'maven purl without a group': dict(document=with_purls('pkg:maven//core@1.0')),
            'maven purl without an artifact': dict(document=with_purls('pkg:maven/io.quarkus/@1.0')),
            'maven purl without a version': dict(document=with_purls('pkg:maven/io.quarkus/core@', 'pkg:maven/io.quarkus/core')),
            'maven purl with a malformed qualifier': dict(document=with_purls('pkg:maven/io.quarkus/core@1.0?type')),
        })
        # Whitespace, control characters and bad escapes, raw or percent-encoded,
        # in every part of the purl (C0, DEL, C1, Unicode spaces and separators).
        bad = {'line feed': '\n', 'space': ' ', 'tab': '\t', 'DEL': '\x7f', 'C1 NEL': '\x85', 'no-break space': '\xa0',
               'line separator': '\u2028', 'encoded line feed': '%0A', 'encoded space': '%20', 'encoded NEL': '%C2%85',
               'truncated escape': '%2', 'invalid UTF-8 escape': '%FF'}
        fields = {'namespace': 'pkg:maven/io.quarkus{}/core@1.0', 'name': 'pkg:maven/io.quarkus/core{}@1.0',
                  'version': 'pkg:maven/io.quarkus/core@1.0{}', 'qualifier key': 'pkg:maven/io.quarkus/core@1.0?ty{}pe=jar',
                  'qualifier value': 'pkg:maven/io.quarkus/core@1.0?type=jar{}', 'subpath': 'pkg:maven/io.quarkus/core@1.0#sub{}/path'}
        for field, template in fields.items():
            for kind, text in bad.items():
                cases['maven purl %s with %s' % (field, kind)] = dict(document=with_purls(template.format(text)))
        for field, purl in {'namespace': 'pkg:maven/ /core@1.0', 'name': 'pkg:maven/io.quarkus/ @1.0',
                            'version': 'pkg:maven/g/a@\n', 'all parts': 'pkg:maven/ / @ ',
                            'qualifier value': 'pkg:maven/io.quarkus/core@1.0?type=',
                            'subpath': 'pkg:maven/io.quarkus/core@1.0#..', 'empty subpath': 'pkg:maven/io.quarkus/core@1.0#',
                            'extra namespace segment': 'pkg:maven/io/quarkus/core@1.0',
                            'raw # in the subpath': 'pkg:maven/g/a@1#sub#path',
                            'raw = in a qualifier value': 'pkg:maven/g/a@1?type==',
                            'raw = inside a qualifier value': 'pkg:maven/g/a@1?type=a=b',
                            'raw @ in the version': 'pkg:maven/g/a@1@2',
                            'raw ? in the subpath': 'pkg:maven/g/a@1#sub?x',
                            'raw & in the subpath': 'pkg:maven/g/a@1#sub&x',
                            'repeated qualifier key': 'pkg:maven/io.quarkus/core@1.0?type=jar&type=pom',
                            'repeated qualifier key in another case': 'pkg:maven/io.quarkus/core@1.0?type=jar&TYPE=pom',
                            'encoded / in the namespace': 'pkg:maven/g%2Fx/core@1.0',
                            'encoded / in the name': 'pkg:maven/io.quarkus/co%2fre@1.0'}.items():
            cases['maven purl %s only' % field] = dict(document=with_purls(purl))
        # Lone surrogates: valid JSON escapes that no UTF-8 can carry.
        for field, purl in {'high surrogate in the version': 'pkg:maven/g/a@\\ud800',
                            'low surrogate in the version': 'pkg:maven/g/a@1\\udc00',
                            'high surrogate in a qualifier value': 'pkg:maven/g/a@1?type=\\ud83d',
                            'low surrogate in the subpath': 'pkg:maven/g/a@1#\\ude00'}.items():
            cases['maven purl %s' % field] = dict(document=with_purls('PURL').replace('"PURL"', '"%s"' % purl))
        messages = {'no digest': 'no pushed image digest', 'malformed digest': 'no pushed image digest',
                    'layout of another image': 'OCI layout does not hold', 'commit time': 'commit-time must be',
                    'spec version': 'not CycloneDX 1.5', 'format': 'not CycloneDX 1.5', 'another image': 'does not describe',
                    'another name': 'does not describe', 'no maven package': 'no Maven package',
                    'no serial number': 'lacks serialNumber', 'empty output': 'not valid JSON', 'oversized': 'over 16777216 bytes',
                    'infinite version': 'not finite', 'negative infinite version': 'not finite'}
        messages.update((label, 'no Maven package') for label in cases if 'maven purl' in label)
        self.assertEqual(set(messages), set(cases))
        for label, case in cases.items():
            with tempfile.TemporaryDirectory() as directory:
                result, _ = self.sbom(directory, **case)
                self.assert_refused(directory, result, messages[label], label)

    KIND = 'application/vnd.cyclonedx+json'

    def referrer_manifest(self, sha, size, subject=None, layers=None, **change):
        """The referrer manifest the pinned oras attach writes, compact as the
        registry serves it (observed with oras v1.5.0 against the pinned zot)."""
        fields = {'artifactType': self.KIND, 'subject_type': 'application/vnd.docker.distribution.manifest.v2+json',
                  'created': '2024-12-20T02:00:00Z'}
        fields.update(change)
        layer = ('{"mediaType":"%s","digest":"%s","size":%d,"annotations":{"org.opencontainers.image.title":"sbom.cdx.json"}}'
                 % (self.KIND, sha, size))
        return ('{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","artifactType":"%s",'
                '"config":{"mediaType":"application/vnd.oci.empty.v1+json",'
                '"digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2,"data":"e30="},'
                '"layers":[%s],"subject":{"mediaType":"%s","digest":"%s","size":%d},'
                '"annotations":{"org.opencontainers.image.created":"%s"}}'
                % (fields['artifactType'], layers if layers is not None else layer, fields['subject_type'],
                   subject or self.IMAGE_DIGEST, fields.get('subject_size', self.IMAGE_SIZE), fields['created']))

    def layout_index(self, size=None, media_type=DOCKER_MANIFEST, digest=None, extra='', artifact_type=DOCKER_CONFIG):
        """The OCI layout index crane pull --format=oci writes for the pushed
        image (observed with the pinned crane against the pinned zot)."""
        descriptor = ('      {\n         "mediaType": "%s",\n         "size": %d,\n         "digest": "%s",\n'
                      '         "artifactType": "%s"\n      }'
                      % (media_type, self.IMAGE_SIZE if size is None else size, digest or self.IMAGE_DIGEST, artifact_type))
        return ('{\n   "schemaVersion": 2,\n   "mediaType": "application/vnd.oci.image.index.v1+json",\n   "manifests": [\n'
                + descriptor + extra + '\n   ]\n}')

    def attach(self, directory, attached=None, listed=None, manifest=None, tamper=False, discover_status=0, manifest_status=0,
               referrer=None, index=None, image=None):
        """Run the attach step with a stub oras that logs its arguments. The
        referrer is the digest of the served manifest unless given."""
        work = Path(directory, 'work')
        work.mkdir(exist_ok=True)
        document = cyclonedx(self.NAME, self.IMAGE_DIGEST).encode()
        (work / 'sbom.cdx.json').write_bytes(document + (b' ' if tamper else b''))
        image = self.IMAGE if image is None else image
        digest = 'sha256:' + hashlib.sha256(image).hexdigest()
        (work / 'image.digest').write_text(digest)
        (work / 'sbom.created').write_text('2024-12-20T02:00:00Z')
        (work / 'oci/blobs/sha256').mkdir(parents=True, exist_ok=True)
        (work / 'oci/blobs/sha256' / digest.split(':')[1]).write_bytes(image)
        if index is not False:
            (work / 'oci/index.json').write_text(self.layout_index() if index is None else index)
        sha = 'sha256:' + hashlib.sha256(document).hexdigest()
        Path(directory, 'sha256').write_text(sha)
        if manifest is None:
            manifest = self.referrer_manifest(sha, len(document))
        elif callable(manifest):
            manifest = manifest(sha, len(document))
        if referrer is None:
            referrer = 'sha256:' + hashlib.sha256(manifest.encode()).hexdigest()
        self.referrer = referrer
        for name, value in (('attached', referrer if attached is None else attached),
                            ('listed', ('sha256:' + '1' * 64 + '\n' + referrer + '\n') if listed is None else listed),
                            ('manifest', manifest)):
            Path(directory, name).write_text(value)
        log = Path(directory, 'oras.log')
        Path(directory, 'oras').write_text(
            '#!/bin/sh\nprintf \'%%s\\n\' "$*" >> "%(log)s"\ncase "$*" in *--oci-layout*) exec python3 "%(stub)s" "$@";; esac\n'
            'case "$1" in attach) cat "%(d)s/attached";;'
            ' discover) cat "%(d)s/listed"; exit %(ds)d;;'
            ' manifest) cat "%(d)s/manifest"; exit %(ms)d;; *) exit 3;; esac\n'
            % {'log': log, 'd': directory, 'ds': discover_status, 'ms': manifest_status, 'stub': STUB_LAYOUT})
        Path(directory, 'oras').chmod(0o755)
        task = step('oci-image-append', 'attach')
        text = task['script'].replace('cd /work', 'cd ' + str(work))
        env = {'HOME': directory, 'MODULE': 'rest-villains', 'REGISTRY_ADDRESS': '10.96.200.50:5000', 'DOCKER_CONFIG': '/registry-auth',
               'SHA256_RESULT': directory + '/sha256', 'RESULT': directory + '/result'}
        result = execute(text, env, directory + ':')
        return result, (log.read_text().splitlines() if log.exists() else [])

    def test_attach_pushes_the_sbom_as_a_referrer_of_the_image_and_reads_it_back(self):
        for subject_type, config_type in ((DOCKER_MANIFEST, DOCKER_CONFIG), (OCI_MANIFEST, OCI_CONFIG)):
            image = self.IMAGES[subject_type]
            digest = 'sha256:' + hashlib.sha256(image).hexdigest()
            for artifact_type in (config_type, None):
                index = self.layout_index(media_type=subject_type, digest=digest, size=len(image), artifact_type=config_type)
                if artifact_type is None:
                    # crane may write the descriptor without an artifact type.
                    index = index.replace(',\n         "artifactType": "%s"' % config_type, '')
                with self.subTest(subject_type=subject_type, artifact_type=artifact_type), \
                        tempfile.TemporaryDirectory() as directory:
                    result, calls = self.attach(directory, image=image, index=index, manifest=lambda sha, size: self.referrer_manifest(
                        sha, size, subject=digest, subject_type=subject_type, subject_size=len(image)))
                    self.check_attached(directory, result, calls, digest)

    def check_attached(self, directory, result, calls, digest):
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(Path(directory, 'result').read_text(), self.NAME + '@' + self.referrer)
        image = '10.96.200.50:5000/rest-villains@' + digest
        client = ' --plain-http --registry-config /registry-auth/config.json'
        self.assertEqual(calls, [
            # Offline, from the pulled layout, before anything is pushed.
            'manifest fetch --oci-layout --format go-template --template {{.mediaType}} {{.digest}} {{.size}} '
            '{{.content.mediaType}} {{.content.config.mediaType}} oci@' + digest,
            'attach --no-tty --artifact-type application/vnd.cyclonedx+json --annotation '
            'org.opencontainers.image.created=2024-12-20T02:00:00Z --format go-template --template {{.digest}} '
            + image + ' sbom.cdx.json:application/vnd.cyclonedx+json' + client,
            'discover --artifact-type application/vnd.cyclonedx+json --format go-template --template '
            '{{range .referrers}}{{.digest}}{{"\\n"}}{{end}} ' + image + client,
            'manifest fetch 10.96.200.50:5000/rest-villains@' + self.referrer + client])

    def test_attach_refuses_a_changed_sbom_or_a_referrer_it_cannot_read_back(self):
        other = 'sha256:' + 'd' * 64

        def layer(sha, size):
            return ('{"mediaType":"application/vnd.cyclonedx+json","digest":"%s","size":%d,"annotations":'
                    '{"org.opencontainers.image.title":"sbom.cdx.json"}}' % (sha, size))

        cases = {
            'changed after the sbom step': dict(tamper=True),
            'no referrer digest': dict(attached='Uploaded sbom.cdx.json'),
            'not listed': dict(listed='sha256:' + '1' * 64 + '\n'),
            'listed as a prefix only': dict(listed=self.REFERRER + '0\n'),
            # discover printed the digest, then failed: its output is not
            # evidence.
            'listed by a failing discover': dict(discover_status=1),
            'a failing manifest fetch': dict(manifest_status=1),
            'another artifact type': dict(manifest=lambda sha, size: self.referrer_manifest(
                sha, size, artifactType='application/spdx+json')),
            'another document': dict(manifest=lambda sha, size: self.referrer_manifest('sha256:' + '0' * 64, size)),
            'another size': dict(manifest=lambda sha, size: self.referrer_manifest(sha, size + 1)),
            'another subject': dict(manifest=lambda sha, size: self.referrer_manifest(sha, size, subject=other)),
            'another subject media type': dict(manifest=lambda sha, size: self.referrer_manifest(
                sha, size, subject_type='application/vnd.oci.image.index.v1+json')),
            'another creation time': dict(manifest=lambda sha, size: self.referrer_manifest(sha, size, created='2025-01-01T00:00:00Z')),
            # The documented condition: the SBOM is the referrer's only layer.
            'an extra layer after the SBOM': dict(manifest=lambda sha, size: self.referrer_manifest(
                sha, size, layers=layer(sha, size) + ',' + layer(other, 1))),
            'an extra layer before the SBOM': dict(manifest=lambda sha, size: self.referrer_manifest(
                sha, size, layers=layer(other, 1) + ',' + layer(sha, size))),
            'no layer': dict(manifest=lambda sha, size: self.referrer_manifest(sha, size, layers='')),
            'pretty printed': dict(manifest=lambda sha, size: json.dumps(json.loads(self.referrer_manifest(sha, size)), indent=2)),
            'a manifest of another digest': dict(referrer='sha256:' + 'e' * 64),
            # The subject descriptor is the pushed image's, as the pulled
            # layout records it: size, media type and digest.
            'a subject of another size': dict(manifest=lambda sha, size: self.referrer_manifest(sha, size, subject_size=1)),
            'a layout of another size': dict(index=self.layout_index(size=1)),
            'a layout of another media type': dict(index=self.layout_index(media_type='application/vnd.oci.image.manifest.v1+json')),
            'a layout of another digest': dict(index=self.layout_index(digest=other)),
            'a layout of two images': dict(index=self.layout_index(extra=',\n' + self.layout_index().split('[\n', 1)[1]
                                                                    .rsplit('\n   ]', 1)[0])),
            'no layout': dict(index=False),
        }
        refused = 'is not exactly the CycloneDX referrer of this SBOM and image'
        unread, described = 'could not read', 'does not describe'
        layout = 'not the single-image index the push step wrote'
        messages = {'changed after the sbom step': 'SBOM changed', 'no referrer digest': 'no referrer digest',
                    'not listed': 'does not list', 'listed as a prefix only': 'does not list',
                    'listed by a failing discover': 'could not list the referrers', 'a failing manifest fetch': 'could not read',
                    'another artifact type': refused, 'another document': refused, 'another size': refused,
                    'another subject': refused, 'another subject media type': refused, 'another creation time': refused,
                    'an extra layer after the SBOM': refused, 'an extra layer before the SBOM': refused, 'no layer': refused,
                    'pretty printed': refused, 'a manifest of another digest': 'is not the manifest of',
                    'a subject of another size': refused,
                    'a layout of two images': layout, 'no layout': unread,
                    'a layout of another size': unread, 'a layout of another digest': unread,
                    'a layout of another media type': described}
        self.assertEqual(set(messages), set(cases))
        for label, case in cases.items():
            with self.subTest(label=label), tempfile.TemporaryDirectory() as directory:
                result, calls = self.attach(directory, **case)
                self.assertEqual(result.returncode, 1, (label, result.stderr))
                self.assertIn(messages[label], result.stderr, label)
                self.assertFalse(Path(directory, 'result').exists(), label)
                if label == 'changed after the sbom step':
                    self.assertEqual(calls, [], 'nothing is pushed')

    def test_attach_reads_the_pushed_descriptor_structurally_from_the_whole_layout(self):
        """The layout is parsed by oras, never by line counters, and must be
        the whole single-entry index crane writes: each of these valid or
        truncated documents is refused and nothing is published."""
        other = 'sha256:' + 'd' * 64
        good = self.layout_index()

        def entry(digest, size):
            return ('      {\n         "mediaType": "%s",\n         "size": %d,\n         "digest": "%s",\n'
                    '         "artifactType": "%s"\n      }' % (DOCKER_MANIFEST, size, digest, DOCKER_CONFIG))

        def shifted(text):
            # One more leading space on every line but the size.
            return '\n'.join(line if '"size"' in line else ' ' + line for line in text.split('\n'))

        audit = self.layout_index(size=1).replace('\n         "size": 1,', '\n        "size": 1,')
        audit = audit.replace('\n      }\n   ]', '\n      },\n' + shifted(entry(other, self.IMAGE_SIZE)) + '\n   ]')
        json.loads(audit)  # valid JSON: (pushed, 1) and (other, IMAGE_SIZE)
        compact = good.replace('\n      }\n   ]', '\n      },{"mediaType":"%s","size":1,"digest":"%s"}\n   ]'
                               % (DOCKER_MANIFEST, other))
        json.loads(compact)
        cases = {
            'the audit layout (split size, shifted second entry)': audit,
            'a compact second entry': compact,
            'truncated after the digest': good.split('"digest": "%s"' % self.IMAGE_DIGEST)[0]
                                          + '"digest": "%s"' % self.IMAGE_DIGEST,
            'an extra size at 8 spaces, last': good.replace('\n         "artifactType"', '\n        "size": 1,\n         "artifactType"'),
            'an extra equal size at 8 spaces': good.replace('\n         "artifactType"',
                                                            '\n        "size": %d,\n         "artifactType"' % self.IMAGE_SIZE),
            'a duplicated entry': good.replace('\n      }\n   ]', '\n      },\n' + entry(self.IMAGE_DIGEST, self.IMAGE_SIZE) + '\n   ]'),
            'an extra entry without a blob': good.replace('\n      }\n   ]', '\n      },\n' + entry(other, 1795) + '\n   ]'),
            'an annotation': good.replace('\n      }\n   ]', ',\n         "annotations": {}\n      }\n   ]'),
            'trailing content': good + '\n{}',
            'compact index': json.dumps(json.loads(good)),
            'a media type the manifest does not have': self.layout_index(media_type=OCI_MANIFEST),
            'another artifact type': self.layout_index(artifact_type=OCI_CONFIG),
            'not JSON': '{',
        }
        for label, index in cases.items():
            with self.subTest(label=label), tempfile.TemporaryDirectory() as directory:
                result, calls = self.attach(directory, index=index)
                self.assertEqual(result.returncode, 1, (label, result.stderr))
                self.assertFalse(Path(directory, 'result').exists(), label)
                self.assertEqual([c for c in calls if not c.startswith('manifest fetch --oci-layout')], [], 'nothing is pushed')

    def test_attach_refuses_trailing_newlines_after_the_layout_index(self):
        """Exact through the end of the file: command substitution would drop
        trailing line feeds, so the file itself is compared."""
        offline = ('manifest fetch --oci-layout --format go-template --template {{.mediaType}} {{.digest}} {{.size}} '
                   '{{.content.mediaType}} {{.content.config.mediaType}} oci@' + self.IMAGE_DIGEST)
        index = 'the pulled OCI layout is not the single-image index the push step wrote'
        # Whitespace parses (oras accepts it); trailing data does not.
        for suffix, message in (('\n', index), ('\n\n', index), ('\r\n', index), (' ', index), ('\t', index),
                                ('x', 'could not read')):
            with self.subTest(suffix=suffix), tempfile.TemporaryDirectory() as directory:
                result, calls = self.attach(directory, index=self.layout_index() + suffix)
                self.assertEqual(result.returncode, 1, (suffix, result.stderr))
                self.assertIn(message, result.stderr)
                self.assertEqual(calls, [offline], 'offline only: nothing is attached, discovered or fetched')
                self.assertFalse(Path(directory, 'result').exists())
        with tempfile.TemporaryDirectory() as directory:
            result, calls = self.attach(directory)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(calls[0], offline)

    def test_checkout_publishes_the_commit_time(self):
        text = step('source-checkout', 'clone')['script']
        for shown, code in (('1734660000', 0), ('', 1), ('17346x', 1), ('1734660000\n1', 1)):
            with tempfile.TemporaryDirectory() as directory:
                Path(directory, 'shown').write_text(shown)
                Path(directory, 'git').write_text(
                    '#!/bin/sh\ncase "$*" in *rev-parse*) echo %s;; *"show -s --format=%%ct HEAD"*) cat "%s/shown";; '
                    '*init*) mkdir -p "$3";; esac\nexit 0\n' % (SHA, directory))
                Path(directory, 'git').chmod(0o755)
                result = execute(text, {'DESTINATION': directory + '/src', 'RESULT': directory + '/commit',
                                        'TIME_RESULT': directory + '/time', 'HOME': directory, 'REPOSITORY': 'os-santiago/x',
                                        'REVISION': SHA}, directory + ':')
                self.assertEqual(result.returncode, code, (shown, result.stderr))
                self.assertEqual(Path(directory, 'time').exists(), code == 0, shown)
                if code == 0:
                    self.assertEqual(Path(directory, 'time').read_text(), shown)


class RunToolTests(unittest.TestCase):
    def test_build_test_run_is_read_only_and_can_be_sandboxed(self):
        pipeline = by_kind('Pipeline')['ai-sdlc-maven-build-test']['spec']
        run = runner.maven_build_test('os-santiago/quarkus-super-heroes', SHA, 'rest-villains', ['postgres'], ['-Dtest=!UIResourceTests'],
                                      runtime_class='ai-sdlc-offline')
        spec = run['spec']
        self.assertEqual(spec['pipelineRef'], {'name': 'ai-sdlc-maven-build-test'})
        self.assertNotIn('pipelineSpec', spec)
        self.assertEqual({p['name'] for p in spec['params']}, {p['name'] for p in pipeline['params']})
        self.assertEqual({w['name'] for w in spec['workspaces']}, {w['name'] for w in pipeline['workspaces'] if not w.get('optional')})
        cache = spec['workspaces'][1]
        self.assertEqual(cache, {'name': 'maven-cache', 'persistentVolumeClaim': {
            'claimName': tekton.cache_claim('os-santiago/quarkus-super-heroes'), 'readOnly': True}})
        template = spec['taskRunTemplate']
        self.assertEqual(template['serviceAccountName'], 'ai-sdlc-ci-runner')
        self.assertIs(template['podTemplate']['automountServiceAccountToken'], False)
        self.assertEqual(spec['taskRunSpecs'], [{'pipelineTaskName': 'build-test', 'podTemplate': dict(
            template['podTemplate'], runtimeClassName='ai-sdlc-offline', priorityClassName='ai-sdlc-ci-candidate',
            dnsPolicy='None', dnsConfig={'nameservers': ['127.0.0.1']})}])
        for name, task in runner.SANDBOXED_TASKS.items():
            self.assertIn(task, {t['name'] for t in by_kind('Pipeline')[name]['spec']['tasks']})
        self.assertNotIn('taskRunSpecs', runner.maven_build_test('a/b', SHA, '.', ['none'], [])['spec'], 'sandbox is opt-in')
        self.assertNotIn('taskRunSpecs', runner.maven_dependencies('a/b', SHA, '.', ['none'], [])['spec'],
                         'the offline gVisor class would cut the fetch task off')
        self.assertEqual(run['metadata']['labels']['ai-sdlc.io/repository'], 'os-santiago.quarkus-super-heroes')

    def test_image_run_is_sandboxed_read_only_and_passes_only_with_its_own_image(self):
        pipeline = by_kind('Pipeline')['ai-sdlc-maven-image']['spec']
        base = runner.DELIVERY_REGISTRY + '/superheroes-jvm-base@sha256:' + 'b' * 64
        run = runner.maven_image('os-santiago/quarkus-super-heroes', SHA, 'rest-villains', base, '10.96.200.50:5000',
                                 runtime_class='ai-sdlc-offline')
        spec = run['spec']
        self.assertEqual(spec['pipelineRef'], {'name': 'ai-sdlc-maven-image'})
        self.assertEqual({p['name'] for p in spec['params']}, {p['name'] for p in pipeline['params']})
        self.assertEqual({w['name'] for w in spec['workspaces']}, {w['name'] for w in pipeline['workspaces']})
        self.assertEqual(spec['workspaces'][1], {'name': 'maven-cache', 'persistentVolumeClaim': {
            'claimName': tekton.cache_claim('os-santiago/quarkus-super-heroes'), 'readOnly': True}})
        self.assertEqual(spec['taskRunSpecs'], [{'pipelineTaskName': 'build-test', 'podTemplate': dict(
            spec['taskRunTemplate']['podTemplate'], runtimeClassName='ai-sdlc-offline', priorityClassName='ai-sdlc-ci-candidate',
            dnsPolicy='None', dnsConfig={'nameservers': ['127.0.0.1']})}])
        build = next(t for t in pipeline['tasks'] if t['name'] == 'build-test')
        self.assertEqual({p['name']: p['value'] for p in build['params']},
                         {'module': '$(params.path)', 'services': 'none', 'maven-args': ['-DskipTests', '-DskipITs']})
        self.assertEqual({p['name']: p['value'] for p in spec['params'] if p['name'] in ('module', 'path')},
                         {'module': 'rest-villains', 'path': 'rest-villains'}, 'without a path the module is its directory')
        image = next(t for t in pipeline['tasks'] if t['name'] == 'image')
        self.assertEqual(image['runAfter'], ['build-test'])
        values = {p['name']: p['value'] for p in image['params']}
        self.assertEqual((values['module'], values['path']), ('$(params.module)', '$(params.path)'))
        self.assertEqual(values['revision'], '$(tasks.checkout.results.commit)', 'the verified commit, not the request')
        # A root module: its directory "." built into the image its name names.
        root = runner.maven_image('os-santiago/otel-example-quarkus', SHA, 'otel-example-quarkus', base, '10.96.200.50:5000',
                                  path='.')
        self.assertEqual({p['name']: p['value'] for p in root['spec']['params'] if p['name'] in ('module', 'path')},
                         {'module': 'otel-example-quarkus', 'path': '.'})
        self.assertEqual(root['metadata']['labels']['ai-sdlc.io/target'], 'otel-example-quarkus')
        for bad_path in ('..', '../x', 'a/../b', './a', '/srv', ''):
            with self.assertRaises(ValueError, msg=bad_path):
                runner.maven_image('a/b', SHA, 'otel-example-quarkus', base, '10.96.200.50:5000', path=bad_path)
        with self.assertRaises(ValueError, msg='a root module needs an image name'):
            runner.maven_image('a/b', SHA, '.', base, '10.96.200.50:5000')
        root_observed = {'succeeded': True, 'commit': SHA, 'image': runner.DELIVERY_REGISTRY + '/otel-example-quarkus@sha256:' + 'c' * 64,
                         'summary': {'module': '.', 'mavenExitCode': 0}}
        self.assertFalse(runner.passed(root_observed, SHA), 'the summary names a directory, not an image')
        self.assertTrue(runner.passed(root_observed, SHA, image_name='otel-example-quarkus'))
        self.assertFalse(runner.passed(root_observed, SHA, image_name='rest-villains'))
        self.assertEqual(values['build-summary'], '$(tasks.build-test.results.summary)')
        for bad in (dict(module='Rest'), dict(module='a/b'), dict(base='docker.io/x@sha256:' + 'b' * 64),
                    dict(base=runner.DELIVERY_REGISTRY + '/base:1'), dict(address='registry:5000'),
                    dict(address='10.96.200.50'), dict(address='10.96.200.050:5000'), dict(address='10.96.200.50:99999')):
            args = dict(dict(module='rest-villains', base=base, address='10.96.200.50:5000'), **bad)
            with self.assertRaises(ValueError, msg=bad):
                runner.maven_image('a/b', SHA, args['module'], args['base'], args['address'])
        good = runner.DELIVERY_REGISTRY + '/rest-villains@sha256:' + 'c' * 64
        observed = {'succeeded': True, 'commit': SHA, 'image': good,
                    'summary': {'module': 'rest-villains', 'mavenExitCode': 0}}
        self.assertTrue(runner.passed(observed, SHA))
        for change in (dict(image=None), dict(image=runner.DELIVERY_REGISTRY + '/rest-heroes@sha256:' + 'c' * 64),
                       dict(image=good + 'x'), dict(image='10.96.200.50:5000/rest-villains@sha256:' + 'c' * 64),
                       dict(summary={'module': 'rest-villains', 'mavenExitCode': 1}), dict(commit='0' * 40),
                       dict(succeeded=False)):
            self.assertFalse(runner.passed(dict(observed, **change), SHA), change)
        done = {'metadata': {'name': 'x', 'namespace': 'ai-sdlc-ci', 'labels': {'ai-sdlc.io/pipeline': 'ai-sdlc-maven-image'}},
                'status': {'conditions': [{'type': 'Succeeded', 'status': 'True'}],
                           'results': [{'name': 'commit', 'value': SHA}, {'name': 'image', 'value': good},
                                       {'name': 'summary', 'value': json.dumps(observed['summary'])}]}}
        self.assertTrue(runner.passed(runner.summarize(done), SHA))
        self.assertNotIn('image', runner.summarize(dict(done, metadata={'name': 'x'})), 'other pipelines report no image')
        # The SBOM facts: reported only when all three are well formed.
        self.assertIsNone(runner.summarize(done)['sbom'], 'a run without the SBOM results')
        sbom = [{'name': 'sbom', 'value': runner.DELIVERY_REGISTRY + '/rest-villains@sha256:' + 'e' * 64},
                {'name': 'sbom-sha256', 'value': 'sha256:' + '9' * 64}, {'name': 'sbom-components', 'value': '381'}]
        with_sbom = copy.deepcopy(done)
        with_sbom['status']['results'] += sbom
        self.assertEqual(runner.summarize(with_sbom)['sbom'], {
            'reference': runner.DELIVERY_REGISTRY + '/rest-villains@sha256:' + 'e' * 64, 'sha256': 'sha256:' + '9' * 64,
            'components': 381})
        for index, bad in ((0, 'x@sha256:short'), (0, 'a b@sha256:' + 'e' * 64), (1, '9' * 64), (2, '-1'), (2, '01'), (2, '3\n')):
            broken = copy.deepcopy(with_sbom)
            broken['status']['results'][3 + index] = dict(sbom[index], value=bad)
            self.assertIsNone(runner.summarize(broken)['sbom'], bad)
        self.assertTrue(runner.passed(runner.summarize(with_sbom), SHA))
        cli = ['maven-image', '--project', str(PROJECT), '--module', 'rest-villains', '--base-image', base,
               '--registry-address', '10.96.200.50:5000']
        with patch.object(runner, 'base_head', return_value=SHA) as head, patch.object(runner, 'connect', side_effect=ValueError('connect')):
            with self.assertRaisesRegex(ValueError, 'connect'):
                runner.main(cli)
            head.assert_called_once_with('os-santiago/quarkus-super-heroes', 'main')
        with self.assertRaisesRegex(ValueError, 'fixed arguments'):
            runner.main(cli + ['--revision', SHA, '--maven-arg=-DskipTests=false'])
        with self.assertRaisesRegex(ValueError, 'fixed arguments'):
            runner.main(cli + ['--revision', SHA, '--services', 'postgres'])
        with self.assertRaisesRegex(ValueError, 'maven-image only'):
            runner.main(['maven-build-test', '--project', str(PROJECT), '--module', 'rest-villains', '--revision', SHA,
                         '--image', 'rest-villains'])
        # The otel catalog's root module: --module . selects it, --image names the image.
        otel = ['maven-image', '--project', str(PROJECTS_DIR / 'otel-example-quarkus.json'), '--module', '.',
                '--base-image', base, '--registry-address', '10.96.200.50:5000', '--revision', SHA]
        with self.assertRaisesRegex(ValueError, 'one lowercase path segment'):
            runner.main(otel)
        rendered = []
        with patch.object(runner, 'connect', side_effect=lambda *a, **k: rendered.append(1) or (_ for _ in ()).throw(ValueError('connect'))):
            with self.assertRaisesRegex(ValueError, 'connect'):
                runner.main(otel + ['--image', 'otel-example-quarkus'])
        self.assertEqual(rendered, [1], 'the root module run renders before any cluster access')

    def test_image_run_on_the_internal_registry_takes_its_base_and_host_only_on_openshift(self):
        selection = runner.image_selection('internal', 'ai-sdlc-production', 'openshift')
        registry = 'image-registry.openshift-image-registry.svc:5000/ai-sdlc-production'
        self.assertEqual(selection['registry'], registry)
        base = registry + '/superheroes-jvm-base@sha256:' + 'b' * 64
        run = runner.maven_image('a/b', SHA, 'rest-villains', base, 'image-registry.openshift-image-registry.svc:5000',
                                 selection=selection)
        self.assertEqual({p['name']: p['value'] for p in run['spec']['params'] if p['name'] in ('base-image', 'registry-address')},
                         {'base-image': base, 'registry-address': 'image-registry.openshift-image-registry.svc:5000'})
        for bad_base, bad_address in ((runner.DELIVERY_REGISTRY + '/superheroes-jvm-base@sha256:' + 'b' * 64,
                                       'image-registry.openshift-image-registry.svc:5000'),
                                      (registry.replace('ai-sdlc-production', 'other') + '/base@sha256:' + 'b' * 64,
                                       'image-registry.openshift-image-registry.svc:5000'),
                                      (registry + '/base:1', 'image-registry.openshift-image-registry.svc:5000'),
                                      (base, '10.96.200.50:5000'), (base, '')):
            with self.assertRaises(ValueError, msg=(bad_base, bad_address)):
                runner.maven_image('a/b', SHA, 'rest-villains', bad_base, bad_address, selection=selection)
        with self.assertRaisesRegex(ValueError, 'requires --platform openshift'):
            runner.image_selection('internal', 'ai-sdlc-production', 'kind')
        with self.assertRaises(ValueError):
            runner.image_selection('external')
        # The zot selection is the default, unchanged.
        zot_base = runner.DELIVERY_REGISTRY + '/superheroes-jvm-base@sha256:' + 'b' * 64
        self.assertEqual(runner.maven_image('a/b', SHA, 'rest-villains', zot_base, '10.96.200.50:5000'),
                         runner.maven_image('a/b', SHA, 'rest-villains', zot_base, '10.96.200.50:5000',
                                            selection=runner.image_selection()))
        good = registry + '/rest-villains@sha256:' + 'c' * 64
        observed = {'succeeded': True, 'commit': SHA, 'image': good, 'summary': {'module': 'rest-villains', 'mavenExitCode': 0}}
        self.assertTrue(runner.passed(observed, SHA, registry))
        self.assertFalse(runner.passed(observed, SHA), 'the zot run refuses an integrated registry image')
        self.assertFalse(runner.passed(dict(observed, image=runner.DELIVERY_REGISTRY + '/rest-villains@sha256:' + 'c' * 64),
                                       SHA, registry))
        cli = ['maven-image', '--project', str(PROJECT), '--module', 'rest-villains', '--base-image', base, '--revision', SHA,
               '--delivery-registry', 'internal', '--platform', 'openshift']
        args = argparse.Namespace(pipeline='maven-image', delivery_registry='internal', delivery_namespace='ai-sdlc-production',
                                  platform='openshift')
        self.assertEqual(runner.image_registry(args), registry)
        with patch.object(runner, 'connect', side_effect=ValueError('connect')) as connect:
            with self.assertRaisesRegex(ValueError, 'connect'):
                runner.main(cli)
            connect.assert_called_once_with('ai-sdlc', 'openshift')
        with self.assertRaisesRegex(ValueError, 'requires --platform openshift'):
            runner.main(cli[:-2])
        with self.assertRaisesRegex(ValueError, 'integrated registry host'):
            runner.main(cli + ['--registry-address', '10.96.200.50:5000'])
        with self.assertRaisesRegex(ValueError, 'maven-image only'):
            runner.main(['maven-build-test', '--revision', SHA, '--delivery-registry', 'internal'])

    def test_audit_run_binds_its_pipeline_inputs_and_passes_when_complete(self):
        run = runner.dependency_audit('a/b', SHA, 'maven', 'rest-villains')
        pipeline = by_kind('Pipeline')['ai-sdlc-dependency-audit']['spec']
        self.assertEqual({p['name'] for p in run['spec']['params']}, {p['name'] for p in pipeline['params']})
        self.assertNotIn('taskRunSpecs', run['spec'])
        for bad in (('pip', 'x', ''), ('npm', '.', ''), ('maven', 'x', 'https://r.example/'), ('npm', 'x', 'https://evil.example/')):
            with self.assertRaises(ValueError):
                runner.dependency_audit('a/b', SHA, *bad)
        with self.assertRaises(ValueError):
            runner.dependency_audit('a/b', SHA, 'maven', 'x', '', 'https://deps.dev/maven2')
        base = ['dependency-audit', '--project', str(PROJECT), '--revision', SHA]
        with self.assertRaisesRegex(ValueError, 'Maven module'):
            runner.main(base + ['--ecosystem', 'maven', '--directory', 'ui-super-heroes/src/main/webui'])
        with self.assertRaisesRegex(ValueError, 'npm directory'):
            runner.main(base + ['--ecosystem', 'npm', '--directory', 'rest-villains'])
        # Without a catalog the target is only validated, never looked up.
        args = runner.argparse.Namespace(pipeline='dependency-audit', repository='a/b', revision=SHA, ecosystem='maven',
                                         directory='m', registry_url='', maven_mirror_url='', sandbox=False, runtime_class='ai-sdlc-offline')
        self.assertEqual(runner.render_from_args(args, None)['spec']['pipelineRef'], {'name': 'ai-sdlc-dependency-audit'})
        observed = {'succeeded': True, 'commit': SHA, 'summary': {'complete': True, 'vulnerable': 3}}
        self.assertTrue(runner.passed(observed, SHA), 'findings are output, not failure')
        self.assertFalse(runner.passed(dict(observed, summary={'complete': False}), SHA))

    def test_browser_modules_run_the_browser_pipelines(self):
        # A catalog module with "browser": true runs build-test (sandboxed)
        # and the cache fill in their -browser pipelines.
        project = runner.load_project(PROJECT)
        self.assertEqual({n for n, m in project['modules'].items() if m.get('browser')}, {'rest-villains', 'rest-heroes'})
        for name in ('rest-villains', 'rest-heroes'):
            self.assertNotIn('UIResource', ' '.join(project['modules'][name]['mavenArgs']), 'the UI tests run')
        build = runner.maven_build_test('a/b', SHA, 'm', ['postgres'], ['-Dtest=!*IT'], 'ai-sdlc-offline', browser=True)
        deps = runner.maven_dependencies('a/b', SHA, 'm', ['postgres'], [], browser=True)
        for run, name in ((build, 'ai-sdlc-maven-build-test-browser'), (deps, 'ai-sdlc-maven-dependencies-browser')):
            pipeline = by_kind('Pipeline')[name]['spec']
            self.assertEqual(run['spec']['pipelineRef'], {'name': name})
            self.assertEqual(run['metadata']['labels']['ai-sdlc.io/pipeline'], name)
            self.assertEqual({p['name'] for p in run['spec']['params']}, {p['name'] for p in pipeline['params']})
        self.assertEqual(build['spec']['taskRunSpecs'][0]['pipelineTaskName'], 'build-test')
        self.assertEqual(build['spec']['taskRunSpecs'][0]['podTemplate']['runtimeClassName'], 'ai-sdlc-offline')
        self.assertIs(build['spec']['workspaces'][1]['persistentVolumeClaim']['readOnly'], True)
        self.assertNotIn('readOnly', deps['spec']['workspaces'][1]['persistentVolumeClaim'])
        self.assertNotIn('taskRunSpecs', deps['spec'], 'the fill fetches; the offline sandbox has no network')
        with self.assertRaisesRegex(ValueError, 'browser'):
            runner.maven_build_test('a/b', SHA, 'm', ['none'], [], browser='yes')
        # From the catalog: the browser module takes the browser variants.
        args = runner.argparse.Namespace(pipeline='maven-build-test', repository=None, revision=SHA, module='rest-heroes',
                                         services=None, maven_arg=None, allow_unverified=False, runtime_class='ai-sdlc-offline')
        rendered = runner.render_from_args(args, project)
        self.assertEqual(rendered['spec']['pipelineRef'], {'name': 'ai-sdlc-maven-build-test-browser'})
        self.assertEqual({p['name']: p['value'] for p in rendered['spec']['params']}['maven-args'], project['modules']['rest-heroes']['mavenArgs'])
        args.pipeline, args.maven_mirror_url = 'maven-dependencies', ''
        self.assertEqual(runner.render_from_args(args, project)['spec']['pipelineRef'], {'name': 'ai-sdlc-maven-dependencies-browser'})
        # A module without the key keeps the plain pipelines.
        plain = copy.deepcopy(project)
        del plain['modules']['rest-heroes']['browser']
        self.assertEqual(runner.render_from_args(args, plain)['spec']['pipelineRef'], {'name': 'ai-sdlc-maven-dependencies'})
        # The image build is unaffected: it packages without tests.
        args.pipeline, args.base_image, args.registry_address = 'maven-image', runner.DELIVERY_REGISTRY + '/base@sha256:' + 'b' * 64, '10.96.200.50:5000'
        self.assertEqual(runner.render_from_args(args, project)['spec']['pipelineRef'], {'name': 'ai-sdlc-maven-image'})

    def test_every_committed_catalog_loads_and_the_otel_catalog_has_one_root_module(self):
        for path in sorted(PROJECTS_DIR.glob('*.json')):
            runner.load_project(path)
        otel = runner.load_project(PROJECTS_DIR / 'otel-example-quarkus.json')
        self.assertEqual(otel['repository'], 'os-santiago/otel-example-quarkus')
        self.assertEqual(list(otel['modules']), ['.'])
        self.assertEqual((otel['modules']['.']['status'], otel['modules']['.']['services']), ('supported', ['none']))
        # The cache fill and build-test take the root directory itself.
        args = runner.argparse.Namespace(pipeline='maven-dependencies', repository=None, revision=SHA, module='.',
                                         services=None, maven_arg=None, allow_unverified=False, maven_mirror_url='',
                                         runtime_class='ai-sdlc-offline')
        fill = runner.render_runs(args, otel)
        self.assertEqual([{p['name']: p['value'] for p in r['spec']['params']}['module'] for r in fill], ['.'])

    def test_catalog_browser_key_is_a_boolean(self):
        for value in ('true', 1, None, []):
            with tempfile.TemporaryDirectory() as directory:
                project = json.loads(PROJECT.read_text())
                project['modules']['rest-villains']['browser'] = value
                path = Path(directory) / 'p.json'
                path.write_text(json.dumps(project))
                with self.assertRaisesRegex(ValueError, 'Invalid module entry', msg=value):
                    runner.load_project(path)

    def test_dependencies_and_npm_runs_bind_their_pipeline_inputs(self):
        deps = runner.maven_dependencies('a/b', SHA, 'm', ['postgres'], [], mirror_url='http://dependency-proxy.ai-sdlc-dependencies.svc/maven2')
        self.assertEqual(deps['spec']['workspaces'][1], {'name': 'maven-cache', 'persistentVolumeClaim': {'claimName': tekton.cache_claim('a/b')}})
        npm = runner.npm_lock_update('a/b', SHA, 'ui/web', 'update', ['vite', '@scope/pkg'])
        for run, name in ((deps, 'ai-sdlc-maven-dependencies'), (npm, 'ai-sdlc-npm-lock-update')):
            pipeline = by_kind('Pipeline')[name]['spec']
            self.assertEqual({p['name'] for p in run['spec']['params']}, {p['name'] for p in pipeline['params']})
            self.assertEqual({w['name'] for w in run['spec']['workspaces']}, {w['name'] for w in pipeline['workspaces'] if not w.get('optional')})
        self.assertEqual({p['name']: p['value'] for p in npm['spec']['params']}['packages'], ['vite', '@scope/pkg'])
        with self.assertRaisesRegex(ValueError, 'names'):
            runner.npm_lock_update('a/b', SHA, 'ui/web', 'update', ['vite@6.3.5'])

    def test_render_rejects_mutable_or_unsafe_inputs(self):
        good = ('os-santiago/x', SHA, 'app', ['none'], [])
        cases = [
            dict(revision='main'), dict(revision=SHA[:39]), dict(revision=SHA.upper()),
            dict(repository='x'), dict(repository='a/..'), dict(module='../x'), dict(module='/abs'),
            dict(services=['redis']), dict(services=['none', 'postgres']), dict(services=[]),
            dict(maven_args=['clean']), dict(maven_args=['-s', '/x']), dict(maven_args=['-Dmaven.repo.local=/x']),
            dict(maven_args=['-o']), dict(maven_args=['-Dx=$(id)']), dict(maven_args=['-Da=b c']), dict(maven_args=['-D'] * 40),
        ]
        names = ('repository', 'revision', 'module', 'services', 'maven_args')
        for case in cases:
            values = dict(zip(names, good), **case)
            with self.assertRaises(ValueError, msg=case):
                runner.maven_build_test(*(values[n] for n in names))
        with self.assertRaises(ValueError):
            runner.maven_dependencies(*good, mirror_url='file:///etc')
        with self.assertRaises(ValueError):
            runner.maven_build_test(*good, runtime_class='Bad Class')
        for directory, mode, packages in (('.', 'update', ['vite']), ('w', 'update', []), ('w', 'audit-fix', ['vite']),
                                          ('w', 'update', ['vite; rm']), ('w', 'install', ['vite'])):
            with self.assertRaises(ValueError, msg=(directory, mode, packages)):
                runner.npm_lock_update('a/b', SHA, directory, mode, packages)

    def test_catalog_gates_modules_directories_and_repository(self):
        project = runner.load_project(PROJECT)
        self.assertEqual(project['repository'], 'os-santiago/quarkus-super-heroes')
        self.assertEqual({n for n, m in project['modules'].items() if m['status'] == 'supported'}, {'rest-villains', 'rest-heroes'})
        self.assertEqual(project['npmDirectories'], ['ui-super-heroes/src/main/webui'])
        base = ['maven-build-test', '--project', str(PROJECT), '--revision', SHA]
        with self.assertRaisesRegex(ValueError, 'pending'):
            runner.main(base + ['--module', 'rest-fights'])
        with self.assertRaisesRegex(ValueError, 'unverified'):
            runner.main(base + ['--module', 'rest-narration'])
        with self.assertRaisesRegex(ValueError, 'differs'):
            runner.main(base + ['--repository', 'a/b', '--module', 'rest-villains'])
        with self.assertRaisesRegex(ValueError, 'not in the project catalog'):
            runner.main(['npm-lock-update', '--project', str(PROJECT), '--revision', SHA, '--directory', 'other', '--package', 'vite'])

    def test_dependencies_only_from_the_current_base_branch_head(self):
        with patch.object(runner, 'base_head', return_value='0' * 40):
            with self.assertRaisesRegex(ValueError, 'base-branch head'):
                runner.main(['maven-dependencies', '--project', str(PROJECT), '--revision', SHA, '--module', 'rest-villains'])
        with self.assertRaisesRegex(ValueError, 'catalog'):
            runner.main(['maven-dependencies', '--repository', 'a/b', '--revision', SHA])

    def test_browser_module_fills_the_cache_plain_then_browser(self):
        # maven-image packages a browser module offline in the Maven image,
        # whose Maven binds other default plugin versions than the Playwright
        # image's: the cache needs both fills, the plain one first.
        def fill(module, created_ok=True, passes=(True, True), wait=600):
            created, names = [], iter(['run-1', 'run-2'])

            def fake_run(argv, **kwargs):
                if 'configmap' in argv:  # the installed storage class: none
                    return Mock(returncode=0, stdout='', stderr='')
                created.append(json.loads(kwargs['input']))
                return Mock(returncode=0 if created_ok else 1, stdout=json.dumps({'metadata': {'name': next(names)}}), stderr='refused')
            outcomes = iter(passes)

            def fake_wait(kubectl, name, seconds):
                ok = next(outcomes)
                return {'succeeded': True, 'commit': SHA, 'summary': {'mavenExitCode': 0 if ok else 1}, 'pipelineRun': name}
            argv = ['maven-dependencies', '--project', str(PROJECT), '--module', module] + (['--wait', str(wait)] if wait else [])
            out = io.StringIO()
            with patch.object(runner, 'base_head', return_value=SHA), patch.object(runner, 'connect', return_value=['kubectl']), \
                 patch.object(runner, 'run', side_effect=fake_run), patch.object(runner, 'wait', side_effect=fake_wait), \
                 contextlib.redirect_stdout(out), contextlib.redirect_stderr(io.StringIO()):
                code = runner.main(argv)
            return code, [c['spec']['pipelineRef']['name'] for c in created], out.getvalue()

        code, pipelines, out = fill('rest-heroes')
        self.assertEqual((code, pipelines), (0, ['ai-sdlc-maven-dependencies', 'ai-sdlc-maven-dependencies-browser']))
        report = json.loads(out)
        self.assertIs(report['passed'], True)
        self.assertEqual([r['pipelineRun'] for r in report['runs']], ['run-1', 'run-2'])
        # A failed plain fill stops before the browser fill.
        code, pipelines, out = fill('rest-heroes', passes=(False,))
        self.assertEqual((code, pipelines, json.loads(out)['passed']), (1, ['ai-sdlc-maven-dependencies'], False))
        # A failed browser fill fails the whole fill.
        code, pipelines, _ = fill('rest-heroes', passes=(True, False))
        self.assertEqual((code, len(pipelines)), (1, 2))
        # Two fills of one cache run one after the other, so --wait is required.
        with self.assertRaisesRegex(ValueError, '--wait'):
            fill('rest-heroes', wait=0)
        # A module without the key fills once, with the plain pipeline.
        project = json.loads(PROJECT.read_text())
        del project['modules']['rest-heroes']['browser']
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'p.json'
            path.write_text(json.dumps(project))
            args = runner.argparse.Namespace(pipeline='maven-dependencies', repository=None, revision=SHA, module='rest-heroes',
                                             services=None, maven_arg=None, allow_unverified=False, runtime_class='ai-sdlc-offline',
                                             maven_mirror_url='')
            self.assertEqual([r['spec']['pipelineRef']['name'] for r in runner.render_runs(args, runner.load_project(path))],
                             ['ai-sdlc-maven-dependencies'])
            # Build-test of a browser module stays one run, in the browser pipeline.
            args.pipeline = 'maven-build-test'
            self.assertEqual([r['spec']['pipelineRef']['name'] for r in runner.render_runs(args, runner.load_project(PROJECT))],
                             ['ai-sdlc-maven-build-test-browser'])

    def test_wait_reports_terminal_result_and_bounds_polling(self):
        done = {'metadata': {'name': 'x', 'namespace': 'ai-sdlc-ci', 'uid': 'u'},
                'status': {'conditions': [{'type': 'Succeeded', 'status': 'True', 'reason': 'Succeeded'}],
                           'results': [{'name': 'commit', 'value': SHA},
                                       {'name': 'summary', 'value': '{"tests":94,"failures":0}'}]}}
        running = {'metadata': {'name': 'x'}, 'status': {'conditions': [{'type': 'Succeeded', 'status': 'Unknown'}]}}
        with patch.object(runner, 'run', side_effect=[Mock(returncode=0, stdout=json.dumps(running)),
                                                     Mock(returncode=1, stdout=''),
                                                     Mock(returncode=0, stdout=json.dumps(done))]):
            observed = runner.wait(['kubectl'], 'x', 100, sleep=Mock(), clock=Mock(return_value=0))
        self.assertEqual((observed['succeeded'], observed['commit'], observed['summary']['tests']), (True, SHA, 94))
        with patch.object(runner, 'run', return_value=Mock(returncode=0, stdout=json.dumps(running))) as calls, \
             self.assertRaisesRegex(ValueError, 'cancelled'):
            runner.wait(['kubectl'], 'x', 5, sleep=Mock(), clock=Mock(side_effect=[0, 1, 10]))
        cancel = calls.call_args.args[0]
        self.assertEqual(cancel[1:3], ['patch', 'pipelinerun.tekton.dev'])
        self.assertIn('{"spec":{"status":"Cancelled"}}', cancel)

    def test_wait_survives_slow_reads_and_reports_unconfirmed_cancellation(self):
        running = {'metadata': {'name': 'x'}, 'status': {'conditions': [{'type': 'Succeeded', 'status': 'Unknown'}]}}
        responses = [subprocess.TimeoutExpired('kubectl', 60), Mock(returncode=0, stdout=json.dumps(running)), Mock(returncode=1, stdout='')]
        with patch.object(runner, 'run', side_effect=responses), \
             self.assertRaisesRegex(ValueError, 'NOT confirmed.*x'):
            runner.wait(['kubectl'], 'x', 5, sleep=Mock(), clock=Mock(side_effect=[0, 1, 10]))
        with patch.object(runner, 'run', side_effect=subprocess.TimeoutExpired('kubectl', 60)):
            self.assertFalse(runner.cancel(['kubectl'], 'x'))

    def test_cache_claim_ignores_repository_case(self):
        upper = runner.maven_build_test('OS-Santiago/Quarkus-Super-Heroes', SHA, 'm', ['none'], [])
        self.assertEqual(upper['spec']['workspaces'][1]['persistentVolumeClaim']['claimName'],
                         tekton.cache_claim('os-santiago/quarkus-super-heroes'))

    def test_main_checks_the_task_limit_before_creating_a_sandboxed_run(self):
        class Checked(Exception):
            pass
        with patch.object(runner, 'connect', return_value=['kubectl']), \
             patch.object(runner, 'require_runtime_class'), \
             patch.object(runner, 'sandbox_ready', side_effect=Checked) as ready, \
             patch.object(runner, 'run', side_effect=AssertionError('no run is created before the check')):
            with self.assertRaises(Checked):
                runner.main(['maven-build-test', '--cluster', 'c', '--repository', 'os-santiago/quarkus-super-heroes',
                             '--revision', SHA, '--module', 'rest-villains'])
        self.assertEqual(ready.call_args.args, ('c', 768))

    def test_sandboxed_runs_require_the_raised_task_limit(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory, 'ai-sdlc/c')
            state.mkdir(parents=True)
            state.joinpath('ownership.json').write_text('{"provider": "podman"}')
            with patch.dict('os.environ', {'XDG_STATE_HOME': directory}):
                for shown, ok in (('1024', True), ('infinity', True), ('629145', True), ('307', False), ('', False)):
                    run = Mock(return_value=Mock(stdout=shown + '\n'))
                    if ok:
                        runner.sandbox_ready('c', 1024, run=run)
                    else:
                        with self.assertRaisesRegex(ValueError, 're-run ./install.sh sandbox'):
                            runner.sandbox_ready('c', 1024, run=run)
                self.assertEqual(run.call_args.args[0][:3], ['podman', 'exec', 'c-control-plane'])

    def test_every_ready_node_must_have_the_raised_task_limit(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory, 'ai-sdlc/c')
            state.mkdir(parents=True)
            state.joinpath('ownership.json').write_text('{"provider": "podman"}')
            with patch.dict('os.environ', {'XDG_STATE_HOME': directory}):
                def run(args, **_kwargs):
                    if args[:2] == ['kubectl', 'get']:
                        return Mock(stdout='node/c-worker\nnode/c-worker2\n')
                    return Mock(stdout=shown[args[2]] + '\n')
                shown = {'c-worker': '3072', 'c-worker2': '3072'}
                runner.sandbox_ready('c', 768, run=run, kubectl=['kubectl'])
                shown['c-worker2'] = '307'
                with self.assertRaisesRegex(ValueError, 'c-worker2 still caps'):
                    runner.sandbox_ready('c', 768, run=run, kubectl=['kubectl'])
                foreign = Mock(return_value=Mock(stdout='node/other-worker\n'))
                with self.assertRaisesRegex(ValueError, 'not a node of this kind cluster'):
                    runner.sandbox_ready('c', 768, run=foreign, kubectl=['kubectl'])
                # An install from before the label: the single node.
                old = Mock(return_value=Mock(stdout='3072\n'))
                old.side_effect = lambda args, **_k: Mock(stdout='' if args[0] == 'kubectl' else '3072\n')
                runner.sandbox_ready('c', 768, run=old, kubectl=['kubectl'])
                self.assertEqual(old.call_args.args[0][:3], ['podman', 'exec', 'c-control-plane'])

    def test_admission_admits_only_the_exact_ci_worker_placement(self):
        rules = ' '.join(v['expression'] for v in by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelineruns']['spec']['validations'])
        self.assertIn("object.spec.taskRunTemplate.podTemplate.nodeSelector == {'ai-sdlc.io/ci-node': 'true'}", rules)
        self.assertNotIn("'ai-sdlc.io/node-role': 'sandbox'", rules, 'the default policy admits only the CI worker')
        # Shared storage rewrites the one placement: each mode admits only its own.
        shared = tekton.shared_placement(copy.deepcopy([by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelineruns']]))
        shared_rules = ' '.join(v['expression'] for v in shared[0]['spec']['validations'])
        self.assertIn("object.spec.taskRunTemplate.podTemplate.nodeSelector == {'ai-sdlc.io/node-role': 'sandbox'}", shared_rules)
        self.assertNotIn("'ai-sdlc.io/ci-node'", shared_rules)
        self.assertEqual(kind_nodes_module().tekton_pod_template(True)['nodeSelector'], {'ai-sdlc.io/node-role': 'sandbox'})
        with self.assertRaises(ValueError):
            tekton.shared_placement(shared)
        self.assertIn("object.spec.taskRunTemplate.podTemplate.tolerations == [{'key': 'ai-sdlc.io/sandbox', 'operator': 'Equal', "
                      "'value': 'true', 'effect': 'NoSchedule'}]", rules)
        import kind_nodes
        self.assertEqual(kind_nodes.tekton_pod_template(), {'nodeSelector': {'ai-sdlc.io/ci-node': 'true'}, 'tolerations': [
            {'key': 'ai-sdlc.io/sandbox', 'operator': 'Equal', 'value': 'true', 'effect': 'NoSchedule'}]},
            'the installer template and the admitted values must stay identical')
        # Per-task overrides still allow no placement fields.
        self.assertIn("s.podTemplate.all(k, k in ['automountServiceAccountToken', 'securityContext', 'runtimeClassName', 'priorityClassName', "
                      "'dnsPolicy', 'dnsConfig'])", rules)

    def test_admission_requires_the_sandbox_for_build_test(self):
        rules = ' '.join(v['expression'] for v in by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelineruns']['spec']['validations'])
        self.assertIn("s.pipelineTaskName == 'build-test'", rules)
        self.assertIn("s.podTemplate.runtimeClassName == 'ai-sdlc-offline'", rules)

    def test_a_run_passes_only_with_success_the_requested_commit_and_exit_code_zero(self):
        ok = {'succeeded': True, 'commit': SHA, 'summary': {'mavenExitCode': 0}}
        self.assertTrue(runner.passed(ok, SHA))
        self.assertTrue(runner.passed(dict(ok, summary={'npmExitCode': 0}), SHA))
        for bad in (dict(ok, succeeded=False), dict(ok, commit='0' * 40), dict(ok, commit=None),
                    dict(ok, summary={'mavenExitCode': 1}), dict(ok, summary=None), dict(ok, summary={'mavenExitCode': '0'})):
            self.assertFalse(runner.passed(bad, SHA), bad)



class RunToolPlatformTests(unittest.TestCase):
    """tools/tekton_ci_run.py --platform openshift (#1141 O10)."""

    def test_kind_runs_are_unchanged_and_openshift_runs_carry_no_fixed_identity(self):
        rendered = runner.maven_build_test('os-santiago/quarkus-super-heroes', SHA, 'rest-villains', ['none'], [], 'kata')
        self.assertIs(runner.for_platform(rendered, 'kind'), rendered)
        self.assertEqual(rendered['spec']['taskRunTemplate']['podTemplate']['securityContext'], runner.POD_SECURITY)
        openshift = runner.for_platform(rendered, 'openshift')
        templates = [openshift['spec']['taskRunTemplate']['podTemplate']] + [t['podTemplate'] for t in openshift['spec']['taskRunSpecs']]
        for template in templates:
            self.assertEqual(template['securityContext'], {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}})
        self.assertEqual(openshift['spec']['taskRunSpecs'][0]['podTemplate']['runtimeClassName'], 'kata')
        self.assertEqual(rendered['spec']['taskRunTemplate']['podTemplate']['securityContext'], runner.POD_SECURITY,
                         'the kind rendering is not modified in place')
        with self.assertRaises(ValueError):
            runner.for_platform(rendered, 'konflux')

    def test_openshift_main_uses_the_openshift_record_and_skips_kind_node_checks(self):
        created = []

        def fake_run(command, **kwargs):
            if 'configmap' in command:  # the installed storage class: none
                return Mock(returncode=0, stdout='', stderr='')
            created.append(json.loads(kwargs['input']))
            return Mock(returncode=0, stdout=json.dumps({'metadata': {'name': 'run-1'}}), stderr='')
        with patch.object(runner, 'connect', return_value=['kubectl']) as connect, \
             patch.object(runner, 'require_runtime_class') as runtime_class, \
             patch.object(runner, 'sandbox_ready', side_effect=AssertionError('kind node check on OpenShift')), \
             patch.object(runner, 'run', side_effect=fake_run), \
             contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(runner.main(['maven-build-test', '--cluster', 'c', '--platform', 'openshift', '--runtime-class', 'kata',
                                          '--repository', 'os-santiago/quarkus-super-heroes', '--revision', SHA, '--module', 'rest-villains']), 0)
        self.assertEqual(connect.call_args.args, ('c', 'openshift'))
        self.assertEqual(runtime_class.call_args.args, (['kubectl'], 'kata'))
        self.assertNotIn('runAsUser', json.dumps(created))

    def test_openshift_connect_refuses_a_different_cluster(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory, 'ai-sdlc/c')
            state.mkdir(parents=True)
            state.joinpath('openshift-ownership.json').write_text(json.dumps(
                {'cluster': 'c', 'platform': 'openshift', 'context': 'admin', 'clusterUID': 'uid-1'}))
            import install
            with patch.dict('os.environ', {'XDG_STATE_HOME': directory}), \
                 patch.object(install, 'tools', return_value={'kubectl': 'kubectl'}):
                with patch.object(runner, 'run', return_value=Mock(stdout='uid-1\n')) as run:
                    kubectl = runner.connect('c', 'openshift')
                self.assertEqual(kubectl[-2:], ['--context', 'admin'])
                self.assertIn('kube-system', run.call_args.args[0])
                with patch.object(runner, 'run', return_value=Mock(stdout='uid-2\n')), \
                     self.assertRaisesRegex(ValueError, 'differs from the installation record'):
                    runner.connect('c', 'openshift')


UPDATE_TOOL = Path(__file__).resolve().parent / 'maven_update.py'
UPDATE_POM = '''<?xml version="1.0" encoding="UTF-8"?>
<project>
  <modelVersion>4.0.0</modelVersion>
  <groupId>org.example</groupId>
  <artifactId>app</artifactId>
  <version>1.0.0</version>
  <dependencies>
    <!-- kept byte for byte -->
    <dependency>
      <groupId>com.example</groupId>
      <artifactId>lib</artifactId>
      <version>1.2.3</version>
    </dependency>
  </dependencies>
</project>
'''


def update_plan(module='.', to='1.2.4', source='1.2.3'):
    """The canonical plan JSON of a one-edit dependency marker."""
    import maven_update
    line = maven_update.render_marker(module, [{'kind': 'dependency', 'coordinates': 'com.example:lib', 'from': source, 'to': to}])
    return line[len(maven_update.MARKER_PREFIX):-len(maven_update.MARKER_SUFFIX)]


def run_python_step(text, env):
    """Run a reviewed #!/usr/bin/env python3 step script."""
    return subprocess.run(['python3', '-I', '-c', text], env=dict(env, PATH='/usr/local/bin:/usr/bin:/bin'),
                          capture_output=True, text=True, timeout=60)


class MavenUpdateTaskTests(unittest.TestCase):
    """The deterministic Maven update (#1570 stage 2): edit, then verify through the repository manager."""

    def test_edit_step_embeds_the_editor_byte_for_byte(self):
        script = step('maven-update', 'edit')['script']
        start = script.index("<<'PY'\n") + len("<<'PY'\n")
        embedded = script[start:script.index('\nPY\n', start) + 1]
        self.assertEqual(embedded, UPDATE_TOOL.read_text(), 'the task embeds tools/maven_update.py unchanged')
        self.assertNotIn('$(', embedded, 'Tekton would substitute it')

    def test_task_and_pipeline_shape(self):
        task = by_kind('Task')['maven-update']
        spec = task['spec']
        self.assertEqual(task['metadata']['labels']['ai-sdlc.io/ci-egress'], 'repository-manager')
        self.assertEqual([s['name'] for s in spec['steps']], ['edit', 'egress-gate', 'maven', 'summarize'])
        steps = {s['name']: s for s in spec['steps']}
        self.assertNotIn('onError', steps['edit'], 'an editor crash fails the task: no summary without a result')
        self.assertNotIn('onError', steps['egress-gate'], 'a failed gate stops the task before Maven')
        self.assertEqual(steps['maven']['onError'], 'continue', 'the summary step must still publish a result')
        # The same gate and test services as the other Maven tasks.
        self.assertEqual(steps['egress-gate'], step('maven-dependencies', 'egress-gate'))
        self.assertEqual(spec['sidecars'], by_kind('Task')['maven-dependencies']['spec']['sidecars'])
        self.assertEqual(steps['maven']['image'], tekton.STEP_IMAGE_REFERENCE, 'the reviewed step image (Maven, or the browser image)')
        self.assertEqual({w['name']: w.get('readOnly') for w in spec['workspaces']},
                         {'source': None, 'maven-cache': True, 'maven-settings': True})
        # No credential of any kind: no Secret volume, no valueFrom.
        self.assertNotIn('secret', json.dumps(spec).lower().replace('no credential', ''))
        for _, container in containers(task):
            self.assertFalse([e for e in container.get('env', []) if 'valueFrom' in e], container['name'])
        # Audit M3: only edit (read-write) and summarize (read-only) mount the
        # protected editor result; code the maven step runs cannot rewrite it.
        mounts = {n: [m for m in st.get('volumeMounts', []) if m['name'] == 'edit-result'] for n, st in steps.items()}
        self.assertEqual(mounts, {'edit': [{'name': 'edit-result', 'mountPath': '/edit-result'}], 'egress-gate': [], 'maven': [],
                                  'summarize': [{'name': 'edit-result', 'mountPath': '/edit-result', 'readOnly': True}]})
        self.assertNotIn('edit-result', json.dumps(spec['stepTemplate']))
        self.assertNotIn('edit-result', json.dumps(spec['sidecars']))
        self.assertIn("os.environ['EDIT_RESULT'], 'result.json'", steps['summarize']['script'])
        self.assertNotIn("os.path.join(output, 'result.json')", steps['summarize']['script'])
        maven = steps['maven']['script']
        self.assertIn('"-Dmaven.repo.local=$HOME/repository"', maven, 'a private local repository')
        self.assertIn('"-Dmaven.repo.local.tail=$CACHE/repository"', maven, 'the shared cache only as a read-only tail')
        self.assertNotIn('failure.ignore=true', maven, 'test failures fail the verify')
        self.assertIn('-s "$MAVEN_SETTINGS_FILE"', maven)
        self.assertEqual({e['name']: e['value'] for e in steps['maven']['env']}['MAVEN_SETTINGS_FILE'],
                         '$(workspaces.maven-settings.path)/settings.xml')
        pipeline = by_kind('Pipeline')['ai-sdlc-maven-update']['spec']
        self.assertEqual([(t['name'], t['taskRef']['name']) for t in pipeline['tasks']],
                         [('checkout', 'source-checkout'), ('update', 'maven-update')])
        self.assertEqual({w['name'] for w in pipeline['workspaces']}, {'source', 'maven-cache', 'maven-settings'})
        self.assertEqual({r['name']: r['value'] for r in pipeline['results']},
                         {'commit': '$(tasks.checkout.results.commit)', 'summary': '$(tasks.update.results.summary)'})

    def edit(self, directory, plan, module='.', pom=UPDATE_POM):
        source = Path(directory, 'source')
        target = source if module == '.' else source / module
        target.mkdir(parents=True, exist_ok=True)
        (target / 'pom.xml').write_text(pom)
        script = isolated(step('maven-update', 'edit')['script'], directory)
        Path(directory, 'edit-result').mkdir(exist_ok=True)
        result = execute(script, {'SOURCE': str(source), 'OUTPUT': directory + '/out', 'MODULE': module, 'PLAN': plan,
                                  'PYTHONDONTWRITEBYTECODE': '1', 'EDIT_RESULT': directory + '/edit-result'})
        self.assertEqual(result.returncode, 0, result.stderr)
        # The protected copy the summary reads equals the workspace copy.
        self.assertEqual(Path(directory, 'edit-result/result.json').read_text(), Path(directory, 'out/result.json').read_text())
        return (json.loads(Path(directory, 'out/result.json').read_text()), Path(directory, 'out/pom.diff').read_bytes(),
                (target / 'pom.xml').read_text(), Path(directory, 'tmp/maven-update/verify').exists())

    def test_edit_applies_exactly_the_plan_and_arms_the_verify(self):
        with tempfile.TemporaryDirectory() as directory:
            result, diff, pom, verify = self.edit(directory, update_plan())
            self.assertTrue(result['applied'], result)
            self.assertIs(verify, True)
            self.assertEqual(pom, UPDATE_POM.replace('<version>1.2.3</version>', '<version>1.2.4</version>'))
            self.assertEqual(result['diffSHA256'], hashlib.sha256(diff).hexdigest())
            self.assertEqual((result['refusal'], result['manifest']), (None, 'pom.xml'))
            self.assertIn(b'-      <version>1.2.3</version>\n+      <version>1.2.4</version>\n', diff)
        with tempfile.TemporaryDirectory() as directory:
            result, _, pom, verify = self.edit(directory, update_plan('app'), module='app')
            self.assertTrue(result['applied'], result)
            self.assertEqual((verify, result['manifest']), (True, 'app/pom.xml'))

    def test_edit_refusals_change_nothing_and_skip_the_verify(self):
        canonical = update_plan()
        cases = {
            'from-mismatch': (update_plan(source='1.2.2'), '.'),
            # The plan must be exactly the canonical marker JSON.
            'invalid-plan': (canonical.replace(',', ', ', 1), '.'),
        }
        invalid = [canonical.replace('"to":"1.2.4"', '"to":"1.2.4","to":"1.2.5"'),
                   canonical + '\n<!-- ai-sdlc-maven-update: ' + canonical + ' -->', canonical.replace('com.example', 'com.exámple'),
                   canonical.replace('1.2.4', '1.2.4-SNAPSHOT'), '', 'x' * 5000, '{}', canonical + ' ']
        with tempfile.TemporaryDirectory() as directory:
            for code, (plan, module) in cases.items():
                result, diff, pom, verify = self.edit(directory, plan, module)
                self.assertEqual((result['applied'], result['refusal'], diff, pom, verify), (False, code, b'', UPDATE_POM, False), code)
            for plan in invalid:
                result, diff, pom, verify = self.edit(directory, plan)
                self.assertEqual((result['applied'], result['refusal'], diff, pom, verify),
                                 (False, 'invalid-plan', b'', UPDATE_POM, False), plan[:80])
            # The plan must name the module parameter.
            result, _, pom, verify = self.edit(directory, update_plan('app'), module='.')
            self.assertEqual((result['refusal'], verify, pom), ('invalid-plan', False, UPDATE_POM))
            self.assertIn('module parameter', result['reason'])

    def maven(self, directory, args=(), module='app', exit_code=0, settings=True, verify=True):
        source = Path(directory, 'source', module)
        source.mkdir(parents=True, exist_ok=True)
        source.joinpath('pom.xml').write_text('<project/>')
        Path(directory, 'tmp/maven-update').mkdir(parents=True, exist_ok=True)
        flag = Path(directory, 'tmp/maven-update/verify')
        flag.touch() if verify else flag.unlink(missing_ok=True)
        Path(directory, 'tmp/maven-update/maven-started').unlink(missing_ok=True)
        Path(directory, 'bin').mkdir(exist_ok=True)
        Path(directory, 'bin/mvn').write_text('#!/bin/sh\nprintf "%%s\\n" "$@" > "$HOME/mvn-args"\n'
                                              'echo "basedir=$MAVEN_BASEDIR" >> "$HOME/mvn-args"\nexit %d\n' % exit_code)
        Path(directory, 'bin/mvn').chmod(0o755)
        Path(directory, 'home').mkdir(exist_ok=True)
        Path(directory, 'home/mvn-args').unlink(missing_ok=True)
        settings_file = Path(directory, 'settings/settings.xml')
        settings_file.parent.mkdir(exist_ok=True)
        settings_file.write_text('<settings/>') if settings else settings_file.unlink(missing_ok=True)
        script = isolated(step('maven-update', 'maven')['script'], directory)
        env = {'SOURCE': directory + '/source', 'HOME': directory + '/home', 'CACHE': directory + '/cache',
               'MODULE': module, 'SERVICES': 'none', 'MAVEN_SETTINGS_FILE': str(settings_file)}
        result = subprocess.run(['bash', '-c', script, 'maven'] + list(args), env=dict(env, PATH=directory + '/bin:/usr/local/bin:/usr/bin:/bin'),
                                capture_output=True, text=True, timeout=60)
        called = Path(directory, 'home/mvn-args')
        return result, called.read_text().split('\n') if called.exists() else None, \
            Path(directory, 'tmp/maven-update/maven-started').exists()

    def test_maven_verifies_through_the_manager_into_a_private_repository(self):
        with tempfile.TemporaryDirectory() as directory:
            result, args, started = self.maven(directory, list(runner.SPLIT_SWITCHES))
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIs(started, True)
            self.assertEqual(args[args.index('-s') + 1], directory + '/settings/settings.xml')
            self.assertIn('-Dmaven.repo.local=' + directory + '/home/repository', args)
            self.assertIn('-Dmaven.repo.local.tail=' + directory + '/cache/repository', args)
            self.assertIn('-Dmaven.repo.local.tail.ignoreAvailability=true', args)
            self.assertEqual(args[args.index('-Dmaven.multiModuleProjectDirectory=' + directory + '/source') + 1], 'verify')
            self.assertIn('basedir=' + directory + '/source', args)
            self.assertLess(args.index('-Dtest=!*IT'), args.index('verify'))
            self.assertFalse([a for a in args if 'ignore=true' in a and 'Availability' not in a], 'no ignored test failures')
            # Maven's exit code is the step's.
            result, _, started = self.maven(directory, exit_code=1)
            self.assertEqual((result.returncode, started), (1, True))

    def test_maven_does_not_run_for_a_refused_edit_or_unsafe_inputs(self):
        with tempfile.TemporaryDirectory() as directory:
            result, args, started = self.maven(directory, verify=False)
            self.assertEqual((result.returncode, args, started), (0, None, False), result.stderr)
            result, args, started = self.maven(directory, settings=False)
            self.assertEqual((result.returncode, args, started), (2, None, False))
            self.assertIn('ai-sdlc-maven-settings', result.stderr)
            for bad in ('-Dmaven.test.failure.ignore=true', '-DtestFailureIgnore=true', '-DskipTests', '-DskipITs=true',
                        '-Dmaven.test.skip=true', '-Dtest=Only', '-Dit.test=Only', '-s/tmp/x.xml', '-o', '-fother.xml',
                        '--settings=/x', '-Dmaven.repo.local=/x', 'verify', '-D$(id)', '-Da\nb', '-Dgroups=smoke',
                        '-DexcludedGroups=slow', '-Dsurefire.excludesFile=x', '-Dtest=!*IT,!Other', '-Dtest=!*ITX',
                        # The arguments are an allowlist (audit M2, L1): reactor, profile,
                        # failure-policy, rerun, engine and extension switches too.
                        '--fail-never', '-fn', '-N', '--non-recursive', '-pl', '-plapp', '--projects=app', '-rf', '-rfapp',
                        '-P!tests', '-Pci', '-f', '--file=other.xml', '-s', '-gs', '-o', '--offline', '-Dmaven.repo.local.tail=/x',
                        '-Dsurefire.excludeJUnit5Engines=junit-jupiter', '-Dsurefire.rerunFailingTestsCount=3',
                        '-Dfailsafe.includesFile=x', '-Dfailsafe.excludesFile=x', '-Dmaven.ext.class.path=/x.jar',
                        '-Dquarkus.log.level=INFO'):
                result, args, started = self.maven(directory, [bad])
                self.assertEqual((result.returncode, args, started), (2, None, False), bad)
            result, args, _ = self.maven(directory, list(runner.SPLIT_SWITCHES) + ['-Dtest=!*IT'])
            self.assertEqual((result.returncode, args), (2, None), 'at most the three split switches')
            # A repeated split switch is refused, as in the run tool (audit round 2, L2).
            result, args, _ = self.maven(directory, ['-Dtest=!*IT', '-Dtest=!*IT'])
            self.assertEqual((result.returncode, args), (2, None), 'a repeated switch')
            self.assertIn('repeated', result.stderr)
            # The catalog's reviewed Surefire/Failsafe split is accepted as is.
            split = ['-Dtest=!*IT', '-Dsurefire.failIfNoSpecifiedTests=false', '-Dfailsafe.failIfNoSpecifiedTests=false']
            result, args, _ = self.maven(directory, split)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertLess(args.index('-Dtest=!*IT'), args.index('verify'))
            # The root .mvn the launcher reads may not skip or ignore tests either.
            Path(directory, 'source/.mvn').mkdir()
            cases = [('maven.config', '-DskipTests=true\n'), ('jvm.config', '-Xmx1g -Dmaven.test.failure.ignore=true\n'),
                     ('maven.config', '-Dgroups=fast\n'), ('jvm.config', '-Dsurefire.excludeJUnit5Engines=junit-jupiter\n'),
                     ('jvm.config', '-Dmaven.ext.class.path=/x.jar\n'), ('jvm.config', '-Dmaven.repo.local=/tmp/r\n')]
            # Every token of maven.config gets the full switch refusal set
            # (audit M2): failure policy, POM, reactor, profiles, settings,
            # offline mode, local repository, reruns and engines.
            cases += [('maven.config', text) for text in (
                '--fail-never\n', '-fn\n', '-B\n-f empty/pom.xml\n', '--file=empty/pom.xml\n', '-N\n', '--non-recursive\n',
                '-o\n', '--offline\n', '-s .mvn/s.xml\n', '--settings=.mvn/s.xml\n', '-gs x\n', '-Dmaven.repo.local=/tmp/r\n',
                '-pl app\n', '--projects app\n', '-rf :app\n', '--resume-from=:app\n', '-P !tests\n', '-P-tests\n',
                '-Pci\n', '--activate-profiles=ci\n', '-am\n', '--fail-at-end\n', '-Dsurefire.rerunFailingTestsCount=2\n',
                '-Dfailsafe.excludesFile=x\n', '-ntp -T 1C --fail-never\n')]
            # A last token without a trailing newline is checked too.
            cases += [('maven.config', '-ntp --fail-never'), ('jvm.config', '-Xmx1g -DskipITs=true'),
                      ('maven.config', '-DskipTests')]
            # Maven 3.9 strips quotes from maven.config entries and the mvn
            # script evals jvm.config, so a token must be plain (audit round 2, M).
            cases += [('maven.config', text) for text in (
                '"--fail-never"\n', '"-f" other/pom.xml\n', '"-N"\n', '"-Pskip"\n', '"-o"\n', '"-s" .mvn/s.xml\n',
                "'--fail-never'\n", '-D"skipTests"\n', '-Dskip"Tests"=true\n', '-\\fn\n', '--fail-$x\n', '-DskipIT?=true\n')]
            cases += [('jvm.config', text) for text in (
                '-Xmx1g "-DskipITs=true"\n', "-Dskip'ITs'=true\n", '-Dskip${x}ITs=true\n', '-Dskip\\ITs=true\n',
                '-Dx=`id`\n', '-DskipIT*\n', '-Dx=a;b\n')]
            for name, text in cases:
                config = Path(directory, 'source/.mvn', name)
                config.write_text(text)
                result, args, started = self.maven(directory)
                self.assertEqual((result.returncode, args, started), (2, None, False), (name, text))
                config.write_text('-T 1C\n')  # control: an unrelated switch passes
                result, args, _ = self.maven(directory)
                self.assertEqual(result.returncode, 0, (name, result.stderr))
                config.unlink()
            # Realistic configs pass.
            Path(directory, 'source/.mvn/jvm.config').write_text(
                '-Xmx2g -XX:+UseG1GC\n--add-opens java.base/java.lang=ALL-UNNAMED -Dfile.encoding=UTF-8\n')
            Path(directory, 'source/.mvn/maven.config').write_text('-ntp\n-T 1C\n-Dstyle.color=always\n')
            result, args, _ = self.maven(directory)
            self.assertEqual(result.returncode, 0, result.stderr)
            Path(directory, 'source/.mvn/maven.config').unlink()
            # The 64 KiB bound (audit round 2, L3).
            at_bound = ('-D' + 'a' * 1021 + '\n') * 64
            self.assertEqual(len(at_bound), 65536)
            Path(directory, 'source/.mvn/jvm.config').write_text(at_bound)
            result, args, _ = self.maven(directory)
            self.assertEqual(result.returncode, 0, result.stderr)
            Path(directory, 'source/.mvn/jvm.config').write_text(at_bound + ' ')
            result, args, started = self.maven(directory)
            self.assertEqual((result.returncode, args, started), (2, None, False))
            self.assertIn('larger than 64 KiB', result.stderr)
            Path(directory, 'source/.mvn/jvm.config').unlink()
            # Core extensions load Maven code before the build (audit round 2, L4).
            for make in (lambda p: p.write_text('<extensions/>'), lambda p: p.symlink_to('/nonexistent')):
                extensions = Path(directory, 'source/.mvn/extensions.xml')
                make(extensions)
                result, args, started = self.maven(directory)
                self.assertEqual((result.returncode, args, started), (2, None, False))
                self.assertIn('extensions.xml', result.stderr)
                extensions.unlink()
            Path(directory, 'source/.mvn/jvm.config').symlink_to('/etc/hostname')
            result, args, _ = self.maven(directory)
            self.assertEqual((result.returncode, args), (2, None))
            Path(directory, 'source/.mvn/jvm.config').unlink()
            for module in ('../app', '/etc', 'app/../..', 'app\n../x', 'missing'):
                result = self.unsafe_module(directory, module)
                self.assertEqual(result.returncode, 2, module)
                self.assertFalse(Path(directory, 'home/mvn-args').exists(), module)
            outside = Path(directory, 'outside')
            outside.mkdir()
            outside.joinpath('pom.xml').write_text('<project/>')
            Path(directory, 'source/linked').symlink_to(outside)
            result = self.unsafe_module(directory, 'linked')
            self.assertEqual(result.returncode, 2)
            self.assertIn('crosses a symbolic link', result.stderr)

    def unsafe_module(self, directory, module):
        Path(directory, 'tmp/maven-update').mkdir(parents=True, exist_ok=True)
        Path(directory, 'tmp/maven-update/verify').touch()
        Path(directory, 'settings').mkdir(exist_ok=True)
        Path(directory, 'settings/settings.xml').write_text('<settings/>')
        script = isolated(step('maven-update', 'maven')['script'], directory)
        env = {'SOURCE': directory + '/source', 'HOME': directory + '/home', 'CACHE': directory + '/cache',
               'MODULE': module, 'SERVICES': 'none', 'MAVEN_SETTINGS_FILE': directory + '/settings/settings.xml'}
        return execute(script, env, directory + '/bin:')

    def summarize(self, directory, edit, code=None, started=True, reports=(), log='', child_reports=()):
        out = Path(directory, 'out')
        out.mkdir(exist_ok=True)
        # The workspace copy is repository-writable; the summary must read
        # only the edit step's protected copy (audit M3).
        out.joinpath('result.json').write_text(json.dumps({'applied': True, 'edits': [], 'diffSHA256': 'f' * 64, 'diffBytes': 1}))
        Path(directory, 'edit-result').mkdir(exist_ok=True)
        Path(directory, 'edit-result/result.json').write_text(json.dumps(edit))
        Path(directory, 'tmp/maven-update').mkdir(parents=True, exist_ok=True)
        flag = Path(directory, 'tmp/maven-update/maven-started')
        flag.touch() if started else flag.unlink(missing_ok=True)
        Path(directory, 'tmp/maven.log').write_text(log)
        Path(directory, 'exit-code').write_text('' if code is None else str(code))
        surefire = Path(directory, 'source/target/surefire-reports')
        shutil.rmtree(surefire, ignore_errors=True)
        surefire.mkdir(parents=True)
        for index, text in enumerate(reports):
            surefire.joinpath('TEST-%d.xml' % index).write_text(text)
        child = Path(directory, 'source/child/target/failsafe-reports')
        shutil.rmtree(Path(directory, 'source/child'), ignore_errors=True)
        child.mkdir(parents=True)
        for index, text in enumerate(child_reports):
            child.joinpath('TEST-%d.xml' % index).write_text(text)
        script = isolated(step('maven-update', 'summarize')['script'], directory)
        result = run_python_step(script, {'OUTPUT': str(out), 'SOURCE': directory + '/source', 'MODULE': '.',
                                          'EDIT_RESULT': directory + '/edit-result',
                                          'MAVEN_EXIT_CODE_PATH': directory + '/exit-code', 'RESULT': directory + '/summary'})
        self.assertEqual(result.returncode, 0, result.stderr)
        text = Path(directory, 'summary').read_text()
        # Within the kubelet's share for this pod's eight containers.
        self.assertLessEqual(len(termination_message(text)), 12288 // 8, text)
        return json.loads(text)

    def test_summary_reports_the_refusal_and_runs_no_verdict(self):
        refused = {'schema': 'ai-sdlc.maven-update-result/v1', 'applied': False, 'manifest': 'pom.xml', 'edits': [],
                   'diffBytes': 0, 'diffSHA256': None, 'refusal': 'from-mismatch', 'reason': 'the pom has 1.2.2, not 1.2.3'}
        with tempfile.TemporaryDirectory() as directory:
            summary = self.summarize(directory, refused, code=0, started=False)
            self.assertEqual((summary['applied'], summary['refusal'], summary['mavenExitCode'], summary['diffSHA256']),
                             (False, 'from-mismatch', None, None))
            self.assertIn('1.2.2', summary['reason'])

    def test_summary_reports_edits_digest_maven_verdict_and_tests(self):
        digest = 'a' * 64
        edit = {'kind': 'dependency', 'coordinates': 'com.example:lib', 'from': '1.2.3', 'to': '1.2.4'}
        applied = {'schema': 'ai-sdlc.maven-update-result/v1', 'applied': True, 'manifest': 'pom.xml', 'edits': [edit],
                   'diffBytes': 321, 'diffSHA256': digest, 'refusal': None, 'reason': None}
        report = ('<?xml version="1.0"?>\n<testsuite name="s" tests="3" failures="1" errors="1" skipped="0">\n'
                  '<testcase name="ok" classname="org.A"/>\n<testcase name="bad" classname="org.A">\n<failure message="x"/>\n'
                  '</testcase>\n<testcase name="boom" classname="org.B">\n<error type="E">trace</error>\n</testcase>\n</testsuite>\n')
        log = ('[INFO] x\n[ERROR] /w/source/src/main/java/org/A.java:[12,5] cannot find symbol\n'
               '[ERROR] Failed to execute goal: could not be resolved from the available Maven repositories\n')
        with tempfile.TemporaryDirectory() as directory:
            summary = self.summarize(directory, applied, code=0)
            self.assertEqual((summary['applied'], summary['mavenExitCode'], summary['diffSHA256'], summary['diffBytes'],
                              summary['edits'], summary['refusal']), (True, 0, digest, 321, [edit], None))
            summary = self.summarize(directory, applied, code=1, reports=[report], log=log)
            self.assertEqual((summary['mavenExitCode'], summary['tests'], summary['failures'], summary['errors'], summary['reports']),
                             (1, 3, 1, 1, 1))
            self.assertEqual(summary['failingTests'], ['org.A.bad', 'org.B.boom'])
            self.assertEqual(summary['compilerErrors'], ['A.java:[12,5] cannot find symbol'])
            self.assertIs(summary['missingDependencies'], True)
            # Reactor modules below an aggregator count too.
            summary = self.summarize(directory, applied, code=1, reports=[report], child_reports=[report.replace('org.', 'kid.')])
            self.assertEqual((summary['tests'], summary['reports']), (6, 2))
            self.assertIn('kid.A.bad', summary['failingTests'])
            # Coordinates are published whole (up to 201 characters), never cut.
            long = dict(edit, coordinates='g' * 100 + ':' + 'a' * 100)
            summary = self.summarize(directory, dict(applied, edits=[long]), code=0)
            self.assertEqual((summary['edits'], summary['truncated']), ([long], False))
            summary = self.summarize(directory, dict(applied, edits=[dict(edit, coordinates='x\u00e9')]), code=0)
            self.assertEqual((summary['edits'], summary['truncated']), ([], True))
            # A zero exit without a Maven start is not a verdict.
            self.assertEqual(self.summarize(directory, applied, code=0, started=False)['mavenExitCode'], 255)
            self.assertEqual(self.summarize(directory, applied, code=None)['mavenExitCode'], 255)
            # diffBytes is bounded (audit L2).
            self.assertEqual(self.summarize(directory, dict(applied, diffBytes=10 ** 4000), code=0)['diffBytes'], 0)
            self.assertEqual(self.summarize(directory, dict(applied, diffBytes=-1), code=0)['diffBytes'], 0)
            self.assertEqual(self.summarize(directory, dict(applied, diffBytes='321'), code=0)['diffBytes'], 0)
            self.assertEqual(self.summarize(directory, dict(applied, diffBytes=True), code=0)['diffBytes'], 0)
            # A tampered digest is not published.
            self.assertIsNone(self.summarize(directory, dict(applied, diffSHA256='<x>'), code=0)['diffSHA256'])

    def test_summary_stays_within_the_result_bound(self):
        edits = [{'kind': 'bom-import', 'coordinates': 'g' * 99 + ':' + 'a' * 99, 'to': '9' * 64, 'before': 'b' * 99 + ':c'}] * 8
        applied = {'applied': True, 'edits': edits, 'diffBytes': 1, 'diffSHA256': 'b' * 64, 'refusal': None, 'reason': None}
        report = '<testsuite tests="40" failures="40" errors="0" skipped="0">\n' + ''.join(
            '<testcase name="t%d&lt;&amp;&quot;%s" classname="org.%s"><failure/></testcase>\n' % (i, '<>&"' * 20, 'C' * 60)
            for i in range(40)) + '</testsuite>\n'
        log = ''.join('[ERROR] /s/A%d.java:[1,1] %s\n' % (i, '<>&"\\' * 30) for i in range(20))
        with tempfile.TemporaryDirectory() as directory:
            summary = self.summarize(directory, applied, code=1, reports=[report], log=log)
            self.assertIs(summary['truncated'], True)
            self.assertIs(summary['reportsTruncated'], False)
            self.assertEqual((summary['mavenExitCode'], summary['diffSHA256'], summary['failures']), (1, 'b' * 64, 40))
            # An 8-edit plan with long coordinates trims the edits echo, yet a
            # green run still passes: edits are bound by diffSHA256 (audit round 2, L1).
            green = '<testsuite tests="3" failures="0" errors="0" skipped="0"><testcase name="t" classname="org.A"/></testsuite>\n'
            summary = self.summarize(directory, applied, code=0, reports=[green])
            self.assertIs(summary['truncated'], True)
            self.assertLess(len(summary['edits']), 8)
            self.assertIs(summary['reportsTruncated'], False)
            self.assertTrue(runner.passed({'succeeded': True, 'commit': SHA, 'summary': summary}, SHA), summary)
            # A capped report scan (over 500 reports) is what fails the verdict.
            summary = self.summarize(directory, dict(applied, edits=[]), code=0, reports=[green] * 501)
            self.assertEqual((summary['reportsTruncated'], summary['truncated'], summary['reports']), (True, True, 500))
            self.assertFalse(runner.passed({'succeeded': True, 'commit': SHA, 'summary': summary}, SHA))
            # A reactor module deeper than any fixed depth is still counted,
            # and an uncountable report leaves the scan incomplete.
            deep = Path(directory, 'source', *(['m'] * 12), 'target/surefire-reports')
            deep.mkdir(parents=True)
            deep.joinpath('TEST-deep.xml').write_text(green.replace('org.A', 'deep.A'))
            summary = self.summarize(directory, dict(applied, edits=[]), code=0, reports=[green])
            self.assertEqual((summary['reports'], summary['tests'], summary['reportsTruncated']), (2, 6, False))
            deep.joinpath('TEST-deep.xml').write_text('<testsuites/>')
            summary = self.summarize(directory, dict(applied, edits=[]), code=0, reports=[green])
            self.assertEqual((summary['reports'], summary['reportsTruncated']), (1, True))
            self.assertFalse(runner.passed({'succeeded': True, 'commit': SHA, 'summary': summary}, SHA))
            shutil.rmtree(Path(directory, 'source/m'))
            # An exhausted directory budget leaves the scan incomplete too.
            wide = Path(directory, 'source/wide')
            for index in range(20001):
                wide.joinpath('d%05d' % index).mkdir(parents=True)
            summary = self.summarize(directory, dict(applied, edits=[]), code=0, reports=[green])
            self.assertIs(summary['reportsTruncated'], True)
            shutil.rmtree(wide)
            refused = {'applied': False, 'edits': edits, 'refusal': 'ambiguous', 'reason': '<>&"' * 200}
            summary = self.summarize(directory, refused, code=0, started=False)
            self.assertEqual(summary['refusal'], 'ambiguous')


class MavenUpdateRunToolTests(unittest.TestCase):
    OTEL = PROJECTS_DIR / 'otel-example-quarkus.json'

    def test_plan_is_parsed_strictly_before_any_cluster_access(self):
        plan = update_plan()
        self.assertEqual(runner.update_plan(plan=plan), plan)
        with tempfile.TemporaryDirectory() as directory:
            body = Path(directory, 'issue.md')
            body.write_text('Upgrade.\n\n<!-- ai-sdlc-maven-update: ' + plan + ' -->\n')
            self.assertEqual(runner.update_plan(marker_file=str(body)), plan)
            body.write_bytes(b'\xff')
            with self.assertRaisesRegex(ValueError, 'UTF-8'):
                runner.update_plan(marker_file=str(body))
        for bad in (plan.replace(',', ', ', 1), plan + '\n', '{}', plan.replace('lib', 'líb'), 'x' * 5000):
            with self.assertRaisesRegex(ValueError, 'Invalid maven-update marker'):
                runner.update_plan(plan=bad)
        with self.assertRaisesRegex(ValueError, 'exactly one'):
            runner.update_plan()
        with self.assertRaisesRegex(ValueError, 'exactly one'):
            runner.update_plan(plan, 'file')

    def test_rendered_run_binds_the_read_only_cache_and_the_manager_settings(self):
        rendered = runner.maven_update_run('os-santiago/otel-example-quarkus', SHA, update_plan(), ['none'], [])
        self.assertEqual(runner.maven_update_run('os-santiago/otel-example-quarkus', SHA, update_plan(), ['none'], [],
                                                 browser=True)['spec']['pipelineRef'], {'name': 'ai-sdlc-maven-update-browser'})
        spec = rendered['spec']
        self.assertEqual(spec['pipelineRef'], {'name': 'ai-sdlc-maven-update'})
        self.assertEqual({p['name']: p['value'] for p in spec['params']}, {
            'repository': 'os-santiago/otel-example-quarkus', 'revision': SHA, 'module': '.', 'plan': update_plan(),
            'services': 'none', 'maven-args': []})
        self.assertEqual(spec['workspaces'][1:], [
            {'name': 'maven-cache', 'persistentVolumeClaim': {'claimName': tekton.cache_claim('os-santiago/otel-example-quarkus'),
                                                               'readOnly': True}},
            {'name': 'maven-settings', 'configMap': {'name': 'ai-sdlc-maven-settings'}}])
        self.assertNotIn('taskRunSpecs', spec, 'trusted inputs: no sandbox override, default runtime')
        self.assertEqual(spec['taskRunTemplate']['serviceAccountName'], 'ai-sdlc-ci-runner')
        for bad in (['-DskipTests'], ['-Dmaven.test.failure.ignore=true'], ['-Dtest=A'], ['-s', 'x'], ['-Dmaven.repo.local=/x']):
            with self.assertRaises(ValueError, msg=bad):
                runner.maven_update_run('os-santiago/otel-example-quarkus', SHA, update_plan(), ['none'], bad)
        with self.assertRaisesRegex(ValueError, 'canonical'):
            runner.maven_update_run('os-santiago/otel-example-quarkus', SHA, update_plan().replace(',', ', ', 1), ['none'], [])

    def test_only_the_current_base_head_and_a_catalog_module_with_the_manager(self):
        cli = ['maven-update', '--project', str(self.OTEL), '--plan', update_plan()]
        with patch.object(runner, 'base_head', return_value='0' * 40):
            with self.assertRaisesRegex(ValueError, 'base-branch head'):
                runner.main(cli + ['--revision', SHA])
        with self.assertRaisesRegex(ValueError, 'catalog'):
            runner.main(['maven-update', '--repository', 'a/b', '--revision', SHA, '--plan', update_plan()])
        with patch.object(runner, 'base_head', side_effect=AssertionError('no GitHub read for a bad plan')):
            with self.assertRaisesRegex(ValueError, 'Invalid maven-update marker'):
                runner.main(['maven-update', '--project', str(self.OTEL), '--plan', '{}'])
        with patch.object(runner, 'base_head', return_value=SHA), self.assertRaisesRegex(ValueError, 'not in the project catalog'):
            runner.main(['maven-update', '--project', str(self.OTEL), '--plan', update_plan('app')])
        with self.assertRaisesRegex(ValueError, 'maven-update only'):
            runner.main(['maven-build-test', '--project', str(self.OTEL), '--revision', SHA, '--plan', update_plan()])
        # Without the repository manager's settings no run is created.
        calls = []

        def fake_run(argv, **kwargs):
            calls.append(argv)
            if 'configmap' in argv and tekton.MAVEN_SETTINGS_CONFIGMAP in argv:
                return Mock(returncode=1, stdout='', stderr='not found')
            raise AssertionError('no run is created: %r' % argv)
        with patch.object(runner, 'base_head', return_value=SHA), patch.object(runner, 'connect', return_value=['kubectl']), \
                patch.object(runner, 'run', side_effect=fake_run):
            with self.assertRaisesRegex(ValueError, 'repository manager'):
                runner.main(cli)
        self.assertEqual(len(calls), 1)
        # With it, the rendered run is created at the head.
        created = []

        def fake_create(argv, **kwargs):
            if 'create' in argv:
                created.append(json.loads(kwargs['input']))
                return Mock(returncode=0, stdout=json.dumps({'metadata': {'name': 'run-1', 'namespace': 'ai-sdlc-ci'}}), stderr='')
            return Mock(returncode=0, stdout='', stderr='')
        with patch.object(runner, 'base_head', return_value=SHA), patch.object(runner, 'connect', return_value=['kubectl']), \
                patch.object(runner, 'run', side_effect=fake_create), contextlib.redirect_stdout(io.StringIO()), \
                contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(runner.main(cli), 0)
        self.assertEqual([c['spec']['pipelineRef']['name'] for c in created], ['ai-sdlc-maven-update'])
        self.assertIn({'name': 'revision', 'value': SHA}, created[0]['spec']['params'])

    def test_browser_catalog_modules_run_the_browser_variant_with_their_reviewed_switches(self):
        plan = update_plan('rest-villains')
        created = []

        def fake_run(argv, **kwargs):
            if 'create' in argv:
                created.append(json.loads(kwargs['input']))
                return Mock(returncode=0, stdout=json.dumps({'metadata': {'name': 'run-1', 'namespace': 'ai-sdlc-ci'}}), stderr='')
            return Mock(returncode=0, stdout='', stderr='')
        with patch.object(runner, 'base_head', return_value=SHA), patch.object(runner, 'connect', return_value=['kubectl']), \
                patch.object(runner, 'run', side_effect=fake_run), contextlib.redirect_stdout(io.StringIO()), \
                contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(runner.main(['maven-update', '--project', str(PROJECT), '--plan', plan]), 0)
        spec = created[0]['spec']
        params = {p['name']: p['value'] for p in spec['params']}
        self.assertEqual(spec['pipelineRef'], {'name': 'ai-sdlc-maven-update-browser'})
        self.assertEqual((params['module'], params['services']), ('rest-villains', 'postgres'))
        self.assertEqual(params['maven-args'], json.loads(PROJECT.read_text())['modules']['rest-villains']['mavenArgs'])
        for bad in (['-Dtest=!*IT,!UIResourceTests'], ['-Dgroups=fast'], ['-DexcludedGroups=slow'], ['-fn'], ['-N'],
                    ['-P!tests'], ['-Pci'], ['-Dsurefire.excludeJUnit5Engines=junit-jupiter'], ['-Dsurefire.rerunFailingTestsCount=2'],
                    ['-Dfailsafe.includesFile=x'], ['-Dmaven.ext.class.path=/x.jar'], ['-Dquarkus.log.level=INFO'],
                    ['-Dtest=!*IT', '-Dtest=!*IT']):
            with self.assertRaises(ValueError, msg=bad):
                runner.validate_update_maven_args(bad)
        self.assertEqual(runner.validate_update_maven_args(list(runner.SPLIT_SWITCHES)), list(runner.SPLIT_SWITCHES))
        self.assertEqual(runner.validate_update_maven_args([]), [])
        # Audit L3: --module must be the plan's module (or the default).
        with patch.object(runner, 'base_head', return_value=SHA), self.assertRaisesRegex(ValueError, 'differs from the module the plan'):
            runner.main(['maven-update', '--project', str(PROJECT), '--plan', plan, '--module', 'rest-heroes'])
        with patch.object(runner, 'base_head', return_value=SHA), patch.object(runner, 'connect', side_effect=ValueError('connect')), \
                self.assertRaisesRegex(ValueError, 'connect'):
            runner.main(['maven-update', '--project', str(PROJECT), '--plan', plan, '--module', 'rest-villains'])

    def test_passes_only_when_the_plan_applied_and_maven_verified_it(self):
        observed = {'succeeded': True, 'commit': SHA, 'summary': {'applied': True, 'mavenExitCode': 0, 'refusal': None,
                                                                  'reports': 4, 'tests': 12, 'failures': 0, 'errors': 0,
                                                                  'truncated': False, 'reportsTruncated': False}}
        self.assertTrue(runner.passed(observed, SHA))
        # A trimmed edits echo is bound by diffSHA256 and does not fail the run;
        # only a capped report scan does (audit round 2, L1).
        self.assertTrue(runner.passed(dict(observed, summary=dict(observed['summary'], truncated=True)), SHA))
        # Audit M1: a pom-level testFailureIgnore or --fail-never exits 0 with
        # failures, and a pom-level skipTests exits 0 with no tests at all.
        for change in ({'applied': False, 'mavenExitCode': None, 'refusal': 'ambiguous'}, {'mavenExitCode': 1},
                       {'mavenExitCode': None}, {'applied': 'true'}, {'mavenExitCode': True},
                       {'failures': 3}, {'errors': 1}, {'failures': 3, 'errors': 1}, {'tests': 0, 'reports': 0}, {'reports': 0},
                       {'tests': 0}, {'reportsTruncated': True}, {'reportsTruncated': None}, {'failures': None}, {'tests': '12'},
                       {'failures': False}):
            self.assertFalse(runner.passed(dict(observed, summary=dict(observed['summary'], **change)), SHA), change)
        self.assertFalse(runner.passed(dict(observed, commit='0' * 40), SHA))
        self.assertFalse(runner.passed(dict(observed, succeeded=False), SHA))

    def test_admission_limits_the_pipeline_to_administrators_with_a_bounded_plan(self):
        rules = [v['expression'] for v in by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelineruns']['spec']['validations']]
        mine = [r for r in rules if r.startswith("!(object.spec.pipelineRef.name in ['ai-sdlc-maven-update', 'ai-sdlc-maven-update-browser'])")]
        self.assertEqual(len(mine), 2)
        self.assertIn("request.userInfo.groups.exists(g, g == 'system:masters' || g == 'kubeadm:cluster-admins')", mine[0])
        self.assertNotIn('serviceaccount', mine[0], 'no controller identity until factory routing (#1570 stage 3)')
        self.assertIn("p.value.size() <= 4096", mine[1])
        workspaces = next(r for r in rules if "w.name == 'maven-settings'" in r)
        self.assertIn("object.spec.pipelineRef.name in ['ai-sdlc-maven-dependency-overlay', 'ai-sdlc-maven-update', 'ai-sdlc-maven-update-browser',\n"
                      "                                    'ai-sdlc-maven-dependency-disposition']", workspaces)


DISPOSITION_TOOL = Path(__file__).resolve().parent / 'vuln_disposition.py'
DISPOSITION_FIXTURES = Path(__file__).resolve().parent / 'fixtures/vulnerability-intake/dependency-disposition'
DISPOSITION_SHA = 'cc84539e37aa9fb5d2fee0939bc8af7ea668f2ba'
# Every token the .mvn allowlist accepts (task-maven-dependency-disposition.yaml), by file.
DISPOSITION_MAVEN_TOKENS = ('-B', '--batch-mode', '-ntp', '--no-transfer-progress', '-e', '--errors', '-V', '--show-version',
                            '-T', '--threads', '-T4', '-T1C', '-T1.5C', '--threads=2', '4', '2C', '-Dstyle.color=never',
                            '-Dstyle.color=auto')
DISPOSITION_JVM_TOKENS = ('-Xmx2g', '-Xms512m', '-Xss4m', '-XX:+UseG1GC', '-XX:-UsePerfData', '-XX:MaxRAMPercentage=75.0',
                          '-XX:MaxMetaspaceSize=512m', '-XX:TieredStopAtLevel=1', '-Dfile.encoding=UTF-8', '-Duser.language=en',
                          '-Duser.country=US', '-Djava.awt.headless=true', '-Djava.net.preferIPv4Stack=true',
                          '--add-opens=java.base/java.lang=ALL-UNNAMED', '--add-exports=java.base/sun.nio.ch=ALL-UNNAMED')


def disposition_listing():
    return (DISPOSITION_FIXTURES / 'rest-villains-cc84539e.list').read_bytes()


def disposition_tree():
    return (DISPOSITION_FIXTURES / 'rest-villains-cc84539e.tree').read_bytes()


def disposition_pom():
    return (DISPOSITION_FIXTURES / 'rest-villains-cc84539e.effective-pom.xml').read_bytes()


def disposition_profiles():
    return (DISPOSITION_FIXTURES / 'rest-villains-cc84539e.profiles').read_bytes()


def disposition_module_pom():
    return (DISPOSITION_FIXTURES / 'rest-villains-cc84539e.pom').read_bytes()


def sentinel(listing, tree, pom=None, baseline=None, profiles=None):
    pom = disposition_pom() if pom is None else pom
    baseline = listing if baseline is None else baseline
    profiles = disposition_profiles() if profiles is None else profiles
    return ('ai-sdlc-dependency-listing v4\nlist %s\ntree %s\npom %s\nbaseline %s\nprofiles %s\n' % tuple(
        hashlib.sha256(data).hexdigest() for data in (listing, tree, pom, baseline, profiles))).encode()


def out_bytes(directory, name):
    return Path(directory, 'listing', name).read_bytes()


def record_of(out):
    return json.loads(out.joinpath('disposition.json').read_text())


class MavenDependencyDispositionTaskTests(unittest.TestCase):
    """#1732 stage 2: the trusted listing producer and the embedded disposition check."""

    def test_decide_step_embeds_the_check_byte_for_byte(self):
        script = step('maven-dependency-disposition', 'decide')['script']
        start = script.index("<<'PY'\n") + len("<<'PY'\n")
        embedded = script[start:script.index('\nPY\n', start) + 1]
        self.assertEqual(embedded, DISPOSITION_TOOL.read_text(), 'the task embeds tools/vuln_disposition.py unchanged')
        self.assertNotIn('$(', embedded, 'Tekton would substitute it')

    def test_task_and_pipeline_shape(self):
        task = by_kind('Task')['maven-dependency-disposition']
        spec = task['spec']
        self.assertEqual(task['metadata']['labels']['ai-sdlc.io/ci-egress'], 'repository-manager')
        self.assertEqual([s['name'] for s in spec['steps']], ['egress-gate', 'maven', 'decide'])
        steps = {s['name']: s for s in spec['steps']}
        self.assertEqual(steps['egress-gate'], step('maven-dependencies', 'egress-gate'))
        self.assertNotIn('onError', steps['egress-gate'], 'a failed gate stops the task before Maven')
        self.assertEqual(steps['maven']['onError'], 'continue', 'the decide step must still publish a result')
        self.assertNotIn('onError', steps['decide'])
        self.assertNotIn('sidecars', spec, 'no tests run: no services')
        self.assertEqual(steps['maven']['image'], tekton.MAVEN_IMAGE, 'the pinned Maven image; no step-image parameter')
        self.assertNotIn('step-image', {p['name'] for p in spec['params']})
        self.assertEqual(steps['decide']['image'], step('maven-update', 'summarize')['image'], 'the pinned Python image')
        self.assertEqual({w['name']: w.get('readOnly') for w in spec['workspaces']},
                         {'source': None, 'maven-cache': True, 'maven-settings': True})
        self.assertNotIn('secret', json.dumps(spec).lower())
        for _, container in containers(task):
            self.assertFalse([e for e in container.get('env', []) if 'valueFrom' in e], container['name'])
        # Only the maven step writes the listing; only the decide step reads it, read-only,
        # and only the decide step holds its own copy of the check.
        mounts = {n: sorted((m['name'], m.get('readOnly', False)) for m in st.get('volumeMounts', [])) for n, st in steps.items()}
        self.assertEqual(mounts, {'egress-gate': [], 'maven': [('listing', False)], 'decide': [('decide', False), ('listing', True)]})
        self.assertNotIn('listing', json.dumps(spec['stepTemplate']))
        # The issue body reaches the decide step alone, never Maven.
        env = {n: {e['name'] for e in st.get('env', [])} for n, st in steps.items()}
        self.assertIn('ISSUE', env['decide'])
        self.assertNotIn('ISSUE', env['maven'] | {e['name'] for e in spec['stepTemplate']['env']})
        self.assertEqual({e['name']: e['value'] for e in steps['decide']['env']}['MAVEN_EXIT_CODE_PATH'],
                         '$(steps.step-maven.exitCode.path)')
        maven = steps['maven']['script']
        for required in ('-N', '-DexcludeTransitive=false', '-s "$MAVEN_SETTINGS_FILE"', '-gs /tmp/disposition/global-settings.xml',
                         '"-Dmaven.repo.local.tail=$CACHE/repository"', '"MAVEN_BASEDIR=$SOURCE"', 'env -i',
                         'maven-dependency-plugin:3.8.1', 'timeout -k 30', 'head -c 4194304'):
            self.assertIn(required, maven)
        # A property is an input of profile activation: the local repository comes from settings.
        self.assertNotIn('-Dmaven.repo.local=', maven)
        self.assertNotIn('-Dmaven.multiModuleProjectDirectory', maven)
        # The decide step reads the module's POM and its parents where Maven read them.
        self.assertEqual({e['name']: e['value'] for e in steps['decide']['env']}['CACHE'], '$(workspaces.maven-cache.path)')
        self.assertEqual({e['name']: e['value'] for e in steps['maven']['env']}['MAVEN_ARGS'], '')
        pipeline = by_kind('Pipeline')['ai-sdlc-maven-dependency-disposition']['spec']
        self.assertEqual([(t['name'], t['taskRef']['name']) for t in pipeline['tasks']],
                         [('checkout', 'source-checkout'), ('disposition', 'maven-dependency-disposition')])
        params = {p['name']: p['value'] for p in pipeline['tasks'][1]['params']}
        self.assertEqual(params['revision'], '$(tasks.checkout.results.commit)', 'the record names the checked-out commit')
        self.assertEqual({w['name'] for w in pipeline['workspaces']}, {'source', 'maven-cache', 'maven-settings'})
        self.assertEqual({r['name']: r['value'] for r in pipeline['results']},
                         {'commit': '$(tasks.checkout.results.commit)', 'summary': '$(tasks.disposition.results.summary)'})

    # -- maven step ------------------------------------------------------------------------------

    STUB = r"""#!/bin/sh
    # A stand-in for mvn: records its arguments, then for each goal in order prints
    # its goal line and writes its output (help: -Doutput; list and tree append to
    # -DoutputFile, as appendOutput=true does).
    # Maven gets a cleared environment: the stub finds its files from HOME.
    STUB_DIR="${STUB_DIR:-$HOME/../stub}"
    printf '%s\n' "$@" >> "$HOME/mvn-args"
    echo "basedir=$MAVEN_BASEDIR" >> "$HOME/mvn-args"
    env | cut -d= -f1 | sort | tr '\n' ' ' >> "$HOME/mvn-env"; echo >> "$HOME/mvn-env"
    out=; pom=; goals=; profiles=
    for a in "$@"; do
      case "$a" in
        *:effective-pom) goals="$goals effective-pom";; *:list) goals="$goals list";; *:tree) goals="$goals tree";;
        -DoutputFile=*) out="${a#-DoutputFile=}";; -Doutput=*) pom="${a#-Doutput=}";; *:all-profiles) profiles=1;;
      esac
    done
    if [ -z "$out" ]; then
      # The baseline: all-profiles logs its block, then list with no outputFile
      # logs the listing, [INFO]-prefixed.
      mode="$(cat "$STUB_DIR/mode-baseline" 2>/dev/null || echo ok)"
      case "$mode" in fail) echo "[ERROR] boom"; exit 1;; sleep) sleep 30;; esac
      pmode="$(cat "$STUB_DIR/mode-profiles" 2>/dev/null || echo ok)"
      if [ -n "$profiles" ]; then
        lines=1; [ "$pmode" = twice ] && lines=2; [ "$pmode" = none ] && lines=0
        i=0; while [ "$i" -lt "$lines" ]; do echo "[INFO] --- help:3.6.0:all-profiles (default-cli) @ app ---"; i=$((i + 1)); done
        [ "$pmode" = silent ] || cat "$STUB_DIR/profiles.txt"
        [ "$pmode" = last ] && { echo "[INFO] BUILD SUCCESS"; exit 0; }
        echo "[INFO] ------------------------< org.example:app >------------------------"
      fi
      lines=1; [ "$mode" = twice ] && lines=2; [ "$mode" = none ] && lines=0
      [ "$mode" = forged ] && echo "[INFO] The following files have been resolved:"
      if [ "$mode" = hollow ]; then
        # One header, but before the goal line: the block itself is empty.
        echo "[INFO] The following files have been resolved:"
        echo "[INFO] --- dependency:3.8.1:list (default-cli) @ app ---"
        echo "[INFO] ------------------------------------------------------------------------"
        exit 0
      fi
      i=0; while [ "$i" -lt "$lines" ]; do echo "[INFO] --- dependency:3.8.1:list (default-cli) @ app ---"; i=$((i + 1)); done
      [ "$mode" = silent ] || sed 's/^/[INFO] /' "$STUB_DIR/baseline.txt"
      [ "$mode" = noise ] && echo "Downloading from a build extension"
      [ "$mode" = warning ] && echo "[WARNING] The artifact a:b:jar:1 has been relocated to c:d:jar:1"
      [ "$mode" = unterminated ] || echo "[INFO] ------------------------------------------------------------------------"
      echo "[INFO] BUILD SUCCESS"
      exit 0
    fi
    for goal in $goals; do
      mode="$(cat "$STUB_DIR/mode-$goal" 2>/dev/null || echo ok)"
      case "$mode" in
        fail) echo "[ERROR] boom"; exit 1;;
        sleep) sleep 30;;
        flood) head -c 6000000 /dev/zero | tr '\0' 'x';;
      esac
      line=dependency:3.8.1; target="$out"
      [ "$goal" = effective-pom ] && { line=help:3.6.0; target="$pom"; }
      lines=1; [ "$mode" = twice ] && lines=2; [ "$mode" = none ] && lines=0
      i=0; while [ "$i" -lt "$lines" ]; do echo "[INFO] --- $line:$goal (default-cli) @ app ---"; i=$((i + 1)); done
      case "$mode" in
        silent) ;;
        empty) [ "$goal" = effective-pom ] && : > "$target";;
        *) cat "$STUB_DIR/$goal.txt" >> "$target";;
      esac
    done
    exit 0
    """

    def maven(self, directory, module='app', modes=None, settings=True, pom='<project/>', env=None, baseline=None,
              settings_text='<settings/>'):
        d = Path(directory)
        source = d / 'source' / module if module != '.' else d / 'source'
        source.mkdir(parents=True, exist_ok=True)
        if pom is not None:
            source.joinpath('pom.xml').write_text(pom)
        for sub in ('bin', 'home', 'listing', 'stub', 'tmp'):
            (d / sub).mkdir(exist_ok=True)
        (d / 'home/mvn-args').unlink(missing_ok=True)
        (d / 'home/mvn-env').unlink(missing_ok=True)
        stub = d / 'bin/mvn'
        stub.write_text('\n'.join(line[4:] if line.startswith('    ') else line for line in self.STUB.split('\n')))
        stub.chmod(0o755)
        (d / 'stub/list.txt').write_bytes(disposition_listing())
        (d / 'stub/tree.txt').write_bytes(disposition_tree())
        (d / 'stub/effective-pom.txt').write_bytes(disposition_pom())
        (d / 'stub/baseline.txt').write_bytes(disposition_listing() if baseline is None else baseline)
        (d / 'stub/profiles.txt').write_bytes(disposition_profiles())
        for goal in ('effective-pom', 'list', 'tree', 'baseline', 'profiles'):
            (d / ('stub/mode-' + goal)).write_text((modes or {}).get(goal, 'ok'))
        settings_file = d / 'settings/settings.xml'
        settings_file.parent.mkdir(exist_ok=True)
        settings_file.write_text(settings_text) if settings else settings_file.unlink(missing_ok=True)
        script = isolated(step('maven-dependency-disposition', 'maven')['script'], directory)
        values = {'SOURCE': directory + '/source', 'HOME': directory + '/home', 'CACHE': directory + '/cache', 'MODULE': module,
                  'MAVEN_SETTINGS_FILE': str(settings_file), 'LISTING': directory + '/listing', 'STUB_DIR': directory + '/stub',
                  'BASELINE_TIMEOUT': '60', 'RESOLVE_TIMEOUT': '60', 'MAVEN_OPTS': '-Xmx1g', **(env or {})}
        result = subprocess.run(['bash', '-c', script], env=dict(values, PATH=directory + '/bin:/usr/local/bin:/usr/bin:/bin'),
                                capture_output=True, text=True, timeout=120)
        called = d / 'home/mvn-args'
        listing = sorted(p.name for p in (d / 'listing').iterdir())
        return result, called.read_text().split('\n') if called.exists() else None, listing

    def test_maven_writes_both_outputs_atomically_with_a_sentinel_last(self):
        with tempfile.TemporaryDirectory() as directory:
            result, args, listing = self.maven(directory)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(listing, ['complete', 'dependency-baseline.txt', 'dependency-list.txt', 'dependency-tree.txt',
                                       'effective-pom.xml', 'maven-profiles.txt'], 'no partial file remains')
            self.assertEqual(out_bytes(directory, 'maven-profiles.txt'), disposition_profiles(),
                             'the all-profiles block as logged')
            self.assertEqual(out_bytes(directory, 'dependency-baseline.txt'), disposition_listing(),
                             'the logged listing without its [INFO] prefix is the file the plugin writes')
            out = Path(directory, 'listing')
            self.assertEqual(out.joinpath('complete').read_bytes(), sentinel(disposition_listing(), disposition_tree()))
            self.assertEqual(out.joinpath('dependency-list.txt').read_bytes(), disposition_listing())
            self.assertEqual(out.joinpath('effective-pom.xml').read_bytes(), disposition_pom())
            # One module, never a reactor, through the manager's settings into a private repository.
            # The baseline, then one Maven run for the three goals: one project model, one set of active profiles.
            self.assertEqual(args.count('-N'), 2)
            self.assertEqual(args.count('-DappendOutput=true'), 1)
            self.assertEqual(args.count('-DexcludeTransitive=false'), 1)
            self.assertEqual(args[args.index('-s') + 1], directory + '/settings/settings.xml')
            self.assertEqual(args.count('-gs'), 2)
            self.assertEqual(Path(args[args.index('-gs') + 1]).read_text(),
                             '<settings xmlns="http://maven.apache.org/SETTINGS/1.0.0"><localRepository>%s/home/repository'
                             '</localRepository></settings>\n' % directory, 'the private local repository, from settings')
            self.assertFalse([a for a in args if a.startswith('-Dmaven.repo.local=')], 'never a property')
            self.assertIn('-Dmaven.repo.local.tail=' + directory + '/cache/repository', args)
            self.assertIn('basedir=' + directory + '/source', args)
            # Maven gets a cleared environment: no step variable (LISTING, CACHE, MAVEN_SETTINGS_FILE ...) reaches it.
            for names in Path(directory, 'home/mvn-env').read_text().split('\n')[:-1]:
                self.assertEqual(set(names.split()) - {'PWD', 'SHLVL', '_', 'OLDPWD'},
                                 {'HOME', 'JAVA_HOME', 'LANG', 'MAVEN_BASEDIR', 'MAVEN_OPTS', 'MAVEN_SKIP_RC', 'PATH'})
            goals = [a for a in args if a.startswith('org.apache.maven.plugins:')]
            self.assertEqual(goals, ['org.apache.maven.plugins:maven-help-plugin:3.6.0:all-profiles',
                                     'org.apache.maven.plugins:maven-dependency-plugin:3.8.1:list',
                                     'org.apache.maven.plugins:maven-help-plugin:3.6.0:effective-pom',
                                     'org.apache.maven.plugins:maven-dependency-plugin:3.8.1:list',
                                     'org.apache.maven.plugins:maven-dependency-plugin:3.8.1:tree'])
            self.assertIn('-DoutputFile=' + directory + '/listing/.listing.partial', args, 'a temporary name first')
            self.assertIn('-Doutput=' + directory + '/listing/.effective-pom.partial', args)
            # A root module works too.
            result, _, listing = self.maven(directory + '/root', module='.') if os.makedirs(directory + '/root') is None else None
            self.assertEqual((result.returncode, 'complete' in listing), (0, True), result.stderr)

    def test_every_parameter_a_property_can_set_is_given_on_the_command_line(self):
        # A pom property named like a parameter sets it (#1732 stage 2 audit: <includeScope> with <scope>
        # narrowed both goals alike); the command line wins. The oracle is each plugin's own descriptor.
        descriptor = json.loads((DISPOSITION_FIXTURES / 'maven-plugin-parameters.json').read_text())
        with tempfile.TemporaryDirectory() as directory:
            result, args, _ = self.maven(directory)
            self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(sum(a.startswith('basedir=') for a in args), 2, 'the baseline, then one run for the three goals')
        first = args.index(next(a for a in args if a.startswith('basedir=')))
        baseline, run = args[:first], args[first + 1:]
        run = run[:run.index(next(a for a in run if a.startswith('basedir=')))]
        # The baseline gets none of the overrides: every -D it has is one of the run's own properties.
        self.assertEqual(baseline[-1], 'org.apache.maven.plugins:maven-dependency-plugin:3.8.1:list')
        self.assertEqual(sorted(a.split('=', 1)[0] for a in baseline if a.startswith('-D')),
                         ['-Dmaven.repo.local.tail', '-Dmaven.repo.local.tail.ignoreAvailability'])
        # The profile check refuses a profile keyed on any property the task passes: its list is this one.
        self.assertEqual(set(disposition_tool.TASK_PROPERTIES),
                         {a[2:].split('=', 1)[0] for a in baseline + run if a.startswith('-D')})
        goals = [a for a in run if a.startswith('org.apache.maven.plugins:')]
        self.assertEqual(goals, ['org.apache.maven.plugins:maven-help-plugin:3.6.0:effective-pom',
                                 'org.apache.maven.plugins:maven-dependency-plugin:3.8.1:list',
                                 'org.apache.maven.plugins:maven-dependency-plugin:3.8.1:tree'])
        self.assertEqual(sorted(goals), sorted(plugin + ':' + goal for plugin, entry in descriptor['plugins'].items()
                                               for goal in entry['goals']))
        calls = {goal: run for goal in goals}
        # One run means one value per property: no two goals may need different values.
        values_seen = {}
        for a in run:
            if a.startswith('-D') and '=' in a:
                key, value = a[2:].split('=', 1)
                self.assertEqual(values_seen.setdefault(key, value), value, key)
        checked = 0
        for plugin, entry in descriptor['plugins'].items():
            for goal, parameters in entry['goals'].items():
                values = dict(a[2:].split('=', 1) for a in calls[plugin + ':' + goal] if a.startswith('-D') and '=' in a)
                for parameter in parameters:
                    if parameter['expression'] is None:
                        continue  # only a <configuration> sets it: the effective-POM check
                    prop = re.fullmatch(r'\$\{([A-Za-z0-9._]+)\}', parameter['expression'])[1]
                    name = (goal, parameter['name'])
                    self.assertIn(prop, values, name)
                    if parameter['name'] in ('output', 'outputFile'):
                        self.assertRegex(values[prop], r'/listing/\.(effective-pom|listing)\.partial$', name)
                    elif parameter['name'] == 'appendOutput':
                        self.assertEqual(values[prop], 'true', 'list and tree append to one file, split by the step')
                    elif parameter['name'] == 'markersDirectory':
                        self.assertTrue(values[prop].endswith('/tmp/disposition/markers'), name)
                    elif parameter['name'] == 'outputEncoding':
                        self.assertEqual(values[prop], 'UTF-8', name)
                    elif name == ('tree', 'scope'):
                        self.assertEqual(values[prop], 'test', 'an empty scope filter keeps nothing; test is the widest')
                    else:
                        self.assertEqual(values[prop], parameter['default'] or '', name)
                    checked += 1
        self.assertEqual(checked, 41)

    def test_the_baseline_is_its_own_logged_listing_under_the_sentinel(self):
        # Another order and no module names: the same artifacts, other bytes, kept as logged.
        lines = disposition_listing().split(b'\n')
        body = [line for line in lines if line.startswith(b'   ')]
        other = b'\n'.join(lines[:lines.index(body[0])] + sorted(re.sub(rb' -- module .*', b'', line) for line in body)
                           + lines[lines.index(body[-1]) + 1:])
        with tempfile.TemporaryDirectory() as directory:
            result, _, _ = self.maven(directory, baseline=other)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(out_bytes(directory, 'dependency-baseline.txt'), other)
            self.assertEqual(out_bytes(directory, 'complete'),
                             sentinel(disposition_listing(), disposition_tree(), baseline=other))

    def test_settings_with_their_own_local_repository_are_refused(self):
        # The private repository comes from the generated global settings; user settings would override it.
        with tempfile.TemporaryDirectory() as directory:
            result, args, _ = self.maven(directory, settings_text='<settings><localRepository>/x</localRepository></settings>')
            self.assertEqual((result.returncode, args), (2, None))

    def test_a_warning_in_the_baseline_block_is_left_out(self):
        # A relocation notice: dropping it can only drop a line, which the check's comparison refuses.
        with tempfile.TemporaryDirectory() as directory:
            result, _, _ = self.maven(directory, modes={'baseline': 'warning'})
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(out_bytes(directory, 'dependency-baseline.txt'), disposition_listing())

    def test_the_appended_output_is_split_byte_for_byte(self):
        with tempfile.TemporaryDirectory() as directory:
            result, _, _ = self.maven(directory)
            self.assertEqual(result.returncode, 0, result.stderr)
            out = Path(directory, 'listing')
            self.assertEqual(out.joinpath('dependency-tree.txt').read_bytes(), disposition_tree())
            self.assertFalse(out.joinpath('.listing.partial').exists())
            # A tree cut inside its last line keeps the cut (no newline added), so the check sees it.
            cut = disposition_tree()[:-12]
            Path(directory, 'stub').mkdir(exist_ok=True)
            original = self.STUB
            try:
                self.STUB = original.replace('cat "$STUB_DIR/$goal.txt" >> "$target"',
                                             '[ "$goal" = tree ] && cp "$STUB_DIR/cut.txt" "$STUB_DIR/tree.txt"; '
                                             'cat "$STUB_DIR/$goal.txt" >> "$target"')
                Path(directory, 'stub/cut.txt').write_bytes(cut)
                result, _, _ = self.maven(directory)
            finally:
                self.STUB = original
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(out.joinpath('dependency-tree.txt').read_bytes(), cut)
            self.assertEqual(out.joinpath('dependency-list.txt').read_bytes(), disposition_listing())
            # A listing without its header, or no tree after it, cannot be split: no listing.
            for modes in ({'list': 'silent'}, {'tree': 'silent'}):
                result, _, listing = self.maven(directory, modes=modes)
                self.assertEqual((result.returncode, 'complete' in listing), (3, False), modes)

    def test_a_failed_or_partial_resolution_leaves_no_listing(self):
        cases = {
            # (modes, exit code): Maven's own failure, a time bound, a flooded log,
            # a goal run for two projects or none, no output, an empty output.
            'list-fails': ({'list': 'fail'}, 1), 'tree-fails': ({'tree': 'fail'}, 1), 'pom-fails': ({'effective-pom': 'fail'}, 1),
            'reactor': ({'list': 'twice'}, 3), 'tree-reactor': ({'tree': 'twice'}, 3), 'no-goal-line': ({'list': 'none'}, 3),
            'pom-reactor': ({'effective-pom': 'twice'}, 3), 'no-pom-goal-line': ({'effective-pom': 'none'}, 3),
            'no-output': ({'list': 'silent'}, 3), 'empty-output': ({'tree': 'empty'}, 3),
            'no-pom': ({'effective-pom': 'silent'}, 3), 'empty-pom': ({'effective-pom': 'empty'}, 3),
            # The baseline: its failure, its goal for two projects or none, no listing logged, a foreign line in
            # its block, a block without Maven's separator after it (a cut log).
            'baseline-fails': ({'baseline': 'fail'}, 1), 'baseline-reactor': ({'baseline': 'twice'}, 3),
            'baseline-no-goal-line': ({'baseline': 'none'}, 3), 'baseline-noise': ({'baseline': 'noise'}, 3),
            'baseline-unterminated': ({'baseline': 'unterminated'}, 3), 'baseline-silent': ({'baseline': 'silent'}, 3),
            # The all-profiles block: for two projects or none, empty, or not followed by the next goal.
            'profiles-reactor': ({'profiles': 'twice'}, 3), 'profiles-no-goal-line': ({'profiles': 'none'}, 3),
            'profiles-silent': ({'profiles': 'silent'}, 3), 'profiles-last': ({'profiles': 'last'}, 3),
            # A relocation message logged verbatim could forge a listing block: a second header refuses it.
            'baseline-forged-header': ({'baseline': 'forged'}, 3), 'baseline-empty-block': ({'baseline': 'hollow'}, 3),
        }
        for name, (modes, code) in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                result, args, listing = self.maven(directory, modes=modes)
                self.assertEqual(result.returncode, code, (name, result.stderr))
                self.assertFalse({'complete', 'dependency-list.txt', 'dependency-tree.txt', 'effective-pom.xml',
                                  'dependency-baseline.txt', 'maven-profiles.txt'} & set(listing), (name, listing))
        with tempfile.TemporaryDirectory() as directory:
            result, _, listing = self.maven(directory, modes={'list': 'sleep'}, env={'RESOLVE_TIMEOUT': '1'})
            self.assertEqual(result.returncode, 124)
            self.assertNotIn('complete', listing)
            result, _, listing = self.maven(directory, modes={'baseline': 'sleep'}, env={'BASELINE_TIMEOUT': '1'})
            self.assertEqual(result.returncode, 124)
            self.assertNotIn('complete', listing)
            result, _, listing = self.maven(directory, modes={'tree': 'flood'})
            self.assertNotEqual(result.returncode, 0, 'a log over 4 MiB stops the goal')
            self.assertNotIn('complete', listing)
            self.assertLessEqual(Path(directory, 'tmp/disposition/maven.log').stat().st_size, 4194304)

    def test_one_module_per_run_refuses_an_aggregator(self):
        poms = ('<project><modules><module>a</module></modules></project>', '<project>\n  <modules>\n</project>',
                '<project><!-- <modules/> --></project>', '<p:project><p:modules></p:modules></p:project>',
                '<project><subprojects><subproject>a</subproject></subprojects></project>',
                '<project><profiles><profile><modules>\n<module>x</module></modules></profile></profiles></project>')
        with tempfile.TemporaryDirectory() as directory:
            for pom in poms:
                result, args, listing = self.maven(directory, pom=pom)
                self.assertEqual((result.returncode, args, listing), (3, None, []), pom)
            for pom in ('<project><module>x</module></project>', '<project><modulesX/></project>',
                        '<project><properties><modules.dir>x</modules.dir></properties></project>'):
                self.assertEqual(self.maven(directory, pom=pom)[0].returncode, 0, pom)

    def test_unsafe_inputs_never_start_maven(self):
        with tempfile.TemporaryDirectory() as directory:
            result, args, _ = self.maven(directory, settings=False)
            self.assertEqual((result.returncode, args), (2, None))
            self.assertIn('ai-sdlc-maven-settings', result.stderr)
            for module in ('../app', '/etc', 'app/../..', 'app\n../x', 'missing', 'a b'):
                result, args, _ = self.maven(directory, module=module, pom=None) if module != 'missing' else self.maven(
                    directory, module='other', pom=None)
                if module == 'missing':
                    Path(directory, 'source/other/pom.xml').unlink(missing_ok=True)
                    result, args, _ = self.maven(directory, module='other', pom=None)
                self.assertEqual((result.returncode, args), (2, None), module)
            outside = Path(directory, 'outside')
            outside.mkdir()
            outside.joinpath('pom.xml').write_text('<project/>')
            Path(directory, 'source/linked').symlink_to(outside)
            result, args, _ = self.maven(directory, module='linked', pom=None)
            self.assertEqual((result.returncode, args), (2, None))
            Path(directory, 'source/app/pom.xml').unlink()
            Path(directory, 'source/app/pom.xml').symlink_to(outside / 'pom.xml')
            result, args, _ = self.maven(directory, pom=None)
            self.assertEqual((result.returncode, args), (2, None), 'a pom that is a symbolic link')

    def config_verdict(self, directory, name, text):
        mvn = Path(directory, 'source/.mvn')
        mvn.mkdir(parents=True, exist_ok=True)
        config = mvn / name
        config.unlink(missing_ok=True)
        config.write_text(text)
        result, args, _ = self.maven(directory)
        config.unlink()
        return result.returncode, args is not None

    def test_every_mvn_of_the_checkout_is_checked(self):
        # #1732 stage 2 third delta audit: a build run in the module (cd svc && mvn) reads the nearest .mvn, so a
        # module's .mvn could set -Dwithyaml=true or -Pextra for that build only.
        refused = [('maven.config', '-Pextra\n'), ('jvm.config', '-Dwithyaml=true\n'), ('maven.config', '-DexcludeTransitive=true\n'),
                   ('extensions.xml', '<extensions/>\n')]
        with tempfile.TemporaryDirectory() as directory:
            for module, level in (('app', 'app'), ('a/b', 'a'), ('a/b', 'a/b')):
                for name, text in refused:
                    with self.subTest(module=module, level=level, name=name):
                        mvn = Path(directory, 'source', level, '.mvn')
                        mvn.mkdir(parents=True, exist_ok=True)
                        mvn.joinpath(name).write_text(text)
                        result, args, _ = self.maven(directory, module=module)
                        mvn.joinpath(name).unlink()
                        self.assertEqual((result.returncode, args), (2, None), result.stderr)
                        self.assertIn(level + '/.mvn/' + name, result.stderr)
            # A wrapper-only .mvn, and allowed switches, pass at any level.
            Path(directory, 'source/app/.mvn/wrapper').mkdir(parents=True)
            Path(directory, 'source/app/.mvn/wrapper/maven-wrapper.properties').write_text('distributionUrl=x\n')
            Path(directory, 'source/app/.mvn/maven.config').write_text('-B -T 1C\n')
            Path(directory, 'source/app/.mvn/jvm.config').write_text('-Xmx2g -Dfile.encoding=UTF-8\n')
            self.assertEqual(self.maven(directory)[0].returncode, 0)
            # #1732 stage 2 fourth delta audit: a .mvn anywhere in the checkout counts, as an aggregator elsewhere
            # (build/pom.xml with <module>../app</module>) builds the module from there; so does a case variant.
            for path, text in (('build/.mvn/maven.config', '-Pextra\n'), ('build/.mvn/jvm.config', '-Dwithyaml=true\n'),
                               ('other/deep/.mvn/extensions.xml', '<extensions/>\n'), ('build/.MVN/maven.config', '-B\n'),
                               ('build/.Mvn/wrapper/x', 'x\n'), ('app/.mvn/MAVEN.CONFIG', '-B\n'), ('build/.mvn/Jvm.config', '-Xmx1g\n'),
                               ('build/.mvn/EXTENSIONS.XML', '<extensions/>\n')):
                with self.subTest(path=path):
                    target = Path(directory, 'source', path)
                    target.parent.mkdir(parents=True, exist_ok=True)
                    target.write_text(text)
                    result, args, _ = self.maven(directory)
                    shutil.rmtree(Path(directory, 'source', path.split('/')[0]) if path.split('/')[0] != 'app'
                                  else target.parent / 'MAVEN.CONFIG', ignore_errors=True)
                    target.unlink(missing_ok=True)
                    self.assertEqual((result.returncode, args), (2, None), (path, result.stderr))
            # A file named .mvn is refused; a wrapper-only .mvn anywhere passes; .git is not searched.
            Path(directory, 'source/build').mkdir()
            Path(directory, 'source/build/.mvn').write_text('x')
            self.assertEqual(self.maven(directory)[0].returncode, 2)
            Path(directory, 'source/build/.mvn').unlink()
            Path(directory, 'source/build/.mvn/wrapper').mkdir(parents=True)
            Path(directory, 'source/build/.mvn/wrapper/maven-wrapper.properties').write_text('distributionUrl=x\n')
            Path(directory, 'source/.git/.mvn').mkdir(parents=True)
            Path(directory, 'source/.git/.mvn/maven.config').write_text('-Pextra\n')
            self.assertEqual(self.maven(directory)[0].returncode, 0)
            shutil.rmtree(Path(directory, 'source/build'))
            shutil.rmtree(Path(directory, 'source/.git'))
            # A .mvn that is a symbolic link is refused.
            shutil.rmtree(Path(directory, 'source/app/.mvn'))
            Path(directory, 'elsewhere').mkdir()
            Path(directory, 'source/app/.mvn').symlink_to(Path(directory, 'elsewhere'))
            result, args, _ = self.maven(directory)
            self.assertEqual((result.returncode, args), (2, None))

    def test_the_mvn_configs_are_a_fail_closed_allowlist(self):
        with tempfile.TemporaryDirectory() as directory:
            # Every accepted token, together and one by one.
            self.assertEqual(self.config_verdict(directory, 'maven.config', '\n'.join(DISPOSITION_MAVEN_TOKENS) + '\n'), (0, True))
            self.assertEqual(self.config_verdict(directory, 'jvm.config', ' '.join(DISPOSITION_JVM_TOKENS)
                                                 + ' --add-opens java.base/java.util=ALL-UNNAMED\n'), (0, True))
            refused = {
                'maven.config': ['-DexcludeTransitive=true', '-DincludeScope=compile', '-DexcludeScope=test', '-DexcludeGroupIds=g',
                                 '-DincludeArtifactIds=a', '-DexcludeTypes=jar', '-Dmdep.skip=true', '-Dmdep.outputScope=false',
                                 '-DappendOutput=true', '-Dsort=true', '-Dsilent=true', '-q', '--quiet', '-N', '-o', '-f', 'x.xml',
                                 '-s', '-gs', '-P', 'ci', '-Pci', '-pl', '-am', '--fail-never', '-fn', '-X', '-Dstyle.color=always',
                                 '-Dmaven.repo.local=/x', '-Dmaven.ext.class.path=/x.jar', '"-B"', "'-B'", '-B"', '-\\B', '-B;',
                                 '-$x', '-T0', '-Ttwo', '-BeV', '--batch-mode=true', '-e=true', 'clean'],
                'jvm.config': ['-DincludeScope=compile', '-Dmdep.skip=true', '-DexcludeTransitive=true', '-Dx=y',
                               '-XX:Flags=.hotspotrc', '-XX:VMOptionsFile=x', '-XX:+UseG1GC"', '-javaagent:x.jar', '-agentlib:jdwp',
                               '-Xbootclasspath/a:x', '-cp', 'x', '-Dmaven.ext.class.path=/x.jar', '-Dfile.encoding=$X',
                               'java.base/java.lang=ALL-UNNAMED', '--add-opens', '--add-modules=x', '-Xmx', '-Xmx2t'],
            }
            for name, tokens in refused.items():
                for token in tokens:
                    with self.subTest(name=name, token=token):
                        self.assertEqual(self.config_verdict(directory, name, token + '\n'), (2, False))
                        # Not hidden by an accepted neighbour or a missing final newline.
                        self.assertEqual(self.config_verdict(directory, name, ('-B ' if name == 'maven.config' else '-Xmx1g ')
                                                             + token), (2, False))
            # A symbolic link, an oversized file and core extensions are refused too.
            mvn = Path(directory, 'source/.mvn')
            mvn.joinpath('jvm.config').symlink_to('/etc/hostname')
            self.assertEqual(self.maven(directory)[0].returncode, 2)
            mvn.joinpath('jvm.config').unlink()
            self.assertEqual(self.config_verdict(directory, 'jvm.config', '-Xmx1g\n' * 9400), (2, False))
            mvn.joinpath('extensions.xml').write_text('<extensions/>')
            result, args, _ = self.maven(directory)
            self.assertEqual((result.returncode, args), (2, None))
            self.assertIn('extensions.xml', result.stderr)

    def test_the_allowlist_admits_no_mutation_of_an_accepted_token(self):
        # Generated mutations (case, quoting, escapes, prefixes, suffixes, separators) of every
        # accepted token: each is either itself accepted (it is in the list) or refused.
        accepted = {'maven.config': set(DISPOSITION_MAVEN_TOKENS), 'jvm.config': set(DISPOSITION_JVM_TOKENS)}
        script = step('maven-dependency-disposition', 'maven')['script']
        functions = (script[script.index('matches() {'):script.index('rm -f --')]
                     + script[script.index('plain='):script.index('for found in', script.index('plain='))])
        checker = functions + textwrap_dedent(r"""
            verdict() {
              if ! matches "$2" "$plain"; then echo refused; return; fi
              if [ "$1" = maven.config ]; then maven_token "$2" && echo accepted || echo refused
              else jvm_token "$2" && echo accepted || echo refused; fi
            }
            while IFS='	' read -r file token; do printf '%s\n' "$(verdict "$file" "$token")"; done
            """)
        mutations = []
        for name, tokens in accepted.items():
            for token in sorted(tokens):
                for mutated in {token.upper(), token.lower(), token.swapcase(), '"%s"' % token, "'%s'" % token, '\\' + token,
                                token + '=true', token + 'x', 'x' + token, '-' + token, token[1:], token[:-1], token + ';',
                                token + '$x', token.replace('=', '=='), token.replace('-', '_'), token.replace('.', '-'),
                                token + '/', token.replace('D', 'd', 1)}:
                    if mutated and '\t' not in mutated and '\n' not in mutated and ' ' not in mutated:
                        mutations.append((name, mutated))
        result = subprocess.run(['bash', '-c', checker], input=''.join('%s\t%s\n' % m for m in mutations), capture_output=True,
                                text=True, timeout=300)
        verdicts = result.stdout.split('\n')[:-1]
        self.assertEqual(len(verdicts), len(mutations), result.stderr)
        false_accepts = [m for m, v in zip(mutations, verdicts) if v == 'accepted' and m[1] not in accepted[m[0]]
                         and not self.equivalent_shape(*m)]
        self.assertEqual(false_accepts, [])
        self.assertGreater(len(mutations), 500)

    @staticmethod
    def equivalent_shape(name, token):
        # The allowlist accepts value patterns, not only listed literals: another size or thread
        # count, another JVM boolean flag or another encoding is the same reviewed switch.
        return bool(re.fullmatch(r'(-T|--threads=)?[1-9][0-9]{0,2}(\.[0-9])?C?' if name == 'maven.config' else
                                 r'-Xm[sx][1-9][0-9]{0,5}[kKmMgG]?|-Xss[1-9][0-9]{0,5}[kKmMgG]?|-XX:[+-][A-Za-z0-9]{1,80}'
                                 r'|-XX:(MaxRAMPercentage|InitialRAMPercentage|MinRAMPercentage)=[0-9]{1,3}(\.[0-9]{1,3})?'
                                 r'|-XX:(MaxMetaspaceSize|ReservedCodeCacheSize)=[1-9][0-9]{0,5}[kKmMgG]?|-XX:TieredStopAtLevel=[0-4]'
                                 r'|-Dfile\.encoding=[A-Za-z0-9_-]{1,40}|-Duser\.(language|country)=[A-Za-z]{2,3}'
                                 r'|--add-(opens|exports)=[A-Za-z0-9.]+/[A-Za-z0-9.]+=[A-Za-z0-9.,-]+', token))

    # -- decide step -----------------------------------------------------------------------------

    def decide(self, directory, code='0', issue=None, listing=None, tree=None, marker=None, revision=DISPOSITION_SHA,
               output=None, prepare=None, pom=None, baseline=None, profiles=None, module_pom=None,
               repository='os-santiago/quarkus-super-heroes'):
        d = Path(directory)
        for sub in ('listing', 'decide', 'tekton', 'checkout', 'home', 'cache'):
            shutil.rmtree(d / sub, ignore_errors=True)
            (d / sub).mkdir()
        listing = disposition_listing() if listing is None else listing
        tree = disposition_tree() if tree is None else tree
        pom = disposition_pom() if pom is None else pom
        if listing is not False:
            (d / 'listing/dependency-list.txt').write_bytes(listing)
        if tree is not False:
            (d / 'listing/dependency-tree.txt').write_bytes(tree)
        if pom is not False:
            (d / 'listing/effective-pom.xml').write_bytes(pom)
        baseline = (listing or b'') if baseline is None else baseline
        if baseline is not False:
            (d / 'listing/dependency-baseline.txt').write_bytes(baseline)
        profiles = disposition_profiles() if profiles is None else profiles
        if profiles is not False:
            (d / 'listing/maven-profiles.txt').write_bytes(profiles)
        # The checkout the decide step reads the module's POM (and local parents) from.
        (d / 'checkout/rest-villains').mkdir()
        (d / 'checkout/rest-villains/pom.xml').write_bytes(disposition_module_pom() if module_pom is None else module_pom)
        marker = (sentinel(listing or b'', tree or b'', pom or b'', baseline or b'', profiles or b'')
                  if marker is None else marker)
        if marker is not False:
            (d / 'listing/complete').write_bytes(marker)
        if code is not None:
            (d / 'tekton/exit-code').write_text(code)
        if prepare:
            prepare(d)
        issue = (DISPOSITION_FIXTURES / 'issue-124.md').read_text() if issue is None else issue
        script = step('maven-dependency-disposition', 'decide')['script']
        output = output or str(d / 'ws/dependency-disposition')
        env = {'MODULE': 'rest-villains', 'OUTPUT': output, 'ISSUE': issue, 'REPOSITORY': repository,
               'REVISION': revision, 'TIMESTAMP': '2026-12-25T08:00:00Z', 'MAVEN_EXIT_CODE_PATH': str(d / 'tekton/exit-code'),
               'RESULT': str(d / 'tekton/summary'), 'LISTING': str(d / 'listing'), 'WORK': str(d / 'decide'),
               'PYTHONDONTWRITEBYTECODE': '1', 'SOURCE': str(d / 'checkout'), 'HOME': str(d / 'home'),
               'CACHE': str(d / 'cache')}
        result = execute(script, env)
        self.assertEqual(result.returncode, 0, result.stderr)
        text = Path(d, 'tekton/summary').read_text()
        # Within the kubelet's share for this pod's five containers (two init containers, three steps).
        self.assertLessEqual(len(termination_message(text)), 12288 // 5, text)
        return json.loads(text), Path(output)

    def test_decide_reports_the_seeded_dispositions_with_their_evidence(self):
        for number, justification in ((124, 'component_not_present'), (125, 'vulnerable_code_not_present')):
            with self.subTest(number=number), tempfile.TemporaryDirectory() as directory:
                summary, out = self.decide(directory, issue=(DISPOSITION_FIXTURES / ('issue-%d.md' % number)).read_text())
                self.assertEqual((summary['outcome'], summary['justification'], summary['reason']), ('not_affected', justification, None))
                self.assertEqual((summary['mavenExitCode'], summary['listingVerified'], summary['listingArtifacts'],
                                  summary['treeArtifacts'], summary['comment'], summary['vex']), (0, True, 453, 453, True, True))
                self.assertEqual(summary['recordSHA256'], hashlib.sha256(out.joinpath('disposition.json').read_bytes()).hexdigest())
                self.assertEqual(summary['listingSHA256'], hashlib.sha256(disposition_listing()).hexdigest())
                self.assertEqual(sorted(p.name for p in out.iterdir()), ['comment.md', 'dependency-baseline.txt', 'dependency-list.txt',
                                                                         'dependency-tree.txt', 'disposition.json', 'effective-pom.xml',
                                                                         'maven-profiles.txt', 'summary.json', 'vex.json'])
                self.assertEqual(record_of(out)['resolution']['baseline']['artifacts'], 453)
                self.assertEqual(record_of(out)['resolution']['profiles']['propertyKeyed'], ['it-coverage:it-coverage', 'native:native'])
                record = json.loads(out.joinpath('disposition.json').read_text())
                self.assertEqual((record['revision'], record['module'], record['resolution']['crossCheck']['artifacts']),
                                 (DISPOSITION_SHA, 'rest-villains', 453))
                self.assertEqual(record['resolution']['effectivePom']['sha256'], hashlib.sha256(disposition_pom()).hexdigest())

    def assertUndetermined(self, summary, reason, verified=False):
        self.assertEqual((summary['outcome'], summary['justification'], summary['reason'], summary['listingVerified'],
                          summary['comment'], summary['vex']), ('undetermined', None, reason, verified, False, False))

    def test_every_resolver_or_integrity_failure_is_undetermined(self):
        listing, tree, pom = disposition_listing(), disposition_tree(), disposition_pom()
        cut = b'\n'.join(listing.split(b'\n')[:100]) + b'\n'
        cases = {
            'maven-failed': (dict(code='1'), 'resolution-failed', False),
            'timed-out': (dict(code='124'), 'resolution-failed', False),
            'refused-input': (dict(code='2'), 'resolution-failed', False),
            'integrity': (dict(code='3'), 'resolution-failed', False),
            'no-exit-code': (dict(code=None), 'resolution-failed', False),
            'garbled-exit-code': (dict(code='0x'), 'resolution-failed', False),
            'no-sentinel': (dict(marker=False), 'resolution-failed', False),
            'malformed-sentinel': (dict(marker=sentinel(listing, tree) + b'x'), 'resolution-failed', False),
            'listing-cut-after-the-sentinel': (dict(listing=cut, marker=sentinel(listing, tree)), 'resolution-failed', False),
            'tree-changed-after-the-sentinel': (dict(tree=tree[:-50], marker=sentinel(listing, tree)), 'resolution-failed', False),
            'no-listing': (dict(listing=False), 'resolution-failed', False),
            'no-tree': (dict(tree=False), 'resolution-failed', False),
            # Maven itself cut the listing at a line boundary: the sentinel matches, the tree does not.
            'cut-before-the-sentinel': (dict(listing=cut), 'resolution-incomplete', True),
            'empty-listing': (dict(listing=b''), 'resolution-failed', True),
            'tree-of-another-run': (dict(tree=tree.replace(b'commons-text:jar:1.15.0', b'commons-text:jar:1.14.0')),
                                    'resolution-incomplete', True),
            'oversized-listing': (dict(listing=listing * 60), 'resolution-too-large', True),
            # The digest covers the whole file, so an oversized file is verified only when it matches.
            'oversized-listing-changed-after-the-sentinel': (dict(listing=listing * 60, marker=sentinel(listing * 59, tree)),
                                                             'resolution-failed', False),
            # The effective POM of the same run (#1732 stage 2 audit).
            'v1-sentinel': (dict(marker=b'ai-sdlc-dependency-listing v1\n' + sentinel(listing, tree).split(b'\n', 1)[1].rsplit(
                b'pom ', 1)[0]), 'resolution-failed', False),
            'v2-sentinel': (dict(marker=b'ai-sdlc-dependency-listing v2\n' + sentinel(listing, tree).split(b'\n', 1)[1].rsplit(
                b'baseline ', 1)[0]), 'resolution-failed', False),
            # The baseline (#1732 stage 2 delta audit).
            'no-baseline': (dict(baseline=False), 'resolution-failed', False),
            'baseline-changed-after-the-sentinel': (dict(baseline=cut, marker=sentinel(listing, tree)), 'resolution-failed', False),
            'baseline-drift': (dict(baseline=listing.replace(b'commons-text:jar:1.15.0', b'commons-text:jar:1.14.0', 1)),
                               'resolution-drift', True),
            'v3-sentinel': (dict(marker=b'ai-sdlc-dependency-listing v3\n' + sentinel(listing, tree).split(b'\n', 1)[1].rsplit(
                b'profiles ', 1)[0]), 'resolution-failed', False),
            # The profiles (#1732 stage 2 second delta audit): the reported block under the sentinel, the module's
            # POM read from the checkout.
            'no-profiles': (dict(profiles=False), 'resolution-failed', False),
            'profiles-changed-after-the-sentinel': (dict(profiles=disposition_profiles()[:-20], marker=sentinel(listing, tree)),
                                                    'resolution-failed', False),
            'profiles-of-another-project': (dict(profiles=disposition_profiles().replace(b'rest-villains', b'rest-heroes')),
                                            'resolution-malformed', True),
            'profile-maven-did-not-report': (dict(profiles=disposition_profiles().replace(
                b'  Profile Id: native (Active: false, Source: pom)\n', b'')), 'resolution-malformed', True),
            'jdk-profile': (dict(module_pom=disposition_module_pom().replace(
                b'<activation>\n        <property>\n          <name>native</name>\n        </property>\n      </activation>',
                b'<activation><jdk>[11,25)</jdk></activation>', 1)), 'resolution-profile-conditional', True),
            'local-repository-profile': (dict(module_pom=disposition_module_pom().replace(
                b'<name>native</name>', b'<name>!maven.repo.local</name>', 1)), 'resolution-profile-conditional', True),
            'no-module-pom': (dict(prepare=lambda d: (d / 'checkout/rest-villains/pom.xml').unlink()), 'resolution-failed', True),
            'no-pom': (dict(pom=False), 'resolution-failed', False),
            'pom-changed-after-the-sentinel': (dict(pom=pom.replace(b'<version>3.7.0</version>', b'<version>3.7.1</version>', 1),
                                                    marker=sentinel(listing, tree)), 'resolution-failed', False),
            'narrowing-pom': (dict(pom=pom.replace(b'<version>3.7.0</version>', b'<version>3.7.0</version><configuration>'
                                                   b'<includeScope>compile</includeScope></configuration>', 1)),
                              'resolution-narrowed', True),
            'pom-of-another-project': (dict(pom=pom.replace(b'<artifactId>rest-villains</artifactId>',
                                                            b'<artifactId>rest-heroes</artifactId>', 1)), 'resolution-malformed', True),
            'oversized-pom': (dict(pom=pom * 20), 'resolution-too-large', True),
        }
        for name, (kwargs, reason, verified) in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as directory:
                summary, out = self.decide(directory, **kwargs)
                self.assertUndetermined(summary, reason, verified)
                self.assertFalse(out.joinpath('vex.json').exists(), name)
                # The record carries Maven's real exit code (255 when unreadable), never a forced 0.
                code = kwargs.get('code', '0')
                expected = int(code) if code is not None and re.fullmatch('[0-9]{1,3}', code) else 255
                record = json.loads(out.joinpath('disposition.json').read_text())
                self.assertEqual((summary['mavenExitCode'], record['resolution']['exitCode']), (expected, expected), name)
        with tempfile.TemporaryDirectory() as directory:
            def links(d):
                (d / 'listing/dependency-list.txt').unlink()
                (d / 'listing/dependency-list.txt').symlink_to(DISPOSITION_FIXTURES / 'rest-villains-cc84539e.list')
            self.assertUndetermined(self.decide(directory, prepare=links)[0], 'resolution-failed')

            def pom_link(d):
                (d / 'listing/effective-pom.xml').unlink()
                (d / 'listing/effective-pom.xml').symlink_to(DISPOSITION_FIXTURES / 'rest-villains-cc84539e.effective-pom.xml')
            self.assertUndetermined(self.decide(directory, prepare=pom_link)[0], 'resolution-failed')

    def test_decide_reads_parent_poms_where_maven_did(self):
        # A repository parent: from the private local repository first, then the cache. Its profile must be
        # one Maven reported, and its activation is checked like the module's.
        parent = (b'<parent><groupId>org.example</groupId><artifactId>corp</artifactId><version>1</version>'
                  b'<relativePath/></parent>')
        module_pom = disposition_module_pom().replace(b'<modelVersion>4.0.0</modelVersion>',
                                                      b'<modelVersion>4.0.0</modelVersion>' + parent, 1)
        profiles = disposition_profiles().replace(b'  Profile Id: native', b'  Profile Id: corp-release (Active: false, '
                                                  b'Source: pom)\n  Profile Id: native', 1)

        def corp(activation):
            return (b'<project><groupId>org.example</groupId><artifactId>corp</artifactId><version>1</version><profiles>'
                    b'<profile><id>corp-release</id><activation>' + activation + b'</activation></profile></profiles></project>')

        def place(where, activation):
            def prepare(d):
                path = d / where / 'repository/org/example/corp/1'
                path.mkdir(parents=True)
                path.joinpath('corp-1.pom').write_bytes(corp(activation))
            return prepare
        for where in ('home', 'cache'):
            with self.subTest(where=where), tempfile.TemporaryDirectory() as directory:
                release = b'<property><name>release</name></property>'
                summary, out = self.decide(directory, module_pom=module_pom, profiles=profiles, prepare=place(where, release))
                self.assertEqual(summary['outcome'], 'not_affected', summary)
                self.assertEqual([m['source'] for m in record_of(out)['resolution']['profiles']['models']],
                                 ['checkout', 'repository'])
                summary, _ = self.decide(directory, module_pom=module_pom, profiles=profiles,
                                         prepare=place(where, b'<jdk>[11,25)</jdk>'))
                self.assertUndetermined(summary, 'resolution-profile-conditional', True)

    def test_decide_always_publishes_a_summary(self):
        with tempfile.TemporaryDirectory() as directory:
            summary, _ = self.decide(directory, issue='No advisory here.\n')
            self.assertEqual((summary['outcome'], summary['reason']), (None, 'no-advisory'))
            summary, _ = self.decide(directory, issue='x' * (64 * 1024 + 1))
            self.assertUndetermined(summary, 'issue-too-large', True)
            summary, _ = self.decide(directory, revision='main')
            self.assertUndetermined(summary, 'check-refused', True)
            self.assertIsNone(summary['revision'])
            # An output directory that cannot be created is a check error, still a summary.
            Path(directory, 'blocker').write_text('')
            summary, _ = self.decide(directory, output=directory + '/blocker/out')
            self.assertUndetermined(summary, 'check-error')
            # A stale or planted output is replaced, never followed.
            target = Path(directory, 'elsewhere')
            target.mkdir()
            target.joinpath('vex.json').write_text('{}')
            Path(directory, 'planted').symlink_to(target)
            summary, out = self.decide(directory, output=directory + '/planted')
            self.assertEqual(summary['outcome'], 'not_affected')
            self.assertFalse(out.is_symlink())
            self.assertEqual(sorted(p.name for p in target.iterdir()), ['vex.json'])
            summary, out = self.decide(directory, code='1', output=directory + '/planted')
            self.assertEqual(sorted(p.name for p in out.iterdir()), ['disposition.json', 'summary.json'], 'no stale comment or VEX')


    # -- #1732 stage 3: the #1755 audit carry-overs and the routing summary ----------------------

    WRAPPER_FIXTURE = DISPOSITION_FIXTURES / 'maven-wrapper-sha256.json'

    def test_the_wrapper_digest_list_is_the_fixtures(self):
        script = step('maven-dependency-disposition', 'maven')['script']
        listed = script.split("wrapper_sha256='\n", 1)[1].split("\n'\n", 1)[0].split('\n')
        fixture = json.loads(self.WRAPPER_FIXTURE.read_text())['files']
        self.assertEqual(sorted(listed), sorted({e['sha256'] for entries in fixture.values() for e in entries}))
        self.assertEqual(sorted(fixture), ['maven-wrapper.jar', 'mvnw', 'mvnw.cmd', 'mvnwDebug', 'mvnwDebug.cmd'])

    def test_only_published_wrapper_files_pass(self):
        fixture = json.loads(self.WRAPPER_FIXTURE.read_text())['files']
        with tempfile.TemporaryDirectory() as directory:
            for name in ('mvnw', 'app/mvnw.cmd', 'tools/x/MVNW', '.mvn/wrapper/maven-wrapper.jar', 'app/mvnwDebug'):
                with self.subTest(name=name):
                    target = Path(directory, 'source', name)
                    target.parent.mkdir(parents=True, exist_ok=True)
                    target.write_text('#!/bin/sh\nexec mvn -Pproduction "$@"\n')
                    result, args, _ = self.maven(directory)
                    target.unlink()
                    self.assertEqual((result.returncode, args), (2, None), result.stderr)
                    self.assertIn('is not a published Maven Wrapper file', result.stderr)
            # The positive twin: a file whose digest the list holds passes. The published scripts are not in
            # the repository; a stand-in listed through a patched digest list proves the comparison.
            stand_in = b'#!/bin/sh\n# stand-in wrapper\n'
            digest = hashlib.sha256(stand_in).hexdigest()
            Path(directory, 'source/mvnw').write_bytes(stand_in)
            original = step('maven-dependency-disposition', 'maven')['script']
            some = fixture['mvnw'][0]['sha256']
            self.assertIn(some, original)
            with patch(__name__ + '.step', lambda task, name, _s=step: dict(
                    _s(task, name), script=_s(task, name)['script'].replace(some, digest))):
                result, args, _ = self.maven(directory)
            self.assertEqual(result.returncode, 0, result.stderr)
            # A symbolic link, even to a published file, is refused.
            Path(directory, 'source/mvnw').unlink()
            Path(directory, 'real-mvnw').write_bytes(stand_in)
            Path(directory, 'source/mvnw').symlink_to(Path(directory, 'real-mvnw'))
            with patch(__name__ + '.step', lambda task, name, _s=step: dict(
                    _s(task, name), script=_s(task, name)['script'].replace(some, digest))):
                result, args, _ = self.maven(directory)
            self.assertEqual((result.returncode, args), (2, None), result.stderr)

    def test_a_symbolic_link_to_a_directory_outside_the_checkout_is_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            outside = Path(directory, 'outside/.mvn')
            outside.mkdir(parents=True)
            outside.joinpath('maven.config').write_text('-Pextra\n')
            Path(directory, 'source').mkdir()
            Path(directory, 'source/build-link').symlink_to(Path(directory, 'outside'))
            result, args, _ = self.maven(directory)
            self.assertEqual((result.returncode, args), (2, None), result.stderr)
            self.assertIn('build-link is a symbolic link to a directory outside the checkout', result.stderr)
            # Twins: a link to a directory inside the checkout, and a link to a file outside it, pass.
            Path(directory, 'source/build-link').unlink()
            Path(directory, 'source/inside').mkdir()
            Path(directory, 'source/build-link').symlink_to(Path(directory, 'source/inside'))
            Path(directory, 'notes.txt').write_text('x')
            Path(directory, 'source/notes-link').symlink_to(Path(directory, 'notes.txt'))
            self.assertEqual(self.maven(directory)[0].returncode, 0)
            # A relative link that climbs out counts the same.
            Path(directory, 'source/build-link').unlink()
            Path(directory, 'source/build-link').symlink_to('../outside')
            self.assertEqual(self.maven(directory)[0].returncode, 2)
            # #1795 audit LOW-2. B4: a link below the outside directory (its parent's .mvn applies).
            Path(directory, 'outside/sub').mkdir()
            Path(directory, 'source/build-link').unlink()
            Path(directory, 'source/build-link').symlink_to('../outside/sub')
            result = self.maven(directory)[0]
            self.assertEqual(result.returncode, 2, result.stderr)
            self.assertIn('build-link is a symbolic link to a directory outside the checkout', result.stderr)
            # B5: a sibling directory sharing the checkout's name as a prefix is outside it.
            Path(directory, 'source-evil').mkdir()
            Path(directory, 'source/build-link').unlink()
            Path(directory, 'source/build-link').symlink_to(Path(directory, 'source-evil'))
            result = self.maven(directory)[0]
            self.assertEqual(result.returncode, 2, result.stderr)
            self.assertIn('build-link is a symbolic link to a directory outside the checkout', result.stderr)

    def test_control_characters_in_searched_paths_are_refused(self):
        # #1755 audit carry-over: a test with a newline in the path.
        with tempfile.TemporaryDirectory() as directory:
            for path in ('odd\nname/.mvn/maven.config', 'tab\tdir/.mvn/jvm.config'):
                with self.subTest(path=path):
                    target = Path(directory, 'source', path)
                    target.parent.mkdir(parents=True)
                    target.write_text('-B\n')
                    result, args, _ = self.maven(directory)
                    shutil.rmtree(Path(directory, 'source', path.split('/')[0]))
                    self.assertEqual((result.returncode, args), (2, None), result.stderr)
                    self.assertIn('a .mvn path has a control character', result.stderr)
            Path(directory, 'source/new\nline').mkdir()
            Path(directory, 'source/new\nline/link').symlink_to(Path(directory, 'source/app'))
            result, args, _ = self.maven(directory)
            self.assertEqual((result.returncode, args), (2, None), result.stderr)
            self.assertIn('a symbolic link path has a control character', result.stderr)
            shutil.rmtree(Path(directory, 'source/new\nline'))
            Path(directory, 'source/new\nline').mkdir()
            Path(directory, 'source/new\nline/mvnw').write_text('x')
            result, args, _ = self.maven(directory)
            self.assertIn('a wrapper path has a control character', result.stderr)

    def test_a_failed_search_refuses(self):
        # #1755 audit carry-over: the find under process substitution had an unchecked status.
        with tempfile.TemporaryDirectory() as directory:
            for failing in ('-iname .mvn', '-type l', '-iname mvnw', '-maxdepth 1'):
                with self.subTest(search=failing):
                    shim = Path(directory, 'bin/find')
                    shim.parent.mkdir(parents=True, exist_ok=True)
                    shim.write_text('#!/bin/bash\ncase " $* " in *" %s "*) /usr/bin/find "$@"; exit 1;; esac\n'
                                    'exec /usr/bin/find "$@"\n' % failing)
                    shim.chmod(0o755)
                    Path(directory, 'source/app/.mvn').mkdir(parents=True, exist_ok=True)
                    result, args, _ = self.maven(directory)
                    shim.unlink()
                    self.assertEqual((result.returncode, args), (2, None), result.stderr)
                    self.assertIn('failed', result.stderr)
            self.assertEqual(self.maven(directory)[0].returncode, 0, 'the twin: find succeeds')

    def test_the_summary_binds_the_issue_advisory_and_packages(self):
        for number, rows in ((124, [{'coordinates': 'org.springframework:spring-beans', 'fixed': '5.3.18', 'status': 'not-present',
                                     'lowestResolved': None, 'resolvedCount': 0, 'scopes': []}]),
                             (125, [{'coordinates': 'org.apache.commons:commons-text', 'fixed': '1.10.0', 'status': 'fixed',
                                     'lowestResolved': '1.15.0', 'resolvedCount': 1, 'scopes': ['compile']}])):
            with self.subTest(number=number), tempfile.TemporaryDirectory() as directory:
                issue = (DISPOSITION_FIXTURES / ('issue-%d.md' % number)).read_text()
                summary, _ = self.decide(directory, issue=issue)
                self.assertEqual(sorted(summary), sorted(disposition_tool.SUMMARY_FIELDS))
                self.assertEqual(summary['issueSHA256'], hashlib.sha256(issue.encode()).hexdigest())
                self.assertEqual(Path(directory, 'decide/issue.md').read_bytes(), issue.encode())
                self.assertEqual(summary['advisorySource'], 'issue')
                self.assertEqual(summary['advisories'], ['CVE-2022-22965'] if number == 124 else ['CVE-2022-42889'])
                self.assertEqual(summary['packages'], rows)
                self.assertEqual(summary['uncoveredProfiles'], ['it-coverage:it-coverage', 'native:native'])
                self.assertIsNone(summary['wrapperMavenVersion'])
                self.assertEqual(summary['repository'], 'os-santiago/quarkus-super-heroes')

    def test_the_summary_repository_uses_the_checks_grammar(self):
        # #1805 item 3: the step reuses vuln_disposition.REPOSITORY, the dependency_dispositions column check,
        # so a summary can never bind a repository the routing tables refuse.
        self.assertNotIn("env['REPOSITORY'] if re.", step('maven-dependency-disposition', 'decide')['script'])
        for repository, expected in (('os-santiago/quarkus-super-heroes', 'os-santiago/quarkus-super-heroes'),
                                     ('os-santiago/.hidden', None), ('os-santiago/-x', None), ('o/' + 'r' * 100, 'o/' + 'r' * 100),
                                     ('o/' + 'r' * 101, None)):
            with self.subTest(repository=repository), tempfile.TemporaryDirectory() as directory:
                summary, _ = self.decide(directory, repository=repository)
                self.assertEqual(summary['repository'], expected)
                self.assertEqual(disposition_tool.REPOSITORY.fullmatch(repository) is not None, expected is not None)

    def test_the_step_sets_only_the_enumerated_reasons(self):
        # #1795 audit LOW-4: every reason the decide step sets itself is in SUMMARY_REASONS, and each is used.
        script = step('maven-dependency-disposition', 'decide')['script']
        decide = script[script.index("python3 -I - <<'DECIDE'"):]
        setter = r"reason(?:'\])?\s*=\s*'([a-z-]+)'"
        used = set(re.findall(setter, decide)) | set(re.findall(setter, inspect.getsource(disposition_tool.encode_summary)))
        self.assertEqual(used, set(disposition_tool.SUMMARY_REASONS))
        self.assertFalse(set(disposition_tool.SUMMARY_REASONS) & set(re.findall(r"ListingError\('([a-z-]+)'",
                                                                                     Path(disposition_tool.__file__).read_text())))

    def test_the_summary_names_a_marker_source(self):
        # Routing refuses the marker source in 3a, so the summary must say which source the check read.
        marker = disposition_tool.render_marker({'ecosystem': 'maven', 'module': 'rest-villains', 'packages': [
            {'advisories': ['CVE-2022-42889'], 'coordinates': 'org.apache.commons:commons-text', 'fixed': '1.10.0'}]})
        with tempfile.TemporaryDirectory() as directory:
            summary, _ = self.decide(directory, issue='An issue.\n\n' + marker + '\n')
            self.assertEqual((summary['advisorySource'], summary['advisories']), ('marker', ['CVE-2022-42889']))

    def test_the_wrapper_maven_version_is_recorded_from_the_nearest_wrapper(self):
        url = 'distributionUrl=https\\://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/{0}/apache-maven-{0}-bin.zip\n'

        def wrapper(where, version):
            def prepare(d):
                target = d / 'checkout' / where / '.mvn/wrapper/maven-wrapper.properties'
                target.parent.mkdir(parents=True, exist_ok=True)
                target.write_text('wrapperVersion=3.3.4\n' + (url.format(version) if version else 'distributionUrl=https://example.org/m.zip\n'))
            return prepare
        cases = (('', '3.10.1', '3.10.1'), ('rest-villains', '3.9.9', '3.9.9'), ('', None, None))
        for where, version, expected in cases:
            with self.subTest(where=where, version=version), tempfile.TemporaryDirectory() as directory:
                summary, _ = self.decide(directory, prepare=wrapper(where, version))
                self.assertEqual(summary['wrapperMavenVersion'], expected)
                self.assertEqual(summary['outcome'], 'not_affected', 'evidence only')

        def both(d):
            wrapper('', '3.10.1')(d)
            wrapper('rest-villains', '3.9.9')(d)
        with tempfile.TemporaryDirectory() as directory:
            self.assertEqual(self.decide(directory, prepare=both)[0]['wrapperMavenVersion'], '3.9.9', 'the module wins')

        def duplicated(d):
            # Properties.load keeps the last entry: several distributionUrl entries name no version.
            target = d / 'checkout' / '.mvn/wrapper/maven-wrapper.properties'
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text('wrapperVersion=3.3.4\n' + url.format('3.9.9') + url.format('3.9.12'))
        with tempfile.TemporaryDirectory() as directory:
            self.assertIsNone(self.decide(directory, prepare=duplicated)[0]['wrapperMavenVersion'], 'ambiguous wrapper')

    def test_an_oversized_summary_is_minimal_undetermined_and_drops_the_evidence(self):
        group = 'org.' + 'g' * 90
        lines = [f'> rest-villains: CVE-2099-{n:04d} high, package {group}:artifact-{n:02d}-{"a" * 80}, fixed in 1.0.'
                 for n in range(16)]
        issue = 'Advisories.\n\n' + '\n'.join(lines) + '\n'
        with tempfile.TemporaryDirectory() as directory:
            summary, out = self.decide(directory, issue=issue)
            self.assertEqual((summary['outcome'], summary['justification'], summary['reason']),
                             ('undetermined', None, 'summary-too-large'))
            self.assertEqual((summary['packages'], summary['advisories'], summary['comment'], summary['vex']), ([], [], False, False))
            self.assertFalse(out.joinpath('comment.md').exists())
            self.assertFalse(out.joinpath('vex.json').exists())
            self.assertEqual(summary['issueSHA256'], hashlib.sha256(issue.encode()).hexdigest())
            self.assertEqual(record_of(out)['outcome'], 'not_affected', 'the check itself decided; only the summary was too large')

    def test_the_result_is_never_written_through_an_earlier_name(self):
        with tempfile.TemporaryDirectory() as directory:
            target = Path(directory, 'elsewhere')
            target.write_text('untouched')

            def plant(d):
                (d / 'tekton/summary').symlink_to(target)
            summary, _ = self.decide(directory, prepare=plant)
            self.assertEqual(summary['outcome'], 'not_affected')
            self.assertEqual(target.read_text(), 'untouched')
            self.assertFalse(Path(directory, 'tekton/summary').is_symlink())


def textwrap_dedent(text):
    import textwrap
    return textwrap.dedent(text)


class MavenDependencyDispositionRunToolTests(unittest.TestCase):
    OTEL = PROJECTS_DIR / 'otel-example-quarkus.json'

    def issue_file(self, directory, text=None):
        path = Path(directory, 'issue.md')
        path.write_text((DISPOSITION_FIXTURES / 'issue-124.md').read_text() if text is None else text)
        return str(path)

    def test_the_issue_is_checked_before_any_cluster_access(self):
        with tempfile.TemporaryDirectory() as directory:
            text, advisory = runner.disposition_issue(self.issue_file(directory))
            self.assertEqual(advisory['module'], 'rest-villains')
            for bad, message in (('no advisory\n', 'no dependency advisory'), ('', '1 to'), ('x' * 16385, '1 to'),
                                 ('> a: CVE-2022-1234 high, package g:a, fixed in soon.\n', 'no valid')):
                with self.assertRaisesRegex(ValueError, message):
                    runner.disposition_issue(self.issue_file(directory, bad))
            Path(directory, 'issue.md').write_bytes(b'\xff')
            with self.assertRaisesRegex(ValueError, 'UTF-8'):
                runner.disposition_issue(str(Path(directory, 'issue.md')))
        self.assertEqual(runner.disposition_timestamp(lambda: __import__('datetime').datetime(
            2026, 12, 25, 5, 0, 0, tzinfo=__import__('datetime').timezone(__import__('datetime').timedelta(hours=-3)))),
            '2026-12-25T08:00:00Z')

    def test_rendered_run_binds_the_read_only_cache_and_the_manager_settings(self):
        issue = (DISPOSITION_FIXTURES / 'issue-124.md').read_text()
        rendered = runner.maven_dependency_disposition_run('os-santiago/quarkus-super-heroes', SHA, 'rest-villains', issue,
                                                           '2026-12-25T08:00:00Z')
        spec = rendered['spec']
        self.assertEqual(spec['pipelineRef'], {'name': 'ai-sdlc-maven-dependency-disposition'})
        self.assertEqual({p['name']: p['value'] for p in spec['params']}, {
            'repository': 'os-santiago/quarkus-super-heroes', 'revision': SHA, 'module': 'rest-villains', 'issue': issue,
            'timestamp': '2026-12-25T08:00:00Z'})
        self.assertEqual(spec['workspaces'][1:], [
            {'name': 'maven-cache', 'persistentVolumeClaim': {'claimName': tekton.cache_claim('os-santiago/quarkus-super-heroes'),
                                                               'readOnly': True}},
            {'name': 'maven-settings', 'configMap': {'name': 'ai-sdlc-maven-settings'}}])
        self.assertNotIn('taskRunSpecs', spec)
        for bad in ('2026-12-25 08:00:00', '2026-12-25T08:00:00+00:00', ''):
            with self.assertRaisesRegex(ValueError, 'timestamp'):
                runner.maven_dependency_disposition_run('os-santiago/quarkus-super-heroes', SHA, 'rest-villains', issue, bad)
        with self.assertRaisesRegex(ValueError, 'issue body'):
            runner.maven_dependency_disposition_run('os-santiago/quarkus-super-heroes', SHA, 'rest-villains', 'x' * 16385,
                                                    '2026-12-25T08:00:00Z')

    def test_only_the_current_base_head_a_catalog_module_and_the_manager(self):
        with tempfile.TemporaryDirectory() as directory:
            issue = self.issue_file(directory)
            cli = ['maven-dependency-disposition', '--project', str(PROJECT), '--issue-file', issue]
            with patch.object(runner, 'base_head', return_value='0' * 40), self.assertRaisesRegex(ValueError, 'base-branch head'):
                runner.main(cli + ['--revision', SHA])
            with self.assertRaisesRegex(ValueError, 'needs --issue-file'):
                runner.main(['maven-dependency-disposition', '--project', str(PROJECT)])
            with self.assertRaisesRegex(ValueError, 'maven-dependency-disposition only'):
                runner.main(['maven-build-test', '--project', str(PROJECT), '--revision', SHA, '--issue-file', issue])
            with patch.object(runner, 'base_head', side_effect=AssertionError('no GitHub read for a bad issue')), \
                    self.assertRaisesRegex(ValueError, 'no dependency advisory'):
                runner.main(['maven-dependency-disposition', '--project', str(PROJECT), '--issue-file', self.bad_issue(directory)])
            with patch.object(runner, 'base_head', return_value=SHA), self.assertRaisesRegex(ValueError, 'not in the project catalog'):
                runner.main(['maven-dependency-disposition', '--project', str(self.OTEL), '--issue-file', self.issue_file(directory)])
            with patch.object(runner, 'base_head', return_value=SHA), self.assertRaisesRegex(ValueError, 'differs from the module'):
                runner.main(cli + ['--module', 'rest-heroes'])
            calls = []

            def fake_run(argv, **kwargs):
                calls.append(argv)
                if 'configmap' in argv and tekton.MAVEN_SETTINGS_CONFIGMAP in argv:
                    return Mock(returncode=1, stdout='', stderr='not found')
                raise AssertionError('no run is created: %r' % argv)
            with patch.object(runner, 'base_head', return_value=SHA), patch.object(runner, 'connect', return_value=['kubectl']), \
                    patch.object(runner, 'run', side_effect=fake_run), self.assertRaisesRegex(ValueError, 'repository manager'):
                runner.main(cli)
            self.assertEqual(len(calls), 1)
            created = []

            def fake_create(argv, **kwargs):
                if 'create' in argv:
                    created.append(json.loads(kwargs['input']))
                    return Mock(returncode=0, stdout=json.dumps({'metadata': {'name': 'run-1', 'namespace': 'ai-sdlc-ci'}}), stderr='')
                return Mock(returncode=0, stdout='', stderr='')
            with patch.object(runner, 'base_head', return_value=SHA), patch.object(runner, 'connect', return_value=['kubectl']), \
                    patch.object(runner, 'run', side_effect=fake_create), contextlib.redirect_stdout(io.StringIO()), \
                    contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(runner.main(cli), 0)
            params = {p['name']: p['value'] for p in created[0]['spec']['params']}
            self.assertEqual((created[0]['spec']['pipelineRef']['name'], params['revision'], params['module']),
                             ('ai-sdlc-maven-dependency-disposition', SHA, 'rest-villains'))
            self.assertRegex(params['timestamp'], r'^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$')

    def bad_issue(self, directory):
        path = Path(directory, 'bad.md')
        path.write_text('nothing to decide\n')
        return str(path)

    def test_passes_only_with_a_decided_outcome_from_a_verified_listing(self):
        summary = {'listingVerified': True, 'mavenExitCode': 0, 'outcome': 'not_affected', 'justification': 'component_not_present'}
        observed = {'succeeded': True, 'commit': SHA, 'summary': summary}
        self.assertTrue(runner.passed(observed, SHA))
        self.assertTrue(runner.passed(dict(observed, summary=dict(summary, outcome='affected')), SHA))
        for change in ({'outcome': 'undetermined'}, {'outcome': None}, {'listingVerified': False}, {'listingVerified': 'true'},
                       {'mavenExitCode': 1}, {'mavenExitCode': None}, {'mavenExitCode': True}):
            self.assertFalse(runner.passed(dict(observed, summary=dict(summary, **change)), SHA), change)
        self.assertFalse(runner.passed(dict(observed, commit='0' * 40), SHA))
        self.assertFalse(runner.passed(dict(observed, succeeded=False), SHA))

    def test_admission_limits_the_pipeline_to_administrators_with_bounded_inputs(self):
        rules = [v['expression'] for v in by_kind('ValidatingAdmissionPolicy')['ai-sdlc-ci-pipelineruns']['spec']['validations']]
        mine = [r for r in rules if r.startswith("object.spec.pipelineRef.name != 'ai-sdlc-maven-dependency-disposition'")]
        self.assertEqual(len(mine), 2)
        self.assertIn("request.userInfo.groups.exists(g, g == 'system:masters' || g == 'kubeadm:cluster-admins')", mine[0])
        self.assertNotIn('serviceaccount', mine[0], 'no controller identity until factory routing (#1732 stage 3)')
        self.assertIn('p.value.size() <= 16384', mine[1])
        self.assertEqual(runner.MAX_ISSUE_CHARACTERS, 16384)


if __name__ == '__main__':
    unittest.main()
