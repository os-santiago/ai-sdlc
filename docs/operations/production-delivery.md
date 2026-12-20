# Production baseline of the delivery demo

The production delivery demo (epic #938) carries a merged change of
`os-santiago/quarkus-super-heroes` to running workloads. This page covers the
baseline it delivers into: a delivery registry, the runtime base image, and
rest-villains and rest-heroes with their PostgreSQL databases in
`ai-sdlc-production`, bootstrapped from fork main. The image build is the
`ai-sdlc-maven-image` Tekton pipeline ([tekton-ci.md](tekton-ci.md)). Another
Quarkus JVM repository, including a single-module one whose `pom.xml` is at
the root, selects its own modules: see [another repository](#another-repository).

## Run it

Needs a cluster installed with `--tekton-ci` (the pipeline, its admission
policy and the Maven cache filled for the repository), podman and `htpasswd`
on the host, and the cluster's ownership record.

```bash
cd deploy/ansible/local-evaluation
ansible-playbook production.yml -e ai_sdlc_cluster=ai-sdlc-quarkus
```

An install with `--delivery` has already applied the `ai-sdlc-production`
Namespace with the same labels and field manager as this role
([delivery-controller.md](delivery-controller.md#enable-it)), so the playbook's
namespace task finds it unchanged; either may run first on a fresh cluster.

The playbook has no preview mode (`--check` is refused). A rerun changes
nothing: it keeps the push credential, reuses the base image while the
registry serves it under the same tag, and keeps the images the Deployments
run (after the bootstrap they belong to the delivery controller). Set
`ai_sdlc_production_rebuild=true` to build new bootstrap images, and
`ai_sdlc_production_revision=<sha>` to bootstrap from a commit other than the
base-branch head. Variables are in `roles/production/defaults/main.yml`.

### Upgrade a legacy database

The production role checks all module database Deployments before applying
any module. If a `data` volume uses `emptyDir`, the role stops by default.
Replacing that pod destroys its rows. The new claim starts empty and the
role does not migrate data. Fresh installs and databases already on claims
need no override.

1. Pause deliveries and client writes. Keep the old database pods running.
   Back up **every** legacy database to protected storage outside the pod.
   In a private backup directory, run the following for heroes. Repeat with
   `villains-db`, `superbad`, `villains_database` and a separate archive
   for villains.

   ```bash
   umask 077
   kubectl -n ai-sdlc-production exec deployment/heroes-db -c postgres -- \
     pg_dump -U superman -d heroes_database -Fc > heroes.dump
   ```

2. Verify each dump by restoring it into a disposable database and checking
   the rows. Stop if any backup or verification fails. If you accept the
   reset of **all** legacy databases, add
   `-e '{"ai_sdlc_production_db_legacy_reset":true}'` to the production
   playbook invocation for this run only. Do not persist this setting.
3. Wait for the new claims to bind and for the applications to finish
   startup and seed their schemas. Plan for the **application's** liveness
   probe before restoring. The database has only a readiness probe. During
   a long restore, table locks can block the random API. Six consecutive
   failed checks (every 10 seconds) restart the application, whose startup
   recreates the schema and can erase the restored rows. If the restore
   could reach that limit, increase the application Deployment's liveness
   `failureThreshold` to cover the timed trial restore plus a safety margin.
   Wait for that rollout and schema seeding to finish **before** restoring.
   Revert the change at the next planned demo reset, since changing the
   pod template again also restarts the application.

   With traffic still paused, restore each
   archive into the corresponding database on its new claim. The following
   replaces the freshly seeded objects in one transaction.

   ```bash
   kubectl -n ai-sdlc-production exec -i deployment/heroes-db -c postgres -- \
     pg_restore -U superman -d heroes_database --clean --if-exists --single-transaction < heroes.dump
   ```

4. Verify row counts and the two random API paths before resuming traffic.
   Keep the verified backups. The demo's `%prod` profile resets the schema
   on each application startup, including a restart after the restore.

## What it creates

| Object | Where | Notes |
| --- | --- | --- |
| zot registry (pinned by digest, the reviewed image of `ai-sdlc-registry`) | `ai-sdlc-delivery` | fixed ClusterIP `10.96.200.50:5000`, 5Gi claim, plain HTTP, anonymous pull, push only for the htpasswd account `ai-sdlc-ci`; default-deny, ingress only from `oci-image-append` pods, the delivery controller's pods (anonymous reads) and the production node address |
| `registry-htpasswd` Secret | `ai-sdlc-delivery` | bcrypt of the generated password |
| `ai-sdlc-registry-push` Secret | `ai-sdlc-ci` | Docker config for `10.96.200.50:5000`, mounted only into the push and attach steps of `oci-image-append` |
| `/etc/containerd/certs.d/registry.ai-sdlc-delivery.svc.cluster.local:5000/hosts.toml` | production node | nodes cannot resolve cluster DNS; containerd 2.3 reads `certs.d` by default and pulls the name from `http://10.96.200.50:5000` |
| `superheroes-jvm-base` | registry | `src/main/docker/Dockerfile.jvm` of both modules without its COPY lines (and EXPOSE), from the pinned `ubi10/openjdk-25-runtime:1.24`, built once with podman and pushed through a loopback `kubectl port-forward`. Nothing in it is specific to the repository: `run-java.sh` starts `/deployments/quarkus-run.jar`, so any Quarkus fast-jar built for Java 25 or older runs on it |
| `rest-villains`, `rest-heroes` + `villains-db`, `heroes-db` (each with a `<db>-data` claim) | `ai-sdlc-production` | restricted Pod Security, `nodeSelector` on the control plane (the workers are tainted for CI), images by digest, NodePorts 30084 and 30083 |

The push credential is generated once into
`$XDG_STATE_HOME/ai-sdlc/<cluster>/production/registry-push.json` (0600, next
to the kubeconfig) and never printed: every task that carries it uses
`no_log`, and it reaches tools only on standard input. Removing the file
rotates it on the next run (both Secrets are rewritten and the registry
restarts). Both credential Secrets carry the credential's revision as the
label `ai-sdlc.io/credential-revision`, read from the API's table view (never
the data); a Secret whose label differs is rewritten, so a run interrupted
between the two writes cannot leave the registry and CI out of step. Each database password is generated into its own Secret once.

The role creates each `<module>-database` Secret before its claim. If the
Secret is missing and `<database Service>-data` already exists, the role
stops even for an orphaned claim. Claim metadata cannot prove the volume
is empty. An initialized PostgreSQL database ignores a new startup password.
Restore the original Secret from backup or reset the database user's
password inside PostgreSQL and recreate the Secret with the matching
`password` key before rerunning the role. The application reads the password
from the Secret only when its container starts, and rerunning the role does not
restart it (the Secret is not part of the applied manifest), so restart the
application right after the Secret matches the database, for example
`kubectl -n <namespace> rollout restart deployment/<module>`. Until then new
connections fail authentication, and a later liveness restart that does connect
recreates the schema through the `%prod` profile, so do not leave the module
running with a mismatched password. For a verified empty pre-provisioned
claim, provision the Secret before running the role.

### Manifests

Adapted from each module's `deploy/k8s/java25-kubernetes.yml`:

- **No `get-data` init container.** The `%prod` profile drops and recreates
  the schema and loads `import.sql`, so **every rollout resets the demo
  data**; each database keeps its data on a PersistentVolumeClaim
  (`<database Service>-data`, `ai_sdlc_production_database_storage`, the
  local-path class on kind and the selected `storage.storageClass` or the
  cluster default on OpenShift). An isolated database pod replacement
  preserves rows while the application stays up (#1258). Restarting the
  kind node also restarts the application, so `%prod` recreates the schema.
- **The application waits for its database.** An init container,
  `wait-for-database`, runs `pg_isready -h <database Service> -p 5432 -d
  <database> -U <user>` every 2 seconds until the database accepts TCP
  connections, and fails after 240 seconds (the kubelet then retries it with
  back-off, and the pod shows `Init:Error`). It uses the database's own
  pinned image (Alpine on kind, Debian on OpenShift), holds no password,
  Secret or volume, and runs under the pod's restricted context (non-root,
  RuntimeDefault seccomp, read-only root filesystem, no capabilities).
  It shares the application's labels, so the application's NetworkPolicy
  (cluster DNS and its database on 5432) and the database's policy (only its
  application) already admit it. Without it, rest-heroes (Hibernate
  Reactive, `drop-and-create`) could start before PostgreSQL accepted
  connections: its schema generation failed with only a warning, the
  application stayed up and ready, and every request answered 500
  (`relation "hero" does not exist`) until it restarted (#1208). The
  delivery controller patches only the application container's image, by
  name, so its rollouts are unchanged.
- **An emptied database leaves the application without its schema.** The
  applications create their schema only at startup. The claim keeps it
  across a recreated database pod, so this is now the rare case — a lost or
  manually emptied volume, not a node reboot (#1256, #1258). While the
  schema is gone the API (`/api/heroes/random`, `/api/villains/random`)
  answers 500 and `/q/health/ready` stays `UP` (it tests only the
  connection). Each application's liveness probe therefore goes through its
  API smoke path, so the kubelet restarts an application left without its
  schema and the restart recreates it (#1257); the probe's
  `failureThreshold` keeps a short database interruption from restarting it.
  The delivery controller's smoke checks and soak use the same API paths,
  so a delivery in progress fails and rolls back instead of certifying
  such a state.
- **`QUARKUS_OTEL_SDK_DISABLED=true`**: no collector runs in the namespace.
- **Datasources** as environment variables: rest-villains uses JDBC
  (`QUARKUS_DATASOURCE_JDBC_URL`), rest-heroes the reactive client
  (`QUARKUS_DATASOURCE_REACTIVE_URL`, verified in its `application.yml` and
  `pom.xml`: `quarkus-reactive-pg-client`, port 8083, `%prod` seeding from
  `import.sql`).
- **Network.** Default deny; each application accepts its port from anywhere
  (NodePort, smoke checks) and reaches only cluster DNS and its database; each
  database accepts only its application and reaches nothing.
- **Exposure.** NodePort by default. On OpenShift,
  `ai_sdlc_production_exposure: route` renders a ClusterIP Service behind an
  edge-TLS Route per module instead, admitted only from the router and the
  delivery controller ([openshift.md](openshift.md#production-routes)).
- **Platform.** kind by default. `ai_sdlc_production_platform: openshift`
  replaces the zot registry, push credential, node mapping and fixed UIDs
  with the integrated registry, a seeded base image and `restricted-v2`
  identities ([openshift.md](openshift.md#production-bootstrap)).

### Bootstrap

For each module whose Deployment does not yet run a registry image, the role
runs `tools/tekton_ci_run.py maven-image` at the base-branch head and deploys
the pushed digest. It then waits for the rollouts and checks from the host,
through the NodePort, `/q/health/ready` (`"UP"`), `/` (the Qute page) and the
API probe (`/api/villains/random`, `/api/heroes/random`).

URLs on the quarkus cluster: `http://<control-plane address>:30084/`
(villains) and `http://<control-plane address>:30083/` (heroes), for example
`http://10.89.0.86:30084/`. The address changes when the cluster is
recreated. The installer reads the current address with `--delivery
--flow-console`, so `--production-url` does not have to be recorded. It
takes the port from the manifest's `delivery.modules[].nodePort`, which must
equal the module's `node_port` here (see
[production link](delivery-controller.md#production-link)).

## Another repository

The role deploys any Quarkus JVM repository whose modules build a fast-jar
(`target/quarkus-app`, the default packaging) offline in the
`ai-sdlc-maven-image` pipeline. Three variables select it, and the base image,
registry and everything else stay as above:

- `ai_sdlc_production_repository`: `owner/name`;
- `ai_sdlc_production_project`: its reviewed Tekton CI catalog
  (`runtime/k8s/deploy/tekton-ci/projects/<name>.json`), which lists each
  module directory as a `supported` module;
- `ai_sdlc_production_modules`: one entry per module, with `name` (a DNS
  label: the image repository, Deployment, Service and Route name), `port`,
  `node_port` (kind) and `smoke` (the API path the role and the liveness probe
  check), plus these optional keys:
  - `path`: the module directory, a key of the catalog's modules, when it
    differs from the name. A single-module repository with `pom.xml` at the
    root uses `"."`: the image pipeline builds the root and pushes the image
    under `name`;
  - `database_service`, `database`, `database_user` and `datasource` (all or
    none): without them the module gets no PostgreSQL, claim, Secret,
    `wait-for-database` init container or datasource environment;
  - `page`: a path whose answer must contain `<html` (default `/`); empty
    skips that check for an application without a page.

The project manifest delivers the same module: `delivery.modules[].name`
is the role's `name`, and `delivery.modules[].path` its `path`, another
`tekton.modules` key (`"."` for a root module), validated fail-closed: a
relative directory without dot segments, declared in `tekton.modules`,
different from the name and used by one module only. The delivery
controller builds that directory and releases the image under the name, and
the chart's admission policy admits each module's image run only from its own
directory. Without `path` nothing changes.

For example, `os-santiago/otel-example-quarkus` (one root module, H2 in
memory, no page) with its catalog
`runtime/k8s/deploy/tekton-ci/projects/otel-example-quarkus.json` and the
manifest [`examples/otel-example-quarkus.project.json`](../../examples/otel-example-quarkus.project.json):

```bash
cd deploy/ansible/local-evaluation
ansible-playbook production.yml -e @- <<'JSON'
{"ai_sdlc_cluster": "ai-sdlc-quarkus",
 "ai_sdlc_production_repository": "os-santiago/otel-example-quarkus",
 "ai_sdlc_production_project": "runtime/k8s/deploy/tekton-ci/projects/otel-example-quarkus.json",
 "ai_sdlc_production_modules": [{"name": "otel-example-quarkus", "path": ".", "port": 8080,
   "node_port": 30080, "smoke": "/api/users", "page": ""}]}
JSON
```

Before the first run, fill the repository's Maven cache through the caches
role or `tools/tekton_ci_run.py maven-dependencies --project <catalog>
--module .` ([tekton-ci.md](tekton-ci.md)): the image build is offline. The
application's `%prod` configuration must start without external services
other than the module's own PostgreSQL. On OpenShift, `./install.sh
openshift up` takes the same selection as `production.repository`,
`production.catalog` and `production.modules`
([openshift.md](openshift.md#production-routes)).

## Limits

- Plain HTTP between the node and the registry, inside the host's kind
  network: demo grade.
- Quarkus JVM fast-jars only (no native image, uber-jar or other framework),
  and PostgreSQL as the only database the role provisions. The base image is
  the JDK 25 runtime.
- Besides cluster administrators, only the delivery controller's service
  account may run `ai-sdlc-maven-image`, and the registry admits only the CI
  push task, the controller's pods (which hold no push credential) and the
  node ([delivery-controller.md](delivery-controller.md)).
