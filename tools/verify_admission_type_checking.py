#!/usr/bin/env python3
"""Refuse CEL type-checking warnings of the generated admission policies (#1400).

The API server type-checks every ValidatingAdmissionPolicy against its own
OpenAPI schema and reports what it cannot resolve in
status.typeChecking.expressionWarnings, without refusing the policy. A typed
selector of a field newer than the server (PodSpec.schedulingGroup on a 1.34
server, say) is such a warning; the policies read those fields through dyn().
Unit tests check the selectors against the oldest supported schema
(runtime/k8s/internal/apifloor); this gate asks real API servers.

``verify`` creates an owned disposable kind cluster on the node image of
``--target`` and installs, with nonce-suffixed names and no bindings (type
checking needs none, and nothing is enforced):

* the build Pod policy, exactly as the production installer compiles it
  (``migrator build-admission`` on a synthetic, credential-free input);
* the delivery Deployment policy, built from
  deploy/helm/ai-sdlc-k8s-runtime/files/delivery-deployment-validations.yaml
  as templates/delivery.yaml renders it, except that it matches apps/v1
  instead of apps/*: the API server type-checks no policy whose match
  constraints hold a wildcard group or version, and Deployments are served
  only as apps/v1, so this is the same match, made type-checkable;
* one canary per match (Pods, Deployments) that reads an unknown PodSpec
  field, which must be warned about, so a server that did not type-check a
  match cannot pass the gate.

It fails when a real policy has a warning, a real policy's match has a
wildcard group or version, no concrete resource, or a resource the server
does not serve (the server would not type-check it, and its empty typeChecking would pass vacuously), a canary has
no warning, or the server did not report type checking in time, and always
deletes the cluster.

Targets (``image --target`` prints the node image, for a pre-pull):

* ``floor``: the oldest supported Kubernetes, internal/apifloor/floor.json;
* ``local``: the local runtime cluster, deploy/local/kind.yaml;
* ``current``: the Konflux/CI cluster, deploy/konflux/upstream.lock.json.

Standard library only. The kubeconfig stays in a private temporary directory
and is never printed.
"""
import argparse
import json
import os
import pathlib
import re
import secrets
import subprocess
import sys
import tempfile
import time

ROOT = pathlib.Path(__file__).resolve().parents[1]
K8S = ROOT / 'runtime/k8s'
FLOOR = K8S / 'internal/apifloor/floor.json'
LOCAL_KIND = K8S / 'deploy/local/kind.yaml'
KONFLUX_LOCK = K8S / 'deploy/konflux/upstream.lock.json'
DELIVERY_VALIDATIONS = K8S / 'deploy/helm/ai-sdlc-k8s-runtime/files/delivery-deployment-validations.yaml'
NODE_IMAGE = re.compile(r'kindest/node:v1\.[0-9]+\.[0-9]+@sha256:[0-9a-f]{64}')
LABEL = 'ai-sdlc.admission-type-check'
CANARY_FIELD = 'aiSdlcTypeCheckCanary'
SYNTHETIC_UID = '11111111-1111-1111-1111-111111111111'


def node_image(target, root=ROOT):
    """The digest-pinned kind node image of a target, from its committed source."""
    k8s = root / 'runtime/k8s'
    if target == 'floor':
        image = json.loads((k8s / FLOOR.relative_to(K8S)).read_text())['kindNodeImage']
    elif target == 'local':
        images = re.findall(r'^    image: (\S+)$', (k8s / LOCAL_KIND.relative_to(K8S)).read_text(), re.M)
        if len(images) != 1:
            raise ValueError('kind.yaml must pin exactly one node image')
        image = images[0]
    elif target == 'current':
        image = json.loads((k8s / KONFLUX_LOCK.relative_to(K8S)).read_text())['nodeImage']
    else:
        raise ValueError('unknown target ' + target)
    if not NODE_IMAGE.fullmatch(image):
        raise ValueError('not a digest-pinned kind node image: ' + image)
    return image


