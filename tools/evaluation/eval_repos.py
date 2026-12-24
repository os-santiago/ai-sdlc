#!/usr/bin/env python3
"""Per-run evaluation repositories, created from the corpus baseline tags.

Subcommands (standard library plus the gh and git CLIs):

  create   Clone a corpus repository at its baseline tag (eval-v1), refuse it
           unless the tag names the commit the corpus pins (corpus.json
           `baselines`, or --commit for an unpinned tag), publish it
           as a new public repository os-santiago/ai-sdlc-eval-<role>-<runid>
           whose main is the baseline commit (for java, plus one commit that
           removes Dependabot and secret-inheriting workflows), mark it with
           the kit's description and topic, check that Actions are enabled,
           create the intake label and write the filled project manifest (and,
           for java, the Tekton catalog that fills its Maven cache). A failure
           after the repository exists deletes it through the guarded delete.
  install  Run the installer with a filled manifest and complete its two-pass
           merge-ruleset step (the hint appears only with --merge): when the first pass stops with "Set
           merge.rulesetID to N", confirm ruleset N on GitHub, write it into
           the manifest and run the same command again.
  delete   Delete a per-run repository, only with --yes, only for an
           ai-sdlc-eval-<role>-<runid> name under the expected owner that
           GitHub resolves to exactly that name (no rename redirect), that is
           not a fork and that carries the kit's description and topic. The
           delete names the checked repository's numeric id, so a rename
           between the check and the delete cannot redirect it, and the id
           must then be gone (HTTP 404).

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
sys.path.insert(0, str(HERE))
import evalcorpus  # noqa: E402

ROOT = HERE.parent.parent
MANIFESTS = HERE / 'corpus' / 'v1' / 'manifests'
CORPUS = HERE / 'corpus' / 'v1' / 'corpus.json'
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
MANIFEST_FLAGS = ('--repository', '--project-manifest')
# The kit's marker on every repository it creates; delete requires both.
DESCRIPTION_MARKER = 'ai-sdlc evaluation run '
TOPIC = 'ai-sdlc-eval'
# A Java copy is no longer a fork, so these baseline files would start
# Dependabot version updates, its auto-merge, and a star-triggered workflow
# that inherits secrets. The kit removes them in the copy only, in one commit
# on top of the baseline (never on the baseline repository).
JAVA_COPY_REMOVALS = ('.github/dependabot.yml', '.github/workflows/dependabot-automerge.yml',
                      '.github/workflows/quarkus-snapshot.yaml')
KIT_IDENTITY = ['-c', 'user.name=ai-sdlc evaluation kit', '-c', 'user.email=noreply@ai-sdlc.invalid']


def run(argv, check=True, **kwargs):
    """Run a command; tests replace this.

    A command whose output is not captured writes its stdout to stderr, so
    tool chatter (for example the URL `gh repo create` prints) never mixes
    into the single JSON document this script writes on stdout.
    """
    if not kwargs.get('capture_output') and 'stdout' not in kwargs:
        kwargs['stdout'] = 2  # the stderr file descriptor, even if sys.stderr is replaced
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


def expected_commit(role, baseline, commit=None):
    """The commit the baseline tag must name: --commit, else the corpus pin.
    Refuses a --commit that contradicts the pin and a tag with neither, so
    every per-run repository starts from a known commit."""
    if commit is not None and not evalcorpus.COMMIT.match(commit):
        raise ValueError('--commit must be a full 40-character lowercase SHA-1')
    pinned = evalcorpus.pinned_commit(evalcorpus.load(CORPUS), role, baseline)
    if commit is not None and pinned is not None and commit != pinned:
        raise ValueError('--commit %s contradicts the corpus pin %s for %s %s' % (commit, pinned, role, baseline))
    expected = commit or pinned
    if expected is None:
        raise ValueError('The corpus pins no commit for %s at %s; pass --commit with the commit it must name' % (role, baseline))
    return expected


def repository_exists(repository):
    result = run(['gh', 'repo', 'view', repository, '--json', 'name'], check=False, capture_output=True)
    return result.returncode == 0


def passed_flag(installer_args, flag):
    """Whether an argument names flag, in full or as an argparse abbreviation.

    The installer's argparse accepts any unique prefix (allow_abbrev), so an
    exact comparison would let --external-review-rep through. A prefix that
    also matches another installer option is ambiguous there and fails anyway.
    """
    for arg in installer_args:
        name = arg.split('=', 1)[0]
        if name.startswith('--') and len(name) > 2 and flag.startswith(name):
            return True
    return False


def java_copy(git, checkout):
    """Commit the removal of JAVA_COPY_REMOVALS on the copy's main."""
    present = [path for path in JAVA_COPY_REMOVALS if (Path(checkout) / path).is_file()]
    if not present:
        # Visible, never silent: a baseline without these files needs no
        # commit, but a renamed file would escape the removal.
        print('eval_repos: the Java copy removes nothing; none of %s is in the baseline' % ', '.join(JAVA_COPY_REMOVALS),
              file=sys.stderr)
    if present:
        run(git + ['rm', '--quiet', '--'] + present)
        run(git + KIT_IDENTITY + ['commit', '--quiet', '-m',
                                  'Disable Dependabot and secret-inheriting workflows in this evaluation copy',
                                  '-m', 'Removed: ' + ', '.join(present)])
    return present


