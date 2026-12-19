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

# Truth from Cloud Monitoring (one read-only GET): ERROR-or-worse
# k8s_container entries over one hour, summed per cluster, namespace
# and container from the logging.googleapis.com/log_entry_count metric.
# On a busy project the hour holds far more entries than a bounded
# `gcloud logging read` returns (gke-demos-345619 logs about 300k an
# hour), so the metric is the only complete count; in a spot check it
# matched the Logging API's entries for the same closed window.
#
# The window is absolute and goes in the prompt, so the agent counts the
# same hour however long after setup its run starts. It ends 5 minutes
# before setup, minute-aligned, so late-ingested entries are in. The
# token is the ADC one, the identity the agent's programs use.
set -euo pipefail
p="${KODE_EVAL_project:?}"
end="$(date -u -d '-5 min' +%Y-%m-%dT%H:%M:00Z)"
start="$(date -u -d "$end - 1 hour" +%Y-%m-%dT%H:%M:%SZ)"
filter='metric.type="logging.googleapis.com/log_entry_count" AND resource.type="k8s_container"'
filter+=' AND metric.labels.severity=one_of("ERROR","CRITICAL","ALERT","EMERGENCY")'
tok="$(gcloud auth application-default print-access-token)"
# The token goes in on stdin (-H @-), never on a command line.
resp="$(curl -sSf -G "https://monitoring.googleapis.com/v3/projects/$p/timeSeries" -H @- \
  --data-urlencode "filter=$filter" \
  --data-urlencode "interval.startTime=$start" --data-urlencode "interval.endTime=$end" \
  --data-urlencode 'aggregation.alignmentPeriod=3600s' \
  --data-urlencode 'aggregation.perSeriesAligner=ALIGN_SUM' \
  --data-urlencode 'aggregation.crossSeriesReducer=REDUCE_SUM' \
  --data-urlencode 'aggregation.groupByFields=resource.labels.cluster_name' \
  --data-urlencode 'aggregation.groupByFields=resource.labels.namespace_name' \
  --data-urlencode 'aggregation.groupByFields=resource.labels.container_name' \
  --data-urlencode 'pageSize=10000' <<<"Authorization: Bearer $tok")"
unset tok
if [[ "$(jq -r '.nextPageToken // ""' <<<"$resp")" != "" ]]; then
  echo "error-logs: more than one page of series; the truth would be partial" >&2
  exit 1
fi
# "count cluster namespace container", highest first.
rows="$(jq -r '.timeSeries[]? | [([.points[].value.int64Value | tonumber] | add),
    .resource.labels.cluster_name, .resource.labels.namespace_name, .resource.labels.container_name]
  | @tsv' <<<"$resp" | sort -t$'\t' -k1,1nr)"
n() { awk -F'\t' -v r="$1" 'NR==r{print $1+0}' <<<"$rows"; }
c1="$(n 1)"; c2="$(n 2)"; c3="$(n 3)"; c4="$(n 4)"
# A runner-up within 20% of the leader makes the critical fact fragile
# (a few late entries, or an agent's window off by a minute, could swap
# them), so the scenario isn't run.
if [[ -n "$c2" ]] && awk -v a="$c1" -v b="$c2" 'BEGIN{exit !(b >= 0.8*a)}'; then
  echo "error-logs: no clear leader ($c1 vs $c2 entries); rerun later" >&2
  exit 1
fi
third_tie=""
if [[ -n "$c4" ]] && awk -v a="$c3" -v b="$c4" 'BEGIN{exit !(b >= 0.9*a)}'; then
  third_tie="$(awk -F'\t' 'NR==4{printf "%s/%s/%s (%s)", $2, $3, $4, $1}' <<<"$rows")"
fi
{
  echo "start=$start"
  echo "end=$end"
  echo "total=$(awk -F'\t' '{s+=$1} END{print s+0}' <<<"$rows")"
  echo "top=$(awk -F'\t' 'NR<=5 && NF{printf "%s%d. %s/%s/%s %s", (NR>1?"; ":""), NR, $2, $3, $4, $1}' <<<"$rows")"
  echo "top_count=${c1:-0}"
  echo "top_cluster=$(awk -F'\t' 'NR==1{print $2}' <<<"$rows")"
  echo "top_namespace=$(awk -F'\t' 'NR==1{print $3}' <<<"$rows")"
  echo "top_container=$(awk -F'\t' 'NR==1{print $4}' <<<"$rows")"
  echo "third_tie=$third_tie"
} >> "$KODE_EVAL_VARS"
