package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/config"
	"github.com/pengjunchen/go-cli/internal/session"
)

func TestIncrementalFileContextDurableCLI(t *testing.T) {
	configureDurableCLISessionTest(t)
	root := t.TempDir()
	t.Chdir(root)
	var source strings.Builder
	for line := 0; line < 220; line++ {
		fmt.Fprintf(&source, "var property%d = %d // deterministic repeated source payload\n", line, line*29)
	}
	path := filepath.Join(root, "fixture.go")
	require.NoError(t, os.WriteFile(path, []byte(source.String()), 0o600))
	responses := make([]string, 0, 6)
	for i := 1; i <= 5; i++ {
		response := durableApprovalToolResponse(t, fmt.Sprintf("read-%d", i), "read", map[string]any{"path": "fixture.go"})
		responses = append(responses, strings.Replace(response, `"role":"assistant"`, fmt.Sprintf(`"role":"assistant","content":"Review pass %d"`, i), 1))
	}
	responses = append(responses, `{"choices":[{"message":{"role":"assistant","content":"finished"},"finish_reason":"stop"}]}`)
	var sizes [2]int
	for i, enabled := range []bool{false, true} {
		server, script := newDurablePromptServer(t, responses...)
		t.Cleanup(server.Close)
		store := filepath.Join(root, fmt.Sprintf("session-%t", enabled))
		cfg := durablePromptConfig(t, server.URL, store)
		cfg.Git.WorkDir = root
		cfg.Compaction.MaxTokens = 128000
		cfg.Production.LoopDetector.SameToolCallThreshold = 20
		if enabled {
			var overlay config.Config
			require.NoError(t, config.UnmarshalConfig([]byte("runtime:\n  incremental_file_context: true\n"), config.ConfigFormatYAML, &overlay))
			cfg.Runtime = overlay.Runtime
		}
		var out bytes.Buffer
		require.NoError(t, newPromptCmd(&out).Run(t.Context(), cfg, []string{"--approve", "auto", "inspect fixture.go"}))
		bodies := script.requestBodies()
		require.Len(t, bodies, 6)
		for _, body := range bodies {
			sizes[i] += len(body)
		}
		require.Equal(t, source.String(), fileContextWireReceipt(t, bodies[5], "read-1"))
		if enabled {
			require.Contains(t, fileContextWireReceipt(t, bodies[5], "read-5"), "unchanged")
		} else {
			require.Equal(t, source.String(), fileContextWireReceipt(t, bodies[5], "read-5"))
		}
		published, err := session.InspectPhysicalSession(t.Context(), store, physicalSessionIDFromOutput(t, out.String()))
		require.NoError(t, err)
		var found bool
		for _, message := range published.PublishedView.Messages {
			if message.ToolCallID == "read-5" {
				require.Equal(t, source.String(), message.Content, "durable read receipt remains canonical")
				found = true
			}
		}
		require.True(t, found)
	}
	t.Logf("six model requests: %d legacy bytes, %d incremental bytes, %.1f%% reduction", sizes[0], sizes[1], 100*float64(sizes[0]-sizes[1])/float64(sizes[0]))
	require.LessOrEqual(t, sizes[1]*100, sizes[0]*60)
}

