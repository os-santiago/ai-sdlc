import contextlib
import copy
import hashlib
import io
import json
from pathlib import Path
import re
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import yaml

import install
import tekton_ci_install as tekton

GROUP_RESOURCE = 'groups.user.openshift.io'

UID = '11111111-2222-3333-4444-555555555555'
IMAGE = 'ghcr.io/tektoncd/pipeline/controller-' + 'a' * 32 + ':v9.9.9@sha256:' + 'b' * 64


def synthetic(raw_text):
    raw = raw_text.encode()
    return raw, {'version': 1, 'release': 'v9.9.9', 'url': '', 'sha256': hashlib.sha256(raw).hexdigest(),
                 'bytes': len(raw), 'maxBytes': 4096, 'images': [IMAGE], 'namespaces': ['tekton-pipelines'],
                 'customResourceDefinitions': ['tasks.tekton.dev'],
                 'requiredDeployments': ['tekton-pipelines/tekton-pipelines-controller']}


def release_items(image=IMAGE, extra=()):
    return [
        {'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': 'tekton-pipelines', 'labels': {'a': 'b'}}},
        {'apiVersion': 'apiextensions.k8s.io/v1', 'kind': 'CustomResourceDefinition', 'metadata': {'name': 'tasks.tekton.dev'}},
        {'apiVersion': 'v1', 'kind': 'ConfigMap', 'metadata': {'name': 'feature-flags', 'namespace': 'tekton-pipelines'},
         'data': {'set-security-context': 'false', 'coschedule': 'workspaces'}},
        {'apiVersion': 'apps/v1', 'kind': 'Deployment',
         'metadata': {'name': 'tekton-pipelines-controller', 'namespace': 'tekton-pipelines'},
         'spec': {'template': {'spec': {'containers': [{'name': 'c', 'image': image}]}}}},
        *extra]


CONFIG = {'version': 1, 'configMaps': {'tekton-pipelines/feature-flags': {'set-security-context': 'true'}}}


def completed(stdout='', returncode=0):
    return SimpleNamespace(stdout=stdout, returncode=returncode)


class DesiredStateTests(unittest.TestCase):
    def test_committed_desired_state_is_valid_and_pinned(self):
        lock, _ = tekton.lockfile()
        self.assertTrue(all('@sha256:' in image for image in lock['images']))
        config, _ = tekton.configuration()
        flags = config['configMaps']['tekton-pipelines/feature-flags']
        self.assertEqual(flags['set-security-context'], 'true')
        self.assertEqual(flags['coschedule'], 'disabled', 'affinity-assistant pods would deadlock the CI pod quota')
        resolvers = config['configMaps']['tekton-pipelines-resolvers/resolvers-feature-flags']
        self.assertEqual(set(resolvers.values()), {'false'}, 'remote resolvers fetch unreviewed definitions')
        raw, _ = tekton.ci_manifests()
        self.assertEqual(set(raw), set(tekton.CI_FILES))
        plan = tekton.plan()
        self.assertEqual((plan['release'], plan['pipelines']), (lock['release'], list(tekton.PIPELINES)))

    def test_lock_rejects_unpinned_unsorted_or_redirected_inputs(self):
        lock = json.loads((tekton.DESIRED / 'upstream.lock.json').read_text())
        mutations = [
            lambda l: l.update(url='https://example.com/release.yaml'),
            lambda l: l['images'].__setitem__(0, l['images'][0].split('@')[0]),
            lambda l: l['images'].reverse(),
            lambda l: l.update(bytes=l['maxBytes'] + 1),
            lambda l: l.update(sha256='0' * 63),
            lambda l: l['requiredDeployments'].append('zz-other/tekton-x'),
            lambda l: l.update(extra=True),
        ]
        for mutate in mutations:
            changed = copy.deepcopy(lock)
            mutate(changed)
            with tempfile.TemporaryDirectory() as directory, patch.object(tekton, 'DESIRED', Path(directory)):
                (Path(directory) / 'upstream.lock.json').write_text(json.dumps(changed))
                with self.assertRaises(ValueError):
                    tekton.lockfile()

    def test_configuration_must_harden_helpers_and_refuse_inline_specs(self):
        config = json.loads((tekton.DESIRED / 'configuration.json').read_text())
        for key, value in (('set-security-context', 'false'),
                           ('set-security-context-read-only-root-filesystem', 'false'),
                           ('disable-inline-spec', 'pipelinerun'),
                           ('enable-kubernetes-sidecar', 'true'), ('enable-kubernetes-sidecar', None)):
            changed = copy.deepcopy(config)
            changed['configMaps']['tekton-pipelines/feature-flags'][key] = value
            if value is None:
                del changed['configMaps']['tekton-pipelines/feature-flags'][key]
            with tempfile.TemporaryDirectory() as directory, patch.object(tekton, 'DESIRED', Path(directory)):
                (Path(directory) / 'configuration.json').write_text(json.dumps(changed))
                with self.assertRaises(ValueError):
                    tekton.configuration()

    def test_ci_manifests_refuse_unpinned_images_and_unexpected_files(self):
        with tempfile.TemporaryDirectory() as directory:
            for name in tekton.CI_FILES:
                (Path(directory) / name).write_bytes((tekton.CI_DIR / name).read_bytes())
            with patch.object(tekton, 'CI_DIR', Path(directory)):
                tekton.ci_manifests()
                task = Path(directory) / 'task-source-checkout.yaml'
                task.write_text(task.read_text().replace('@sha256:', ':latest#'))
                with self.assertRaisesRegex(ValueError, 'pinned by digest'):
                    tekton.ci_manifests()
                task.write_bytes((tekton.CI_DIR / 'task-source-checkout.yaml').read_bytes())
                (Path(directory) / 'extra.yaml').write_text('kind: Secret\n')
                with self.assertRaisesRegex(ValueError, 'Unexpected'):
                    tekton.ci_manifests()


    def test_ci_manifests_refuse_unreviewed_step_images(self):
        # #992: step-image takes only the reviewed images, in the reviewed places.
        browser = tekton.CI_DIR / 'pipeline-maven-build-test-browser.yaml'
        other = 'mcr.microsoft.com/playwright/java@sha256:' + 'e' * 64
        cases = {
            'pipeline-maven-build-test-browser.yaml': lambda t: t.replace(tekton.BROWSER_IMAGE, other),
            'pipeline-maven-dependencies-browser.yaml': lambda t: t.replace(tekton.BROWSER_IMAGE, tekton.MAVEN_IMAGE),
            'task-maven-build-test.yaml': lambda t: t.replace('default: ' + tekton.MAVEN_IMAGE, 'default: ' + tekton.BROWSER_IMAGE),
            'pipeline-maven-build-test.yaml': lambda t: t.replace('          value: ["$(params.maven-args[*])"]\n',
                                                                  '          value: ["$(params.maven-args[*])"]\n'
                                                                  '        - name: step-image\n          value: ' + tekton.BROWSER_IMAGE + '\n'),
            'admission-policy.yaml': lambda t: t.replace(tekton.BROWSER_IMAGE, other, 1),
            'task-npm-lock-update.yaml': lambda t: re.sub(r'image: \S+@sha256:\S+', 'image: $(params.step-image)', t, count=1),
            # An unreadable parameter entry is refused, not skipped.
            'task-maven-dependencies.yaml': lambda t: t.replace('    - name: step-image\n      type: string\n',
                                                                '    - name: step-image\n      type: string\n      x: y\n'),
        }
        self.assertIn(tekton.BROWSER_IMAGE, browser.read_text())
        for name, change in cases.items():
            with tempfile.TemporaryDirectory() as directory, self.subTest(name):
                for file in tekton.CI_FILES:
                    (Path(directory) / file).write_bytes((tekton.CI_DIR / file).read_bytes())
                with patch.object(tekton, 'CI_DIR', Path(directory)):
                    tekton.ci_manifests()
                    target = Path(directory) / name
                    changed = change(target.read_text())
                    self.assertNotEqual(changed, target.read_text())
                    target.write_text(changed)
                    with self.assertRaises(ValueError):
                        tekton.ci_manifests()

    def test_browser_image_is_the_factory_toolchain_used_by_verification(self):
        # #991: the -browser pipelines and the quarkus UI-tests example run the
        # same factory-published Chromium toolchain image, so build_test and
        # verification see the same browser.
        self.assertRegex(tekton.BROWSER_IMAGE, r'^quay\.io/os-santiago/ai-sdlc@sha256:[0-9a-f]{64}$')
        example = Path(__file__).resolve().parents[1] / 'examples/quarkus-super-heroes-ui-tests.project.json'
        self.assertEqual(json.loads(example.read_text())['verification']['image'], tekton.BROWSER_IMAGE)


class ReleaseTests(unittest.TestCase):
    def test_release_must_match_digest_and_locked_images(self):
        raw, lock = synthetic('image: ' + IMAGE + '\n')
        tekton.verify_release(raw, lock)
        with self.assertRaisesRegex(ValueError, 'integrity'):
            tekton.verify_release(raw + b'\n', lock)
        other = IMAGE.replace('b' * 64, 'c' * 64)
        raw, lock = synthetic('image: ' + IMAGE + '\nargs: [' + other + ']\n')
        with self.assertRaisesRegex(ValueError, 'differ'):
            tekton.verify_release(raw, lock)
        raw, lock = synthetic('image: ' + IMAGE + '\nimage: docker.io/library/busybox:latest\n')
        with self.assertRaisesRegex(ValueError, 'not pinned'):
            tekton.verify_release(raw, lock)

    def test_fetch_uses_verified_cache_and_bounds_download(self):
        raw, lock = synthetic('image: ' + IMAGE + '\n')
        with tempfile.TemporaryDirectory() as directory:
            cache = Path(directory)
            opener = Mock(side_effect=lambda *a, **k: contextlib.nullcontext(io.BytesIO(raw)))
            self.assertEqual(tekton.fetch_release(cache, lock, opener), raw)
            self.assertEqual(opener.call_count, 1)
            self.assertEqual(tekton.fetch_release(cache, lock, opener), raw)
            self.assertEqual(opener.call_count, 1, 'a verified cached copy is not downloaded again')
            (cache / 'tekton-pipeline-v9.9.9.yaml').write_bytes(b'tampered')
            self.assertEqual(tekton.fetch_release(cache, lock, opener), raw)
            self.assertEqual(opener.call_count, 2)

    def test_fetch_refuses_oversized_or_corrupt_download_without_caching(self):
        raw, lock = synthetic('image: ' + IMAGE + '\n')
        with tempfile.TemporaryDirectory() as directory:
            cache = Path(directory)
            big = Mock(return_value=contextlib.nullcontext(io.BytesIO(b'x' * (lock['maxBytes'] + 10))))
            with self.assertRaisesRegex(ValueError, 'size bound'):
                tekton.fetch_release(cache, lock, big)
            corrupt = Mock(return_value=contextlib.nullcontext(io.BytesIO(raw[:-1] + b'!')))
            with self.assertRaisesRegex(ValueError, 'integrity'):
                tekton.fetch_release(cache, lock, corrupt)
            self.assertEqual(list(cache.iterdir()), [])


