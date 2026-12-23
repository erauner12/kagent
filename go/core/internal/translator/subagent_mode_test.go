package translator_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"istio.io/istio/pkg/kube/krt"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	runtimeconfig "github.com/kagent-dev/kagent/go/adk/pkg/config"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/api/v1alpha3"
	"github.com/kagent-dev/kagent/go/core/internal/translator"
	byotranslator "github.com/kagent-dev/kagent/go/core/internal/translator/byo"
	kagenttranslator "github.com/kagent-dev/kagent/go/core/internal/translator/kagent"
)

func TestCompileAgentDeliversSubAgentMode(t *testing.T) {
	for _, kind := range []string{"kagent", "byo"} {
		t.Run("Given a "+kind+" Harness, when a subagent binding selects AsTool, assert that only that subagent runs in its own session", func(t *testing.T) {
			session, config := compileMode(t, modeHarness(kind), v1alpha3.SubAgentModeAsTool)

			require.Len(t, config.Agent.SubAgents, 2)
			require.Equal(t, configv1.ADKAgentMode_ADK_AGENT_MODE_AS_TOOL, config.Agent.SubAgents[0].Mode)
			require.Equal(t, configv1.ADKAgentMode_ADK_AGENT_MODE_UNSPECIFIED, config.Agent.SubAgents[1].Mode, "a binding that does not ask stays shared")
			require.Equal(t, configv1.ADKAgentMode_ADK_AGENT_MODE_UNSPECIFIED, config.Agent.Mode, "the root has no parent to isolate from")

			omitted, _ := compileMode(t, modeHarness(kind), "")
			require.NotEqual(t, digest(t, omitted), digest(t, session), "mode changes how the runtime behaves, so it prepares a new revision")
		})

		t.Run("Given a "+kind+" Harness, when a subagent binding states Handoff, assert that the revision matches the omitted mode", func(t *testing.T) {
			omitted, omittedConfig := compileMode(t, modeHarness(kind), "")
			shared, _ := compileMode(t, modeHarness(kind), v1alpha3.SubAgentModeHandoff)

			require.Equal(t, configv1.ADKAgentMode_ADK_AGENT_MODE_UNSPECIFIED, omittedConfig.Agent.SubAgents[0].Mode)
			require.Equal(t, digest(t, omitted), digest(t, shared), "Handoff is the default and stays unset")
		})
	}
}

func TestNativeSubAgentMode(t *testing.T) {
	for _, kind := range []string{"codex", "claude"} {
		t.Run("Given a "+kind+" Harness, when a prompt-only reviewer selects AsTool, assert that native delegation is preserved", func(t *testing.T) {
			harness := modeHarness(kind)
			model := modelConfig()
			model.Spec.APIKeySecret, model.Spec.APIKeySecretKey = "model-auth", "api-key"
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "model-auth"}, Data: map[string][]byte{"api-key": []byte("test")}}
			if kind == "claude" {
				model.Spec.Provider, model.Spec.Model = v1alpha3.ModelProviderAnthropic, "claude-sonnet-4-5"
			} else {
				model.Spec.OpenAI = &v1alpha3.OpenAIConfig{APIFormat: new(v1alpha3.OpenAIAPIFormatResponses)}
			}
			compile := func(mode v1alpha3.SubAgentMode) *translator.CompileResult {
				t.Helper()
				root, reviewer, drafter := modeTemplates(mode, false)
				reviewer.Spec.Tools = nil
				result, err := compiler(t, model, secret, reviewer, drafter, harness).CompileAgent(t.Context(), inlineAgent(harness, root))
				require.NoError(t, err)
				return result
			}

			omitted := compile("")
			require.JSONEq(t, string(omitted.ConfigJSON), string(compile(v1alpha3.SubAgentModeHandoff).ConfigJSON))
			called := compile(v1alpha3.SubAgentModeAsTool)
			require.JSONEq(t, string(omitted.ConfigJSON), string(called.ConfigJSON))
			require.Contains(t, string(called.ConfigJSON), "reviewer")
		})

		for _, resource := range []string{"MCP", "subagent", "skill", "plugin"} {
			t.Run("Given a "+kind+" Harness, when an AsTool reviewer declares a "+resource+", assert that compilation is rejected", func(t *testing.T) {
				harness := modeHarness(kind)
				root, reviewer, drafter := modeTemplates(v1alpha3.SubAgentModeAsTool, false)
				servers := remoteMCPServer("search", "https://search.example.com/mcp")
				want := "requires a prompt-only template"
				switch resource {
				case "subagent":
					want = "consecutive Shared"
					reviewer.Spec.Tools = root.Spec.Tools[1:]
					root.Spec.Tools = root.Spec.Tools[:1]
				case "skill":
					reviewer.Spec.Tools = nil
					reviewer.Spec.Skills = []v1alpha3.AgentTemplateSkill{{Name: "skill"}}
				case "plugin":
					reviewer.Spec.Tools = nil
					reviewer.Spec.Plugins = []v1alpha3.PluginBundle{{Skills: []string{"skill"}}}
				}

				_, err := compiler(t, modelConfig(), reviewer, drafter, harness, servers).CompileAgent(t.Context(), inlineAgent(harness, root))

				var validation *translator.ValidationError
				require.ErrorAs(t, err, &validation)
				require.ErrorContains(t, err, want)
			})
		}
	}
}