func TestIncrementalFileContextRejectsStaleEditAndRecovers(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprintf("durable=%t", durable), func(t *testing.T) {
			configureDurableCLISessionTest(t)
			root := t.TempDir()
			t.Chdir(root)
			path := filepath.Join(root, "fixture.go")
			const common = "// identical source context that the model does not need to read again\n"
			original := "package fixture\n// edit me\n// flag A\n" + strings.Repeat(common, 12)
			externalB := strings.Replace(original, "flag A", "flag B", 1)
			externalC := strings.Replace(original, "flag A", "flag C", 1)
			stamp := time.Unix(1720000000, 0)
			write := func(content string) error {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					return err
				}
				return os.Chtimes(path, stamp, stamp)
			}
			require.NoError(t, write(original))
			call := func(id, name string, args map[string]any) string {
				response := durableApprovalToolResponse(t, id, name, args)
				return strings.Replace(response, `"role":"assistant"`, fmt.Sprintf(`"role":"assistant","content":%q`, id), 1)
			}
			read := func(id string, args map[string]any) string {
				args["path"] = "fixture.go"
				return call(id, "read", args)
			}
			edit := func(id, old, replacement string) string {
				return call(id, "edit", map[string]any{"file_path": "fixture.go", "old_string": old, "new_string": replacement})
			}
			server, script := newDurablePromptServer(t,
				read("seed", map[string]any{}),
				edit("stale-edit", "// edit me", "// incorrect"),
				read("recover", map[string]any{}),
				read("changes", map[string]any{}),
				read("explicit-full", map[string]any{"full": true}),
				read("window", map[string]any{"offset": 3, "limit": 1}),
				edit("own-edit-1", "// edit me", "// edited once"),
				edit("own-edit-2", "// edited once", "// edited twice"),
				call("own-append", "write", map[string]any{"path": "fixture.go", "append": true, "content": "// appended\n"}),
				edit("own-edit-3", "// appended", "// edited append"),
				`{"choices":[{"message":{"role":"assistant","content":"finished"},"finish_reason":"stop"}]}`)
			t.Cleanup(server.Close)
			wire := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var err error
				switch len(script.requestBodies()) {
				case 1:
					err = write(externalB)
				case 3:
					err = write(externalC)
				}
				if err != nil {
					t.Errorf("fixture change: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				server.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(wire.Close)
			cfg := newPromptConfig(t, wire.URL)
			if durable {
				cfg.Session.StorePath = filepath.Join(root, "store")
			} else {
				cfg.Session.StorePath = ""
			}
			cfg.Git.WorkDir = root
			cfg.Compaction.MaxTokens = 128000
			var overlay config.Config
			require.NoError(t, config.UnmarshalConfig([]byte("runtime:\n  incremental_file_context: true\n  history_result_projection: true\n"), config.ConfigFormatYAML, &overlay))
			cfg.Runtime = overlay.Runtime
			require.NoError(t, newPromptCmd(&bytes.Buffer{}).Run(t.Context(), cfg, []string{"--approve", "auto", "inspect and edit fixture.go"}))
			bodies := script.requestBodies()
			require.Len(t, bodies, 11)
			last := bodies[len(bodies)-1]
			require.Contains(t, fileContextWireReceipt(t, last, "stale-edit"), "last observed version; read the current file")
			require.Equal(t, externalB, fileContextWireReceipt(t, last, "recover"))
			diff := fileContextWireReceipt(t, last, "changes")
			require.Contains(t, diff, "@@ -3,1 +3,1 @@\n-// flag B\n+// flag C\n")
			require.NotContains(t, diff, common)
			require.Equal(t, externalC, fileContextWireReceipt(t, last, "explicit-full"))
			require.Contains(t, fileContextWireReceipt(t, last, "window"), "lines=3-3/15")
			for _, id := range []string{"own-edit-1", "own-edit-2", "own-edit-3"} {
				require.Contains(t, fileContextWireReceipt(t, last, id), "replaced")
			}
			actual, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, strings.Replace(externalC, "// edit me", "// edited twice", 1)+"// edited append\n", string(actual))
		})
	}
}

func TestIncrementalFileContextManagedChildAndResume(t *testing.T) {
	configureDurableCLISessionTest(t)
	root := t.TempDir()
	t.Chdir(root)
	text := strings.Repeat("source from the current workspace\n", 70)
	require.NoError(t, os.WriteFile(filepath.Join(root, "fixture.go"), []byte(text), 0o600))
	read := func(id string) string {
		response := durableApprovalToolResponse(t, id, "read", map[string]any{"path": "fixture.go"})
		return strings.Replace(response, `"role":"assistant"`, fmt.Sprintf(`"role":"assistant","content":%q`, id), 1)
	}
	server, script := newDurablePromptServer(t,
		read("parent-first"),
		durableApprovalToolResponse(t, "delegate", "dispatch_subagent", map[string]any{"prompt": "read fixture.go twice", "tools": []string{"read"}, "max_turns": 3}),
		read("child-first"), read("child-second"),
		`{"choices":[{"message":{"role":"assistant","content":"child finished"},"finish_reason":"stop"}]}`,
		read("parent-second"),
		`{"choices":[{"message":{"role":"assistant","content":"parent finished"},"finish_reason":"stop"}]}`,
		read("resumed-first"),
		`{"choices":[{"message":{"role":"assistant","content":"resume finished"},"finish_reason":"stop"}]}`,
	)
	t.Cleanup(server.Close)
	store := filepath.Join(root, "store")
	cfg := durablePromptConfig(t, server.URL, store)
	cfg.Git.WorkDir = root
	cfg.Compaction.MaxTokens = 128000
	enabled := true
	cfg.Runtime.IncrementalFileContext = &enabled
	var out bytes.Buffer
	require.NoError(t, newPromptCmd(&out).Run(t.Context(), cfg, []string{"--approve", "auto", "delegate file inspection"}))
	sid := physicalSessionIDFromOutput(t, out.String())
	bodies := script.requestBodies()
	require.Len(t, bodies, 7)
	require.Equal(t, text, fileContextWireReceipt(t, bodies[3], "child-first"))
	require.Contains(t, fileContextWireReceipt(t, bodies[4], "child-second"), `unchanged from receipt "child-first"`)
	require.Contains(t, fileContextWireReceipt(t, bodies[6], "parent-second"), `unchanged from receipt "parent-first"`)
	require.NoError(t, newPromptCmd(&bytes.Buffer{}).Run(t.Context(), cfg, []string{"--approve", "auto", "--resume-session", sid, "read the file in this new run"}))
	bodies = script.requestBodies()
	require.Len(t, bodies, 9)
	require.Equal(t, text, fileContextWireReceipt(t, bodies[8], "resumed-first"))
}

