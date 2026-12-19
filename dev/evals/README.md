# kode-eval: scenario evals and a generated-code corpus for kode-gopher

`kode-eval` runs scenarios through real LLM agents whose only tools are
kode-gopher's MCP tools. It records every tool call (each Go program the
model wrote, how it built and ran, what came back), grades the final
answers, and writes all of it to a JSONL corpus with a documented schema.
It serves two purposes:

1. **Evals of kode-gopher itself.** Pass rates, cost, turns and failure
   modes per scenario and model. Run them before and after a change to the
   tool description, the executor or the sandbox image.
2. **A corpus for SDK design.** `kode-eval analyze` reports which packages
   programs import, which client constructors and client-go chains they
   call, which statement blocks and helpers recur across runs, how builds
   fail, and how often `sdk/gkeutil` is used. That evidence decides what a
   wrapper SDK should take over.

Live runs need a cluster and spend money, so they never run in CI. The
unit tests (`go test ./dev/evals/...`) are hermetic: they use fake
transcripts, a fake `claude` and a fake cluster, and the presubmits run
them.

## Quick start (k8s set, local kind)

```bash
# 1. The eval's own kind cluster, kode-evals. Uses its own kubeconfig
#    (.evals/kubeconfig) and never touches your current context or other
#    kind clusters. Checks that a sandbox snippet reads as the read-only
#    eval identity.
dev/evals/kind/up.sh

# 2. Build the runner, then run. It builds kode-gopher from this tree
#    unless you pass --kode-gopher.
go build -o bin/kode-eval ./dev/evals/cmd/kode-eval
bin/kode-eval list
bin/kode-eval run --models sonnet,haiku --reps 1 --judge-model haiku --budget 5

# 3. Analyze one or more corpora.
bin/kode-eval analyze .evals/runs/<timestamp> > analysis.md

# 4. Delete the cluster.
dev/evals/kind/down.sh
```

Use `bin/kode-eval run -h` to see all flags. The most-used ones:

