"""Inventory-driven remediation trigger: SIMULATED Lightwell feed x Ortelius inventory -> intake handoff.

The Lightwell side is the real simulated service (examples/integrations/
lightwell-sim/lightwell_sim.py) on a local port; Ortelius is an in-process
fake of its v12 API (fake_ortelius.py). Both keep their production https://
URLs; LocalOpener routes them to 127.0.0.1. The intake handoff is a fake
runner that records the argv, except where noted.
"""
import io
import json
from pathlib import Path
import shutil
import sys
import tempfile
import threading
import unittest
import urllib.parse
from contextlib import redirect_stderr, redirect_stdout
from unittest import mock

import fake_ortelius
import ortelius_client
import remediation_trigger as trigger
import test_vuln_csaf_root_pom as rootpom
import vuln_fetch as fetch
import vuln_issues as issues
import vuln_parsers as parsers
import vuln_triage as triage
import vulnerability_intake

ROOT = Path(__file__).resolve().parents[1]
SIM_DIR = ROOT / 'examples' / 'integrations' / 'lightwell-sim'
EXAMPLE_DIR = ROOT / 'examples' / 'integrations' / 'remediation-trigger'
sys.path.insert(0, str(SIM_DIR))
import lightwell_sim  # noqa: E402

FEED = 'https://lightwell.test/csaf/v2/vex/feed.json'
ADVISORY = 'https://lightwell.test/csaf/v2/advisories/lw-2026-0001.json'
ORTELIUS = 'https://ortelius.test'
LW_TOKEN = 'lw-sim-TOKEN-0123456789abcdef'
# A plain test value, not a credential (vuln_fetch.TOKEN: 20 or more of [A-Za-z0-9_]).
ISSUES_TOKEN = 'fixture_issues_token_for_tests'
REPO = 'os-santiago/otel-example-quarkus'
RELEASE = 'os-santiago/otel-example-quarkus'
SHA = 'ae00455c01a7a50d89ae8f1db99483abd27abe25'
DIGEST = 'sha256:' + 'ab' * 32
OTEL_VULN = {'cve_id': 'GHSA-ccrj-gw8r-854m', 'aliases': ['CVE-2026-118259'],
             'package': 'pkg:maven/io.opentelemetry/opentelemetry-api', 'affected_version': '< 1.67.0',
             'full_purl': 'pkg:maven/io.opentelemetry/opentelemetry-api@1.57.0', 'fixed_in': ['1.67.0'],
             'severity_rating': 'MEDIUM'}
TEXT4SHELL = {'cve_id': 'GHSA-599f-7c49-w659', 'aliases': ['CVE-2022-42889'],
              'package': 'pkg:maven/org.apache.commons/commons-text', 'affected_version': '>= 1.5, < 1.10.0',
              'full_purl': 'pkg:maven/org.apache.commons/commons-text@1.9', 'fixed_in': ['1.10.0'],
              'severity_rating': 'CRITICAL'}


# Every spelling of "." and ".." with each dot literal, %2e or %2E (3 + 9 = 12), and of an embedded "/".
DOT_SPELLINGS = ['.', '%2e', '%2E']
DOT_SEGMENTS = DOT_SPELLINGS + [a + b for a in DOT_SPELLINGS for b in DOT_SPELLINGS]
SLASH_SEGMENTS = ['a%2Fb', 'a%2fb', '%2F', '%2f']
OTEL_PURL = 'pkg:maven/io.opentelemetry/opentelemetry-api@1.57.0'


def traversal_purls():
    """PURLs whose subpath, namespace or name segment decodes to ".", ".." or contains "/"."""
    out = []
    for seg in DOT_SEGMENTS + SLASH_SEGMENTS:
        out += [f'{OTEL_PURL}#{seg}/x', f'{OTEL_PURL}#x/{seg}', f'{OTEL_PURL}#{seg}',
                f'pkg:maven/{seg}/opentelemetry-api@1.57.0', f'pkg:maven/io.opentelemetry/{seg}@1.57.0']
    return out


class Fixture(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix='trigger-test-'))
        self.addCleanup(shutil.rmtree, self.tmp, True)
        (self.tmp / 'lw-token').write_text(LW_TOKEN + '\n')
        (self.tmp / 'sim-token').write_text(LW_TOKEN + '\n')
        # A test fixture, never a real credential: the trigger validates the issues credential file up front.
        self.issues_token = str(self.tmp / 'issues-token')
        Path(self.issues_token).write_text(ISSUES_TOKEN + '\n')
        self.sim = lightwell_sim.make_server(str(SIM_DIR / 'catalog.json'), str(self.tmp / 'sim-token'),
                                             'https://lightwell.test', '127.0.0.1:0')
        self.sim.RequestHandlerClass.log_message = lambda *args: None
        threading.Thread(target=self.sim.serve_forever, kwargs={'poll_interval': 0.05}, daemon=True).start()
        self.addCleanup(self.sim.server_close)
        self.addCleanup(self.sim.shutdown)
        self.ortelius = fake_ortelius.FakeOrtelius()
        port = self.ortelius.start()
        self.addCleanup(self.ortelius.stop)
        self.opener = fake_ortelius.LocalOpener({'lightwell.test': self.sim.server_address[1], 'ortelius.test': port})
        (self.tmp / 'ortelius-password').write_text(self.ortelius.password + '\n')
        self.config = self.tmp / 'config'
        self.config.mkdir()
        for source in (EXAMPLE_DIR / 'mapping.json', EXAMPLE_DIR / 'lightwell-policy.json',
                       ROOT / 'examples' / 'otel-example-quarkus.project.json'):
            shutil.copy(source, self.config / source.name)
        self.inventory()
        self.runs = []

    def inventory(self):
        o = self.ortelius
        o.add_release(RELEASE, '1.0.3', [OTEL_VULN], git_url=f'https://github.com/{REPO}', git_commit=SHA,
                      docker_sha=DIGEST)
        o.add_release('os-santiago/rest-villains', '1.4.2', [TEXT4SHELL])
        o.add_release('os-santiago/legacy-app', '2.0.0', [OTEL_VULN])
        o.add_endpoint('ai-sdlc-kind/otel-prod', 'production', [(RELEASE, '1.0.3')])
        o.add_endpoint('ai-sdlc-kind/otel-dev', 'dev', [(RELEASE, '1.0.3')])
        o.add_endpoint('ai-sdlc-kind/villains-prod', 'production', [('os-santiago/rest-villains', '1.4.2')])
        o.add_endpoint('ai-sdlc-kind/legacy-prod', 'production', [('os-santiago/legacy-app', '2.0.0')])

    def runner(self, code=0, created=None, last=''):
        def run(argv):
            self.runs.append(argv)
            out = Path(argv[argv.index('--output-dir') + 1])
            plan = {'issues': [{'title': 'fix(deps): upgrade io.opentelemetry:opentelemetry-api to 1.67.0',
                                'armed': False, 'kind': 'dependencies'}],
                    'skipped': [], 'warnings': ['unknown-manifest: no module manifest']}
            if created is not None:
                plan['created'] = created
            (out / 'plan.json').write_text(json.dumps(plan))
            return code, last
        return run

    def args(self, *extra, mode='plan'):
        return ['run', '--feed-url', FEED, '--lightwell-token-file', str(self.tmp / 'lw-token'),
                '--ortelius-url', ORTELIUS, '--ortelius-user', self.ortelius.username,
                '--ortelius-password-file', str(self.tmp / 'ortelius-password'),
                '--mapping', str(self.config / 'mapping.json'), '--mode', mode,
                '--decision-log', str(self.tmp / 'decisions.json'), *extra]

    def run_main(self, *extra, mode='plan', runner=None, github=None):
        out, err = io.StringIO(), io.StringIO()
        with redirect_stdout(out), redirect_stderr(err):
            code = trigger.main(self.args(*extra, mode=mode), ortelius_opener=self.opener,
                                lightwell_opener=self.opener, github=github, runner=runner or self.runner())
        log = json.loads((self.tmp / 'decisions.json').read_text()) if (self.tmp / 'decisions.json').exists() else None
        return code, log, out.getvalue() + err.getvalue()


