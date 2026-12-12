# Project learning from go-cli runs

`project_learning` turns local prompt-event captures into sanitized observations, uses development evidence to select one policy, and checks that policy against independent paired holdout runs. It can then try the same policy on at most three explicitly requested invocations within 24 hours. The [preference lab](../preference_lab/README.md) remains available to measure static tool-schema visibility against known task requirements.

## Collect evidence

Run from the repository that contains this script. Set `root` to the target project and run the measured go-cli prompt in that directory. Use a private directory for the campaign and captures. The campaign directory must exist, have mode `0700`, and be outside `root`.

```sh
private="$(mktemp -d)"
campaign="$private/campaign"
mkdir -m 700 "$campaign"
umask 077

root=/absolute/path/to/trusted/project
cli=/canonical/path/to/trusted/go-cli
project=example-project
build="$(shasum -a 256 "$cli" | cut -d ' ' -f 1)"
setup="$(shasum -a 256 "$private/setup.txt" | cut -d ' ' -f 1)"
workload="$(shasum -a 256 "$private/workload.txt" | cut -d ' ' -f 1)"
prompt="$private/prompt.txt"

(
  cd "$root" || exit
  GO_CLI_RUNTIME_STABLE_TOOL_PREFIX=false \
  GO_CLI_RUNTIME_HISTORY_RESULT_PROJECTION=false \
  GO_CLI_RUNTIME_INCREMENTAL_FILE_CONTEXT=false \
  "$cli" prompt --output json -- "$(cat "$prompt")"
) > "$private/raw.ndjson"

go run ./scripts/project_learning collect \
  --root "$root" --project "$project" --task dev-case-1 --family dev-family-1 \
  --setup-sha256 "$setup" --workload-sha256 "$workload" --cli-sha256 "$build" \
  --prompt-file "$prompt" --variant baseline --input "$private/raw.ndjson" \
  >> "$private/development.ndjson"
```

Create the setup descriptor before starting. Record the provider, model, applicable config and policy versions, environment, and trial controls. Create a workload descriptor that consistently identifies the task, fixtures, and starting snapshot. Use trusted descriptors with stable identifiers and without credentials. Give `collect` the exact submitted prompt text. Both `collect` and the managed canary remove trailing line feeds to match the shell command substitution above. Spaces and interior newlines remain part of the prompt. A changed binary or declared setup requires fresh evidence. A capture and its metadata are operator-attested. The tool checks their consistency and fingerprints. You are responsible for the correspondence between captured runs, prompts, and descriptors.

Raw CLI output can contain prompts, output text and tool arguments. Protect it and delete it when you no longer need it. The collector writes only pseudonymous IDs, hashes, bounded counts, allowlisted tool names, and verification and token evidence. Repeated reads and outputs are counted in memory. Paths, output hashes, arbitrary tool names, and output contents stay out of observations. The canary forwards ordinary CLI NDJSON to stdout, so treat that output like any raw capture.

## Freeze a candidate and test it

Use representative development cases from at least three independent task families. Keep holdout tasks under independent ownership and group near-duplicate work in the same family. Collect development with all three experiment switches explicitly off. Freeze the round before assessing the holdout.

```sh
go run ./scripts/project_learning plan --root "$root" --project "$project" \
  --state "$campaign" --input "$private/development.ndjson"
```

The report aggregates failures, unverified runs, cache coverage, discovery, repeated reads, large or duplicate results, and multi-tool tasks. It offers suggestions for tool priority, compaction, delegation, and verification order. A runtime experiment can be frozen when at least two development families with measured uncached work exhibit the relevant signal.

| Policy | Development signal | Runtime setting |
| --- | --- | --- |
| `stable-tool-prefix` | Tool discovery calls | `runtime.stable_tool_prefix` |
| `history-result-projection` | Large or duplicate tool receipts | `runtime.history_result_projection` |
| `incremental-file-context` | Repeated reads of the same path within a run | `runtime.incremental_file_context` |

The policy with evidence from the most independent families is frozen. Ties prefer incremental file context, followed by stable tool prefix and history-result projection. Exact tool priorities, delegation guidance, and verification ordering stay advisory.

Collect paired baseline and frozen-candidate observations for fresh holdout cases from at least three independent families. For each pair, use the same prompt, task descriptor, setup, and binary. Restore equivalent starting state, control or balance cache warmup and trial order, and use identical verification criteria. Set only the frozen policy's corresponding process environment variable to `true` in its trial. The other two stay explicitly off. Label each row with the exact `--variant`. Keep live trials under the usual CLI trust and approval settings. Use trusted workspaces and explicitly approved tasks.

```sh
go run ./scripts/project_learning evaluate --root "$root" --project "$project" \
  --state "$campaign" --input "$private/holdout.ndjson"
```

