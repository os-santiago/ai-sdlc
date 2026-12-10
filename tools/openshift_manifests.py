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
FIXED_IDENTITY = re.compile(r'^ +(?:runAsUser|runAsGroup|fsGroup): *[0-9]+ *\n', re.M)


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


def without_fixed_identity(text):
    """Remove fixed runAsUser, runAsGroup and fsGroup lines; return the text
    and the number removed. Every security context that loses an identity
    still sets runAsNonRoot: true (checked by the callers' tests on the
    parsed result); this function never adds or loosens a field."""
    rewritten, count = FIXED_IDENTITY.subn('', text)
    if any(re.search(r'\b(?:runAsUser|runAsGroup|fsGroup)\s*:', line)
           for line in rewritten.splitlines() if not line.lstrip().startswith('#')):
        raise ValueError('A fixed identity remains in a form the OpenShift rewrite does not recognise')
    return rewritten, count