def create(role, run_id, work_dir, owner=OWNER, baseline=BASELINE, manifest_out=None, commit=None):
    repository = repository_name(role, run_id, owner)
    expected = expected_commit(role, baseline, commit)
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
    # Before any remote effect: a moved tag would start the run from other code.
    if commit != expected:
        raise ValueError('%s of %s names %s, but the corpus pins %s: the tag moved; nothing was created'
                         % (baseline, source, commit, expected))
    tree = run(git + ['rev-parse', 'HEAD^{tree}'], capture_output=True).stdout.strip()
    # The clone is detached at the tag: main becomes exactly the baseline
    # commit (plus, for java, one commit removing JAVA_COPY_REMOVALS).
    run(git + ['checkout', '--quiet', '-B', 'main'])
    run(git + ['remote', 'remove', 'origin'])
    removed = java_copy(git, checkout) if role == 'java' else []
    head = run(git + ['rev-parse', 'HEAD'], capture_output=True).stdout.strip()
    if removed and run(git + ['rev-parse', 'HEAD^'], capture_output=True).stdout.strip() != commit:
        raise ValueError('The copy commit is not directly on the baseline commit')
    # The tree the copy's main holds: the baseline tree unless the copy commit changed it.
    head_tree = run(git + ['rev-parse', 'HEAD^{tree}'], capture_output=True).stdout.strip() if removed else tree
    # Create the empty repository with the kit's marker first, then push, so
    # a failed push leaves a repository the guarded delete accepts. The
    # create stays outside the cleanup: when it fails (for example the name
    # was taken meanwhile), nothing of this run exists to delete.
    run(['gh', 'repo', 'create', repository, '--public',
         '--description', '%s%s (%s at %s); deletable' % (DESCRIPTION_MARKER, run_id, source, baseline)])
    try:
        run(['gh', 'repo', 'edit', repository, '--add-topic', TOPIC])
        run(git + ['remote', 'add', 'origin', 'https://github.com/%s.git' % repository])
        run(git + ['push', '--quiet', 'origin', 'main'])
        remote = run(['gh', 'api', 'repos/%s/commits/main' % repository, '--jq', '.sha'], capture_output=True).stdout.strip()
        if remote != head:
            raise ValueError('%s main is %s, expected %s' % (repository, remote, head))
        enabled = run(['gh', 'api', 'repos/%s/actions/permissions' % repository, '--jq', '.enabled'],
                      capture_output=True).stdout.strip()
        if enabled != 'true':
            raise ValueError('GitHub Actions are not enabled on %s, so CI cannot produce the required check' % repository)
        run(['gh', 'label', 'create', LABEL, '--repo', repository, '--color', LABEL_COLOR,
             '--description', LABEL_DESCRIPTION, '--force'], capture_output=True)
    except (ValueError, OSError, subprocess.CalledProcessError) as error:
        try:
            delete(repository, True, owner)
        except (ValueError, OSError, subprocess.CalledProcessError) as cleanup:
            raise ValueError('%s; the half-created repository was NOT deleted (%s): review it, then run '
                             '"gh repo delete %s --yes"' % (error, cleanup, repository)) from error
        raise ValueError('%s; the half-created repository %s was deleted' % (error, repository)) from error
    write_json(manifest_path, manifest)
    report = {'repository': repository, 'role': role, 'source': source, 'baseline': baseline,
              'commit': commit, 'tree': tree, 'head': head, 'headTree': head_tree, 'label': LABEL, 'manifest': str(manifest_path),
              'seed': '--repository %s=%s' % (role, repository)}
    if removed:
        report['removed'] = removed
    if catalog is not None:
        catalog_path = manifest_path.with_name(checkout.name + '.tekton-project.json')
        write_json(catalog_path, catalog)
        report['tektonProject'] = str(catalog_path)
    return report


