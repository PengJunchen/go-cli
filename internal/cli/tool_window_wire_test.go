package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCLIToolWindowReusesProviderPrefixAcrossResumes(t *testing.T) {
	for _, mode := range []struct {
		name    string
		dynamic bool
		limit   int
	}{{"default", false, 30}, {"edge", true, 12}} {
		t.Run(mode.name, func(t *testing.T) {
			configureDurableCLISessionTest(t)
			t.Chdir(t.TempDir())
			const response = `{"choices":[{"message":{"role":"assistant","content":"Consider git_diff and task_list."}}]}`
			server, script := newDurablePromptServer(t, response, response, response, response, response)
			defer server.Close()
			store := filepath.Join(t.TempDir(), "store")
			var physicalID string
			for _, input := range []string{
				"Inspect the previous commit using git_revert syntax without applying it.",
				"Please read on and continue.",
				"继续，先把它处理完。",
				"List goals and their progress percentage, title and current status.",
				"Please finish that.",
			} {
				cfg := durablePromptConfig(t, server.URL, store)
				cfg.Runtime.Dynamic = mode.dynamic
				cfg.Provider.Name = "openai"
				cfg.Provider.Model = "fixture-model"
				out := &bytes.Buffer{}
				args := []string{"-approve=auto"}
				if physicalID != "" {
					args = append(args, "--resume-session", physicalID)
				}
				require.NoError(t, newPromptCmd(out).Run(t.Context(), cfg, append(args, input)))
				if physicalID == "" {
					physicalID = physicalSessionIDFromOutput(t, out.String())
				}
			}

			bodies := script.requestBodies()
			require.Len(t, bodies, 5)
			type capture struct {
				Messages []struct {
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
				Tools json.RawMessage `json:"tools"`
			}
			var requests [5]capture
			for index, body := range bodies {
				request := &requests[index]
				require.NoError(t, json.Unmarshal([]byte(body), request))
				require.Equal(t, "system", request.Messages[0].Role)
				var definitions []json.RawMessage
				require.NoError(t, json.Unmarshal(request.Tools, &definitions))
				require.Len(t, definitions, mode.limit)
				t.Logf("request=%d body_bytes=%d tools_bytes=%d system_bytes=%d", index, len(body), len(request.Tools), len(request.Messages[0].Content))
			}
			for _, pair := range [][2]int{{0, 1}, {0, 2}, {3, 4}} {
				initial, follow := requests[pair[0]], requests[pair[1]]
				require.Equal(t, initial.Tools, follow.Tools, "tool bytes changed for requests %v", pair)
				require.Equal(t, initial.Messages[0].Content, follow.Messages[0].Content, "system bytes changed for requests %v", pair)
			}
			require.Contains(t, string(requests[0].Tools), `"name":"git_revert"`)
			require.Contains(t, string(requests[3].Tools), `"name":"goal_list"`)
			require.NotEqual(t, requests[0].Tools, requests[3].Tools, "domain shift must get a new projection")
			var anchorTools, switchedTools []json.RawMessage
			require.NoError(t, json.Unmarshal(requests[0].Tools, &anchorTools))
			require.NoError(t, json.Unmarshal(requests[3].Tools, &switchedTools))
			require.Equal(t, anchorTools[:5], switchedTools[:5], "stock schema prefix is stable during the switch")
		})
	}
}

func TestCLIToolWindowRecognizesShortNaturalDomainShifts(t *testing.T) {
	for _, tc := range []struct{ query, tool string }{
		{"Please continue with this task", ""},
		{"Please continue with the same goal.", ""},
		{"Keep working on the current task.", ""},
		{"请继续完成当前任务", ""},
		{"List goals", "goal_list"},
		{"List tasks", "task_list"},
		{"Please list this task", "task_list"},
		{"Show differences", "git_diff"},
		{"Which goals are open?", "goal_list"},
		{"List all open objectives", "goal_list"},
		{"Show the changes", "git_diff"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			configureDurableCLISessionTest(t)
			t.Chdir(t.TempDir())
			const response = `{"choices":[{"message":{"role":"assistant","content":"ack"}}]}`
			server, script := newDurablePromptServer(t, response, response, response)
			defer server.Close()
			cfg := durablePromptConfig(t, server.URL, filepath.Join(t.TempDir(), "store"))
			cfg.Runtime.Dynamic = true
			cfg.Provider.Name = "openai"
			cfg.Provider.Model = "fixture-model"
			out := &bytes.Buffer{}
			require.NoError(t, newPromptCmd(out).Run(t.Context(), cfg, []string{"-approve=auto", "Use git_branch and git_pr_create."}))
			physicalID := physicalSessionIDFromOutput(t, out.String())
			for _, query := range []string{tc.query, "Continue."} {
				require.NoError(t, newPromptCmd(&bytes.Buffer{}).Run(t.Context(), cfg, []string{"-approve=auto", "--resume-session", physicalID, query}))
			}
			bodies := script.requestBodies()
			require.Len(t, bodies, 3)
			var requests [3]struct {
				Messages []struct {
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
				Tools json.RawMessage `json:"tools"`
			}
			for index, body := range bodies {
				require.NoError(t, json.Unmarshal([]byte(body), &requests[index]))
			}
			if tc.tool == "" {
				require.Equal(t, requests[0].Tools, requests[1].Tools, "weak continuation should preserve the anchor tools")
				require.Equal(t, requests[0].Messages[0].Content, requests[1].Messages[0].Content)
			} else {
				name := `"name":"` + tc.tool + `"`
				require.NotContains(t, string(requests[0].Tools), name)
				require.Contains(t, string(requests[1].Tools), name)
			}
			require.Equal(t, requests[1].Tools, requests[2].Tools)
			require.Equal(t, requests[1].Messages[0].Content, requests[2].Messages[0].Content)
		})
	}
}
