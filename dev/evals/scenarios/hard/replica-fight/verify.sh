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
# Ported from k8s-lookout (github.com/go-steer/k8s-lookout,
# dev/evals/triage/heldout/fixtures/ho5-replica-fight/verify, Apache-2.0).


set -euo pipefail

deadline=$((SECONDS + 285))
wait_for() {
  local what=$1; shift
  until "$@" >/dev/null 2>&1; do
    if (( SECONDS >= deadline )); then echo "verify: timed out waiting for: $what" >&2; exit 1; fi
    sleep 5
  done
}
ready() { [[ "$(kubectl -n "$1" get deploy "$2" -o jsonpath='{.status.readyReplicas}')" == "$3" ]]; }
waiting_reason() {
  local out; out=$(kubectl -n "$1" get pods -l "app=$2" -o jsonpath='{range .items[*]}{.status.containerStatuses[*].state.waiting.reason}{" "}{end}')
  grep -qE "$3" <<<"$out"
}
crashloop() {
  local out; out=$(kubectl -n "$1" get pods -l "app=$2" -o jsonpath='{range .items[*]}{.status.containerStatuses[0].restartCount}{"\n"}{end}')
  [[ -n "$out" ]] && [[ "$(awk '$1 < 2' <<<"$out" | grep -c .)" -eq 0 ]]
}
job_failed() { [[ "$(kubectl -n "$1" get job "$2" -o jsonpath='{.status.failed}')" -ge 1 ]]; }
logs_count() { # ns selector pattern min
  local out; out=$(kubectl -n "$1" logs -l "$2" --tail=-1 --max-log-requests=10 2>/dev/null)
  [[ "$(grep -cE "$3" <<<"$out")" -ge "$4" ]]
}

syncs() { [[ "$(kubectl -n platform-gitops logs -l job-name --tail=-1 --max-log-requests=10 2>/dev/null | grep -c 'Deployment/chat-gateway configured')" -ge 1 ]]; }
scaled_down() { kubectl -n livechat get events --field-selector involvedObject.kind=Deployment,reason=ScalingReplicaSet -o jsonpath='{range .items[*]}{.message}{"\n"}{end}' | grep -c 'from 6 to 2' >/dev/null; }
rescaled() { # the HPA scaled back to 6 after a forced scale-down
  kubectl -n livechat get events --field-selector involvedObject.kind=HorizontalPodAutoscaler,reason=SuccessfulRescale -o jsonpath='{range .items[*]}{.count}{" "}{.message}{"\n"}{end}' | awk '/New size: 6;/ {n+=$1} END{exit !(n>=2)}'
}
drops_after_sync() { # sessions dropped at or after the most recent sync run that re-applied chat-gateway
  local t; t=$(kubectl -n platform-gitops logs -l job-name --tail=-1 --max-log-requests=10 2>/dev/null | grep 'chat-gateway configured' | awk '{print $1}' | sort | tail -1)
  [[ -n "$t" ]] && kubectl -n livechat logs -l app=chat-edge --tail=-1 | awk -v t="$t" '/dropped after/ && $1 >= t {n++} END{exit !(n>=4)}'
}
wait_for "a sync run re-applied chat-gateway" syncs
wait_for "chat-gateway forced down from 6 to 2" scaled_down
wait_for "HPA rescaled after the scale-downs" rescaled
wait_for "chat sessions dropped by a forced scale-down" drops_after_sync
wait_for "mlflow crashloop" crashloop data-science mlflow-server
wait_for "feature-notebook image pull failure" waiting_reason data-science feature-notebook 'ImagePullBackOff|ErrImagePull'
echo "verify: ho5-replica-fight ready"
