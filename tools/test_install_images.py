import copy
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import time
from unittest.mock import patch
import unittest
import zipfile

import install_images as images

SHA = 'a' * 40
RUN = 123


def run():
    return {'id': RUN, 'head_sha': SHA, 'head_branch': 'main', 'event': 'push',
            'status': 'completed', 'conclusion': 'success', 'path': '.github/workflows/containers.yml',
            'repository': {'full_name': images.REPOSITORY}, 'head_repository': {'full_name': images.REPOSITORY}}


def archive(component, *, changes=None, filename=None, extra=False, raw=None):
    identity = {'component': component, 'digest': 'sha256:' + 'b' * 64, 'repository': images.REGISTRY,
                'revision': SHA, 'platform': 'linux/amd64'}
    identity.update(changes or {})
    stream = io.BytesIO()
    with zipfile.ZipFile(stream, 'w', compression=zipfile.ZIP_DEFLATED) as z:
        z.writestr(filename or component + '.json', raw or json.dumps(identity))
        if extra:
            z.writestr('unexpected.json', '{}')
    data = stream.getvalue()
    metadata = {'id': list(sorted(images.ARTIFACT_COMPONENTS)).index(component) + 1,
                'name': 'image-' + component, 'digest': 'sha256:' + hashlib.sha256(data).hexdigest(),
                'size_in_bytes': len(data), 'expired': False, 'workflow_run': {'id': RUN, 'head_sha': SHA}}
    return data, metadata


