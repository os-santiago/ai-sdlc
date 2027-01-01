# Security policy

## Reporting a vulnerability

Report potential vulnerabilities privately through GitHub's private
vulnerability reporting for this repository: the **Security** tab, then
**Report a vulnerability**
([direct link](https://github.com/os-santiago/ai-sdlc/security/advisories/new)).
This is the only private disclosure channel; there is no security email
address. Do not include credentials, private keys, internal endpoints, or
exploit details in public issues, pull requests or discussions.

For the trust boundaries, credentials and data flows of the runtime, see the
[security overview](docs/security-overview.md).

Security reports should identify the affected component, deployment surface,
the ai-sdlc release or full commit SHA, observable impact, and a safe
reproduction path. Use placeholders for anything secret: a report never needs
a real token to be understood.

## Supported scope

The active runtime is under `runtime/k8s/`, with the installer
(`install.sh`, `get.sh`, `tools/`) and the deployment surfaces under
`deploy/` and `runtime/k8s/deploy/`. Repository quality and security
workflows under `.github/workflows/` remain supported. Findings in the
retired Actions AI-SDLC runtime should identify the historical deprecation
tag explicitly.

### During the community beta (`v0.2.0-beta.1`)

The beta is a pre-release for disposable clusters, not a production-supported
release ([beta testing guide](docs/beta-testing.md)). Fixes land on `main`
and in the next pre-release; earlier pre-releases are not patched.

In scope, on `main` and the latest pre-release:

- escape from the sandbox boundary the runtime relies on (the sandbox
  RuntimeClass, Kata or gVisor, with its offline NetworkPolicy and pod
  security), or a way to run generated code without it;
- a candidate, issue text or model answer that gains authority it should not
  have: changing files outside the publication scope, approving or merging
  its own change, or bypassing admission, verification, independent review
  or the merge gate;
- disclosure of credentials or Secret data by the installer, the runtime, the
  flow console, the factory API, logs or the comments the runtime posts;
- the installer's handling of the operator credential, the installer service
  account and the model credential;
- the bootstrap's trust chain (`get.sh` and image signature verification).

Out of scope:

- an installation that uses the `crun` fallback RuntimeClass, which by
  design gives no kernel sandbox (report it if the runtime selects it
  without being asked);
- the maintainers' remote model bridge kit, a development convenience;
- findings that need cluster-admin, or control of the tester's model
  endpoint or GitHub account, beyond what the documented design already
  grants;
- the fact that the operator ServiceAccount is `cluster-admin`: the
  [operator credential](docs/operations/openshift-operator-credential.md)
  grants that role on purpose. A way for anyone other than its owner to
  obtain its token, or rights or objects beyond what that page describes,
  is in scope;
- vulnerabilities in a tester's own repository or model provider.

## What never to share

Never paste these into an issue, pull request, discussion, or a private
report:

- GitHub tokens, model endpoint tokens or API keys, and the model credential
  file;
- passwords, including the administrator password of the operator
  credential bootstrap;
- kubeconfigs, the operator credential directory
  (`~/.config/ai-sdlc/operator/...` by default) and service account tokens;
- Secret data, including the output of `oc get secret` or `kubectl get
  secret -o yaml`, and Helm release storage;
- private keys;
- private endpoint URLs and host names, cluster API server URLs, Route
  hosts, apps domains and cluster UIDs. Remove `productionUrl`,
  `consoleRoutes`, `production.routes` and `clusterUID` from factory API or
  `openshift status` output before attaching it;
- code or issue text from a private repository.

If you shared one of these by mistake, revoke or rotate it first, then tell
us through private vulnerability reporting so the public copy can be
removed.
