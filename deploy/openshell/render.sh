#!/usr/bin/env bash
# Renders the committed OpenShell manifests in this directory from the pinned
# upstream charts, so a pull request can prove they match the chart.
#
#   openshell-gateway.yaml     openshell chart, release in the gateway
#                              namespace, workspace resources, cluster-scoped
#                              RBAC and the supervisor PodDisruptionBudget
#                              excluded
#   openshell-workspace.yaml   openshell-workspace chart, release in the sandbox
#                              namespace
#   openshell-credentials.yaml credential-secrets Role/RoleBinding from the
#                              openshell chart, applied in the credentials
#                              namespace
#
# Each file is a single OpenShift Template (template.openshift.io/v1) with the
# rendered objects in `objects` and every ${...} placeholder declared in
# `parameters` (required, no default). The deploy tool loads the file with
# yaml.safe_load and runs `oc process`, so multi-document YAML cannot be
# deployed.
#
# The ${...} strings in the overlays and the rendered files are literal
# placeholders: the deployer's platform substitutes them before applying,
# so no environment's names are baked into the repository.
#
# Usage:
#   ./render.sh          rewrite the three rendered manifests in place
#   ./render.sh --check  render into a temporary directory and diff against
#                        the committed files (exit 1 on any difference)
set -euo pipefail
cd "$(dirname "$0")"

# Upstream chart source, pinned. The commit is the v0.1.14 tag of
# github.com/ai-openshell/openshell; the charts live at deploy/helm/.
UPSTREAM_REPO="https://github.com/ai-openshell/openshell"
UPSTREAM_COMMIT="7cccb5afd881b06427c0aa0f053f8e429befd348"
CHART_VERSION="0.1.14"

# Helm used for rendering. get.helm.sh is reachable from both this script's
# usual runners and CI. The sha256 is over the exact tarball; rendering can
# differ between helm versions, so the pinned binary must be the one the
# committed files were rendered with.
HELM_VERSION="v3.16.4"
HELM_SHA256="fc307327959aa38ed8f9f7e66d45492bb022a66c3e5da6063958254b9767d179"

CHECK=0
if [[ "${1:-}" == "--check" ]]; then
  CHECK=1
fi

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# --- helm -------------------------------------------------------------------
# Always the pinned helm: rendering can differ between helm versions, and the
# check must reproduce the committed files exactly. HELM_BIN overrides for
# local runs that already have the right version.
HELM="${HELM_BIN:-}"
if [[ -z "$HELM" ]]; then
  curl -fsSL "https://get.helm.sh/helm-${HELM_VERSION}-linux-amd64.tar.gz" \
    -o "$WORK/helm.tgz"
  echo "${HELM_SHA256}  $WORK/helm.tgz" | sha256sum -c -
  tar -C "$WORK" -xzf "$WORK/helm.tgz"
  HELM="$WORK/linux-amd64/helm"
fi

# --- charts -----------------------------------------------------------------
git clone -q --filter=blob:none "$UPSTREAM_REPO" "$WORK/upstream"
git -C "$WORK/upstream" checkout -q "$UPSTREAM_COMMIT"

GATEWAY_CHART="$WORK/upstream/deploy/helm/openshell"
WORKSPACE_CHART="$WORK/upstream/deploy/helm/openshell-workspace"

# The committed Chart.yaml carries placeholder 0.0.0 versions; upstream CI
# patches them to the release semver before packaging, so do the same before
# rendering (the labels and any appVersion fallback must say the real version).
for chart in "$GATEWAY_CHART" "$WORKSPACE_CHART"; do
  sed -i "s/^version: .*/version: ${CHART_VERSION}/; s/^appVersion: .*/appVersion: ${CHART_VERSION}/" \
    "$chart/Chart.yaml"
done

# certgen Job naming: the Job's pod template changes between chart versions
# and Jobs are immutable, so every chart version gets its own Job. certgen
# exits early when its Secrets already exist, so only the newest Job does
# work; ttlSecondsAfterFinished removes each Job soon after it completes.
CERTGEN_NAME="openshell-certgen-${CHART_VERSION//./-}"

# The openshell chart parses its gRPC endpoint (derived from the release
# namespace) as a URL, so "${...}" placeholders cannot pass through that path:
# render with this token as the release namespace and substitute the real
# placeholder afterwards. Underscores parse as a hostname.
RENDER_NS="__namespace__"

render_gateway() {
  "$HELM" template openshell --namespace "$RENDER_NS" "$GATEWAY_CHART" \
    -f values-gateway.yaml | sed "s/$RENDER_NS/\${NAMESPACE}/g"
}

render_credentials() {
  # Release namespace is the gateway namespace (the RoleBinding subjects live
  # there); the rendered Role/RoleBinding carry metadata.namespace
  # ${NAMESPACE}, the credentials namespace this file is applied to.
  "$HELM" template openshell --namespace "$RENDER_NS" "$GATEWAY_CHART" \
    -f values-credentials.yaml | sed "s/$RENDER_NS/\${GATEWAY_NAMESPACE}/g"
}

