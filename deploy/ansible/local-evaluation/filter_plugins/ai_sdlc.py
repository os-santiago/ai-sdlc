"""Filters of the local-evaluation playbooks."""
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


class FilterModule:
    def filters(self):
        return {'ai_sdlc_install_argv': install_argv, 'ai_sdlc_cached_tools': cached_tools,
                'ai_sdlc_mounts_under': mounts_under}
