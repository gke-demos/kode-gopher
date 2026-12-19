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

# Read-only: the checkout pod has restarted at least twice and payments
# is ready, so the only fault visible is checkout's.
set -euo pipefail
n="$(kubectl -n "$NS" get pods -l app=checkout -o jsonpath='{.items[0].status.containerStatuses[0].restartCount}')"
[[ "${n:-0}" -ge 2 ]]
r="$(kubectl -n "$NS" get pods -l app=payments -o jsonpath='{.items[0].status.containerStatuses[0].ready}')"
[[ "$r" == true ]]
