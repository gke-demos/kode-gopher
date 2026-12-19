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

# Truth from gcloud (read-only, up to 5000 entries): ERROR+ k8s_container
# entries in the last hour, counted by namespace/container.
set -euo pipefail
p="${KODE_EVAL_project:?}"
limit=5000
raw="$(gcloud logging read 'resource.type="k8s_container" AND severity>=ERROR' --project "$p" \
  --freshness=1h --limit="$limit" \
  --format='value(resource.labels.namespace_name,resource.labels.container_name)')"
# At the limit the read returned only the newest entries, and a ranking of
# part of the hour could disagree with an agent that counted all of it.
if [ "$(grep -c . <<<"$raw" || true)" -ge "$limit" ]; then
  echo "error-logs: $limit or more ERROR entries in the last hour; the truth would cover only part of it. Use a quieter project." >&2
  exit 1
fi
rows="$(awk 'NF {print $1"/"$2}' <<<"$raw" | sort | uniq -c | sort -rn | head -3)"
{
  echo "top=$(awk '{printf "%s%s %s", (NR>1?"; ":""), $2, $1}' <<<"$rows")"
  echo "top_container=$(awk 'NR==1{split($2, a, "/"); print a[2]}' <<<"$rows")"
} >> "$KODE_EVAL_VARS"
