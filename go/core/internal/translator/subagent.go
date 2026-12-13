package translator

import (
	"slices"

	"github.com/kagent-dev/kagent/go/api/v1alpha3"
)

// validateSubAgentMode checks the binding before the harness compiles it.
// Shared CLI reviewers use native delegation with the parent's provider and
// credentials. Restrict AsTool to the prompt-only contract even if a harness
// later supports additional resources for other modes.
func validateSubAgentMode(runtime HarnessType, name string, mode v1alpha3.SubAgentMode, parent, child *AgentInput) error {
	if mode != v1alpha3.SubAgentModeAsTool {
		return nil
	}
	switch runtime {
	case HarnessTypeKagent, HarnessTypeBYO:
	case HarnessTypeClaude, HarnessTypeCodex:
		spec := child.Template.Spec
		if len(spec.Tools) != 0 || len(spec.Skills) != 0 || len(spec.Plugins) != 0 {
			return NewValidationError("subagent %q uses AsTool mode, which requires a prompt-only template on %q (no tools, skills or plugins)", name, runtime)
		}
	default:
		return NewValidationError("subagent %q uses AsTool mode, which Harness runtime %q does not support", name, runtime)
	}
	for _, tool := range parent.MCPTools {
		if slices.Contains(tool.Binding.Tools, name) {
			return NewValidationError("subagent %q conflicts with tool %q selected from MCP server %q on the parent", name, name, tool.Server.Name)
		}
	}
	for _, tool := range child.MCPTools {
		if tool.Binding.RequireApproval {
			return NewValidationError("subagent %q uses AsTool mode and cannot pause for human approval, but its binding to %s %q requires it",
				name, tool.Binding.Server.GroupKind().Kind, tool.Binding.Server.Name)
		}
	}
	return nil
}
