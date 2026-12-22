"""The opt-in private CA bundle of the model upstream (issue #1594).

A team whose model endpoint presents a certificate from an internal CA names
a PEM file of CA certificates (``--model-upstream-ca-file``, OpenShift:
``install.modelUpstreamCaFile``). It becomes the **exclusive** trust pool of
the model gateways' upstream connection and of the installer's preflight
probe: the system trust store is not consulted for that host, and no other
connection's trust changes. Hostname verification, TLS 1.2 or later, no
redirects and no proxies are unchanged.

The file is checked before any effect: PEM text with ``CERTIFICATE`` blocks
only (a private key, or any other block, is refused), at most
``MAX_BUNDLE_BYTES`` and ``MAX_CERTIFICATES``, no duplicates, and every
certificate an X.509 v3 certificate whose ``basicConstraints`` says
``CA:TRUE``. The chart receives the canonical re-encoding (one PEM block per
DER certificate) and renders it as the ConfigMap ``CONFIG_MAP``, mounted
read-only only into the gateway containers; its SHA-256 is recorded in
installation.json and rolls the gateways when it changes. Refusals name the
problem and the certificate's position, never the file's content.
"""
import base64
import hashlib
import re
import ssl
from pathlib import Path

# The gateway reads the same bounds (runtime/k8s/tools/model_adapters.py).
MAX_BUNDLE_BYTES = 65536
MAX_CERTIFICATES = 16
CONFIG_MAP = 'ai-sdlc-model-upstream-ca'
OPTION = '--model-upstream-ca-file (OpenShift: install.modelUpstreamCaFile)'
GUIDE = 'docs/operations/bring-your-own-model.md#private-ca-internal-endpoints'

_BEGIN = re.compile(r'-----BEGIN ([A-Z0-9 ]{1,64})-----')
_END = re.compile(r'-----END ([A-Z0-9 ]{1,64})-----')
_BASE64_LINE = re.compile(r'[A-Za-z0-9+/=]{1,128}')
# id-ce-basicConstraints (2.5.29.19), DER content octets of the OID.
_BASIC_CONSTRAINTS = b'\x55\x1d\x13'


def _refuse(problem):
    return ValueError('Invalid model upstream CA bundle (' + OPTION + '): ' + problem + ' (see ' + GUIDE + ')')


def _tlv(data, pos, end):
    """One DER element at ``pos`` within ``data[:end]``: (tag, content start,
    content end). Definite, minimal lengths only; anything else is refused."""
    if pos + 2 > end:
        raise ValueError('truncated')
    tag, first = data[pos], data[pos + 1]
    pos += 2
    if first < 0x80:
        length = first
    else:
        count = first & 0x7f
        if not 1 <= count <= 4 or pos + count > end or data[pos] == 0:
            raise ValueError('length')
        length = int.from_bytes(data[pos:pos + count], 'big')
        if length < 0x80 or (count > 1 and length < 1 << (8 * (count - 1))):
            raise ValueError('length')
        pos += count
    if pos + length > end:
        raise ValueError('truncated')
    return tag, pos, pos + length


def _children(data, start, end):
    items, pos = [], start
    while pos < end:
        tag, inner, after = _tlv(data, pos, end)
        items.append((tag, inner, after))
        pos = after
    return items


def certificate_authority(der):
    """Whether ``der`` is exactly one X.509 v3 certificate whose single
    basicConstraints extension asserts cA TRUE. Raises ValueError for a
    structure that is not a certificate; returns False for a certificate
    that is not a CA (no extension, cA absent or FALSE, or version 1/2)."""
    tag, start, end = _tlv(der, 0, len(der))
    if tag != 0x30 or end != len(der):
        raise ValueError('certificate')
    parts = _children(der, start, end)
    if [t for t, _, _ in parts] != [0x30, 0x30, 0x03]:
        raise ValueError('certificate')
    _, tbs_start, tbs_end = parts[0]
    fields = _children(der, tbs_start, tbs_end)
    tags = [t for t, _, _ in fields]
    if tags[:1] != [0xa0]:
        return False  # version 1 (the default): no extensions
    _, v_start, v_end = fields[0]
    version = _children(der, v_start, v_end)
    if len(version) != 1 or version[0][0] != 0x02 or der[version[0][1]:version[0][2]] != b'\x02':
        return False  # not version 3
    if tags[1:7] != [0x02, 0x30, 0x30, 0x30, 0x30, 0x30]:
        raise ValueError('certificate')
    rest = tags[7:]
    if rest not in ([], [0x81], [0x82], [0x81, 0x82], [0xa3], [0x81, 0xa3], [0x82, 0xa3], [0x81, 0x82, 0xa3]):
        raise ValueError('certificate')
    if not rest or rest[-1] != 0xa3:
        return False
    _, x_start, x_end = fields[-1]
    wrapper = _children(der, x_start, x_end)
    if len(wrapper) != 1 or wrapper[0][0] != 0x30:
        raise ValueError('certificate')
    found = []
    for ext_tag, e_start, e_end in _children(der, wrapper[0][1], wrapper[0][2]):
        items = _children(der, e_start, e_end)
        if ext_tag != 0x30 or [t for t, _, _ in items] not in ([0x06, 0x04], [0x06, 0x01, 0x04]):
            raise ValueError('certificate')
        if der[items[0][1]:items[0][2]] == _BASIC_CONSTRAINTS:
            found.append(items[-1])
    if len(found) != 1:
        if found:
            raise ValueError('certificate')  # a repeated extension is not a valid certificate
        return False
    _, o_start, o_end = found[0]
    tag, s_start, s_end = _tlv(der, o_start, o_end)
    if tag != 0x30 or s_end != o_end:
        raise ValueError('certificate')
    constraints = _children(der, s_start, s_end)
    if not constraints or constraints[0][0] != 0x01:
        return False  # cA absent: DEFAULT FALSE
    _, b_start, b_end = constraints[0]
    return b_end - b_start == 1 and der[b_start] == 0xff


