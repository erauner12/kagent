package agent

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

func TestInvalidWorkspaceToolSetting(t *testing.T) {
	// Given an invalid opt-out, when the workload starts, assert that it
	// rejects the setting instead of silently enabling file access.
	t.Setenv("KAGENT_ADK_DISABLE_WORKSPACE_TOOLS", "invalid")
	config := modeConfig("http://127.0.0.1:1", configv1.ADKAgentMode_ADK_AGENT_MODE_AS_TOOL)
	_, err := CreateGoogleADKAgent(t.Context(), config, "parent", nil)
	require.ErrorContains(t, err, "KAGENT_ADK_DISABLE_WORKSPACE_TOOLS")
}

func TestDisabledWorkspaceTools(t *testing.T) {
	// Given a workload without workspace tools, when its parent delegates an
	// identity check, assert that the child can still invoke MCP.
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("KAGENT_ADK_DISABLE_WORKSPACE_TOOLS", "true")
	endpoint, received := startIdentityMCP(t)
	config := modeConfig(startMock(t, "testdata/mock_subagent_identity.json")+"/v1", configv1.ADKAgentMode_ADK_AGENT_MODE_AS_TOOL)
	config.Agent.SkillsDirectory = installedSkill(t)
	config.Agent.SubAgents[0].HttpTools = []*configv1.ADKHTTPMCPServerConfig{{Params: &configv1.ADKHTTPConnectionParams{Url: endpoint}}}
	root, err := CreateGoogleADKAgent(t.Context(), config, "parent", nil)
	require.NoError(t, err)
	var mu sync.Mutex
	tools := map[string][]string{}
	observer, err := plugin.New(plugin.Config{
		Name: "observe-tools",
		BeforeModelCallback: func(ctx adkagent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			tools[ctx.AgentName()] = slices.Collect(maps.Keys(req.Tools))
			return nil, nil
		},
	})
	require.NoError(t, err)
	runParent(t, t.Context(), root, "delegate identity check", observer)
	require.Len(t, received, 1)
	require.ElementsMatch(t, []string{"ask_user", "reviewer", "load_skill", "load_skill_resource", "list_skills"}, tools["parent"])
	require.ElementsMatch(t, []string{"identity"}, tools["reviewer"])
}

func installedSkill(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "demo"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "demo", "SKILL.md"), []byte("---\nname: demo\ndescription: Demo skill.\n---\nRead files.\n"), 0644))
	return dir
}

// Exercise the runtime configuration through agent construction and the runner,
// inspecting the tools actually advertised to the model for each agent.
func TestBuiltinToolsIndependentOfSkills(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "test-key")
	for _, skillsMode := range []string{"none", "empty", "installed"} {
		for _, disableBash := range []bool{false, true} {
			for _, disableFileSearch := range []bool{false, true} {
				t.Run(fmt.Sprintf("skills=%s/disable_bash=%t/disable_file_search=%t", skillsMode, disableBash, disableFileSearch), func(t *testing.T) {
					requests := make(chan []string, 2)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						var request struct {
							Tools []struct {
								Function struct {
									Name string `json:"name"`
								} `json:"function"`
							} `json:"tools"`
						}
						if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
							t.Errorf("decode model request: %v", err)
							http.Error(w, "invalid request", http.StatusBadRequest)
							return
						}
						var names []string
						for _, tool := range request.Tools {
							names = append(names, tool.Function.Name)
						}
						requests <- names
						w.Header().Set("Content-Type", "application/json")
						_, err := w.Write([]byte(`{"id":"test","object":"chat.completion","model":"test","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`))
						if err != nil {
							t.Errorf("write model response: %v", err)
						}
					}))
					t.Cleanup(server.Close)

					var skillsDir string
					if skillsMode == "empty" {
						skillsDir = t.TempDir()
					}
					if skillsMode == "installed" {
						skillsDir = installedSkill(t)
					}

					model := &configv1.ADKModelConfig{Model: "gpt-4o", Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: server.URL}}}
					cfg := &configv1.ADKConfig{
						Runtime: &configv1.ADKRuntimeConfig{BuiltinTools: &configv1.BuiltinToolsConfig{DisableBash: disableBash, DisableFileSearch: disableFileSearch}},
						Agent: &configv1.ADKAgentConfig{Model: model, SkillsDirectory: skillsDir, Stream: new(false),
							SubAgents: []*configv1.ADKAgentConfig{{Name: "child", Model: model, SkillsDirectory: skillsDir, Stream: new(false)}},
						},
					}
					if !disableBash && !disableFileSearch {
						cfg.Runtime = nil // Exercise absent tool configuration defaults.
					}
					root, err := CreateGoogleADKAgent(t.Context(), cfg, "root", nil)
					require.NoError(t, err)
					for _, agent := range []adkagent.Agent{root, root.SubAgents()[0]} {
						t.Run(agent.Name(), func(t *testing.T) {
							sessions := adksession.InMemoryService()
							r, err := runner.New(runner.Config{AppName: "test", Agent: agent, SessionService: sessions})
							require.NoError(t, err)
							sess, err := sessions.Create(t.Context(), &adksession.CreateRequest{AppName: "test", UserID: "user"})
							require.NoError(t, err)
							for _, err := range r.Run(t.Context(), "user", sess.Session.ID(), genai.NewContentFromText("List your tools.", genai.RoleUser), adkagent.RunConfig{}) {
								require.NoError(t, err)
							}
							select {
							case names := <-requests:
								for _, name := range []string{"read_file", "write_file", "edit_file"} {
									require.Contains(t, names, name)
								}
								for _, name := range []string{"load_skill", "load_skill_resource", "list_skills"} {
									require.Equal(t, skillsMode == "installed", slices.Contains(names, name), name)
								}
								require.Equal(t, !disableBash, slices.Contains(names, "bash"))
								for _, name := range []string{"list_files", "grep_file"} {
									require.Equal(t, !disableFileSearch, slices.Contains(names, name), name)
								}
							case <-time.After(time.Second):
								t.Fatal("model received no request")
							}
						})
					}
				})
			}
		}
	}
}