class TriggerDecisions(Fixture):
    def test_plan_joins_feed_inventory_and_mapping(self):
        code, log, output = self.run_main()
        self.assertEqual(code, 0, output)
        self.assertEqual(log['schema'], trigger.LOG_SCHEMA)
        self.assertTrue(log['simulatedAdvisorySource'])
        self.assertEqual(log['inventory']['environments'], ['production', 'staging'])
        self.assertEqual((log['inventory']['endpoints'], log['inventory']['endpointsInScope']), (4, 3))
        [advisory] = log['advisories']
        self.assertEqual(advisory['id'], 'LW-2026-0001')
        self.assertEqual(advisory['ids'], ['CVE-2026-118259', 'GHSA-ccrj-gw8r-854m'])
        self.assertEqual(advisory['packages'], [{'name': 'io.opentelemetry:opentelemetry-api',
                                                 'purl': 'pkg:maven/io.opentelemetry/opentelemetry-api',
                                                 'affected': ['1.57.0'], 'fixed': ['1.67.0']}])
        self.assertEqual([(e['release'], e['endpoint'], e['environment']) for e in advisory['exposures']],
                         [('os-santiago/legacy-app', 'ai-sdlc-kind/legacy-prod', 'production'),
                          (RELEASE, 'ai-sdlc-kind/otel-prod', 'production')])
        self.assertEqual(advisory['exposures'][1]['matchedBy'], 'advisory id CVE-2026-118259')
        self.assertEqual([(e['endpoint'], e['reason']) for e in advisory['ignored']],
                         [('ai-sdlc-kind/otel-dev', 'environment dev is not in scope')])
        refused, planned = advisory['decisions']
        self.assertEqual(refused['decision'], 'refused')
        self.assertIn('not in the reviewed mapping', refused['reason'])
        self.assertEqual(planned['decision'], 'would-run-intake')
        self.assertEqual(planned['repository'], REPO)
        self.assertEqual(planned['releases'], [f'{RELEASE}@1.0.3'])
        self.assertEqual(planned['endpoints'], ['ai-sdlc-kind/otel-prod (production)'])
        self.assertEqual(planned['inventoryEvidence'][f'{RELEASE}@1.0.3']['docker_sha'], DIGEST)
        self.assertIn('not checked here', planned['deduplication'])
        command = planned['command']
        self.assertEqual(command[command.index('--report') + 1], '<advisory-snapshot>')
        self.assertNotIn('--lightwell-url', command)
        self.assertNotIn('--lightwell-token-file', command)
        self.assertIn('--dry-run', command)
        self.assertNotIn('--create', command)
        self.assertEqual(self.runs, [], 'plan mode never runs the intake')
        self.assertEqual(log['summary']['decisions'], {'refused': 1, 'would-run-intake': 1})

    def test_planned_command_is_accepted_by_the_intake_cli(self):
        _, log, _ = self.run_main()
        planned = log['advisories'][0]['decisions'][1]
        self.assertEqual(Path(planned['command'][2]).name, 'vulnerability_intake.py')
        target = trigger.load_mapping(self.config / 'mapping.json')['components'][RELEASE]
        settings = {'lightwellTokenFile': '/t/lw', 'intakeLogin': 'ai-sdlc-intake', 'tokenFile': '/t/gh',
                    'issuesTokenFile': '/t/issues'}
        for mode in ('dry-run', 'create'):
            with self.subTest(mode=mode):
                command = trigger.intake_command(settings, '/t/advisory.json', target, mode, '/t/out')
                args = vulnerability_intake.parser().parse_args(command[3:])
                self.assertEqual((args.command, args.repository, args.provider, args.report, args.lightwell_url,
                                  args.intake_login, args.lightwell_token_file, args.token_file, args.output_dir),
                                 ('run', REPO, ['lightwell'], ['/t/advisory.json'], None, 'ai-sdlc-intake', None,
                                  '/t/gh', '/t/out'))
                self.assertEqual((args.dry_run, args.create), (mode == 'dry-run', mode == 'create'))
                self.assertEqual(args.issues_token_file, '/t/issues' if mode == 'create' else None)
                self.assertEqual(Path(args.project_manifest).name, 'otel-example-quarkus.project.json')
                self.assertEqual(Path(args.policy).name, 'lightwell-policy.json')

    def test_create_runs_the_intake_once_and_records_the_issue(self):
        created = [{'number': 42, 'title': 'fix(deps): update 1 vulnerable maven packages in . (medium)',
                    'findings': ['vf-0123456789abcdef']}]
        code, log, output = self.run_main('--issues-token-file', self.issues_token, '--intake-login',
                                          'ai-sdlc-intake', mode='create', runner=self.runner(created=created))
        self.assertEqual(code, 0, output)
        [argv] = self.runs
        self.assertIn('--create', argv)
        self.assertEqual(argv[argv.index('--issues-token-file') + 1], self.issues_token)
        self.assertNotIn('--lightwell-token-file', argv, 'the intake reads the evaluated snapshot, not the feed')
        decision = log['advisories'][0]['decisions'][1]
        self.assertEqual(decision['decision'], 'intake-ran')
        self.assertEqual(decision['intake']['created'], [{'number': 42, 'title': created[0]['title'],
                                                          'url': f'https://github.com/{REPO}/issues/42'}])
        self.assertEqual(decision['command'][decision['command'].index('--output-dir') + 1], '<output-dir>')

    def test_dry_run_mode_passes_dry_run_to_the_intake(self):
        code, log, _ = self.run_main(mode='dry-run')
        self.assertEqual(code, 0)
        [argv] = self.runs
        self.assertIn('--dry-run', argv)
        self.assertNotIn('--issues-token-file', argv)

    def test_dry_run_through_the_real_intake(self):
        """The handoff argv runs the real intake (in-process, offline: no repository index or issue listing),
        which reads the advisory snapshot the trigger evaluated and plans the upgrade issue."""
        def real_intake(argv):
            self.runs.append(argv)
            out, err = io.StringIO(), io.StringIO()
            with mock.patch.object(fetch.urllib.request, 'build_opener', lambda *handlers: self.opener), \
                    redirect_stdout(out), redirect_stderr(err):
                try:
                    code = vulnerability_intake.main(argv[3:] + ['--no-index', '--offline']) or 0
                except SystemExit as stop:
                    code = stop.code if isinstance(stop.code, int) else 1
            return code, err.getvalue().strip().splitlines()[-1] if err.getvalue().strip() else ''
        code, log, output = self.run_main(mode='dry-run', runner=real_intake)
        self.assertEqual(code, 0, output)
        decision = log['advisories'][0]['decisions'][1]
        self.assertEqual(decision['decision'], 'intake-ran', decision)
        [issue] = decision['intake']['issues']
        self.assertEqual(issue['title'], 'fix(deps): update 1 vulnerable maven packages in . (medium)')
        self.assertFalse(issue['armed'], 'without an index the root pom.xml is not located, so nothing is armed')
        advisory_fetches = [r for r in self.opener.requests if r['url'] == ADVISORY]
        self.assertEqual(len(advisory_fetches), 1, 'the intake reads the trigger\'s snapshot, not the URL again')

    def test_intake_acts_on_the_evaluated_document_when_the_feed_changes(self):
        """The provider revises the advisory between the trigger's read and the handoff: the intake still
        plans from the document the trigger decided on (one GET of the document, revision B never read)."""
        served = []

        class RevisingOpener:
            def __init__(self, inner):
                self.inner, self.requests = inner, inner.requests

            def open(self, request, timeout=None):
                if request.full_url != ADVISORY:
                    return self.inner.open(request, timeout=timeout)
                with self.inner.open(request, timeout=timeout) as response:
                    document = json.loads(response.read())
                if served:  # revision B: another fixed version and another product
                    text = json.dumps(document).replace('1.67.0', '9.9.9')
                    document = json.loads(text)
                served.append(request.full_url)
                self.requests.append({'method': 'GET', 'url': ADVISORY, 'headers': {}, 'body': None})
                return _Response(json.dumps(document).encode())

        revising = RevisingOpener(self.opener)

        def real_intake(argv):
            self.runs.append(argv)
            out, err = io.StringIO(), io.StringIO()
            with mock.patch.object(fetch.urllib.request, 'build_opener', lambda *handlers: revising), \
                    redirect_stdout(out), redirect_stderr(err):
                try:
                    code = vulnerability_intake.main(argv[3:] + ['--no-index', '--offline']) or 0
                except SystemExit as stop:
                    code = stop.code if isinstance(stop.code, int) else 1
            output = Path(argv[argv.index('--output-dir') + 1])
            self.plans.append(json.loads((output / 'plan.json').read_text()))
            return code, ''
        self.plans = []
        out, err = io.StringIO(), io.StringIO()
        with redirect_stdout(out), redirect_stderr(err):
            code = trigger.main(self.args(mode='dry-run'), ortelius_opener=self.opener, lightwell_opener=revising,
                                runner=real_intake)
        self.assertEqual(code, 0, err.getvalue())
        self.assertEqual(served, [ADVISORY], 'exactly one GET of the advisory document')
        [argv] = self.runs
        self.assertNotIn('--lightwell-url', argv)
        self.assertNotIn('--lightwell-token-file', argv)
        [plan] = self.plans
        self.assertIn('1.67.0', json.dumps(plan))
        self.assertNotIn('9.9.9', json.dumps(plan))

    def test_failed_intake_fails_the_run(self):
        code, log, output = self.run_main(mode='dry-run', runner=self.runner(code=3, last='Cannot read JSON'))
        self.assertEqual(code, 1)
        decision = log['advisories'][0]['decisions'][1]
        self.assertEqual(decision['decision'], 'intake-failed')
        self.assertIn('exited 3', decision['reason'])

    def test_create_refused_without_intake_login_or_issues_token(self):
        for extra in ([], ['--intake-login', 'ai-sdlc-intake']):
            with self.subTest(extra=extra):
                code, log, output = self.run_main(*extra, mode='create')
                self.assertEqual(code, 2)
                self.assertIsNone(log)
                self.assertEqual(self.runs, [])
                self.assertEqual(self.opener.requests, [], 'a refused run makes no request')

    def test_environment_scope_override(self):
        code, log, _ = self.run_main('--environment', 'staging')
        advisory = log['advisories'][0]
        self.assertEqual(advisory['exposures'], [])
        self.assertEqual(len(advisory['ignored']), 3)
        [decision] = advisory['decisions']
        self.assertEqual(decision['decision'], 'no-exposure')
        self.assertEqual(self.runs, [])

    def test_dev_only_deployment_is_not_remediated(self):
        self.ortelius.endpoints.pop('ai-sdlc-kind/otel-prod')
        self.ortelius.endpoints.pop('ai-sdlc-kind/legacy-prod')
        _, log, _ = self.run_main(mode='dry-run')
        self.assertEqual(log['advisories'][0]['decisions'][0]['decision'], 'no-exposure')
        self.assertEqual(self.runs, [])

    def test_remediated_release_is_not_exposed(self):
        """After delivery the inventory holds 1.0.4 with opentelemetry-api 1.67.0: a different advisory on the
        fixed version is no exposure, and nothing runs."""
        other = dict(OTEL_VULN, cve_id='GHSA-xxxx-0000-test', aliases=['CVE-2026-999999'],
                     full_purl='pkg:maven/io.opentelemetry/opentelemetry-api@1.67.0')
        self.ortelius.add_release(RELEASE, '1.0.4', [other], git_url=f'https://github.com/{REPO}')
        self.ortelius.endpoints = {'ai-sdlc-kind/otel-prod': {'environment': 'production', 'releases': [(RELEASE, '1.0.4')]}}
        _, log, _ = self.run_main('--issues-token-file', self.issues_token, '--intake-login', 'ai-sdlc-intake',
                                  mode='create')
        self.assertEqual(log['advisories'][0]['decisions'][0]['decision'], 'no-exposure')
        self.assertEqual(self.runs, [])

    def test_inventory_repository_mismatch_is_refused(self):
        self.ortelius.releases[(RELEASE, '1.0.3')]['record']['git_url'] = 'https://github.com/someone/else'
        _, log, _ = self.run_main(mode='dry-run')
        decisions = log['advisories'][0]['decisions']
        self.assertEqual([d['decision'] for d in decisions], ['refused', 'refused'])
        self.assertIn('the reviewed mapping says os-santiago/otel-example-quarkus', decisions[1]['reason'])
        self.assertEqual(self.runs, [])

    def test_git_url_userinfo_never_reaches_any_output(self):
        sentinel = 'SENTINELuserinfo0042'
        cases = {
            'same repository, authenticated remote': (f'https://x-access-token:{sentinel}@github.com/{REPO}.git',
                                                      'would-run-intake'),
            'another host': (f'https://{sentinel}:{sentinel}@gitlab.example/{REPO}', 'refused'),
            'garbage': (f'{sentinel}@@::not a url', 'refused'),
        }
        for name, (url, expected) in cases.items():
            with self.subTest(name):
                self.setUp()
                self.ortelius.releases[(RELEASE, '1.0.3')]['record']['git_url'] = url
                code, log, output = self.run_main()
                text = (self.tmp / 'decisions.json').read_text()
                self.assertNotIn(sentinel, text)
                self.assertNotIn(sentinel, output)
                decision = [d for d in log['advisories'][0]['decisions'] if REPO in json.dumps(d.get('releases'))][0]
                self.assertEqual(decision['decision'], expected, decision)
                if expected == 'refused':
                    self.assertIn('not a recognised GitHub repository URL', decision['reason'])
                else:
                    evidence = decision['inventoryEvidence'][f'{RELEASE}@1.0.3']
                    self.assertEqual(evidence['repository'], REPO)
                    self.assertNotIn('git_url', evidence)

    def test_match_by_package_version_without_advisory_id(self):
        """Ortelius knows another advisory on the same package version: the CSAF known_affected version is
        enough evidence that the affected version is deployed."""
        other = dict(OTEL_VULN, cve_id='GHSA-rcgg-9c38-7xpx', aliases=['CVE-2026-45292'])
        self.ortelius.releases[(RELEASE, '1.0.3')]['vulnerabilities'] = [other]
        _, log, _ = self.run_main()
        exposure = [e for e in log['advisories'][0]['exposures'] if e['release'] == RELEASE][0]
        self.assertEqual(exposure['matchedBy'],
                         'package pkg:maven/io.opentelemetry/opentelemetry-api@1.57.0 (known_affected)')

    def test_severity_floor_is_configurable(self):
        """The real advisory is medium: the default floor (medium) acts on it, --min-severity high skips it."""
        _, log, _ = self.run_main('--min-severity', 'high')
        self.assertEqual(log['minSeverity'], 'high')
        self.assertEqual([d['decision'] for d in log['advisories'][0]['decisions']], ['skip'])
        self.assertIn('severity medium is below the trigger minimum high', log['advisories'][0]['decisions'][0]['reason'])
        mapping = json.loads((self.config / 'mapping.json').read_text())
        mapping['minSeverity'] = 'critical'
        (self.config / 'mapping.json').write_text(json.dumps(mapping))
        _, log, _ = self.run_main()
        self.assertEqual(log['advisories'][0]['decisions'][0]['decision'], 'skip')
        _, log, _ = self.run_main('--min-severity', 'medium')
        self.assertEqual(log['advisories'][0]['decisions'][-1]['decision'], 'would-run-intake')

    def test_inventory_queries_affected_releases_at_every_severity(self):
        self.run_main()
        severities = [r['body']['variables']['severity'] for r in self.ortelius.requests
                      if r['path'] == '/api/v1/graphql' and 'affectedReleases' in r['body']['query']]
        self.assertEqual(severities, ['CRITICAL', 'HIGH', 'MEDIUM', 'LOW'])

    def test_affected_release_synced_nowhere_is_not_deployed(self):
        """A release found only through affectedReleases (no synced endpoint) is logged, not remediated."""
        self.ortelius.endpoints.pop('ai-sdlc-kind/legacy-prod')
        _, log, _ = self.run_main()
        advisory = log['advisories'][0]
        ignored = [e for e in advisory['ignored'] if e['release'] == 'os-santiago/legacy-app']
        self.assertEqual([(e['endpoint'], e['reason']) for e in ignored], [(None, 'not synced to any endpoint')])
        self.assertEqual([d['decision'] for d in advisory['decisions']], ['would-run-intake'])

    def assert_incomplete(self, mode='dry-run'):
        code, log, output = self.run_main(mode=mode)
        self.assertEqual(code, 1, output)
        self.assertIsNone(log, 'no decision log claims a result from an incomplete inventory')
        self.assertIn('incomplete inventory', output)
        self.assertEqual(self.runs, [], 'an incomplete inventory never reaches the intake')
        return output

    def graphql_override(self, field, value):
        original = self.ortelius.graphql

        def graphql(query, variables):
            answer = original(query, variables)
            if field in query:
                return value(answer) if callable(value) else value
            return answer
        self.ortelius.graphql = graphql

    def test_graphql_without_the_requested_field_is_incomplete_inventory(self):
        for field in ('syncedEndpoints', 'affectedReleases', 'release('):
            with self.subTest(field=field):
                self.setUp()
                self.graphql_override(field, {'data': {}})
                self.assert_incomplete()

    def test_wrongly_shaped_inventory_is_incomplete(self):
        cases = {
            'syncedEndpoints not a list': ('syncedEndpoints', {'data': {'syncedEndpoints': {'rows': []}}}),
            'endpoint row not an object': ('syncedEndpoints', {'data': {'syncedEndpoints': ['x']}}),
            'endpoint releases missing': ('syncedEndpoints', lambda a: {'data': {'syncedEndpoints': [
                {k: v for k, v in r.items() if k != 'releases'} for r in a['data']['syncedEndpoints']]}}),
            'endpoint release without a name': ('syncedEndpoints', lambda a: {'data': {'syncedEndpoints': [
                dict(r, releases=[{'release_version': '1.0.0'}]) for r in a['data']['syncedEndpoints']]}}),
            'affected row without a version': ('affectedReleases', {'data': {'affectedReleases': [
                {'release_name': RELEASE}]}}),
            'release not an object': ('release(', {'data': {'release': ['x']}}),
            'release without vulnerabilities': ('release(', lambda a: {'data': {'release': {
                k: v for k, v in (a['data']['release'] or {}).items() if k != 'vulnerabilities'}}}),
            'release without synced_endpoints': ('release(', lambda a: {'data': {'release': {
                k: v for k, v in (a['data']['release'] or {}).items() if k != 'synced_endpoints'}}}),
        }
        for name, (field, value) in cases.items():
            with self.subTest(name):
                self.setUp()
                self.graphql_override(field, value)
                self.assert_incomplete()

    def release_override(self, change):
        """Rewrite every release() answer of the otel release with change(record) -> record."""
        def value(answer):
            record = answer['data']['release']
            if record and record.get('name') == RELEASE:
                record = change(json.loads(json.dumps(record)))
            return {'data': {'release': record}}
        self.graphql_override('release(', value)

    def test_release_answer_must_be_the_requested_release(self):
        cases = {
            'another name': lambda r: dict(r, name='os-santiago/other'),
            'another version': lambda r: dict(r, version='9.9.9'),
            'name missing': lambda r: {k: v for k, v in r.items() if k != 'name'},
            'version not a string': lambda r: dict(r, version=103),
        }
        for name, change in cases.items():
            with self.subTest(name):
                self.setUp()
                self.release_override(change)
                output = self.assert_incomplete()
                self.assertIn('os-santiago/otel-example-quarkus@1.0.3', output)

    def test_matching_and_scope_fields_are_validated(self):
        def vuln(**changes):
            def change(r):
                row = dict(r['vulnerabilities'][0], **changes)
                return dict(r, vulnerabilities=[{k: v for k, v in row.items() if v is not ...}])
            return change

        def endpoint(**changes):
            def change(r):
                row = dict(r['synced_endpoints'][0], **changes)
                return dict(r, synced_endpoints=[{k: v for k, v in row.items() if v is not ...}])
            return change
        cases = {
            'empty vulnerability row': lambda r: dict(r, vulnerabilities=[{}]),
            'cve_id a list': vuln(cve_id=[]),
            'cve_id missing': vuln(cve_id=...),
            'cve_id null': vuln(cve_id=None),
            'aliases a string': vuln(aliases='CVE-2026-118259'),
            'aliases with a non-string': vuln(aliases=['CVE-2026-118259', 7]),
            'aliases missing': vuln(aliases=...),
            'package a number': vuln(package=5),
            'package missing': vuln(package=...),
            'affected_version a number': vuln(affected_version=5),
            'fixed_in a string': vuln(fixed_in='1.67.0'),
            'fixed_in missing': vuln(fixed_in=...),
            'full_purl a number': vuln(full_purl=7),
            'full_purl not a purl': vuln(full_purl='opentelemetry-api 1.57.0'),
            'full_purl missing': vuln(full_purl=...),
            'endpoint environment missing': endpoint(environment=...),
            'endpoint environment a number': endpoint(environment=1),
            'endpoint name null': endpoint(endpoint_name=None),
            'last vulnerability row bad': lambda r: dict(r, vulnerabilities=r['vulnerabilities'] + [{}]),
            'last endpoint row bad': lambda r: dict(r, synced_endpoints=r['synced_endpoints']
                                                    + [{'endpoint_name': 'ai-sdlc-kind/x'}]),
        }
        for name, change in cases.items():
            with self.subTest(name):
                self.setUp()
                self.release_override(change)
                self.assert_incomplete()

    def test_malformed_purls_are_incomplete_inventory(self):
        """Probe shape from the audit: an unrelated GHSA without aliases, so only the PURL can match."""
        unrelated = dict(OTEL_VULN, cve_id='GHSA-xxxx-yyyy-zzzz', aliases=[])
        for purl in ('pkg:maven/io.opentelemetry/opentelemetry-api@1.57.0?bad qualifier', 'pkg:maven//',
                     'pkg:maven/io.opentelemetry/opentelemetry-api@1.57.0#../x'):
            for where in ('only row', 'last row'):
                with self.subTest(purl=purl, where=where):
                    self.setUp()
                    bad = dict(unrelated, full_purl=purl)

                    def change(r, bad=bad, where=where):
                        rows = [bad] if where == 'only row' else [unrelated, bad]
                        return dict(r, vulnerabilities=rows)
                    self.release_override(change)
                    self.assert_incomplete(mode='dry-run')

    def test_encoded_dot_and_slash_segments_are_refused_through_the_cli(self):
        """Audit probe shape (unrelated GHSA, aliases []), dry-run: every encoded spelling of a "." or ".."
        segment, or an embedded "/", in full_purl or in the package fallback, as the only or the last
        row, refuses the run with zero intake calls."""
        unrelated = dict(OTEL_VULN, cve_id='GHSA-xxxx-yyyy-zzzz', aliases=[])
        for seg in DOT_SEGMENTS + SLASH_SEGMENTS:
            purl = f'{OTEL_PURL}#{seg}/x'
            for field in ('full_purl', 'package'):
                for where in ('only row', 'last row'):
                    with self.subTest(seg=seg, field=field, where=where):
                        self.setUp()
                        bad = dict(unrelated, full_purl=purl) if field == 'full_purl' else \
                            dict(unrelated, full_purl=None, package=purl)

                        def change(r, bad=bad, where=where):
                            return dict(r, vulnerabilities=[bad] if where == 'only row' else [unrelated, bad])
                        self.release_override(change)
                        self.assert_incomplete(mode='dry-run')
                        self.assertEqual(self.runs, [])

    def test_malformed_package_purl_is_incomplete_inventory(self):
        def change(r):
            return dict(r, vulnerabilities=[dict(OTEL_VULN, cve_id='GHSA-xxxx-yyyy-zzzz', aliases=[],
                                                 full_purl=None, package='pkg:maven//')])
        self.release_override(change)
        self.assert_incomplete(mode='dry-run')

    def test_null_full_purl_falls_back_to_the_package_purl(self):
        """The same versioned PURL matches the same way whether Ortelius puts it in full_purl or, with
        full_purl null, in package: base and version both come from the fallback."""
        purl = 'pkg:maven/io.opentelemetry/opentelemetry-api@1.57.0'
        results = {}
        for name, fields in {'full_purl': {'full_purl': purl, 'package': None},
                             'package only': {'full_purl': None, 'package': purl}}.items():
            with self.subTest(name):
                self.setUp()
                row = dict(OTEL_VULN, cve_id='GHSA-xxxx-yyyy-zzzz', aliases=[], **fields)
                self.release_override(lambda r, row=row: dict(r, vulnerabilities=[row]))
                code, log, output = self.run_main(mode='dry-run')
                self.assertEqual(code, 0, output)
                exposure = [e for e in log['advisories'][0]['exposures'] if e['release'] == RELEASE]
                self.assertEqual([e['matchedBy'] for e in exposure],
                                 [f'package {purl.split("@")[0]}@1.57.0 (known_affected)'])
                self.assertEqual(len(self.runs), 1)
                results[name] = exposure
        self.assertEqual(results['full_purl'], results['package only'])

    def test_valid_nullable_fields_are_accepted(self):
        """Nulls Ortelius may send for optional values are complete answers, not shape errors."""
        def change(r):
            row = dict(r['vulnerabilities'][0], aliases=None, fixed_in=None, affected_version=None,
                       severity_rating=None)
            return dict(r, vulnerabilities=[row], synced_endpoints=r['synced_endpoints']
                        + [{'endpoint_name': 'ai-sdlc-kind/otel-unlabelled', 'environment': None}])
        self.release_override(change)
        code, log, output = self.run_main()
        self.assertEqual(code, 0, output)
        advisory = log['advisories'][0]
        self.assertIn(('ai-sdlc-kind/otel-unlabelled', 'environment unset is not in scope'),
                      [(e['endpoint'], e['reason']) for e in advisory['ignored']])
        self.assertEqual(advisory['decisions'][-1]['decision'], 'would-run-intake')

    def test_enumerated_release_that_cannot_be_resolved_is_incomplete(self):
        """syncedEndpoints lists a release that release(name, version) does not find."""
        self.ortelius.add_endpoint('ai-sdlc-kind/ghost-prod', 'production', [('os-santiago/ghost', '0.1.0')])
        output = self.assert_incomplete(mode='plan')
        self.assertIn('os-santiago/ghost@0.1.0', output)

    def test_valid_empty_inventory_is_a_no_exposure_decision(self):
        """Empty arrays are a complete answer: nothing is deployed, the run succeeds."""
        self.ortelius.endpoints, self.ortelius.releases = {}, {}
        code, log, output = self.run_main(mode='dry-run')
        self.assertEqual(code, 0, output)
        self.assertEqual(log['inventory']['releases'], 0)
        self.assertEqual([d['decision'] for d in log['advisories'][0]['decisions']], ['no-exposure'])
        self.assertEqual(self.runs, [])

    def test_explicit_null_collections_are_empty(self):
        """A GraphQL null list (a Go nil slice) is an explicit empty answer, unlike a missing field."""
        self.graphql_override('syncedEndpoints', {'data': {'syncedEndpoints': None}})
        self.graphql_override('affectedReleases', {'data': {'affectedReleases': None}})
        code, log, output = self.run_main()
        self.assertEqual(code, 0, output)
        self.assertEqual((log['inventory']['releases'], log['inventory']['endpoints']), (0, 0))
        self.assertEqual([d['decision'] for d in log['advisories'][0]['decisions']], ['no-exposure'])

    def test_advisory_filter(self):
        _, log, _ = self.run_main('--advisory', 'LW-2099-0001')
        self.assertEqual((log['feed']['entries'], log['advisories']), (0, []))


