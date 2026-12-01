#!/usr/bin/env python3
"""Per-run evaluation repositories, created from the corpus baseline tags.

Subcommands (standard library plus the gh and git CLIs):

  create   Clone a corpus repository at its baseline tag (eval-v1), publish it
           as a new public repository os-santiago/ai-sdlc-eval-<role>-<runid>
           whose main is exactly the baseline commit, create the intake label
           and write the filled project manifest (and, for java, the Tekton
           catalog that fills its Maven cache).
  install  Run the installer with a filled manifest and complete its two-pass
           merge-ruleset step: when the first pass stops with "Set
           merge.rulesetID to N", confirm ruleset N on GitHub, write it into
           the manifest and run the same command again.
  delete   Delete a per-run repository. Only names matching
           ai-sdlc-eval-<role>-<runid> are accepted, and only with --yes.

See tools/evaluation/corpus/v1/manifests/README.md.
"""
import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent.parent
MANIFESTS = HERE / 'corpus' / 'v1' / 'manifests'
TEKTON_CATALOG = ROOT / 'runtime' / 'k8s' / 'deploy' / 'tekton-ci' / 'projects' / 'quarkus-super-heroes.json'

OWNER = 'os-santiago'
PREFIX = 'ai-sdlc-eval-'
BASELINE = 'eval-v1'
SOURCES = {
    'go': 'os-santiago/ai-sdlc-sample',
    'python': 'os-santiago/ai-sdlc-sample-python',
    'java': 'os-santiago/quarkus-super-heroes',
}
LABEL = 'ai-sdlc:shadow'
LABEL_COLOR = '5319e7'
LABEL_DESCRIPTION = 'ai-sdlc intake trigger (evaluation run)'
# The installer's merge rule (tools/project_install.py MERGE_NAME).
MERGE_NAME = 'AI-SDLC low-risk merge protection'
# A valid placeholder: the installer's first pass validates the manifest
# before any remote effect, and refuses rulesetID values below 1.
FIRST_PASS_RULESET_ID = 1
REPOSITORY_PLACEHOLDER = '${REPOSITORY}'
RULESET_PLACEHOLDER = '${RULESET_ID}'
RUN_ID = re.compile(r'[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?')
EVAL_REPOSITORY = re.compile(r'(?P<owner>[a-z0-9][a-z0-9-]{0,38})/' + re.escape(PREFIX)
                             + r'(?P<role>go|python|java)-(?P<run>[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?)')
RULESET_HINT = re.compile(r'Set merge\.rulesetID to (\d+) in the project manifest')
# Java evaluations run without external review repair (#919): an external
# reviewer's comments are not part of the reproducible baseline.
JAVA_REFUSED_FLAGS = ('--external-review-repair', '--external-review-actor')


def run(argv, check=True, **kwargs):
    """Run a command; tests replace this."""
    return subprocess.run(argv, check=check, text=True, **kwargs)


def repository_name(role, run_id, owner=OWNER):
    if role not in SOURCES:
        raise ValueError('Unknown role %r; expected one of %s' % (role, ', '.join(sorted(SOURCES))))
    if not RUN_ID.fullmatch(run_id or ''):
        raise ValueError('Run ID must be 1-32 lowercase letters, digits or inner hyphens')
    repository = '%s/%s%s-%s' % (owner, PREFIX, role, run_id)
    if not EVAL_REPOSITORY.fullmatch(repository):
        raise ValueError('Not an evaluation repository name: ' + repository)
    return repository


def evaluation_repository(repository):
    """Return the role of an ai-sdlc-eval-<role>-<runid> repository, or refuse."""
    match = EVAL_REPOSITORY.fullmatch(repository or '')
    if not match:
        raise ValueError('Refusing %r: only %s<role>-<runid> repositories (owner/name, lowercase) are handled'
                         % (repository, PREFIX))
    return match['role']


def fill(template, repository, ruleset_id=FIRST_PASS_RULESET_ID):
    """Fill a manifest template's two placeholders; refuse anything else left."""
    manifest = json.loads(json.dumps(template))
    if manifest.get('repository') != REPOSITORY_PLACEHOLDER or manifest.get('merge', {}).get('rulesetID') != RULESET_PLACEHOLDER:
        raise ValueError('Template must hold the repository and merge.rulesetID placeholders')
    if type(ruleset_id) is not int or not 0 < ruleset_id < 2 ** 31:
        raise ValueError('rulesetID must be a positive 32-bit integer')
    manifest['repository'] = repository
    manifest['merge']['rulesetID'] = ruleset_id
    if '${' in json.dumps(manifest):
        raise ValueError('Template holds an unknown placeholder')
    return manifest


