#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# up.sh: the eval's kind cluster, ready for `kode-eval run --set k8s`.
# Needs docker, kind, kubectl and go; no Google credentials.
#
#   1. kind cluster $KODE_EVAL_CLUSTER (a control plane and one worker,
#      which sandboxes are pinned to) with its own kubeconfig,
#      $KODE_EVAL_STATE/kubeconfig; your current context is never
#      touched, and no other kind cluster is;
#   2. the agent-sandbox controller and extensions, and metrics-server
#      (the hard set's HPA scenario needs metrics.k8s.io; kind kubelets
#      need --kubelet-insecure-tls);
#   3. the sandbox image: when the current sources' tag is published
#      (scripts/sandbox-image-tag.sh), the worker pulls it straight from
#      GHCR, so the 2.6 GB image is never copied through the local
#      docker daemon (containerd drops the compressed layers once
#      unpacked); with BUILD=1, or an unpublished tag, it is built and
#      loaded as dev/ci/e2e/kind.sh does;
#   4. dev/evals/kind (manifests/base in namespace kode-eval, plus the
#      kode-eval-reader identity snippets authenticate as), and an
#      egress rule from sandboxes to the API server;
#   5. a probe snippet through `kode-gopher exec` that must come back as
#      kode-eval-reader, able to list nodes and read logs, unable to
#      read Secrets, delete or exec.
#
# Idempotent: re-running reuses the cluster. dev/evals/kind/down.sh
# deletes it.
#
# Env:
#   KODE_EVAL_CLUSTER  cluster name                 (kode-evals)
#   KODE_EVAL_STATE    kubeconfig and scratch dir   (.evals)
#   AS_VERSION         agent-sandbox release        (v1.0.4)
#   MS_VERSION         metrics-server release       (v0.9.2)
#   WARM               warm sandboxes; one per parallel run (3)
#   BUILD=1            build the sandbox image even if the tag is published

set -euo pipefail
cd "$(dirname "$0")/../../.."

CLUSTER="${KODE_EVAL_CLUSTER:-kode-evals}"
STATE="${KODE_EVAL_STATE:-$PWD/.evals}"
AS_VERSION="${AS_VERSION:-v1.0.4}"
MS_VERSION="${MS_VERSION:-v0.9.2}"
WARM="${WARM:-3}"
NS=kode-eval
IMG=kode-gopher-sandbox:latest
mkdir -p "$STATE/home"
STATE="$(cd "$STATE" && pwd)"
export KUBECONFIG="$STATE/kubeconfig"

step() { printf '\n\033[1;34m==> %s\033[0m\n' "$*"; }
die()  { printf '\033[1;31m!!  %s\033[0m\n' "$*" >&2; exit 1; }

for bin in kind kubectl docker go; do
  command -v "$bin" >/dev/null 2>&1 || die "missing prerequisite: $bin"
done

# kindnet enforces NetworkPolicy from kind v0.24; the sandbox egress
# policy (no metadata server, API server only) depends on it.
kind_v="$(kind version | grep -Eo 'v[0-9]+\.[0-9]+\.[0-9]+' | head -1)"
[[ "$(printf '%s\n' v0.24.0 "$kind_v" | sort -V | head -1)" == v0.24.0 ]] \
  || die "kind $kind_v: need v0.24.0 or newer (NetworkPolicy enforcement)"

step "kind cluster '$CLUSTER' (kubeconfig $KUBECONFIG)"
if kind get clusters | grep -qx "$CLUSTER"; then
  echo "(reusing existing cluster)"
  kind export kubeconfig --name "$CLUSTER"
else
  kind create cluster --name "$CLUSTER" --wait 120s --config - <<KIND
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
  - |-
    [plugins."io.containerd.grpc.v1.cri".containerd]
      discard_unpacked_layers = true
nodes:
  - role: control-plane
  - role: worker
KIND
fi
SANDBOX_NODE="$CLUSTER-worker"
kubectl label node "$SANDBOX_NODE" kode-eval/sandbox=true --overwrite

step "agent-sandbox ${AS_VERSION}"
kubectl apply --server-side -f "https://github.com/kubernetes-sigs/agent-sandbox/releases/download/${AS_VERSION}/sandbox-with-extensions.yaml"
kubectl -n agent-sandbox-system get deployments -o name \
  | xargs -r -I{} kubectl -n agent-sandbox-system rollout status {} --timeout=180s