class Deduplication(Fixture):
    def github(self, author, labels=(), state='open', complete=False, extra=''):
        """A GitHub reader whose intake issue carries the marker of the advisory's finding. complete: a
        complete repository index with the root pom.xml, and the shipped contract, as the trigger computes
        the markers (the finding maps to pom.xml, #1538)."""
        tree = {'sha': SHA, 'tree': [{'path': 'pom.xml', 'type': 'blob'}, {'path': 'src', 'type': 'tree'}]}
        index = rootpom.tree_index(rootpom.ROOT_ONLY, REPO) if complete else fetch.build_index(REPO, SHA, tree)
        with self.opener.open(_request(ADVISORY, LW_TOKEN), timeout=5) as response:
            document = json.loads(response.read())
        self.opener.requests.clear()
        project = json.loads((self.config / 'otel-example-quarkus.project.json').read_text()) if complete else None
        findings = triage.deterministic(REPO, index['revision'], parsers.parse_csaf_vex(document, index=index,
                                                                                       project=project),
                                        index)['findings']
        body = ''.join(f'<!-- ai-sdlc-finding: {f["fingerprint"]} -->\n' for f in findings) + extra

        class Reader:
            def get_pages(self, path, max_pages=30):
                self.path = path
                return [{'number': 7, 'state': state, 'body': body, 'user': {'login': author},
                         'labels': [{'name': n} for n in labels]}]
        patcher = mock.patch.object(fetch, 'repository_index', lambda client, repository, revision=None: index)
        patcher.start()
        self.addCleanup(patcher.stop)
        return Reader()

    def test_already_filed_by_the_intake_account_is_skipped(self):
        reader = self.github('ai-sdlc-intake')
        code, log, output = self.run_main('--intake-login', 'ai-sdlc-intake', '--issues-token-file', self.issues_token,
                                          mode='create', github=reader)
        self.assertEqual(code, 0, output)
        decision = log['advisories'][0]['decisions'][1]
        self.assertEqual(decision['decision'], 'skip')
        self.assertIn('#7 (open)', decision['reason'])
        self.assertIn('creator=ai-sdlc-intake', reader.path)
        self.assertEqual(self.runs, [])

    def test_unarmed_issue_the_policy_may_arm_now_runs_the_intake_to_replan_it(self):
        """#1542: an open, unarmed (dependency-update) intake issue does not count as filed when the
        policy's advised override may arm the finding now: the intake runs and re-plans it in place."""
        reader = self.github('ai-sdlc-intake', labels=('security', 'vulnerability-intake', 'dependency-update'),
                             complete=True)
        code, log, output = self.run_main('--intake-login', 'ai-sdlc-intake', '--issues-token-file', self.issues_token,
                                          mode='create', github=reader)
        self.assertEqual(code, 0, output)
        decision = log['advisories'][0]['decisions'][1]
        self.assertEqual(decision['decision'], 'intake-ran', decision)
        self.assertEqual(decision['deduplication'], 'checked: #7 (open, unarmed) carries 1 of these findings and the '
                                                    'policy may arm them now; the intake may re-plan it in place')
        self.assertEqual(len(self.runs), 1)

    def test_unarmed_issue_with_other_findings_runs_the_intake_to_split_it(self):
        """#1547: the open, unarmed intake issue also carries a finding this advisory does not hold (the Dependabot
        intake grouped two findings). The preflight applies the intake's coverage rule and says so: the intake
        may split the armed finding into a new issue, never that no intake issue carries it."""
        other = '<!-- ai-sdlc-finding: ' + 'a' * 64 + ' -->\n'  # a second fingerprint, as in a grouped issue
        reader = self.github('ai-sdlc-intake', labels=('security', 'vulnerability-intake', 'dependency-update'),
                             complete=True, extra=other)
        code, log, output = self.run_main('--intake-login', 'ai-sdlc-intake', '--issues-token-file', self.issues_token,
                                          mode='create', github=reader)
        self.assertEqual(code, 0, output)
        decision = log['advisories'][0]['decisions'][1]
        self.assertEqual(decision['decision'], 'intake-ran', decision)
        self.assertEqual(decision['deduplication'],
                         'checked: #7 (open, unarmed) carries 1 of these findings and also findings this advisory '
                         'does not hold (1 of 2); the policy may arm them now, so the intake may split them into a '
                         'new armed issue and keep the others on #7')
        self.assertEqual(len(self.runs), 1)

    def test_decision_log_records_the_split_issues(self):
        out = self.tmp / 'split-out'
        out.mkdir()
        (out / 'plan.json').write_text(json.dumps({
            'issues': [], 'skipped': [], 'created': [], 'updates': [], 'updated': [],
            'warnings': ['#8: not split, a label was changed by another account'],
            'error': '#9: split stopped after the PATCH of its title and body (HTTP 200), before the armed issue was '
                     'filed: the response does not show the planned issue (armed: the trigger label ai-sdlc:shadow '
                     'is present)',
            'splits': [{'number': 7, 'title': 'fix(deps): update 1 vulnerable maven packages in . (medium)',
                        'body': 'not logged', 'issue': {'title': 'fix(deps): import opentelemetry-bom 1.67.0',
                                                        'body': 'not logged either'}}],
            'split': [{'number': 7, 'split': True, 'reason': None, 'created': {'number': 12}},
                      {'number': 8, 'split': False, 'reason': 'a label was changed by another account',
                       'created': None},
                      {'number': 9, 'split': False, 'patched': True, 'reason': 'the PATCH response does not show the '
                       'planned issue', 'created': 'unknown'}]}))
        summary = trigger.plan_summary(out, REPO)
        self.assertTrue(summary['error'].startswith('#9: split stopped after the PATCH'), summary['error'])
        self.assertEqual(summary['split'][2], {'number': 9, 'split': False, 'patched': True, 'created': 'unknown',
                                               'reason': 'the PATCH response does not show the planned issue',
                                               'url': f'https://github.com/{REPO}/issues/9'})
        summary['split'] = summary['split'][:2]
        self.assertEqual(summary['splits'], [{'number': 7, 'title': 'fix(deps): import opentelemetry-bom 1.67.0',
                                              'armed': True}])
        self.assertEqual(summary['split'], [
            {'number': 7, 'split': True, 'created': 12, 'createdUrl': f'https://github.com/{REPO}/issues/12',
             'url': f'https://github.com/{REPO}/issues/7'},
            {'number': 8, 'split': False, 'reason': 'a label was changed by another account',
             'url': f'https://github.com/{REPO}/issues/8'}])
        self.assertEqual(summary['warnings'], ['#8: not split, a label was changed by another account'])
        self.assertNotIn('not logged', json.dumps(summary))

    def test_decision_log_records_the_replanned_issues(self):
        out = self.tmp / 'plan-out'
        out.mkdir()
        (out / 'plan.json').write_text(json.dumps({
            'issues': [], 'skipped': [], 'warnings': [], 'created': [],
            'updates': [{'number': 7, 'title': 'fix(deps): import opentelemetry-bom 1.67.0 ahead of quarkus-bom',
                         'armed': True, 'body': 'not logged'}],
            'updated': [{'number': 7, 'updated': True}]}))
        summary = trigger.plan_summary(out, REPO)
        self.assertEqual(summary['replanned'], [{'number': 7, 'armed': True,
                                                 'title': 'fix(deps): import opentelemetry-bom 1.67.0 ahead of quarkus-bom'}])
        self.assertEqual(summary['updated'], [{'number': 7, 'updated': True,
                                               'url': f'https://github.com/{REPO}/issues/7'}])
        self.assertNotIn('not logged', json.dumps(summary))

    def test_unarmed_issue_stays_filed_when_closed_armed_or_unarmable(self):
        unarmed = ('security', 'vulnerability-intake', 'dependency-update')
        cases = {'closed': dict(labels=unarmed, state='closed'),
                 'armed': dict(labels=unarmed + ('ai-sdlc:shadow',)),
                 'no unarmed label': dict(labels=('security', 'vulnerability-intake'))}
        for name, options in cases.items():
            with self.subTest(name):
                self.runs.clear()
                reader = self.github('ai-sdlc-intake', complete=True, **options)
                code, log, output = self.run_main('--intake-login', 'ai-sdlc-intake', '--issues-token-file',
                                                  self.issues_token, mode='create', github=reader)
                self.assertEqual(code, 0, output)
                self.assertEqual(log['advisories'][0]['decisions'][1]['decision'], 'skip')
                self.assertEqual(self.runs, [])
        # A policy with no dependency arming path cannot arm it: the open unarmed issue stays filed.
        policy = json.loads((self.config / 'lightwell-policy.json').read_text())
        del policy['advisedOverride']
        policy['dependencyTrigger']['enabled'] = False
        (self.config / 'lightwell-policy.json').write_text(json.dumps(policy))
        self.runs.clear()
        reader = self.github('ai-sdlc-intake', labels=unarmed, complete=True)
        _, log, _ = self.run_main('--intake-login', 'ai-sdlc-intake', '--issues-token-file', self.issues_token,
                                  mode='create', github=reader)
        self.assertEqual(log['advisories'][0]['decisions'][1]['decision'], 'skip')
        self.assertEqual(self.runs, [])

    def test_marker_from_another_author_does_not_suppress(self):
        reader = self.github('someone-else')
        code, log, _ = self.run_main('--intake-login', 'ai-sdlc-intake', '--issues-token-file', self.issues_token,
                                     mode='create', github=reader)
        decision = log['advisories'][0]['decisions'][1]
        self.assertEqual(decision['decision'], 'intake-ran')
        self.assertEqual(decision['deduplication'], 'checked: no intake issue carries these findings yet')
        self.assertEqual(len(self.runs), 1)


