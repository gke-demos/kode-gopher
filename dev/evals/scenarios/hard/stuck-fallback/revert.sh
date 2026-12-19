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
# dev/evals/triage/heldout/fixtures/ho5-stuck-fallback/revert, Apache-2.0).


set -euo pipefail

nss=(personalize segments landing infra-canary)
kubectl delete namespace "${nss[@]}" --ignore-not-found --wait=false >/dev/null
for ns in "${nss[@]}"; do
  kubectl wait --for=delete "namespace/$ns" --timeout=180s >/dev/null 2>&1 || true
  if kubectl get namespace "$ns" >/dev/null 2>&1; then echo "revert: namespace $ns still present" >&2; exit 1; fi
done
echo "reverted ho5-stuck-fallback"