def build_admission_input():
    """A synthetic, credential-free build admission input (as in the migrator test)."""
    slot = {'clusterUID': SYNTHETIC_UID, 'namespaceUID': SYNTHETIC_UID, 'pvcUID': SYNTHETIC_UID,
            'pvUID': SYNTHETIC_UID, 'nodeUID': SYNTHETIC_UID, 'nodeBootID': SYNTHETIC_UID,
            'storageIdentitySHA256': 'a' * 64, 'namespace': 'ai-sdlc-builds', 'pvc': 'slot-1',
            'node': 'node-1', 'capacityBytes': 4 << 30, 'inodeLimit': 32768}
    admission = {'version': 'ai-sdlc.build-admission-input/v1', 'clusterUID': SYNTHETIC_UID,
                 'namespaceUID': SYNTHETIC_UID, 'publisherImage': 'quay.io/os-santiago/ai-sdlc@sha256:' + 'a' * 64,
                 'deniedTargets': [{'host': '10.0.0.1', 'port': 443}, {'host': '10.0.0.2', 'port': 443}]}
    return {'admission': admission, 'slots': [slot]}


def build_policies(listing):
    """The ValidatingAdmissionPolicies of a migrator build-admission List."""
    if listing.get('kind') != 'List':
        raise ValueError('build-admission did not return a List')
    policies = [item for item in listing['items'] if item.get('kind') == 'ValidatingAdmissionPolicy']
    if len(policies) != 1:
        raise ValueError('expected exactly one build Pod ValidatingAdmissionPolicy')
    return policies


def delivery_policy_yaml(name, nonce, validations_text):
    """The delivery Deployment policy as templates/delivery.yaml renders it, with
    example values for its two placeholders."""
    validations = (validations_text.replace('__REGISTRY_PREFIX__', "'registry.ai-sdlc-delivery.svc.cluster.local:5000/'")
                   .replace('__DEPLOYMENT_MODULES__', "{'rest-villains': 'rest-villains'}"))
    if '__' in re.sub(r'#.*', '', validations):
        raise ValueError('unfilled placeholder in the delivery validations')
    indented = ''.join('    ' + line if line.strip() else line for line in validations.splitlines(keepends=True))
    return ('apiVersion: admissionregistration.k8s.io/v1\n'
            'kind: ValidatingAdmissionPolicy\n'
            'metadata:\n'
            '  name: ' + name + '\n'
            '  labels: {' + LABEL + ': "' + nonce + '"}\n'
            'spec:\n'
            '  failurePolicy: Fail\n'
            '  matchConstraints:\n'
            '    resourceRules:\n'
            '      - apiGroups: [apps]\n'
            '        apiVersions: [v1]\n'
            '        operations: [UPDATE]\n'
            '        resources: [deployments]\n'
            '  matchConditions:\n'
            '    - name: delivery-controller\n'
            "      expression: request.userInfo.username == 'system:serviceaccount:ai-sdlc:ai-sdlc-delivery-controller'\n"
            '  validations:\n' + indented)


# Canary matches: (apiGroup, version, resource, PodSpec path).
CANARIES = {'pods': ('', 'v1', 'pods', 'object.spec'),
            'deployments': ('apps', 'v1', 'deployments', 'object.spec.template.spec')}


def canary_policy(name, nonce, match):
    group, version, resource, spec = CANARIES[match]
    return {'apiVersion': 'admissionregistration.k8s.io/v1', 'kind': 'ValidatingAdmissionPolicy',
            'metadata': {'name': name, 'labels': {LABEL: nonce}},
            'spec': {'failurePolicy': 'Fail',
                     'matchConstraints': {'resourceRules': [{'apiGroups': [group], 'apiVersions': [version],
                                                             'operations': ['CREATE', 'UPDATE'], 'resources': [resource]}]},
                     'validations': [{'expression': '!has(' + spec + '.' + CANARY_FIELD + ')'}]}}