class RootPomDeduplication(unittest.TestCase):
    """The de-duplication preflight computes markers with the mapped project contract the intake
    receives (--project-manifest): a root Maven project with a web UI module maps to pom.xml only
    because the contract declares the root as its single module (#1538)."""

    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix='trigger-rootpom-'))
        self.addCleanup(shutil.rmtree, self.tmp, True)
        self.document = rootpom.csaf([rootpom.NETTY])
        self.raw = json.dumps(self.document).encode()
        self.index = rootpom.tree_index(rootpom.ROOT_WITH_UI)
        self.project = self.tmp / 'project.json'
        self.project.write_text(json.dumps(rootpom.CONTRACT))
        patcher = mock.patch.object(fetch, 'repository_index', lambda client, repository, revision=None: self.index)
        patcher.start()
        self.addCleanup(patcher.stop)
        self.runs = []

    def markers(self, project):
        """The intake's own markers for the advisory (its CLI parse path and issue markers), with or
        without the project contract: independent of the trigger's preflight."""
        report = self.tmp / 'report.json'
        report.write_bytes(self.raw)
        envelope = fetch.fetch_lightwell(rootpom.OTEL_REPO, report=str(report))
        with redirect_stderr(io.StringIO()):
            observations = vulnerability_intake.parse_all([envelope], self.index, project)
        findings = triage.deterministic(rootpom.OTEL_REPO, self.index['revision'], observations, self.index)['findings']
        return [f['component']['manifest'] for f in findings], ''.join(issues._markers(findings))

    def decide(self, body):
        class Reader:
            def get_pages(self, path, max_pages=30):
                return [{'number': 7, 'state': 'open', 'body': body, 'user': {'login': 'intake-bot'}}]

        def runner(argv):
            self.runs.append(argv)
            return 0, ''
        name, installed, fixed, severity, cve = rootpom.NETTY
        advisory = {'id': 'LIGHTWELL-SIM-ROOT-1', 'ids': [cve], 'severity': severity,
                    'packages': [{'name': name, 'purl': 'pkg:maven/' + name.replace(':', '/'),
                                  'affected': [installed], 'fixed': [fixed]}]}
        group = {'target': {'repository': rootpom.OTEL_REPO, 'module': '.', 'projectManifest': str(self.project),
                            'policy': None},
                 'releases': {'os-santiago/otel-example-quarkus@1.0.0'}, 'endpoints': {'kind/otel-prod'},
                 'evidence': {}}
        settings = {'mode': 'create', 'intakeLogin': 'intake-bot', 'issuesTokenFile': 'x'}
        return trigger.decide(settings, advisory, self.raw, self.document, group, Reader(), runner)

    def test_markers_differ_by_the_project_contract(self):
        legacy, legacy_marker = self.markers(None)
        current, current_marker = self.markers(rootpom.CONTRACT)
        self.assertEqual(legacy, [None])
        self.assertEqual(current, ['pom.xml'])
        self.assertNotEqual(legacy_marker, current_marker)

    def test_issue_with_the_pom_xml_marker_skips_the_intake(self):
        decision = self.decide(self.markers(rootpom.CONTRACT)[1])
        self.assertEqual(decision['decision'], 'skip', decision)
        self.assertIn('#7 (open)', decision['reason'])
        self.assertEqual(len(self.runs), 0)

    def test_legacy_unknown_manifest_marker_does_not_suppress_the_pom_xml_finding(self):
        decision = self.decide(self.markers(None)[1])
        self.assertEqual(decision['decision'], 'intake-ran', decision)
        self.assertEqual(decision['deduplication'], 'checked: no intake issue carries these findings yet')
        self.assertEqual(len(self.runs), 1)
        self.assertEqual(self.runs[0][self.runs[0].index('--project-manifest') + 1], str(self.project))

    def test_invalid_project_contract_fails_the_preflight_closed(self):
        self.project.write_text(json.dumps({'version': 'ai-sdlc.project/v1', 'repository': rootpom.OTEL_REPO}))
        decision = self.decide(self.markers(rootpom.CONTRACT)[1])
        self.assertEqual(decision['decision'], 'error', decision)
        self.assertIn('de-duplication check failed', decision['reason'])
        self.assertEqual(len(self.runs), 0)


