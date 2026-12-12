package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectRedactsAndRequiresExplicitCacheEvidence(t *testing.T) {
	raw := strings.Join([]string{
		`{"kind":"message","incremental":true,"content":"secret"}`,
		`{"kind":"message","tool_calls":[{"id":"secret-call","name":"read","args":{"path":"secret"}}],"usage":{"input_tokens":20,"cache_read_input_tokens_reported":true,"primary_coverage":"complete"}}`,
		`{"kind":"tool_result","tool_call_id":"secret-call","content":"secret","is_error":true}`,
		`{"kind":"message","content":"secret","usage":{"input_tokens":50,"cache_read_input_tokens_reported":true,"cache_read_input_tokens":30,"primary_coverage":"complete"},"verification_status":"passed"}`,
		`{"kind":"done","content":"secret"}`,
	}, "\n")
	got, err := collect(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got.Uncached == nil || *got.Uncached != 40 || got.ToolErrors != 1 || got.Tools["read"] != 1 || !got.Completed || got.Verification != "passed" {
		t.Fatalf("unexpected observation %+v", got)
	}
	var buf bytes.Buffer
	if err := writeJSON(&buf, got); err != nil || strings.Contains(buf.String(), "secret") {
		t.Fatalf("redaction failed: %s: %v", buf.String(), err)
	}
	partial, err := collect(strings.NewReader(strings.Replace(raw, `"cache_read_input_tokens_reported":true,`, "", 1)))
	if err != nil || partial.Uncached != nil {
		t.Fatalf("missing cache detail treated as zero: %+v: %v", partial, err)
	}
	torn, err := collect(strings.NewReader(strings.TrimSuffix(raw, `{"kind":"done","content":"secret"}`)))
	if err != nil || torn.Completed || torn.Verification != "unknown" {
		t.Fatalf("incomplete invocation counted as success: %+v: %v", torn, err)
	}
}

func TestCandidateFrozenBeforeHoldoutAndRepeatedWorkRejected(t *testing.T) {
	dev, hold := trialEvidence()
	choice := selectCandidate(dev)
	if choice != stablePolicy {
		t.Fatalf("unexpected candidate %q", choice)
	}
	if result := measureHoldout(choice, hold); result.Decision != "eligible" || result.CostCeiling != 120 {
		t.Fatalf("paired result %+v", result)
	}
	hold[1].Metrics.Verification = "failed"
	if result := measureHoldout(choice, hold); result.Decision == "eligible" {
		t.Fatal("missed individual verification regression")
	}
	hold[1].Metrics.Verification = "passed"
	aliased := hold[0]
	aliased.Case.Prompt = dev[0].Case.Prompt
	if _, err := splitFingerprints(dev, []observation{aliased}, nil); err == nil {
		t.Fatal("reused prompt accepted under a different task, family, and workload")
	}
	hold[0].Case.Family = dev[0].Case.Family
	hold[1].Case.Family = dev[0].Case.Family
	if _, err := splitFingerprints(dev, hold, nil); err == nil {
		t.Fatal("reused development family accepted in holdout")
	}
}

func TestCollectCountsDiscardedResponsesAndFailsClosedOnEventGap(t *testing.T) {
	raw := `{"kind":"assistant_generation_started"}
{"kind":"assistant_generation_finished"}
{"kind":"tool_route_rejected","usage":{"input_tokens":25,"primary_coverage":"complete","cache_read_input_tokens_reported":true}}
{"kind":"assistant_generation_started"}
{"kind":"assistant_generation_finished"}
{"kind":"verification_rejected","usage":{"input_tokens":30,"primary_coverage":"complete","cache_read_input_tokens_reported":true}}
{"kind":"assistant_generation_started"}
{"kind":"assistant_generation_finished"}
{"kind":"message","verification_status":"passed","usage":{"input_tokens":40,"primary_coverage":"complete","cache_read_input_tokens_reported":true}}
{"kind":"done"}`
	got, err := collect(strings.NewReader(raw))
	if err != nil || got.Uncached == nil || *got.Uncached != 95 || got.RejectedResponses != 2 || got.Responses != 3 {
		t.Fatalf("discarded response use was lost: %+v: %v", got, err)
	}
	withoutEvent := strings.Replace(raw, `{"kind":"verification_rejected","usage":{"input_tokens":30,"primary_coverage":"complete","cache_read_input_tokens_reported":true}}`, "", 1)
	got, err = collect(strings.NewReader(withoutEvent))
	if err != nil || got.Uncached != nil {
		t.Fatalf("incomplete delivery counted as complete use: %+v: %v", got, err)
	}
}

func TestCommandFreezesAndPersistsEvidenceWithoutReusingCases(t *testing.T) {
	root, history := t.TempDir(), t.TempDir()
	if err := os.Chmod(history, 0o700); err != nil {
		t.Fatal(err)
	}
	canonical, err := directory(root)
	if err != nil {
		t.Fatal(err)
	}
	flags := []string{"--root", root, "--project", "fixture", "--state", history}
	dev, hold := trialEvidence()
	encode := func(rows []observation) string {
		var buf bytes.Buffer
		for _, row := range rows {
			row.Version, row.Project = schemaVersion, "fixture"
			row.Binding = trialBinding{Root: digest([]byte(canonical)), Binary: digest([]byte("build")), Setup: digest([]byte("setup"))}
			row.Metrics.Responses, row.Metrics.CacheKnownResponses = 2, 2
			if err := writeJSON(&buf, row); err != nil {
				t.Fatal(err)
			}
		}
		return buf.String()
	}
	run := func(commandName, input string) (string, error) {
		var buf bytes.Buffer
		err := command(context.Background(), append([]string{commandName}, flags...), strings.NewReader(input), &buf, &buf)
		return buf.String(), err
	}
	if out, err := run("plan", encode(dev)); err != nil || !strings.Contains(out, `"decision":"awaiting_holdout"`) {
		t.Fatalf("plan: %s: %v", out, err)
	}
	first, err := run("evaluate", encode(hold))
	if err != nil || !strings.Contains(first, `"decision":"eligible"`) {
		t.Fatalf("evaluate: %s: %v", first, err)
	}
	again, err := run("evaluate", encode(hold))
	if err != nil || again != first {
		t.Fatalf("repeated evaluation changed evidence: %s: %v", again, err)
	}
	if _, err := run("plan", encode([]observation{hold[0], hold[2], hold[4]})); err == nil {
		t.Fatal("consumed holdout reused for development")
	}
	if err := os.Mkdir(filepath.Join(history, lockName), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := run("status", ""); err == nil {
		t.Fatal("status ignored exclusive lock")
	}
}

func TestCampaignCanaryReservationAndFallback(t *testing.T) {
	st := state{}
	st.Report = report{Decision: "eligible", Candidate: stablePolicy, CostCeiling: 30}
	if err := st.arm(stablePolicy, "approved-cli-path"); err != nil {
		t.Fatal(err)
	}
	if variant, err := st.reserveCanary("new"); err != nil || variant != stablePolicy {
		t.Fatalf("expected candidate reservation: %q: %v", variant, err)
	}
	if _, err := st.reserveCanary("another"); err == nil {
		t.Fatal("in-flight task was allowed to overlap")
	}
	st.finishCanary(metrics{Completed: true, Verification: "passed", Uncached: number(35)}, nil)
	if policy, err := st.reserveCanary("fresh-case"); err != nil || policy != baselinePolicy {
		t.Fatalf("expected fallback, got %q: %v", policy, err)
	}
	if _, err := st.reserveCanary("new"); err == nil {
		t.Fatal("automatically replayed an existing canary task")
	}
}

func number(value int64) *int64 { return &value }

func trialEvidence() (dev, hold []observation) {
	for i, id := range []string{"d1", "d2", "d3", "h1", "h2", "h3"} {
		entry := observation{
			Case:    experimentCase{Task: id, Family: "family-" + id, Workload: digest([]byte("workload-" + id)), Prompt: digest([]byte("prompt-" + id))},
			Variant: baselinePolicy,
			Metrics: metrics{CaptureSHA: digest([]byte("baseline-" + id)), Completed: true, Verification: "passed", Uncached: number(120), Tools: map[string]int{"tool_search": 1}},
		}
		if i < 3 {
			dev = append(dev, entry)
			continue
		}
		candidate := entry
		candidate.Variant = stablePolicy
		candidate.Metrics.Uncached = number(80)
		candidate.Metrics.CaptureSHA = digest([]byte("candidate-" + id))
		hold = append(hold, entry, candidate)
	}
	return dev, hold
}
