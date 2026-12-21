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

# deploy-script.sh: presubmit: scripts/deploy-gke-server.sh --dry-run
# renders the Secret Manager URIs it was asked for. It runs the real
# script against fake kubectl and gcloud on PATH, so it needs no cluster
# or cloud. Each case checks the rendered server args.
#
# The first case is a regression test: a pinned per-domain Google client
# version (DOMAIN_GOOGLE_CLIENT_SECRET_VERSIONS) with no client file was
# read into the file field, because `IFS=$'\t' read` merged the empty
# field's two tabs. A dry run then showed `latest` instead of the pin,
# and a real deploy rendered a URI ending in `versions/` and the server
# crash-looped.

set -euo pipefail
cd "$(dirname "$0")/../../.."

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# kubectl: just enough for the preflight, plus `kustomize <dir>`, which
# prints the generated kustomization and patches instead of building them.
cat >"$tmp/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
args=" $* "
case "$args" in
  *" kustomize "*)
    dir="${@: -1}"
    find "$dir" -type f -exec cat {} +
    ;;
  *" get secret "*) echo 'Error from server (NotFound): secrets "x" not found' >&2; exit 1 ;;
  *" get deployment "*) echo 'Error from server (NotFound): deployments "x" not found' >&2; exit 1 ;;
  *" get nodes "*) printf 'us-central1' ;;
  *" get endpointslices "*) printf '172.16.0.2' ;;
  *" get ns "* | *" get crd "*) : ;;
  *) echo "fake kubectl: unexpected: $*" >&2; exit 1 ;;
esac
EOF

# gcloud: every secret exists, version "latest" is 1, and any numeric
# version exists. Mutating calls fail the test: a dry run makes none.
cat >"$tmp/bin/gcloud" <<'EOF'
#!/usr/bin/env bash
args=" $* "
case "$args" in
  *" compute addresses describe "*) echo 203.0.113.7 ;;
  *" compute ssl-certificates describe "*"managed.domains"*) echo 203-0-113-7.sslip.io ;;
  *" compute ssl-certificates describe "*) printf 'ACTIVE\t203-0-113-7.sslip.io=ACTIVE\n' ;;
  *" secrets versions describe "*)
    ver="$4"; sec=""
    for a in "$@"; do [[ "$a" == --secret=* ]] && sec="${a#--secret=}"; done
    [[ "$ver" == latest ]] && ver=1
    echo "projects/123/secrets/$sec/versions/$ver"
    ;;
  *" secrets versions list "*) echo "projects/123/secrets/x/versions/1" ;;
  *" secrets describe "*) echo "name: projects/123/secrets/x" ;;
  *" config get-value "*) echo test-project ;;
  *) echo "fake gcloud: unexpected (a dry run mutates nothing): $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$tmp/bin/kubectl" "$tmp/bin/gcloud"

# render <name> [VAR=value...]: dry-run the OAuth deploy, Secret Manager
# store, vault custody, with the given extra settings; save the output.
render() {
  local name="$1"
  shift
  if ! env -i PATH="$tmp/bin:$PATH" HOME="$tmp" \
    PROJECT=test-project IMAGE=example.com/kode-gopher/server:test \
    SECRET_STORE=secret-manager SECRET_PREFIX=kg \
    ALLOW_DOMAINS=example.com CUSTODY=vault \
    VAULT_AUTH_PROVIDER=projects/test-project/locations/us-central1/authProviders/default \
    "$@" scripts/deploy-gke-server.sh --auth oauth --dry-run >"$tmp/$name.out" 2>&1; then
    fail "$name: deploy-gke-server.sh --dry-run failed:"$'\n'"$(cat "$tmp/$name.out")"
  fi
}

expect() {
  grep -qF -- "$3" "$tmp/$2.out" \
    || fail "$1: rendered output lacks '$3':"$'\n'"$(grep -F -- '--oauth' "$tmp/$2.out" || cat "$tmp/$2.out")"
}

reject() {
  if grep -qE -- "$3" "$tmp/$2.out"; then
    fail "$1: rendered output matches '$3':"$'\n'"$(grep -E -- "$3" "$tmp/$2.out")"
  fi
}

dom_uri='sm://projects/test-project/secrets/kg-google-client-corp_example_com/versions'

# A pinned domain client version is rendered as pinned, not as latest.
render pinned \
  DOMAIN_VAULT_AUTH_PROVIDERS=corp.example.com=projects/test-project/locations/us-central1/authProviders/corp \
  DOMAIN_GOOGLE_CLIENT_SECRET_VERSIONS=corp.example.com=3 \
  GOOGLE_CLIENT_SECRET_VERSION=2 KEYRING_SECRET_VERSION=2 CLIENTS_SECRET_VERSION=2
expect "pinned domain version" pinned "--oauth-domain-google-client-files=corp.example.com=${dom_uri}/3"
expect "pinned keyring version" pinned "kg-keyring/versions/2"
reject "pinned: no empty version" pinned 'versions/("|$|,| )'

# With no pin, the domain client resolves to the secret's latest version.
render latest \
  DOMAIN_VAULT_AUTH_PROVIDERS=corp.example.com=projects/test-project/locations/us-central1/authProviders/corp
expect "latest domain version" latest "--oauth-domain-google-client-files=corp.example.com=${dom_uri}/1"
reject "latest: no empty version" latest 'versions/("|$|,| )'

echo "deploy-script: OK"
