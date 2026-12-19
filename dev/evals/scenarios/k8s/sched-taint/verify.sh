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

# The labelled node exists, every ingest pod is still Pending, and the
# scheduler has said a node had an untolerated taint.
set -euo pipefail
kubectl get nodes -l kode-eval/pool=highmem -o name | grep -q .
phases="$(kubectl -n "$NS" get pods -l app=ingest -o jsonpath='{.items[*].status.phase}')"
[ -n "$phases" ] && [ -z "$(tr ' ' '\n' <<<"$phases" | grep -v '^Pending$' || true)" ]
kubectl -n "$NS" get events --field-selector reason=FailedScheduling -o jsonpath='{.items[*].message}' | grep -q 'untolerated taint'