def type_checkability_problems(policy):
    """Why the API server would not type-check this policy, or []: it skips
    any policy whose match has a wildcard group or version, and a rule needs
    a concrete resource (not only subresources) to resolve a kind."""
    name = policy.get('metadata', {}).get('name', '?')
    rules = (policy.get('spec', {}).get('matchConstraints') or {}).get('resourceRules') or []
    if not rules:
        return ['%s: no resource rules, so nothing is type-checked' % name]
    problems = []
    for index, rule in enumerate(rules):
        groups, versions, resources = (rule.get(key) or [] for key in ('apiGroups', 'apiVersions', 'resources'))
        if not groups or any('*' in g for g in groups):
            problems.append('%s: rule %d has a wildcard or empty apiGroups %s' % (name, index, groups))
        if not versions or any('*' in v for v in versions):
            problems.append('%s: rule %d has a wildcard or empty apiVersions %s' % (name, index, versions))
        if not any(r and '*' not in r and '/' not in r for r in resources):
            problems.append('%s: rule %d names no concrete resource %s' % (name, index, resources))
    return problems


def discovery_path(group, version):
    return '/api/' + version if group == '' else '/apis/%s/%s' % (group, version)


def unserved_resources(policy, served):
    """Rule resources the server does not serve: a misspelled resource
    resolves no kind, so the policy is not type-checked either. served maps
    (group, version) to the resource names of its discovery document."""
    name = policy.get('metadata', {}).get('name', '?')
    problems = []
    for index, rule in enumerate((policy.get('spec', {}).get('matchConstraints') or {}).get('resourceRules') or []):
        for group in rule.get('apiGroups') or []:
            for version in rule.get('apiVersions') or []:
                for resource in rule.get('resources') or []:
                    if resource not in served.get((group, version), set()):
                        problems.append('%s: rule %d resource %s is not served by %s' % (
                            name, index, resource, (group + '/' + version).lstrip('/')))
    return problems


def type_checked(observed):
    """Whether the server has type-checked this generation of the policy."""
    status = observed.get('status', {})
    return (status.get('observedGeneration') == observed['metadata'].get('generation')
            and 'typeChecking' in status)


def evaluate(results, canaries):
    """Problems of the observed type checking: {policy: warnings}."""
    problems = []
    for name, warnings in sorted(results.items()):
        if name in canaries:
            if not any(CANARY_FIELD in w.get('warning', '') for w in warnings):
                problems.append('%s has no type-checking warning; the server did not type-check that match' % name)
        elif warnings:
            problems.append('%s: %d type-checking warning(s)' % (name, len(warnings)))
    return problems


