#!/usr/bin/env python3
"""Publish a delivered component version and its CycloneDX SBOM to Ortelius, and record its deployment.

Operator tool for the inventory-driven remediation demo
(docs/operations/inventory-driven-remediation.md): it publishes what runs in
an environment today, until the delivery controller publishes every delivered
image's SBOM itself (epic "Delivery: SBOM per delivered image and inventory
publication"). Two Ortelius v12 calls:

  GET  /api/v1/releases/exists?contentsha=<image digest>   200: already published, skip the POST
  POST /api/v1/releases  {name, version, gitcommit, org, projecttype: docker, dockersha, sbom: {content}}
  POST /api/v1/sync      {endpoint_name, endpoint: {name, endpoint_type, environment, org},
                          releases: [{release: {name, version, projecttype, gitcommit, dockersha}}]}

Two Ortelius v12 behaviours shape this: re-posting an existing release with
the identical SBOM deletes its SBOM and CVE links (hence the existence check),
and a sync whose release lacks the content SHA fields creates a second,
SBOM-less copy of the release.

--replace-sbom replaces the SBOM of a release that is already published (for
example after correcting its Maven coordinates). Ortelius v12 replaces the
SBOM link and rebuilds the CVE links when the re-posted SBOM differs, so the
tool reads the stored SBOM first and posts only when all of this holds:

  GET  /api/v1/releases/exists?contentsha=<image digest>   must answer 200
  POST /api/v1/graphql  release(name, version) { git_commit docker_sha sbom { contentsha content } }
       the release exists with this --image-digest and --commit and has an SBOM,
       and the new SBOM differs from it (its ingest SHA-256 and its document,
       serialNumber and metadata.timestamp aside)

Anything else, including any read error, stops before the POST. It sends no
sync (the deployment is already recorded) and exits 3 on a refusal. After the
POST it reads the SBOM back and exits 1 unless it is the new one: Ortelius v12
has no conditional write, so concurrent replacements of one release cannot be
excluded, only detected. Run one replacement per release at a time.

The SBOM subject (metadata.component.version) is bound to the image: syft
v1.58.0 writes the digest of the scanned reference there (verified on a
registry image by index and by platform manifest digest). A subject that is a
sha256: digest other than --image-digest is refused; --replace-sbom requires
the subject to be exactly --image-digest.

The SBOM must be CycloneDX JSON (1.4 to 1.6) whose components carry purls,
because Ortelius links releases to OSV vulnerabilities by purl only. Inputs
are checked before any request: an invalid SBOM, version, commit or digest
makes no call. --dry-run prints the payload summary and calls nothing.

Ortelius accepts these writes without a login, and its login is not a
security boundary (hard-coded JWT key upstream): keep its API off any Route
and behind a NetworkPolicy. --ortelius-user/--ortelius-password-file log in
as a best effort. The password is never logged. Standard library only.
"""
import argparse
import datetime
import hashlib
import json
from pathlib import Path
import re
import sys

import ortelius_client

MAX_SBOM_BYTES = 32 * 1024 * 1024
SPEC_VERSIONS = ('1.4', '1.5', '1.6')
NAME = re.compile(r'([A-Za-z0-9][A-Za-z0-9_.-]{0,99})/([A-Za-z0-9][A-Za-z0-9_.-]{0,99})')
VERSION = re.compile(r'[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}')
COMMIT = re.compile(r'[0-9a-f]{40}')
DIGEST = re.compile(r'sha256:[0-9a-f]{64}')
IMAGE_REPOSITORY = re.compile(r'[a-z0-9][a-z0-9.-]{0,252}(?::[0-9]{1,5})?(?:/[a-z0-9][a-z0-9._-]{0,127}){1,8}')
REPOSITORY = re.compile(r'[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}')
ENDPOINT = re.compile(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,99}(?:/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}){1,4}')
ENVIRONMENT = re.compile(r'[a-z0-9][a-z0-9_.-]{0,31}')
ENDPOINT_TYPES = ('cluster', 'eks', 'gke', 'aks', 'ecs', 'fargate', 'ec2', 'lambda', 'edge', 'iot')
TIMESTAMP = re.compile(r'[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z')


class PublishError(ValueError):
    """An input is invalid; nothing was sent."""


class ReplaceRefused(RuntimeError):
    """--replace-sbom found a reason not to re-post the release; nothing was written."""


