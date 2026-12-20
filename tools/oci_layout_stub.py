"""Test stand-in for the pinned oras's offline read of an OCI layout:
`oras manifest fetch --oci-layout --format go-template --template T <dir>@<digest>`.

It follows what oras v1.5.0 was observed to do with crane's layouts: index.json
is decoded strictly (a decode error or trailing data fails), every listed
manifest whose blob is present is verified against it (size and digest), the
requested digest resolves to its last listing, and the template reads the
descriptor and the decoded manifest. Missing values print as "<no value>".
"""
import hashlib
import json
import os
import sys


def fail(message):
    print('Error: ' + message, file=sys.stderr)
    sys.exit(1)


def main(args):
    if '--oci-layout' not in args or '--template' not in args:
        fail('unexpected stub call: ' + ' '.join(args))
    template = args[args.index('--template') + 1]
    path, digest = args[-1].rsplit('@', 1)
    try:
        with open(os.path.join(path, 'index.json'), encoding='utf-8') as file:
            index = json.loads(file.read())
    except (OSError, ValueError) as error:
        fail('invalid OCI Image Index: ' + str(error))
    found = None
    for descriptor in index.get('manifests') or []:
        blob = os.path.join(path, 'blobs', *str(descriptor.get('digest', '')).split(':', 1))
        if os.path.isfile(blob):
            with open(blob, 'rb') as file:
                data = file.read()
            if len(data) != descriptor.get('size') or 'sha256:' + hashlib.sha256(data).hexdigest() != descriptor['digest']:
                fail('invalid OCI Image Index: trailing data')
        if descriptor.get('digest') == digest:
            found = descriptor
    if found is None:
        fail(digest + ': not found')
    with open(os.path.join(path, 'blobs', *digest.split(':', 1)), 'rb') as file:
        content = json.loads(file.read())
    values = {'{{.mediaType}}': found.get('mediaType'), '{{.digest}}': found.get('digest'), '{{.size}}': found.get('size'),
              '{{.content.mediaType}}': content.get('mediaType'),
              '{{.content.config.mediaType}}': (content.get('config') or {}).get('mediaType')}
    for key, value in values.items():
        template = template.replace(key, '<no value>' if value is None else str(value))
    sys.stdout.write(template)


if __name__ == '__main__':
    main(sys.argv[1:])
