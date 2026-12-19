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

# up.sh: the gke set's dedicated GKE cluster, ready for
# `kode-eval run --set gke`. Sandboxes still run on the kind cluster
# (dev/evals/kind/up.sh); this is the cluster the scenarios break and the
# agents read from outside, through the GKE API.
#
# Creates exactly one thing: a small zonal Standard cluster with the
# control-plane DNS endpoint enabled (so sdk/gkeutil.DialClientset works
# from a sandbox outside it), labelled kode-eval=gke. GKE adds the
# cluster's own firewall rules and node VMs, and deletes them with it.
# Re-running reuses the cluster. A cluster of that name without the label
# isn't the eval's: the script stops rather than touch it.
#
# Credentials go to their own kubeconfig, $KODE_EVAL_STATE/gke/kubeconfig,
# rewritten from scratch with that one context. Your current context and
# ~/.kube/config are never touched. dev/evals/gke/down.sh deletes the
# cluster.
#
# Env:
#   PROJECT            Google Cloud project (required)
#   KODE_EVAL_GKE      cluster name               (kode-eval-gke)
#   ZONE               cluster zone               (us-central1-a)
#   NODES              node count                 (2)
#   MACHINE            node machine type          (e2-standard-2)
#   KODE_EVAL_STATE    kubeconfig and scratch dir (.evals)

set -euo pipefail
cd "$(dirname "$0")/../../.."

PROJECT="${PROJECT:?set PROJECT to the Google Cloud project}"
CLUSTER="${KODE_EVAL_GKE:-kode-eval-gke}"
ZONE="${ZONE:-us-central1-a}"
NODES="${NODES:-2}"
MACHINE="${MACHINE:-e2-standard-2}"
STATE="${KODE_EVAL_STATE:-$PWD/.evals}"
LABEL_KEY=kode-eval
LABEL_VALUE=gke
mkdir -p "$STATE/gke"
STATE="$(cd "$STATE" && pwd)"
KCFG="$STATE/gke/kubeconfig"

step() { printf '\n\033[1;34m==> %s\033[0m\n' "$*"; }
die()  { printf '\033[1;31m!!  %s\033[0m\n' "$*" >&2; exit 1; }

for bin in gcloud kubectl jq; do
  command -v "$bin" >/dev/null 2>&1 || die "missing prerequisite: $bin"
done

step "GKE cluster '$CLUSTER' in $PROJECT/$ZONE"
# A failed query must not read as "no cluster".
found="$(gcloud container clusters list --project "$PROJECT" --zone "$ZONE" \
  --filter="name=$CLUSTER" --format=json | jq --arg n "$CLUSTER" '[.[] | select(.name == $n)]')"
label="$(jq -r --arg k "$LABEL_KEY" '.[0].resourceLabels[$k] // ""' <<<"$found")"
if [[ "$(jq length <<<"$found")" -gt 0 ]]; then
  [[ "$label" == "$LABEL_VALUE" ]] \
    || die "cluster $CLUSTER exists without the $LABEL_KEY=$LABEL_VALUE label; it isn't the eval's, so it is left alone"
  echo "(reusing existing cluster)"
else
  gcloud container clusters create "$CLUSTER" --project "$PROJECT" --zone "$ZONE" \
    --num-nodes "$NODES" --machine-type "$MACHINE" --disk-type pd-standard --disk-size 50 \
    --release-channel regular --enable-dns-access \
    --labels "$LABEL_KEY=$LABEL_VALUE"
fi

dns="$(gcloud container clusters describe "$CLUSTER" --project "$PROJECT" --zone "$ZONE" \
  --format='value(controlPlaneEndpointsConfig.dnsEndpointConfig.allowExternalTraffic)')"
[[ "${dns,,}" == true ]] || die "$CLUSTER's DNS endpoint doesn't allow external traffic (got '$dns'); DialClientset would fall back to the IP endpoint"

step "kubeconfig $KCFG (DNS endpoint)"
rm -f "$KCFG"
KUBECONFIG="$KCFG" gcloud container clusters get-credentials "$CLUSTER" \
  --project "$PROJECT" --zone "$ZONE" --dns-endpoint
want="gke_${PROJECT}_${ZONE}_${CLUSTER}"
[[ "$(kubectl --kubeconfig "$KCFG" config current-context)" == "$want" ]] || die "kubeconfig context isn't $want"
kubectl --kubeconfig "$KCFG" wait --for=condition=Ready nodes --all --timeout=300s

printf '\n\033[1;32m✅ %s ready\033[0m\n' "$CLUSTER"
echo "bin/kode-eval run --set gke --project $PROJECT --gke-cluster $CLUSTER --gke-location $ZONE ...  # reads $KCFG"
