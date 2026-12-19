# yaegi-v2 — Yaegi v2 alpha runner, SDK smoke corpus, and `LoadCached` benchmark

Standalone experiment module evaluating [`github.com/traefik/yaegi/v2`](https://github.com/traefik/yaegi/v2) (`v2.0.1`) against kode-gopher's language differential corpus, offline curated SDK smoke snippets, warm-session `Plugin.LoadCached`, and `vm.RegisterNativePackage`.

This module is intentionally isolated from the root `go.mod`, `internal/prewarm`, `cmd/sandbox-server`, and `sandbox/Dockerfile` so production binaries and the sandbox image tag (`scripts/sandbox-image-tag.sh`) remain untouched.

## Usage

Run commands from `experiments/yaegi-v2/` using the same Go toolchain as the root module (`go1.26.12`). Ensure the matching `go` binary is first on `PATH` so `go/packages` (`go list`) matches the binary's `runtime.Version()`:

```bash
export PATH="$(GOTOOLCHAIN=go1.26.12 go env GOROOT)/bin:$PATH"
cd experiments/yaegi-v2

# Build the CLI
go build -o /tmp/kg-yaegi2 ./cmd/kg-yaegi2

# Inspect host Go version vs yaegi/v2 AOT stdlib patch version
/tmp/kg-yaegi2 version
/tmp/kg-yaegi2 version -json

# One-shot execution (default vm or -aot mode)
/tmp/kg-yaegi2 run -dir . -stats ./testdata/sdk/01_containerpb_protojson.go
/tmp/kg-yaegi2 run -dir . -aot -allow-stale-aot -stats ./testdata/sdk/01_containerpb_protojson.go
/tmp/kg-yaegi2 run -dir . -aot -json ./testdata/sdk/02_k8s_corev1_metav1.go

# Differential test suite (compiled `go build` as oracle, vm + aot modes)
/tmp/kg-yaegi2 diff -modes=vm,aot ../yaegi-poc/testdata/diff ./testdata/sdk
/tmp/kg-yaegi2 diff -modes=vm,aot -json ../yaegi-poc/testdata/diff ./testdata/sdk

# Warm-session Plugin.LoadCached benchmark
/tmp/kg-yaegi2 bench -aot=true -turns=8
/tmp/kg-yaegi2 bench -aot=true -turns=8 -json

# Curated vm.RegisterNativePackage probe
/tmp/kg-yaegi2 native-probe -aot=true
/tmp/kg-yaegi2 native-probe -aot=true -json

# Unit tests
go test -v -timeout 5m ./...
```

## Measured local results (`go1.26.11`, `yaegi/v2@v2.0.1`)

### 1. Differential corpus (37 / 37 passing in both `vm` and `aot`)

Measured with `/tmp/kg-yaegi2 diff -modes=vm,aot ../yaegi-poc/testdata/diff ./testdata/sdk`:

| Corpus | Snippets | `vm` passed | `aot` passed | Failures |
|---|---:|---:|---:|---:|
| `experiments/yaegi-poc/testdata/diff` (language semantics) | 32 | 32 | 32 | 0 |
| `experiments/yaegi-v2/testdata/sdk` (offline curated SDKs) | 5 | 5 | 5 | 0 |
| **Total** | **37** | **37** | **37** | **0** |

One-shot per-snippet timings for the offline SDK smoke corpus (`testdata/sdk/`):

| Snippet | Packages exercised | `vm` (ms) | `aot` (ms) |
|---|---|---:|---:|
| `01_containerpb_protojson.go` | `containerpb`, `protojson` | 2987 | 2989 |
| `02_k8s_corev1_metav1.go` | `k8s.io/api/core/v1`, `meta/v1`, `resource` | 3151 | 3301 |
| `03_clientgo_httptest.go` | `k8s.io/client-go/kubernetes`, `rest`, `httptest` | 5314 | 5428 |
| `04_google_api_option_httptest.go` | `google.golang.org/api/option`, `transport/http`, `httptest` | 4504 | 4355 |
| `05_gkeutil_helpers.go` | `sdk/gkeutil` (`ScrubPod`, `ScrubPodList`, `NewDrainer`, `RESTConfigFromCluster`) | 7048 | 6708 |

### 2. Warm-session `Plugin.LoadCached` benchmark (`-aot=true`, 8 turns)

`vm.Load` loads `warmbase` once (importing `containerpb`, `protojson`, `core/v1`, `meta/v1`, `client-go/kubernetes`, `google.golang.org/api/option`, and `sdk/gkeutil`), then each turn calls `base.LoadCached(turnDir, opts)` + `q.Call(ctx, "Run")`:

- **Cold `vm.Load(warmbase)`:** `8746.8 ms` (`load=5312.2ms`, `build=686.9ms`, `check=2135.4ms`, `init=612.3ms`)
- **Warm summary (8 turns):** `min=409.5ms`, `median=993.0ms`, `mean=1040.4ms`, `max=1836.1ms`

| Turn | Workload | `load` (ms) | `build` (ms) | `check` (ms) | `init` (ms) | `call` (ms) | **Total (ms)** |
|---:|---|---:|---:|---:|---:|---:|---:|
| 1 | `containerpb_protojson` | 1.3 | 0.1 | 299.6 | 29.7 | 109.3 | **440.0** |
| 2 | `k8s_corev1_json` | 0.9 | 0.1 | 389.2 | 16.7 | 2.6 | **409.5** |
| 3 | `gkeutil_scrub_drain` | 0.8 | 0.1 | 1640.7 | 191.4 | 3.2 | **1836.1** |
| 4 | `clientgo_httptest` | 1.9 | 0.2 | 1423.6 | 86.7 | 44.8 | **1557.3** |
| 5 | `containerpb_protojson` | 1.6 | 0.1 | 326.4 | 66.8 | 138.5 | **533.5** |
| 6 | `k8s_corev1_json` | 2.4 | 0.2 | 390.6 | 18.2 | 2.5 | **414.1** |
| 7 | `gkeutil_scrub_drain` | 0.9 | 0.1 | 1556.0 | 120.8 | 2.5 | **1680.3** |
| 8 | `clientgo_httptest` | 1.3 | 0.1 | 1333.6 | 75.4 | 42.0 | **1452.5** |

**Key takeaway:** `LoadCached` eliminates `go list` + parse + type-check + SSA build (`load+build` drops from `~6000 ms` to `1.0–2.6 ms`). Warm turn latency is now dominated by `check` (`preflight`, `300–1641 ms` depending on transitive import graph size), giving a ~3.7×–7.3× speedup over one-shot execution and reaching sub-second turns (`~410–534 ms`) for `containerpb` and `core/v1` workloads.

### 3. `vm.RegisterNativePackage` probe (`-aot=true`)

Measured with `/tmp/kg-yaegi2 native-probe -aot=true`, loading a dedicated `vm.Load` base with `Modes[pkg]=vm.ModeNative` (required because `Plugin.LoadCached` inherits its base's interpreted package set and does not override `Modes` per turn):

| Package | Interpreted `LoadCached` (ms) | Native `LoadCached` (ms) | Delta (ms) | Outcome |
|---|---:|---:|---:|---|
| `cloud.google.com/go/container/apiv1/containerpb` | 556.3 | **4.9** | -551.4 | `match=true` (~113× faster) |
| `github.com/gke-demos/kode-gopher/sdk/gkeutil` | 2017.9 | **10.7** | -2007.2 | `match=true` (~188× faster) |
| `k8s.io/apimachinery/pkg/apis/meta/v1` | 245.5 | — | — | `vm.Load` preflight error (`1628 problem(s): unsupported: native type ... not in registry`) |

**Findings:**
- **Sub-15 ms warm turns are real when `vm.ModeNative` is active at `vm.Load` time:** Registering `containerpb` and `gkeutil` natively drops warm `LoadCached` turns from `556 ms` → **`4.9 ms`** and `2018 ms` → **`10.7 ms`** because `LoadCached` no longer runs `preflight` (`check`) or `init` across those packages' transitive interpreted dependency trees.
- **Partial native tables fail closed at `vm.Load` preflight:** `k8s.io/apimachinery/pkg/apis/meta/v1` has only 4 types in our hand-written probe table, while other packages in `warmbase` (`k8s.io/api/core/v1`, `k8s.io/client-go`) reference hundreds of other `meta/v1` types. `yaegi/v2` catches every missing type at load time (`not in registry`). Production use of `vm.ModeNative` for large transitive packages requires complete generated tables (e.g. via `cmd/aotgen -native`).

## Operational notes & gotchas discovered

1. **Go AOT patch drift (`go1.26.11` vs `go1.26.10`):**
   - `yaegi/v2@v2.0.1` ships Go 1.26 AOT stdlib copies generated with `go1.26.10`, while kode-gopher pinned `go1.26.11` when these measurements were taken.
   - `kg-yaegi2 version` reports `patch_drift=true` (`host_go=go1.26.11`, `aot_go=[go1.26.10]`), while `vm.CheckAOT(false)` currently returns `nil` (`strict_check_ok=true`) because `yaegi/v2`'s embedded `gosources.txt` manifest records that `go1.26.11` did not modify any AOT-copied stdlib package.
   - When a future Go patch release *does* modify an AOT-copied stdlib package, `strict_check_ok` flips to `false` and `-allow-stale-aot` (or `-stale-aot-fallback`) is required until `yaegi/v2` cuts a new release.
   - `go1.26.12` is that release: with the root module on `go1.26.12`, `kg-yaegi2 version` reports `strict_check_ok=false` (`go1.26.12` is not in the embedded manifest; `database/sql`, `encoding/asn1` and others are stale) and `allow_stale_check_ok=true`. The measurements above were taken on `go1.26.11`.
2. **`http.DefaultServeMux` collision via `golang.org/x/net/trace`:**
   - Any host binary that links `google.golang.org/grpc` (or `containerpb`) runs `golang.org/x/net/trace.init()` at startup, registering `/debug/requests` on `http.DefaultServeMux`.
   - When an interpreted snippet or `LoadCached` turn also imports `grpc` / `containerpb`, the VM runs `golang.org/x/net/trace.init()` against the host's native `http.DefaultServeMux`, panicking with `/debug/requests is already registered`.
   - `runner` isolates `http.DefaultServeMux = http.NewServeMux()` around each `vm.RunMain`, `vm.Load`, and `LoadCached` turn. Any future production embedding must either keep `grpc` out of the VM host process or isolate `http.DefaultServeMux` per turn.
3. **`vm.Load` requires `Unrestricted: true, RealProcess: true` for curated SDKs:**
   - By default `vm.Load` applies Traefik plugin restrictions, rejecting `unsafe` (used by `google.golang.org/protobuf/reflect/protoreflect`, `k8s.io/client-go`, `kube-openapi`, `structured-merge-diff`) and `os/exec` (`k8s.io/client-go/plugin/pkg/client/auth/exec`).
   - In kode-gopher's architecture, isolation comes from the gVisor sandbox pod, so `bench` and `native-probe` set `Unrestricted: true, RealProcess: true` to match `vm.RunMain`.