| Flag | Default | |
|---|---|---|
| `--set` | `k8s` | `k8s` (the kind cluster) or `gcp` (a live project, opt-in) |
| `--only` | whole set | comma-separated scenario ids |
| `--models` | `sonnet` | comma-separated, as the harness names them |
| `--reps` | 1 | runs per scenario and model |
| `--parallel` | 3 | concurrent runs; keep it at or below the warm pool (`WARM` in `up.sh`) |
| `--budget` / `--run-budget` | 10 / 1.5 | total and per-run USD caps (see [Budget](#budget)) |
| `--judge-model` | off | LLM judge; without it, grading is deterministic only |
| `--timeout` | 15m | per-run wall clock |
| `--out` | `.evals/runs/<UTC timestamp>` | output dir; must not already hold a corpus |

Requirements: docker, kind, kubectl, go, and the `claude` CLI with
credentials that work from an empty config dir: Vertex
(`CLAUDE_CODE_USE_VERTEX` and friends pass through to the agent), an API
key, or an `apiKeyHelper`. A subscription login lives in the user's config
dir, which runs don't read, so it doesn't carry over.

## How a run works

For each scenario in turn:

1. **Setup.** Create the scenario's namespace, apply its manifests, run its
   setup script, then poll its verify script until the fault is visible. If
   setup fails, the scenario's runs are recorded as `setup_failed` and no
   agent starts.
2. **Agents.** Every model × rep, up to `--parallel` at once. Each run gets
   a private directory, an empty `CLAUDE_CONFIG_DIR` (no user settings,
   memory, skills or hooks), no built-in tools, and one MCP server,
   `kodegopher`. The agent's working directory is a fresh temp directory
   outside any repo, removed afterwards: started inside this repo, Claude
   Code would load its `CLAUDE.md`/`AGENTS.md` and git status into the
   prompt (checked; `driver.Scratch` refuses a temp dir under a project).
   The judge runs the same way.

   ```
   claude -p ──stdio──> kode-eval tap ──stdio──> kode-gopher serve --capture-dir=<run>/capture --capture-mode=all
   ```

3. **Capture.** Two sources, joined per call:
   - **The tap** (`kode-eval tap`) forwards MCP traffic unchanged and logs
     every `tools/call` request with its response and the latency between
     them. It records what the model sent and received: arguments, the full
     result including structured content and result values, `isError`, and
     calls to the other tools (`lookup_package_docs`, `gcp_auth_status`).
     It doesn't depend on the harness, so a core-agent or Gemini driver
     gets the same capture.
   - **kode-gopher's own debug capture** (`serve --capture-dir
     --capture-mode=all`, `internal/mcp/capture.go`). It gives the server's
     status for each call (`normalize_error`, `timeout`, ...) and the stage
     where a call that never built stopped. Each run gets its own capture
     directory, which is what links records to the run, scenario and model.
4. **Grade.** See [Grading](#grading). Only runs that finished (`ok`) are
   graded; a timed-out or failed run's last text is kept as its answer but
   never passes.
5. **Revert.** Run the scenario's revert script, then delete its namespace
   and wait for it to go. If a revert fails the eval stops, since leftover
   state would leak into later scenarios; the remaining scenarios are
   recorded as `setup_failed`. `--keep-state` skips this step.

After each run the runner scans the run's files for credential-shaped
text (OAuth access tokens, refresh tokens, private keys) and warns if it
finds any. It doesn't rewrite them. On the gcp set a snippet can read the
forwarded ADC file, so check the warning before sharing a corpus. The
analyzer applies the same scan to the examples it prints and replaces
any match with `[withheld: credential-shaped text]`.

**Identity on kind.** kode-gopher's shipped sandbox template mounts no
ServiceAccount token, because on GKE snippets reach clusters with Google
credentials. The eval's overlay (`dev/evals/kind/`) mounts the token of
`kode-eval-reader` instead, so `rest.InClusterConfig()` in a snippet
authenticates as a cluster-wide reader. That reader can't read Secrets,
write, exec or port-forward, and `up.sh` proves it with
`kind/testdata/probe.go`. The probe also checks that a sandbox can't reach
the GCE metadata server: on a GCE host (a Cloud Workstation) kind pods
could otherwise fetch the host's service-account token through NAT, and
Google client libraries use it unasked. The template's egress policy
blocks it, which needs kind v0.24 or newer (kindnet NetworkPolicy);
`up.sh` checks the version. The system prompt tells the model this, since
kode-gopher's tool description says sandboxes have no in-cluster access.
The host-side `kode-gopher serve` runs with the kind kubeconfig, which the
model never sees. For the k8s set it also runs with an empty `HOME` and
blank `GOOGLE_*` variables, so no local ADC is forwarded
(`gcp_auth_status` reports `mode=none`).

**Image.** When the current sources' sandbox tag is published, `up.sh` has
the sandbox node pull it straight from GHCR rather than copying 2.6 GB
through the local docker daemon. `BUILD=1` builds and loads it instead.

## Output

```
<out>/
  manifest.json          flags, versions, git commit
  runs.jsonl             one Run per agent run
  calls.jsonl            one Call per MCP tool call, joined to runs on run_id
  summary.md             a table per run
  scenarios/<id>.setup.log
  runs/<run_id>/
    transcript.jsonl     the harness's raw output (stream-json)
    tap.jsonl            raw tap records
    capture/             kode-gopher's debug records (kg-capture-*.json)
    snippets/<seq>-<outcome>/<files>   each program as files, for grep and editors
    answer.md, grade.json, mcp.json
```

Corpora hold result values, pod logs and anything else the programs
returned. Keep them out of git.

### Corpus schema (`kode-eval/v1`)

`corpus/corpus.go` defines the schema, and every record carries
`"schema": "kode-eval/v1"`. Adding a field is backward compatible.
Removing or renaming one bumps the version.

**Run** (`runs.jsonl`):

| Field | Meaning |
|---|---|
| `run_id` | `<scenario>.<model>.r<rep>` |
| `scenario`, `set`, `tags` | from the scenario |
| `driver`, `driver_version` | harness name and `--version` |
| `model`, `model_resolved` | as requested, and as the harness reported it |
| `rep` | 1-based |
| `kode_gopher` | `kode-gopher version` of the server under test (+ commit when built from the tree) |
| `started_at`, `duration_s` | wall clock |
| `status` | `ok`, `error`, `timeout`, `budget` (hit the per-run cap), `setup_failed`, `skipped_budget` |
| `error` | why, when not `ok` |
| `answer` | the final answer |
| `turns`, `cost_usd`, `usage` | from the harness; `usage` has input, output, cache-read and cache-write tokens. `cost_unknown` is set when the harness never reported a cost (killed, crashed): `cost_usd` is then a lower bound |
| `tool_calls`, `tool_calls_by_name`, `denied_calls` | the harness's own count |
| `exec` | from the capture: `calls`, `ok`, `build_errors`, `run_errors`, `tool_errors`, `tidied`, `repaired`, `snippets` (distinct programs), `first_ok_seq` |
| `grade` | see [Grading](#grading) |

**Call** (`calls.jsonl`), for every tool:

| Field | Meaning |
|---|---|
| `run_id`, `scenario`, `model` | join keys |
| `seq` | order the client sent the call, from 1, across all tools |
| `tool` | `execute_go_code`, `lookup_package_docs`, `gcp_auth_status` |
| `started_at`, `latency_ms` | request to response at the MCP boundary, including a session's sandbox claim on its first call |
| `outcome` | `ok`, `build_error`, `run_error`, `tool_error` (refused before a build), `rpc_error`, `no_response` |
| `error_kind` | category, e.g. `build:undefined`, `build:no_field_or_method`, `build:missing_module`, `run:forbidden`, `run:panic_nil`, `tool:normalize_error` (`corpus/classify.go`) |
| `error_excerpt` | the compiler's file:line diagnostics or the runtime/tool error, at most 600 bytes |
| `is_error` | the result's `isError` |
| `output_bytes` | text the model received |
| `arguments` | verbatim, for tools other than `execute_go_code` |

`execute_go_code` calls also have:

| Field | Meaning |
|---|---|
| `input` | `code` or `files` |
| `files` | path → source as sent (`code` is stored as `main.go`, as kode-gopher names it) |
| `extra_imports`, `read_only` | as sent |
| `code_sha256` | hash of `files`, so resent programs dedupe |
| `lines`, `imports`, `package` | from parsing the source (`package` "main" means verbatim mode) |
| `mode`, `phase`, `exit_code`, `tidied`, `repaired`, `build_ms`, `duration_ms`, `result_kind`, `warnings` | from kode-gopher's structured output (`repaired`: kode-gopher changed the source before the build it reports; `warnings` say how; `code_sha256` and `files` stay the source as sent) |
| `result_bytes`, `stdout_bytes`, `stderr_bytes` | sizes |
| `capture_status`, `stage` | from kode-gopher's debug record of the call |
| `attempt`, `retry_of` | `attempt` is n for the n-th call in an unbroken streak of failures (1 after a success); `retry_of` is the failed call it follows |

## Scenarios

`scenarios/<set>/<id>/scenario.yaml`, plus the files it names:

```yaml
id: crashloop                 # lowercase, unique
set: k8s                      # k8s | gcp
title: one line
tags: [pods, events, logs]    # the code shapes it exercises
namespace: kev-crashloop      # k8s: created before setup, deleted on revert
prompt: |
  Something in the kev-crashloop namespace keeps restarting. ...
setup:
  apply: [manifest.yaml]      # kubectl apply -n <namespace>
  script: setup.sh            # may write KEY=VALUE lines to $KODE_EVAL_VARS
  verify: verify.sh           # polled until it exits 0
  verify_timeout: 3m
  revert: revert.sh           # for anything outside the namespace
truth:
  summary: |                  # the reference answer, for the judge
  facts:
    - id: missing-env
      text: Says DATABASE_URL is not set.
      critical: true          # critical facts decide pass/fail
      match: ['DATABASE_URL'] # optional: all patterns must match (case-insensitive)
  wrong:                      # conclusions a good answer doesn't assert (judge only)
    - id: oom
      text: Claims the container is OOMKilled.
```

The prompt, truth text and match patterns are Go templates over the
built-in variables `namespace` and `project`, plus whatever the setup
script wrote. `{{re .node}}` quotes a variable for use in a pattern.
Scripts run with `KUBECONFIG`, `NS`, `SCENARIO_DIR`, `KODE_EVAL_VARS` and
`KODE_EVAL_<var>` set. `TestShippedScenarios` loads and renders every
scenario, so a malformed one fails presubmit.

**k8s set** (kind). Each scenario stresses a different code shape:

| id | shape |
|---|---|
| `crashloop` | pods, events, container logs |
| `owner-chain` | ownerReferences: Pod → Job → CronJob |
| `endpoints-empty` | Service selector → EndpointSlices → pods (adapted from k8s-lookout's triage case) |
| `sched-taint` | nodes, labels, taints, scheduling events |
| `config-override` | ConfigMaps, `env` vs `envFrom` |
| `rollout-stuck` | Deployment → ReplicaSets, revisions, image pull |
| `oom` | container status, last termination, resources |

**gcp set** (opt-in, never in CI): `gke-inventory` (Container API),
`quota-headroom` (Compute regional quotas), `error-logs` (Cloud Logging).
They need `--project` and `gcloud` for the read-only truth scripts. On this
set kode-gopher forwards your local ADC into the sandbox, unrestricted,
because forwarded credentials can't be narrowed to read-only scopes. The
prompts ask for reads only, but nothing enforces that, so run this set
only against a project where that's acceptable. Sandboxes still run on the
kind cluster.

## Grading

- **Deterministic.** Every fact with `match` patterns is checked against
  the answer. The deterministic check passes when every checkable critical
  fact matches. It needs at least one critical fact with patterns; without
  one it gives no verdict (`method: none`).
- **LLM judge** (`--judge-model`). Claude Code with `--json-schema`. It
  marks every fact present or absent and every wrong conclusion asserted or
  not, quoting evidence. Code applies the pass rule: every critical fact
  present, no wrong conclusion asserted, and every id marked. It also
  counts quotes that aren't in the answer (`unverified_evidence`). This
  follows k8s-lookout's triage eval.

`grade.passed` follows the judge when it ran cleanly, and also when its
verdict left ids out but what it did mark fails the run (a wrong
conclusion asserted, a critical fact marked absent). Otherwise it follows
the deterministic check, and `method` says which one decided. Both are
kept in the record. The patterns are a coarse fallback; they can't see
negation ("not OOMKilled"), so use the judge for numbers you'll quote,
and always for the gcp set.

## Budget

`--run-budget` is passed to the harness (`claude --max-budget-usd`).
`--budget` caps the whole eval: a run starts only if its per-run cap, plus
`--judge-reserve` when the judge is on, fits beside what's already spent
and what in-flight runs have reserved. Runs that don't fit are recorded as
`skipped_budget`. A run that waits for room starts when an in-flight run
settles. Claude Code checks its cap between turns, so a run can overshoot
by up to one turn. A run that never reported a cost (killed at its
timeout, crashed) is charged its full per-run cap (`cost_unknown` in the
corpus), and a judge attempt that reported no cost is charged its share
of the judge reserve, even when a retry succeeds.
The judge's reserve is also its `--max-budget-usd`, split over its two
attempts.

## Drivers

`driver.Driver` is the harness seam: `Run(ctx, Request) (Result, error)`.
The request carries the model, system prompt, prompt, the one MCP server
to register (command, args, env), a working directory, a transcript path,
a budget and a timeout. A driver reports only the answer, status, cost,
tokens and its own tool-call count. The tap captures tool traffic. To add
core-agent or a Gemini harness, implement `Driver` (start with
`driver/claude.go`), register it in `driver.New`, and add a transcript
parser test.

## Analyzer

`kode-eval analyze [--format md|json] [--top N] [--min-runs N] <dir>...`
reads `runs.jsonl` and `calls.jsonl` from each directory and computes code
features from the stored source, so the analysis can change without new
runs. Build-failure categories are recomputed from the stored excerpts
too. Run ids repeat across evals, so with several directories each run id
is prefixed with `<n>-<dir name>/`. It reports:

- an overview and per-scenario pass rates
- failures by kind, with an example
- retries
- imports
- client construction (`rest.InClusterConfig`, `kubernetes.NewForConfig`,
  `container.NewClusterManagerClient`, ...; standard-library functions
  such as `context.WithTimeout` are left out)
- package functions and client-go method chains
  (`CoreV1().Pods().List()`)
- **repeated statement blocks**: runs of consecutive top-level statements
  that recur across runs, with local names renamed, package aliases
  resolved to import paths and literals blanked
- repeated helper functions and helper names
- `sdk/gkeutil` usage, including `lookup_package_docs` calls that name it

A program counts once per run, however often it was resent.
