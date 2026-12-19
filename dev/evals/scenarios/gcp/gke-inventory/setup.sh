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

# Truth from gcloud (read-only): the clusters and their locations.
set -euo pipefail
p="${KODE_EVAL_project:?}"
rows="$(gcloud container clusters list --project "$p" --format='value(name,location,status)' --sort-by=name)"
[[ -n "$rows" ]] || { echo "project $p has no GKE clusters" >&2; exit 1; }
{
  echo "cluster_count=$(wc -l <<<"$rows" | tr -d ' ')"
  echo "clusters=$(awk '{printf "%s%s (%s)", (NR>1?", ":""), $1, $2}' <<<"$rows")"
  # Clusters not RUNNING (PROVISIONING, STOPPING, ERROR...) are the ones
  # an answer may fairly report differently.
  echo "not_running=$(awk '$3 != "RUNNING" {printf "%s%s %s", (n++?", ":""), $1, $3}' <<<"$rows")"
  echo "first_cluster=$(awk 'NR==1{print $1}' <<<"$rows")"
  echo "first_location=$(awk 'NR==1{print $2}' <<<"$rows")"
} >> "$KODE_EVAL_VARS"
