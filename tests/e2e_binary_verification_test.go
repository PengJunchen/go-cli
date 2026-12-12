//go:build darwin || linux

package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/core"
)

func TestRealBinaryVerificationDoesNotPublishRejectedStreamingReplies(t *testing.T) {
	binary := buildCLIForBinaryE2E(t)
	for _, mode := range []string{"json", "stream", "text"} {
		t.Run(mode, func(t *testing.T) {
			const rejected = "Premature final success."
			const mixed = "Premature success before rerun."
			const final = "Verification passed after the repair."
			bash := func(id, command, text string) binaryCompletion {
				return binaryCompletion{Text: text, Tool: &binaryToolCall{ID: id, Name: "bash", Args: map[string]any{"command": command}}}
			}
			steps := []binaryCompletion{
				bash("check-fails", "make test", ""),
				{Text: rejected},
				bash("fix", "touch repaired", mixed),
				bash("check-passes", "make test", ""),
				{Text: final},
			}
			var mu sync.Mutex
			var n, streams int
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Messages json.RawMessage `json:"messages"`
					Stream   bool            `json:"stream"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					http.Error(w, "bad model fixture request", http.StatusBadRequest)
					return
				}
				step := binaryCompletion{Text: "[]"}
				index := 0
				if !strings.Contains(string(req.Messages), "Analyze the following conversation") {
					mu.Lock()
					index = n
					n++
					if req.Stream {
						streams++
					}
					mu.Unlock()
					if index >= len(steps) {
						http.Error(w, "model fixture exhausted", http.StatusInternalServerError)
						return
					}
					step = steps[index]
					assert.False(t, strings.Contains(string(req.Messages), rejected), "request contains the rejected final")
					assert.False(t, strings.Contains(string(req.Messages), mixed), "request contains the withheld tool-call text")
				}
				writeBinaryVerificationCompletion(t, w, step, req.Stream, index+20)
			}))
			t.Cleanup(peer.Close)
			fixture := newBinaryFixture(t, peer.URL, filepath.Join(t.TempDir(), "sessions"))
			require.NoError(t, os.WriteFile(filepath.Join(fixture.workdir, "Makefile"), []byte("test:\n\t@test -f repaired || (echo CHECK_FAILED >&2; exit 1)\n"), 0o600))
			result := runBinaryPrompt(t, binary, fixture, "--approve", "auto", "--no-sandbox", "--output", mode, "Repair and verify the fixture.")
			successfulBinaryRun(t, result)
			mu.Lock()
			calls, streamCalls := n, streams
			mu.Unlock()
			require.Equal(t, len(steps), calls)
			assert.Positive(t, streamCalls)
			assert.NotContains(t, result.stdout, rejected)
			assert.NotContains(t, result.stdout, mixed)
			assert.Contains(t, result.stdout, "CHECK_FAILED")
			if mode == "json" {
				var finalCount, rejectedCount int
				for _, line := range strings.Split(strings.TrimSpace(result.stdout), "\n") {
					var event core.AgentEvent
					require.NoError(t, json.Unmarshal([]byte(line), &event))
					if event.Kind == "message" && !event.Incremental && event.Content == final {
						finalCount++
						assert.Equal(t, core.VerificationPassed, event.VerificationStatus)
					}
					if event.Kind == core.EventKindVerificationRejected {
						rejectedCount++
						assert.Empty(t, event.Content)
						require.NotNil(t, event.Usage)
						assert.Equal(t, 21, event.Usage.InputTokens)
					}
				}
				assert.Equal(t, 1, finalCount)
				assert.Equal(t, 1, rejectedCount)
			} else {
				assert.Equal(t, 1, strings.Count(result.stdout, final))
			}
		})
	}
}

func writeBinaryVerificationCompletion(t *testing.T, w http.ResponseWriter, step binaryCompletion, stream bool, tokens int) {
	t.Helper()
	encoded, err := binaryCompletionJSON(step)
	if err != nil {
		t.Error(err)
		return
	}
	var payload struct {
		Choices []struct {
			Message      map[string]any `json:"message"`
			FinishReason string         `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Error(err)
		return
	}
	choice := payload.Choices[0]
	choice.Message["content"] = step.Text
	usage := map[string]any{"prompt_tokens": tokens, "completion_tokens": 2, "total_tokens": tokens + 2, "prompt_tokens_details": map[string]any{"cached_tokens": 0}}
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"index": 0, "message": choice.Message, "finish_reason": choice.FinishReason}}, "usage": usage})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	if calls, ok := choice.Message["tool_calls"].([]any); ok {
		calls[0].(map[string]any)["index"] = 0
	}
	if len(step.Text) > 1 {
		midpoint := len(step.Text) / 2
		first, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": step.Text[:midpoint]}}}})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", first)
		choice.Message["content"] = step.Text[midpoint:]
	}
	first, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": choice.Message}}})
	last, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": choice.FinishReason}}})
	usageEvent, _ := json.Marshal(map[string]any{"choices": []any{}, "usage": usage})
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: %s\n\ndata: [DONE]\n\n", first, last, usageEvent)
}