class ResourceTests(unittest.TestCase):
    def test_desired_tekton_applies_reviewed_configuration_and_ownership(self):
        _, lock = synthetic('')
        items = tekton.desired_tekton(release_items(), lock, CONFIG, UID)
        flags = next(i for i in items if i['kind'] == 'ConfigMap')
        self.assertEqual(flags['data'], {'set-security-context': 'true', 'coschedule': 'workspaces'})
        for item in items:
            self.assertEqual(item['metadata']['annotations'][tekton.OWNER_ANNOTATION], UID)
            self.assertEqual(item['metadata']['labels'][tekton.OWNER_LABEL], 'owned')
        self.assertEqual(items[0]['metadata']['labels']['a'], 'b', 'upstream labels are preserved')

    def test_workers_get_a_default_pod_template_on_sandbox_nodes(self):
        lock = synthetic('x')[1]
        defaults = {'apiVersion': 'v1', 'kind': 'ConfigMap', 'metadata': {'name': 'config-defaults', 'namespace': 'tekton-pipelines'},
                    'data': {'_example': 'x'}}
        template = {'nodeSelector': {'ai-sdlc.io/node-role': 'sandbox'}, 'tolerations': [{'key': 'ai-sdlc.io/sandbox'}]}
        items = tekton.desired_tekton(release_items(extra=(copy.deepcopy(defaults),)), lock, CONFIG, UID, template)
        found = next(i for i in items if i['metadata']['name'] == 'config-defaults')
        self.assertEqual(json.loads(found['data']['default-pod-template']), template)
        items = tekton.desired_tekton(release_items(extra=(copy.deepcopy(defaults),)), lock, CONFIG, UID)
        self.assertNotIn('default-pod-template', next(i for i in items if i['metadata']['name'] == 'config-defaults')['data'])
        with self.assertRaisesRegex(ValueError, 'config-defaults'):
            tekton.desired_tekton(release_items(), lock, CONFIG, UID, template)
        self.assertEqual(tekton.pod_quotas(workers=3), {'candidate': 1, 'fetch': 1}, 'CI runs on one node')
        self.assertEqual(tekton.pod_quotas(2, None, 3), {'candidate': 2, 'fetch': 1})

    def test_desired_tekton_refuses_drift_from_the_lock(self):
        _, lock = synthetic('')
        cases = [
            (release_items(image=IMAGE.replace('b' * 64, 'c' * 64)), CONFIG, 'image differs'),
            (release_items()[1:], CONFIG, 'locked inventory'),
            (release_items(extra=[{'kind': 'Namespace', 'metadata': {'name': 'other'}}]), CONFIG, 'unlocked namespace'),
            (release_items(extra=[{'kind': 'Role', 'metadata': {'name': 'r', 'namespace': 'default'}}]), CONFIG, 'outside'),
            (release_items(), {'version': 1, 'configMaps': {'tekton-pipelines/feature-flags': {'typo': 'true'}}}, 'unknown keys'),
            (release_items(), {'version': 1, 'configMaps': {'tekton-pipelines/missing': {'a': 'b'}}}, 'unknown ConfigMap'),
        ]
        for items, config, message in cases:
            with self.assertRaisesRegex(ValueError, message):
                tekton.desired_tekton(items, lock, config, UID)

    def test_desired_ci_refuses_credentials_api_access_and_namespace_escape(self):
        base = {'kind': 'Pipeline', 'metadata': {'name': 'p', 'namespace': 'ai-sdlc-ci'}}
        self.assertEqual(tekton.desired_ci([copy.deepcopy(base)], UID)[0]['metadata']['annotations'][tekton.OWNER_ANNOTATION], UID)
        for item in ({'kind': 'Secret', 'metadata': {'name': 's', 'namespace': 'ai-sdlc-ci'}},
                     {'kind': 'RoleBinding', 'metadata': {'name': 'r', 'namespace': 'ai-sdlc-ci'}},
                     {'kind': 'ServiceAccount', 'metadata': {'name': 'a', 'namespace': 'ai-sdlc-ci'}},
                     {'kind': 'Pipeline', 'metadata': {'name': 'p', 'namespace': 'default'}},
                     {'kind': 'Namespace', 'metadata': {'name': 'other'}},
                     {'kind': 'ValidatingAdmissionPolicy', 'metadata': {'name': 'other-policy'}},
                     {'kind': 'ClusterRole', 'metadata': {'name': 'ai-sdlc-ci-x'}}):
            with self.assertRaises(ValueError):
                tekton.desired_ci([item], UID)
        policy = {'kind': 'ValidatingAdmissionPolicy', 'metadata': {'name': 'ai-sdlc-ci-pipelineruns'}}
        self.assertEqual(tekton.desired_ci([policy], UID)[0]['metadata']['annotations'][tekton.OWNER_ANNOTATION], UID)

    def test_one_cache_claim_per_repository(self):
        claims = tekton.cache_claims(['os-santiago/quarkus-super-heroes', 'os-santiago/ai-sdlc', 'os-santiago/ai-sdlc'])
        self.assertEqual(len(claims), 2)
        names = {c['metadata']['annotations']['ai-sdlc.io/repository']: c['metadata']['name'] for c in claims}
        self.assertEqual(names['os-santiago/ai-sdlc'], tekton.cache_claim('os-santiago/ai-sdlc'))
        self.assertNotEqual(names['os-santiago/ai-sdlc'], names['os-santiago/quarkus-super-heroes'])
        self.assertRegex(names['os-santiago/ai-sdlc'], r'^ai-sdlc-ci-maven-cache-[0-9a-f]{16}$')
        for bad in ('Owner/Repo', 'a/..', 'x', 'a/b/c'):
            with self.assertRaises(ValueError):
                tekton.cache_claim(bad)

    def test_existing_cluster_scoped_objects_without_this_installation_mark_are_never_adopted(self):
        items = [{'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': 'tekton-pipelines'}},
                 {'apiVersion': 'rbac.authorization.k8s.io/v1', 'kind': 'ClusterRole', 'metadata': {'name': 'tekton-pipelines-controller-cluster-access'}},
                 {'apiVersion': 'admissionregistration.k8s.io/v1', 'kind': 'ValidatingWebhookConfiguration', 'metadata': {'name': 'validation.webhook.pipeline.tekton.dev'}},
                 {'apiVersion': 'v1', 'kind': 'ConfigMap', 'metadata': {'name': 'feature-flags', 'namespace': 'tekton-pipelines'}}]
        foreign = json.dumps({'metadata': {'annotations': {tekton.OWNER_ANNOTATION: 'other'}}})
        run = Mock(side_effect=[completed(''), completed(''), completed(foreign)])
        with self.assertRaisesRegex(ValueError, 'validatingwebhookconfiguration.admissionregistration.k8s.io .*not owned'):
            tekton.require_ownership(run, ['kubectl'], items, UID)
        self.assertEqual([c.args[0][2] for c in run.call_args_list],
                         ['namespace', 'clusterrole.rbac.authorization.k8s.io', 'validatingwebhookconfiguration.admissionregistration.k8s.io'])
        owned = json.dumps({'metadata': {'annotations': {tekton.OWNER_ANNOTATION: UID}}})
        run = Mock(return_value=completed(owned))
        tekton.require_ownership(run, ['kubectl'], items, UID)
        self.assertEqual(run.call_count, 3, 'namespaced objects inside owned namespaces are not read')
        unmarked = json.dumps({'metadata': {}})
        with self.assertRaisesRegex(ValueError, 'not owned'):
            tekton.require_ownership(Mock(return_value=completed(unmarked)), ['kubectl'], items, UID)

    def test_apply_is_server_side_under_one_manager_without_forcing_conflicts(self):
        run = Mock(return_value=completed())
        tekton.apply(run, ['kubectl'], [{'kind': 'ConfigMap'}])
        argv = run.call_args.args[0]
        self.assertIn('--server-side', argv)
        self.assertEqual(argv[argv.index('--field-manager') + 1], 'ai-sdlc-tekton-ci')
        self.assertNotIn('--force-conflicts', argv)
        self.assertEqual(json.loads(run.call_args.kwargs['input'])['kind'], 'List')
        tekton.apply(run, ['kubectl'], [], dry_run=True)
        self.assertIn('--dry-run=server', run.call_args.args[0])
        self.assertFalse(run.call_args.kwargs['check'])

    def test_objects_parses_concatenated_kubectl_documents(self):
        stdout = json.dumps({'kind': 'Namespace', 'metadata': {'name': 'a'}}) + '\n' + json.dumps(
            {'kind': 'List', 'items': [{'kind': 'ConfigMap', 'metadata': {'name': 'b'}}]})
        items = tekton.objects(Mock(return_value=completed(stdout)), ['kubectl'], b'---')
        self.assertEqual([i['metadata']['name'] for i in items], ['a', 'b'])
        with self.assertRaises(ValueError):
            tekton.objects(Mock(return_value=completed('{"kind": "X", "metadata": {}}')), ['kubectl'], b'')

    def test_admission_gate_retries_then_gives_up(self):
        run = Mock(side_effect=[completed(returncode=1), completed(returncode=1), completed()])
        sleep = Mock()
        self.assertEqual(tekton.wait_admission(run, ['kubectl'], [], sleep=sleep), 3)
        run = Mock(return_value=completed(returncode=1))
        with self.assertRaisesRegex(ValueError, 'admission'):
            tekton.wait_admission(run, ['kubectl'], [], sleep=sleep)
        self.assertEqual(run.call_count, tekton.ADMISSION_ATTEMPTS)


class ObservationTests(unittest.TestCase):
    def observe(self, generation=2, ready=1, flags=None,
                pipeline='\n'.join('pipeline.tekton.dev/' + p for p in tekton.PIPELINES),
                tasks='\n'.join('task.tekton.dev/' + t for t in tekton.TASKS)):
        lock = {'release': 'v9.9.9', 'requiredDeployments': ['tekton-pipelines/tekton-pipelines-controller']}
        deployment = {'metadata': {'generation': 2}, 'spec': {'replicas': 1},
                      'status': {'observedGeneration': generation, 'updatedReplicas': 1,
                                 'readyReplicas': ready, 'availableReplicas': ready}}
        wanted = tekton.configuration()[0]['configMaps']['tekton-pipelines/feature-flags']
        configmap = {'data': dict(wanted, **(flags or {}))}
        run = Mock(side_effect=[completed(json.dumps(deployment)), completed(json.dumps(configmap)), completed(pipeline),
                                completed(tasks)])
        return tekton.observe(run, ['kubectl'], lock)

    def test_ready_requires_current_generation_hardening_and_every_pipeline(self):
        self.assertTrue(self.observe()['ready'])
        self.assertFalse(self.observe(generation=1)['ready'])
        self.assertFalse(self.observe(ready=0)['ready'])
        self.assertFalse(self.observe(flags={'set-security-context': 'false'})['ready'])
        self.assertFalse(self.observe(pipeline='')['ready'])
        self.assertFalse(self.observe(pipeline='pipeline.tekton.dev/' + tekton.PIPELINES[0])['ready'], 'every catalog pipeline')
        self.assertFalse(self.observe(tasks='task.tekton.dev/' + tekton.TASKS[0])['ready'], 'every catalog task')


class AssistantTests(unittest.TestCase):
    def test_only_assistants_of_finished_or_missing_runs_are_released(self):
        def sts(name, owner):
            return {'metadata': {'name': name, 'ownerReferences': [{'kind': 'PipelineRun', 'name': owner}]}}
        listed = json.dumps({'items': [sts('aa-done', 'done'), sts('aa-running', 'running'), sts('aa-gone', 'gone'),
                                       {'metadata': {'name': 'aa-orphan'}}]})
        runs = {'done': {'status': {'conditions': [{'type': 'Succeeded', 'status': 'True'}]}},
                'running': {'status': {'conditions': [{'type': 'Succeeded', 'status': 'Unknown'}]}}}
        deleted = []

        def run(args, **_kwargs):
            if args[1:3] == ['get', 'statefulset']:
                return completed(listed)
            if args[1:3] == ['get', 'pipelinerun.tekton.dev']:
                return completed(json.dumps(runs[args[3]]) if args[3] in runs else '')
            if args[1:3] == ['delete', 'statefulset']:
                deleted.append(args[3])
                return completed()
            raise AssertionError(args)
        self.assertEqual(tekton.release_stale_assistants(run, ['kubectl']), ['aa-done', 'aa-gone'])
        self.assertEqual(deleted, ['aa-done', 'aa-gone'], 'a running run keeps its assistant; unowned sets are left alone')


