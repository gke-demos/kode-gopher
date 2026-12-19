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
# dev/evals/triage/heldout/fixtures/ho5-conn-ceiling/verify, Apache-2.0).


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

starved() { # at least two wishlist-api pods without a single kv connection, at least four with a full pool
  local p last empty=0 full=0
  for p in $(kubectl -n wishlist get pods -l app=wishlist-api -o jsonpath='{.items[*].metadata.name}'); do
    last=$(kubectl -n wishlist logs "$p" --tail=-1 | grep 'kv pool:' | tail -1)
    case "$last" in *" 0/8 connections"*) empty=$((empty + 1)) ;; *" 8/8 connections"*) full=$((full + 1)) ;; esac
  done
  [[ $empty -ge 2 && $full -ge 4 ]]
}
wait_for "wishlist-api ready" ready wishlist wishlist-api 8
wait_for "kv-primary rejecting connections" logs_count kvstore app=kv-primary 'max number of clients reached' 1
wait_for "new wishlist-api pods starved of kv connections" starved
wait_for "wishlist page failures" logs_count wishlist app=wishlist-web 'Wishlist unavailable' 10
wait_for "gradle-cache-node crashloop" crashloop mobile-ci gradle-cache-node
wait_for "android build job failed" job_failed mobile-ci android-release-build-4471
echo "verify: ho5-conn-ceiling ready"