# SBOM fields that change on every syft run without changing the inventory.
VOLATILE_FIELDS = ('serialNumber', 'metadata.timestamp')


def read_sbom(path):
    """(CycloneDX document, component count, purl count, SHA-256) of an SBOM file."""
    try:
        raw = Path(path).read_bytes()
    except OSError:
        raise PublishError('The SBOM file is not readable') from None
    if len(raw) > MAX_SBOM_BYTES:
        raise PublishError('The SBOM exceeds the size bound')
    try:
        document = json.loads(raw.decode('utf-8'))
    except (ValueError, RecursionError):
        raise PublishError('The SBOM is not JSON') from None
    if not isinstance(document, dict) or document.get('bomFormat') != 'CycloneDX':
        raise PublishError('The SBOM is not CycloneDX JSON (bomFormat)')
    if document.get('specVersion') not in SPEC_VERSIONS:
        raise PublishError(f'The SBOM specVersion must be one of {", ".join(SPEC_VERSIONS)}')
    components = document.get('components')
    if not isinstance(components, list) or not components:
        raise PublishError('The SBOM lists no components')
    purls = [c.get('purl') for c in components if isinstance(c, dict) and isinstance(c.get('purl'), str)
             and c['purl'].startswith('pkg:')]
    if not purls:
        raise PublishError('No SBOM component carries a purl; Ortelius links vulnerabilities by purl only')
    return document, len(components), len(purls), hashlib.sha256(raw).hexdigest()


def subject_version(document):
    """metadata.component.version of an SBOM, or None."""
    metadata = document.get('metadata')
    component = metadata.get('component') if isinstance(metadata, dict) else None
    version = component.get('version') if isinstance(component, dict) else None
    return version if isinstance(version, str) else None


def check_subject(document, image_digest, required):
    """Refuse an SBOM that describes another image: a sha256: subject other than the digest, or, when
    required (--replace-sbom), any subject other than the digest."""
    subject = subject_version(document)
    if subject == image_digest:
        return subject
    if subject is not None and subject.startswith('sha256:'):
        raise PublishError('The SBOM subject (metadata.component.version) is another image digest than '
                           '--image-digest; regenerate the SBOM from <repository>@<image digest>')
    if required:
        raise PublishError('--replace-sbom requires the SBOM subject (metadata.component.version) to be '
                           '--image-digest; generate the SBOM with syft from <repository>@<image digest>')
    return subject


def _inventory(document):
    """The document without the fields that change on every syft run."""
    copy = {k: v for k, v in document.items() if k != 'serialNumber'}
    if isinstance(copy.get('metadata'), dict):
        copy['metadata'] = {k: v for k, v in copy['metadata'].items() if k != 'timestamp'}
    return copy


def check_replacement(release, stored_release, stored_sbom):
    """Refuse to re-post unless the stored release is this one and its SBOM really changes.
    Returns the stored SBOM's SHA-256."""
    if stored_release is None:
        raise ReplaceRefused('Ortelius has no release with this --name and --version; publish it without '
                             '--replace-sbom')
    if stored_release.get('docker_sha') != release['dockersha']:
        raise ReplaceRefused('The stored release has another image digest than --image-digest; nothing replaced')
    if stored_release.get('git_commit') != release['gitcommit']:
        raise ReplaceRefused('The stored release has another commit than --commit; nothing replaced')
    if stored_sbom is None:
        raise ReplaceRefused('The stored release has no SBOM to compare with; nothing replaced')
    if stored_sbom['contentsha'] == ortelius_client.sbom_content_sha256(release['sbom']['content']):
        raise ReplaceRefused('The SBOM is identical to the stored one (same SHA-256); re-posting it would wipe '
                             "the release's SBOM and CVE links, so nothing was sent")
    if _inventory(stored_sbom['content']) == _inventory(release['sbom']['content']):
        raise ReplaceRefused('The SBOM lists the same inventory as the stored one (only '
                             f'{" and ".join(VOLATILE_FIELDS)} differ); nothing to replace')
    return stored_sbom['contentsha']


def _check(pattern, value, what):
    if not isinstance(value, str) or not pattern.fullmatch(value):
        raise PublishError(f'{what} is invalid')
    return value


