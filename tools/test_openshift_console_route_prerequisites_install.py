"""openshift up's console route prerequisites (#1351) against the mocked cluster:
the oauth-proxy cookie Secret and the console Group, created once when
absent, never replaced or read, and refused in the preflight with a named
reason when creation is disabled or forbidden."""
import base64
import io
import json
import re
import shlex
from contextlib import redirect_stdout
import unittest

# Module import, so unittest does not collect that module's tests again here.
import test_openshift_up_install as base
import openshift_console_route_prerequisites as prerequisites
import openshift_up as up

SECRET = 'console-cookie'
GROUP = 'ai-sdlc-console'
NAMESPACE = 'ai-sdlc-runtime'
MISSING = prerequisites.REASON
# The data of a Secret that already exists: a synthetic marker, built at run
# time; the tests assert it is never read, reported or replaced.
EXISTING_DATA = base64.b64encode(b'existing-' + b'operator-marker').decode()


def console(**changes):
    return {'route': dict(base.CONSOLE['route'], **changes)}


def existing_secret():
    return {'kind': 'Secret', 'type': 'Opaque', 'metadata': {'name': SECRET, 'namespace': NAMESPACE, 'uid': 'kept'},
            'data': {'session_secret': EXISTING_DATA}}


class PrerequisiteTests(base.Base):
    def up(self, fake=None, installer=None, **changes):
        fake = fake or base.registry_cluster()
        installer = installer or base.Installer()
        config = dict({'console': console()}, **changes)
        code, out = self.main(['up', '--config', str(self.write(**config))], fake, installer)
        self.assertEqual(code, 0)
        return fake, installer, json.loads(out)

    def created_secret(self, fake):
        return fake.find('secrets', SECRET, NAMESPACE)

    def assert_value_never_shown(self, fake, out=''):
        value = self.created_secret(fake)['stringData']['session_secret']
        for call in fake.calls:
            self.assertFalse(any(value in arg for arg in call), 'the value is never in an argv')
        self.assertNotIn(value, out)
        self.assertNotIn(value, self.stderr)

    # -- created when absent --------------------------------------------------

    def test_a_fresh_cluster_gets_the_secret_and_an_empty_group_before_the_installer(self):
        fake, installer, report = self.up()
        item = self.created_secret(fake)
        # 16 random bytes in hex (openssl rand -hex 16), generated in-process, under the one key the proxy reads.
        self.assertEqual(set(item['stringData']), {'session_secret'})
        self.assertRegex(item['stringData']['session_secret'], r'\A[0-9a-f]{32}\Z')
        self.assertNotIn('data', item)
        self.assertEqual(item['type'], 'Opaque')
        self.assertTrue(up.is_up_owned(item, base.UID, 'ai-sdlc-beta'))
        group = fake.find(up.GROUP, GROUP)
        self.assertEqual(group['users'], [])
        self.assertTrue(up.is_up_owned(group, base.UID, 'ai-sdlc-beta'))
        # After the bootstrap tier prepared ai-sdlc-runtime, before the installer.
        order = [m for m in fake.mutations if m[:2] in (('create', 'Namespace'), ('create', 'Secret'), ('create', 'Group'))]
        self.assertLess(order.index(('create', 'Namespace', NAMESPACE)), order.index(('create', 'Secret', SECRET)))
        self.assertEqual([c[0] for c in installer.calls], ['plan', 'local'])
        # The report: names and created or present, nothing else.
        self.assertEqual(report['consoleRoutePrerequisites']['cookieSecret'],
                         {'namespace': NAMESPACE, 'name': SECRET, 'key': 'session_secret', 'action': 'created'})
        self.assertEqual(report['consoleRoutePrerequisites']['group']['action'], 'created')
        self.assertIn('adm groups add-users ' + GROUP, report['consoleRoutePrerequisites']['group']['note'])
        self.assert_value_never_shown(fake, json.dumps(report))

    def test_each_run_generates_a_new_random_value(self):
        first, _, _ = self.up()
        second, _, _ = self.up()
        self.assertNotEqual(self.created_secret(first)['stringData'], self.created_secret(second)['stringData'])

    def test_members_populate_the_group_up_creates(self):
        fake, _, report = self.up(console=console(members=['alice', 'bob@example.com']))
        self.assertEqual(fake.find(up.GROUP, GROUP)['users'], ['alice', 'bob@example.com'])
        self.assertEqual(report['consoleRoutePrerequisites']['group'],
                         {'name': GROUP, 'action': 'created', 'members': ['alice', 'bob@example.com']})

    def test_kubeconfig_mode_prepares_the_runtime_namespace_first(self):
        fake, _, report = self.up(installerIdentity={'mode': 'kubeconfig'})
        creates = [m for m in fake.mutations if m[0] == 'create' and m[2] in (NAMESPACE, SECRET)]
        self.assertEqual(creates, [('create', 'Namespace', NAMESPACE), ('create', 'Secret', SECRET)])
        namespace = fake.find('namespaces', NAMESPACE)
        expected = up.runtime_namespace_object(json.loads(self.write().read_text()), base.UID)
        self.assertEqual(namespace['metadata']['labels'], expected['metadata']['labels'])
        self.assertEqual(report['consoleRoutePrerequisites']['namespace'], {'name': NAMESPACE, 'action': 'created'})
        # Prepared by up: not foreign to a rerun.
        self.assertFalse(up.foreign_installation(up.Cluster({'kubeconfig': 'k', 'context': 'admin'}, {'kubectl': 'kubectl'},
                                                            fake, fake.sleep, fake.clock), base.UID))

    def test_a_secret_created_since_the_preflight_is_reported_present(self):
        fake = base.registry_cluster()
        fake.create_errors['Secret'] = 'Error from server (AlreadyExists): secrets "console-cookie" already exists'
        _, installer, report = self.up(fake)
        self.assertEqual(report['consoleRoutePrerequisites']['cookieSecret']['action'], 'present')
        self.assertEqual([c[0] for c in installer.calls], ['plan', 'local'])

    def test_a_failed_create_names_the_reason_and_withholds_kubectl_output(self):
        fake, installer = base.registry_cluster(), base.Installer()
        fake.create_errors['Secret'] = ('The Secret "console-cookie" is invalid: stringData.session_secret: '
                                        'Invalid value: "echoed-value"')
        with self.assertRaisesRegex(ValueError, '^' + MISSING + ': cookie-secret: cannot create Secret '
                                    'ai-sdlc-runtime/console-cookie') as raised:
            self.main(['up', '--config', str(self.write(console=console()))], fake, installer)
        self.assertNotIn('echoed-value', str(raised.exception))
        self.assertEqual([c[0] for c in installer.calls], ['plan'])

    # -- untouched when present -----------------------------------------------

    def test_an_existing_secret_and_group_are_never_replaced_or_read(self):
        fake = base.registry_cluster()
        fake.add(existing_secret())
        fake.add({'kind': 'Group', 'metadata': {'name': GROUP, 'uid': 'g'}, 'users': ['carol']})
        _, installer, report = self.up(fake, console=console(members=['carol', 'dave']))
        self.assertFalse([m for m in fake.mutations if m[2:] in ((SECRET,), (GROUP,))], fake.mutations)
        self.assertEqual(self.created_secret(fake), dict(existing_secret(), metadata=dict(
            existing_secret()['metadata'])), 'unchanged')
        self.assertEqual(fake.find(up.GROUP, GROUP)['users'], ['carol'])
        # The only Secret request is the existence check by name: no -o, so
        # kubectl asks for the server-side table, never the object's data.
        # (kubectl auth can-i, the installer identity's access checks, reads nothing.)
        secret_calls = [c for c in fake.calls if c[7:9] != ['auth', 'can-i']
                        and any(re.fullmatch(r'secrets?(/.*)?', a) for a in c)]
        self.assertEqual([c[7:] for c in secret_calls],
                         [['get', 'secret', SECRET, '-n', NAMESPACE, '--ignore-not-found', '--no-headers']])
        self.assertFalse(any(a.startswith(('-o', '--output')) for c in secret_calls for a in c))
        self.assertNotIn(EXISTING_DATA, json.dumps(report) + self.stderr)
        result = report['consoleRoutePrerequisites']
        self.assertEqual(result['cookieSecret']['action'], 'present')
        self.assertEqual(result['group']['action'], 'present')
        self.assertIn('console.route.members it does not list: dave', result['group']['note'])
        self.assertEqual([c[0] for c in installer.calls], ['plan', 'local'])

    def test_a_rerun_creates_nothing(self):
        fake, _, _ = self.up()
        value = self.created_secret(fake)['stringData']
        fake.mutations.clear()
        _, _, report = self.up(fake)
        self.assertFalse([m for m in fake.mutations if m[2:] in ((SECRET,), (GROUP,))])
        self.assertEqual(self.created_secret(fake)['stringData'], value)
        self.assertEqual({k: report['consoleRoutePrerequisites'][k]['action'] for k in ('cookieSecret', 'group')},
                         {'cookieSecret': 'present', 'group': 'present'})

    def test_down_removes_the_group_up_created(self):
        fake, _, _ = self.up()
        config = up.load(self.write(console=console()))
        cluster = up.Cluster(config, {'kubectl': 'kubectl', 'helm': 'helm'}, fake, fake.sleep, fake.clock)
        self.assertIn(GROUP, [item['name'] for item in up.plan_down(config, cluster)['adminGroups']])

    def test_an_unmarked_group_and_secret_made_by_hand_are_untouched_and_never_removed_by_down(self):
        # The fresh-cluster shape of #1351 after an administrator prepared
        # both by hand: no up markers on either.
        fake = base.registry_cluster()
        fake.add(existing_secret())
        fake.add({'kind': 'Group', 'metadata': {'name': GROUP, 'uid': 'by-hand'}, 'users': ['alice']})
        _, _, report = self.up(fake)
        self.assertFalse([m for m in fake.mutations if m[2:] in ((SECRET,), (GROUP,))], fake.mutations)
        self.assertEqual(self.created_secret(fake), existing_secret())
        self.assertEqual(fake.find(up.GROUP, GROUP), {'kind': 'Group', 'metadata': {'name': GROUP, 'uid': 'by-hand'},
                                                      'users': ['alice']})
        self.assertEqual({k: report['consoleRoutePrerequisites'][k]['action'] for k in ('cookieSecret', 'group')},
                         {'cookieSecret': 'present', 'group': 'present'})
        config = up.load(self.write(console=console()))
        cluster = up.Cluster(config, {'kubectl': 'kubectl', 'helm': 'helm'}, fake, fake.sleep, fake.clock)
        self.assertNotIn(GROUP, [item['name'] for item in up.plan_down(config, cluster)['adminGroups']])

    def test_the_admin_group_as_console_group_is_left_to_the_admin_group_step(self):
        # install.tektonCI (the example): admins.group defaults to ai-sdlc-admins.
        fake = base.registry_cluster()
        fake.add(existing_secret())
        _, _, report = self.up(fake, console=console(group='ai-sdlc-admins', prepare=False))
        group = report['consoleRoutePrerequisites']['group']
        self.assertEqual(group['action'], 'present')
        self.assertIn('admins.group', group['note'])
        self.assertEqual([m for m in fake.mutations if m[2:] == ('ai-sdlc-admins',)],
                         [('create', 'Group', 'ai-sdlc-admins')])
        self.assertEqual(report['adminGroup']['action'], 'created')

    def test_only_a_server_already_exists_counts_as_present(self):
        fake, installer = base.registry_cluster(), base.Installer()
        fake.create_errors['Secret'] = 'error: the object already exists somewhere'
        with self.assertRaisesRegex(ValueError, '^' + MISSING + ': cookie-secret: cannot create Secret'):
            self.main(['up', '--config', str(self.write(console=console()))], fake, installer)

    # -- refused in the preflight ----------------------------------------------

    def refused(self, fake, pattern, **changes):
        installer = base.Installer()
        with self.assertRaisesRegex(ValueError, pattern):
            self.main(['up', '--config', str(self.write(**dict({'console': console()}, **changes)))], fake, installer)
        # Before any change, the operators and the installer's Helm wait.
        self.assertEqual(fake.mutations, [])
        self.assertEqual([c[0] for c in installer.calls], ['plan'])

    def test_creation_disabled_refuses_an_absent_secret_with_the_named_reason(self):
        fake = base.registry_cluster()
        self.refused(fake, '^' + MISSING + r': cookie-secret: Secret ai-sdlc-runtime/console-cookie \(key session_secret\) '
                     r'is absent and console.route.prepare is false\. Nothing was changed\. Create it once .*'
                     r'openssl rand -hex 16', console=console(prepare=False))
        self.assertEqual(fake.secret_checks, [SECRET])

    def remedy_namespace(self, message):
        """The namespace manifest a remedy pipes to oc create -f -, or None."""
        if 'printf %s ' not in message:
            return None
        # The single-quoted manifest right after printf %s (shlex quoting).
        return json.loads(shlex.split(message.split('printf %s ', 1)[1].split(' | ', 1)[0])[0])

    def test_a_remedy_on_a_fresh_cluster_creates_the_prepared_namespace_first(self):
        # prepare false and denied creation alike: ai-sdlc-runtime is absent.
        for name, fake_changes, changes in (
                ('prepare false', {}, {'console': console(prepare=False)}),
                ('denied, kubeconfig mode', {'can_i': ['no']}, {'installerIdentity': {'mode': 'kubeconfig'}}),
                ('denied, service account mode', {'can_i': ['no']}, {})):
            with self.subTest(name):
                fake = base.registry_cluster()
                for key, value in fake_changes.items():
                    setattr(fake, key, value)
                with self.assertRaises(ValueError) as raised:
                    self.main(['up', '--config', str(self.write(**dict({'console': console()}, **changes)))], fake)
                message = str(raised.exception)
                self.assertTrue(message.startswith(MISSING + ': cookie-secret: '), message)
                self.assertRegex(message, r"printf %s '\{.*\}' \| oc .* create -f - && oc .* -n ai-sdlc-runtime "
                                          r'create secret generic console-cookie')
                namespace = self.remedy_namespace(message)
                config = json.loads(self.write().read_text())
                self.assertEqual(namespace, up.runtime_namespace_object(config, base.UID))
                self.assertEqual(fake.mutations, [])
                # What the remedy creates is up's own prepared namespace: the
                # next up does not take it for a foreign installation.
                fake.add(namespace)
                cluster = up.Cluster({'kubeconfig': 'k', 'context': 'admin'}, {'kubectl': 'kubectl'}, fake,
                                     fake.sleep, fake.clock)
                self.assertFalse(up.foreign_installation(cluster, base.UID))

    def test_a_remedy_keeps_the_secret_command_when_the_namespace_exists(self):
        fake = base.registry_cluster()
        config = json.loads(self.write().read_text())
        fake.add(up.runtime_namespace_object(config, base.UID))
        with self.assertRaises(ValueError) as raised:
            self.main(['up', '--config', str(self.write(console=console(prepare=False)))], fake)
        self.assertIsNone(self.remedy_namespace(str(raised.exception)))
        self.assertRegex(str(raised.exception), r'Create it once \(oc .* -n ai-sdlc-runtime create secret generic '
                                                r'console-cookie --from-literal=session_secret="\$\(openssl rand -hex 16\)"\)')

    def test_creation_disabled_refuses_an_absent_group_with_the_named_reason(self):
        fake = base.registry_cluster()
        fake.add(existing_secret())
        self.refused(fake, '^' + MISSING + ': group: Group ai-sdlc-console is absent and console.route.prepare is false'
                     r'.*adm groups new ai-sdlc-console', console=console(prepare=False))

    def test_creation_disabled_passes_when_both_exist(self):
        fake = base.registry_cluster()
        fake.add(existing_secret())
        fake.add({'kind': 'Group', 'metadata': {'name': GROUP}, 'users': []})
        _, _, report = self.up(fake, console=console(prepare=False))
        self.assertEqual(report['consoleRoutePrerequisites']['cookieSecret']['action'], 'present')

    def test_a_forbidden_secret_create_is_refused_with_the_named_reason(self):
        fake = base.registry_cluster()
        fake.can_i = ['no']
        self.refused(fake, '^' + MISSING + ': cookie-secret: .*may not create secrets in ai-sdlc-runtime '
                     r'\(kubectl auth can-i\)\. Nothing was changed')
        self.assertIn(['auth', 'can-i', 'create', 'secrets', '-n', NAMESPACE], [c[7:] for c in fake.calls])

    def test_a_forbidden_group_create_is_refused_with_the_named_reason(self):
        fake = base.registry_cluster()
        fake.add(existing_secret())
        fake.can_i = ['no']
        self.refused(fake, '^' + MISSING + ': group: Group ai-sdlc-console is absent and the administrator identity '
                     'may not create groups')

    def test_an_unanswered_access_review_is_refused_not_taken_for_a_denial(self):
        fake = base.registry_cluster()
        fake.can_i = ['error']
        self.refused(fake, '^' + MISSING + ': cookie-secret: cannot check whether the administrator identity may '
                     r'create secrets -n ai-sdlc-runtime \(kubectl auth can-i exit 1: detail withheld\)\. '
                     'Nothing was changed')

    def test_a_failed_existence_check_is_refused_and_withholds_detail(self):
        fake = base.registry_cluster()
        fake.secret_check_error = 'Error from server (Forbidden): secrets "console-cookie" is forbidden: User "x"'
        self.refused(fake, '^' + MISSING + r': cookie-secret: cannot check whether Secret ai-sdlc-runtime/console-cookie '
                     r'exists \(kubectl exit 1: Error from server \(Forbidden\) \(detail withheld\)\)')

    # -- plan, status, configuration -------------------------------------------

    def plan(self, **changes):
        out = io.StringIO()
        with redirect_stdout(out):
            up.main(['up', '--config', str(self.write(**dict({'console': console()}, **changes))), '--plan'],
                    runner=None, installer=None)
        return json.loads(out.getvalue())

    def test_plan_lists_the_step_before_the_oauth_check_and_the_installer(self):
        plan = self.plan()
        names = [step['step'] for step in plan['steps']]
        self.assertLess(names.index('console-route-prerequisites'), names.index('console-oauth-reach'))
        step = plan['steps'][names.index('console-route-prerequisites')]
        self.assertEqual(step['identity'], 'admin')
        self.assertEqual([(i['kind'], i['name']) for i in step['createIfAbsent']], [('Secret', SECRET), ('Group', GROUP)])
        self.assertIn('in-process (Python secrets)', step['createIfAbsent'][0]['value'])
        self.assertIn('installer-identity', step['createIfAbsent'][0]['namespaceCreatedBy'])
        self.assertIn(MISSING + ': cookie-secret', step['preflight'])
        self.assertIn('never its data', step['preflight'])
        disabled = self.plan(console=console(prepare=False))['steps']
        step = next(s for s in disabled if s['step'] == 'console-route-prerequisites')
        self.assertNotIn('createIfAbsent', step)
        self.assertIn('console.route.prepare is false', step['preflight'])
        self.assertNotIn('console-route-prerequisites', [s['step'] for s in self.plan(console=None)['steps']])

    def test_plan_leaves_the_admin_group_as_console_group_to_the_admin_group_step(self):
        for prepare in (True, False):
            with self.subTest(prepare=prepare):
                steps = self.plan(console=console(group='ai-sdlc-admins', prepare=prepare))['steps']
                step = next(s for s in steps if s['step'] == 'console-route-prerequisites')
                self.assertNotIn(MISSING + ': group', step['preflight'])
                self.assertIn('admins.group: the admin-group step creates or adopts it', step['preflight'])
                self.assertEqual([i['kind'] for i in step.get('createIfAbsent', [])], ['Secret'] if prepare else [])
                self.assertIn('admin-group', [s['step'] for s in steps])

    def test_status_reports_both_prerequisites(self):
        fake = base.registry_cluster()
        code, out = self.main(['status', '--config', str(self.write(console=console()))], fake)
        report = json.loads(out)['consoleRoutePrerequisites']
        self.assertEqual((report['cookieSecret']['state'], report['group']['state']), ('absent', 'absent'))
        self.assertEqual(report['problems'], [MISSING + ': cookie-secret', MISSING + ': group'])
        self.assertFalse(json.loads(out)['ready'])
        fake.add(existing_secret())
        fake.add({'kind': 'Group', 'metadata': {'name': GROUP}, 'users': []})
        code, out = self.main(['status', '--config', str(self.write(console=console()))], fake)
        report = json.loads(out)['consoleRoutePrerequisites']
        self.assertEqual((report['cookieSecret']['state'], report['group']['state'], report['problems']),
                         ('present', 'present', []))
        # A failed Group read is a state, not a failed status.
        fake.fail_reads = (up.GROUP,)
        code, out = self.main(['status', '--config', str(self.write(console=console()))], fake)
        report = json.loads(out)['consoleRoutePrerequisites']
        self.assertRegex(report['group']['state'], '^' + MISSING + ': group: Cannot read groups.user.openshift.io')
        self.assertEqual(report['problems'], [MISSING + ': group'])

    def test_configuration_rules(self):
        import jsonschema
        schema = json.loads(up.SCHEMA.read_text())
        example = json.loads(base.EXAMPLE.read_text())
        for route in (console(prepare=False), console(members=['alice', 'bob@example.com']), console(prepare=True)):
            config = dict(example, console=route)
            jsonschema.validate(config, schema)
            up.validate(config)
        cases = {
            'prepare not a boolean': console(prepare='no'),
            'invalid member': console(members=['system:admin']),
            'empty members': console(members=[]),
            'repeated member': console(members=['alice', 'alice']),
        }
        for name, route in cases.items():
            with self.subTest(name):
                with self.assertRaises(jsonschema.ValidationError):
                    jsonschema.validate(dict(example, console=route), schema)
                with self.assertRaises(ValueError):
                    up.validate(dict(example, console=route))
        # Rules only the loader enforces.
        with self.assertRaisesRegex(ValueError, 'console.route.members requires up to create the Group'):
            up.validate(dict(example, console=console(prepare=False, members=['alice'])))
        with self.assertRaisesRegex(ValueError, 'console.route.group is admins.group'):
            up.validate(dict(example, console=console(group='ai-sdlc-admins', members=['alice'])))
        # up's own fields never reach the installer.
        argv = up.console_route_args(dict(example, console=console(prepare=False, members=['alice'])))
        self.assertNotIn('alice', argv)
        self.assertFalse([a for a in argv if 'prepare' in a or 'member' in a])


if __name__ == '__main__':
    unittest.main()