def _blocks(text):
    """The (label, base64 body) of every PEM block; only blank lines may
    stand between blocks."""
    blocks, label, body = [], None, []
    for number, line in enumerate(text.splitlines(), 1):
        line = line.strip()
        if 'PRIVATE KEY' in line:
            raise _refuse('it holds a private key (PEM block %d); never give a key, only CA certificates'
                          % (len(blocks) + 1))
        if label is None:
            if not line:
                continue
            begin = _BEGIN.fullmatch(line)
            if not begin:
                raise _refuse('line %d is outside a PEM block (only blank lines may separate blocks)' % number)
            label = begin.group(1)
            if label != 'CERTIFICATE':
                raise _refuse('PEM block %d is not a CERTIFICATE' % (len(blocks) + 1))
            body = []
        elif _END.fullmatch(line):
            if _END.fullmatch(line).group(1) != label:
                raise _refuse('PEM block %d ends with another label' % (len(blocks) + 1))
            blocks.append(''.join(body))
            label = None
        elif _BASE64_LINE.fullmatch(line):
            body.append(line)
        else:
            raise _refuse('PEM block %d holds a line that is not base64' % (len(blocks) + 1))
    if label is not None:
        raise _refuse('PEM block %d has no END line' % (len(blocks) + 1))
    return blocks


def parse(raw):
    """The canonical bundle of ``raw`` bytes: {'pem', 'sha256',
    'certificates'}; ValueError names the problem."""
    if len(raw) > MAX_BUNDLE_BYTES:
        raise _refuse('it exceeds %d bytes' % MAX_BUNDLE_BYTES)
    try:
        text = raw.decode('ascii')
    except UnicodeDecodeError:
        raise _refuse('it is not PEM text (DER or another encoding)') from None
    if '\x00' in text:
        raise _refuse('it is not PEM text')
    blocks = _blocks(text.replace('\r\n', '\n'))
    if not blocks:
        raise _refuse('it holds no certificate')
    if len(blocks) > MAX_CERTIFICATES:
        raise _refuse('it holds more than %d certificates' % MAX_CERTIFICATES)
    ders = []
    for position, body in enumerate(blocks, 1):
        try:
            der = base64.b64decode(body, validate=True)
        except ValueError:
            raise _refuse('certificate %d is not valid base64' % position) from None
        try:
            authority = certificate_authority(der)
        except (ValueError, IndexError):
            raise _refuse('certificate %d is not an X.509 certificate' % position) from None
        if not authority:
            raise _refuse('certificate %d is not a CA certificate (basicConstraints CA:TRUE is required; a server '
                          'certificate is never a trust anchor here; give the CA that issued it)' % position)
        if der in ders:
            raise _refuse('certificate %d repeats an earlier one' % position)
        ders.append(der)
    pem = ''.join(ssl.DER_cert_to_PEM_cert(der) for der in ders)
    # The canonical re-encoding (64-column lines) can be longer than the
    # input (wider lines, no CRLF): the chart, the gateway and the
    # installation record bound THIS text, so it is checked here, before
    # any caller can reach an effect.
    if len(pem) > MAX_BUNDLE_BYTES:
        raise _refuse('its canonical PEM form exceeds %d bytes (64-column lines); give fewer certificates'
                      % MAX_BUNDLE_BYTES)
    # The gateway loads the bundle with OpenSSL: it must agree on every
    # certificate and count each one as a CA.
    try:
        stats = tls_context(pem).cert_store_stats()
    except ValueError:
        raise _refuse('OpenSSL does not load it') from None
    if stats['x509'] != len(ders) or stats['x509_ca'] != len(ders):
        raise _refuse('OpenSSL does not load every certificate as a CA')
    return {'pem': pem, 'sha256': hashlib.sha256(pem.encode('ascii')).hexdigest(), 'certificates': len(ders)}


def read_bundle(path):
    """``parse`` of the file at ``path`` (read at most one byte past the bound)."""
    try:
        with Path(path).open('rb') as source:
            raw = source.read(MAX_BUNDLE_BYTES + 1)
    except OSError:
        raise ValueError('Model upstream CA bundle file is not readable: ' + str(path)) from None
    return parse(raw)


def tls_context(pem):
    """The exclusive client context for ``pem``, built as the gateway builds
    it (model_adapters.upstream_tls_context): only the bundle is trusted,
    each certificate a trust anchor, hostname verification on, TLS 1.2+."""
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.minimum_version = ssl.TLSVersion.TLSv1_2
    try:
        context.load_verify_locations(cadata=pem)
    except ssl.SSLError:
        raise ValueError('CA bundle not loadable') from None
    context.verify_flags |= ssl.VERIFY_X509_PARTIAL_CHAIN
    return context


def report(pem):
    """The public record of an installed bundle (installation.json, plan):
    the ConfigMap, the digest of the canonical PEM and the certificate count."""
    bundle = parse(pem.encode('ascii'))
    return {'configMap': CONFIG_MAP, 'sha256': bundle['sha256'], 'certificates': bundle['certificates']}