class ImageResolutionTests(unittest.TestCase):
    def test_browser_publication_is_opt_in_and_preserves_original_twelve(self):
        catalog={'total_count':13,'artifacts':[archive(c)[1] for c in sorted(images.ARTIFACT_COMPONENTS)]}
        for index, component in enumerate(('artifact-builder','build-controller'),100):
            catalog['artifacts'].append(dict(archive('worker')[1],id=index,name='supply-chain-image-'+component))
        catalog['artifacts'].append(dict(archive('worker')[1],id=102,name='release-image-deployer'))
        catalog['artifacts'].append(dict(archive('worker')[1],id=103,name='browser-image-browser-verifier'))
        original=images.select_artifacts(catalog,RUN,SHA,True,True)
        self.assertEqual(set(original),images.ARTIFACT_COMPONENTS|{'artifact-builder','build-controller','deployer'})
        selected=images.select_artifacts(catalog,RUN,SHA,True,True,True)
        self.assertEqual(set(selected),set(original)|{'browser-verifier'})
        self.assertEqual({key:selected[key] for key in original},original)
        with self.assertRaises(ValueError):images.select_artifacts(catalog,RUN,SHA,True,False,True)
        for fault in ('missing','class','expired','revision','duplicate'):
            value=copy.deepcopy(catalog)
            if fault=='missing':value['artifacts'].pop();value['total_count']-=1
            elif fault=='class':value['artifacts'][-1]['name']='image-browser-verifier'
            elif fault=='expired':value['artifacts'][-1]['expired']=True
            elif fault=='revision':value['artifacts'][-1]['workflow_run']['head_sha']='f'*40
            else:value['artifacts'].append(dict(value['artifacts'][-1],id=104));value['total_count']+=1
            with self.subTest(fault=fault),self.assertRaises(ValueError):images.select_artifacts(value,RUN,SHA,True,True,True)

    def test_console_image_class_never_enters_an_installer_lock(self):
        # The optional read-only flow console publishes its own artifact class,
        # which no installer selection admits: every existing lock is unchanged.
        catalog={'total_count':len(images.ARTIFACT_COMPONENTS),'artifacts':[archive(c)[1] for c in sorted(images.ARTIFACT_COMPONENTS)]}
        for index, component in enumerate(('artifact-builder','build-controller'),100):
            catalog['artifacts'].append(dict(archive('worker')[1],id=index,name='supply-chain-image-'+component))
        catalog['artifacts'].append(dict(archive('worker')[1],id=102,name='release-image-deployer'))
        catalog['artifacts'].append(dict(archive('worker')[1],id=103,name='browser-image-browser-verifier'))
        catalog['total_count']=len(catalog['artifacts'])
        before={flags:images.select_artifacts(catalog,RUN,SHA,*flags) for flags in ((),(True,),(True,True),(True,True,True))}
        catalog['artifacts'].append(dict(archive('worker')[1],id=104,name='console-image-flow-console'))
        catalog['total_count']+=1
        for flags, selected in before.items():
            with self.subTest(flags=flags):
                self.assertEqual(images.select_artifacts(catalog,RUN,SHA,*flags),selected)
                self.assertNotIn('flow-console',selected)
        workflow=(Path(__file__).resolve().parents[1]/'.github/workflows/containers.yml').read_text()
        self.assertEqual(workflow.count("matrix.component == 'flow-console' && 'console-image'"),2)

    def test_console_image_is_selected_only_on_request_and_verified_with_the_others(self):
        responses = {'actions/runs/123': json.dumps(run()).encode()}
        catalog = {'total_count': 0, 'artifacts': []}
        for component in sorted(images.ARTIFACT_COMPONENTS):
            data, metadata = archive(component)
            catalog['artifacts'].append(metadata)
            responses['actions/artifacts/' + str(metadata['id']) + '/zip'] = data
        data, metadata = archive('worker', changes={'component': 'flow-console'}, filename='flow-console.json')
        metadata = dict(metadata, id=200, name='console-image-flow-console')
        catalog['artifacts'].append(metadata)
        responses['actions/artifacts/200/zip'] = data
        catalog['total_count'] = len(catalog['artifacts'])
        responses['actions/runs/123/artifacts?per_page=100'] = json.dumps(catalog).encode()
        class API:
            def get(self, path):
                return responses[path]
        default_lock, default_evidence = images.resolve(API(), RUN, SHA, verify=False)
        self.assertNotIn('flow-console', default_evidence['images'])
        verifier = FakeVerifier()
        lock, evidence = images.resolve(API(), RUN, SHA, include_console=True,
                                        verify=lambda ids: images.verify_publication(verifier, ids, SHA))
        # The installer image lock is identical; the console digest is evidence only.
        self.assertEqual(lock, default_lock)
        self.assertEqual(evidence['images']['flow-console']['digest'], DIGEST_B)
        self.assertIn(('flow-console', DIGEST_B, SHA), verifier.calls)
        self.assertEqual(evidence['signatures']['images']['flow-console'], 'verified')
        # A console signature failure fails the whole resolution.
        with self.assertRaises(images.ImageSignatureRejected):
            images.resolve(API(), RUN, SHA, include_console=True,
                           verify=lambda ids: images.verify_publication(FakeVerifier({'flow-console': images.ImageSignatureRejected}), ids, SHA))
        # Requested but absent, or published under another class, is refused.
        missing = dict(catalog, artifacts=catalog['artifacts'][:-1], total_count=catalog['total_count'] - 1)
        with self.assertRaises(ValueError):
            images.select_artifacts(missing, RUN, SHA, include_console=True)
        wrong = json.loads(json.dumps(catalog))
        wrong['artifacts'][-1]['name'] = 'console-image-worker'
        with self.assertRaises(ValueError):
            images.select_artifacts(wrong, RUN, SHA, include_console=True)

    def test_delivery_image_is_its_own_class_selected_only_on_request(self):
        # The optional delivery controller publishes delivery-image-*: never
        # in a default lock, selected and signature-verified only on request.
        responses = {'actions/runs/123': json.dumps(run()).encode()}
        catalog = {'total_count': 0, 'artifacts': []}
        for component in sorted(images.ARTIFACT_COMPONENTS):
            data, metadata = archive(component)
            catalog['artifacts'].append(metadata)
            responses['actions/artifacts/' + str(metadata['id']) + '/zip'] = data
        data, metadata = archive('worker', changes={'component': 'delivery-controller'}, filename='delivery-controller.json')
        catalog['artifacts'].append(dict(metadata, id=201, name='delivery-image-delivery-controller'))
        responses['actions/artifacts/201/zip'] = data
        catalog['total_count'] = len(catalog['artifacts'])
        responses['actions/runs/123/artifacts?per_page=100'] = json.dumps(catalog).encode()
        class API:
            def get(self, path):
                return responses[path]
        default_lock, default_evidence = images.resolve(API(), RUN, SHA, verify=False)
        self.assertNotIn('delivery-controller', default_evidence['images'])
        verifier = FakeVerifier()
        lock, evidence = images.resolve(API(), RUN, SHA, include_delivery=True,
                                        verify=lambda ids: images.verify_publication(verifier, ids, SHA))
        self.assertEqual(lock, default_lock)
        self.assertEqual(evidence['images']['delivery-controller']['digest'], DIGEST_B)
        self.assertIn(('delivery-controller', DIGEST_B, SHA), verifier.calls)
        with self.assertRaises(images.ImageSignatureRejected):
            images.resolve(API(), RUN, SHA, include_delivery=True,
                           verify=lambda ids: images.verify_publication(FakeVerifier({'delivery-controller': images.ImageSignatureRejected}), ids, SHA))
        missing = dict(catalog, artifacts=catalog['artifacts'][:-1], total_count=catalog['total_count'] - 1)
        with self.assertRaises(ValueError):
            images.select_artifacts(missing, RUN, SHA, include_delivery=True)
        wrong = json.loads(json.dumps(catalog))
        wrong['artifacts'][-1]['name'] = 'delivery-image-worker'
        with self.assertRaises(ValueError):
            images.select_artifacts(wrong, RUN, SHA, include_delivery=True)
        # Published under the console class, it is refused.
        console = json.loads(json.dumps(catalog))
        console['artifacts'][-1]['name'] = 'console-image-delivery-controller'
        with self.assertRaises(ValueError):
            images.select_artifacts(console, RUN, SHA, include_console=True)
        workflow = (Path(__file__).resolve().parents[1] / '.github/workflows/containers.yml').read_text()
        self.assertEqual(workflow.count("matrix.component == 'delivery-controller' && 'delivery-image'"), 2)

    def test_toolchain_image_is_its_own_class_selected_only_on_request(self):
        # Toolchain images (verification.image candidates) publish
        # toolchain-image-*: never in a default lock or another class,
        # selected and signature-verified only with include_toolchain.
        responses = {'actions/runs/123': json.dumps(run()).encode()}
        catalog = {'total_count': 0, 'artifacts': []}
        for component in sorted(images.ARTIFACT_COMPONENTS):
            data, metadata = archive(component)
            catalog['artifacts'].append(metadata)
            responses['actions/artifacts/' + str(metadata['id']) + '/zip'] = data
        data, metadata = archive('worker', changes={'component': 'playwright-java'}, filename='playwright-java.json')
        catalog['artifacts'].append(dict(metadata, id=202, name='toolchain-image-playwright-java'))
        responses['actions/artifacts/202/zip'] = data
        catalog['total_count'] = len(catalog['artifacts'])
        responses['actions/runs/123/artifacts?per_page=100'] = json.dumps(catalog).encode()
        class API:
            def get(self, path):
                return responses[path]
        default_lock, default_evidence = images.resolve(API(), RUN, SHA, verify=False)
        self.assertNotIn('playwright-java', default_evidence['images'])
        self.assertEqual(set(images.select_artifacts(catalog, RUN, SHA)), images.ARTIFACT_COMPONENTS)
        verifier = FakeVerifier()
        lock, evidence = images.resolve(API(), RUN, SHA, include_toolchain=True,
                                        verify=lambda ids: images.verify_publication(verifier, ids, SHA))
        self.assertEqual(lock, default_lock)
        self.assertEqual(evidence['images']['playwright-java']['digest'], DIGEST_B)
        self.assertIn(('playwright-java', DIGEST_B, SHA), verifier.calls)
        with self.assertRaises(images.ImageSignatureRejected):
            images.resolve(API(), RUN, SHA, include_toolchain=True,
                           verify=lambda ids: images.verify_publication(FakeVerifier({'playwright-java': images.ImageSignatureRejected}), ids, SHA))
        missing = dict(catalog, artifacts=catalog['artifacts'][:-1], total_count=catalog['total_count'] - 1)
        with self.assertRaises(ValueError):
            images.select_artifacts(missing, RUN, SHA, include_toolchain=True)
        for name in ('toolchain-image-worker', 'image-playwright-java', 'console-image-playwright-java'):
            wrong = json.loads(json.dumps(catalog))
            wrong['artifacts'][-1]['name'] = name
            with self.subTest(name=name), self.assertRaises(ValueError):
                images.select_artifacts(wrong, RUN, SHA, include_toolchain=True, include_console=True)
        workflow = (Path(__file__).resolve().parents[1] / '.github/workflows/containers.yml').read_text()
        self.assertEqual(workflow.count("matrix.component == 'playwright-java' && 'toolchain-image'"), 2)

    def test_cli_writes_the_toolchain_pin_beside_an_unchanged_lock(self):
        names = images.ARTIFACT_COMPONENTS | images.TOOLCHAIN_COMPONENTS
        identities = {name: {'component': name, 'digest': 'sha256:' + ('c' if name == 'playwright-java' else 'b') * 64,
                             'repository': images.REGISTRY, 'revision': SHA, 'platform': 'linux/amd64'}
                      for name in names}
        lock = {'image': {'repository': images.REGISTRY, 'tag': SHA},
                'components': {key: {'digest': identities[name]['digest']} for key, name in images.COMPONENTS.items()},
                'migrator': {'digest': identities['migrator']['digest']}}
        evidence = {'revision': SHA, 'repository': images.REPOSITORY, 'images': identities}
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / 'publication'
            with patch.object(images, 'resolve', return_value=(lock, evidence)) as resolve, \
                    patch.object(images, 'pinned_cosign', return_value='cosign'):
                self.assertEqual(images.main(['--include-toolchain', '--run', str(RUN), '--revision', SHA, '--output', str(output)]), 0)
            self.assertTrue(resolve.call_args.kwargs['include_toolchain'])
            self.assertEqual(json.loads((output / 'toolchain-images.json').read_text()),
                             {'version': 'ai-sdlc.toolchain-images/v1', 'revision': SHA,
                              'images': {'playwright-java': images.REGISTRY + '@sha256:' + 'c' * 64}})
            self.assertEqual(json.loads((output / 'images.lock.json').read_text()), lock)
            self.assertNotIn('sha256:' + 'c' * 64, (output / 'images.lock.json').read_text())

    def test_rejects_unreviewed_or_failed_run_before_artifacts(self):
        cases = [{'event': 'pull_request'}, {'head_branch': 'build/unreviewed'}, {'head_sha': 'c' * 40},
                 {'conclusion': 'failure'}, {'status': 'in_progress'}, {'path': '.github/workflows/other.yml'},
                 {'head_repository': {'full_name': 'other/ai-sdlc'}}, {'repository': None}]
        for changes in cases:
            with self.subTest(changes=changes):
                value = run()
                value.update(changes)
                with self.assertRaises(ValueError):
                    images.validate_run(value, RUN, SHA)

    def test_requires_complete_unique_current_artifact_set(self):
        catalog = {'total_count': 9, 'artifacts': [archive(c)[1] for c in sorted(images.ARTIFACT_COMPONENTS)]}
        self.assertEqual(len(images.select_artifacts(catalog, RUN, SHA)), 9)
        cases = [lambda j: j['artifacts'].pop(),
                 lambda j: j['artifacts'].__setitem__(0, j['artifacts'][1]),
                 lambda j: j['artifacts'][0].update(expired=True),
                 lambda j: j['artifacts'][0].update(workflow_run={'id': RUN + 1, 'head_sha': SHA}),
                 lambda j: j['artifacts'][0].update(digest=''),
                 lambda j: j['artifacts'][0].update(size_in_bytes=65537)]
        for mutation in cases:
            value = copy.deepcopy(catalog)
            mutation(value)
            with self.assertRaises(ValueError):
                images.select_artifacts(value, RUN, SHA)

    def test_build_images_require_complete_matching_supplemental_artifact_class(self):
        catalog={'total_count':11,'artifacts':[archive(c)[1] for c in sorted(images.ARTIFACT_COMPONENTS)]}
        for index,component in enumerate(('artifact-builder','build-controller'),100):
            metadata=dict(archive('worker')[1],id=index,name='supply-chain-image-'+component)
            catalog['artifacts'].append(metadata)
        selected=images.select_artifacts(catalog,RUN,SHA,include_build=True)
        self.assertEqual(set(selected),images.ARTIFACT_COMPONENTS|{'artifact-builder','build-controller'})
        self.assertEqual(len(images.select_artifacts(catalog,RUN,SHA)),9)
        for fault in ('missing','class','revision'):
            changed=copy.deepcopy(catalog)
            if fault=='missing':changed['artifacts'].pop();changed['total_count']-=1
            elif fault=='class':changed['artifacts'][-1]['name']='image-build-controller'
            else:changed['artifacts'][-1]['workflow_run']['head_sha']='f'*40
            with self.assertRaises(ValueError):images.select_artifacts(changed,RUN,SHA,include_build=True)

    def test_release_images_are_explicit_complete_and_do_not_change_old_catalogs(self):
        catalog={'total_count':12,'artifacts':[archive(c)[1] for c in sorted(images.ARTIFACT_COMPONENTS)]}
        for index,component in enumerate(('artifact-builder','build-controller'),100):
            catalog['artifacts'].append(dict(archive('worker')[1],id=index,name='supply-chain-image-'+component))
        catalog['artifacts'].append(dict(archive('worker')[1],id=102,name='release-image-deployer'))
        self.assertEqual(set(images.select_artifacts(catalog,RUN,SHA,True,True)),images.ARTIFACT_COMPONENTS|{'artifact-builder','build-controller','deployer'})
        self.assertEqual(len(images.select_artifacts(catalog,RUN,SHA,True)),11)
        self.assertEqual(len(images.select_artifacts(catalog,RUN,SHA)),9)
        with self.assertRaises(ValueError):images.select_artifacts(catalog,RUN,SHA,False,True)
        for fault in ('missing','class','expired','revision'):
            value=copy.deepcopy(catalog)
            if fault=='missing':value['artifacts'].pop();value['total_count']-=1
            elif fault=='class':value['artifacts'][-1]['name']='image-deployer'
            elif fault=='expired':value['artifacts'][-1]['expired']=True
            else:value['artifacts'][-1]['workflow_run']['head_sha']='f'*40
            with self.assertRaises(ValueError):images.select_artifacts(value,RUN,SHA,True,True)

    def test_rejects_tampering_wrong_source_and_archive_paths(self):
        cases = [{'changes': {'revision': 'c' * 40}}, {'changes': {'repository': 'other/image'}},
                 {'changes': {'platform': 'linux/arm64'}}, {'changes': {'digest': 'mutable:tag'}},
                 {'filename': '../worker.json'}, {'extra': True},
                 {'raw': '{"component":"worker","component":"worker"}'}, {'raw': 'x' * 4097}]
        for options in cases:
            with self.subTest(options=options):
                data, metadata = archive('worker', **options)
                with self.assertRaises(ValueError):
                    images.image_identity(data, metadata, 'worker', SHA)
        data, metadata = archive('worker')
        with self.assertRaises(ValueError):
            images.image_identity(data + b'x', metadata, 'worker', SHA)

    def test_real_child_output_and_time_are_bounded(self):
        with tempfile.TemporaryDirectory() as directory:
            executable = Path(directory) / 'gh'
            executable.write_text('#!/usr/bin/env python3\nimport os\nos.write(1, b"x" * (2 * 1024 * 1024))\n')
            executable.chmod(0o700)
            with patch.dict(os.environ, {'PATH': directory + os.pathsep + os.environ['PATH']}):
                with self.assertRaises(ValueError):
                    images.GitHub().get('fixture')
                executable.write_text('#!/usr/bin/env python3\nimport time\ntime.sleep(5)\n')
                api = images.GitHub()
                api.deadline = time.monotonic() + 0.1
                started = time.monotonic()
                with self.assertRaises(subprocess.TimeoutExpired):
                    api.get('fixture')
                self.assertLess(time.monotonic() - started, 2)

    def test_cli_output_is_consumable_by_execution_installer(self):
        import candidate_install
        identities = {name: {'component': name, 'digest': 'sha256:'+'b'*64,
                            'repository': images.REGISTRY, 'revision': SHA,
                            'platform': 'linux/amd64'}
                      for name in images.ARTIFACT_COMPONENTS | {'artifact-builder','build-controller','deployer'}}
        lock = {'image': {'repository': images.REGISTRY, 'tag': SHA},
                'components': {key: {'digest': identities[name]['digest']} for key,name in images.COMPONENTS.items()},
                'migrator': {'digest': identities['migrator']['digest']}}
        evidence = {'revision': SHA, 'repository': images.REPOSITORY, 'images': identities}
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory)/'publication'
            with patch.object(images, 'resolve', return_value=(lock,evidence)), patch.object(images, 'pinned_cosign', return_value='cosign'):
                self.assertEqual(images.main(['--include-build','--include-release','--run',str(RUN),'--revision',SHA,'--output',str(output)]),0)
            self.assertEqual(json.loads((output/'release-images.json').read_text()),{'version':'ai-sdlc.release-images/v1','revision':SHA,'deployerDigest':identities['deployer']['digest']})
            self.assertEqual((output/'evidence.json').read_bytes(),(output/'images.evidence.json').read_bytes())
            actual = candidate_install.desired_values(Path(__file__).resolve().parents[1],output/'images.lock.json',lock,
                                                     verification=True,review=True,publication=True,merge=True)
            self.assertTrue(actual['merge']['enabled'])
            self.assertEqual(actual['verifier']['digest'],identities['verifier']['digest'])
            self.assertEqual(json.loads((output/'build-images.json').read_text())['controllerDigest'],identities['build-controller']['digest'])

    def test_resolves_exact_publication_into_installer_shape(self):
        responses = {'actions/runs/123': json.dumps(run()).encode()}
        catalog = {'total_count': 9, 'artifacts': []}
        for component in sorted(images.ARTIFACT_COMPONENTS):
            data, metadata = archive(component)
            catalog['artifacts'].append(metadata)
            responses['actions/artifacts/' + str(metadata['id']) + '/zip'] = data
        responses['actions/runs/123/artifacts?per_page=100'] = json.dumps(catalog).encode()
        class API:
            def get(self, path):
                return responses[path]
        lock, evidence = images.resolve(API(), RUN, SHA, verify=False)
        self.assertEqual(set(lock), {'image', 'components', 'migrator'})
        self.assertEqual(set(lock['components']), set(images.COMPONENTS))
        self.assertEqual(lock['image']['tag'], SHA)
        self.assertEqual(set(evidence['images']), images.ARTIFACT_COMPONENTS)
        self.assertIn('separate validation', evidence['scope'])



