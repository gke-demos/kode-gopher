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
bin/kode-eval run --driver claude,core-agent --models claude-sonnet-5-5,claude-haiku-4-5 \
  --judge-model claude-haiku-4-5 --budget 5

# 3. Analyze one or more corpora.
bin/kode-eval analyze .evals/runs/<timestamp> > analysis.md

# 4. Delete the cluster.
dev/evals/kind/down.sh
```

Use `bin/kode-eval run -h` to see all flags. The most-used ones:

| Flag | Default | |
|---|---|---|
| `--set` | `k8s` | `k8s` or `hard` (the kind cluster; `hard` needs `--judge-model`), `gcp` (a live project, opt-in) or `gke` (a dedicated GKE cluster, opt-in; see [gke set](#gke-set)) |
| `--only` | whole set | comma-separated scenario ids |
| `--driver` | `claude` | comma-separated harnesses: `claude` (Claude Code), `core-agent` |
| `--models` | `claude-sonnet-5-5` | comma-separated model ids, each run on every driver; `driver:model` runs on one driver only, e.g. `core-agent:gemini-4-hydrogen` |
| `--reps` | 1 | runs per scenario, driver and model |
| `--claude-bin` / `--core-agent-bin` | on `PATH` | harness binaries; `CORE_AGENT_BIN` also sets core-agent's. A core-agent too old for the driver's flags exits 2 with its usage text (`core-agent refused to start`); build a current one |
| `--parallel` | 3 | concurrent runs; keep it at or below the warm pool (`WARM` in `up.sh`) |
| `--budget` / `--run-budget` | 10 / 1.5 | total and per-run USD caps (see [Budget](#budget)) |
| `--judge-model` | off | LLM judge; without it, grading is deterministic only |
| `--timeout` | 15m | per-run wall clock |
| `--out` | `.evals/runs/<UTC timestamp>` | output dir; must not already hold a corpus |

Use full model ids rather than Claude Code's `sonnet`/`haiku` aliases:
core-agent doesn't know the aliases, and Claude Code resolves them through
the operator's environment (`ANTHROPIC_DEFAULT_SONNET_MODEL`), so the same
alias could mean different models on the two drivers.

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
finds any. It doesn't rewrite them. On the gcp and gke sets a snippet can read the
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
`up.sh` checks the version. The system prompt tells the model this:
kode-gopher's tool description doesn't say how a sandbox reaches its
cluster, and the one route it names, `gkeutil.DialClientset` with Google
credentials, doesn't apply to kind.
The host-side `kode-gopher serve` runs with the kind kubeconfig, which the
model never sees. For the k8s set it also runs with an empty `HOME` and
blank `GOOGLE_*` variables, so no local ADC is forwarded
(`gcp_auth_status` reports `mode=none`). The tap applies these itself
(`--env`) before starting the server, so they hold whichever way a
harness merges an MCP server's `env` block.

**Image.** When the current sources' sandbox tag is published, `up.sh` has
the sandbox node pull it straight from GHCR rather than copying 2.6 GB
through the local docker daemon. `BUILD=1` builds and loads it instead.

**metrics-server.** `up.sh` also installs metrics-server (`MS_VERSION`,
with `--kubelet-insecure-tls` for kind's kubelets): the hard set's
`replica-fight` needs a working HPA.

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
| `run_id` | `<scenario>.<driver>.<model>.r<rep>` |
| `scenario`, `set`, `tags` | from the scenario |
| `driver`, `driver_version` | harness name (`claude`, `core-agent`) and `--version` |
| `provider` | model API: `anthropic-vertex`, `vertex` (Gemini), `anthropic`, `bedrock` |
| `model`, `model_resolved` | as requested, and as the harness reported it |
| `rep` | 1-based |
| `kode_gopher` | `kode-gopher version` of the server under test (+ commit when built from the tree) |
| `started_at`, `duration_s` | wall clock |
| `status` | `ok`, `error`, `timeout`, `budget` (hit the per-run cap), `setup_failed`, `skipped_budget` |
| `error` | why, when not `ok` |
| `answer` | the final answer |
| `turns`, `cost_usd`, `usage` | from the harness; `usage` has input (uncached), output, cache-read and cache-write tokens, plus `reasoning_tokens` where the harness reports thinking apart from output (Gemini through core-agent). `cost_unknown` is set when the harness never reported a cost (killed, crashed): `cost_usd` is then a lower bound |
| `tool_calls`, `tool_calls_by_name`, `denied_calls` | the harness's own count, by bare tool name (`execute_go_code`), whatever prefix the harness uses |
| `exec` | from the capture: `calls`, `ok`, `build_errors`, `run_errors`, `tool_errors`, `tidied`, `repaired`, `snippets` (distinct programs), `first_ok_seq` |
| `grade` | see [Grading](#grading) |

**Call** (`calls.jsonl`), for every tool:

| Field | Meaning |
|---|---|
| `run_id`, `scenario`, `driver`, `model` | join keys |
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
| `exec_index` | n for the run's n-th `execute_go_code` call (`seq` counts every tool) |
| `exit_zero_error` | the program ran and exited 0, yet kode-gopher reported an error because its `result.json` was unusable or had no `kind` (e.g. raw JSON without the `{kind, value}` envelope). A snippet returning an error on purpose (kind `error`) is not counted |

Calls come from the tap and kode-gopher's capture, not from the harness,
so they have the same shape for every driver.

## Scenarios

`scenarios/<set>/<id>/scenario.yaml`, plus the files it names:

```yaml
id: crashloop                 # lowercase, unique
set: k8s                      # k8s | hard | gcp | gke
title: one line
tags: [pods, events, logs]    # the code shapes it exercises
namespace: kev-crashloop      # k8s, gke: created before setup, deleted on revert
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
built-in variables `namespace` and `project` (and on the gke set `cluster` and `location`), plus whatever the setup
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

