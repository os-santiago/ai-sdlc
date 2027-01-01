"""Fixture controllers may only read the one fixture RuntimeClass, and only this run's grant is removed."""
from datetime import datetime, timedelta, timezone
import json
import unittest

import fixture_runtime_class


class FixtureRuntimeClassTests(unittest.TestCase):
    def test_grant_reads_only_the_named_class(self):
        calls = []
        def call(args, value=None):
            calls.append((args, value))
            return b'{"items": []}' if args[0] == 'get' else b''
        fixture_runtime_class.grant(call, 'abc123', [('ai-sdlc-verifiers', 'verifier')])
        [(listing, _), (args, value)] = calls
        self.assertEqual(listing, ['get', 'clusterrolebinding,clusterrole', '-l', fixture_runtime_class.LABEL, '-o', 'json'])
        self.assertEqual(args, ['create', '-f', '-'])
        role, binding = value['items']
        self.assertEqual(role['kind'], 'ClusterRole')
        self.assertEqual(role['rules'], [{'apiGroups': ['node.k8s.io'], 'resources': ['runtimeclasses'],
                                          'resourceNames': ['ai-sdlc-offline'], 'verbs': ['get']}])
        self.assertEqual(binding['roleRef']['name'], role['metadata']['name'])
        self.assertEqual(binding['subjects'], [{'kind': 'ServiceAccount', 'name': 'verifier', 'namespace': 'ai-sdlc-verifiers'}])
        for item in value['items']:
            self.assertEqual(item['metadata']['labels'], {fixture_runtime_class.LABEL: 'abc123'})

    def test_revoke_selects_only_this_run(self):
        calls = []
        fixture_runtime_class.revoke(lambda args, value=None: calls.append(args), 'abc123')
        self.assertEqual(calls, [['delete', 'clusterrolebinding,clusterrole', '-l', fixture_runtime_class.LABEL + '=abc123',
                                  '--ignore-not-found', '--wait=true']])

    def test_grant_first_sweeps_only_stale_well_formed_grants(self):
        now = datetime(2026, 12, 1, 12, 0, tzinfo=timezone.utc)
        def item(kind, nonce, age):
            created = (now - timedelta(seconds=age)).strftime('%Y-%m-%dT%H:%M:%SZ')
            return {'kind': kind, 'metadata': {'name': 'ai-sdlc-fixture-runtime-class-' + nonce,
                                               'labels': {fixture_runtime_class.LABEL: nonce}, 'creationTimestamp': created}}
        stale, fresh = 'a' * 16, 'b' * 16
        listed = {'items': [item('ClusterRoleBinding', stale, 7200), item('ClusterRole', stale, 7200),
                            item('ClusterRoleBinding', fresh, 60), item('ClusterRole', 'c' * 16, 3500),
                            # Never derived from a malformed label or timestamp.
                            item('ClusterRole', 'x,y=z', 7200), item('ClusterRole', 'd' * 15, 7200),
                            {'metadata': {'labels': {fixture_runtime_class.LABEL: 'e' * 16}, 'creationTimestamp': 'never'}},
                            {'metadata': {'labels': {fixture_runtime_class.LABEL: 'f' * 16}}}]}
        calls = []
        def call(args, value=None):
            calls.append(args)
            return json.dumps(listed).encode() if args[0] == 'get' else b''
        self.assertEqual(fixture_runtime_class.sweep(call, now), [stale])
        self.assertEqual(calls[1:], [['delete', 'clusterrolebinding,clusterrole', '-l', fixture_runtime_class.LABEL + '=' + stale,
                                      '--ignore-not-found', '--wait=true']])
        # Nothing stale: nothing deleted.
        calls.clear()
        listed['items'] = [item('ClusterRole', fresh, 60)]
        self.assertEqual(fixture_runtime_class.sweep(call, now), [])
        self.assertEqual(len(calls), 1)

    def test_grant_requires_a_subject_and_fresh_nonces_differ(self):
        with self.assertRaises(ValueError):
            fixture_runtime_class.objects('abc123', [])
        self.assertNotEqual(fixture_runtime_class.new_nonce(), fixture_runtime_class.new_nonce())


if __name__ == '__main__':
    unittest.main()
