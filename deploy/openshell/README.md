# OpenShell rendered manifests

Parameterized, pre-rendered OpenShell manifests for platforms that apply
plain Kubernetes YAML with textual `${PARAM}` substitution rather than
installing Helm charts.

The three files are rendered from the upstream charts
([openshell](https://github.com/ai-openshell/openshell), `deploy/helm/openshell`
and `deploy/helm/openshell-workspace`) at the version pinned in `render.sh`:

| File | Chart | Applied in | Creates |
|------|-------|------------|---------|
| `openshell-gateway.yaml` | `openshell` | the gateway namespace | the gateway StatefulSet, the shared supervisor Deployment, services, certgen Job and its RBAC, mTLS bootstrap Secret, gateway ConfigMap |
| `openshell-workspace.yaml` | `openshell-workspace` | the sandbox namespace | the sandbox ServiceAccount, Role, RoleBinding and NetworkPolicy |
| `openshell-credentials.yaml` | `openshell` (credential-secrets RBAC only) | the credentials namespace | the Role/RoleBinding letting the gateway read provider credential Secrets |

## Parameters

Each `${...}` placeholder in a file is substituted by the deployer before it
is applied. The namespace a file is applied to is always `${NAMESPACE}`.

| Parameter | Gateway | Workspace | Credentials |
|-----------|---------|-----------|-------------|
| `NAMESPACE` | gateway namespace | sandbox namespace | credentials namespace |
| `IMAGE_TAG` | image tag (matches the chart version) | - | - |
| `SANDBOX_NAMESPACE` | where sandbox pods are created | - | - |
| `CREDENTIALS_NAMESPACE` | where provider credential Secrets live | - | - |
| `GATEWAY_NAMESPACE` | - | gateway namespace (RoleBinding subject) | gateway namespace (RoleBinding subject) |

## Split ownership

The render deliberately excludes three groups of objects that belong to other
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
new Job instead of failing an in-place update. certgen exits early when its
Secrets already exist, so only the newest Job does work; completed Jobs from
prior versions accumulate and can be pruned by a namespace admin.

## Re-rendering

```sh
./render.sh          # rewrite the three rendered files in place
./render.sh --check  # render to a temp dir and diff; exit 1 on any difference
```

CI runs `./render.sh --check` on every pull request, so a rendered file can
never drift from its values overlay and the pinned chart. To upgrade the
chart: bump `UPSTREAM_COMMIT`, `CHART_VERSION` and `IMAGE_TAG` in
`render.sh`, run `./render.sh`, and commit the result.
