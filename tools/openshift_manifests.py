"""Rewrite reviewed kind manifests for OpenShift, as text, failing closed.

The Tekton CI catalog (tools/tekton_ci_install.py) and the vulnerability
intake (tools/vulnerability_intake_install.py) commit manifests written for
kind. Two of their assumptions do not hold on OpenShift:

- cluster DNS: kind serves it from the kube-dns pods in kube-system on port
  53; OpenShift from the dns-default pods in openshift-dns, which listen on
  5353 behind the Service's port 53 (NetworkPolicy matches the pod port), as
  the chart's openshift profile already does (docs/operations/openshift.md);
- identities: the restricted-v2 SCC assigns each pod a UID, and an fsGroup,
  from its namespace's range and rejects any other fixed runAsUser. The
  manifests' fixed runAsUser, runAsGroup and fsGroup are removed; runAsNonRoot,
  the dropped capabilities, the RuntimeDefault seccomp profile and
  allowPrivilegeEscalation: false stay as committed.

Every rewrite states how many places it expects to change and refuses text
that differs, so a manifest edit cannot silently escape it. On kind nothing
calls these functions: the committed bytes are applied unchanged.
"""
import re

OPENSHIFT_DNS_NAMESPACE = 'openshift-dns'
OPENSHIFT_DNS_POD_LABEL = ('dns.operator.openshift.io/daemonset-dns', 'default')
OPENSHIFT_DNS_PORT = 5353
# The committed kind DNS egress rule: one peer (kube-dns in kube-system) and
# port 53 over UDP and TCP, at any indentation.
KIND_DNS_RULE = re.compile(
    r'^(?P<i> *)- to:\n'
    r'(?P=i)    - namespaceSelector:\n'
    r'(?P=i)        matchLabels:\n'
    r'(?P=i)          kubernetes\.io/metadata\.name: kube-system\n'
    r'(?P=i)      podSelector:\n'
    r'(?P=i)        matchLabels:\n'
    r'(?P=i)          k8s-app: kube-dns\n'
    r'(?P=i)  ports:\n'
    r'(?P=i)    - protocol: UDP\n'
    r'(?P=i)      port: 53\n'
    r'(?P=i)    - protocol: TCP\n'
    r'(?P=i)      port: 53\n', re.M)
FIXED_IDENTITY = re.compile(r' +(?:runAsUser|runAsGroup|fsGroup): *[0-9]+ *')
# Any remaining identity key, in YAML or JSON style, outside comments.
ANY_IDENTITY = re.compile(r'''(?:^|[\s{,])["']?(?:runAsUser|runAsGroup|fsGroup)["']?\s*:''')
# A line that opens a block scalar (`key: |`, `key: >-`, `- |`): the more
# indented lines after it are its content (scripts), never manifest fields.
BLOCK_SCALAR = re.compile(r'''^( *(?:- +)?)(?P<key>[^#'"\s][^#]*?:\s+|)[|>][-+0-9]*\s*(?:#.*)?$''')


def _dns_rule(match):
    indent = match.group('i')
    key, value = OPENSHIFT_DNS_POD_LABEL
    lines = ['- to:',
             '    - namespaceSelector:',
             '        matchLabels:',
             '          kubernetes.io/metadata.name: ' + OPENSHIFT_DNS_NAMESPACE,
             '      podSelector:',
             '        matchLabels:',
             '          ' + key + ': ' + value,
             '  ports:',
             '    - protocol: UDP',
             '      port: %d' % OPENSHIFT_DNS_PORT,
             '    - protocol: TCP',
             '      port: %d' % OPENSHIFT_DNS_PORT]
    return ''.join(indent + line + '\n' for line in lines)


def openshift_dns(text, expected):
    """Point the expected number of kind DNS egress rules at openshift-dns."""
    rewritten, count = KIND_DNS_RULE.subn(_dns_rule, text)
    if count != expected or 'kube-dns' in rewritten:
        raise ValueError('Expected %d kind DNS egress rule(s), found %d' % (expected, count))
    return rewritten


def _manifest_lines(text):
    """Yield (line, is_content_of_a_block_scalar) for every line."""
    block = None
    for line in text.splitlines(keepends=True):
        indent = len(line) - len(line.lstrip(' '))
        if block is not None and (not line.strip() or indent > block):
            yield line, True
            continue
        block = None
        opened = BLOCK_SCALAR.match(line.rstrip('\n'))
        if opened:
            # The content is indented past the key (`- key: |`) or past the
            # dash of a bare list item (`- |`).
            block = len(opened.group(1)) if opened.group('key') else indent
        yield line, False


def without_fixed_identity(text):
    """Remove fixed runAsUser, runAsGroup and fsGroup lines outside block
    scalars (scripts keep their bytes); return the text and the number
    removed. Refuses an identity key left in any other form (a quoted or
    JSON-style key, a flow mapping). Every security context that loses an
    identity still sets runAsNonRoot: true (checked by the callers' tests
    on the parsed result); this function never adds or loosens a field."""
    kept, count = [], 0
    for line, content in _manifest_lines(text):
        if not content and FIXED_IDENTITY.fullmatch(line.rstrip('\n')):
            count += 1
            continue
        if not content and not line.lstrip().startswith('#') and ANY_IDENTITY.search(line):
            raise ValueError('A fixed identity remains in a form the OpenShift rewrite does not recognise')
        kept.append(line)
    return ''.join(kept), count


def without_fixed_identities(files, expected):
    """without_fixed_identity over a manifest set (name to text), which must
    remove exactly the expected number of lines in total."""
    rendered, removed = {}, 0
    for name, text in files.items():
        rendered[name], count = without_fixed_identity(text)
        removed += count
    if removed != expected:
        raise ValueError('Expected %d fixed identity line(s), found %d' % (expected, removed))
    return rendered
