# Offline tool-preference lab

The lab measures which registered tool schemas the CLI exposes for supplied task prompts. It uses the real `AssembleAgent` and `LoopAgent` with a scripted local provider, then records the captured tool names and schema bytes. It does not call a remote model, execute tools, run `TurnRunner`, or measure task-completion quality. The result is evidence about static tool selection for the supplied inputs.

## Run a campaign

From the repository root, run the included example:

```sh
go run ./scripts/preference_lab \
  --root . \
  --scenarios scripts/preference_lab/examples/go-cli-recovery.json \
  --campaign .go-cli/preference-lab
```

`--root` must name the existing workspace whose tool catalog is being measured. It sets the CLI Git working directory and process working directory; it is not a filesystem sandbox. Standard CLI assembly can include `AGENTS.md` and `CLAUDE.md` from the workspace and its ancestors in the local system prompt. The lab does not read project source files for each task. Run it against a trusted workspace and use scenario prompts that do not contain secrets.

The lab supplies its own in-memory configuration and temporary `HOME`/XDG directories, so it does not load or modify personal settings. It sends measurement requests only to its scripted local provider.

The input is a version 1 JSON file with a `project_id`, `profile` (`default` or `edge`), optional `baseline_preferred_tools`, and `development` and `holdout` task arrays. Each array needs at least three tasks. Every task needs a unique ID, a distinct prompt, and one to 16 exact `required_tools` names registered in the assembled catalog. IDs and prompts must be unique across both splits. The default visibility limit is 30 tools; `edge` uses 12. The optional baseline is the starting `runtime.preferred_tools` list, with at most 16 unique exact names. The checked-in examples show the complete input shape.

Use tasks based on real needs of the target project. `required_tools` is the input ground truth: the lab does not infer it from the prompt. Keep the development and holdout prompts representative and independent. Later rounds in the same campaign must use fresh IDs and prompts; previously used development samples cannot become holdout samples, and a measured holdout cannot be reused. Keep the same project, profile, workspace, and tool catalog for a campaign. After an accepted round, the campaign retains its incumbent; omit `baseline_preferred_tools` on later runs or set it to the exact incumbent.

## Decisions and evidence

The lab builds a bounded set of exact-name preference candidates from missing development tools and remeasures them through the assembled CLI. Accepted development tasks become guards for later rounds. The best eligible candidate is measured once on holdout. Acceptance requires improved required-tool coverage, no per-task visibility regression, schema growth no greater than 10% or 1 KiB per task (whichever allowance is larger), and the required pinned tools on both splits. If development has no eligible candidate, holdout is not measured. Missing or invalid inputs, incomplete evidence, no development gain, or a holdout regression cannot produce a recommendation.

Each completed round writes `report.json` and a `rollback.yaml` containing the incumbent preference list. An accepted round also writes `recommendation.yaml`; rejected rounds do not write a recommendation. The campaign-level `state.json` retains accepted development prompts in plaintext for future guards; holdout prompt text is kept as hashes in campaign state. Scenario files still contain the prompts you supplied. Use sanitized inputs, protect both scenario files and campaign evidence, and do not include credentials or private data. Newly created campaign directories use mode `0700` and evidence files use `0600`; ensure any pre-existing campaign directory and its parents are private as well.

The script never applies a recommendation or changes runtime configuration. Review the report and rollback file, then copy an accepted list into trusted configuration yourself. A crash can leave an incomplete round that fails closed on the next run; review its evidence and start a new campaign if it cannot be recovered. A stale `.preference-lab.lock` blocks the campaign: remove it only after verifying that the previous process has stopped.
