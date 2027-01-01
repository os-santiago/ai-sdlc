"""The flow console's authenticated OpenShift Route as installer options
(docs/operations/openshift.md#flow-console-route).

The chart renders the Route only behind the oauth-proxy sidecar
(``console.route``). These options set those values on ``./install.sh plan``
and ``local`` with ``--platform openshift --flow-console``; without
``--console-route`` nothing is added, so the values, and so the render, are
unchanged. kind and Konflux refuse them.

The cookie Secret is referenced by name only: the installer never creates,
reads or prints it. The administrator creates it (``session_secret``), or
./install.sh openshift up's administrator tier creates it once when absent
(openshift_console_route_prerequisites, #1351).
Every value is checked against the chart's own schema (values.schema.json),
read from the chart, so the installer never admits a value the chart
refuses; the chart's render (plan and local) then applies its cross-field
refusals as well.
"""
import json
import re

CHART_SCHEMA = 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime/values.schema.json'
OPTIONS = ('console_route', 'console_route_group', 'console_route_proxy_image', 'console_route_cookie_secret',
           'console_route_host', 'console_route_oauth_cidr', 'console_route_api_cidr',
           'console_route_cookie_expire_hours')
# The preview (plan) reads no cluster: without --console-route-api-cidr and
# without candidate.apiServerCIDRs it renders with this placeholder (TEST-NET-1).
PREVIEW_API_CIDR = '192.0.2.1/32'


def add_arguments(parser):
    parser.add_argument('--console-route', action='store_true', default=None, help='OpenShift: expose the flow console through its authenticated Route (oauth-proxy, OpenShift login, members of --console-route-group only); requires --flow-console, --console-route-group, --console-route-proxy-image and --console-route-oauth-cidr (docs/operations/openshift.md#flow-console-route)')
    parser.add_argument('--console-route-group', help='OpenShift group granted the console (required with --console-route)')
    parser.add_argument('--console-route-proxy-image', help='oauth-proxy image pinned by digest, registry/name@sha256:<64 hex> (required with --console-route)')
    parser.add_argument('--console-route-cookie-secret', help='Name of the administrator-created Secret with key session_secret in ai-sdlc-runtime (default ai-sdlc-flow-console-proxy); referenced by name only, never created or read by the installer (./install.sh openshift up creates it when absent)')
    parser.add_argument('--console-route-host', help='Route host (default: router-assigned)')
    parser.add_argument('--console-route-oauth-cidr', action='append', help='Network the OAuth server\'s route host resolves to, for the proxy egress on 443 (repeatable, 1 to 8, prefix 1 to 32; required with --console-route)')
    parser.add_argument('--console-route-api-cidr', action='append', help='Kubernetes API endpoint address network for the proxy egress (repeatable, up to 8; default: candidate.apiServerCIDRs, or the kubernetes Service IP and endpoint addresses local reads)')
    parser.add_argument('--console-route-cookie-expire-hours', type=int, help='Console session lifetime in hours (1 to 24, default 8)')


def selected(args):
    return bool(getattr(args, 'console_route', None))


def chart_rules(root):
    schema = json.loads((root / CHART_SCHEMA).read_text())
    return schema['properties']['console']['properties']['route']['properties']


def _check(rule, value, option):
    if not isinstance(value, str) or not value or len(value) > rule.get('maxLength', 253) \
            or re.fullmatch(rule['pattern'], value) is None:
        raise ValueError(option + ' is invalid: ' + json.dumps(value))
    return value