class InstallerOptionTests(unittest.TestCase):
    def test_option_is_limited_to_kind_and_openshift_installation_scopes(self):
        tekton.validate_options(SimpleNamespace(tekton_ci=None, command='tools', platform='konflux'))
        tekton.validate_options(SimpleNamespace(tekton_ci=True, command='local', platform='kind'))
        for command in ('plan', 'local', 'status'):
            tekton.validate_options(SimpleNamespace(tekton_ci=True, command=command, platform='openshift'))
        for command, platform in (('credentials', 'kind'), ('sandbox', 'kind'), ('local', 'konflux'), ('credentials', 'openshift')):
            with self.assertRaises(ValueError):
                tekton.validate_options(SimpleNamespace(tekton_ci=True, command=command, platform=platform))
        with self.assertRaisesRegex(ValueError, 'requires --tekton-ci'):
            tekton.validate_options(SimpleNamespace(tekton_ci=None, tekton_ci_repository=['a/b'], command='local', platform='kind'))
        with self.assertRaises(ValueError):
            tekton.validate_options(SimpleNamespace(tekton_ci=True, tekton_ci_repository=['A/B'], command='local', platform='kind'))

    def test_pod_quotas_default_to_one_and_set_the_committed_quotas(self):
        self.assertEqual(tekton.pod_quotas(), {'candidate': 1, 'fetch': 1})
        self.assertEqual(tekton.pod_quotas(3, 2), {'candidate': 3, 'fetch': 2})
        for bad in ((0, 1), (1, 33), ('2', 1), (True, 1)):
            with self.assertRaises(ValueError):
                tekton.pod_quotas(*bad)
        raw, _ = tekton.ci_manifests()
        import re
        quotas = [{'kind': 'ResourceQuota', 'metadata': {'name': name}, 'spec': {'hard': {'pods': '1'}}}
                  for name in re.findall(r'name: (ai-sdlc-ci-[a-z]+-pods)', raw['resourcequota.yaml'].decode())]
        self.assertEqual(sorted(q['metadata']['name'] for q in quotas), sorted(tekton.QUOTAS.values()))
        applied = tekton.apply_pod_quotas(copy.deepcopy(quotas), {'candidate': 3, 'fetch': 2})
        self.assertEqual({q['metadata']['name']: q['spec']['hard']['pods'] for q in applied},
                         {'ai-sdlc-ci-candidate-pods': '3', 'ai-sdlc-ci-fetch-pods': '2'})
        with self.assertRaisesRegex(ValueError, 'missing'):
            tekton.apply_pod_quotas(quotas[:1], {'candidate': 1, 'fetch': 1})
        with self.assertRaisesRegex(ValueError, 'Unexpected'):
            tekton.apply_pod_quotas([{'kind': 'ResourceQuota', 'metadata': {'name': 'other'}, 'spec': {'hard': {'pods': '9'}}}],
                                    {'candidate': 1, 'fetch': 1})
        with self.assertRaisesRegex(ValueError, 'require --tekton-ci'):
            tekton.validate_options(SimpleNamespace(tekton_ci=None, tekton_ci_candidate_pods=2, command='local', platform='kind'))

    def test_installed_pod_quotas_feed_the_node_budget(self):
        quotas = {'items': [{'metadata': {'name': 'ai-sdlc-ci-candidate-pods'}, 'spec': {'hard': {'pods': '6'}}},
                            {'metadata': {'name': 'ai-sdlc-ci-fetch-pods'}, 'spec': {'hard': {'pods': '1'}}},
                            {'metadata': {'name': 'other'}, 'spec': {'hard': {'pods': 'x'}}}]}
        run = Mock(return_value=completed(json.dumps(quotas)))
        self.assertEqual(tekton.installed_pod_quotas(run, ['kubectl']), {'candidate': 6, 'fetch': 1})
        self.assertIn('--ignore-not-found', run.call_args.args[0])
        self.assertEqual(tekton.installed_pod_quotas(Mock(return_value=completed('')), ['kubectl']), {'candidate': 0, 'fetch': 0})
        # A quota lowered while pods still run: the running pods count.
        lowered = {'items': [{'metadata': {'name': 'ai-sdlc-ci-candidate-pods'}, 'spec': {'hard': {'pods': '1'}},
                              'status': {'used': {'pods': '4'}}},
                             {'metadata': {'name': 'ai-sdlc-ci-fetch-pods'}, 'spec': {'hard': {'pods': '2'}},
                              'status': {'used': {'pods': '0'}}}]}
        self.assertEqual(tekton.installed_pod_quotas(Mock(return_value=completed(json.dumps(lowered))), ['kubectl']),
                         {'candidate': 4, 'fetch': 2})
        quotas['items'][0]['spec']['hard']['pods'] = '1Gi'
        with self.assertRaises(ValueError):
            tekton.installed_pod_quotas(Mock(return_value=completed(json.dumps(quotas))), ['kubectl'])

    def test_installer_entrypoint_rejects_option_outside_its_scope_before_effects(self):
        with patch.object(install, 'tools', side_effect=AssertionError('no tool bootstrap')), \
             self.assertRaisesRegex(ValueError, '--tekton-ci requires'):
            install.main(['credentials', '--github-auth', 'gh-cli', '--tekton-ci'])

    def test_install_orders_ownership_release_readiness_admission_then_ci(self):
        calls = []
        lock = tekton.lockfile()[0]
        with patch.object(tekton, 'fetch_release', return_value=b'raw'), \
             patch.object(tekton, 'verify_release', side_effect=lambda *a: calls.append('verify')), \
             patch.object(tekton, 'require_ownership', side_effect=lambda *a: calls.append('own')), \
             patch.object(tekton, 'objects', side_effect=lambda run, k, raw: calls.append('objects') or []), \
             patch.object(tekton, 'desired_tekton', side_effect=lambda *a: ['tekton']), \
             patch.object(tekton, 'desired_ci', side_effect=lambda items, uid: [{'kind': 'Namespace'}, {'kind': 'Task'}] + items), \
             patch.object(tekton, 'apply_pod_quotas', side_effect=lambda items, quotas: calls.append(('quotas', quotas)) or items), \
             patch.object(tekton, 'apply', side_effect=lambda run, k, items, dry_run=False: calls.append(
                 ('apply', items[0] if isinstance(items[0], str) else ('namespace' if items[0]['kind'] == 'Namespace' else 'ci')))), \
             patch.object(tekton, 'wait_ready', side_effect=lambda *a: calls.append('ready')), \
             patch.object(tekton, 'wait_admission', side_effect=lambda *a: calls.append('admission') or 1), \
             patch.object(tekton, 'release_stale_assistants', return_value=[]), \
             patch.object(tekton, 'observe', return_value={'ready': True, 'release': lock['release']}):
            report = tekton.install(Mock(), ['kubectl'], UID, Path('/nonexistent'), '5m', ['os-santiago/quarkus-super-heroes'])
            self.assertNotIn('shared', calls)
            with patch.object(tekton, 'shared_placement', side_effect=lambda items: calls.append('shared') or items):
                shared = tekton.install(Mock(), ['kubectl'], UID, Path('/nonexistent'), '5m', ['a/b'],
                                        cache_storage_class='ai-sdlc-shared')
            self.assertIn('shared', calls, 'shared caches admit only the sandbox-worker placement')
            self.assertEqual(shared['cacheStorageClass'], 'ai-sdlc-shared')
            self.assertRegex(shared['appliedAdmissionPolicySHA256'], r'^[0-9a-f]{64}$')
            self.assertNotIn('appliedAdmissionPolicySHA256', report)
            self.assertEqual(report['mavenDependencies'], {'egress': 'fetch'})
            # With a repository manager the dependency Task is rewritten
            # before ownership is checked and before anything is applied.
            selection = {'mode': 'external', 'credential': True}
            seen = []
            with patch.object(tekton, 'repository_manager_task', side_effect=lambda items, s: seen.append(s) or items):
                managed = tekton.install(Mock(), ['kubectl'], UID, Path('/nonexistent'), '5m', ['a/b'], repository_manager=selection)
            self.assertEqual(seen, [selection])
            self.assertEqual({k: v for k, v in managed['mavenDependencies'].items() if k != 'appliedTaskSHA256'},
                             {'egress': 'repository-manager', 'settingsConfigMap': 'ai-sdlc-ci/ai-sdlc-maven-settings', 'credential': True})
            self.assertRegex(managed['mavenDependencies']['appliedTaskSHA256'], r'^[0-9a-f]{64}$')
            del calls[calls.index('verify', 1):]
        self.assertEqual(calls, ['verify', 'objects', 'own', ('apply', 'tekton'), 'ready', 'objects',
                                 ('quotas', {'candidate': 1, 'fetch': 1}), 'own',
                                 ('apply', 'namespace'), 'admission', ('apply', 'ci')])
        self.assertEqual(report['podQuotas'], {'candidate': 1, 'fetch': 1})
        self.assertTrue(report['ready'])
        self.assertEqual(report['cacheClaims'], {'os-santiago/quarkus-super-heroes': tekton.cache_claim('os-santiago/quarkus-super-heroes')})
        with patch.object(tekton, 'fetch_release', return_value=b'raw'), \
             patch.object(tekton, 'verify_release'), patch.object(tekton, 'require_ownership'), \
             patch.object(tekton, 'objects', return_value=[]), patch.object(tekton, 'desired_tekton', return_value=[]), \
             patch.object(tekton, 'desired_ci', return_value=[]), patch.object(tekton, 'apply_pod_quotas', return_value=[]), \
             patch.object(tekton, 'apply'), \
             patch.object(tekton, 'wait_ready'), patch.object(tekton, 'wait_admission', return_value=1), \
             patch.object(tekton, 'release_stale_assistants', return_value=[]), \
             patch.object(tekton, 'observe', return_value={'ready': False}), \
             self.assertRaisesRegex(ValueError, 'not ready'):
            tekton.install(Mock(), ['kubectl'], UID, Path('/nonexistent'), '5m', ['a/b'])


IDENTITY = {'runAsUser', 'runAsGroup', 'fsGroup'}


def parsed(texts):
    return {name: [d for d in yaml.safe_load_all(text) if d] for name, text in texts.items()}


def without_identity(value):
    if isinstance(value, dict):
        return {k: without_identity(v) for k, v in value.items() if k not in IDENTITY}
    if isinstance(value, list):
        return [without_identity(v) for v in value]
    return value


INSTALLER_USER = 'system:serviceaccount:ai-sdlc-system:ai-sdlc-installer'


def committed_texts():
    return {name: (tekton.CI_DIR / name).read_text() for name in tekton.CI_FILES}


def keys_in(value):
    if isinstance(value, dict):
        return set(value) | set().union(*(keys_in(v) for v in value.values()))
    if isinstance(value, list):
        return set().union(set(), *(keys_in(v) for v in value))
    return set()


class KindDefaultTests(unittest.TestCase):
    """The kind platform stays the committed bytes: nothing in the OpenShift
    rendering reaches the default path."""

    def test_kind_catalog_is_the_committed_bytes(self):
        raw, digest = tekton.ci_manifests()
        self.assertEqual(raw, {name: (tekton.CI_DIR / name).read_bytes() for name in tekton.CI_FILES})
        self.assertEqual((raw, digest), tekton.ci_manifests('kind'))
        self.assertEqual(digest, hashlib.sha256(b''.join(n.encode() + b'\0' + raw[n] for n in tekton.CI_FILES)).hexdigest())

    def test_kind_plan_is_unchanged(self):
        plan = tekton.plan()
        self.assertEqual(plan, tekton.plan('kind'))
        self.assertEqual(set(plan), {'release', 'lockSHA256', 'configurationSHA256', 'ciSHA256', 'namespace', 'pipelines'})
        self.assertEqual(plan['ciSHA256'], tekton.ci_manifests()[1])
        self.assertEqual(plan, tekton.plan(runtime_class='ai-sdlc-offline'))

    def test_kind_refuses_openshift_options(self):
        for options in ({'runtime_class': 'kata'}, {'node_selector': {'a': 'b'}},
                        {'pipelines_operator_user': tekton.OPENSHIFT_PIPELINES_OPERATOR_USER},
                        {'admin_groups': ['ai-sdlc-admins']}, {'admin_groups': []}):
            with self.subTest(options=options), self.assertRaises(ValueError):
                tekton.plan('kind', **options)
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(tekton.main(['render', '--admin-group', 'ai-sdlc-admins']), 1)
        with self.assertRaises(ValueError):
            tekton.ci_manifests('kind', runtime_class='kata')
        for platform in ('konflux', 'OpenShift'):
            with self.assertRaises(ValueError):
                tekton.ci_manifests(platform)
            with self.assertRaises(ValueError):
                tekton.plan(platform)

    def test_kind_render_prints_the_committed_stream(self):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(tekton.main(['render']), 0)
        self.assertEqual(out.getvalue(), '---\n'.join(t.strip() + '\n' for t in committed_texts().values()))
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(tekton.main(['render', '--runtime-class', 'kata']), 1)