func TestCompileAgentRejectsAsToolSubAgent(t *testing.T) {
	servers := remoteMCPServer("search", "https://search.example.com/mcp")
	scenarios := []struct {
		name            string
		mode            v1alpha3.SubAgentMode
		requireApproval bool
		wantErr         string
	}{
		{
			name: "Given a kagent Harness, when an AsTool subagent binds an MCP server that requires approval, assert that compilation is rejected",
			mode: v1alpha3.SubAgentModeAsTool, requireApproval: true,
			wantErr: `subagent "reviewer" uses AsTool mode and cannot pause for human approval, but its binding to RemoteMCPServer "search" requires it`,
		},
		{
			name: "Given a kagent Harness, when a Handoff subagent binds an MCP server that requires approval, assert that compilation succeeds",
			mode: v1alpha3.SubAgentModeHandoff, requireApproval: true,
		},
		{
			name: "Given a kagent Harness, when an AsTool subagent binds an MCP server without approval, assert that compilation succeeds",
			mode: v1alpha3.SubAgentModeAsTool,
		},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			harness := modeHarness("kagent")
			root, reviewer, drafter := modeTemplates(scenario.mode, scenario.requireApproval)

			_, err := compiler(t, modelConfig(), reviewer, drafter, harness, servers).CompileAgent(t.Context(), inlineAgent(harness, root))

			if scenario.wantErr == "" {
				require.NoError(t, err)
				return
			}
			var validation *translator.ValidationError
			require.ErrorAs(t, err, &validation)
			require.ErrorContains(t, err, scenario.wantErr)
		})
	}
}

func TestAsToolSubAgentConflictsWithParentMCPTool(t *testing.T) {
	harness := modeHarness("kagent")
	root, reviewer, drafter := modeTemplates(v1alpha3.SubAgentModeAsTool, false)
	root.Spec.Tools = append(root.Spec.Tools, v1alpha3.ToolBinding{MCP: &v1alpha3.MCPToolBinding{
		Server: v1alpha3.MCPServerReference{Name: "search"}, Tools: []string{"reviewer"},
	}})
	server := remoteMCPServer("search", "https://search.example.com/mcp")

	_, err := compiler(t, modelConfig(), reviewer, drafter, harness, server).CompileAgent(t.Context(), inlineAgent(harness, root))

	var validation *translator.ValidationError
	require.ErrorAs(t, err, &validation)
	require.ErrorContains(t, err, `subagent "reviewer" conflicts with tool "reviewer" selected from MCP server "search" on the parent`)
}

func TestCompileAgentAsToolSubAgentWithTokenPropagation(t *testing.T) {
	servers := remoteMCPServer("search", "https://search.example.com/mcp")
	harness := modeHarness("kagent")

	t.Run("Given STS token exchange, when a subagent binding selects AsTool, assert that compilation is rejected", func(t *testing.T) {
		root, reviewer, drafter := modeTemplates(v1alpha3.SubAgentModeAsTool, false)
		settings := testRuntimeDefaults()
		settings.TokenPropagation = &configv1.TokenPropagationConfig{Enabled: true, StsWellKnownUri: new("https://sts.example.com/.well-known/oauth-authorization-server")}

		_, err := compilerWithSettings(t, settings, modelConfig(), reviewer, drafter, harness, servers).CompileAgent(t.Context(), inlineAgent(harness, root))

		var validation *translator.ValidationError
		require.ErrorAs(t, err, &validation)
		require.ErrorContains(t, err, `subagent "reviewer" uses AsTool mode, which cannot be combined with in-process STS token exchange`)
	})

	t.Run("Given token propagation without exchange, when a subagent binding selects AsTool, assert that compilation succeeds", func(t *testing.T) {
		// The credential travels with the request, not with the session.
		root, reviewer, drafter := modeTemplates(v1alpha3.SubAgentModeAsTool, false)
		settings := testRuntimeDefaults()
		settings.TokenPropagation = &configv1.TokenPropagationConfig{Enabled: true}

		_, err := compilerWithSettings(t, settings, modelConfig(), reviewer, drafter, harness, servers).CompileAgent(t.Context(), inlineAgent(harness, root))

		require.NoError(t, err)
	})
}