**hard set** (kind, `--set hard --judge-model ...`). The k8s set's
scenarios are solved by every driver and model, so they can't rank them.
These are incidents whose cause a careful read of the symptom's own spec
and status doesn't show: the answer needs timing (which of several
changes lines up with the onset), logs in another pod, intermittent
traces, or how several reasonable objects interact. Each spans several
namespaces, with unrelated noise (a CrashLoop, a failed Job) in one of
them, and the prompts name no namespace. All seven are ported from
k8s-lookout's triage eval, held-out set 5
(`github.com/go-steer/k8s-lookout`, `dev/evals/triage/heldout/`,
Apache-2.0); each `scenario.yaml` names its source case. The facts carry
no match patterns, since a pattern can't tell a near miss from the
answer, so the set is judge-graded and `run --set hard` requires
`--judge-model`. Setup takes 3 to 8 minutes per scenario, because the
fixtures space their changes out in time. Each setup labels the namespaces
it creates `kode-eval/fixture=hard` and starts by deleting any namespace
so labeled, so an interrupted run's leftovers don't become noise in the
next scenario.

| id | what makes it hard |
|---|---|
| `conn-ceiling` | a scale-up pushes connection pools past a shared server's maxclients; only the new pods fail (time, logs, interaction) |
| `cpu-default` | timeouts blamed on the database; a LimitRange default CPU limit reached the pods with an unrelated rollout (misleading, time, interaction) |
| `export-two` | two independent changes: an object-size cap and a worker scale-down (two causes, time, logs) |
| `fx-quota` | 429s blamed on the dependency; the caller's own release multiplied its call rate (misleading, time, logs) |
| `lock-bursts` | one-minute failure waves from a CronJob re-scheduled from nightly to every 3 minutes (intermittent, time, logs) |
| `replica-fight` | periodic disconnects from a gitops CronJob forcing `replicas: 2` against the HPA (interaction, intermittent, time) |
| `stuck-fallback` | one replica in five stuck in fallback since it started during a dependency's restart (intermittent, time, logs) |

**gcp set** (opt-in, never in CI): `gke-inventory` (Container API),
`quota-headroom` (Compute regional quotas), `error-logs` (Cloud Logging).
They need `--project`, and `gcloud`, `curl` and `jq` for the read-only
truth scripts. On this set kode-gopher forwards your local ADC into the
sandbox, unrestricted, because forwarded credentials can't be narrowed to
read-only scopes. The prompts ask for reads only, but nothing enforces
that, so run this set only against a project where that's acceptable, and
read the programs in `calls.jsonl` afterwards. Sandboxes still run on the
kind cluster.

Their truth comes from the live project at setup, so it drifts while the
agents work; the truth summaries tell the judge how much drift to allow.
`error-logs` takes its counts from Cloud Monitoring's
`logging.googleapis.com/log_entry_count` metric rather than from reading
entries: a busy project logs far more ERROR entries in an hour than a
bounded `gcloud logging read` returns, and in a spot check the metric
matched the Logging API's entries for the same window. The prompt names
that window in absolute UTC times (the hour ending 5 minutes before
setup), so every run counts the same hour however late it starts. The
truth reads with your ADC, the identity the agent's programs use. Setup
refuses to run when the leader isn't clearly ahead (the runner-up within
20%). Agents that page through entries share the
project's Cloud Logging read quota (60 requests a minute), so parallel
runs starve each other; run `error-logs` with `--parallel 1` when you
compare arms.

### gke set

The `gke` set breaks workloads in a dedicated GKE cluster and asks about
them by project, location and cluster name. The sandboxes stay on the kind
cluster, outside the GKE cluster, so a program has to reach the cluster's
Kubernetes API through the GKE API with the forwarded ADC: that's what
`sdk/gkeutil`'s `DialClientset` and `DialRESTConfig` do, and the
analyzer's gkeutil section shows whether models find them. The sandbox's
in-cluster token reads the kind cluster, where none of these namespaces
exist. As on the gcp set, your ADC is forwarded unrestricted.