func fileContextWireReceipt(t *testing.T, body, id string) string {
	t.Helper()
	var request struct {
		Messages []struct {
			Content string `json:"content"`
			ID      string `json:"tool_call_id"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &request))
	for _, message := range request.Messages {
		if message.ID == id {
			return message.Content
		}
	}
	t.Fatalf("no tool receipt for %s", id)
	return ""
}

func TestIncrementalFileContextAndHistoryProjectionStayComposedAcrossContinuation(t *testing.T) {
	configureDurableCLISessionTest(t)
	root := t.TempDir()
	t.Chdir(root)
	text := strings.Repeat("source line preserved through a continuation\n", 100)
	require.NoError(t, os.WriteFile(filepath.Join(root, "fixture.go"), []byte(text), 0o600))
	server, script := newDurablePromptServer(t,
		durableApprovalToolResponse(t, "first", "read", map[string]any{"path": "fixture.go"}),
		durableApprovalToolResponse(t, "second", "read", map[string]any{"path": "fixture.go"}),
		`{"choices":[{"message":{"role":"assistant","content":"partial"},"finish_reason":"length"}]}`,
		`{"choices":[{"message":{"role":"assistant","content":" completed"},"finish_reason":"stop"}]}`,
	)
	t.Cleanup(server.Close)
	cfg := durablePromptConfig(t, server.URL, filepath.Join(root, "sessions"))
	cfg.Git.WorkDir = root
	cfg.Compaction.MaxTokens = 128000
	cfg.Production.LoopDetector.SameToolCallThreshold = 20
	var overlay config.Config
	require.NoError(t, config.UnmarshalConfig([]byte("runtime:\n  incremental_file_context: true\n  history_result_projection: true\n"), config.ConfigFormatYAML, &overlay))
	cfg.Runtime = overlay.Runtime

	var out bytes.Buffer
	require.NoError(t, newPromptCmd(&out).Run(t.Context(), cfg, []string{"--approve", "auto", "inspect fixture.go"}))
	bodies := script.requestBodies()
	require.Len(t, bodies, 4)
	require.Contains(t, bodies[2], "\"history_result\"")
	require.Equal(t, text, fileContextWireReceipt(t, bodies[2], "first"))
	notice := fileContextWireReceipt(t, bodies[2], "second")
	require.Contains(t, notice, "unchanged from receipt \"first\"")
	require.Equal(t, text, fileContextWireReceipt(t, bodies[3], "first"))
	require.Equal(t, notice, fileContextWireReceipt(t, bodies[3], "second"))
}

func TestIncrementalFileContextTracksParallelEditsToSameFile(t *testing.T) {
	configureDurableCLISessionTest(t)
	root := t.TempDir()
	t.Chdir(root)
	const original = "package fixture\n// first before\n// second before\n// final before\n"
	path := filepath.Join(root, "fixture.go")
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

	makeEdit := func(id, oldText, newText string) map[string]any {
		arguments, err := json.Marshal(map[string]any{"file_path": path, "old_string": oldText, "new_string": newText})
		require.NoError(t, err)
		return map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "edit", "arguments": string(arguments)}}
	}
	parallel, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{
		"role": "assistant", "tool_calls": []any{makeEdit("edit-one", "first before", "first after"), makeEdit("edit-two", "second before", "second after")},
	}}}})
	require.NoError(t, err)
	server, script := newDurablePromptServer(t,
		durableApprovalToolResponse(t, "seed", "read", map[string]any{"path": path}),
		string(parallel),
		durableApprovalToolResponse(t, "edit-last", "edit", map[string]any{"file_path": path, "old_string": "final before", "new_string": "final after"}),
		`{"choices":[{"message":{"role":"assistant","content":"finished"},"finish_reason":"stop"}]}`,
	)
	t.Cleanup(server.Close)
	cfg := durablePromptConfig(t, server.URL, filepath.Join(root, "sessions"))
	cfg.Git.WorkDir = root
	cfg.Compaction.MaxTokens = 128000
	var overlay config.Config
	require.NoError(t, config.UnmarshalConfig([]byte("runtime:\n  incremental_file_context: true\n  history_result_projection: true\ntools:\n  parallel: true\n"), config.ConfigFormatYAML, &overlay))
	cfg.Runtime = overlay.Runtime
	cfg.Tools.Parallel = overlay.Tools.Parallel

	require.NoError(t, newPromptCmd(&bytes.Buffer{}).Run(t.Context(), cfg, []string{"--approve", "auto", "edit fixture.go"}))
	bodies := script.requestBodies()
	require.Len(t, bodies, 4)
	for _, id := range []string{"edit-one", "edit-two", "edit-last"} {
		require.Contains(t, fileContextWireReceipt(t, bodies[3], id), "replaced")
	}
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, strings.ReplaceAll(original, "before", "after"), string(content))
}