DIGEST_B = 'sha256:' + 'b' * 64


def identities(*components):
    return {name: {'component': name, 'digest': DIGEST_B, 'repository': images.REGISTRY,
                   'revision': SHA, 'platform': 'linux/amd64'} for name in components}


def git_responses(revision, sentinel=True):
    """GitHub git-object responses for a commit with or without the cutover sentinel."""
    root, github, blob = 'c' * 40, 'd' * 40, 'e' * 40
    entries = [{'path': 'workflows', 'mode': '040000', 'type': 'tree', 'sha': 'f' * 40}]
    if sentinel:
        entries.append({'path': images.CUTOVER_FILE, 'mode': '100644', 'type': 'blob', 'sha': blob})
    return {'git/commits/' + revision: json.dumps({'sha': revision, 'tree': {'sha': root}}).encode(),
            'git/trees/' + root: json.dumps({'sha': root, 'truncated': False, 'tree': [
                {'path': '.github', 'mode': '040000', 'type': 'tree', 'sha': github},
                {'path': 'README.md', 'mode': '100644', 'type': 'blob', 'sha': blob}]}).encode(),
            'git/trees/' + github: json.dumps({'sha': github, 'truncated': False, 'tree': entries}).encode()}


class Responses:
    def __init__(self, responses):
        self.responses = responses
        self.requested = []

    def get(self, path):
        self.requested.append(path)
        return self.responses[path]


