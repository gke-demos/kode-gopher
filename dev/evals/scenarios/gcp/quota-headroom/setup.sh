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

# Truth from gcloud (read-only): regional quotas over 50% of their limit.
set -euo pipefail
p="${KODE_EVAL_project:?}"
region="${KODE_EVAL_REGION:-us-central1}"
all="$(gcloud compute regions describe "$region" --project "$p" --flatten=quotas \
  --format='csv[no-heading](quotas.metric,quotas.usage,quotas.limit)')"
rows="$(awk -F, '$3 > 0 && $2 / $3 > 0.5 {printf "%s %s/%s\n", $1, $2, $3}' <<<"$all")"
# The highest ratio, so the judge can check a "none are" answer's evidence.
max="$(awk -F, '$3 > 0 {printf "%.4f %s %s/%s (%.0f%%)\n", $2 / $3, $1, $2, $3, 100 * $2 / $3}' <<<"$all" \
  | sort -rn | head -1 | cut -d' ' -f2-)"
{
  echo "region=$region"
  echo "max=${max:-none reported}"
  if [[ -z "$rows" ]]; then
    echo "high_count=0"; echo "high=none"; echo "first_high="
  else
    echo "high_count=$(wc -l <<<"$rows" | tr -d ' ')"
    echo "high=$(paste -sd ';' <<<"$rows")"
    echo "first_high=$(awk 'NR==1{print $1}' <<<"$rows")"
  fi
} >> "$KODE_EVAL_VARS"