Eligibility requires `passed` for every invocation, full cache evidence for the observed assistant responses, zero per-case regressions in uncached input, tool errors, or rejected responses, and at least a 10% aggregate reduction in observed uncached input. Uncached input is provider-reported input minus cache-read input. An explicitly reported zero is valid. Rejected assistant responses count when included in the event stream. Missing usage, an incomplete guarded generation sequence, or an incomplete terminal run does not qualify. The metric covers assistant responses recorded by the prompt stream. Billing, provider retries hidden by the transport, child operations and cross-project effectiveness require separate measurements. Runtime verification reports observed checks, so design the holdout with checks that represent task correctness.

The same canonical evidence can be submitted again to read the current result without rerunning a trial or opening a new round. Task, family, workload, submitted prompt, and capture fingerprints block cross-split and cross-round reuse in the campaign. Pair arms share a task, family, workload, and prompt but require distinct capture fingerprints. Use a new task family for each managed canary. Family IDs and workload descriptors must accurately identify related work. Fingerprints detect exact reuse and metadata collisions. Humans still need to group semantic near-duplicates and keep proposed changes independent of holdout findings.

## Run an opted-in canary

An eligible report authorizes the following explicit workflow. `arm` binds the policy to the canonical workspace and the operator-specified go-cli executable. The executable must have the measured SHA-256 and Go build metadata for `cmd/cli`.

```sh
go run ./scripts/project_learning arm --root "$root" --project "$project" \
  --state "$campaign" --variant stable-tool-prefix --cli "$cli"

go run ./scripts/project_learning canary --root "$root" --project "$project" \
  --state "$campaign" --cli "$cli" --setup-sha256 "$setup" \
  --task canary-case-1 --family canary-family-1 --workload-sha256 "$workload" \
  --prompt-file "$prompt"
```

Before running a canary, update `workload` and `prompt` to identify a new comparable task and confirm the setup still matches. The wrapper hashes a private executable snapshot of the selected CLI before launching that same snapshot for the prompt. It keeps normal CLI config, trust, and approval handling and removes inherited dynamic loader overrides and private supervisor bootstrap variables. Within this controlled experiment, the baseline explicitly disables all three candidate switches. The candidate differs by one switch. Rollback returns future wrapper invocations to the same baseline. Call go-cli directly to use the settings from your regular configuration.

A failed or incomplete invocation, missing verification or cache evidence, or a metric above the maximum observed holdout baseline retires the candidate. The wrapper emits the canary decision on stderr and leaves the current prompt's side effects to the normal CLI. There is no automatic replay of the current prompt. Checking the baseline on a subsequent task requires another explicit `canary` invocation. Successful canaries also expire after three runs or 24 hours.

Use `status` or `rollback` with the same `--root`, `--project`, and `--state` flags for inspection or early termination. Campaign commands update only the named private directory. Direct CLI invocations never read campaign state. An exclusive lock serializes writes and managed runs, and the tool records each reservation before starting the CLI. If an interrupted process leaves `.campaign.lock`, confirm the wrapper and its child have stopped before removing the empty lock directory and any leftover `.canary-cli-*` snapshot directories. Then run `rollback` to close any pending reservation. Its task stays consumed. Rollback also abandons a frozen experiment waiting for holdout. A later round requires fresh development and holdout families and a fresh manual arm. Keep the same private campaign to retain reuse protection.

## Offline replay

The two [example captures](examples) are synthetic events for testing the workflow. The token figures are fixtures. From this repository root, the following shows an eligible round with three independent fixture pairs and a modeled decrease from 600 to 360 observed uncached input tokens. It runs the evaluator locally and leaves the canary unarmed.

```sh
demo="$(mktemp -d)"
mkdir -m 700 "$demo/campaign"
umask 077
sha() { printf '%s' "$1" | shasum -a 256 | cut -d ' ' -f 1; }
go build -o "$demo/learning" ./scripts/project_learning

for case in dev-1 dev-2 dev-3 hold-1 hold-2 hold-3; do
  printf 'Fixture task %s' "$case" > "$demo/prompt"
  for variant in baseline stable-tool-prefix; do
    if [ "$variant" = baseline ]; then
      capture=baseline
    else
      case "$case" in dev-*) continue ;; esac
      capture=candidate
    fi
    case "$case" in dev-*) split=development ;; *) split=holdout ;; esac
    sed -e "s/RUN_PLACEHOLDER/${case}-${variant}/g" \
      "scripts/project_learning/examples/prompt-$capture.ndjson" |
      "$demo/learning" collect --root . --project replay --task "$case" --family "$case" \
        --prompt-file "$demo/prompt" --workload-sha256 "$(sha "$case")" \
        --setup-sha256 "$(sha fixture-setup)" --cli-sha256 "$(sha fixture-build)" \
        --variant "$variant" >> "$demo/$split.ndjson"
  done
done

"$demo/learning" plan --root . --project replay --state "$demo/campaign" \
  --input "$demo/development.ndjson"
"$demo/learning" evaluate --root . --project replay --state "$demo/campaign" \
  --input "$demo/holdout.ndjson"
```