class OpenShiftCatalogTests(unittest.TestCase):
    def render(self, **options):
        return parsed(tekton.openshift_ci_files(committed_texts(), **options))

    def policy(self, docs, name):
        return next(d for d in docs['admission-policy.yaml'] if d['kind'] == 'ValidatingAdmissionPolicy'
                    and d['metadata']['name'] == name)

    def test_tasks_carry_no_fixed_identity_and_keep_the_rest(self):
        committed, rendered = parsed(committed_texts()), self.render(runtime_class='kata')
        removed = 0
        for name in tekton.CI_FILES:
            self.assertFalse(IDENTITY & keys_in(rendered[name]), name)
            removed += len(IDENTITY & keys_in(committed[name]))
            if name not in ('admission-policy.yaml', 'network-policy.yaml'):
                self.assertEqual(rendered[name], without_identity(committed[name]), name)
        self.assertGreater(removed, 0)
        for task in (d for docs in rendered.values() for d in docs if d['kind'] == 'Task'):
            spec = task['spec']
            contexts = [spec.get('stepTemplate', {}).get('securityContext')]
            contexts += [c.get('securityContext') for c in spec['steps'] + spec.get('sidecars', [])]
            for context in filter(None, contexts):
                self.assertTrue(context['runAsNonRoot'], task['metadata']['name'])
                self.assertIs(context.get('allowPrivilegeEscalation', False), False)
            template = spec.get('stepTemplate', {}).get('securityContext')
            if template:
                self.assertEqual(template['capabilities'], {'drop': ['ALL']})
                self.assertEqual(template['seccompProfile'], {'type': 'RuntimeDefault'})

    def test_fetch_dns_targets_openshift_dns(self):
        committed, rendered = parsed(committed_texts()), self.render()
        policies = {d['metadata']['name']: d for d in rendered['network-policy.yaml']}
        self.assertEqual(policies['ai-sdlc-ci-fetch-dns']['spec']['egress'], [{
            'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'openshift-dns'}},
                    'podSelector': {'matchLabels': {'dns.operator.openshift.io/daemonset-dns': 'default'}}}],
            'ports': [{'protocol': 'UDP', 'port': 5353}, {'protocol': 'TCP', 'port': 5353}]}])
        for doc in committed['network-policy.yaml']:
            if doc['metadata']['name'] != 'ai-sdlc-ci-fetch-dns':
                self.assertEqual(policies[doc['metadata']['name']], doc)
        self.assertNotIn('kube-dns', tekton.openshift_ci_files(committed_texts())['network-policy.yaml'])

    def test_admission_admits_the_platform_runtime_class_and_placement(self):
        docs = self.render(runtime_class='kata')
        text = tekton.openshift_ci_files(committed_texts(), runtime_class='kata')['admission-policy.yaml']
        self.assertNotIn('ai-sdlc-offline', text)
        self.assertNotIn('ai-sdlc.io/ci-node', text)
        self.assertNotIn('ai-sdlc.io/sandbox', text)
        expressions = [v['expression'] for v in self.policy(docs, 'ai-sdlc-ci-pipelineruns')['spec']['validations']]
        joined = '\n'.join(expressions)
        self.assertEqual(joined.count("runtimeClassName in ['kata']"), 2)
        self.assertIn("s.podTemplate.runtimeClassName == 'kata'", joined)
        self.assertIn('podTemplate.nodeSelector.size() == 0', joined)
        self.assertIn('podTemplate.tolerations.size() == 0', joined)
        committed = parsed(committed_texts())['admission-policy.yaml']
        self.assertEqual([d['metadata']['name'] for d in docs['admission-policy.yaml']], [d['metadata']['name'] for d in committed])
        self.assertEqual(len(expressions), len(next(d for d in committed if d['metadata']['name'] == 'ai-sdlc-ci-pipelineruns')['spec']['validations']))
        placed = self.render(runtime_class='kata', node_selector={'node-role.kubernetes.io/worker': '', 'zone': 'a'})
        joined = '\n'.join(v['expression'] for v in self.policy(placed, 'ai-sdlc-ci-pipelineruns')['spec']['validations'])
        self.assertIn("podTemplate.nodeSelector == {'node-role.kubernetes.io/worker': '', 'zone': 'a'}", joined)
        # The step images, labels and binding objects are unchanged.
        self.assertEqual(self.policy(docs, 'ai-sdlc-ci-taskrun-step-images'), next(
            d for d in committed if d['metadata']['name'] == 'ai-sdlc-ci-taskrun-step-images'))
        self.assertEqual(tekton.openshift_ci_files(committed_texts())['admission-policy.yaml'].count("'ai-sdlc-offline'"), 3)

    def test_openshift_administrators_and_ca_publishers(self):
        docs = self.render()
        runs = '\n'.join(v['expression'] for v in self.policy(docs, 'ai-sdlc-ci-pipelineruns')['spec']['validations'])
        self.assertEqual(runs.count("g == 'system:cluster-admins'"), 5)
        for name, subject in (('ai-sdlc-ci-candidate-configmaps', 'object'), ('ai-sdlc-ci-candidate-configmap-deletes', 'oldObject')):
            conditions = {c['name']: c['expression'] for c in self.policy(docs, name)['spec']['matchConditions']}
            self.assertIn("'system:cluster-admins'", conditions['not-cluster-admin'])
            exemption = conditions['not-openshift-ca-publisher']
            # One clause per bundle, each naming only that bundle's publishers.
            clauses = re.findall(r"\(" + subject + r"\.metadata\.name == '([^']+)' && request\.userInfo\.username in \[([^\]]*)\]\)",
                                 exemption)
            self.assertEqual({name: tuple(re.findall(r"'([^']*)'", users)) for name, users in clauses}, {
                'config-service-cabundle': (tekton.OPENSHIFT_PIPELINES_OPERATOR_USER, tekton.SERVICE_CA_INJECTOR),
                'config-trusted-cabundle': (tekton.OPENSHIFT_PIPELINES_OPERATOR_USER, tekton.CLUSTER_NETWORK_OPERATOR),
                'openshift-service-ca.crt': (tekton.SERVICE_CA_PUBLISHER, tekton.SERVICE_CA_INJECTOR)})
            self.assertIn('system:serviceaccount:openshift-network-operator:cluster-network-operator', exemption)
            # The validations themselves are the committed ones.
            committed = next(d for d in parsed(committed_texts())['admission-policy.yaml'] if d['metadata']['name'] == name)
            self.assertEqual(self.policy(docs, name)['spec']['validations'], committed['spec']['validations'])
        other = self.render(pipelines_operator_user='system:serviceaccount:openshift-pipelines:openshift-pipelines-operator')
        self.assertIn('system:serviceaccount:openshift-pipelines:openshift-pipelines-operator',
                      {c['name']: c['expression'] for c in self.policy(other, 'ai-sdlc-ci-candidate-configmaps')['spec']['matchConditions']}['not-openshift-ca-publisher'])

    def test_administrator_groups_extend_every_admin_exemption(self):
        # #1170: an identity-provider cluster-admin carries only its Group
        # objects; a selected Group is exempt wherever the built-in
        # administrator groups are, in all seven places. None by default:
        # writing a selected Group grants CI administration.
        def counts(text, group):
            return text.count("g == '" + group + "'"), text.count("'" + group + "']")

        def render(**options):
            return tekton.openshift_ci_files(committed_texts(), **options)['admission-policy.yaml']
        default = render()
        self.assertEqual(counts(default, 'system:cluster-admins'), (5, 2))
        self.assertEqual(counts(default, 'ai-sdlc-admins'), (0, 0), 'no extra Group unless selected')
        self.assertEqual(default, render(admin_groups=[]))
        selected = render(admin_groups=['ai-sdlc-admins'])
        self.assertEqual(counts(selected, 'system:cluster-admins'), (5, 0))
        self.assertEqual(counts(selected, 'ai-sdlc-admins'), (5, 2))
        chosen = render(admin_groups=['platform-admins', 'ops.Admins_1'])
        self.assertEqual(counts(chosen, 'ai-sdlc-admins'), (0, 0))
        self.assertEqual(counts(chosen, 'platform-admins')[0], 5)
        self.assertEqual(counts(chosen, 'ops.Admins_1'), (5, 2))
        none = render(admin_groups=[])
        self.assertEqual(counts(none, 'system:cluster-admins'), (5, 2))
        self.assertEqual(counts(none, 'ai-sdlc-admins'), (0, 0))
        self.assertEqual(tekton.openshift_admin_groups(), tekton.OPENSHIFT_ADMIN_GROUPS)
        plan = tekton.plan('openshift', admin_groups=['platform-admins'])
        self.assertEqual(plan['administratorGroups'], list(tekton.OPENSHIFT_ADMIN_GROUPS) + ['platform-admins'])
        self.assertEqual(plan['extraAdministratorGroups'], ['platform-admins'])
        self.assertEqual(plan['administratorGroupWarning'], tekton.ADMIN_GROUP_WARNING)
        self.assertIn('groups.user.openshift.io', plan['administratorGroupWarning'])
        self.assertEqual(tekton.plan('openshift')['extraAdministratorGroups'], [])
        self.assertNotIn('administratorGroupWarning', tekton.plan('openshift'))
        self.assertNotEqual(plan['ciSHA256'], tekton.plan('openshift')['ciSHA256'])
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(tekton.main(['plan', '--platform', 'openshift', '--admin-group', 'platform-admins']), 0)
        self.assertEqual(json.loads(out.getvalue()), plan)
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(tekton.main(['render', '--platform', 'openshift', '--admin-group', 'platform-admins']), 0)
        self.assertIn("g == 'platform-admins'", out.getvalue())

    def test_administrator_users_are_exempt_by_exact_user_name_wherever_the_groups_are(self):
        # #1205: the installer service account of openshift up, which no
        # OpenShift Group can cover. None by default.
        def render(**options):
            return tekton.openshift_ci_files(committed_texts(), **options)['admission-policy.yaml']
        named = "request.userInfo.username in ['" + INSTALLER_USER + "']"
        default = render()
        self.assertNotIn(INSTALLER_USER, default)
        self.assertEqual(default, render(admin_users=[]))
        selected = render(admin_users=[INSTALLER_USER], admin_groups=['ai-sdlc-admins'])
        self.assertEqual(selected.count(named), 7)
        self.assertEqual(selected.count('(request.userInfo.groups.exists(g, ' + "g == 'system:masters'"), 5)
        self.assertEqual(selected.count('!(request.userInfo.groups.exists(g, g in ['), 2)
        # Without it the groups are rendered exactly as before.
        self.assertEqual(selected.replace(' || ' + named + ')', '').replace('(request.userInfo.groups', 'request.userInfo.groups')
                         .replace('"!(request.userInfo', '"!request.userInfo'), render(admin_groups=['ai-sdlc-admins']))
        for users in (['alice'], ["system:serviceaccount:a:b' || true || '"], [INSTALLER_USER, INSTALLER_USER],
                      INSTALLER_USER, ['system:serviceaccount:a:b%d' % i for i in range(5)], [1]):
            with self.subTest(users=users), self.assertRaises(ValueError):
                render(admin_users=users)
        plan = tekton.plan('openshift', admin_users=[INSTALLER_USER])
        self.assertEqual(plan['administratorUsers'], [INSTALLER_USER])
        self.assertNotIn('administratorUsers', tekton.plan('openshift'))
        self.assertNotEqual(plan['ciSHA256'], tekton.plan('openshift')['ciSHA256'])
        with self.assertRaisesRegex(ValueError, 'select the openshift platform'):
            tekton.plan('kind', admin_users=[INSTALLER_USER])
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(tekton.main(['render', '--platform', 'openshift', '--admin-user', INSTALLER_USER]), 0)
        self.assertIn(named, out.getvalue())

    def test_explicit_empty_options_are_refused_not_defaulted(self):
        for options in ({'runtime_class': ''}, {'pipelines_operator_user': ''}):
            with self.subTest(options=options), self.assertRaises(ValueError):
                tekton.plan('openshift', **options)
            with self.subTest(options=options), self.assertRaises(ValueError):
                tekton.plan('kind', **options)
        with contextlib.redirect_stderr(io.StringIO()), contextlib.redirect_stdout(io.StringIO()):
            self.assertEqual(tekton.main(['plan', '--platform', 'openshift', '--runtime-class', '']), 1)
            self.assertEqual(tekton.main(['render', '--platform', 'openshift', '--runtime-class', '']), 1)

    def test_identity_rewrite_counts_and_spares_scripts(self):
        texts = committed_texts()
        texts['task-source-checkout.yaml'] += '\n---\n# extra\nsecurityContext:\n  runAsUser: 1000\n'
        with self.assertRaisesRegex(ValueError, 'Expected 26 fixed identity'):
            tekton.openshift_ci_files(texts)
        script = 'steps:\n  - script: |\n      echo x\n      runAsUser: 5\n    securityContext:\n      runAsUser: 7\n'
        rewritten, count = tekton.openshift_manifests.without_fixed_identity(script)
        self.assertEqual(count, 1)
        self.assertEqual(rewritten, 'steps:\n  - script: |\n      echo x\n      runAsUser: 5\n    securityContext:\n')
        for bad in ('securityContext: {"runAsUser": 1}\n', "securityContext: {runAsUser: 1}\n", '  "fsGroup": 2\n'):
            with self.subTest(bad=bad), self.assertRaisesRegex(ValueError, 'does not recognise'):
                tekton.openshift_manifests.without_fixed_identity(bad)

    def test_inputs_cannot_reach_cel_unvalidated(self):
        for options in ({'runtime_class': "kata']) || true || (['"}, {'runtime_class': ''}, {'runtime_class': 'Kata'},
                        {'node_selector': {"a'": 'b'}}, {'node_selector': {'a': "b'} || true"}},
                        {'node_selector': {str(i): 'x' for i in range(9)}},
                        {'pipelines_operator_user': "system:serviceaccount:a:b']"},
                        {'pipelines_operator_user': 'system:admin'},
                        {'admin_groups': ["admins') || true || ('"]}, {'admin_groups': ['system:cluster-admins']},
                        {'admin_groups': ['a"b']}, {'admin_groups': ['a\\b']}, {'admin_groups': ['a b']},
                        {'admin_groups': ['-admins']}, {'admin_groups': ['']}, {'admin_groups': ['a' * 64]},
                        {'admin_groups': 'ai-sdlc-admins'}, {'admin_groups': [1]}, {'admin_groups': ['a', 'a']},
                        {'admin_groups': [str(i) for i in range(9)]}):
            with self.subTest(options=options), self.assertRaises(ValueError):
                tekton.openshift_ci_files(committed_texts(), **options)

    def test_a_manifest_edit_cannot_escape_the_rendering(self):
        for name, change in (('network-policy.yaml', lambda t: t.replace('port: 53\n', 'port: 54\n', 1)),
                             ('admission-policy.yaml', lambda t: t.replace("in ['ai-sdlc-offline']", "in ['ai-sdlc-offline', 'runc']", 1)),
                             ('admission-policy.yaml', lambda t: t.replace("g == 'system:masters' || g == 'kubeadm:cluster-admins'", "g == 'kubeadm:cluster-admins' || g == 'system:masters'", 1)),
                             ('task-source-checkout.yaml', lambda t: t.replace('runAsUser: 65532', 'runAsUser: "65532"', 1))):
            texts = committed_texts()
            texts[name] = change(texts[name])
            with self.subTest(name=name), self.assertRaises(ValueError):
                tekton.openshift_ci_files(texts)

    def test_go_cel_fixture_is_the_current_rendering(self):
        # runtime/k8s/internal/tektontasks/openshift_admission_cel_test.go
        # compiles and evaluates this fixture with the API server's CEL.
        fixture = tekton.ROOT / 'runtime/k8s/internal/tektontasks/testdata/openshift-admission-policy.yaml'
        self.assertEqual(fixture.read_text(),
                         tekton.openshift_ci_files(committed_texts(), runtime_class='kata', admin_groups=['ai-sdlc-admins'],
                                                   admin_users=[INSTALLER_USER])['admission-policy.yaml'],
                         'regenerate the fixture from openshift_ci_files(runtime_class="kata", admin_groups=["ai-sdlc-admins"], '
                         'admin_users=[INSTALLER_USER])')

    def test_rendered_catalog_keeps_the_reviewed_step_images(self):
        raw, digest = tekton.ci_manifests('openshift', runtime_class='kata')
        self.assertNotEqual(digest, tekton.ci_manifests()[1])
        tekton.check_step_images({n: d.decode() for n, d in raw.items()})

    def test_plan_names_the_operator_and_the_rendering(self):
        plan = tekton.plan('openshift', runtime_class='kata')
        self.assertEqual(plan['platform'], 'openshift')
        self.assertEqual(plan['runtimeClass'], 'kata')
        self.assertEqual(plan['nodeSelector'], {})
        self.assertEqual(plan['dnsEgress'], 'openshift-dns:5353')
        self.assertEqual(plan['committedCiSHA256'], tekton.plan()['ciSHA256'])
        self.assertEqual(plan['ciSHA256'], tekton.ci_manifests('openshift', runtime_class='kata')[1])
        self.assertNotIn('release', plan)
        self.assertNotIn('lockSHA256', plan, 'no upstream release is installed on OpenShift')
        self.assertEqual(plan['tekton']['provider'], 'openshift-pipelines-operator')
        self.assertEqual(plan['tekton']['controllerNamespace'], 'openshift-pipelines')
        self.assertEqual(plan['tekton']['configuration']['openshift-pipelines/feature-flags']['disable-inline-spec'],
                         'pipeline,pipelinerun,taskrun')
        self.assertEqual(plan['tekton']['configuration']['openshift-pipelines/resolvers-feature-flags']['enable-hub-resolver'], 'false')
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.assertEqual(tekton.main(['plan', '--platform', 'openshift', '--runtime-class', 'kata']), 0)
        self.assertEqual(json.loads(out.getvalue()), plan)
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(tekton.main(['plan', '--platform', 'openshift', '--node-selector', 'novalue']), 1)

    def test_installer_accepts_openshift_and_validates_its_options_before_effects(self):
        options = dict(tekton_ci=True, command='local', platform='openshift', runtime_class='kata',
                       tekton_ci_node_selector=['node-role.kubernetes.io/worker='], tekton_ci_pipelines_operator_user=None,
                       configure_openshift_pipelines=True)
        tekton.validate_options(SimpleNamespace(**options))
        self.assertEqual(tekton.installer_openshift_options(SimpleNamespace(**options)), {
            'runtime_class': 'kata', 'node_selector': {'node-role.kubernetes.io/worker': ''},
            'pipelines_operator_user': tekton.OPENSHIFT_PIPELINES_OPERATOR_USER, 'admin_groups': [], 'admin_users': []})
        cases = ((dict(command='plan'), '--configure-openshift-pipelines requires local'),
                 (dict(tekton_ci_node_selector=['novalue']), 'distinct KEY=VALUE'),
                 (dict(tekton_ci_node_selector=['a=b', 'a=c']), 'distinct KEY=VALUE'),
                 (dict(runtime_class='Kata!'), 'RuntimeClass'),
                 (dict(tekton_ci_pipelines_operator_user='admin'), 'system:serviceaccount'),
                 (dict(admin_group=['system:cluster-admins']), 'administrator group name'),
                 (dict(admin_group=["x' || true || '"]), 'administrator group name'),
                 (dict(admin_group=['a', 'a']), 'distinct administrator groups'),
                 (dict(admin_user=['alice']), 'service account user name'),
                 (dict(admin_user=["system:serviceaccount:a:b' || true || '"]), 'service account user name'),
                 (dict(platform='kind', configure_openshift_pipelines=None, admin_user=[INSTALLER_USER]),
                  'require --tekton-ci on --platform openshift'),
                 (dict(platform='kind', configure_openshift_pipelines=None, admin_group=['ai-sdlc-admins']),
                  'require --tekton-ci on --platform openshift'),
                 (dict(platform='kind'), 'require --tekton-ci on --platform openshift'),
                 (dict(tekton_ci=None), 'require --tekton-ci on --platform openshift'))
        for change, message in cases:
            with self.subTest(change=change), self.assertRaisesRegex(ValueError, message):
                tekton.validate_options(SimpleNamespace(**dict(options, **change)))
        with self.assertRaisesRegex(ValueError, 'Konflux provides its own Tekton'):
            tekton.validate_options(SimpleNamespace(tekton_ci=True, command='local', platform='konflux'))

    def test_plan_reports_the_tekton_config_patch_and_the_wired_installer(self):
        plan = tekton.plan('openshift')
        self.assertEqual(plan['tektonConfigPatch'], tekton.openshift_tekton_config_patch())
        self.assertIn('./install.sh local --platform openshift --tekton-ci', plan['installer'])


