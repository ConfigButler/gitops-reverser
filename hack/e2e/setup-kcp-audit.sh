#!/usr/bin/env bash
# Point the kcp root shard's audit stream at GitOps Reverser's bare audit endpoint, for the
# source-cluster corner. Applying a folder back into a workspace requires audit: the facts say which
# writes are the applier's (docs/attribution-setup-guide.md).
#
# One shard sends the audit events of every workspace on it, each tagged with the workspace's logical
# cluster in the kcp.io/cluster annotation, so the stream goes to the bare /audit-webhook, which files
# each event under that route (config/deployment.yaml sets the annotation key). The webhook kubeconfig
# is the one the k3d API server uses (hack/generate-audit-webhook-kubeconfig.sh): the audit root CA and
# the kube-apiserver client certificate, here addressed through the audit Service's cluster DNS name.
# The policy is the tuned e2e policy, RequestResponse for every write.
#
# Writes Secret kcp/kcp-audit-webhook (key kubeconfig) and ConfigMap kcp/kcp-audit-policy (key
# policy.yaml), which the RootShard's spec.audit names. Run before the RootShard is applied, and on
# every run of the corner: a new operator install mints new certificates, and the shard reads both
# files only when it starts, so a changed one restarts it.
#
# Env: CTX (kube context, required), NAMESPACE (the operator's namespace, required).
set -euo pipefail

CTX="${CTX:?CTX (kube context) must be set}"
NAMESPACE="${NAMESPACE:?NAMESPACE (the operator namespace) must be set}"
KCP_NAMESPACE="${KCP_NAMESPACE:-kcp}"
POLICY="${POLICY:-test/e2e/cluster/audit/policy.yaml}"
KCP_WAIT_TIMEOUT="${KCP_WAIT_TIMEOUT:-300s}"

kc() { kubectl --context "${CTX}" "$@"; }

digest() {
  kc -n "${KCP_NAMESPACE}" get secret kcp-audit-webhook -o jsonpath='{.data.kubeconfig}' 2>/dev/null || true
  kc -n "${KCP_NAMESPACE}" get configmap kcp-audit-policy -o jsonpath='{.data.policy\.yaml}' 2>/dev/null || true
}

before="$(digest | sha256sum)"

echo "🔐 Building the kcp shard's audit webhook kubeconfig (bare /audit-webhook of ${NAMESPACE})…"
kubeconfig="$(CTX="${CTX}" NAMESPACE="${NAMESPACE}" \
  AUDIT_WEBHOOK_SERVER_URL="https://gitops-reverser-audit.${NAMESPACE}.svc:9444/audit-webhook" \
  bash hack/generate-audit-webhook-kubeconfig.sh)"

kc create namespace "${KCP_NAMESPACE}" --dry-run=client -o yaml | kc apply -f - >/dev/null
kc -n "${KCP_NAMESPACE}" create secret generic kcp-audit-webhook --from-literal=kubeconfig="${kubeconfig}" \
  --dry-run=client -o yaml | kc apply -f - >/dev/null
kc -n "${KCP_NAMESPACE}" create configmap kcp-audit-policy --from-file=policy.yaml="${POLICY}" \
  --dry-run=client -o yaml | kc apply -f - >/dev/null

after="$(digest | sha256sum)"
if [[ "${before}" == "${after}" ]]; then
  echo "✅ The kcp shard's audit configuration is unchanged."
  exit 0
fi
if ! kc -n "${KCP_NAMESPACE}" get deployment root-kcp >/dev/null 2>&1; then
  echo "✅ The kcp shard's audit configuration is written; the shard reads it when it starts."
  exit 0
fi
echo "🔁 The kcp shard's audit configuration changed; restarting the shard so it reads it…"
kc -n "${KCP_NAMESPACE}" rollout restart deployment/root-kcp
kc -n "${KCP_NAMESPACE}" rollout status deployment/root-kcp --timeout="${KCP_WAIT_TIMEOUT}"
echo "✅ The kcp shard sends its audit events to ${NAMESPACE}'s bare /audit-webhook."
