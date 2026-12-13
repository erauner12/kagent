# A2A Agent Tools

Kagent has two distinct subagent mechanisms. They should not be confused.

```mermaid
flowchart TB
    PARENT[Parent agent]
    PARENT -->|Shared binding compiled into one runtime| LOCAL[Native in-process subagent]
    PARENT -->|remote A2A tool call| REMOTE[Addressable A2A agent]
    REMOTE -->|task + context IDs retained| CONTINUE[input-required continuation]
    PUBLIC[Public cross-session delegation] -. deferred .-> POLICY[credential and lineage policy]
```

## Shared agent tools

An `AgentTemplate` can bind another template as a Shared tool through `spec.tools[].subAgent.templateRef`. The
translator resolves the referenced template in the same compilation tree and
the selected harness compiler emits its native, in-process representation.
Kagent, Codex, and Claude support Shared bindings according to their runtime
capabilities.

For example, in an AgentTemplate spec (or an Agent's inline
`spec.template.inline`):

```yaml
tools:
  - subAgent:
      name: reviewer
      description: Review proposed changes before applying them.
      templateRef:
        name: review-context
```

Tree resolution detects missing references and cycles before compilation.

### Handoff and AsTool modes

Use `mode: AsTool` when the parent needs to review a specialist's answer and
continue. For example, the parent can send two different requests to the same
reviewer and reconcile the results.

```yaml
tools:
  - subAgent:
      name: reviewer
      description: Review the supplied evidence and return a finding.
      templateRef:
        name: reviewer
      mode: AsTool
```

The parent decides when to delegate and what to include in each request.
On Claude, use a foreground `Agent` call. On Codex, spawn the named role
with `fork_context` omitted or false and wait for its thread. A full-history
fork inherits the parent role. The mode does not force the parent to take
these steps. With these call patterns, each reviewer gets a fresh conversation
and the parent can match results or failures to calls that overlap and finish
out of order.

For portability, use a **prompt-only** child template. It declares no tools
(including nested subagents), skills or plugins. On Claude and Codex, the
child must also use the parent's provider and authentication configuration.
The CLI harnesses compile this binding to their existing native delegation
mechanisms. Omitting the mode or setting `Handoff` preserves existing behavior.

| Behavior | Go ADK | Claude | Codex |
| --- | --- | --- | --- |
| Omitted or `Handoff` | Transfer control in the same history | Native local agent | Native role |
| `AsTool` invocation | In-memory session per call | Foreground `Agent` call | Spawn a fresh thread and wait for it |
| Result association | Tool call ID | Tool use ID | Wait result keyed by spawned thread |
| State | Parent state copied in, child writes stay local | Native conversation, no ADK state copy or merge | Native thread, no ADK state copy or merge |
| Tools | Child bindings plus enabled built-ins such as file and shell tools | Native built-ins such as Read, Edit and Bash, with inherited access | Native tools such as command execution, with inherited access |
| Working directory | Shared Actor filesystem | Shared workspace | Shared workspace |
| Human input and approvals | Cannot pause. No `ask_user` | Keep interactive work in the parent | Child-thread MCP approvals are declined. Use the root thread |

Use Shared bindings within one trust boundary. A child can still see supplied
context, files, or data available through inherited tools. A prompt-only
template gives no read-only guarantee. On Go ADK, copied state may include the
opening message prefix in `session_name`. Keep sensitive data out of shared
state. A background launch or spawn acknowledgement alone cannot establish
that the reviewer finished.

The [portable delegation test](../../go/core/test/e2e/subagent_review_test.go)
checks the parent model's input. A caller inspecting `GetTask` has different
evidence. In particular, the Codex harness records operation statuses for
spawn and wait without the child result or the thread association.

BYO images must implement the binding themselves. The Python ADK does not
implement it. Older Go ADK images may ignore the mode and transfer control.

Give each `AsTool` binding a name unique among the parent’s tools. When an MCP
binding exposes all tools, their names are discovered at runtime and a collision
fails the model request.

The controller reports `Compatible=False` for these configurations:

- A Claude or Codex `AsTool` child declaring tools, skills or plugins.
- An `AsTool` binding whose name matches an explicitly selected MCP tool on the parent.
- An `AsTool` subagent with an MCP binding that sets `requireApproval`.
- A Go ADK `AsTool` binding with in-process token exchange configured through
  `runtimeDefaults.tokenPropagation.stsWellKnownUri`. The ADK caches the
  exchanged credential by session and caller. Each subagent call starts a new
  ADK session, so its MCP requests cannot use the parent's cached credential.
  Plain token propagation alone is compatible with this binding.

On Go ADK, an MCP request for URL elicitation fails the call. The parent
receives the failure and can continue.

The root agent has no parent and must leave mode unset.

## Dedicated agent tools

Dedicated bindings would select an independently configured Agent with its own
Harness and Session, invoked over A2A. This execution path is deferred. The
`agentRef` field is commented out in the source and absent from the served API;
subagent bindings currently require `templateRef`.

## Runtime remote A2A tools

The Go and Python ADKs also contain a remote A2A tool. Each call sends an A2A
message to an already-addressable remote agent and preserves the child task and
context IDs. If the child enters `input-required`, the parent can retain those
identifiers and continue the same child task after receiving human input.

Implementations:

- [`go/adk/pkg/tools/remote_a2a_tool.go`](../../go/adk/pkg/tools/remote_a2a_tool.go)
- [`python/packages/kagent-adk/src/kagent/adk/_remote_a2a_tool.py`](../../python/packages/kagent-adk/src/kagent/adk/_remote_a2a_tool.py)

This runtime helper is not public cross-Session delegation. Gateway-level
delegation still requires scoped credentials, lineage/depth/cycle enforcement,
and streamed child execution; that work remains deferred.
