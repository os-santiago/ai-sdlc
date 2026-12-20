"""Rotate the Ortelius admin password from the bootstrap value to the final one (#1572).

The backend creates the admin user on first start from ADMIN_PASSWORD (Secret
ortelius-admin-bootstrap) and prints that password to its log. This Job logs in with the final
password (Secret ortelius-admin); if that fails, it logs in with the bootstrap password and
changes it. Either way it succeeds only after checking that the final password logs in and the
bootstrap password is rejected, so the password in the log is no longer valid. Idempotent. Prints
HTTP status codes only, never a password or a cookie. Standard library only.
"""
import http.cookiejar
import json
import sys
import urllib.error
import urllib.request

API = 'http://ortelius:8080/api/v1'
FINAL = '/var/run/ortelius-admin/password'
BOOTSTRAP = '/var/run/ortelius-bootstrap/password'


def read(path):
    with open(path, encoding='utf-8') as handle:
        return handle.read().strip()


def post(opener, path, body):
    request = urllib.request.Request(API + path, data=json.dumps(body).encode(), method='POST',
                                     headers={'Content-Type': 'application/json'})
    try:
        with opener.open(request, timeout=30) as response:
            return response.status
    except urllib.error.HTTPError as error:
        return error.code


def login(password):
    opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
    return opener, post(opener, '/auth/login', {'username': 'admin', 'password': password})


def verified():
    """0 when the final password logs in and the bootstrap password does not."""
    final, bootstrap = read(FINAL), read(BOOTSTRAP)
    _, status = login(final)
    if status != 200:
        print('login with the final password failed: HTTP %d' % status, file=sys.stderr)
        return 1
    _, status = login(bootstrap)
    if status == 200:
        print('the bootstrap password is still accepted', file=sys.stderr)
        return 1
    print('admin uses the final password; the bootstrap password is rejected (HTTP %d)' % status)
    return 0


def main():
    final, bootstrap = read(FINAL), read(BOOTSTRAP)
    if not final or not bootstrap or final == bootstrap:
        print('the final and bootstrap passwords must be set and different', file=sys.stderr)
        return 1
    _, status = login(final)
    if status == 200:
        return verified()
    opener, status = login(bootstrap)
    if status != 200:
        print('bootstrap login failed: HTTP %d' % status, file=sys.stderr)
        return 1
    status = post(opener, '/auth/change-password', {'old_password': bootstrap, 'new_password': final})
    if status != 200:
        print('change-password failed: HTTP %d' % status, file=sys.stderr)
        return 1
    return verified()


if __name__ == '__main__':
    sys.exit(main())
