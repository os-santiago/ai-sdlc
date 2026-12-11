# Production baseline of the delivery demo

The production delivery demo (epic #938) carries a merged change of
`os-santiago/quarkus-super-heroes` to running workloads. This page covers the
baseline it delivers into: a delivery registry, the runtime base image, and
rest-villains and rest-heroes with their PostgreSQL databases in
`ai-sdlc-production`, bootstrapped from fork main. The image build is the
`ai-sdlc-maven-image` Tekton pipeline ([tekton-ci.md](tekton-ci.md)).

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

## What it creates

| Object | Where | Notes |
| --- | --- | --- |
| zot registry (pinned by digest, the reviewed image of `ai-sdlc-registry`) | `ai-sdlc-delivery` | fixed ClusterIP `10.96.200.50:5000`, 5Gi claim, plain HTTP, anonymous pull, push only for the htpasswd account `ai-sdlc-ci`; default-deny, ingress only from `oci-image-append` pods, the delivery controller's pods (anonymous reads) and the production node address |
| `registry-htpasswd` Secret | `ai-sdlc-delivery` | bcrypt of the generated password |
| `ai-sdlc-registry-push` Secret | `ai-sdlc-ci` | Docker config for `10.96.200.50:5000`, mounted only into the push step of `oci-image-append` |
| `/etc/containerd/certs.d/registry.ai-sdlc-delivery.svc.cluster.local:5000/hosts.toml` | production node | nodes cannot resolve cluster DNS; containerd 2.3 reads `certs.d` by default and pulls the name from `http://10.96.200.50:5000` |
| `superheroes-jvm-base` | registry | `src/main/docker/Dockerfile.jvm` of both modules without its COPY lines (and EXPOSE), from the pinned `ubi10/openjdk-25-runtime:1.24`, built once with podman and pushed through a loopback `kubectl port-forward` |
| `rest-villains`, `rest-heroes` + `villains-db`, `heroes-db` | `ai-sdlc-production` | restricted Pod Security, `nodeSelector` on the control plane (the workers are tainted for CI), images by digest, NodePorts 30084 and 30083 |

The push credential is generated once into
`$XDG_STATE_HOME/ai-sdlc/<cluster>/production/registry-push.json` (0600, next
to the kubeconfig) and never printed: every task that carries it uses
`no_log`, and it reaches tools only on standard input. Removing the file
rotates it on the next run (both Secrets are rewritten and the registry
restarts). Both credential Secrets carry the credential's revision as the
label `ai-sdlc.io/credential-revision`, read from the API's table view (never
the data); a Secret whose label differs is rewritten, so a run interrupted
between the two writes cannot leave the registry and CI out of step. Each database password is generated into its own Secret once.

### Manifests

Adapted from each module's `deploy/k8s/java25-kubernetes.yml`:

- **No `get-data` init container.** The `%prod` profile drops and recreates
  the schema and loads `import.sql`, so **every rollout resets the demo
  data**; the databases use `emptyDir`.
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

## Limits

- Plain HTTP between the node and the registry, inside the host's kind
  network: demo grade.
- Besides cluster administrators, only the delivery controller's service
  account may run `ai-sdlc-maven-image`, and the registry admits only the CI
  push task, the controller's pods (which hold no push credential) and the
  node ([delivery-controller.md](delivery-controller.md)).
