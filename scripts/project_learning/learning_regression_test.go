package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCollectionRejectsUnmatchedGenerationLifecycle(t *testing.T) {
	const usage = `"usage":{"input_tokens":20,"cache_read_input_tokens_reported":true,"primary_coverage":"complete"}`
	const terminal = `{"kind":"done"}`
	const final = `{"kind":"message","run_id":"run","canonical_transcript_index":2,"verification_status":"passed",` + usage + `}`
	const start = `{"kind":"assistant_generation_started","run_id":"run","canonical_transcript_index":2}`
	const finish = `{"kind":"assistant_generation_finished","run_id":"run","canonical_transcript_index":2}`
	for name, rows := range map[string][]string{
		"finish before start":    {finish, start, final, terminal},
		"wrong response index":   {start, finish, strings.Replace(final, "index\":2", "index\":3", 1), terminal},
		"missing response index": {start, finish, strings.Replace(final, `"canonical_transcript_index":2,`, "", 1), terminal},
		"mixed run identity":     {start, finish, strings.Replace(final, `"run_id":"run",`, "", 1), terminal},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := collect(strings.NewReader(strings.Join(rows, "\n")))
			if err == nil && result.Uncached != nil {
				t.Fatalf("invalid lifecycle accepted as spend evidence: %+v", result)
			}
		})
	}
	result, err := collect(strings.NewReader(strings.Join([]string{start, finish, final, terminal}, "\n")))
	if err != nil || result.Uncached == nil || *result.Uncached != 20 {
		t.Fatalf("matched lifecycle rejected: %+v: %v", result, err)
	}
}

func TestCollectionMarksPostTerminalEventGapIncomplete(t *testing.T) {
	raw := `{"kind":"message","verification_status":"passed","usage":{"input_tokens":20,"cache_read_input_tokens_reported":true,"primary_coverage":"complete"}}
{"kind":"done"}
{"kind":"event_gap"}`
	result, err := collect(strings.NewReader(raw))
	if err != nil || result.Completed || result.Uncached != nil {
		t.Fatalf("event gap must be recorded as incomplete evidence: %+v: %v", result, err)
	}
}

func TestStatusExpiresUnspentCanary(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	canonical, err := directory(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s := &state{Version: schemaVersion, Project: "test", RootSHA: digest([]byte(canonical)), Seen: make(map[string]bool)}
	s.Canary = canaryState{CLIPath: "/some/cli", Status: "armed", Remaining: 2, Expires: time.Now().Add(-time.Hour)}
	if err := saveState(dir, s); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	if err := command(context.Background(), []string{"status", "--root", root, "--state", dir, "--project", "test"}, strings.NewReader(""), &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `"status":"expired"`) || !strings.Contains(output.String(), `"remaining":0`) {
		t.Fatalf("status still advertises candidate runs after expiration: %s", output.String())
	}
}

func TestCanaryCaptureCannotBeReusedAsDevelopmentEvidence(t *testing.T) {
	dev, _ := trialEvidence()
	s := &state{Seen: make(map[string]bool), Report: report{Decision: "eligible", Candidate: stablePolicy, CostCeiling: 200}}
	if err := s.arm(stablePolicy, "/cli"); err != nil {
		t.Fatal(err)
	}
	s.Canary.Remaining = 1
	if _, err := s.reserveCanary(digest([]byte("fresh-task"))); err != nil {
		t.Fatal(err)
	}
	s.finishCanary(dev[0].Metrics, nil)
	if _, err := s.plan(dev, digest([]byte("fresh-development"))); err == nil {
		t.Fatal("evidence from a completed canary was reused under new development task metadata")
	}
}

func TestPromptFilePreservesSubmittedWhitespace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prompt")
	const original = "  preserve the leading and trailing spaces  "
	if err := os.WriteFile(path, []byte(original+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	text, err := promptText(path)
	if err != nil || text != original {
		t.Fatalf("prompt differs from documented shell submission: %q: %v", text, err)
	}
}

func TestCanaryRunsMeasuredSnapshotAfterOriginalPathChanges(t *testing.T) {
	private := t.TempDir()
	selected := filepath.Join(private, "selected-go-cli")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", selected, "../../cmd/cli")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI fixture: %s: %v", output, err)
	}
	selected, err := filepath.EvalSymlinks(selected)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(selected)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, remove, err := snapshotBinary(private, selected, digest(raw))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)
	if err := os.Rename(selected, selected+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selected, []byte("unrelated file"), 0o700); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(t.Context(), snapshot, "version").CombinedOutput(); err != nil {
		t.Fatalf("measured CLI could not run after original path changed: %s: %v", output, err)
	}
	t.Run("real verified prompt NDJSON", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			var response string
			switch requests.Add(1) {
			case 1:
				response = `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"check","type":"function","function":{"name":"bash","arguments":"{\"command\":\"make test\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":12,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":2}}}`
			case 2:
				response = `{"choices":[{"message":{"role":"assistant","content":"The tests passed."},"finish_reason":"stop"}],"usage":{"prompt_tokens":16,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":3}}}`
			default:
				http.Error(w, "unexpected provider request", http.StatusInternalServerError)
				return
			}
			if _, err := fmt.Fprint(w, response); err != nil {
				t.Error(err)
			}
		}))
		defer server.Close()
		root, home := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte("test:\n\t@true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for key, value := range map[string]string{
			"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, ".config"), "XDG_CACHE_HOME": filepath.Join(home, ".cache"),
			"GO_CLI_PROVIDER_NAME": "openai", "GO_CLI_PROVIDER_API_KEY": "test", "GO_CLI_PROVIDER_BASE_URL": server.URL + "/v1", "GO_CLI_PROVIDER_MODEL": "gpt-4o-mini", "GO_CLI_MODEL_NAME": "gpt-4o-mini",
			"GO_CLI_APPROVAL_MODE": "auto", "GO_CLI_MEMORY_ENABLED": "false", "GO_CLI_TRACING_ENABLED": "false", "GO_CLI_NO_ONBOARDING": "1",
		} {
			t.Setenv(key, value)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		var raw, diagnostic strings.Builder
		observed, err := runPrompt(ctx, snapshot, root, baselinePolicy, "Run the test suite.", nil, &raw, &diagnostic)
		if err != nil || requests.Load() != 2 || !observed.Completed || observed.Verification != "passed" || observed.Uncached == nil || *observed.Uncached != 23 {
			t.Fatalf("real prompt evidence: %+v: %v\n%s\n%s", observed, err, raw.String(), diagnostic.String())
		}
	})
}