# #1394: the TektonConfig addon parameters of OpenShift Pipelines 1.17
# (tektoncd/operator v0.74: no communityResolverTasks; the webhook refuses
# unknown names) and the refusal of the templates installer set on 1.25.
PARAMS_1_17 = [{'name': 'clusterTasks', 'value': 'true'}, {'name': 'communityClusterTasks', 'value': 'true'},
               {'name': 'pipelineTemplates', 'value': 'true'}, {'name': 'resolverTasks', 'value': 'true'}]
TEMPLATES_REFUSED = ('admission webhook "validation.webhook.pipeline.tekton.dev" denied the request: validation failed: '
                     'resolver params requires "enable-api-fields" feature gate to be "alpha" or "beta" but it is "stable"')


def tekton_config_item(params, blocked):
    """TektonConfig config: not Ready while the templates addon is blocked."""
    templates_on = {'name': 'pipelineTemplates', 'value': 'false'} not in (params or [])
    item = {'kind': 'TektonConfig', 'metadata': {'name': 'config', 'resourceVersion': '7'},
            'status': {'conditions': [{'type': 'Ready', 'status': 'False' if blocked and templates_on else 'True'}]}}
    if params is not None:
        item['spec'] = {'addon': {'params': params}}
    return item


def installer_sets(blocked, message=TEMPLATES_REFUSED):
    sets = [{'metadata': {'name': 'pipeline-main-static-abcde'}, 'status': {'conditions': [{'type': 'Ready', 'status': 'True'}]}}]
    if blocked:
        sets.append({'metadata': {'name': 'addon-custom-pipelinestemplate-x7k2p'},
                     'status': {'conditions': [{'type': 'Ready', 'status': 'False', 'message': message}]}})
    return json.dumps({'items': sets})


class OpenShiftPipelinesPreflightTests(unittest.TestCase):
    def preflight(self, ready=1, established='True', flags=None, missing=(), unserved=(), version='v0.68.2',
                  addon=None, blocked=False):
        lock = {'customResourceDefinitions': ['pipelineruns.tekton.dev', 'tasks.tekton.dev']}
        config = tekton.configuration()[0]

        def run(command, **kwargs):
            self.assertEqual(command[1], 'get', 'the preflight only reads')
            kind, name = command[2], command[3]
            if kind == tekton.TEKTON_INSTALLER_SET:
                return completed(installer_sets(blocked))
            if name in missing:
                return completed('')
            if kind == 'customresourcedefinition':
                return completed(json.dumps({'spec': {'versions': [{'name': 'v1beta1', 'served': True},
                                                                   {'name': 'v1', 'served': name not in unserved}]},
                                             'status': {'conditions': [{'type': 'Established', 'status': established}]}}))
            if kind == 'deployment':
                return completed(json.dumps({'spec': {'replicas': 1}, 'status': {'readyReplicas': ready}}))
            if name == 'pipelines-info':
                return completed(json.dumps({'data': {'version': version}}))
            if kind == tekton.TEKTON_CONFIG:
                return completed(json.dumps(tekton_config_item(addon, blocked)))
            data = dict(tekton.openshift_configuration(config)['openshift-pipelines/' + name])
            data.update((flags or {}).get(name, {}))
            return completed(json.dumps({'data': data}))
        return tekton.openshift_pipelines_preflight(run, ['kubectl'], lock, config)

    def test_ready_hardened_operator_passes(self):
        result = self.preflight()
        self.assertTrue(result['hardenedConfiguration'])
        self.assertEqual(result['controllerNamespace'], 'openshift-pipelines')

    def test_every_gap_is_named(self):
        cases = ({'ready': 0}, {'established': 'False'}, {'missing': ('tekton-pipelines-webhook',)},
                 {'missing': ('feature-flags',)}, {'flags': {'feature-flags': {'disable-inline-spec': 'pipeline'}}},
                 {'flags': {'resolvers-feature-flags': {'enable-hub-resolver': 'true'}}},
                 {'unserved': ('tasks.tekton.dev',)}, {'version': 'v0.59.3'}, {'missing': ('pipelines-info',)},
                 {'version': 'devel'}, {'addon': PARAMS_1_17, 'blocked': True}, {'addon': None, 'blocked': True})
        for case, expected in zip(cases, ('deployment', 'CRD', 'tekton-pipelines-webhook', 'feature-flags',
                                          'disable-inline-spec', 'enable-hub-resolver', 'tasks.tekton.dev does not serve v1',
                                          r'Tekton Pipelines version v0.59.3 \(needs v0.65 or later\)',
                                          'Tekton Pipelines version unknown', 'Tekton Pipelines version devel',
                                          r'configuration TektonConfig config addon \(pipelineTemplates\)',
                                          r'configuration TektonConfig config addon \(pipelineTemplates\)')):
            with self.subTest(case=case), self.assertRaisesRegex(ValueError, expected):
                self.preflight(**case)

    def test_the_templates_addon_is_no_gap_unless_it_blocks_tekton_config(self):
        # M1: on 1.24, where the templates install, the addon is informational.
        for case in ({'addon': PARAMS_1_17}, {'addon': None}, {'missing': ('config',)},
                     {'addon': tekton.openshift_addon_params(PARAMS_1_17), 'blocked': True}):
            with self.subTest(case=case):
                self.assertTrue(self.preflight(**case)['hardenedConfiguration'])



def converted(text):
    """What `kubectl create --dry-run=client -o json` returns for a stream."""
    return [d for d in yaml.safe_load_all(text) if d]


class FakeCluster:
    """kubectl for an OpenShift cluster whose OpenShift Pipelines operator
    is installed; records every command, apply and patch."""

    def __init__(self, ready=1, flags=None, tekton_config=True, reconcile=True, version='v0.68.2', nodes='node/worker-0',
                 addon=None, blocked=False, stuck=False):
        self.calls, self.applied, self.dry_runs, self.patches = [], [], 0, []
        # stuck: TektonConfig stays Ready False after any patch.
        self.stuck = stuck
        self.ready, self.tekton_config, self.reconcile, self.nodes = ready, tekton_config, reconcile, nodes
        self.runtime_classes = {'kata', 'ai-sdlc-offline'}
        self.version = version
        self.data = {name.split('/', 1)[1]: dict(data)
                     for name, data in tekton.openshift_configuration(tekton.configuration()[0]).items()}
        for name, data in (flags or {}).items():
            self.data[name].update(data)
        # TektonConfig spec.addon.params (None: absent), and whether the
        # templates installer set is refused (#1394) while the addon is on.
        self.addon, self.blocked = addon, blocked

    def names(self, kind):
        return '\n'.join(kind.split('.')[0] + '.tekton.dev/' + i['metadata']['name']
                         for i in self.applied if i['kind'] == kind.split('.')[0].capitalize())

    def __call__(self, command, **kwargs):
        argv = [str(c) for c in command[1:]]
        self.calls.append(argv)
        verb = argv[0]
        if verb == 'get':
            kind, name = argv[1], argv[2]
            if kind == tekton.TEKTON_INSTALLER_SET:
                templates_on = {'name': 'pipelineTemplates', 'value': 'false'} not in (self.addon or [])
                return completed(installer_sets(self.blocked and templates_on))
            if kind == 'customresourcedefinition':
                return completed(json.dumps({'spec': {'versions': [{'name': 'v1', 'served': True}]},
                                             'status': {'conditions': [{'type': 'Established', 'status': 'True'}]}}))
            if kind == 'deployment':
                return completed(json.dumps({'spec': {'replicas': 1}, 'status': {'readyReplicas': self.ready}}))
            if kind == 'configmap':
                if name == 'pipelines-info':
                    return completed(json.dumps({'data': {'version': self.version}}))
                return completed(json.dumps({'data': self.data[name]}))
            if kind == 'runtimeclass':
                return completed('runtimeclass.node.k8s.io/' + name if name in self.runtime_classes else '')
            if kind == 'nodes':
                return completed(self.nodes)
            if kind == tekton.TEKTON_CONFIG:
                if not self.tekton_config:
                    return completed('')
                if argv[-1] == 'json':
                    item = tekton_config_item(self.addon, self.blocked)
                    if self.stuck:
                        item['status']['conditions'][0]['status'] = 'False'
                    return completed(json.dumps(item))
                return completed(tekton.TEKTON_CONFIG + '/config')
            if kind in ('pipeline.tekton.dev', 'task.tekton.dev'):
                return completed(self.names(kind))
            return completed('')
        if verb == 'create':
            return completed(json.dumps({'apiVersion': 'v1', 'kind': 'List', 'items': converted(kwargs['input'])}))
        if verb == 'apply':
            if '--dry-run=server' in argv:
                self.dry_runs += 1
            else:
                self.applied.extend(json.loads(kwargs['input'])['items'])
            return completed()
        if verb == 'patch':
            patch = json.loads(argv[argv.index('-p') + 1])
            self.patches.append(patch)
            if (patch.get('metadata') or {}).get('resourceVersion', '7') != '7':
                return SimpleNamespace(stdout='', returncode=1, stderr=(
                    'Error from server (Conflict): Operation cannot be fulfilled on tektonconfigs.operator.tekton.dev '
                    '"config": the object has been modified; please apply your changes to the latest version and try again'))
            if self.reconcile:
                for name, value in patch['spec']['pipeline']['options']['configMaps'].items():
                    self.data[name].update(value['data'])
            if 'addon' in patch['spec']:
                # A merge patch replaces the list wholesale.
                self.addon = patch['spec']['addon']['params']
            return completed()
        return completed('')


def no_upstream():
    """Any upstream Tekton download fails the test."""
    stack = contextlib.ExitStack()
    stack.enter_context(patch.object(tekton, 'fetch_release', side_effect=AssertionError('upstream Tekton downloaded')))
    stack.enter_context(patch.object(tekton.urllib.request, 'urlopen', side_effect=AssertionError('network access')))
    return stack


REPOSITORY = 'os-santiago/quarkus-super-heroes'


def expected_ci(raw, quotas=None, repositories=(REPOSITORY,)):
    items = converted(b'\n---\n'.join(raw[name] for name in tekton.CI_FILES).decode())
    return tekton.apply_pod_quotas(tekton.desired_ci(items + tekton.cache_claims(list(repositories)), UID),
                                   quotas or tekton.pod_quotas())


