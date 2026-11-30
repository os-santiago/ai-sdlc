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


class FilterModule:
    def filters(self):
        return {'ai_sdlc_install_argv': install_argv}