class FakeVerifier:
    def __init__(self, outcomes=None):
        self.outcomes = outcomes or {}
        self.calls = []

    def verify(self, component, digest, revision):
        self.calls.append((component, digest, revision))
        outcome = self.outcomes.get(component)
        if outcome is not None:
            raise outcome(component)


def completed(code):
    def fake_run(command, stdout, stderr, **kwargs):
        return subprocess.CompletedProcess(command, code)
    return fake_run


class SignatureVerificationTests(unittest.TestCase):
    def test_command_binds_identity_issuer_trigger_revision_and_digest(self):
        command = images.verify_command('/cache/cosign-3.1.6', DIGEST_B, SHA)
        self.assertEqual(command[:2], ['/cache/cosign-3.1.6', 'verify'])
        options = dict(zip(command[2:-1:2], command[3:-1:2]))
        self.assertEqual(options, {
            '--certificate-identity': 'https://github.com/os-santiago/ai-sdlc/.github/workflows/containers.yml@refs/heads/main',
            '--certificate-oidc-issuer': 'https://token.actions.githubusercontent.com',
            '--certificate-github-workflow-repository': 'os-santiago/ai-sdlc',
            '--certificate-github-workflow-ref': 'refs/heads/main',
            '--certificate-github-workflow-trigger': 'push',
            '--certificate-github-workflow-sha': SHA})
        self.assertEqual(command[-1], 'quay.io/os-santiago/ai-sdlc@' + DIGEST_B)
        self.assertNotIn('--certificate-identity-regexp', command)
        self.assertFalse(any(arg.startswith('--insecure') or arg.startswith('--allow') for arg in command))
        for digest, revision in (('latest', SHA), ('sha256:' + 'B' * 64, SHA), (DIGEST_B, 'main'), (DIGEST_B, SHA[:12])):
            with self.subTest(digest=digest, revision=revision), self.assertRaises(ValueError):
                images.verify_command('cosign', digest, revision)

    def test_cosign_outcomes_map_to_named_fail_closed_errors(self):
        verifier = images.Cosign('cosign', sleep=lambda seconds: None)
        with patch.object(images.subprocess, 'run', side_effect=completed(0)) as child:
            verifier.verify('worker', DIGEST_B, SHA)
        self.assertEqual(child.call_args.args[0], images.verify_command('cosign', DIGEST_B, SHA))
        self.assertIs(child.call_args.kwargs['stdin'], subprocess.DEVNULL)
        self.assertLessEqual(child.call_args.kwargs['timeout'], images.VERIFY_SECONDS)

        def failing(message):
            def fake_run(command, stdout, stderr, **kwargs):
                stderr.write(message)
                return subprocess.CompletedProcess(command, 10)
            return fake_run
        cases = [(b'Error: no signatures found\n', images.ImageUnsigned),
                 (b'Error: no matching signatures: certificate identity mismatch\n', images.ImageSignatureRejected),
                 (b'Error: GET https://quay.io/v2/: connection refused\n', images.ImageVerificationUnavailable),
                 (b'', images.ImageSignatureRejected)]
        for message, error in cases:
            with self.subTest(message=message), patch.object(images.subprocess, 'run', side_effect=failing(message)):
                with self.assertRaises(error) as raised:
                    verifier.verify('worker', DIGEST_B, SHA)
                self.assertEqual(raised.exception.component, 'worker')
        with patch.object(images.subprocess, 'run', side_effect=subprocess.TimeoutExpired('cosign', 1)):
            with self.assertRaises(images.ImageVerificationTimeout):
                verifier.verify('worker', DIGEST_B, SHA)
        verifier.deadline = time.monotonic() - 1
        with patch.object(images.subprocess, 'run') as child, self.assertRaises(images.ImageVerificationTimeout):
            verifier.verify('worker', DIGEST_B, SHA)
        child.assert_not_called()

    def test_a_transient_lookup_failure_is_verified_again(self):
        # A resolver failure made the first up of a deployment refuse with
        # ImageSignatureRejected; the next run verified every image (#1271).
        slept, calls = [], []

        def flaky(command, stdout, stderr, **kwargs):
            calls.append(command)
            if len(calls) < 3:
                stderr.write(b'Error: Get "https://rekor.sigstore.dev/api/v1/log": dial tcp: lookup rekor.sigstore.dev '
                             b'on 127.0.0.53:53: server misbehaving\n')
                return subprocess.CompletedProcess(command, 1)
            return subprocess.CompletedProcess(command, 0)

        verifier = images.Cosign('cosign', sleep=slept.append)
        with patch.object(images.subprocess, 'run', side_effect=flaky):
            verifier.verify('worker', DIGEST_B, SHA)
        self.assertEqual((len(calls), slept), (3, [2, 5]))

    def test_a_lasting_transient_failure_and_a_mismatch_fail_closed(self):
        def failing(message, calls):
            def fake_run(command, stdout, stderr, **kwargs):
                calls.append(command)
                stderr.write(message)
                return subprocess.CompletedProcess(command, 1)
            return fake_run

        slept, calls = [], []
        with patch.object(images.subprocess, 'run', side_effect=failing(b'dial tcp: i/o timeout\n', calls)), \
                self.assertRaises(images.ImageVerificationUnavailable) as raised:
            images.Cosign('cosign', sleep=slept.append).verify('worker', DIGEST_B, SHA)
        self.assertIsInstance(raised.exception, images.ImageSignatureRejected)  # still a rejection
        self.assertEqual((len(calls), slept), (len(images.VERIFY_BACKOFF_SECONDS) + 1, list(images.VERIFY_BACKOFF_SECONDS)))
        # A real mismatch is never retried, even when a network phrase appears beside it.
        slept, calls = [], []
        mixed = (b'Error: fetching bundle: unexpected EOF\n'
                 b'Error: no matching signatures: none of the expected identities matched\n')
        with patch.object(images.subprocess, 'run', side_effect=failing(mixed, calls)), \
                self.assertRaises(images.ImageSignatureRejected) as raised:
            images.Cosign('cosign', sleep=slept.append).verify('worker', DIGEST_B, SHA)
        self.assertNotIsInstance(raised.exception, images.ImageVerificationUnavailable)
        self.assertEqual((len(calls), slept), (1, []))
        # No retry once the deadline cannot hold the backoff and a useful attempt.
        slept, calls = [], []
        verifier = images.Cosign('cosign', sleep=slept.append)
        verifier.deadline = time.monotonic() + 2 + images.VERIFY_MIN_ATTEMPT_SECONDS - 1
        with patch.object(images.subprocess, 'run', side_effect=failing(b'no such host\n', calls)), \
                self.assertRaises(images.ImageVerificationUnavailable):
            verifier.verify('worker', DIGEST_B, SHA)
        self.assertEqual((len(calls), slept), (1, []))

    def test_a_download_failure_behind_the_mismatch_prefix_is_retried(self):
        # cosign reports a failed signature layer download under its
        # "no matching signatures:" prefix; that is a network failure.
        calls = []

        def flaky(command, stdout, stderr, **kwargs):
            calls.append(command)
            if len(calls) == 1:
                stderr.write(b'Error: no matching signatures: fetching signatures: Get "https://quay.io/v2/x/blobs/'
                             b'sha256:ab": read tcp 10.0.0.2:5000->1.2.3.4:443: read: connection reset by peer\n')
                return subprocess.CompletedProcess(command, 1)
            return subprocess.CompletedProcess(command, 0)

        with patch.object(images.subprocess, 'run', side_effect=flaky):
            images.Cosign('cosign', sleep=lambda seconds: None).verify('worker', DIGEST_B, SHA)
        self.assertEqual(len(calls), 2)

    def test_cosign_3_mismatch_causes_are_never_retried(self):
        for cause in (b'no matching CertificateIdentity found, last error: expected SAN value "x", got "y"',
                      b'expected issuer value "https://token.actions.githubusercontent.com", got "z"',
                      b'failed to verify signature', b'x509: certificate signed by unknown authority'):
            calls = []

            def failing(command, stdout, stderr, **kwargs):
                calls.append(command)
                stderr.write(b'Error: ' + cause + b' (after: read: connection reset by peer)\n')
                return subprocess.CompletedProcess(command, 1)

            with self.subTest(cause=cause), patch.object(images.subprocess, 'run', side_effect=failing), \
                    self.assertRaises(images.ImageSignatureRejected) as raised:
                images.Cosign('cosign', sleep=lambda seconds: None).verify('worker', DIGEST_B, SHA)
            self.assertNotIsInstance(raised.exception, images.ImageVerificationUnavailable)
            self.assertEqual(len(calls), 1)

    def test_one_image_with_its_retries_stays_within_its_bound(self):
        clock = [1000.0]
        timeouts = []

        def slow_failure(command, stdout, stderr, timeout, **kwargs):
            timeouts.append(timeout)
            clock[0] += 85  # each attempt fails after 85 s
            stderr.write(b'dial tcp: i/o timeout\n')
            return subprocess.CompletedProcess(command, 1)

        def sleep(seconds):
            clock[0] += seconds

        with patch.object(images.time, 'monotonic', lambda: clock[0]):
            verifier = images.Cosign('cosign', sleep=sleep)
            with patch.object(images.subprocess, 'run', side_effect=slow_failure), \
                    self.assertRaises(images.ImageVerificationUnavailable):
                verifier.verify('worker', DIGEST_B, SHA)
        self.assertLessEqual(clock[0] - 1000.0, images.VERIFY_IMAGE_SECONDS)
        self.assertTrue(all(t <= images.VERIFY_SECONDS for t in timeouts))
        self.assertEqual(len(timeouts), 2)  # 85 + 2 + 85 = 172; a third would pass 180

    def test_unsigned_is_matched_on_the_exact_message(self):
        def failing(message):
            def fake_run(command, stdout, stderr, **kwargs):
                stderr.write(message)
                return subprocess.CompletedProcess(command, 10)
            return fake_run
        verifier = images.Cosign('cosign', sleep=lambda seconds: None)
        with patch.object(images.subprocess, 'run', side_effect=failing(b'Error: NO SIGNATURES FOUND\n')), \
                self.assertRaises(images.ImageSignatureRejected):
            verifier.verify('worker', DIGEST_B, SHA)

    def test_real_child_output_is_bounded(self):
        with tempfile.TemporaryDirectory() as directory:
            executable = Path(directory) / 'cosign'
            executable.write_text('#!/usr/bin/env python3\nimport os\nos.write(1, b"x" * (2 * 1024 * 1024))\n')
            executable.chmod(0o700)
            with self.assertRaises(images.ImageSignatureRejected):
                images.Cosign(executable).verify('worker', DIGEST_B, SHA)

    def test_every_published_image_must_verify(self):
        published = identities('worker', 'migrator', 'verifier')
        verifier = FakeVerifier()
        result = images.verify_publication(verifier, published, SHA)
        self.assertEqual(result['images'], {name: 'verified' for name in published})
        self.assertEqual(result['certificateIdentity'], images.CERTIFICATE_IDENTITY)
        self.assertEqual(sorted(call[0] for call in verifier.calls), sorted(published))
        self.assertTrue(all(call[1:] == (DIGEST_B, SHA) for call in verifier.calls))
        for error in (images.ImageUnsigned, images.ImageSignatureRejected, images.ImageVerificationTimeout):
            with self.subTest(error=error), self.assertRaises(error):
                images.verify_publication(FakeVerifier({'verifier': error}), published, SHA)

    def test_unsigned_images_are_accepted_only_when_allowed(self):
        published = identities('worker', 'migrator')
        unsigned = {'worker': images.ImageUnsigned, 'migrator': images.ImageUnsigned}
        with self.assertRaises(images.ImageUnsigned):
            images.verify_publication(FakeVerifier(unsigned), published, SHA)
        result = images.verify_publication(FakeVerifier(unsigned), published, SHA, allow_unsigned=True)
        self.assertEqual(result['images'], {'worker': 'unsigned-legacy', 'migrator': 'unsigned-legacy'})
        self.assertTrue(result['legacyAccepted'])
        # A present but invalid signature is never downgraded to legacy.
        for error in (images.ImageSignatureRejected, images.ImageVerificationTimeout):
            with self.subTest(error=error), self.assertRaises(error):
                images.verify_publication(FakeVerifier({'worker': error}), published, SHA, allow_unsigned=True)

    def test_cutover_sentinel_is_read_from_the_exact_commit_tree(self):
        with_sentinel = Responses(git_responses(SHA))
        self.assertTrue(images.revision_signs(with_sentinel, SHA))
        self.assertEqual(with_sentinel.requested, ['git/commits/' + SHA, 'git/trees/' + 'c' * 40, 'git/trees/' + 'd' * 40])
        self.assertFalse(images.revision_signs(Responses(git_responses(SHA, sentinel=False)), SHA))
        no_github = git_responses(SHA)
        no_github['git/trees/' + 'c' * 40] = json.dumps({'sha': 'c' * 40, 'truncated': False, 'tree': []}).encode()
        self.assertFalse(images.revision_signs(Responses(no_github), SHA))
        # Any entry at the sentinel path counts as signing, whatever its type.
        odd = git_responses(SHA)
        odd['git/trees/' + 'd' * 40] = json.dumps({'sha': 'd' * 40, 'truncated': False, 'tree': [
            {'path': images.CUTOVER_FILE, 'mode': '120000', 'type': 'blob', 'sha': 'e' * 40}]}).encode()
        self.assertTrue(images.revision_signs(Responses(odd), SHA))

        def changed(path, value):
            responses = git_responses(SHA)
            responses[path] = json.dumps(value).encode()
            return Responses(responses)
        faults = [changed('git/commits/' + SHA, {'sha': 'b' * 40, 'tree': {'sha': 'c' * 40}}),
                  changed('git/commits/' + SHA, {'sha': SHA, 'tree': {'sha': 'main'}}),
                  changed('git/trees/' + 'c' * 40, {'sha': 'c' * 40, 'truncated': True, 'tree': []}),
                  changed('git/trees/' + 'c' * 40, {'sha': 'b' * 40, 'truncated': False, 'tree': []}),
                  changed('git/trees/' + 'c' * 40, {'sha': 'c' * 40, 'truncated': False, 'tree': [
                      {'path': '.github', 'type': 'blob', 'sha': 'd' * 40}]}),
                  changed('git/trees/' + 'c' * 40, {'sha': 'c' * 40, 'truncated': False, 'tree': [
                      {'path': '.github', 'type': 'tree', 'sha': 'd' * 40}, {'path': '.github', 'type': 'tree', 'sha': 'd' * 40}]})]
        for index, api in enumerate(faults):
            with self.subTest(fault=index), self.assertRaises(ValueError):
                images.revision_signs(api, SHA)
        for revision in ('main', SHA[:12], 'refs/heads/main'):
            with self.subTest(revision=revision), self.assertRaises(ValueError):
                images.revision_signs(Responses({}), revision)

    def test_signature_verifier_applies_the_cutover(self):
        published = identities('worker', 'migrator')
        unsigned = {'worker': images.ImageUnsigned, 'migrator': images.ImageUnsigned}
        legacy_api, signing_api = Responses(git_responses(SHA, sentinel=False)), Responses(git_responses(SHA))
        # Strict by default: the sentinel is not even consulted.
        strict = Responses({})
        with self.assertRaises(images.ImageUnsigned):
            images.signature_verifier(strict, SHA, False, cosign=FakeVerifier(unsigned))(published)
        self.assertEqual(strict.requested, [])
        result = images.signature_verifier(legacy_api, SHA, True, cosign=FakeVerifier(unsigned))(published)
        self.assertEqual(set(result['images'].values()), {'unsigned-legacy'})
        # Library callers: a signing revision is verified strictly.
        with self.assertRaises(images.ImageUnsigned):
            images.signature_verifier(signing_api, SHA, True, cosign=FakeVerifier(unsigned))(published)
        # The operator flag on a signing revision is refused before any cosign call.
        verifier = FakeVerifier(unsigned)
        with self.assertRaises(images.UnsignedLegacyNotEligible):
            images.signature_verifier(signing_api, SHA, True, refuse_ineligible=True, cosign=verifier)(published)
        self.assertEqual(verifier.calls, [])
        # cosign is fetched lazily, only when verification runs.
        with patch.object(images, 'pinned_cosign', side_effect=AssertionError('fetched eagerly')):
            callback = images.signature_verifier(Responses({}), SHA, False)
        with patch.object(images, 'pinned_cosign', return_value='cosign') as fetch, \
                patch.object(images.subprocess, 'run', side_effect=completed(0)):
            self.assertEqual(set(callback(published)['images'].values()), {'verified'})
        fetch.assert_called_once_with()

    def test_resolve_requires_an_explicit_verification_decision(self):
        with self.assertRaises(TypeError):
            images.resolve(Responses({}), RUN, SHA)
        for value in (None, True, 'skip'):
            with self.subTest(verify=value), self.assertRaises(ValueError):
                images.resolve(Responses({}), RUN, SHA, verify=value)

    def test_every_library_caller_decides_verification(self):
        root = Path(__file__).resolve().parent
        callers = 0
        for path in sorted(root.glob('*.py')):
            if path.name in ('install_images.py', 'test_install_images.py'):
                continue
            text = path.read_text()
            for match in re.finditer(r'install_images\.resolve\(', text):
                call = text[match.start():text.index('\n\n', match.start()) if '\n\n' in text[match.start():] else len(text)]
                callers += 1
                with self.subTest(caller=path.name):
                    self.assertIn('verify=install_images.signature_verifier(', call[:400])
        self.assertGreaterEqual(callers, 12)

    def test_sentinel_and_signing_workflow_stay_consistent(self):
        root = Path(__file__).resolve().parents[1]
        workflow = (root / '.github/workflows/containers.yml').read_text()
        sentinel = root / images.CUTOVER_PATH
        self.assertEqual('cosign sign' in workflow, sentinel.is_file())
        self.assertTrue(sentinel.is_file(), 'containers.yml signs, so the cutover sentinel must exist')

    def test_cli_writes_no_lock_when_a_signature_fails(self):
        responses = {'actions/runs/123': json.dumps(run()).encode(), **git_responses(SHA)}
        catalog = {'total_count': 9, 'artifacts': []}
        for component in sorted(images.ARTIFACT_COMPONENTS):
            data, metadata = archive(component)
            catalog['artifacts'].append(metadata)
            responses['actions/artifacts/' + str(metadata['id']) + '/zip'] = data
        responses['actions/runs/123/artifacts?per_page=100'] = json.dumps(catalog).encode()

        class API:
            def get(self, path):
                return responses[path]

        def unsigned_run(command, stdout, stderr, **kwargs):
            stderr.write(b'Error: no signatures found\n')
            return subprocess.CompletedProcess(command, 10)

        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / 'publication'
            arguments = ['--run', str(RUN), '--revision', SHA, '--output', str(output)]
            with patch.object(images, 'GitHub', API), patch.object(images, 'pinned_cosign', return_value='cosign'), \
                    patch.object(images.subprocess, 'run', side_effect=unsigned_run), \
                    patch('sys.stderr', new_callable=io.StringIO) as stderr, self.assertRaises(SystemExit) as exit_:
                images.main(arguments)
            self.assertEqual(exit_.exception.code, 1)
            self.assertIn('ImageUnsigned (', stderr.getvalue())
            self.assertFalse(output.exists())
            with patch.object(images, 'GitHub', API), patch.object(images, 'pinned_cosign', return_value='cosign'), \
                    patch.object(images.subprocess, 'run', side_effect=unsigned_run), \
                    patch('sys.stderr', new_callable=io.StringIO) as stderr, self.assertRaises(SystemExit):
                images.main(arguments + ['--allow-unsigned-legacy'])
            self.assertIn('UnsignedLegacyNotEligible', stderr.getvalue())
            self.assertFalse(output.exists())
            with patch.object(images, 'GitHub', API), patch.object(images, 'pinned_cosign', return_value='cosign'), \
                    patch.object(images.subprocess, 'run', side_effect=completed(0)) as child, patch('sys.stdout', new_callable=io.StringIO):
                self.assertEqual(images.main(arguments), 0)
            self.assertEqual(child.call_count, len(images.ARTIFACT_COMPONENTS))
            evidence = json.loads((output / 'images.evidence.json').read_text())
            self.assertEqual(evidence['signatures']['images'], {name: 'verified' for name in images.ARTIFACT_COMPONENTS})
            self.assertIn('keyless image signatures', evidence['scope'])
            lock = json.loads((output / 'images.lock.json').read_text())
            self.assertEqual(set(lock), {'image', 'components', 'migrator'})

    def test_pinned_cosign_uses_the_checksummed_installer_tool_cache(self):
        import install
        lock = json.loads((Path(__file__).resolve().parent / 'install-tools.lock.json').read_text())
        entry = lock['cosign']
        # >= 3.1.6: 3.1.3 fixed GHSA-fx35-mq7g-6g98 (verification bypass via a
        # public key in a legacy bundle) and 3.1.6 the 2026-12 verification
        # advisories (GHSA-8984-84r5-8mvx, GHSA-m887-h3mp-ww97,
        # GHSA-vv3j-mww7-7h5p, GHSA-2x42-5f92-cm4x).
        self.assertGreaterEqual(tuple(map(int, entry['version'].split('.'))), (3, 1, 6))
        self.assertEqual(entry['url'], 'https://github.com/sigstore/cosign/releases/download/v'
                         + entry['version'] + '/cosign-linux-amd64')
        self.assertRegex(entry['sha256'], '^[a-f0-9]{64}$')
        # A single binary, not an archive: the download is the binary.
        self.assertEqual(entry['binarySha256'], entry['sha256'])
        self.assertNotIn('member', entry)
        self.assertNotIn('cosign', install.CLUSTER_TOOLS)
        with patch.object(install, 'tools', return_value={'cosign': '/cache/cosign-3.1.6'}) as fetch:
            self.assertEqual(images.pinned_cosign(), '/cache/cosign-3.1.6')
        self.assertEqual(fetch.call_args.args[1], ('cosign',))
        with self.assertRaises(ValueError), patch.object(install.platform, 'system', return_value='Linux'), \
                patch.object(install.platform, 'machine', return_value='x86_64'):
            install.tools(Path(tempfile.gettempdir()) / 'unused-ai-sdlc-tools', ('unpinned',))

    def test_every_cosign_pin_in_the_repository_is_the_installer_lock(self):
        # Issue #1136: one cosign version repository-wide. Workflows that
        # download cosign use the lock's URL and SHA-256; a workflow that uses
        # sigstore/cosign-installer requests the lock's release.
        root = Path(__file__).resolve().parents[1]
        entry = json.loads((root / 'tools/install-tools.lock.json').read_text())['cosign']
        downloads = installers = 0
        for workflow in sorted((root / '.github/workflows').glob('*.y*ml')):
            text = workflow.read_text()
            for url in re.findall(r'https://github\.com/sigstore/cosign/releases/download/\S+', text):
                self.assertEqual(url, entry['url'], workflow.name)
                downloads += 1
            for digest in re.findall(r'COSIGN_SHA256: (\S+)', text):
                self.assertEqual(digest, entry['sha256'], workflow.name)
            self.assertEqual(text.count('COSIGN_URL: '), text.count('COSIGN_SHA256: '), workflow.name)
            for release in re.findall(r"cosign-release: '([^']+)'", text):
                self.assertEqual(release, 'v' + entry['version'], workflow.name)
                installers += 1
            self.assertEqual(text.count('sigstore/cosign-installer@'), text.count('cosign-release:'), workflow.name)
        # containers.yml, chart.yml, release-bootstrap.yml (two jobs) and
        # security-log-sign.yml; a new pin site must keep this test meaningful.
        self.assertGreaterEqual(downloads, 4)
        self.assertGreaterEqual(installers, 1)

    def test_workflow_signs_every_published_component_by_digest_only(self):
        workflow = (Path(__file__).resolve().parents[1] / '.github/workflows/containers.yml').read_text()
        matrices = re.findall(r'^ +component: \[([^\]]+)\]$', workflow, re.MULTILINE)
        self.assertEqual(len(matrices), 2)
        self.assertEqual(matrices[0], matrices[1])
        self.assertTrue(images.ARTIFACT_COMPONENTS <= {name.strip() for name in matrices[0].split(',')})
        sign = workflow[workflow.index('\n  sign:\n'):]
        images_job = workflow[:workflow.index('\n  sign:\n')].split('jobs:', 1)[1]
        self.assertNotIn('id-token', images_job)
        self.assertIn("if: github.event_name == 'push' && github.ref == 'refs/heads/main'", sign)
        self.assertIn('cosign sign --yes "$IMAGE"', sign)
        self.assertIn("output.write('image=' + identity['repository'] + '@' + identity['digest']", sign)
        # The OIDC job runs only the first-party artifact download; SBOM
        # generation and registry login actions stay out of it.
        self.assertEqual(set(re.findall(r'uses: ([^@\s]+)@', sign)), {'actions/download-artifact'})
        # Syft is the checksum-pinned binary (issue #1824), never sbom-action.
        self.assertIn('run: python3 tools/ci_install_syft.py\n', images_job)
        self.assertNotIn('anchore/sbom-action', workflow)
        self.assertNotIn('docker/login-action', sign)
        self.assertIn('--password-stdin', sign)
        # The workflow's cosign pin is the installer's pin.
        entry = json.loads((Path(__file__).resolve().parent / 'install-tools.lock.json').read_text())['cosign']
        self.assertIn('COSIGN_URL: ' + entry['url'] + '\n', sign)
        self.assertIn('COSIGN_SHA256: ' + entry['sha256'] + '\n', sign)
        self.assertIn('sha256sum -c -', sign)

    def test_identity_artifact_is_uploaded_after_every_failing_step(self):
        # Issue #897: a job that fails after uploading its identity artifact
        # leaves a duplicate when only the failed jobs are re-run, and the
        # installer refuses duplicates. The upload must be the last step.
        workflow = (Path(__file__).resolve().parents[1] / '.github/workflows/containers.yml').read_text()
        images_job = workflow[:workflow.index('\n  sign:\n')].split('jobs:', 1)[1]
        steps = re.split(r'\n      - ', images_job.split('\n    steps:\n', 1)[1])
        self.assertIn("&& 'console-image'", steps[-1])
        self.assertIn('actions/upload-artifact@', steps[-1])
        self.assertEqual(sum("&& 'console-image'" in step for step in steps), 1)
        # The toolchain smoke test runs before the identity upload, so an
        # image that fails it never yields an installable identity.
        smoke = [index for index, step in enumerate(steps) if 'playwright-java/smoke.sh' in step]
        self.assertEqual(len(smoke), 1)
        self.assertLess(smoke[0], len(steps) - 1)
        self.assertIn("if: matrix.component == 'playwright-java'", steps[smoke[0]])
        # The checksum-pinned Syft is installed before the one SBOM step, which
        # retries its scan exactly once and may not fail without failing the
        # job (issue #1824 replaced sbom-action and its retry step).
        installs = [index for index, step in enumerate(steps) if 'run: python3 tools/ci_install_syft.py' in step]
        sbom = [index for index, step in enumerate(steps) if 'run: |' in step and 'syft scan' in step]
        self.assertEqual(len(installs), 1)
        self.assertEqual(len(sbom), 1)
        self.assertLess(installs[0], sbom[0])
        # The install runs under the scan's own condition (tools/check_syft_pins.py
        # requires the two to be identical), so pull requests skip the download.
        condition = "        if: github.event_name == 'push' && github.ref == 'refs/heads/main'\n"
        self.assertIn(condition, steps[installs[0]])
        self.assertIn(condition, steps[sbom[0]])
        self.assertIn('timeout-minutes: 7\n', steps[installs[0]])
        self.assertEqual(steps[sbom[0]].count('syft scan "$IMAGE" -o "cyclonedx-json=$SBOM"'), 2)
        self.assertNotIn('continue-on-error', steps[sbom[0]])
        self.assertIn('set -euo pipefail', steps[sbom[0]])
        self.assertEqual(sum('continue-on-error' in step for step in steps), 0)

if __name__ == '__main__':
    unittest.main()