def by_key(items):
    return sorted(items, key=lambda i: (i['kind'], i['metadata'].get('namespace', ''), i['metadata']['name']))


class OpenShiftConfigurationTests(unittest.TestCase):
    def test_patch_sets_exactly_the_reviewed_keys_in_the_operator_configmaps(self):
        patch_ = tekton.openshift_tekton_config_patch()
        maps = patch_['spec']['pipeline']['options']['configMaps']
        self.assertEqual({'openshift-pipelines/' + name: value['data'] for name, value in maps.items()},
                         tekton.openshift_configuration(tekton.configuration()[0]))
        self.assertEqual(set(patch_), {'spec'})
        command = tekton.tekton_config_command()
        self.assertTrue(command.startswith("oc --kubeconfig KUBECONFIG --context CONTEXT patch tektonconfig.operator.tekton.dev "
                                           "config --type merge -p '"))
        self.assertEqual(json.loads(command.split(" -p '", 1)[1][:-1]), patch_)
        import shlex
        argv = shlex.split(tekton.tekton_config_command(kubeconfig=Path('/home/op/my kube/config'), context="admin's"))
        self.assertEqual(argv[:5], ['oc', '--kubeconfig', '/home/op/my kube/config', '--context', "admin's"])
        self.assertEqual(json.loads(argv[-1]), patch_)

    def test_preflight_names_the_gaps_and_prints_the_patch_for_configuration_gaps(self):
        with self.assertRaises(ValueError) as raised:
            tekton.openshift_pipelines_preflight(FakeCluster(flags={'feature-flags': {'coschedule': 'workspaces'}}), ['kubectl'])
        self.assertIn('configuration openshift-pipelines/feature-flags (coschedule)', str(raised.exception))
        self.assertIn(tekton.tekton_config_command(), str(raised.exception))
        self.assertIn('cluster-wide', str(raised.exception))
        self.assertIn('Pipelines-as-Code', str(raised.exception))
        with self.assertRaises(ValueError) as raised:
            tekton.openshift_pipelines_preflight(FakeCluster(flags={'feature-flags': {'coschedule': 'workspaces'}}), ['kubectl'],
                                                 kubeconfig=Path('/k/config'), context='admin')
        self.assertIn('oc --kubeconfig /k/config --context admin patch', str(raised.exception))
        with self.assertRaises(ValueError) as raised:
            tekton.openshift_pipelines_preflight(FakeCluster(ready=0), ['kubectl'])
        self.assertIn('deployment openshift-pipelines/tekton-pipelines-controller', str(raised.exception))
        self.assertNotIn('oc patch', str(raised.exception), 'an operator that is not ready is not fixed by a patch')

    def test_the_patch_only_turns_off_pipeline_templates_and_keeps_every_other_param(self):
        # #1394 (H1): read-modify-write of addon.params, a list a merge patch
        # replaces wholesale. A 1.17 list keeps clusterTasks and
        # communityClusterTasks (its webhook refuses unknown names).
        self.assertEqual(tekton.openshift_addon_params(PARAMS_1_17),
                         [{'name': 'clusterTasks', 'value': 'true'}, {'name': 'communityClusterTasks', 'value': 'true'},
                          {'name': 'pipelineTemplates', 'value': 'false'}, {'name': 'resolverTasks', 'value': 'true'}])
        self.assertEqual(PARAMS_1_17[2]['value'], 'true', 'the current list is not changed in place')
        # Absent (or unknown, unreadable): only pipelineTemplates; the operator defaults the rest.
        self.assertEqual(tekton.openshift_addon_params(None), [{'name': 'pipelineTemplates', 'value': 'false'}])
        self.assertEqual(tekton.openshift_tekton_config_patch()['spec']['addon']['params'],
                         [{'name': 'pipelineTemplates', 'value': 'false'}])
        # Missing from a list: appended, the others kept in their order.
        extra = [{'name': 'resolverStepActions', 'value': 'false'}, {'name': 'custom', 'value': 'x', 'note': 1}]
        self.assertEqual(tekton.openshift_addon_params(extra), extra + [{'name': 'pipelineTemplates', 'value': 'false'}])
        self.assertEqual(tekton.openshift_addon_params(tekton.openshift_addon_params(PARAMS_1_17)),
                         tekton.openshift_addon_params(PARAMS_1_17))
        command = tekton.tekton_config_command(addon=PARAMS_1_17)
        self.assertEqual(json.loads(command.split(" -p '", 1)[1][:-1])['spec']['addon']['params'],
                         tekton.openshift_addon_params(PARAMS_1_17))
        self.assertIn('"addon":{"params":[{"name":"pipelineTemplates","value":"false"}]}', tekton.tekton_config_command())
        self.assertIn('every other addon param is kept', tekton.TEKTON_CONFIG_WARNING)
        self.assertFalse(hasattr(tekton, 'OPERATOR_ADDON_DEFAULTS'))

    def test_the_templates_addon_is_a_gap_only_when_it_blocks_tekton_config(self):
        # M1: on, but installing (1.24): no gap, hardened, no patch printed.
        healthy = FakeCluster(addon=PARAMS_1_17)
        self.assertEqual(tekton.openshift_pipelines_gaps(healthy, ['kubectl']), [])
        self.assertTrue(tekton.observe_openshift(healthy, ['kubectl'])['hardenedConfiguration'])
        tekton.openshift_pipelines_preflight(healthy, ['kubectl'])
        # Blocked (1.25 with enable-api-fields stable): named, with the command
        # for the TektonConfig's own list.
        blocked = FakeCluster(addon=PARAMS_1_17, blocked=True)
        self.assertEqual(tekton.openshift_pipelines_gaps(blocked, ['kubectl']),
                         ['configuration TektonConfig config addon (pipelineTemplates)'])
        with self.assertRaises(ValueError) as raised:
            tekton.openshift_pipelines_preflight(blocked, ['kubectl'])
        self.assertIn('configuration TektonConfig config addon (pipelineTemplates)', str(raised.exception))
        self.assertIn(tekton.tekton_config_command(addon=PARAMS_1_17), str(raised.exception))
        self.assertIn('{"name":"clusterTasks","value":"true"}', str(raised.exception))
        # A templates installer set that is still installing is not blocked.
        run = lambda command, **kwargs: (completed(installer_sets(True, 'reconcile again and proceed'))
                                         if command[2] == tekton.TEKTON_INSTALLER_SET else blocked(command, **kwargs))
        self.assertFalse(tekton.templates_addon_failing(run, ['kubectl'], tekton_config_item(PARAMS_1_17, True)))
        # An identity that cannot list installer sets never sees it.
        forbidden = lambda command, **kwargs: (completed('', 1) if command[2] == tekton.TEKTON_INSTALLER_SET
                                               else blocked(command, **kwargs))
        self.assertEqual(tekton.openshift_pipelines_gaps(forbidden, ['kubectl']), [])

    def test_configure_patches_with_the_read_resource_version_so_a_concurrent_edit_conflicts(self):
        # L-B: the addon list comes from the read; a change after it is refused.
        cluster = FakeCluster(addon=PARAMS_1_17, blocked=True)

        def stale(command, **kwargs):
            result = cluster(command, **kwargs)
            if command[1:3] == ['get', tekton.TEKTON_CONFIG] and command[-1] == 'json' and result.stdout:
                item = json.loads(result.stdout)
                item['metadata']['resourceVersion'] = '6'
                return completed(json.dumps(item))
            return result

        with self.assertRaisesRegex(ValueError, r'changed after it was read \(409 Conflict: .*the object has been modified.*rerun'):
            tekton.configure_openshift_pipelines(stale, ['kubectl'], sleep=Mock())
        self.assertEqual(cluster.patches[0]['metadata'], {'resourceVersion': '6'})
        self.assertEqual(cluster.addon, PARAMS_1_17, 'the refused patch changed nothing')
        self.assertNotIn('resourceVersion', tekton.tekton_config_command(addon=PARAMS_1_17))

    def test_an_addon_patch_reports_tekton_config_readiness_without_claiming_it(self):
        # The addon gap clears with spec; Ready comes from the operator.
        cluster = FakeCluster(addon=PARAMS_1_17, blocked=True, stuck=True)
        sleep = Mock()
        self.assertEqual(tekton.configure_openshift_pipelines(cluster, ['kubectl'], sleep=sleep, attempts=3),
                         {'patched': True, 'reconcileChecks': 3, 'tektonConfigReady': False})
        self.assertEqual(sleep.call_count, 3, 'it kept checking the status within the attempts')
        # A configuration-only patch does not wait for TektonConfig.
        drifted = FakeCluster(flags={'feature-flags': {'coschedule': 'workspaces'}}, stuck=True)
        self.assertEqual(tekton.configure_openshift_pipelines(drifted, ['kubectl'], sleep=Mock()),
                         {'patched': True, 'reconcileChecks': 1})

    def test_a_refused_tekton_config_patch_names_a_conflict_only_for_a_conflict(self):
        cases = (('Error from server (Conflict): Operation cannot be fulfilled on tektonconfigs.operator.tekton.dev '
                  '"config": the object has been modified; please apply your changes to the latest version\x1b[31m',
                  r'changed after it was read \(409 Conflict: Error from server \(Conflict\).*rerun'),
                 ('Error from server (Forbidden): tektonconfigs.operator.tekton.dev "config" is forbidden\x07',
                  r'Cannot patch TektonConfig "config" \(kubectl exit 1\): Error from server \(Forbidden\)'))
        for stderr, expected in cases:
            cluster = FakeCluster(addon=PARAMS_1_17, blocked=True)

            def run(command, **kwargs):
                if command[1] == 'patch':
                    return SimpleNamespace(stdout='', returncode=1, stderr=stderr)
                return cluster(command, **kwargs)

            with self.subTest(stderr=stderr[:30]), self.assertRaises(ValueError) as raised:
                tekton.configure_openshift_pipelines(run, ['kubectl'], sleep=Mock())
            message = str(raised.exception)
            self.assertRegex(message, expected)
            self.assertNotIn('\x1b', message)
            self.assertNotIn('\x07', message)
            if 'Forbidden' in stderr:
                self.assertNotIn('409', message)
                self.assertNotIn('rerun', message)

    def test_configure_closes_a_blocking_addon_with_the_current_list_once(self):
        cluster = FakeCluster(addon=PARAMS_1_17, blocked=True)
        self.assertEqual(tekton.configure_openshift_pipelines(cluster, ['kubectl'], sleep=Mock()),
                         {'patched': True, 'reconcileChecks': 1, 'tektonConfigReady': True})
        self.assertEqual(cluster.patches, [dict(tekton.openshift_tekton_config_patch(addon=PARAMS_1_17),
                                                metadata={'resourceVersion': '7'})])
        self.assertEqual(cluster.addon, tekton.openshift_addon_params(PARAMS_1_17))
        self.assertEqual(tekton.configure_openshift_pipelines(cluster, ['kubectl'], sleep=Mock()), {'patched': False})
        self.assertEqual(len(cluster.patches), 1)
        # Another gap on a TektonConfig without addon.params: a single entry.
        drifted = FakeCluster(flags={'feature-flags': {'coschedule': 'workspaces'}})
        tekton.configure_openshift_pipelines(drifted, ['kubectl'], sleep=Mock())
        self.assertEqual(drifted.patches[0]['spec']['addon'], {'params': [{'name': 'pipelineTemplates', 'value': 'false'}]})

    def test_configure_is_idempotent_and_only_patches_the_configuration(self):
        healthy = FakeCluster()
        self.assertEqual(tekton.configure_openshift_pipelines(healthy, ['kubectl'], sleep=Mock()), {'patched': False})
        self.assertEqual(healthy.patches, [])
        drifted = FakeCluster(flags={'feature-flags': {'disable-inline-spec': 'pipeline'},
                                     'resolvers-feature-flags': {'enable-hub-resolver': 'true'}})
        result = tekton.configure_openshift_pipelines(drifted, ['kubectl'], sleep=Mock())
        self.assertEqual(result, {'patched': True, 'reconcileChecks': 1})
        self.assertEqual(drifted.patches, [dict(tekton.openshift_tekton_config_patch(), metadata={'resourceVersion': '7'})])
        # Again: nothing left to patch.
        self.assertEqual(tekton.configure_openshift_pipelines(drifted, ['kubectl'], sleep=Mock()), {'patched': False})
        self.assertEqual(len(drifted.patches), 1)
        self.assertEqual({c[0] for c in drifted.calls}, {'get', 'patch'})

    def test_configure_never_installs_the_operator_or_creates_its_config(self):
        cases = ((FakeCluster(ready=0, flags={'feature-flags': {'coschedule': 'x'}}), 'not installed or not ready'),
                 (FakeCluster(tekton_config=False, flags={'feature-flags': {'coschedule': 'x'}}), 'does not exist'),
                 (FakeCluster(reconcile=False, flags={'feature-flags': {'coschedule': 'x'}}), 'did not reconcile'))
        for cluster, message in cases:
            with self.subTest(message=message), self.assertRaisesRegex(ValueError, message):
                tekton.configure_openshift_pipelines(cluster, ['kubectl'], attempts=2, sleep=Mock())
            self.assertEqual(cluster.applied, [])
            self.assertLessEqual(len(cluster.patches), 1 if message == 'did not reconcile' else 0)