def payloads(args, sbom, synced_at):
    """(release payload, sync payload or None) from validated arguments."""
    name = _check(NAME, args.name, '--name (<org>/<component>)')
    org = NAME.fullmatch(name)[1]
    release = {'name': name, 'version': _check(VERSION, args.version, '--version'),
               'gitcommit': _check(COMMIT, args.commit, '--commit (40 hex characters)'),
               'org': org, 'projecttype': 'docker',
               'dockersha': _check(DIGEST, args.image_digest, '--image-digest (sha256:<64 hex>)'),
               'sbom': {'content': sbom}}
    if args.image_repository:
        release['dockerrepo'] = _check(IMAGE_REPOSITORY, args.image_repository, '--image-repository')
    if args.repository:
        repository = _check(REPOSITORY, args.repository, '--repository (owner/name)')
        release['gitrepo'] = repository
        release['giturl'] = f'https://github.com/{repository}'
    if args.skip_sync:
        return release, None
    endpoint = _check(ENDPOINT, args.endpoint, '--endpoint (<cluster>/<namespace>)')
    sync = {'endpoint_name': endpoint,
            'endpoint': {'name': endpoint, 'endpoint_type': args.endpoint_type,
                         'environment': _check(ENVIRONMENT, args.environment, '--environment'), 'org': org},
            'synced_at': synced_at,
            # The release must carry the same content SHA fields as the ingest: without them Ortelius
            # silently creates a second, SBOM-less release with the same name and version.
            'releases': [{'release': {'name': name, 'version': release['version'], 'projecttype': 'docker',
                                      'gitcommit': release['gitcommit'], 'dockersha': release['dockersha']}}]}
    return release, sync


def parser():
    p = argparse.ArgumentParser(description=__doc__.split('\n\n')[0])
    p.add_argument('--ortelius-url', required=True, help='Ortelius origin, https:// or an in-cluster http:// Service')
    p.add_argument('--ortelius-user')
    p.add_argument('--ortelius-password-file', help='file holding the password (never logged)')
    p.add_argument('--sbom', required=True, help='CycloneDX JSON SBOM of the delivered image')
    p.add_argument('--name', required=True, help='Ortelius release name <org>/<component>, e.g. os-santiago/rest-villains')
    p.add_argument('--version', required=True, help='delivered release version')
    p.add_argument('--commit', required=True, help='merge commit SHA (40 hex)')
    p.add_argument('--image-digest', required=True, help='delivered image digest sha256:<hex>')
    p.add_argument('--image-repository', help='image repository without tag, e.g. registry.example/ns/rest-villains')
    p.add_argument('--repository', help='GitHub owner/name the release is built from (recorded as git URL)')
    p.add_argument('--endpoint', help='deployment endpoint <cluster>/<namespace>, e.g. ai-sdlc-kind/villains-prod')
    p.add_argument('--environment', default='production', help='endpoint environment (default production)')
    p.add_argument('--endpoint-type', choices=ENDPOINT_TYPES, default='cluster')
    p.add_argument('--synced-at', help='deployment time, YYYY-MM-DDTHH:MM:SSZ (default now)')
    p.add_argument('--skip-sync', action='store_true', help='publish the release and SBOM only')
    p.add_argument('--replace-sbom', action='store_true',
                   help='replace the SBOM of an already-published release; refused unless the stored release has '
                        'this digest and commit and its SBOM differs; sends no sync')
    p.add_argument('--dry-run', action='store_true', help='validate and print the payload summary; send nothing')
    return p