def load_template(role):
    return json.loads((MANIFESTS / (role + '.project.json')).read_text())


def tekton_catalog(repository):
    """The quarkus-super-heroes Tekton catalog bound to the per-run repository.

    tools/tekton_ci_run.py refuses a --repository that differs from the
    catalog's, so a per-run Java repository needs its own copy to fill its
    Maven cache with maven-dependencies.
    """
    catalog = json.loads(TEKTON_CATALOG.read_text())
    if catalog.get('repository') != SOURCES['java']:
        raise ValueError('Unexpected Tekton catalog repository')
    catalog['repository'] = repository
    return catalog


def write_json(path, value):
    """Write atomically, so an interrupted write never leaves half a manifest."""
    path = Path(path)
    descriptor, temporary = tempfile.mkstemp(dir=path.parent, prefix='.' + path.name + '.')
    try:
        with os.fdopen(descriptor, 'w') as target:
            target.write(json.dumps(value, indent=2) + '\n')
        os.replace(temporary, path)
    except BaseException:
        os.unlink(temporary)
        raise


def repository_exists(repository):
    result = run(['gh', 'repo', 'view', repository, '--json', 'name'], check=False, capture_output=True)
    return result.returncode == 0


def create(role, run_id, work_dir, owner=OWNER, baseline=BASELINE, manifest_out=None):
    repository = repository_name(role, run_id, owner)
    source = SOURCES[role]
    work_dir = Path(work_dir)
    checkout = work_dir / repository.split('/', 1)[1]
    if checkout.exists():
        raise ValueError('Checkout directory already exists: %s' % checkout)
    manifest_path = Path(manifest_out) if manifest_out else work_dir / (checkout.name + '.project.json')
    if manifest_path.exists():
        raise ValueError('Manifest already exists: %s' % manifest_path)
    # Fill before any remote effect, so a broken template changes nothing.
    manifest = fill(load_template(role), repository)
    catalog = tekton_catalog(repository) if role == 'java' else None
    if repository_exists(repository):
        raise ValueError('%s already exists; per-run repositories are created fresh (delete it first)' % repository)
    work_dir.mkdir(parents=True, exist_ok=True)
    run(['git', 'clone', '--quiet', '--branch', baseline, '--single-branch', '--no-tags',
         'https://github.com/%s.git' % source, str(checkout)])
    git = ['git', '-C', str(checkout)]
    commit = run(git + ['rev-parse', 'HEAD'], capture_output=True).stdout.strip()
    tagged = run(git + ['ls-remote', '--', 'origin', 'refs/tags/%s^{}' % baseline], capture_output=True).stdout.split()
    if not tagged or tagged[0] != commit:
        raise ValueError('%s of %s is not an annotated tag on the cloned commit' % (baseline, source))
    tree = run(git + ['rev-parse', 'HEAD^{tree}'], capture_output=True).stdout.strip()
    # The clone is detached at the tag: main becomes exactly the baseline
    # commit, and gh adds its own origin.
    run(git + ['checkout', '--quiet', '-B', 'main'])
    run(git + ['remote', 'remove', 'origin'])
    run(['gh', 'repo', 'create', repository, '--public', '--source', str(checkout),
         '--remote', 'origin', '--push',
         '--description', 'ai-sdlc evaluation run %s (%s at %s); deletable' % (run_id, source, baseline)])
    remote = run(['gh', 'api', 'repos/%s/commits/main' % repository, '--jq', '.sha'], capture_output=True).stdout.strip()
    if remote != commit:
        raise ValueError('%s main is %s, expected the baseline commit %s' % (repository, remote, commit))
    run(['gh', 'label', 'create', LABEL, '--repo', repository, '--color', LABEL_COLOR,
         '--description', LABEL_DESCRIPTION, '--force'], capture_output=True)
    write_json(manifest_path, manifest)
    report = {'repository': repository, 'role': role, 'source': source, 'baseline': baseline,
              'commit': commit, 'tree': tree, 'label': LABEL, 'manifest': str(manifest_path),
              'seed': '--repository %s=%s' % (role, repository)}
    if catalog is not None:
        catalog_path = manifest_path.with_name(checkout.name + '.tekton-project.json')
        write_json(catalog_path, catalog)
        report['tektonProject'] = str(catalog_path)
    return report


def confirm_ruleset(repository, ruleset_id):
    """The installer's hint must name its merge rule on that repository."""
    listed = run(['gh', 'api', 'repos/%s/rulesets' % repository], capture_output=True).stdout
    for ruleset in json.loads(listed or '[]'):
        if ruleset.get('id') == ruleset_id and ruleset.get('name') == MERGE_NAME:
            return
    raise ValueError('Ruleset %d named %r not found on %s; not writing it' % (ruleset_id, MERGE_NAME, repository))