def confirm_ruleset(repository, ruleset_id):
    """The installer's hint must name its merge rule on that repository."""
    listed = run(['gh', 'api', '--paginate', 'repos/%s/rulesets' % repository, '--jq', '.[]'],
                 capture_output=True).stdout
    for line in listed.splitlines():
        ruleset = json.loads(line) if line.strip() else {}
        if (ruleset.get('id') == ruleset_id and ruleset.get('name') == MERGE_NAME
                and ruleset.get('source') == repository and ruleset.get('source_type') == 'Repository'):
            return
    raise ValueError('Ruleset %d named %r not found on %s; not writing it' % (ruleset_id, MERGE_NAME, repository))


def run_installer(argv):
    """Run the installer, passing its output through; return (code, stderr)."""
    process = subprocess.Popen(argv, stdout=2, stderr=subprocess.PIPE, text=True)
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
    for flag in MANIFEST_FLAGS:
        if passed_flag(installer_args, flag):
            raise ValueError('%s comes from the manifest; do not pass it' % flag)
    if role == 'java':
        for flag in JAVA_REFUSED_FLAGS:
            if passed_flag(installer_args, flag):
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


def delete(repository, yes, owner=OWNER):
    """Delete a repository this kit created, and nothing else.

    GitHub redirects a renamed repository's old name, so the name alone is not
    enough: the live repository must report exactly that name, be owned by
    owner, not be a fork, and carry the kit's description marker and topic.
    """
    evaluation_repository(repository)
    if repository.split('/', 1)[0] != owner:
        raise ValueError('Refusing %s: owner is not %s (pass --owner to override)' % (repository, owner))
    if not yes:
        raise ValueError('Deleting %s needs --yes' % repository)
    live = json.loads(run(['gh', 'api', 'repos/%s' % repository], capture_output=True).stdout or '{}')
    if live.get('full_name') != repository:
        raise ValueError('Refusing %s: GitHub resolves it to %r (renamed or redirected)' % (repository, live.get('full_name')))
    if live.get('fork') is not False:
        raise ValueError('Refusing %s: it is a fork or its fork status is unknown' % repository)
    if (not str(live.get('description') or '').startswith(DESCRIPTION_MARKER)
            or TOPIC not in (live.get('topics') or [])):
        raise ValueError('Refusing %s: it lacks the kit marker (description %r and topic %r)'
                         % (repository, DESCRIPTION_MARKER, TOPIC))
    repository_id = live.get('id')
    if type(repository_id) is not int or repository_id <= 0:
        raise ValueError('Refusing %s: GitHub reports no repository id (%r)' % (repository, repository_id))
    # By id: a rename after the checks cannot point the delete elsewhere.
    run(['gh', 'api', '-X', 'DELETE', 'repositories/%d' % repository_id], capture_output=True)
    gone = run(['gh', 'api', 'repositories/%d' % repository_id], check=False, capture_output=True)
    if gone.returncode == 0 or 'HTTP 404' not in (gone.stderr or ''):
        raise ValueError('%s (id %d) is not confirmed deleted: reading it back did not answer HTTP 404; check it by hand'
                         % (repository, repository_id))
    return {'deleted': repository, 'id': repository_id}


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
    create_parser.add_argument('--commit', help='Commit the baseline tag must name (default: the corpus pin; required for an unpinned tag)')
    install_parser = commands.add_parser('install', help='Install with the two-pass merge-ruleset step automated',
                                         description='Arguments after -- go to the installer, without --repository '
                                                     'and --project-manifest (both come from the manifest).')
    install_parser.add_argument('--manifest', required=True, type=Path, help='Filled manifest from create')
    install_parser.add_argument('--installer', default=str(ROOT / 'install.sh'))
    install_parser.add_argument('installer_args', nargs=argparse.REMAINDER)
    delete_parser = commands.add_parser('delete', help='Delete a per-run repository')
    delete_parser.add_argument('--repository', required=True, help='owner/ai-sdlc-eval-<role>-<runid>')
    delete_parser.add_argument('--yes', action='store_true', help='Confirm the deletion')
    delete_parser.add_argument('--owner', default=OWNER, help='Expected owner (default %(default)s)')
    args = parser.parse_args(argv)
    if args.command == 'create':
        report = create(args.role, args.run_id, args.work_dir, args.owner, args.baseline, args.manifest_out, args.commit)
    elif args.command == 'install':
        extra = args.installer_args[1:] if args.installer_args[:1] == ['--'] else args.installer_args
        report = install(args.manifest, args.installer, extra)
    else:
        report = delete(args.repository, args.yes, args.owner)
    print(json.dumps(report, indent=2))
    return 0


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (ValueError, OSError, subprocess.CalledProcessError) as error:
        print('eval_repos: ' + str(error), file=sys.stderr)
        sys.exit(1)