class ShippedExampleAdvisedOverride(unittest.TestCase):
    """Issue #1542 item 1: the shipped catalog (known_affected 1.57.0, the version quarkus-bom resolves in
    production), the shipped policy (advisedOverride for lightwell/csaf-vex at medium) and the shipped
    project contract plan one advised override of opentelemetry-api 1.57.0 -> 1.67.0 in the root pom.xml.
    The intake runs for real, offline: the recorded pom of os-santiago/otel-example-quarkus and the
    recorded Quarkus BOMs (tools/fixtures/vulnerability-intake/platform/; the installed 3.32.1 manages
    opentelemetry-api 1.57.0, as production's 3.33.5 does, and no 3.x release manages 1.67.0) plus the
    recorded opentelemetry-bom 1.67.0.

    The BOMs also manage io.quarkus:quarkus-opentelemetry, built against io.opentelemetry internals: in
    the live run the override made Quarkus fail to start (NoSuchMethodError), so without a reviewed
    advisedOverride.compatible entry the override is filed unarmed, with the reason in the warnings and
    the decision log."""

    REFUSAL = ('override not armed: quarkus-bom 3.32.1 manages io.quarkus:quarkus-opentelemetry, which depends on '
               'io.opentelemetry internals; no compatibility evidence for opentelemetry-bom 1.67.0 '
               '(advisedOverride.compatible)')

    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp(prefix='trigger-shipped-'))
        self.addCleanup(shutil.rmtree, self.tmp, True)
        fixtures = ROOT / 'tools' / 'fixtures' / 'vulnerability-intake'
        self.maven = self.tmp / 'maven'
        shutil.copytree(fixtures / 'platform' / 'maven', self.maven)
        shutil.copytree(fixtures / 'override' / 'maven', self.maven, dirs_exist_ok=True)
        self.pom = fixtures / 'platform' / 'otel-pom.xml'
        (self.tmp / 'maven.config').write_text('-B\n')
        self.report = self.tmp / 'lw-2026-0001.json'
        self.serve(json.loads((SIM_DIR / 'catalog.json').read_text()))
        index = rootpom.tree_index(rootpom.ROOT_ONLY)
        patcher = mock.patch.object(fetch, 'repository_index', lambda client, repository, revision=None: index)
        patcher.start()
        self.addCleanup(patcher.stop)

    def serve(self, catalog):
        """The CSAF document the simulated service serves for this catalog, as the intake's report."""
        site = lightwell_sim.Site(lightwell_sim.validate_catalog(catalog), 'https://lightwell.test')
        self.report.write_bytes(site.documents['/csaf/v2/advisories/lw-2026-0001.json'][1])

    def intake(self, *extra):
        out, err = io.StringIO(), io.StringIO()
        argv = ['run', '--repository', REPO, '--provider', 'lightwell', '--report', str(self.report),
                '--project-manifest', str(ROOT / 'examples' / 'otel-example-quarkus.project.json'),
                '--policy', str(EXAMPLE_DIR / 'lightwell-policy.json'), '--intake-login', 'intake-bot', '--offline',
                '--manifest-file', f'pom.xml={self.pom}', '--manifest-file', f'.mvn/maven.config={self.tmp / "maven.config"}',
                '--maven-repository-dir', str(self.maven), '--output-dir', str(self.tmp / 'out'), '--dry-run', *extra]
        with redirect_stdout(out), redirect_stderr(err):
            code = vulnerability_intake.main(argv) or 0
        self.assertEqual(code, 0, err.getvalue())
        return json.loads((self.tmp / 'out' / 'plan.json').read_text()), err.getvalue()

    def test_the_catalog_names_the_version_production_resolves(self):
        [advisory] = json.loads((SIM_DIR / 'catalog.json').read_text())['advisories']
        self.assertIn('1.57.0', advisory['knownAffected'])
        for version in advisory['knownAffected']:  # inside the OSV range: affected <= 1.66.0, fixed in 1.67.0
            self.assertLess(issues.schema.maven_compare(version, advisory['affectedRange']['fixed']), 0)

    def compatible_policy(self):
        """The shipped policy plus a compatibility entry for the recorded releases (a test record: it
        exercises the arming path, it does not claim that pair works)."""
        policy = json.loads((EXAMPLE_DIR / 'lightwell-policy.json').read_text())
        policy['advisedOverride']['compatible'] = [{
            'platform': 'io.quarkus.platform:quarkus-bom', 'platformVersion': '3.32.1',
            'bom': 'io.opentelemetry:opentelemetry-bom', 'version': '1.67.0', 'evidence': 'test record'}]
        path = self.tmp / 'compatible-policy.json'
        path.write_text(json.dumps(policy))
        return str(path)

    def test_the_shipped_policy_files_the_incompatible_override_unarmed(self):
        plan, log = self.intake()
        [issue] = plan['issues']
        self.assertEqual((issue['kind'], issue['armed']), ('advised-override', False), log)
        self.assertNotIn('ai-sdlc:shadow', issue['labels'])
        self.assertIn('<!-- ai-sdlc-advised-override: pom.xml io.opentelemetry:opentelemetry-bom:1.67.0 -->',
                      issue['body'])
        self.assertIn('## Compatibility', issue['body'])
        self.assertEqual([(o['bom'], o['version'], o['armed'], o['refusal']) for o in plan['overrides']],
                         [('io.opentelemetry:opentelemetry-bom', '1.67.0', False, self.REFUSAL)])
        self.assertIn(self.REFUSAL, log)
        # The trigger's decision log carries the plan warnings and the override refusal.
        summary = trigger.plan_summary(self.tmp / 'out', REPO)
        self.assertTrue(any(self.REFUSAL in w for w in summary['warnings']), summary['warnings'])
        self.assertEqual(summary['overrides'], [{'bom': 'io.opentelemetry:opentelemetry-bom', 'version': '1.67.0',
                                                 'armed': False, 'refusal': self.REFUSAL}])

    def test_a_compatibility_entry_arms_the_advised_override(self):
        plan, log = self.intake('--policy', self.compatible_policy())
        [issue] = plan['issues']
        self.assertEqual((issue['kind'], issue['armed']), ('advised-override', True), log)
        self.assertIn('<!-- ai-sdlc-advised-override: pom.xml io.opentelemetry:opentelemetry-bom:1.67.0 -->',
                      issue['body'])
        self.assertIn('| `io.opentelemetry:opentelemetry-api` | medium | 1.57.0 | 1.67.0 | 1.57.0 | 1.67.0 |', issue['body'])
        self.assertIn('ai-sdlc:shadow', issue['labels'])
        self.assertEqual([(o['manifest'], o['bom'], o['version'], o['armed']) for o in plan['overrides']],
                         [('pom.xml', 'io.opentelemetry:opentelemetry-bom', '1.67.0', True)])

    def test_the_previous_catalog_version_is_not_what_the_bom_manages(self):
        """With 1.62.0 (the catalog before #1542) the BOM manages 1.57.0, not the stated version, so the
        finding stays on the per-package path and nothing is armed: the gap the live run found."""
        catalog = json.loads((SIM_DIR / 'catalog.json').read_text())
        catalog['advisories'][0]['knownAffected'] = ['1.62.0']
        self.serve(catalog)
        plan, log = self.intake()
        self.assertEqual([i['armed'] for i in plan['issues']], [False])
        self.assertIn('manages io.opentelemetry:opentelemetry-api 1.57.0, not the installed 1.62.0', log)

    def test_a_contract_that_protects_pom_xml_files_it_unarmed(self):
        contract = json.loads((ROOT / 'examples' / 'otel-example-quarkus.project.json').read_text())
        contract['verification']['harnessGlobs'].append('pom.xml')
        path = self.tmp / 'protected.project.json'
        path.write_text(json.dumps(contract))
        plan, log = self.intake('--project-manifest', str(path), '--policy', self.compatible_policy())
        self.assertEqual([i['armed'] for i in plan['issues']], [False])
        self.assertIn('advised override not armed, the project contract protects the manifest', log)