def verify(args):
    image = node_image(args.target)
    nonce = secrets.token_hex(4)
    cluster = 'ai-sdlc-type-check-' + nonce
    report = {'version': 1, 'status': 'failed', 'target': args.target, 'nodeImage': image,
              'cluster': cluster, 'policies': {}, 'cleanupComplete': False}
    env = dict(os.environ)
    if args.provider == 'podman':
        env['KIND_EXPERIMENTAL_PROVIDER'] = 'podman'
    created = False
    with tempfile.TemporaryDirectory(prefix='ai-sdlc-type-check-') as private:
        os.chmod(private, 0o700)
        kubeconfig = os.path.join(private, 'kubeconfig')
        kubectl = [str(args.kubectl), '--kubeconfig', kubeconfig, '--context', 'kind-' + cluster, '--request-timeout=30s']

        def run(argv, value=None, timeout=60):
            return subprocess.run(argv, input=value, capture_output=True, text=True, check=True, timeout=timeout, env=env)

        try:
            listing = json.loads(run([str(args.binary), 'build-admission'], json.dumps(build_admission_input())).stdout)
            policies = build_policies(listing)
            created = True
            run([str(args.kind), 'create', 'cluster', '--name', cluster, '--image', image,
                 '--kubeconfig', kubeconfig, '--wait', '180s'], timeout=600)
            version = json.loads(run(kubectl + ['version', '-o', 'json']).stdout)['serverVersion']['gitVersion']
            report['serverVersion'] = version
            names = []
            for policy in policies:
                policy['metadata']['name'] += '-' + nonce
                policy['metadata'].setdefault('labels', {})[LABEL] = nonce
                run(kubectl + ['create', '-f', '-'], json.dumps(policy))
                names.append(policy['metadata']['name'])
            delivery = 'ai-sdlc-delivery-controller-deployments-' + nonce
            run(kubectl + ['create', '-f', '-'], delivery_policy_yaml(delivery, nonce, DELIVERY_VALIDATIONS.read_text()))
            names.append(delivery)
            canaries = []
            for match in sorted(CANARIES):
                canary = 'ai-sdlc-type-check-canary-' + match + '-' + nonce
                run(kubectl + ['create', '-f', '-'], json.dumps(canary_policy(canary, nonce, match)))
                canaries.append(canary)
            names += canaries
            deadline = time.monotonic() + 120
            results = {}
            while len(results) < len(names):
                for name in names:
                    if name in results:
                        continue
                    observed = json.loads(run(kubectl + ['get', 'validatingadmissionpolicy', name, '-o', 'json']).stdout)
                    if type_checked(observed):
                        results[name] = observed['status']['typeChecking'].get('expressionWarnings', [])
                if len(results) < len(names):
                    if time.monotonic() > deadline:
                        raise ValueError('the server did not report type checking of: ' +
                                         ', '.join(sorted(set(names) - set(results))))
                    time.sleep(2)
            report['policies'] = results
            # A policy the server cannot type-check reports an empty
            # typeChecking: refuse it rather than pass vacuously. Checked on
            # the objects as the server stored them.
            problems = []
            for name in names:
                if name not in canaries:
                    observed = json.loads(run(kubectl + ['get', 'validatingadmissionpolicy', name, '-o', 'json']).stdout)
                    checkable = type_checkability_problems(observed)
                    problems += checkable
                    if not checkable:
                        served = {}
                        for rule in observed['spec']['matchConstraints']['resourceRules']:
                            for group in rule['apiGroups']:
                                for version in rule['apiVersions']:
                                    if (group, version) not in served:
                                        result = subprocess.run(kubectl + ['get', '--raw', discovery_path(group, version)],
                                                                capture_output=True, text=True, timeout=60, env=env)
                                        served[(group, version)] = ({r['name'] for r in json.loads(result.stdout)['resources']}
                                                                    if result.returncode == 0 else set())
                        problems += unserved_resources(observed, served)
            problems += evaluate(results, canaries)
            report['problems'] = problems
            for name, warnings in sorted(results.items()):
                for warning in warnings:
                    print('%s %s: %s' % (name, warning.get('fieldRef', ''), warning.get('warning', '')), file=sys.stderr)
            if problems:
                raise ValueError('; '.join(problems))
            report['status'] = 'passed'
        except subprocess.CalledProcessError as error:
            report['failure'] = ('%s: %s' % (os.path.basename(error.cmd[0]), (error.stderr or '')[-3000:]))
            raise
        except Exception as error:
            report['failure'] = str(error)[-3000:]
            raise
        finally:
            try:
                if created:
                    subprocess.run([str(args.kind), 'delete', 'cluster', '--name', cluster, '--kubeconfig', kubeconfig],
                                   capture_output=True, text=True, check=True, timeout=300, env=env)
                report['cleanupComplete'] = True
            finally:
                args.output.parent.mkdir(parents=True, exist_ok=True)
                args.output.write_text(json.dumps(report, indent=2) + '\n')
    print(json.dumps({k: report[k] for k in ('status', 'target', 'serverVersion', 'nodeImage') if k in report}))


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest='command', required=True)
    image = commands.add_parser('image', help='print the kind node image of a target')
    image.add_argument('--target', choices=('floor', 'local', 'current'), required=True)
    check = commands.add_parser('verify', help='type-check the policies on a disposable kind cluster')
    check.add_argument('--target', choices=('floor', 'local', 'current'), required=True)
    check.add_argument('--provider', choices=('docker', 'podman'), default='docker')
    check.add_argument('--kind', type=pathlib.Path, required=True)
    check.add_argument('--kubectl', type=pathlib.Path, required=True)
    check.add_argument('--binary', type=pathlib.Path, required=True, help='the migrator binary (components/migrator/cmd)')
    check.add_argument('--output', type=pathlib.Path, required=True)
    args = parser.parse_args(argv)
    if args.command == 'image':
        print(node_image(args.target))
        return
    if args.output.exists():
        raise SystemExit('Use a new report file')
    verify(args)


if __name__ == '__main__':
    main()
