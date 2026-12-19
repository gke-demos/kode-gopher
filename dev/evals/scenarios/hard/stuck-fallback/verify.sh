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
# dev/evals/triage/heldout/fixtures/ho5-stuck-fallback/verify, Apache-2.0).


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

one_fallback() {
  local p n=0 m=0
  for p in $(kubectl -n personalize get pods -l app=offers-api -o jsonpath='{.items[*].metadata.name}'); do
    if kubectl -n personalize logs "$p" --tail=-1 | grep -c 'starting in fallback mode' >/dev/null; then n=$((n + 1)); else
      kubectl -n personalize logs "$p" --tail=5 | grep -c 'source=personalized' >/dev/null && m=$((m + 1)); fi
  done
  [[ $n -eq 1 && $m -eq 4 ]]
}
wait_for "segment-store ready" ready segments segment-store 1
wait_for "offers-api ready" ready personalize offers-api 5
wait_for "one offers-api pod stuck in fallback, four personalized" one_fallback
wait_for "landing shows generic offers part of the time" logs_count landing app=landing-bff 'Top deals' 10
wait_for "blackbox-canary crashloop" crashloop infra-canary blackbox-canary
wait_for "cert rotation job failed" job_failed infra-canary cert-rotation-dryrun-1214
echo "verify: ho5-stuck-fallback ready"
