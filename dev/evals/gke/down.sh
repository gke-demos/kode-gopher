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

# down.sh: delete the gke set's cluster (up.sh's), and only that one: a
# cluster of that name without the kode-eval=gke label is left alone.
# gcloud asks for confirmation before it deletes.
#
# Env:
#   PROJECT            Google Cloud project (required)
#   KODE_EVAL_GKE      cluster name               (kode-eval-gke)
#   ZONE               cluster zone               (us-central1-a)
#   KODE_EVAL_STATE    kubeconfig and scratch dir (.evals)

set -euo pipefail
cd "$(dirname "$0")/../../.."

PROJECT="${PROJECT:?set PROJECT to the Google Cloud project}"
CLUSTER="${KODE_EVAL_GKE:-kode-eval-gke}"
ZONE="${ZONE:-us-central1-a}"
STATE="${KODE_EVAL_STATE:-$PWD/.evals}"
LABEL_KEY=kode-eval
LABEL_VALUE=gke

# A failed query must not read as "no cluster".
found="$(gcloud container clusters list --project "$PROJECT" --zone "$ZONE" \
  --filter="name=$CLUSTER" --format=json | jq --arg n "$CLUSTER" '[.[] | select(.name == $n)]')"
label="$(jq -r --arg k "$LABEL_KEY" '.[0].resourceLabels[$k] // ""' <<<"$found")"
if [[ "$(jq length <<<"$found")" -eq 0 ]]; then
  echo "no GKE cluster '$CLUSTER' in $PROJECT/$ZONE"
elif [[ "$label" != "$LABEL_VALUE" ]]; then
  echo "cluster $CLUSTER has no $LABEL_KEY=$LABEL_VALUE label; it isn't the eval's, so it is left alone" >&2
  exit 1
else
  gcloud container clusters delete "$CLUSTER" --project "$PROJECT" --zone "$ZONE"
fi
rm -f "$STATE/gke/kubeconfig"
