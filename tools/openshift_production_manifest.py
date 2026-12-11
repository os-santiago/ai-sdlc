#!/usr/bin/env python3
"""Write the OpenShift variant of a project manifest for the production
bootstrap (docs/operations/openshift.md#production-bootstrap).

The production role (deploy/ansible/local-evaluation/roles/production, with
ai_sdlc_production_platform openshift) seeds the runtime base image into the
integrated registry under the production namespace. This tool rewrites the
manifest's delivery section to match:

- delivery.registry: image-registry.openshift-image-registry.svc:5000/<namespace>,
  the --delivery-registry internal selection (tools/delivery_registry.py);
- delivery.baseImage: the seeded base, <registry>/<repository>@sha256:<digest>;
- delivery.modules[].nodePort: removed (production is reached by Route).

Everything else is kept as is. delivery.namespace must already be the
production namespace. The output is written atomically, mode 0644, and only
when its content changes; a symbolic link there is refused. The output may
be the source itself only when the source is already a variant (its
delivery.registry is the namespace's integrated registry), as when
install.projectManifest names the variant this tool wrote: it is then
rewritten only if the seeded digest changed, so repeated bootstraps
converge. Any other source is never overwritten. It prints {"output", "registry",
"baseImage", "changed"}. Nothing here reads a credential.

    python3 tools/openshift_production_manifest.py --manifest manifest.json \\
      --namespace ai-sdlc-production \\
      --base-image image-registry.openshift-image-registry.svc:5000/ai-sdlc-production/superheroes-jvm-base@sha256:<digest> \\
      --output manifest.openshift.json
"""
import argparse
import copy
import json
import os
from pathlib import Path
import re
import sys
import tempfile

import delivery_registry

_COMPONENT = r'[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*'


def variant(manifest, namespace, base_image):
    """The manifest with its delivery section pointed at the namespace's
    integrated registry and the seeded base image."""
    selection = delivery_registry.select('internal', platform='openshift', namespace=namespace)
    registry = selection['registry']
    if not isinstance(manifest, dict) or not isinstance(manifest.get('delivery'), dict):
        raise ValueError('The project manifest has no delivery section')
    delivery = manifest['delivery']
    if delivery.get('namespace') != namespace:
        raise ValueError('delivery.namespace must be the production namespace ' + namespace)
    if not isinstance(base_image, str) or re.fullmatch(
            re.escape(registry) + '/' + _COMPONENT + '(?:/' + _COMPONENT + ')*@sha256:[0-9a-f]{64}', base_image) is None:
        raise ValueError('The base image must be an image of ' + registry + ' pinned by digest')
    modules = delivery.get('modules')
    if not isinstance(modules, list) or not all(isinstance(m, dict) for m in modules):
        raise ValueError('delivery.modules must be a list of modules')
    result = copy.deepcopy(manifest)
    result['delivery']['registry'] = registry
    result['delivery']['baseImage'] = base_image
    for module in result['delivery']['modules']:
        module.pop('nodePort', None)
    return result


def render(manifest):
    return json.dumps(manifest, indent=2, ensure_ascii=False) + '\n'


def write(path, text):
    """Write text to path atomically; returns whether the content changed."""
    path = Path(path)
    if path.is_symlink():
        raise ValueError('The output must not be a symbolic link: ' + str(path))
    try:
        if path.read_text() == text:
            return False
    except FileNotFoundError:
        pass
    handle, temporary = tempfile.mkstemp(dir=path.parent, prefix='.' + path.name + '.')
    try:
        with os.fdopen(handle, 'w') as stream:
            stream.write(text)
        os.chmod(temporary, 0o644)
        os.replace(temporary, path)
    except BaseException:
        Path(temporary).unlink(missing_ok=True)
        raise
    return True


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('--manifest', required=True, type=Path, help='The project manifest (JSON)')
    parser.add_argument('--namespace', required=True, help='The production namespace (delivery.namespace)')
    parser.add_argument('--base-image', required=True, help='The seeded base, <registry>/<repository>@sha256:<digest>')
    parser.add_argument('--output', required=True, type=Path, help='Where to write the variant')
    args = parser.parse_args(argv)
    try:
        manifest = json.loads(args.manifest.read_text())
    except (OSError, ValueError):
        raise ValueError('Cannot read the project manifest ' + str(args.manifest)) from None
    result = variant(manifest, args.namespace, args.base_image)
    if args.output.resolve() == args.manifest.resolve() and manifest['delivery'].get('registry') != result['delivery']['registry']:
        raise ValueError('The output must not replace a source manifest that is not already the integrated registry variant')
    changed = write(args.output, render(result))
    print(json.dumps({'output': str(args.output), 'registry': result['delivery']['registry'],
                      'baseImage': result['delivery']['baseImage'], 'changed': changed}))
    return 0


if __name__ == '__main__':
    try:
        sys.exit(main())
    except ValueError as error:
        print(error, file=sys.stderr)
        sys.exit(2)