def credential_document(repository=REPO, login='ai-sdlc-intake', token=ISSUES_TOKEN):
    """An installer-managed credential.json (tools/github_client.py) holding a fixture token."""
    return json.dumps({'version': 1, 'mode': 'gh-cli', 'host': 'github.com', 'repository': repository,
                       'actorID': 42, 'actorLogin': login, 'token': token}, sort_keys=True)


class Credentials(Fixture):
    def test_installer_managed_credential_documents_are_accepted_by_reference(self):
        """#1542: the CronJob mounts ai-sdlc-github-client and ai-sdlc-publication-client (credential.json);
        the trigger validates both and hands the intake their paths, never their contents."""
        read, write = self.tmp / 'github-client.json', self.tmp / 'publication-client.json'
        read.write_text(credential_document())
        write.write_text(credential_document())
        code, log, output = self.run_main('--token-file', str(read), '--issues-token-file', str(write),
                                          '--intake-login', 'ai-sdlc-intake', mode='create',
                                          github=self.no_issues())
        self.assertEqual(code, 0, output)
        [argv] = self.runs
        self.assertEqual(argv[argv.index('--token-file') + 1], str(read))
        self.assertEqual(argv[argv.index('--issues-token-file') + 1], str(write))
        text = (self.tmp / 'decisions.json').read_text() + output + ' '.join(argv)
        self.assertNotIn(ISSUES_TOKEN, text)

    def test_the_read_credential_is_read_once(self):
        """The GitHub client is built from the validated snapshot: a second read could see a rotated
        document for another repository."""
        read = self.tmp / 'github-client.json'
        read.write_text(credential_document())
        real, seen = fetch.read_github_credential, []

        def counting(path, repository=None):
            seen.append(str(path))
            return real(path, repository)
        with mock.patch.object(fetch, 'read_github_credential', counting), \
                mock.patch.object(fetch, 'GitHub', side_effect=lambda token: self.no_issues()) as client:
            code, _, output = self.run_main('--token-file', str(read))
        self.assertEqual(code, 0, output)
        self.assertEqual(seen.count(str(read)), 1)
        client.assert_called_once_with(ISSUES_TOKEN)

    def no_issues(self):
        index = rootpom.tree_index(rootpom.ROOT_ONLY, REPO)
        patcher = mock.patch.object(fetch, 'repository_index', lambda client, repository, revision=None: index)
        patcher.start()
        self.addCleanup(patcher.stop)

        class Reader:
            def get_pages(self, path, max_pages=30):
                return []
        return Reader()

    def test_credential_documents_are_refused_before_any_request(self):
        cases = {'another repository': ('--token-file', credential_document(repository='os-santiago/other'),
                                        'scoped to os-santiago/other, not to the mapped repositories'),
                 'issues credential of another account': ('--issues-token-file', credential_document(login='someone'),
                                                          'another account than --intake-login'),
                 'not a credential document': ('--token-file', '{"token": "x"}', 'not an installer-managed')}
        for name, (flag, text, message) in cases.items():
            with self.subTest(name):
                path = self.tmp / 'credential.json'
                path.write_text(text)
                self.opener.requests.clear()
                extra = [flag, str(path), '--intake-login', 'ai-sdlc-intake']
                if flag == '--token-file':
                    extra += ['--issues-token-file', self.issues_token]
                code, _, output = self.run_main(*extra, mode='create')
                self.assertEqual(code, 1)
                self.assertIn(message, output)
                self.assertNotIn(ISSUES_TOKEN, output)
                self.assertEqual(self.opener.requests, [], 'refused before the feed or Ortelius is contacted')
                self.assertEqual(self.runs, [])

    def test_secrets_never_reach_the_log_or_output(self):
        code, log, output = self.run_main('--intake-login', 'ai-sdlc-intake', '--issues-token-file', self.issues_token,
                                          mode='create')
        self.assertEqual(code, 0, output)
        text = (self.tmp / 'decisions.json').read_text() + output
        for secret in (self.ortelius.password, self.ortelius.cookie, LW_TOKEN, ISSUES_TOKEN):
            self.assertNotIn(secret, text)
        for argv in self.runs:
            for secret in (self.ortelius.password, self.ortelius.cookie, LW_TOKEN, ISSUES_TOKEN):
                self.assertNotIn(secret, ' '.join(argv))

    def test_each_credential_goes_only_to_its_own_host(self):
        self.run_main()
        for request in self.opener.requests:
            host = request['url'].split('/')[2]
            headers = {k.lower(): v for k, v in request['headers'].items()}
            body = (request['body'] or b'').decode()
            if host == 'lightwell.test':
                self.assertEqual(headers.get('authorization'), 'Bearer ' + LW_TOKEN)
                self.assertNotIn('cookie', headers)
            else:
                self.assertEqual(host, 'ortelius.test')
                self.assertNotIn('authorization', headers)
                if request['url'].endswith('/auth/login'):
                    self.assertIn(self.ortelius.password, body)
                else:
                    self.assertNotIn(self.ortelius.password, body)
                    self.assertEqual(headers.get('cookie'), 'auth_token=' + self.ortelius.cookie)
        logins = [r for r in self.opener.requests if r['url'].endswith('/auth/login')]
        self.assertEqual(len(logins), 1)

    def test_wrong_ortelius_password_fails_without_echo(self):
        (self.tmp / 'ortelius-password').write_text('not-the-password\n')
        code, log, output = self.run_main()
        self.assertEqual(code, 1)
        self.assertIsNone(log)
        self.assertIn('Ortelius login on ortelius.test failed with HTTP 401', output)
        self.assertNotIn('not-the-password', output)
        self.assertFalse([r for r in self.opener.requests if urllib.parse.urlsplit(r['url']).hostname == 'lightwell.test'],
                         'no advisory is fetched before the inventory login succeeds')

    def test_wrong_lightwell_token_fails(self):
        (self.tmp / 'lw-token').write_text('wrong-token-0123456789abcdef\n')
        code, log, output = self.run_main()
        self.assertEqual(code, 1)
        self.assertIn('Advisory feed from lightwell.test failed with HTTP 401', output)
        self.assertNotIn('wrong-token-0123456789abcdef', output)

    def test_feed_entry_on_another_host_is_refused(self):
        feed = {'feed': {'entry': [{'id': 'LW-2026-0001', 'content': {'src': 'https://evil.test/a.json'}}]}}

        class Opener:
            requests = []

            def open(self, request, timeout=None):
                self.requests.append(request.full_url)
                return _Response(json.dumps(feed).encode())
        opener = Opener()
        with self.assertRaisesRegex(trigger.TriggerError, 'another host'):
            trigger.feed_entries(FEED, LW_TOKEN, opener)
        self.assertEqual(opener.requests, [FEED])

    def test_ortelius_plain_http_only_in_cluster(self):
        for url in ('http://ortelius.example.com', 'http://10.0.0.1:8080', 'https://user:pw@ortelius.test',
                    'https://ortelius.test/api', 'ftp://ortelius.test'):
            with self.subTest(url=url), self.assertRaises(ortelius_client.OrteliusError):
                ortelius_client.Ortelius(url)
        for url in ('http://ortelius.ortelius.svc.cluster.local:8080', 'http://ortelius.ortelius.svc:8080',
                    'http://127.0.0.1:3000', 'http://localhost:3000',
                    'https://ortelius.apps.example.com'):
            with self.subTest(url=url):
                ortelius_client.Ortelius(url)