def main(argv=None, opener=None, now=None):
    args = parser().parse_args(argv)
    try:
        if bool(args.ortelius_user) != bool(args.ortelius_password_file):
            raise PublishError('--ortelius-user and --ortelius-password-file go together')
        if args.replace_sbom:
            if args.endpoint:
                raise PublishError('--replace-sbom sends no sync (the deployment is already recorded); drop --endpoint')
            args.skip_sync = True
        if not args.skip_sync and not args.endpoint:
            raise PublishError('--endpoint is required unless --skip-sync')
        synced_at = args.synced_at or (now or (lambda: datetime.datetime.now(datetime.timezone.utc)))().strftime(
            '%Y-%m-%dT%H:%M:%SZ')
        _check(TIMESTAMP, synced_at, '--synced-at')
        client = ortelius_client.Ortelius(args.ortelius_url, opener=opener, user_agent='ai-sdlc-inventory-publish')
        password = ortelius_client.read_password(args.ortelius_password_file) if args.ortelius_password_file else None
        sbom, components, purls, sbom_sha = read_sbom(args.sbom)
        release, sync = payloads(args, sbom, synced_at)
        subject = check_subject(sbom, release['dockersha'], required=args.replace_sbom)
    except (PublishError, ortelius_client.OrteliusError) as error:
        print(f'inventory-publish: {error}', file=sys.stderr)
        return 2
    result = {'schema': 'ai-sdlc.inventory-publication/v1', 'ortelius': client.base, 'dryRun': args.dry_run,
              'release': {k: v for k, v in release.items() if k != 'sbom'},
              'sbom': {'specVersion': sbom['specVersion'], 'components': components, 'purls': purls, 'sha256': sbom_sha,
                       'subject': subject},
              'sync': {k: v for k, v in sync.items() if k != 'releases'} if sync else None}
    if not args.dry_run:
        try:
            if password is not None:
                client.login(args.ortelius_user, password)
            if args.replace_sbom:
                # Read before writing: a re-post with the identical SBOM makes Ortelius v12 delete the
                # release's SBOM and CVE links, one with a different SBOM replaces both.
                if not client.release_exists(release['dockersha']):
                    raise ReplaceRefused('Ortelius has no release with this image digest; publish it without '
                                         '--replace-sbom')
                previous = check_replacement(release, *client.release_sbom(release['name'], release['version']))
                expected = ortelius_client.sbom_content_sha256(sbom)
                result['replace'] = {'previousSbomSha256': previous, 'sbomSha256': expected}
                result['releaseResponse'] = _summary(client.post_release(release))
                # Ortelius v12 has no conditional write, so two replacements of one release can both pass
                # the read; the later, now identical, post wipes the SBOM. Read back and say so.
                stored_release, stored = client.release_sbom(release['name'], release['version'])
                if stored_release is None or stored_release.get('docker_sha') != release['dockersha'] \
                        or stored_release.get('git_commit') != release['gitcommit']:
                    raise ortelius_client.OrteliusError(
                        'The replacement was posted but the release read back is not this digest and commit; check '
                        "the release's SBOM and CVE links before anything else")
                if stored is None or stored['contentsha'] != expected:
                    raise ortelius_client.OrteliusError(
                        'The replacement was posted but the stored SBOM is not the new one (a concurrent replacement '
                        "may have wiped it); check the release's SBOM and CVE links before anything else")
                result['replace']['verified'] = True
            # Re-posting an existing release with the same SBOM makes Ortelius v12 delete its SBOM and CVE
            # links, so post only when no release has this content SHA (the image digest, for docker).
            elif client.release_exists(release['dockersha']):
                result['releaseResponse'] = {'skipped': 'a release with this image digest already exists '
                                                        '(--replace-sbom replaces its SBOM)'}
            else:
                result['releaseResponse'] = _summary(client.post_release(release))
            if sync:
                result['syncResponse'] = _summary(client.post_sync(sync))
        except ReplaceRefused as error:
            print(f'inventory-publish: refused: {error}', file=sys.stderr)
            return 3
        except ortelius_client.OrteliusError as error:
            print(f'inventory-publish: {error}', file=sys.stderr)
            return 1
    print(json.dumps(result, indent=1))
    responses = [result.get('releaseResponse'), result.get('syncResponse')]
    if any(isinstance(r, dict) and (r.get('success') is False or (type(r.get('errors')) is int and r['errors'] > 0))
           for r in responses):
        print('inventory-publish: Ortelius reported a failure; see the response summary', file=sys.stderr)
        return 1
    return 0


def _summary(response):
    """The counters and status words of an Ortelius response, bounded (no echo of large bodies)."""
    if not isinstance(response, dict):
        return None
    keep = {}
    for key in ('success', 'message', 'created', 'updated', 'unchanged', 'errors'):
        value = response.get(key)
        if isinstance(value, (bool, int)) or (isinstance(value, str) and len(value) <= 200):
            keep[key] = value
        elif isinstance(value, list):
            keep[key] = len(value)
    results = response.get('results')
    if isinstance(results, list):
        keep['results'] = [{k: str(r.get(k))[:120] for k in ('name', 'version', 'status') if k in r}
                           for r in results[:20] if isinstance(r, dict)]
    return keep


if __name__ == '__main__':
    sys.exit(main())