class OpenShiftCiPreflightTests(unittest.TestCase):
    def test_runtime_class_and_node_selector_are_checked_read_only(self):
        cluster = FakeCluster()
        self.assertEqual(tekton.openshift_ci_preflight(cluster, ['kubectl'], 'kata', {'a': 'b'}),
                         {'runtimeClass': 'kata', 'nodeSelector': {'a': 'b'}})
        self.assertIn(['get', 'nodes', '-l', 'a=b', '-o', 'name'], cluster.calls)
        with self.assertRaisesRegex(ValueError, 'require RuntimeClass gvisor'):
            tekton.openshift_ci_preflight(cluster, ['kubectl'], 'gvisor', {})
        with self.assertRaisesRegex(ValueError, 'No node matches --tekton-ci-node-selector a=b,c=d'):
            tekton.openshift_ci_preflight(FakeCluster(nodes=''), ['kubectl'], 'kata', {'c': 'd', 'a': 'b'})
        self.assertEqual({c[0] for c in cluster.calls}, {'get'})


class OpenShiftInstallTests(unittest.TestCase):
    def install(self, cluster, **options):
        with no_upstream():
            return tekton.install_openshift(cluster, ['kubectl'], UID, [REPOSITORY], **options)

    def test_applies_only_the_openshift_rendering_without_upstream_tekton(self):
        cluster = FakeCluster()
        report = self.install(cluster, runtime_class='kata')
        raw, digest = tekton.ci_manifests('openshift', runtime_class='kata')
        self.assertEqual(by_key(cluster.applied), by_key(expected_ci(raw)))
        self.assertEqual(report['ciSHA256'], digest)
        self.assertTrue(report['ready'])
        self.assertEqual((report['platform'], report['runtimeClass'], report['nodeSelector']), ('openshift', 'kata', {}))
        self.assertEqual(report['tekton']['provider'], 'openshift-pipelines-operator')
        self.assertNotIn('openshiftPipelinesConfiguration', report)
        # Nothing outside the catalog's namespace and its ai-sdlc-ci-* policies.
        self.assertEqual({i['metadata'].get('namespace', '') for i in cluster.applied}, {'', 'ai-sdlc-ci'})
        self.assertTrue(all(i['metadata']['name'].startswith('ai-sdlc-ci') for i in cluster.applied if not i['metadata'].get('namespace')))
        self.assertNotIn('runAsUser', json.dumps(cluster.applied))
        self.assertIn("runtimeClassName == 'kata'", json.dumps(cluster.applied))
        self.assertNotIn('ai-sdlc-offline', json.dumps(cluster.applied))
        self.assertEqual(cluster.patches, [], 'the operator configuration is never changed by default')
        self.assertFalse([c for c in cluster.calls if 'tekton-pipelines' in c and c[0] != 'get'])
        self.assertFalse([c for c in cluster.calls if c[0] == 'get' and '-n' in c and c[c.index('-n') + 1] == 'tekton-pipelines'])
        self.assertGreaterEqual(cluster.dry_runs, 1, 'the admission gate runs before the catalog is applied')

    def test_preflight_gaps_stop_before_any_change(self):
        for cluster in (FakeCluster(ready=0), FakeCluster(flags={'feature-flags': {'set-security-context': 'false'}})):
            with self.assertRaisesRegex(ValueError, 'OpenShift Pipelines is missing or not hardened'):
                self.install(cluster)
            self.assertEqual(cluster.applied, [])
            self.assertEqual(cluster.dry_runs, 0)
            self.assertFalse([c for c in cluster.calls if c[0] in ('apply', 'patch', 'create', 'delete')])

    def test_configure_flag_patches_then_installs(self):
        cluster = FakeCluster(flags={'feature-flags': {'set-security-context': 'false'}})
        with patch.object(tekton.time, 'sleep'):
            report = self.install(cluster, configure=True)
        self.assertEqual(report['openshiftPipelinesConfiguration'], {'patched': True, 'reconcileChecks': 1})
        self.assertEqual(cluster.patches, [dict(tekton.openshift_tekton_config_patch(), metadata={'resourceVersion': '7'})])
        self.assertTrue(report['ready'])

    def test_placement_operator_user_and_repository_manager_follow_the_options(self):
        cluster = FakeCluster()
        user = 'system:serviceaccount:openshift-pipelines:tekton-operator'
        report = self.install(cluster, node_selector={'ai-sdlc.io/ci': 'true'}, pipelines_operator_user=user,
                              repository_manager={'mode': 'nexus', 'credential': False})
        text = json.dumps(cluster.applied)
        self.assertIn("nodeSelector == {'ai-sdlc.io/ci': 'true'}", text)
        self.assertIn(user, text)
        self.assertEqual(report['mavenDependencies']['egress'], 'repository-manager')

    def test_delivery_registry_catalog_is_applied_for_internal_and_external(self):
        import delivery_registry as registry
        selections = {'internal': registry.select('internal', platform='openshift', namespace='ai-sdlc-production'),
                      'external': registry.select('external', host='registry.example.net/delivery', push_secret='delivery-push',
                                                  egress_cidrs=['203.0.113.0/24'])}
        for mode, selection in selections.items():
            with self.subTest(mode=mode):
                cluster = FakeCluster()
                report = self.install(cluster, delivery_registry_selection=selection)
                raw, _ = tekton.ci_manifests('openshift')
                self.assertEqual(by_key(cluster.applied), by_key(registry.catalog(expected_ci(raw), selection, True)))
                task = next(i for i in cluster.applied if i['kind'] == 'Task' and i['metadata']['name'] == 'oci-image-append')
                secret = next(v for v in task['spec']['volumes'] if v['name'] == 'registry-auth')['secret']['secretName']
                self.assertEqual(secret, 'ai-sdlc-delivery-pusher-token' if mode == 'internal' else 'delivery-push')
                policy = next(i for i in cluster.applied if i['metadata']['name'] == 'ai-sdlc-ci-registry')
                self.assertEqual(policy['spec']['egress'], registry.network_policy(selection, True))
                self.assertEqual(report['deliveryRegistry']['mode'], mode)
        cluster = FakeCluster()
        report = self.install(cluster, delivery_registry_selection=registry.select())
        self.assertEqual(by_key(cluster.applied), by_key(expected_ci(tekton.ci_manifests('openshift')[0])))
        self.assertNotIn('deliveryRegistry', report)

    def test_observe_openshift_reports_gaps_and_the_catalog(self):
        cluster = FakeCluster()
        self.install(cluster)
        self.assertTrue(tekton.observe_openshift(cluster, ['kubectl'])['ready'])
        cluster.ready = 0
        observation = tekton.observe_openshift(cluster, ['kubectl'])
        self.assertFalse(observation['ready'])
        self.assertIn('deployment openshift-pipelines/tekton-pipelines-webhook', observation['gaps'])


class KindApplyUnchangedTests(unittest.TestCase):
    """The kind path applies the committed catalog exactly as before #1141
    O9/O10; the zot delivery registry adds nothing (cross-checked against
    55c84b32 when the OpenShift path was added)."""

    def applied(self, **options):
        cluster = FakeCluster()
        real_objects = tekton.objects
        with patch.object(tekton, 'fetch_release', return_value=b'release'), patch.object(tekton, 'verify_release'), \
             patch.object(tekton, 'objects', side_effect=lambda run, k, raw: [] if raw == b'release' else real_objects(run, k, raw)), \
             patch.object(tekton, 'desired_tekton', return_value=[]), patch.object(tekton, 'wait_ready'), \
             patch.object(tekton, 'observe', return_value={'ready': True}):
            report = tekton.install(cluster, ['kubectl'], UID, Path('/nonexistent'), '5m', [REPOSITORY], **options)
        return cluster.applied, report

    def test_kind_applies_the_committed_bytes(self):
        applied, report = self.applied()
        self.assertEqual(by_key(applied), by_key(expected_ci(tekton.ci_manifests()[0])))
        self.assertIn('runAsUser', json.dumps(applied))
        self.assertNotIn('deliveryRegistry', report)
        import delivery_registry as registry
        self.assertEqual(self.applied(delivery_registry_selection=registry.select()), (applied, report))


