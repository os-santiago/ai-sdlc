"""CodeQL regression fixture for tools/secret_ref.py (#1827). Never imported by shipped code.

tools/check_codeql_fixture.py copies this file and tools/secret_ref.py into a scratch directory, builds a CodeQL
database from them and runs the sensitive-data queries listed there. A line ending in a codeql-expect marker must
get exactly the named alerts, a line ending in a codeql-residual marker may or may not get the named alert (and
no other), and every other line none:

* the Secret-name cases (SecretRef, rendered through .name) must stay silent;
* the real-value cases must keep alerting, including a value next to a SecretRef name and a value stored into an
  attribute of another object, so the type cannot hide a real leak;
* the plain-string name case documents the false positive the type exists to avoid;
* the residual cases offer a value to SecretRef by every route known to escape CodeQL; SecretRef refuses them at
  run time (tools/test_secret_ref.py).
"""
import getpass
import hashlib
import json
import os
import secrets
import sys

import secret_ref
from secret_ref import SecretRef

NAMESPACE = 'example'
SIM_SECRET = SecretRef('lightwell-sim-token')
ORTELIUS_SECRETS = (SecretRef('arangodb'), SecretRef('ortelius-admin'))
PLAIN_SECRET = 'lightwell-sim-token'


class Holder:
    name = None


def secret_names_through_secret_ref(steps):
    steps.append('generate a token into %s/%s (never printed)' % (NAMESPACE, SIM_SECRET.name))
    for name in (ref.name for ref in ORTELIUS_SECRETS):
        steps.append('keep Secret %s/%s' % (NAMESPACE, name))
    for step in steps:
        print('would: %s' % step)
    print(json.dumps({'secrets': [ref.name for ref in ORTELIUS_SECRETS]}))


def scoped_secret_names(repository):
    print(json.dumps({'secrets': [ref.scoped(repository).name for ref in ORTELIUS_SECRETS]}))


def secret_names_stored(path):
    with open(path, 'w') as output:
        output.write(json.dumps({'secret': SIM_SECRET.name}))


def plain_string_name_is_the_false_positive():
    print('create the Secret %s' % PLAIN_SECRET)  # codeql-expect: py/clear-text-logging-sensitive-data


def real_password_is_reported():
    password = getpass.getpass()
    print('the password is %s' % password)  # codeql-expect: py/clear-text-logging-sensitive-data


def real_value_next_to_a_secret_ref_is_reported():
    admin_password = secrets.token_hex(20)
    print('%s/%s holds %s' % (NAMESPACE, SIM_SECRET.name, admin_password))  # codeql-expect: py/clear-text-logging-sensitive-data


def real_secret_from_the_environment_is_reported():
    api_secret = os.environ.get('EXAMPLE')
    sys.stdout.write(json.dumps({'value': api_secret}))  # codeql-expect: py/clear-text-logging-sensitive-data


def real_value_stored_in_another_object_is_reported():
    # Only object taint stops at an attribute read: a value stored into a field is still tracked.
    holder = Holder()
    holder.name = getpass.getpass()
    print('the value is %s' % holder.name)  # codeql-expect: py/clear-text-logging-sensitive-data


# Values offered to a SecretRef however it is reached. CodeQL 2.27.7 does not report these (a codeql-residual line
# may or may not be reported); they are closed at run time instead: SecretRef accepts only names in
# secret_ref.DECLARED and recomputes name from validated parts on every read (tools/test_secret_ref.py,
# SecretRefTests.test_no_path_puts_a_value_in_a_secret_ref).
def value_through_the_constructor():
    password = getpass.getpass()
    print('the Secret is %s' % SecretRef(password).name)  # codeql-residual: py/clear-text-logging-sensitive-data


def value_through_an_instance_class():
    password = getpass.getpass()
    print('the Secret is %s' % SIM_SECRET.__class__(password).name)  # codeql-residual: py/clear-text-logging-sensitive-data


def value_through_type_of_an_instance():
    password = getpass.getpass()
    print('the Secret is %s' % type(SIM_SECRET)(password).name)  # codeql-residual: py/clear-text-logging-sensitive-data


def value_through_object_new():
    password = getpass.getpass()
    ref = object.__new__(type(SIM_SECRET))
    object.__setattr__(ref, '_base', password)
    print('the Secret is %s' % ref.name)  # codeql-residual: py/clear-text-logging-sensitive-data


def value_through_a_string_lookup():
    password = getpass.getpass()
    print('the Secret is %s' % getattr(secret_ref, 'Secret' 'Ref')(password).name)  # codeql-residual: py/clear-text-logging-sensitive-data


def real_value_stored_is_reported(path):
    password = getpass.getpass()
    with open(path, 'w') as output:
        output.write(password)  # codeql-expect: py/clear-text-storage-sensitive-data


def real_password_weakly_hashed_is_reported():
    password = getpass.getpass()
    return hashlib.sha256(password.encode()).hexdigest()  # codeql-expect: py/weak-sensitive-data-hashing