render_workspace() {
  "$HELM" template openshell --namespace '${NAMESPACE}' "$WORKSPACE_CHART" \
    -f values-workspace.yaml
}

# Splits a multi-document render into the documents whose
# metadata.namespace is $2 and everything else. $3 = the file that receives
# the matching documents, $4 = the file that receives the rest.
# The needle is matched literally (index, not a regex): the placeholders
# contain $ and {, which mean other things in an awk regex.
split_by_namespace() {
  awk -v ns="namespace: $2" -v match_out="$3" -v rest_out="$4" '
    function flush() {
      if (doc != "") {
        if (matched) { print "---" > match_out; print doc > match_out }
        else { print "---" > rest_out; print doc > rest_out }
      }
      doc = ""; matched = 0
    }
    /^---$/ { flush(); in_doc = 1; next }
    in_doc {
      doc = doc $0 "\n"
      line = $0; sub(/^[[:space:]]+/, "", line)
      if (line == ns) matched = 1
    }
    END { flush() }
  ' "$1"
}

# Wraps a multi-document render into a single OpenShift Template: drops empty
# documents and the supervisor PodDisruptionBudget (one replica: it does
# nothing), lists the remaining documents under `objects` as sequence items,
# and declares every ${...} placeholder found in them under `parameters` as
# required and without a default. python3 is used for the line plumbing only;
# no YAML parsing happens here (the committed files are diffed as text).
assemble_template() { # <raw-docs-file> <out-file> <template-name>
  python3 - "$1" "$2" "$3" <<'PYEOF'
import re
import sys

raw_path, out_path, template_name = sys.argv[1:4]
with open(raw_path) as f:
    lines = f.read().splitlines()

docs, current = [], []
for line in lines:
    if line == "---":
        docs.append(current)
        current = []
    else:
        current.append(line)
docs.append(current)

kept = []
for doc in docs:
    # Drop empty documents (helm emits separators for skipped templates).
    if not any(l.strip() and not l.strip().startswith("#") for l in doc):
        continue
    # One replica: a PodDisruptionBudget does nothing, and the namespace
    # allows no policy resources.
    if any(l.strip() == "kind: PodDisruptionBudget" for l in doc):
        continue
    # Leading blank lines must not start a sequence item.
    while doc and not doc[0].strip():
        doc.pop(0)
    kept.append(doc)

objects_lines = []
for doc in kept:
    first = True
    for line in doc:
        if first:
            objects_lines.append("- " + line)
            first = False
        else:
            objects_lines.append("  " + line if line else "")

objects_text = "\n".join(objects_lines)
params = sorted(set(re.findall(r"\$\{([A-Z][A-Z0-9_]*)\}", objects_text)))

with open(out_path, "w") as f:
    f.write("apiVersion: template.openshift.io/v1\n")
    f.write("kind: Template\n")
    f.write("metadata:\n")
    f.write(f"  name: {template_name}\n")
    f.write("objects:\n")
    f.write(objects_text + "\n")
    f.write("parameters:\n")
    for p in params:
        f.write(f"- name: {p}\n")
        f.write("  required: true\n")
PYEOF
}

# --- gateway -----------------------------------------------------------------
split_by_namespace <(render_gateway \
  | sed "s/openshell-certgen/${CERTGEN_NAME}/g") \
  '${CREDENTIALS_NAMESPACE}' "$WORK/openshell-credentials-discard" \
  "$WORK/openshell-gateway.raw.yaml"
assemble_template "$WORK/openshell-gateway.raw.yaml" \
  "$WORK/openshell-gateway.yaml" openshell-gateway

# --- credentials ---------------------------------------------------------------
# Keep only the two documents addressed to the credentials namespace.
split_by_namespace <(render_credentials) '${NAMESPACE}' \
  "$WORK/openshell-credentials.raw.yaml" "$WORK/discard"
assemble_template "$WORK/openshell-credentials.raw.yaml" \
  "$WORK/openshell-credentials.yaml" openshell-credentials

# --- workspace ---------------------------------------------------------------
render_workspace > "$WORK/openshell-workspace.raw.yaml"
assemble_template "$WORK/openshell-workspace.raw.yaml" \
  "$WORK/openshell-workspace.yaml" openshell-workspace

if [[ $CHECK -eq 1 ]]; then
  status=0
  for f in openshell-gateway.yaml openshell-workspace.yaml openshell-credentials.yaml; do
    if ! diff -u "$f" "$WORK/$f"; then
      echo "rendered $f differs from the committed file" >&2
      status=1
    fi
  done
  exit $status
fi

for f in openshell-gateway.yaml openshell-workspace.yaml openshell-credentials.yaml; do
  mv "$WORK/$f" "$f"
done