def validate(args, root):
    """Refuses the options where they cannot apply, before any effect."""
    given = [name for name in OPTIONS if getattr(args, name, None) is not None]
    if not given:
        return None
    if not selected(args):
        raise ValueError('--console-route-* options require --console-route')
    if args.platform != 'openshift' or args.command not in ('plan', 'local'):
        raise ValueError('--console-route requires plan or local on the openshift platform; kind and Konflux reach '
                         'the console with ./install.sh console (port-forward)')
    if not args.flow_console:
        raise ValueError('--console-route requires --flow-console')
    rules = chart_rules(root)
    for name, option in (('console_route_group', '--console-route-group'),
                         ('console_route_proxy_image', '--console-route-proxy-image'),
                         ('console_route_oauth_cidr', '--console-route-oauth-cidr')):
        if not getattr(args, name, None):
            raise ValueError('--console-route requires ' + option)
    values = {'enabled': True,
              'group': _check(rules['group'], args.console_route_group, '--console-route-group'),
              'proxyImage': _check(rules['proxyImage'], args.console_route_proxy_image, '--console-route-proxy-image')}
    if args.console_route_cookie_secret is not None:
        values['cookieSecret'] = _check(dict(rules['cookieSecret'], maxLength=63), args.console_route_cookie_secret,
                                        '--console-route-cookie-secret')
    if args.console_route_host is not None:
        values['host'] = _check(rules['host'], args.console_route_host, '--console-route-host')
    for name, key, option in (('console_route_oauth_cidr', 'oauthCIDRs', '--console-route-oauth-cidr'),
                              ('console_route_api_cidr', 'apiServerCIDRs', '--console-route-api-cidr')):
        networks = getattr(args, name, None)
        if networks is None:
            continue
        rule = rules[key]
        if len(networks) > rule['maxItems']:
            raise ValueError('%s takes at most %d networks' % (option, rule['maxItems']))
        if len(set(networks)) != len(networks):
            raise ValueError(option + ' lists a network twice')
        values[key] = [_check(dict(rule['items'], maxLength=18), cidr, option) for cidr in networks]
    hours = args.console_route_cookie_expire_hours
    if hours is not None:
        rule = rules['cookieExpireHours']
        if not rule['minimum'] <= hours <= rule['maximum']:
            raise ValueError('--console-route-cookie-expire-hours must be %d to %d' % (rule['minimum'], rule['maximum']))
        values['cookieExpireHours'] = hours
    return values


def chart_values(route, api_cidrs=None):
    """console.route values; api_cidrs fills apiServerCIDRs when the option
    left it unset and the chart has no candidate.apiServerCIDRs to fall back to."""
    if route is None:
        return {}
    values = dict(route)
    if 'apiServerCIDRs' not in values and api_cidrs:
        values['apiServerCIDRs'] = list(api_cidrs)
    return {'route': values}


def local_values(route, values, read_api_cidrs):
    """console.route values of ./install.sh local. The proxy egress to the
    Kubernetes API, in order: --console-route-api-cidr when given; else
    nothing, so the chart uses candidate.apiServerCIDRs (candidate and
    verification); else read_api_cidrs(), the addresses local reads from the
    cluster (the kubernetes Service IP and its endpoints, as for the
    candidate). Never the plan's placeholder."""
    if route is None:
        return {}
    if 'apiServerCIDRs' in route or (values.get('candidate') or {}).get('apiServerCIDRs'):
        return chart_values(route)
    return chart_values(route, read_api_cidrs())


DEFAULT_COOKIE_SECRET = 'ai-sdlc-flow-console-proxy'


def report(route):
    """The plan's console route section (no Secret value: a name only)."""
    if route is None:
        return {}
    return {'consoleRoute': {'enabled': True, 'group': route['group'], 'proxyImage': route['proxyImage'],
                             'cookieSecret': route.get('cookieSecret', DEFAULT_COOKIE_SECRET) + ' (name only)',
                             'host': route.get('host') or '(router-assigned)', 'oauthCIDRs': route['oauthCIDRs'],
                             'apiServerCIDRs': route.get('apiServerCIDRs', '(candidate.apiServerCIDRs or the API endpoints local reads)'),
                             'cookieExpireHours': route.get('cookieExpireHours', 8)}}