class Mapping(unittest.TestCase):
    def write(self, tmp, **changes):
        shutil.copy(ROOT / 'examples' / 'otel-example-quarkus.project.json', tmp / 'otel-example-quarkus.project.json')
        shutil.copy(EXAMPLE_DIR / 'lightwell-policy.json', tmp / 'lightwell-policy.json')
        mapping = json.loads((EXAMPLE_DIR / 'mapping.json').read_text())
        mapping['components'][0].update(changes.pop('component', {}))
        mapping.update(changes)
        (tmp / 'mapping.json').write_text(json.dumps(mapping))
        return tmp / 'mapping.json'

    def test_example_mapping_loads(self):
        with tempfile.TemporaryDirectory() as tmp:
            mapping = trigger.load_mapping(self.write(Path(tmp)))
        self.assertEqual(list(mapping['components']), [RELEASE])
        self.assertEqual(mapping['environments'], ['production', 'staging'])

    def test_refusals(self):
        cases = {
            'repository mismatch': {'component': {'repository': 'os-santiago/quarkus-super-heroes'}},
            'module escapes': {'component': {'module': '../x'}},
            'missing manifest': {'component': {'projectManifest': 'nope.json'}},
            'bad release name': {'component': {'release': 'no-slash'}},
            'bad environment': {'environments': ['Production']},
            'empty components': {'components': []},
            'wrong schema': {'schema': 'something/v1'},
            'invalid policy': {'policy': 'otel-example-quarkus.project.json'},
        }
        for name, changes in cases.items():
            with self.subTest(name), tempfile.TemporaryDirectory() as tmp:
                with self.assertRaises(trigger.TriggerError):
                    trigger.load_mapping(self.write(Path(tmp), **changes))

    def test_duplicate_release_refused(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = self.write(Path(tmp))
            mapping = json.loads(path.read_text())
            mapping['components'].append(dict(mapping['components'][0]))
            path.write_text(json.dumps(mapping))
            with self.assertRaisesRegex(trigger.TriggerError, 'twice'):
                trigger.load_mapping(path)


class Matching(unittest.TestCase):
    ADVISORY = {'ids': ['CVE-2026-118259', 'GHSA-ccrj-gw8r-854m'],
                'packages': [{'name': 'io.opentelemetry:opentelemetry-api',
                              'purl': 'pkg:maven/io.opentelemetry/opentelemetry-api',
                              'affected': ['1.57.0'], 'fixed': ['1.67.0']}]}

    def endpoints(self, *vulnerabilities):
        return [{'name': 'o/a', 'version': '1', 'record': {}, 'endpoints': [('c/ns', 'production')],
                 'vulnerabilities': list(vulnerabilities)}]

    def test_matching_release_without_endpoint_is_not_deployed(self):
        [row] = trigger.exposures(self.ADVISORY, [dict(self.endpoints(OTEL_VULN)[0], endpoints=[])])
        self.assertIsNone(row['endpoint'])

    def test_purl_forms(self):
        self.assertEqual(trigger.split_purl('pkg:maven/io.opentelemetry/opentelemetry-api@1.57.0?type=jar'),
                         ('pkg:maven/io.opentelemetry/opentelemetry-api', '1.57.0'))
        self.assertEqual(trigger.split_purl('pkg:maven/g/a'), ('pkg:maven/g/a', None))
        self.assertEqual(trigger.split_purl('not a purl'), (None, None))
        self.assertEqual(trigger.split_purl(None), (None, None))

    def test_purl_grammar_is_validated_completely(self):
        valid = {
            'pkg:maven/io.opentelemetry/opentelemetry-api@1.57.0':
                ('pkg:maven/io.opentelemetry/opentelemetry-api', '1.57.0'),
            'pkg:maven/io.opentelemetry/opentelemetry-api@1.57.0?classifier=sources&type=jar#src/main':
                ('pkg:maven/io.opentelemetry/opentelemetry-api', '1.57.0'),
            'pkg:MAVEN/g/a@1': ('pkg:maven/g/a', '1'),
            'pkg:maven/org.example/na%20me@1.0%2Bb1': ('pkg:maven/org.example/na me', '1.0+b1'),
            'pkg:npm/%40scope/name@1.0.0': ('pkg:npm/@scope/name', '1.0.0'),
            'pkg:generic/name': ('pkg:generic/name', None),
        }
        for purl, expected in valid.items():
            with self.subTest(purl=purl):
                self.assertEqual(trigger.split_purl(purl), expected)
        invalid = [
            'pkg:maven/io.opentelemetry/opentelemetry-api@1.57.0?bad qualifier',
            'pkg:maven//', 'pkg:maven/', 'pkg:/g/a', 'pkg:1maven/g/a', 'pkg:maven/g//a', 'pkg:maven/g/a@',
            'pkg:maven/g/a@1?', 'pkg:maven/g/a@1?type', 'pkg:maven/g/a@1?type=', 'pkg:maven/g/a@1?Type=jar',
            'pkg:maven/g/a@1?1type=jar', 'pkg:maven/g/a@1?type=jar&type=war', 'pkg:maven/g/a@1#../x',
            'pkg:maven/g/a@1#', 'pkg:maven/g/a@1%zz', 'pkg:maven/g a/b', 'pkg:maven/a', 'maven/g/a@1',
            'pkg:maven/g/a@1?type=j ar', 'pkg:maven/g/a@1 ',
        ]
        for purl in invalid + traversal_purls():
            with self.subTest(purl=purl):
                self.assertEqual(trigger.split_purl(purl), (None, None))
        self.assertEqual(len(DOT_SEGMENTS), 12)
        # Decoded exactly once: %252e is the literal text "%2e", a valid (odd) segment, not a dot.
        self.assertEqual(trigger.split_purl(OTEL_PURL + '#%252e/x'),
                         ('pkg:maven/io.opentelemetry/opentelemetry-api', '1.57.0'))

    def test_same_id_on_another_package_does_not_match(self):
        vulnerability = dict(OTEL_VULN, full_purl='pkg:maven/io.opentelemetry/opentelemetry-sdk@1.57.0')
        self.assertEqual(trigger.exposures(self.ADVISORY, self.endpoints(vulnerability)), [])

    def test_fixed_version_of_the_package_does_not_match_by_purl(self):
        vulnerability = dict(OTEL_VULN, cve_id='OTHER-1', aliases=[],
                             full_purl='pkg:maven/io.opentelemetry/opentelemetry-api@1.67.0')
        self.assertEqual(trigger.exposures(self.ADVISORY, self.endpoints(vulnerability)), [])

    def test_alias_case_and_duplicates(self):
        rows = trigger.exposures(self.ADVISORY, self.endpoints(OTEL_VULN, OTEL_VULN, dict(OTEL_VULN, aliases=None)))
        self.assertEqual(len(rows), 1)


class Example(unittest.TestCase):
    def test_configmap_script_ships_every_local_module_the_trigger_imports(self):
        import ast
        import re
        needed, pending = set(), ['remediation_trigger', 'vulnerability_intake']  # the intake runs as a subprocess
        while pending:
            name = pending.pop()
            if name in needed:
                continue
            needed.add(name)
            tree = ast.parse((ROOT / 'tools' / f'{name}.py').read_text())
            for node in ast.walk(tree):
                names = ([a.name for a in node.names] if isinstance(node, ast.Import)
                         else [node.module] if isinstance(node, ast.ImportFrom) and node.module else [])
                pending += [n for n in names if (ROOT / 'tools' / f'{n}.py').is_file()]
        script = (EXAMPLE_DIR / 'create-configmaps.sh').read_text()
        shipped = set(re.findall(r'--from-file=tools/([a-z_]+)\.py', script))
        self.assertEqual(shipped, needed)

    def test_cronjob_starts_suspended_in_plan_mode(self):
        try:
            import yaml
        except ImportError:
            self.skipTest('PyYAML is not installed')
        documents = [d for d in yaml.safe_load_all((EXAMPLE_DIR / 'cronjob.yaml').read_text()) if d]
        self.assertEqual(sorted(d['kind'] for d in documents), ['CronJob', 'NetworkPolicy'])
        [cronjob] = [d for d in documents if d['kind'] == 'CronJob']
        self.assertIs(cronjob['spec']['suspend'], True)
        self.assertEqual(cronjob['spec']['concurrencyPolicy'], 'Forbid')
        pod = cronjob['spec']['jobTemplate']['spec']['template']['spec']
        self.assertIs(pod['automountServiceAccountToken'], False)
        [container] = pod['containers']
        self.assertRegex(container['image'], r'@sha256:[0-9a-f]{64}$')
        args = container['args']
        self.assertEqual(args[args.index('--mode') + 1], 'plan')
        self.assertNotIn('--create', args)
        self.assertIs(container['securityContext']['readOnlyRootFilesystem'], True)
        mounts = {m['name']: m['mountPath'] for m in container['volumeMounts']}
        self.assertEqual(Path(args[args.index('--mapping') + 1]).parent, Path(mounts['config']))
        self.assertEqual(Path(container['command'][4]).parent, Path(mounts['code']))
        parsed = trigger.parser().parse_args(container['command'][5:] + args)
        self.assertEqual(parsed.ortelius_url, 'http://ortelius.ortelius.svc:8080')
        ortelius_client.validate_base_url(parsed.ortelius_url)
        # The installer-managed GitHub credentials, mounted by reference (credential.json, #1542).
        volumes = {v['name']: v for v in pod['volumes']}
        self.assertEqual(volumes['github']['secret']['secretName'], 'ai-sdlc-github-client')
        self.assertEqual(volumes['github']['secret']['items'], [{'key': 'credential.json', 'path': 'credential.json'}])
        self.assertEqual(Path(parsed.token_file), Path(mounts['github']) / 'credential.json')
        # The issues credential is mounted only for --mode create: in plan mode it is commented out.
        self.assertNotIn('github-issues', volumes)
        self.assertNotIn('github-issues', mounts)
        self.assertIsNone(parsed.issues_token_file)
        text = (EXAMPLE_DIR / 'cronjob.yaml').read_text()
        self.assertIn('#     secretName: ai-sdlc-publication-client', text)
        self.assertIn('# - /var/run/remediation-trigger/github-issues/credential.json', text)

    def test_configmap_script_uses_server_side_apply(self):
        """#1542: the code ConfigMap exceeds the 262,144-byte last-applied annotation of a client-side apply."""
        import re
        script = (EXAMPLE_DIR / 'create-configmaps.sh').read_text()
        applies = re.findall(r'kubectl apply[^\n]*', script)
        self.assertEqual(len(applies), 2)
        for line in applies:
            self.assertIn('--server-side', line)
            self.assertIn('--field-manager="$manager"', line)
        self.assertIn('manager=ai-sdlc-remediation-trigger', script)
        # Run it against a recording kubectl: --force-conflicts only with the explicit --take-over opt-in.
        import os
        import subprocess
        with tempfile.TemporaryDirectory() as tmp:
            bin_dir, log = Path(tmp) / 'bin', Path(tmp) / 'kubectl.log'
            bin_dir.mkdir()
            fake = bin_dir / 'kubectl'
            fake.write_text('#!/bin/sh\nprintf "%s\\n" "$*" >> "$KUBECTL_LOG"\ncat > /dev/null\n')
            fake.chmod(0o755)
            env = dict(os.environ, PATH=f'{bin_dir}:{os.environ["PATH"]}', KUBECTL_LOG=str(log))
            for argv, forced in ((['ns-a'], False), (['--take-over', 'ns-a'], True)):
                log.write_text('')
                done = subprocess.run(['sh', str(EXAMPLE_DIR / 'create-configmaps.sh'), *argv], cwd=ROOT, env=env,
                                      stdin=subprocess.DEVNULL,
                                      capture_output=True, text=True, check=False)
                self.assertEqual(done.returncode, 0, done.stderr)
                calls = [line for line in log.read_text().splitlines() if line.startswith('apply')]
                self.assertEqual(len(calls), 2)
                for call in calls:
                    self.assertIn('--server-side --field-manager=ai-sdlc-remediation-trigger', call)
                    self.assertEqual('--force-conflicts' in call, forced)
            done = subprocess.run(['sh', str(EXAMPLE_DIR / 'create-configmaps.sh'), '--force', 'ns-a'], cwd=ROOT,
                                  env=env, stdin=subprocess.DEVNULL, capture_output=True, text=True, check=False)
            self.assertEqual(done.returncode, 2)
        shipped = re.findall(r'--from-file=(tools/[a-z_]+\.py)', script)
        size = sum((ROOT / path).stat().st_size for path in shipped)
        self.assertGreater(size, 262144, 'the reason for server-side apply still holds')


class _Response(io.BytesIO):
    status = 200

    def __init__(self, body):
        super().__init__(body)
        self.headers = {'Content-Length': str(len(body))}

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


def _request(url, token):
    import urllib.request
    return urllib.request.Request(url, headers={'Authorization': 'Bearer ' + token})


if __name__ == '__main__':
    unittest.main()