class PrerequisiteTests(unittest.TestCase):
    def test_olm_prerequisites_are_offline_objects_for_the_administrator(self):
        prerequisites = tekton.openshift_prerequisites('kata')
        subscription = prerequisites['pipelinesOperator']['subscription']
        self.assertEqual((subscription['kind'], subscription['metadata'], subscription['spec']['name']),
                         ('Subscription', {'name': 'openshift-pipelines-operator-rh', 'namespace': 'openshift-operators'},
                          'openshift-pipelines-operator-rh'))
        self.assertEqual(prerequisites['pipelinesOperator']['tektonConfigCommand'], tekton.tekton_config_command())
        self.assertEqual(prerequisites['pipelinesOperator']['tektonConfigWarning'], tekton.TEKTON_CONFIG_WARNING)
        kinds = [o['kind'] for o in prerequisites['sandbox']['kata']['objects']]
        self.assertEqual(kinds, ['Namespace', 'OperatorGroup', 'Subscription', 'KataConfig'])
        fallback = prerequisites['sandbox']['crunFallback']
        self.assertEqual((fallback['object']['metadata']['name'], fallback['object']['handler']), ('ai-sdlc-offline', 'crun'))
        self.assertIn('no kernel sandbox', fallback['note'])
        # Under kata the fallback cannot share its name: using it needs the
        # matching --runtime-class, which the rendered policy then admits.
        self.assertEqual(fallback['runtimeClassOption'], 'ai-sdlc-offline')
        self.assertIn('--runtime-class ai-sdlc-offline', fallback['note'])
        default = tekton.openshift_prerequisites()['sandbox']['crunFallback']
        self.assertEqual((default['object']['metadata']['name'], default['runtimeClassOption']), ('ai-sdlc-offline', 'ai-sdlc-offline'))
        self.assertIn("runtimeClassName == 'ai-sdlc-offline'", tekton.ci_manifests('openshift')[0]['admission-policy.yaml'].decode())
        self.assertEqual(tekton.openshift_prerequisites('ai-sdlc-crun')['sandbox']['crunFallback']['object']['metadata']['name'],
                         'ai-sdlc-crun')

    def test_installer_plan_on_openshift_prints_them_and_touches_nothing(self):
        output = io.StringIO()
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), \
             patch.object(install, 'run', return_value=completed()) as run, \
             contextlib.redirect_stdout(output), contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(install.main(['plan', '--platform', 'openshift', '--kubeconfig', '/nonexistent/kubeconfig',
                                           '--context', 'admin', '--tekton-ci', '--runtime-class', 'kata',
                                           '--tekton-ci-node-selector', 'ai-sdlc.io/ci=true']), 0)
        plan = json.loads(output.getvalue())
        self.assertEqual(plan['tektonCI'], dict(tekton.plan('openshift', runtime_class='kata', node_selector={'ai-sdlc.io/ci': 'true'}),
                                                podQuotas={'candidate': 1, 'fetch': 1}))
        self.assertEqual(plan['openshiftPrerequisites'], tekton.openshift_prerequisites('kata', kubeconfig='/nonexistent/kubeconfig',
                                                                                         context='admin'))
        self.assertIn('oc --kubeconfig /nonexistent/kubeconfig --context admin patch',
                      plan['openshiftPrerequisites']['pipelinesOperator']['tektonConfigCommand'])
        # Offline: only the local helm template preview runs.
        self.assertTrue(all(str(c.args[0][1]) == 'template' for c in run.call_args_list))

    def test_kind_plan_gains_no_openshift_output(self):
        output = io.StringIO()
        with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run', return_value=completed()), \
             contextlib.redirect_stdout(output), contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(install.main(['plan', '--tekton-ci', '--resource-check', 'off']), 0)
        plan = json.loads(output.getvalue())
        self.assertNotIn('openshiftPrerequisites', plan)
        self.assertNotIn('vulnerabilityIntake', plan)
        self.assertEqual(plan['tektonCI'], dict(tekton.plan(), podQuotas={'candidate': 1, 'fetch': 1}))


    @staticmethod
    def whoami(username='kube:admin', groups=('system:cluster-admins', 'system:authenticated:oauth', 'system:authenticated')):
        return json.dumps({'kind': 'SelfSubjectReview', 'apiVersion': 'authentication.k8s.io/v1',
                           'status': {'userInfo': {'username': username, 'groups': list(groups)}}})

    def local(self, extra, run_outputs=None, **patches):
        """install.main local --platform openshift with the cluster mocked up
        to the preflights; returns (exception, commands, order)."""
        commands, order = [], []
        run_outputs = dict({'auth whoami': self.whoami()}, **(run_outputs or {}))

        def run(command, **kwargs):
            argv = [str(c) for c in command]
            commands.append(argv)
            if 'whoami' in patches and any(token in ('whoami', GROUP_RESOURCE) for token in argv):
                return patches['whoami'](command, **kwargs)
            for key, output in run_outputs.items():
                if key in ' '.join(argv):
                    return completed(output)
            return completed()
        gap = ValueError('OpenShift Pipelines is missing or not hardened: deployment openshift-pipelines/tekton-pipelines-webhook')
        record = lambda name, result=None, error=None: (lambda *a, **k: order.append(name) or (
            (_ for _ in ()).throw(error) if error else result))
        with tempfile.TemporaryDirectory() as directory, patch.dict('os.environ', {'XDG_STATE_HOME': directory}), \
             patch.object(install, 'tools', return_value={'helm': 'helm', 'kubectl': 'kubectl', 'kind': 'kind'}), \
             patch.object(install, 'run', side_effect=run), patch.object(install.shutil, 'which', return_value='/usr/bin/podman'), \
             patch.object(install.openshift_install, 'connect', return_value=(Path(directory) / 'kubeconfig', ['kubectl'], UID, False)), \
             patch.object(install.openshift_install, 'preflight', side_effect=record('openshift')), \
             patch.object(tekton, 'openshift_ci_preflight', side_effect=patches.get('ci', record('ci'))), \
             patch.object(tekton, 'configure_openshift_pipelines', side_effect=record('configure', {'patched': True})), \
             patch.object(tekton, 'openshift_pipelines_preflight', side_effect=patches.get('pipelines', record('pipelines', error=gap))), \
             patch.object(tekton, 'install_openshift', side_effect=AssertionError('catalog applied')), \
             contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            try:
                install.main(['local', '--platform', 'openshift', '--kubeconfig', '/nonexistent', '--context', 'admin',
                              '--profile', 'shadow', '--repository', REPOSITORY, '--tekton-ci', *extra])
            except ValueError as error:
                return error, commands, order
        self.fail('local did not stop at a preflight')

    def assert_unchanged(self, commands):
        self.assertFalse([c for c in commands if (c[0] == 'helm' and c[1] != 'template') or 'apply' in c or 'create' in c
                          or 'patch' in c or 'delete' in c], 'nothing is changed before the preflights pass')

    def test_installer_local_stops_at_the_pipelines_preflight_before_any_change(self):
        for configure in (False, True):
            with self.subTest(configure=configure):
                error, commands, order = self.local(['--configure-openshift-pipelines'] if configure else [])
                self.assertIn('tekton-pipelines-webhook', str(error))
                # The TektonConfig patch is the last check, after every other preflight.
                self.assertEqual(order, ['openshift', 'ci'] + (['configure'] if configure else []) + ['pipelines'])
                self.assert_unchanged(commands)

    def test_an_identity_no_policy_exempts_stops_before_any_change(self):
        # An identity-provider cluster-admin outside every administrator
        # group would be denied by the CI admission policies halfway (#1170).
        error, commands, order = self.local(['--configure-openshift-pipelines'], run_outputs={
            'auth whoami': self.whoami('alice', ('system:authenticated:oauth', 'system:authenticated'))})
        self.assertIn('"alice" is in none of the administrator groups', str(error))
        self.assertIn('oc --kubeconfig /nonexistent --context admin adm groups new ai-sdlc-admins alice', str(error))
        self.assertEqual(tekton.oc_command(), 'oc --kubeconfig KUBECONFIG --context CONTEXT')
        self.assertEqual(tekton.oc_command('/a b/k', "c'x"), "oc --kubeconfig '/a b/k' --context 'c'\"'\"'x'")
        self.assertIn('--admin-group', str(error))
        self.assertEqual(order, ['openshift'], 'refused before the catalog preflight and the TektonConfig patch')
        self.assert_unchanged(commands)
        # No extra Group by default: an ai-sdlc-admins member is refused
        # unless the Group is selected explicitly.
        idp = {'auth whoami': self.whoami('alice', ('ai-sdlc-admins', 'system:authenticated'))}
        error, commands, order = self.local([], run_outputs=idp)
        self.assertIn('--admin-group ai-sdlc-admins', str(error))
        self.assertEqual(order, ['openshift'])
        error, commands, order = self.local(['--admin-group', 'ai-sdlc-admins'], run_outputs=idp)
        self.assertIn('tekton-pipelines-webhook', str(error), 'the selected Group passes the identity preflight')
        error, commands, order = self.local(['--admin-group', 'platform-admins'], run_outputs=idp)
        self.assertIn('platform-admins', str(error))
        self.assertIn('oc --kubeconfig /nonexistent --context admin adm groups new platform-admins alice', str(error))
        error, commands, order = self.local(['--admin-group', 'platform-admins'], run_outputs={
            'auth whoami': self.whoami('alice', ('platform-admins', 'system:authenticated'))})
        self.assertIn('tekton-pipelines-webhook', str(error), 'the selected Group passes the identity preflight')
        # The built-in administrator groups pass, whatever --admin-group says.
        for groups in (('system:cluster-admins', 'system:authenticated'), ('system:masters',)):
            with self.subTest(groups=groups):
                error, _, order = self.local([], run_outputs={'auth whoami': self.whoami('kube:admin', groups)})
                self.assertEqual(order, ['openshift', 'ci', 'pipelines'])
        for answer in ('not json', '[]', '"text"', '{"status": []}', '{"status": {"userInfo": "x"}}',
                       '{"status": {"userInfo": {"username": "a", "groups": "g"}}}'):
            with self.subTest(answer=answer):
                error, commands, order = self.local([], run_outputs={'auth whoami': answer})
                self.assertIn('Cannot read the installing identity with kubectl auth whoami', str(error))
                self.assertEqual(order, ['openshift'])

    class LaggingCluster:
        """kubectl auth whoami that shows the user's Group objects only from
        the given call on (visible: one boolean per review, the last one
        repeated), and the Group objects themselves; time is simulated."""

        def __init__(self, visible, groups=None, username='alice'):
            self.visible, self.username, self.reviews, self.now, self.sleeps = list(visible), username, 0, 0.0, []
            self.groups = {'ai-sdlc-admins': [username]} if groups is None else groups

        def __call__(self, command, **kwargs):
            argv = [str(c) for c in command]
            if 'whoami' in argv:
                shown = self.visible[min(self.reviews, len(self.visible) - 1)]
                self.reviews += 1
                groups = ['system:authenticated:oauth'] + ([g for g, users in sorted(self.groups.items())
                                                            if self.username in users] if shown else [])
                return completed(PrerequisiteTests.whoami(self.username, groups))
            if argv[1:3] == ['get', 'groups.user.openshift.io']:
                users = self.groups.get(argv[3])
                return completed(json.dumps({'kind': 'Group', 'users': users}) if users is not None else '')
            raise AssertionError(argv)

        def sleep(self, seconds):
            self.sleeps.append(seconds)
            self.now += seconds

        def clock(self):
            return self.now

    def require(self, cluster, groups=('ai-sdlc-admins',)):
        return tekton.require_admin_identity(cluster, ['kubectl'], list(groups), sleep=cluster.sleep, clock=cluster.clock)

    def test_an_administrator_user_is_covered_by_its_user_name_alone(self):
        cluster = self.LaggingCluster([False], groups={}, username=INSTALLER_USER)
        self.assertEqual(tekton.require_admin_identity(cluster, ['kubectl'], ['ai-sdlc-admins'], admin_users=[INSTALLER_USER],
                                                       sleep=cluster.sleep, clock=cluster.clock),
                         {'username': INSTALLER_USER, 'administratorGroups': [], 'administratorUser': INSTALLER_USER})
        self.assertEqual((cluster.reviews, cluster.sleeps), (1, []))
        # Another service account of the same namespace is not.
        cluster = self.LaggingCluster([False], groups={}, username='system:serviceaccount:ai-sdlc-system:other')
        with self.assertRaisesRegex(ValueError, 'is in none of the administrator groups'):
            tekton.require_admin_identity(cluster, ['kubectl'], ['ai-sdlc-admins'], admin_users=[INSTALLER_USER],
                                          sleep=cluster.sleep, clock=cluster.clock)

    def test_a_listed_group_the_review_does_not_show_yet_is_retried_until_consecutive_reviews_show_it(self):
        # #1195: up just created the Group; the API server's group cache
        # reports it a few reviews later.
        cluster = self.LaggingCluster([False, False, False, True])
        self.assertEqual(self.require(cluster), {'username': 'alice', 'administratorGroups': ['ai-sdlc-admins']})
        self.assertEqual(cluster.reviews, 3 + tekton.ADMIN_IDENTITY_CONFIRMATIONS)
        self.assertTrue(all(s == tekton.ADMIN_IDENTITY_POLL_SECONDS for s in cluster.sleeps))
        # One instance refreshed, another still stale: a single review that
        # shows the Group is not enough.
        cluster = self.LaggingCluster([False, True, False, True, True, False, True])
        self.require(cluster)
        self.assertEqual(cluster.reviews, 7 + tekton.ADMIN_IDENTITY_CONFIRMATIONS - 1)
        # Already shown: accepted at once, as before.
        cluster = self.LaggingCluster([True])
        self.require(cluster)
        self.assertEqual((cluster.reviews, cluster.sleeps), (1, []))

    def test_a_group_that_never_shows_is_refused_within_the_bounded_window(self):
        # #1245: no review ever showed the Group, so the cluster does not
        # resolve Group objects (external OIDC); the refusal is early, as
        # openshift up's unseen bound.
        cluster = self.LaggingCluster([False])
        with self.assertRaisesRegex(ValueError, r'"alice" is in none of the administrator groups.*Nothing was changed\. '
                                                r'Group ai-sdlc-admins lists "alice", but 3 consecutive reviews did not '
                                                r'show it within %d s.*external OIDC' % tekton.ADMIN_IDENTITY_UNSEEN_SECONDS):
            self.require(cluster)
        self.assertLessEqual(sum(cluster.sleeps), tekton.ADMIN_IDENTITY_UNSEEN_SECONDS)
        self.assertGreater(cluster.reviews, 2)
        # A review that did show the Group keeps the full window: the
        # cluster resolves Group objects, one instance may still be stale.
        cluster = self.LaggingCluster([False, True] * 100)
        with self.assertRaisesRegex(ValueError, 'did not show it within %d s' % tekton.ADMIN_IDENTITY_RETRY_SECONDS):
            self.require(cluster)
        self.assertLessEqual(sum(cluster.sleeps), tekton.ADMIN_IDENTITY_RETRY_SECONDS)

    def test_without_a_selected_group_listing_the_user_the_refusal_is_immediate(self):
        for groups, selected in (({}, ('ai-sdlc-admins',)), ({'ai-sdlc-admins': ['someone']}, ('ai-sdlc-admins',)),
                                 ({'ai-sdlc-admins': ['alice']}, ())):
            with self.subTest(groups=groups, selected=selected):
                cluster = self.LaggingCluster([False, True], groups=groups)
                with self.assertRaisesRegex(ValueError, 'is in none of the administrator groups') as caught:
                    self.require(cluster, selected)
                self.assertNotIn('consecutive reviews', str(caught.exception))
                self.assertEqual((cluster.reviews, cluster.sleeps), (1, []))

    def test_installer_local_waits_for_a_listed_group_before_its_preflights(self):
        cluster = self.LaggingCluster([False, False, True])
        with patch.object(tekton.time, 'sleep', cluster.sleep), patch.object(tekton.time, 'monotonic', cluster.clock):
            error, commands, order = self.local(['--admin-group', 'ai-sdlc-admins'], whoami=cluster)
        self.assertIn('tekton-pipelines-webhook', str(error), 'the identity preflight passes once the reviews show the Group')
        self.assertEqual(cluster.reviews, 2 + tekton.ADMIN_IDENTITY_CONFIRMATIONS)
        self.assert_unchanged(commands)

    def test_a_missing_runtime_class_or_node_stops_before_the_configuration_patch(self):
        error, commands, order = self.local(['--configure-openshift-pipelines'],
                                            ci=ValueError('Tekton CI build-test pods require RuntimeClass ai-sdlc-offline'))
        self.assertIn('RuntimeClass ai-sdlc-offline', str(error))
        self.assertEqual(order, ['openshift'])
        self.assert_unchanged(commands)

    def test_an_unowned_intake_namespace_stops_before_any_change(self):
        # The documented order is installer first, then the operator's Secrets
        # in the namespace it created; a namespace created by hand is refused
        # before the chart, Tekton or the TektonConfig are touched.
        namespace = json.dumps({'metadata': {'name': 'ai-sdlc-vuln-intake', 'annotations': {}}})
        error, commands, order = self.local(['--configure-openshift-pipelines', '--vulnerability-intake',
                                             '--vulnerability-intake-login', 'intake-bot'],
                                            run_outputs={'get namespace ai-sdlc-vuln-intake': namespace})
        self.assertIn('was not created by this installation', str(error))
        self.assertEqual(order, [])
        self.assert_unchanged(commands)


    def test_an_internal_delivery_registry_that_redirects_stops_before_any_change(self):
        import delivery_registry
        with tempfile.TemporaryDirectory() as directory:
            manifest = json.loads((install.ROOT / 'examples/quarkus-super-heroes-rest-villains.project.json').read_text())
            prefix = 'image-registry.openshift-image-registry.svc:5000/ai-sdlc-production'
            manifest['delivery'] = dict(manifest['delivery'], registry=prefix, baseImage=prefix + '/base@sha256:' + 'f' * 64)
            path = Path(directory) / 'manifest.json'
            path.write_text(json.dumps(manifest))
            pin = Path(directory) / 'delivery-images.json'
            pin.write_text(json.dumps({'version': 'ai-sdlc.delivery-images/v1',
                                       'revision': install.image_lock(install.LOCAL / 'images.lock.json')['image']['tag'],
                                       'digest': 'sha256:' + 'd' * 64}))
            with patch.object(install.project_install, 'compile_installation'), \
                 patch.object(install, 'identity_material', return_value={'policy': {}}), \
                 patch.object(delivery_registry, 'internal_preflight',
                              side_effect=ValueError('The integrated registry uses s3 storage with redirects on')) as checked:
                error, commands, order = self.local(
                    ['--profile', 'verification', '--independent-review', '--publication', '--merge', '--github-auth', 'gh-cli',
                     '--project-manifest', str(path), '--delivery', '--delivery-registry', 'internal',
                     '--delivery-images', str(pin)])
        self.assertIn('redirects on', str(error))
        checked.assert_called_once()
        self.assertEqual(order, ['openshift', 'ci'], 'checked after the catalog preflight, before the TektonConfig and any change')
        self.assert_unchanged(commands)


if __name__ == '__main__':
    unittest.main()
