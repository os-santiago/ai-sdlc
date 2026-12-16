# OpenShift operator credential

`./install.sh openshift up`, `status`, `down` and `bridge-sync` talk to the
cluster with the configured `kubeconfig`. On a cluster that authenticates
people through its OAuth server, that kubeconfig usually holds the token of
an `oc login`, which expires after about 24 hours. Every command then fails
with `Unauthorized` until someone logs in again.

The operator credential removes that step. A cluster administrator
bootstraps it **once**. From then on every installer command authenticates
as a dedicated service account with a bounded token that the installer
renews by itself, so nobody has to log in interactively again. This page is
the requirement, the process, the rotation and revocation paths and the
troubleshooting guide. It complements the
[installer service account](openshift.md#installer-service-account), which
is unchanged.

**State: partly verified live.** `tools/test_openshift_operator_credential_install.py`
covers the bootstrap, renewal, revocation, the one-time login and the
configuration against a fake API server. On 2026-12-15 the credential ran on
a live OpenShift 4 beta cluster:

| Path | Live result |
| --- | --- |
| `credentials bootstrap` from a still-valid administrator kubeconfig | verified: the operator identity and its private kubeconfig were created |
| `credentials status` | verified: it reported the credential valid and that the API server accepts the token |
| `up` as the operator identity (an upgrade of an existing installation) | verified: it ran to completion with the operator kubeconfig |
| Renewal of the token before it expires, and the renewal timer | not yet run live |
| `credentials revoke` | not yet run live |
| `--admin-user USER --password-stdin` (the OAuth password login) | not yet run live |

Treat the paths marked "not yet run live" as unit-tested only.

## Requirements

What the operator provides once, at the bootstrap:

| What | Why | Notes |
| --- | --- | --- |
| A cluster administrator login | Creating the operator identity, a ClusterRoleBinding included, needs `cluster-admin` | Either a kubeconfig whose token is still valid (for example right after `oc login`), or the user name with the password on stdin or a file descriptor (`--admin-user USER --password-stdin`). The password is never an argument and is never stored. |
| The configured `kubeconfig` file | Its cluster stanza (server and CA) is pinned into the operator kubeconfig | An expired token in it does not matter: only the server and CA fields are read, one field at a time, never its user. |
| `installerIdentity.mode: serviceaccount` (the default) | The operator identity bootstraps; the installer service account still installs | The configuration refuses `operatorCredential` with `mode: kubeconfig`. |
| An `operatorCredential` block in the configuration (optional before the bootstrap) | Turns the mechanism on | `{}` takes every default. The bootstrap adds the block, with the kubeconfig path, when it is absent. |
| A private place for the credential | The kubeconfig, token file and metadata live in one directory | Default `~/.config/ai-sdlc/operator/<cluster>/`, created with mode 0700. Override it with `operatorCredential.kubeconfig`. |

The administrator login is needed again only to repair or revoke the
credential: after the service account was deleted, after the token expired
unrenewed (the workstation and the cluster were both away for longer than
the token's lifetime), or to remove it.

```json
"operatorCredential": {
  "tokenSeconds": 604800,
  "clusterRole": "cluster-admin"
}
```

**This creates a standing cluster-admin ServiceAccount** in the cluster, and
its renewable token on the workstation. `examples/openshift-beta.json` opts
in with exactly this block, because the beta's maintainers asked for an
installation that never needs a login again. Remove the block to keep the
previous posture: a personal administrator login for every command, and no
standing identity.

| Field | Default | Meaning |
| --- | --- | --- |
| `kubeconfig` | `~/.config/ai-sdlc/operator/<cluster>/kubeconfig` | Where the operator kubeconfig is written. Its token file and metadata sit beside it. The bootstrap records the path here. A relative path is resolved against the configuration file's directory. |
| `tokenSeconds` | `604800` (7 days) | Requested lifetime of each token, from 3600 (1 hour) to 2592000 (30 days). The API server may grant less, and renewal follows what it granted. |
| `clusterRole` | `cluster-admin` | The ClusterRole bound to the operator. See [why cluster-admin](#why-cluster-admin). |
| `longLivedToken` | `false` | Opt-in only, not recommended. See [long-lived token](#long-lived-token-opt-in). |

## Design

### Two identities, two jobs

| Identity | Does | Credential |
| --- | --- | --- |
| `system:serviceaccount:ai-sdlc-operator:ai-sdlc-operator` (new) | Everything the configured administrator did: the bootstrap tier of `up` (OLM operators, sandbox runtime, Group, the installation's namespaces, the installer identity and its guard policies), `status`, `bridge-sync`, the administrator steps of `down`, and minting each run's installer token | A bounded TokenRequest token, renewed by itself, in a private kubeconfig |
| `system:serviceaccount:ai-sdlc-system:ai-sdlc-installer` (unchanged, #1205) | The installer, Helm, the production role and `down`'s removal of the installation | A per-run token minted by the identity above, removed when the run ends |

The operator identity takes the place of the human administrator's
kubeconfig, nothing more. The two-tier model and the
[guard policies](openshift.md#guard-policies) of the installer service
account stay as they are.

### Why not reuse the installer service account

Making `ai-sdlc-installer` the long-lived operator credential would collapse
the two tiers. The installer cannot run the bootstrap tier by design: it
holds no namespace create, no escalate, no OLM rights, and admission guards
deny it any change that would widen its own rights. Giving it those rights,
plus a token that renews itself, would make every guard pointless and leave
a self-renewing credential with the installer's reach on the workstation.
A separate identity keeps the installer's least privilege intact and keeps
the credential that renews itself out of the install tier.

### Why cluster-admin

The bootstrap tier creates ClusterRoles, ClusterRoleBindings, OLM
Subscriptions, ValidatingAdmissionPolicies and namespaces. To create the
installer's ClusterRoles an identity needs either every permission they
grant or `escalate`, and to bind them it needs `bind`. With `escalate` and
`bind` on RBAC it can grant itself anything. So any identity able to run
the bootstrap tier is cluster-admin-equivalent, however its rules are
listed. A hand-written role would grant the same power while looking
narrower, and would break whenever an installer version needs one more
kind. The operator is therefore bound to `cluster-admin` explicitly, which
is honest and easy to audit.

`clusterRole` accepts another ClusterRole for an organisation that maintains
its own. The bootstrap tier then fails on whatever that role lacks, and
renewal keeps working, because renewal never depends on the bound role (see
below).

### RBAC granted

| Object | Scope | Grants |
| --- | --- | --- |
| Namespace `ai-sdlc-operator` | cluster | Holds the identity, apart from the installation's namespaces |
| ServiceAccount `ai-sdlc-operator` | `ai-sdlc-operator` | `automountServiceAccountToken: false`: no pod gets its token |
| ClusterRoleBinding `ai-sdlc-operator` | cluster | `operatorCredential.clusterRole` (default `cluster-admin`) to that service account only |
| Role and RoleBinding `ai-sdlc-operator-token` | `ai-sdlc-operator` | `create` on `serviceaccounts/token`, `resourceNames: [ai-sdlc-operator]`: a token for itself, nothing else |

`cluster-admin` already includes the token permission, so the Role is
redundant with the default role. It is there so that renewal is an explicit,
reviewable grant that survives a narrower `clusterRole`.

Each object carries `ai-sdlc.io/operator-credential-cluster: <cluster>` and
the cluster UID, never the installer's ownership annotations. `down` selects
what carries those annotations, so it never touches the operator identity.
The bootstrap refuses any of these objects that exists without its marker:
it never adopts a foreign object.

### Token lifetimes and renewal

| Token | Lifetime | Renewed |
| --- | --- | --- |
| Operator token | `operatorCredential.tokenSeconds`, default 7 days (1 hour to 30 days), or less if the API server caps it | Before any command acts, once less than half of the lifetime the server granted is left (3.5 days by default), with a TokenRequest by the service account itself. Optionally twice a day by the [renewal timer](#optional-renewal-timer). |
| Installer token (unchanged) | `installerIdentity.tokenSeconds`, default 1 hour | Per run, minted by the operator, refreshed after a third of its lifetime while the run lasts |
| One-time OAuth token of the `--admin-user` login | The OAuth server's default (about 24 hours) | Never: it is deleted when the bootstrap ends |

The lifetime comes from the token's `exp` minus `iat`, decoded in memory.
Both claims come from the server's clock, so a skewed workstation clock does
not change the cadence, and a capped duration renews earlier.

Before acting, every command does one of four things:

1. The token is fresh: one `kubectl auth whoami` (a SelfSubjectReview)
   confirms the API server still accepts it and that it names the operator.
2. Renewal is due: a TokenRequest with the current token; the new token
   replaces the old one atomically.
3. The API server rejects an unexpired token (`401`), for example because
   the service account was deleted or recreated: the command renews with the
   configured administrator kubeconfig if that one still authenticates.
   Otherwise it stops and prints the bootstrap command.
4. The token has expired: the same as 3. An expired token cannot renew
   itself.

When renewal fails for a reason that leaves the current token valid (the
cluster is unreachable, or the token Role was removed), the command prints
a warning and goes on, as long as at least 6 hours of the token are left
(half the lifetime for tokens under 12 hours). Six hours covers a long `up`,
which can wait an hour for Kata alone; the operator token is not renewed
during a run. `credentials refresh` exits 1 on such a failure, so the timer's
unit reports it.

`status` and `down --plan` are read-only here too: they never renew or write
a file. They report a due renewal (`renewalDue`), and they still stop on an
expired or rejected token.

### Files

```text
~/.config/ai-sdlc/operator/<cluster>/      0700
├── kubeconfig        0600  server + CA pinned at bootstrap, context = configured context, user: tokenFile
├── token             0600  the current token (never printed)
├── credential.json   0600  metadata, no secret: cluster UID, mode, role, expiry, renewed at/by
└── .lock             0600  one renewal at a time
```

Every write goes to a temporary 0600 file that is renamed over the target,
so kubectl, Helm or a concurrent command never read a partial file. A
command refuses the credential when one of the files is readable by other
users, is a symbolic link or belongs to another user, and when the directory
is not a plain 0700 directory of the same user (a renewal tightens a looser
mode; `status` only refuses it). The kubeconfig keeps
the configured context's name, so the installer's ownership record and the
production role, which name that context, keep working. kubectl and Helm
reread a `tokenFile`, so a renewal during a long `up` reaches them at once.
After `up` runs with the credential, the installer's state copy of the
kubeconfig names this token file (`./install.sh console` and the production
role use it). `credentials revoke` restores that copy to the configured
kubeconfig.

## Install process

### First installation

Add the block, then either let the first `up` bootstrap it with the
configured administrator kubeconfig:

```bash
oc login --server https://api.CLUSTER:6443 --kubeconfig ~/.kube/ocp.kubeconfig   # interactive, once
./install.sh openshift up --config ocp.json
```

or bootstrap it explicitly first, which also works without a valid
administrator kubeconfig. On a fresh workstation, fetch the pinned kubectl
and helm first (`./install.sh tools`); only `up` downloads them itself:

```bash
./install.sh tools
./install.sh openshift credentials bootstrap --config ocp.json --admin-user kubeadmin --password-stdin
./install.sh openshift up --config ocp.json
```

With `--password-stdin` a terminal prompts without echo, and a pipe is read
up to its first newline (for example `--password-stdin < /run/secrets/pw`).
`--password-fd N` reads descriptor N instead. The login is OpenShift's
challenging OAuth client, the same one `oc login` uses. The password is sent
only over TLS that verifies the API server against the kubeconfig's CA and
the OAuth Route against the system roots, the kubeconfig's CA and
`--oauth-ca-file FILE`. A kubeconfig with `insecure-skip-tls-verify`,
`proxy-url` or `tls-server-name` is refused for the login: use `oc login`
and the first form instead. Whatever the login, a configured kubeconfig with
`insecure-skip-tls-verify` is refused, because the operator kubeconfig would
keep it forever. `proxy-url` and `tls-server-name` are copied into the
operator kubeconfig: kubectl still verifies the server certificate through
the proxy and against that name. The OAuth token lives in a private temporary directory
(0700/0600), and the bootstrap deletes it (as `oc logout` does) before it
returns.

The bootstrap then:

1. confirms the login authenticates and is not the operator itself, and that
   the cluster UID matches the installer's record of this cluster name and
   any earlier credential;
2. creates or confirms the objects in [RBAC granted](#rbac-granted),
   bringing their rules, subjects and role to the configured ones;
3. mints the first token as the administrator and writes the kubeconfig,
   token and metadata;
4. checks as the new kubeconfig that `kubectl auth whoami` names the operator
   and, waiting up to 60 s for every kube-apiserver's RBAC cache, that
   `kubectl auth can-i create serviceaccounts/ai-sdlc-operator --subresource
   token` answers `yes`;
5. records `operatorCredential.kubeconfig` in the configuration file
   (rewritten atomically, same mode).

The bootstrap is idempotent. Run it again at any time to repair the
credential.

### Every later command

```bash
./install.sh openshift up      --config ocp.json
./install.sh openshift status  --config ocp.json   # includes operatorCredential: expiry, renewal, API answer
./install.sh openshift down    --config ocp.json
./install.sh openshift credentials status  --config ocp.json   # exit 1 when expired or rejected
./install.sh openshift credentials refresh --config ocp.json   # renew now; exit 1 when the renewal failed
```

Each command prints `{"operatorCredential": ...}` on stderr: whether it
renewed and when the token expires. It never prints the token. `up --plan`
names the operator identity under `identities.admin`. A password, or a
password fragment, never appears in an error: input that is not valid UTF-8
or too long is refused with a fixed message. Until the bootstrap
runs, commands other than `up` say so and use the configured kubeconfig.

### Optional renewal timer

Commands renew the credential themselves, so the timer only matters when no
command runs for longer than half the token's lifetime. The repository ships
a systemd template and installs nothing:
[`deploy/openshift/ai-sdlc-operator-credential-refresh.service`](../../deploy/openshift/ai-sdlc-operator-credential-refresh.service)
and its `.timer`. It runs `./install.sh openshift credentials refresh --if-due`
twice a day, and catches up after boot. `--if-due` makes no API call until
half the lifetime has passed. The installation steps are in the unit's
header. Run it as the user that owns the credential (root on the beta host).
The [bridge-sync timer](remote-model-bridge.md#keep-it-matched-bridge-sync),
when installed, renews too, because `bridge-sync` is an installer command.

## Cluster restarts and auto-stop

- **Restarts.** Service account tokens are signed JWTs that the API server
  verifies with its service account signing keys. A restart does not
  invalidate them, unlike a lost OAuth session. OpenShift keeps earlier
  public keys trusted after a signing key rotation, so a rotation is not
  expected to invalidate an issued token either. If it ever does, the next
  command takes path 3 above.
- **Auto-stop.** A token keeps its wall-clock expiry while the cluster is
  stopped. A command, or the timer, renews it once half the lifetime has
  passed. A cluster stopped for less than half of `tokenSeconds` (3.5 days
  by default) resumes without any login. A cluster stopped for less than the
  full lifetime resumes too, once one command runs before the expiry. Raise
  `tokenSeconds` (up to 30 days) for clusters that stay off longer, or
  accept one bootstrap after long pauses.
- **Workstation off.** The same rule applies, measured from the last
  renewal.

## Rotation and revocation

| Goal | Command | Effect |
| --- | --- | --- |
| Rotate now | `credentials refresh --config FILE` | A new token from the service account itself. Earlier tokens stay valid until their own expiry: TokenRequest tokens cannot be revoked one by one. |
| Invalidate every token now and start over | `oc delete serviceaccount ai-sdlc-operator -n ai-sdlc-operator`, then `credentials bootstrap` | Deleting the service account invalidates every token issued for it. The bootstrap recreates it. |
| Remove the credential | `credentials revoke --config FILE [--admin-user USER --password-stdin] [--yes]` | Confirms by cluster name unless `--yes`. With a working administrator kubeconfig, or the login, it deletes the long-lived Secret (if any), the token Role and RoleBinding, the ClusterRoleBinding, the service account (which invalidates every token) and the Namespace. It then removes the local files and the `operatorCredential` block from the configuration, and prints the block so it can be restored. |
| Remove it without an administrator | the same, without a valid administrator | The operator removes its own rights: the long-lived Secret (if any), the token Role and RoleBinding, then the ClusterRoleBinding. It never leaves a privileged binding to a name someone could recreate. It reports the rightless service account and Namespace for an administrator to delete. |
| The cluster no longer exists | `credentials revoke --config FILE --local-only --yes` | Removes only the local files and the block. |

`down` keeps the operator identity and its kubeconfig, so a `down` and `up`
cycle needs no login. Run `credentials revoke` after `down` to remove it as
well. `down --forget-state` does not touch the credential either.

## Long-lived token (opt-in)

`"longLivedToken": true` makes the bootstrap create a
`kubernetes.io/service-account-token` Secret, `ai-sdlc-operator-long-lived`,
and store its token instead of a TokenRequest token. **That token never
expires.** It stays valid until the Secret or the service account is
deleted. Anyone who copies the token file then holds a permanent
cluster-admin credential, and nothing on the workstation can limit that.
Use it only where a bounded token is impossible, for example a cluster
stopped for months, and keep the host's disk encrypted and its backups
access-controlled. `tokenSeconds` does not apply. Commands still check it
with one review, and with a rejected token they re-read the Secret as the
administrator. Setting the field back to `false` and running the bootstrap
deletes the Secret, which revokes that token, and returns to bounded tokens.

## Security considerations

- The operator identity is cluster-admin-equivalent ([why](#why-cluster-admin)).
  Treat its directory like the cluster's `auth/kubeconfig`. Its token is
  bounded (7 days by default) and only renewed while someone uses it, so a
  deleted or abandoned copy lapses on its own.
- **The residual risk is renewal itself.** A stolen, unexpired token can
  mint new tokens for the same identity until an administrator deletes the
  service account. That is the price of never logging in again. Mitigations:
  the files are 0600 in a 0700 directory and refused when other users can
  read them; the identity is distinct in the API audit log
  (`system:serviceaccount:ai-sdlc-operator:ai-sdlc-operator`), so its use
  can be alerted on; and deleting the service account revokes every token at
  once.
- Tokens and passwords are never printed, logged, passed as an argument or
  sent to kubectl as input. Tokens come from kubectl's stdout or from a
  Secret (the opt-in), are decoded only in memory, and are written only to
  the token file.
- The kubeconfig pins the server and CA of the configured kubeconfig, read
  one field at a time with `kubectl config view --minify`, and refuses a
  non-HTTPS server. The metadata pins the cluster UID: a bootstrap against a
  recreated cluster is refused until `credentials revoke --local-only`.
- The installer service account and its guards are unchanged: the operator
  mints each run's installer token as the administrator did before.
- With `install.tektonCI`, the operator is never added to the
  [administrator Group](openshift.md#administrator-group). The Group lists
  `admins.users` (people), and the installer service account is exempted by
  its user name as before.

## Troubleshooting

| Message | Cause | Fix |
| --- | --- | --- |
| `The operator credential (...) expired at T. It cannot renew itself...` | No command or timer ran for longer than the token lifetime | `credentials bootstrap --config FILE --admin-user USER --password-stdin` |
| `... is rejected by the API server (... Unauthorized ...)` | The service account was deleted or recreated, or (rarely) its signing key changed | The same bootstrap. Check the audit log if nobody deleted it on purpose. |
| `WARNING: renewing the operator token failed (... forbidden ...) (the Role ai-sdlc-operator-token or its binding was removed ...)` | The token Role or its binding is missing, and the bound role does not grant the token either | Rerun the bootstrap before the printed expiry. |
| `WARNING: renewing the operator token failed (Unable to connect ...)` | The cluster is stopped or unreachable | Nothing: the next command or timer tick renews it. |
| `... is readable by other users (mode 644); refusing...` | A file of the credential lost its 0600 mode | `chmod 600` it. If others could read it, revoke the credential and bootstrap again. |
| `The operator kubeconfig ... authenticates as "X", not system:serviceaccount:...` | The kubeconfig was edited or replaced | Run the bootstrap again (it rewrites the kubeconfig). |
| `NOTE: operatorCredential is configured but not bootstrapped yet` | The block exists, no credential was written | Run `up` once, or `credentials bootstrap`. |
| `The bootstrap kubeconfig does not authenticate (unauthorized ...)` | The administrator token in `kubeconfig` has expired | Use `--admin-user USER --password-stdin`, or `oc login` first. |
| `The OAuth server's certificate is not trusted` | The OAuth Route uses an ingress CA that is neither public nor the API CA | `--oauth-ca-file` with the ingress CA, or `oc login` and the plain bootstrap. |
| `The cluster publishes no HTTPS OAuth authorization endpoint` | The cluster uses an external OIDC provider, without OpenShift OAuth | Get an administrator kubeconfig from the provider's flow and run the plain bootstrap. |
| `... exists but this installation's credential bootstrap did not create it ...; it is never adopted` | A namespace, service account or binding with the operator's name exists | Remove it, or ask who owns it. |
| `The operator credential at ... belongs to another cluster (recreated?)` | The cluster was recreated under the same name | `credentials revoke --local-only --yes`, then bootstrap. |

## Migrating an existing installation

An installation made before this change keeps working as it was. To move it
to the operator credential:

1. Add `"operatorCredential": {}` to its configuration (or let step 2 add it).
2. Bootstrap once: `./install.sh openshift credentials bootstrap --config FILE`
   with a fresh `oc login` in the configured kubeconfig, or with
   `--admin-user USER --password-stdin`.
3. Check: `./install.sh openshift credentials status --config FILE` reports
   `"valid": true` and `"apiServer": "accepts the token"`.
4. Optionally run `up`. It now runs as the operator and changes nothing else
   (it is idempotent), and the installer's state copy of the kubeconfig then
   names the operator token.
5. Optionally install the [renewal timer](#optional-renewal-timer).
