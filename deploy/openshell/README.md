# OpenShell rendered manifests

Parameterized, pre-rendered OpenShell templates for platforms that apply
plain Kubernetes YAML with textual `${PARAM}` substitution rather than
installing Helm charts.

Each file is a single OpenShift Template (`template.openshift.io/v1`): the
rendered objects under `objects`, and every `${...}` placeholder the objects
use declared under `parameters` as required and without a default. The
deployer runs `oc process` with values for all of them; an unset parameter
fails processing instead of deploying a placeholder.

The three files are rendered from the upstream charts
([openshell](https://github.com/ai-openshell/openshell), `deploy/helm/openshell`
and `deploy/helm/openshell-workspace`) at the version pinned in `render.sh`:

| File | Chart | Applied in | Creates |
|------|-------|------------|---------|
| `openshell-gateway.yaml` | `openshell` | the gateway namespace | the gateway StatefulSet, the shared supervisor Deployment, services, certgen Job and its RBAC, mTLS bootstrap Secret, gateway ConfigMap |
| `openshell-workspace.yaml` | `openshell-workspace` | the sandbox namespace | the sandbox ServiceAccount, Role, RoleBinding and NetworkPolicy |
| `openshell-credentials.yaml` | `openshell` (credential-secrets RBAC only) | the credentials namespace | the Role/RoleBinding letting the gateway read provider credential Secrets |

Telemetry is off (`server.telemetryEnabled: false`): no anonymous usage data
leaves the cluster. The gateway passes the same value to the sandbox
supervisors it launches, so one switch covers gateway, supervisors and
sandboxes.

## Parameters

| Parameter | Gateway | Workspace | Credentials |
|-----------|---------|-----------|-------------|
| `NAMESPACE` | gateway namespace | sandbox namespace | credentials namespace |
| `IMAGE_TAG` | image tag (matches the chart version) | - | - |
| `SANDBOX_NAMESPACE` | where sandbox pods are created | - | - |
| `CREDENTIALS_NAMESPACE` | where provider credential Secrets live | - | - |
| `GATEWAY_NAMESPACE` | - | gateway namespace (RoleBinding subject) | gateway namespace (RoleBinding subject) |

## Split ownership

The render deliberately excludes groups of objects that belong to other
owners:

- **Cluster-scoped RBAC** (`rbac.clusterScoped.create: false`): the
  ClusterRole/ClusterRoleBinding the shared workspace mode needs are applied
  by a cluster admin out of band, so the rest of the install needs only
  namespace-scoped permissions. The out-of-band binding must use the chart's
  default names (`openshell-node-reader-<namespace>`), which stay valid
  because the gateway ServiceAccount name (`openshell`) and namespace are
  unchanged.
- **Workspace prerequisites** (`workspaceResources.enabled: false`): the
  sandbox ServiceAccount/Role/RoleBinding/NetworkPolicy come from the
  `openshell-workspace` chart, applied in the sandbox namespace
  (`openshell-workspace.yaml`).
- **The credentials Namespace object** (`createNamespace: false`): the
  namespace itself is platform-owned; only the Role/RoleBinding inside it are
  rendered here.
- **The supervisor PodDisruptionBudget**: with one supervisor replica it does
  nothing, so it is not rendered and the namespace needs no policy
  permissions.

## Prerequisites

- The `agents.x-k8s.io` Sandbox CRDs and their controller must exist in the
  cluster before the gateway manifests are applied. The chart's install-time
  preflight check cannot run in an offline render
  (`agentSandbox.preflight.enabled: false`), so nothing in these files verifies
  it.
- The OpenShift restricted-v2 SCC assigns UID/GID ranges per namespace, so the
  overlays drop the chart's fixed IDs (`runAsUser`, `runAsGroup`, `fsGroup`);
  this mirrors upstream's own OpenShift CI overlay.

## Certgen Job naming

The certgen Job's pod template changes between chart versions and Jobs are
immutable, so every chart version gets its own Job name:
`openshell-certgen-<version with dashes>`. A chart upgrade therefore creates a
new Job instead of failing an in-place update. `ttlSecondsAfterFinished: 300`
removes a finished Job after five minutes, so nothing accumulates. At the next
deploy after that, the Job is simply created again — and does nothing, because
certgen exits early when its Secrets already exist.

## Re-rendering

```sh
./render.sh          # rewrite the three rendered files in place
./render.sh --check  # render to a temp dir and diff; exit 1 on any difference
```

CI runs `./render.sh --check` as a step of the `check` job whenever a pull
request (or merge-queue entry) changes `deploy/openshell/`, so a rendered file
can never drift from its values overlay and the pinned chart, and a
get.helm.sh outage cannot fail unrelated pull requests. To upgrade the chart:
bump `UPSTREAM_COMMIT` and `CHART_VERSION` in `render.sh`, run `./render.sh`,
and commit the result. `IMAGE_TAG` is not set here: the image tag value lives
with the deployer, substituted into the `${IMAGE_TAG}` placeholder at deploy
time.