func modeHarness(kind string) *v1alpha3.Harness {
	harness := &v1alpha3.Harness{
		ObjectMeta: metav1.ObjectMeta{Name: kind, Namespace: "test"},
		Spec: v1alpha3.HarnessSpec{
			Workload:  v1alpha3.HarnessWorkload{Image: new("example.com/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")},
			Substrate: v1alpha3.RuntimeSubstratePolicy{WorkerPoolRef: v1alpha3.WorkerPoolReference{Name: "default"}, SnapshotPolicy: v1alpha3.RuntimeSnapshotPolicy{Location: "snapshots"}},
		},
	}
	switch kind {
	case "kagent":
		harness.Spec.Kagent = &v1alpha3.KagentHarness{}
	case "byo":
		harness.Spec.BYO = &v1alpha3.BYOHarness{}
		harness.Spec.Workload.Command = []string{"/app"}
	case "codex":
		harness.Spec.Codex = &v1alpha3.CodexHarness{}
	case "claude":
		harness.Spec.Claude = &v1alpha3.ClaudeHarness{}
	}
	return harness
}

// modeTemplates returns a root with two subagent bindings: reviewer, whose
// mode the test sets, and a Handoff drafter. The reviewer's MCP binding can
// require approval.
func modeTemplates(mode v1alpha3.SubAgentMode, requireApproval bool) (root, reviewer, drafter *v1alpha3.AgentTemplate) {
	model := &v1alpha3.ModelConfigReference{Name: "default-model"}
	reviewer = &v1alpha3.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "reviewer", Namespace: "test"},
		Spec: v1alpha3.AgentTemplateSpec{ModelConfig: model, SystemPrompt: "review", Tools: []v1alpha3.ToolBinding{{MCP: &v1alpha3.MCPToolBinding{
			Server: v1alpha3.MCPServerReference{Name: "search"}, RequireApproval: requireApproval,
		}}}},
	}
	drafter = &v1alpha3.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "drafter", Namespace: "test"},
		Spec:       v1alpha3.AgentTemplateSpec{ModelConfig: model, SystemPrompt: "draft"},
	}
	root = &v1alpha3.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "coordinator", Namespace: "test"},
		Spec: v1alpha3.AgentTemplateSpec{ModelConfig: model, SystemPrompt: "coordinate", Tools: []v1alpha3.ToolBinding{
			{SubAgent: &v1alpha3.SubAgentToolBinding{Name: "reviewer", Description: "reviews", TemplateRef: &corev1.LocalObjectReference{Name: "reviewer"}, Mode: mode}},
			{SubAgent: &v1alpha3.SubAgentToolBinding{Name: "drafter", Description: "drafts", TemplateRef: &corev1.LocalObjectReference{Name: "drafter"}}},
		}},
	}
	return root, reviewer, drafter
}

func compileMode(t *testing.T, harness *v1alpha3.Harness, mode v1alpha3.SubAgentMode) (*translator.CompileResult, *configv1.ADKConfig) {
	t.Helper()
	root, reviewer, drafter := modeTemplates(mode, false)
	result, err := compiler(t, modelConfig(), reviewer, drafter, harness, remoteMCPServer("search", "https://search.example.com/mcp")).
		CompileAgent(t.Context(), inlineAgent(harness, root))
	require.NoError(t, err)
	var config configv1.ADKConfig
	require.NoError(t, runtimeconfig.Unmarshal(result.ConfigJSON, &config))
	return result, &config
}

func digest(t *testing.T, result *translator.CompileResult) translator.RevisionID {
	t.Helper()
	value, err := result.Digest()
	require.NoError(t, err)
	return value
}

// compilerWithSettings is compiler with the given runtime defaults.
func compilerWithSettings(t *testing.T, settings *configv1.RuntimeDefaultsConfig, objects ...any) *translator.Compiler {
	t.Helper()
	collections := mockCollections(t, append(objects, defaultWorkerPool())...)
	ctx := krt.TestingDummyContext{}
	return translator.NewCompiler(ctx, collections, map[translator.HarnessType]translator.HarnessCompiler{
		translator.HarnessTypeKagent: kagenttranslator.NewCompiler(ctx, collections, settings),
		translator.HarnessTypeBYO:    byotranslator.NewCompiler(ctx, collections, settings),
	}, testHarnessImages, settings)
}