The gke system prompt says the sandbox isn't in that cluster and that
`rest.InClusterConfig()` reaches an unrelated one: without it a model
reads the kind cluster, finds no such namespace and reports that. It
doesn't name gkeutil; finding the helper is left to kode-gopher's own
tool description, which is what the set measures.

```bash
# 1. The kind cluster for sandboxes, as for the k8s set.
dev/evals/kind/up.sh

# 2. The GKE cluster: kode-eval-gke, a small zonal Standard cluster in
#    us-central1-a with the control-plane DNS endpoint on, labelled
#    kode-eval=gke. It writes its own kubeconfig, .evals/gke/kubeconfig,
#    and never touches your current context.
PROJECT=<project> dev/evals/gke/up.sh

# 3. Run.
bin/kode-eval run --set gke --project <project> --driver claude,core-agent \
  --models claude-sonnet-5-5,claude-haiku-4-5 --judge-model claude-sonnet-5-5

# 4. Delete it (only a cluster carrying the label; gcloud asks first).
PROJECT=<project> dev/evals/gke/down.sh
```

Setup and revert write to the GKE cluster: the runner creates and deletes
each scenario's namespace there and applies its manifests. Before
anything runs, `kode-eval` checks that `--gke-kubeconfig` (default
`.evals/gke/kubeconfig`) has the current context gcloud gives that cluster,
`gke_<project>_<location>_<cluster>`, and refuses otherwise; setup then
uses a copy in the output dir holding only that context, so switching
contexts or rerunning `up.sh` mid-run can't redirect it. gke scenario
namespaces must start with `kev-gke-`, and gke scenarios take manifests
and a read-only verify script only: no setup or revert script, which
could write outside the namespace.
`--gke-cluster` and `--gke-location` default to `up.sh`'s cluster; they
also become the template variables `cluster` and `location`.

| id | shape |
|---|---|
| `gke-bad-config` | crash loop: container logs, ConfigMap via `envFrom`, Services |
| `gke-not-ready` | pods Running but not Ready: readiness probe, events, EndpointSlices |
| `gke-quota-blocked` | Deployment short of replicas: ReplicaSet events, ResourceQuota |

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
and always for the gcp and gke sets.

## Budget

`--run-budget` is passed to the harness (`claude --max-budget-usd`,
`core-agent --max-session-cost-usd`; 0 turns both off).
`--budget` caps the whole eval: a run starts only if its per-run cap, plus
`--judge-reserve` when the judge is on, fits beside what's already spent
and what in-flight runs have reserved. Runs that don't fit are recorded as
`skipped_budget`. A run that waits for room starts when an in-flight run
settles. Claude Code checks its cap between turns, so a run can overshoot
by up to one turn; core-agent cuts the turn in flight (status `budget`). A run that never reported a cost (killed at its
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
a harness, implement `Driver`, register it in `driver.New`, and add a
transcript parser test.

| Driver | How it runs |
|---|---|
| `claude` | `claude -p … --output-format stream-json`, empty `CLAUDE_CONFIG_DIR`, `--tools ""`, only `mcp__kodegopher` allowed, `--permission-mode dontAsk`, `--strict-mcp-config`, `--max-budget-usd` |
| `core-agent` | `core-agent -p … -c <run>/core-agent/config.json`, as k8s-lookout's triage eval runs it: HOME and cwd are empty scratch dirs, every built-in tool disabled, permission mode `allow` with only `mcp:kodegopher_*` allowed, MCP digesting, agentic tools, background agents, checkpoints, the watchdog and session titles off, `--max-session-cost-usd`, `max_wallclock_seconds` from `--timeout` (killed a minute later as a backstop). The provider follows the model: `gemini-*` on `vertex`, anything else on `anthropic-vertex`; `CORE_AGENT_PROVIDER` pins one. Model calls use Google ADC (the operator's `~/.config/gcloud` file, named explicitly since HOME is empty), project from `ANTHROPIC_VERTEX_PROJECT_ID`, location from `GOOGLE_CLOUD_LOCATION` if set, else `global` for Gemini (where Gemini 4 models are served) and `CLOUD_ML_REGION` (default `global`) for Claude. Tools appear as `kodegopher_<tool>`. With every built-in disabled its prompt is a little smaller than Claude Code's (about 6–9k prompt tokens a turn against 8–14k in the first baseline). |

## Analyzer

`kode-eval analyze [--format md|json] [--top N] [--min-runs N] [--by-corpus] <dir>...`
reads `runs.jsonl` and `calls.jsonl` from each directory and computes code
features from the stored source, so the analysis can change without new
runs. Build-failure categories are recomputed from the stored excerpts
too. Run ids repeat across evals, so with several directories each run id
is prefixed with `<n>-<dir name>/`; `--by-corpus` splits the driver and
model table by that prefix, to compare evals side by side. A build that
failed with an unused import among other errors is counted under the
other error, since kode-gopher repairs import-only failures. It reports:

- an overview, per-scenario pass rates, and a table per driver and model
  (pass rate, agent cost, turns, exec calls, build errors, output tokens,
  duration)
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
