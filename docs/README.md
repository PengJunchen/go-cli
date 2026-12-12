# Documentation

- [Project overview and quick start](../README.md) · [中文介绍](../README.zh-CN.md)
- [Runtime configuration, sessions, memory, and extensions](runtime-guide.md): customization and loading, saved conversation recovery, project memory, build choices, trust, and execution boundaries.
- [Public extension worker API](../pkg/extensionapi/v1/README.md): JSONL protocol, supported contributions, process lifecycle, and isolation boundaries.
- [Runtime tool selection and process recovery](runtime-guide.md#prefer-particular-tools): preferred tools, steering, saved-session recovery, long-running command waits, and container execution.
- [Stable tool declarations and tool-result context](runtime-guide.md#stable-tool-declarations) covers tool discovery and invocation, paged results, and incremental file reads.
- [Verification and machine-readable results](runtime-guide.md#verification-and-machine-readable-results) covers runtime evidence, corrections, and JSON event output.
- [Project learning from local runs](../scripts/project_learning/README.md) covers sanitized observations and an opt-in workflow for trying runtime settings locally.
- [Offline tool-preference lab](../scripts/preference_lab/README.md): measure tool-schema visibility and review a holdout-gated configuration suggestion.