step "metrics-server ${MS_VERSION}"
# Apply the manifest with the flag already in it, so a re-run applies the
# same spec and does not roll the Deployment twice.
ms_manifest="$(curl -fsSL "https://github.com/kubernetes-sigs/metrics-server/releases/download/${MS_VERSION}/components.yaml" \
  | sed -E 's/^([[:space:]]*)- --metric-resolution=(.*)$/&\n\1- --kubelet-insecure-tls/')"
if ! grep -q -- '- --kubelet-insecure-tls$' <<<"$ms_manifest"; then
  echo "metrics-server ${MS_VERSION}: no --metric-resolution arg to put --kubelet-insecure-tls after" >&2
  exit 1
fi
kubectl apply --server-side --force-conflicts -f - <<<"$ms_manifest"
kubectl -n kube-system rollout status deploy/metrics-server --timeout=180s
waited=0
until kubectl top nodes >/dev/null 2>&1; do
  if ((waited >= 180)); then echo "metrics.k8s.io still unavailable after ${waited}s" >&2; exit 1; fi
  sleep 5; waited=$((waited + 5))
done

step "sandbox image"
published="ghcr.io/gke-demos/kode-gopher/sandbox:$(scripts/sandbox-image-tag.sh)"
if [[ "${BUILD:-0}" != 1 ]] && docker manifest inspect "$published" >/dev/null 2>&1; then
  echo "$SANDBOX_NODE pulls $published"
  IMG="$published"
else
  echo "building: $published isn't published, or BUILD=1"
  docker build -t "$IMG" -f sandbox/Dockerfile .
  kind load docker-image "$IMG" --name "$CLUSTER" --nodes "$SANDBOX_NODE"
fi

step "dev/evals/kind (namespace $NS)"
kubectl apply -k dev/evals/kind
kubectl -n "$NS" patch sandboxtemplate go-runtime-template --type=json \
  -p "[{\"op\":\"replace\",\"path\":\"/spec/podTemplate/spec/containers/0/image\",\"value\":\"$IMG\"}]"
kubectl -n "$NS" patch sandboxwarmpool go-runtime-pool --type=merge -p "{\"spec\":{\"replicas\":$WARM}}"
# Network policy applies after the kubernetes Service's address is
# translated, so the rule names the API server's real endpoints.
endpoints="$(kubectl -n default get endpointslices -l kubernetes.io/service-name=kubernetes \
  -o jsonpath='{range .items[*]}{range .endpoints[*]}{.addresses[0]}{"\n"}{end}{end}' | sort -u)"
port="$(kubectl -n default get endpointslices -l kubernetes.io/service-name=kubernetes -o jsonpath='{.items[0].ports[0].port}')"
[[ -n "$endpoints" && -n "$port" ]] || die "no endpoints for the kubernetes Service"
to=""
for ip in $endpoints; do to+="{\"ipBlock\":{\"cidr\":\"$ip/32\"}},"; done
rule="{\"to\":[${to%,}],\"ports\":[{\"port\":$port,\"protocol\":\"TCP\"}]}"
if ! kubectl -n "$NS" get sandboxtemplate go-runtime-template -o jsonpath='{.spec.networkPolicy.egress}' | grep -q "\"port\":$port"; then
  kubectl -n "$NS" patch sandboxtemplate go-runtime-template --type=json \
    -p "[{\"op\":\"add\",\"path\":\"/spec/networkPolicy/egress/-\",\"value\":$rule}]"
fi
kubectl -n "$NS" rollout status deployment/sandbox-router --timeout=180s
# Warm sandboxes created before the patches above lack them.
NS="$NS" READY_TIMEOUT=300 scripts/refresh-warm-pool.sh --always

step "probe: a snippet authenticates as kode-eval-reader"
go build -o "$STATE/kode-gopher" ./cmd/kode-gopher
out="$(env -u GOOGLE_APPLICATION_CREDENTIALS -u GOOGLE_CLOUD_PROJECT HOME="$STATE/home" \
  "$STATE/kode-gopher" exec --namespace="$NS" dev/evals/kind/testdata/probe.go 2>&1)" || {
  echo "$out"; die "probe snippet failed"; }
echo "$out" | sed -n '/── result ──/,$p'
for want in '"user": *"system:serviceaccount:kode-eval:kode-eval-reader"' '"pod_logs": *true' \
            '"get_secrets": *false' '"delete_pods": *false' '"exec": *false' '"nodes": *2' \
            '"metadata": *false'; do
  grep -Eq "$want" <<<"$out" || die "probe: want $want"
done

printf '\n\033[1;32m✅ kode-evals cluster ready\033[0m\n'
echo "export KUBECONFIG=$KUBECONFIG   # only for your own kubectl; kode-eval takes --kubeconfig"
