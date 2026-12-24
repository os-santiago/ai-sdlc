"""Filters of the local-evaluation playbooks."""
import json
import re

FLAG = re.compile(r'[a-z][a-z0-9]*(-[a-z0-9]+)*')
# Set from ai_sdlc_cluster and ai_sdlc_provider, so every playbook agrees.
RESERVED = {'cluster', 'provider'}


def install_argv(flags):
    """Installer arguments from a mapping of flag name (without --) to value:
    true adds the bare flag, false or null omits it, a list repeats it, any
    other value is passed as its string. Insertion order is kept."""
    if not isinstance(flags, dict):
        raise ValueError('ai_sdlc_install_flags must be a mapping')
    argv = []
    for name, value in flags.items():
        if not isinstance(name, str) or not FLAG.fullmatch(name):
            raise ValueError('Invalid installer flag name: %r' % (name,))
        if name in RESERVED:
            raise ValueError('Set --%s through ai_sdlc_%s, not ai_sdlc_install_flags' % (name, name))
        if value is None or value is False:
            continue
        if value is True:
            argv.append('--' + name)
            continue
        for item in value if isinstance(value, (list, tuple)) else [value]:
            if isinstance(item, (bool, dict, list, tuple)) or item is None:
                raise ValueError('Invalid value for --%s' % name)
            argv.extend(['--' + name, str(item)])
    return argv


def cached_tools(lock, cache):
    """Paths ./install.sh tools uses for the pinned versions in lock
    (<cache>/<name>-<version>), without downloading or verifying them."""
    if not isinstance(lock, dict):
        raise ValueError('install-tools.lock.json must be a mapping')
    return {name: '%s/%s-%s' % (cache, name, entry['version']) for name, entry in lock.items()
            if isinstance(entry, dict) and re.fullmatch(r'[0-9A-Za-z.+-]+', str(entry.get('version', '')))}


def mounts_under(mountinfo, directory):
    """Mount points from /proc/self/mountinfo at or below directory. find
    -xdev does not stop at a bind mount of the same file system, so a
    deletion below a directory must first know there is none."""
    root = directory.rstrip('/') or '/'
    found = []
    for line in str(mountinfo).splitlines():
        fields = line.split(' ')
        if len(fields) < 5:
            continue
        point = re.sub(r'\\([0-7]{3})', lambda m: chr(int(m.group(1), 8)), fields[4])
        if point == root or point.startswith(root + '/'):
            found.append(point)
    return found


def seeded_issues(definitions, record, repository):
    """The issues seed.py reported for repository (its JSON lines in record),
    as {id, number, expect} in corpus order. A definition without an issue
    number in that repository is left out, so the caller can name it."""
    numbers = {}
    for line in str(record).splitlines():
        if not line.strip():
            continue
        row = json.loads(line)
        if not isinstance(row, dict):
            continue
        number = row.get('number')
        if (row.get('repository') == repository and isinstance(row.get('id'), str)
                and isinstance(number, int) and not isinstance(number, bool) and number > 0):
            numbers.setdefault(row['id'], number)
    return [{'id': d['id'], 'number': numbers[d['id']], 'expect': d['expect']}
            for d in definitions if d.get('id') in numbers]


def seeded_args(issues, repository):
    """eval_report.py --seeded OWNER/NAME#ISSUE=EXPECT arguments."""
    argv = []
    for issue in issues:
        argv.extend(['--seeded', '%s#%d=%s' % (repository, issue['number'], issue['expect'])])
    return argv


def battery_state(text):
    """finished (a JSON object with its summary), partial (a JSON object
    without one, which eval_report.py can join) or corrupt (unreadable, for
    example cut by an interrupted write, which it cannot)."""
    try:
        report = json.loads(str(text))
    except ValueError:
        return 'corrupt'
    if not isinstance(report, dict):
        return 'corrupt'
    return 'finished' if isinstance(report.get('summary'), dict) else 'partial'


# run_battery.py's attempt start: UTC to the second, so it sorts as text.
STARTED_AT = re.compile(r'[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z')


def first_attempt_start(texts):
    """The earliest attempt start (startedAt) of the battery reports in texts
    (their contents: finished, partial with its inProgress attempts, or
    unreadable, which are skipped), or '' when none records one. The measure
    role counts from it, so a cluster that served other flows before the
    cell's battery reports only the cell's records."""
    starts = []
    for text in texts or []:
        try:
            report = json.loads(str(text))
        except ValueError:
            continue
        if not isinstance(report, dict):
            continue
        attempts = list(report.get('inProgress') or []) if isinstance(report.get('inProgress'), list) else []
        for entry in report.get('issues') or [] if isinstance(report.get('issues'), list) else []:
            if isinstance(entry, dict) and isinstance(entry.get('attempts'), list):
                attempts.extend(entry['attempts'])
        starts.extend(a['startedAt'] for a in attempts
                      if isinstance(a, dict) and isinstance(a.get('startedAt'), str) and STARTED_AT.fullmatch(a['startedAt']))
    return min(starts) if starts else ''


ROUTE_HOST = re.compile(r'[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+')


def admitted_route_host(document, desired=''):
    """The host an OpenShift router admitted for a Route (kubectl get -o json
    text): the first status.ingress[] entry with an Admitted=True condition
    and a DNS host equal to the Route's spec.host (and to desired, when
    given), so a status left from an earlier host never counts; '' while no
    router has admitted the current host (or the Route is absent)."""
    if not document or not str(document).strip():
        return ''
    route = json.loads(document) if isinstance(document, str) else document
    wanted = desired or ((route or {}).get('spec') or {}).get('host') or ''
    if desired and ((route or {}).get('spec') or {}).get('host') not in (None, '', desired):
        return ''
    for ingress in ((route or {}).get('status') or {}).get('ingress') or []:
        conditions = ingress.get('conditions') or []
        if any(c.get('type') == 'Admitted' and c.get('status') == 'True' for c in conditions):
            host = ingress.get('host') or ''
            if wanted and host != wanted:
                continue
            if len(host) <= 253 and ROUTE_HOST.fullmatch(host):
                return host
    return ''


class FilterModule:
    def filters(self):
        return {'ai_sdlc_install_argv': install_argv, 'ai_sdlc_cached_tools': cached_tools,
                'ai_sdlc_mounts_under': mounts_under, 'ai_sdlc_seeded_issues': seeded_issues,
                'ai_sdlc_seeded_args': seeded_args, 'ai_sdlc_battery_state': battery_state,
                'ai_sdlc_admitted_route_host': admitted_route_host,
                'ai_sdlc_first_attempt_start': first_attempt_start}
