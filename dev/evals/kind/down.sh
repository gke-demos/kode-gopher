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

# down.sh: delete the eval's kind cluster (up.sh's), and only that one.
#
# Env:
#   KODE_EVAL_CLUSTER  cluster name                 (kode-evals)
#   KODE_EVAL_STATE    kubeconfig and scratch dir   (.evals)

set -euo pipefail
cd "$(dirname "$0")/../../.."

CLUSTER="${KODE_EVAL_CLUSTER:-kode-evals}"
STATE="${KODE_EVAL_STATE:-$PWD/.evals}"
# A failed query must not read as "no cluster".
clusters="$(kind get clusters)"
if grep -qx "$CLUSTER" <<<"$clusters"; then
  kind delete cluster --name "$CLUSTER" --kubeconfig "$STATE/kubeconfig"
else
  echo "no kind cluster '$CLUSTER'"
fi
rm -f "$STATE/kubeconfig"