def run_installer(argv):
    """Run the installer, passing its output through; return (code, stderr)."""
    process = subprocess.Popen(argv, stderr=subprocess.PIPE, text=True)
    lines = []
    for line in process.stderr:
        sys.stderr.write(line)
        lines.append(line)
    return process.wait(), ''.join(lines)


def install(manifest_path, installer, installer_args, runner=None):
    runner = runner or run_installer
    manifest_path = Path(manifest_path)
    manifest = json.loads(manifest_path.read_text())
    repository = manifest.get('repository')
    role = evaluation_repository(repository)
    for flag in ('--repository', '--project-manifest'):
        if any(arg == flag or arg.startswith(flag + '=') for arg in installer_args):
            raise ValueError('%s comes from the manifest; do not pass it' % flag)
    if role == 'java':
        for flag in JAVA_REFUSED_FLAGS:
            if any(arg == flag or arg.startswith(flag + '=') for arg in installer_args):
                raise ValueError('Java evaluation runs use no external review repair; drop %s' % flag)
    argv = [str(installer)] + list(installer_args) + ['--repository', repository,
                                                      '--project-manifest', str(manifest_path)]
    code, stderr = runner(argv)
    if code == 0:
        return {'repository': repository, 'passes': 1, 'rulesetID': manifest['merge']['rulesetID']}
    hints = RULESET_HINT.findall(stderr)
    if len(set(hints)) != 1:
        raise ValueError('Installer first pass failed (exit %d) without a merge.rulesetID hint' % code)
    ruleset_id = int(hints[0])
    if ruleset_id == manifest['merge']['rulesetID']:
        raise ValueError('Installer asked for the rulesetID the manifest already has')
    confirm_ruleset(repository, ruleset_id)
    manifest['merge']['rulesetID'] = ruleset_id
    write_json(manifest_path, manifest)
    code, _ = runner(argv)
    if code != 0:
        raise ValueError('Installer second pass failed (exit %d); merge.rulesetID is %d' % (code, ruleset_id))
    return {'repository': repository, 'passes': 2, 'rulesetID': ruleset_id}


def delete(repository, yes):
    evaluation_repository(repository)
    if not yes:
        raise ValueError('Deleting %s needs --yes' % repository)
    run(['gh', 'repo', 'delete', repository, '--yes'])
    return {'deleted': repository}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest='command', required=True)
    create_parser = commands.add_parser('create', help='Create a per-run repository from the baseline tag')
    create_parser.add_argument('--role', required=True, choices=sorted(SOURCES))
    create_parser.add_argument('--run-id', required=True, help='1-32 lowercase letters, digits or inner hyphens')
    create_parser.add_argument('--work-dir', required=True, type=Path, help='Directory for the clone and the filled files')
    create_parser.add_argument('--manifest-out', type=Path, help='Filled manifest path (default: <work-dir>/<name>.project.json)')
    create_parser.add_argument('--owner', default=OWNER)
    create_parser.add_argument('--baseline', default=BASELINE)
    install_parser = commands.add_parser('install', help='Install with the two-pass merge-ruleset step automated',
                                         description='Arguments after -- go to the installer, without --repository '
                                                     'and --project-manifest (both come from the manifest).')
    install_parser.add_argument('--manifest', required=True, type=Path, help='Filled manifest from create')
    install_parser.add_argument('--installer', default=str(ROOT / 'install.sh'))
    install_parser.add_argument('installer_args', nargs=argparse.REMAINDER)
    delete_parser = commands.add_parser('delete', help='Delete a per-run repository')
    delete_parser.add_argument('--repository', required=True, help='owner/ai-sdlc-eval-<role>-<runid>')
    delete_parser.add_argument('--yes', action='store_true', help='Confirm the deletion')
    args = parser.parse_args(argv)
    if args.command == 'create':
        report = create(args.role, args.run_id, args.work_dir, args.owner, args.baseline, args.manifest_out)
    elif args.command == 'install':
        extra = args.installer_args[1:] if args.installer_args[:1] == ['--'] else args.installer_args
        report = install(args.manifest, args.installer, extra)
    else:
        report = delete(args.repository, args.yes)
    print(json.dumps(report, indent=2))
    return 0


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (ValueError, OSError, subprocess.CalledProcessError) as error:
        print('eval_repos: ' + str(error), file=sys.stderr)
        sys.exit(1)
