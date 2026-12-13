import subprocess
import unittest
from unittest import mock

import install

KUBECTL = ['/cache/kubectl-1.35.8', '--kubeconfig', '/k', '--context', 'c']
CONFLICT = '''error: Apply failed with 2 conflicts: conflicts with "pod-security-admission-label-synchronization-controller":
- .metadata.labels.pod-security.kubernetes.io/audit
- .metadata.labels.pod-security.kubernetes.io/warn
Please review the fields above--they currently have other managers. Here
are the ways you can resolve this warning:
* If you intend to manage all of these fields, please re-run the apply
'''
SECRET_ECHO = 'The Secret "x" is invalid: data[token]: Invalid value: "c2VjcmV0LXZhbHVl": a valid key must ...\n'


def failed(stderr, args, **kwargs):
    with mock.patch.object(install.subprocess, 'run', return_value=subprocess.CompletedProcess(args, 1, 'STDOUT', stderr)):
        try:
            install.run(args, capture_output=True, **kwargs)
        except subprocess.CalledProcessError as error:
            return error
    raise AssertionError('no failure')


class FailureDetailTests(unittest.TestCase):
    def test_a_command_without_input_shows_its_last_stderr_lines(self):
        error = failed('line\n' * 20 + 'Error: uninstallation completed with 1 error(s): timed out waiting\n',
                       ['helm', 'uninstall', 'ai-sdlc'])
        message = install.failure_message(error)
        self.assertIn('timed out waiting', message)
        self.assertLessEqual(len(message.splitlines()), 1 + install.FAILURE_DETAIL_LINES)
        self.assertNotIn('STDOUT', message)

    def test_an_apply_fed_input_shows_only_the_conflict_fields(self):
        error = failed(CONFLICT, KUBECTL + ['apply', '--server-side', '-f', '-'], input='{"kind": "List"}')
        message = install.failure_message(error)
        self.assertIn('Apply failed with 2 conflicts', message)
        self.assertIn('- .metadata.labels.pod-security.kubernetes.io/warn', message)
        self.assertNotIn('Please review', message)

    def test_a_single_conflict_line_and_several_managers_are_kept(self):
        single = ('error: Apply failed with 1 conflict: conflict with "pod-security-admission-label-synchronization-'
                  'controller": .metadata.labels.pod-security.kubernetes.io/warn\nPlease review the fields above\n')
        error = failed(single, KUBECTL + ['apply', '--server-side', '-f', '-'], input='{}')
        self.assertIn('conflict with "pod-security-admission-label-synchronization-controller": '
                      '.metadata.labels.pod-security.kubernetes.io/warn', install.failure_message(error))
        several = ('error: Apply failed with 3 conflicts: conflicts with "a":\n- .x.y\n'
                   'conflicts with "b" using v1:\n- .z\n- .w\n')
        error = failed(several, KUBECTL + ['apply', '--server-side', '-f', '-'], input='{}')
        self.assertEqual(install.failure_message(error).splitlines()[1:],
                         ['error: Apply failed with 3 conflicts: conflicts with "a":', '- .x.y',
                          'conflicts with "b" using v1:', '- .z', '- .w'])

    def test_private_output_commands_are_structural_only(self):
        for args in (['podman', 'run', '--rm', 'img', 'bootstrap-identities'], KUBECTL + ['exec', 'pod', '--', 'sh'],
                     KUBECTL + ['create', 'token', 'sa'], KUBECTL + ['get', 'secret', 'x', '-o', 'json'],
                     KUBECTL + ['get', 'secrets/x']):
            with self.subTest(args):
                error = failed('panic: key -----BEGIN PRIVATE KEY----- abc\n', args)
                self.assertEqual(install.failure_message(error), str(error))
        error = failed('Error: no such container x\n', ['podman', 'inspect', 'x'])
        self.assertIn('no such container', install.failure_message(error))
        error = failed('boom\n', ['podman', 'run', 'img'], stderr_safe=True)
        self.assertIn('boom', install.failure_message(error))

    def test_input_none_is_no_input(self):
        error = failed('Error: timed out\n', ['helm', 'status', 'x'], input=None)
        self.assertIn('timed out', install.failure_message(error))

    def test_values_echoed_for_input_are_never_shown(self):
        error = failed('Error from server (Invalid): ' + SECRET_ECHO, KUBECTL + ['apply', '-f', '-'], input='secret')
        message = install.failure_message(error)
        self.assertNotIn('c2VjcmV0LXZhbHVl', message)
        self.assertIn('Error from server (Invalid) (detail withheld)', message)
        error = failed(SECRET_ECHO, KUBECTL + ['create', '-f', '-'], input='secret')
        self.assertEqual(install.failure_message(error), str(error))

    def test_a_vouched_caller_shows_stderr_and_length_is_capped(self):
        error = failed('x' * 5000 + '\n', KUBECTL + ['apply', '-f', '-'], input='reviewed', stderr_safe=True)
        self.assertLessEqual(len(install.failure_message(error)) - len(str(error)), install.FAILURE_DETAIL_BYTES + 1)

    def test_errors_without_detail_are_unchanged(self):
        self.assertEqual(install.failure_message(ValueError('plain')), 'plain')


if __name__ == '__main__':
    unittest.main()
