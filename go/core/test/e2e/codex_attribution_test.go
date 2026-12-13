package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/kagent-dev/mockllm"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kagenta2a "github.com/kagent-dev/kagent/go/api/a2a"
	"github.com/kagent-dev/kagent/go/api/v1alpha3"
)

const (
	codexReviewerPrompt = "Apply the REVIEWER_54 rubric."
	codexParentReply    = "Review finished."
)

func TestE2ECodexSharedAttribution(t *testing.T) {
	t.Parallel()
	target := interactionTarget(t)
	for _, tc := range []struct {
		name        string
		pair, failA bool
	}{
		{"Given a Shared reviewer, when Codex delegates, assert that GetTask links the finding to its invocation", false, false},
		{"Given two calls to one reviewer, when B finishes first, assert that GetTask pairs each finding with its request", true, false},
		{"Given two calls to one reviewer, when A fails after B succeeds, assert that GetTask distinguishes the outcomes", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := &codexAttributionScript{pair: tc.pair, failA: tc.failA, startedA: make(chan struct{}), receivedB: make(chan struct{})}
			recorder := startModelRecorder(t, script.handler(t), nil)
			root := createCodexReviewer(t, reachableModelURL(t, recorder.URL))
			fixture := newInteractionFixtureForHarnessTemplate(t, target, codexE2EHarness, root)

			_, _, task := fixture.send(t, "Review the patch.")

			require.Equalf(t, a2atype.TaskStateCompleted, task.Status.State, "%s", taskText(task))
			stored := getTask(t, fixture, task.ID)
			require.Equal(t, a2atype.TaskStateCompleted, stored.Status.State)
			require.Equal(t, codexParentReply, strings.TrimSpace(taskText(stored)))
			assertCodexDelegations(t, stored, tc.pair, tc.failA)

			data, err := json.Marshal(stored)
			require.NoError(t, err)
			require.NotContains(t, string(data), "Reviewer A unavailable", "raw provider error leaked into GetTask")
			script.threads.Range(func(id, _ any) bool {
				require.NotContains(t, string(data), id.(string), "private Codex thread ID leaked into GetTask")
				return true
			})
		})
	}
}

// The caller needs only the public task. Each wait operation has its own
// call ID, distinct from the ID of the spawn that started the reviewer.
func assertCodexDelegations(t *testing.T, task *a2atype.Task, pair, failA bool) {
	t.Helper()
	calls := make(map[string]kagenta2a.ToolActivity)
	results := make(map[string]kagenta2a.ToolActivity)
	for _, artifact := range task.Artifacts {
		for _, part := range artifact.Parts {
			a, ok := kagenta2a.ParseToolActivity(part)
			if !ok || a.Name != "Agent" {
				continue
			}
			require.NotEmpty(t, a.ID)
			if a.Kind == kagenta2a.ToolCallKind {
				require.NotContains(t, calls, a.ID)
				calls[a.ID] = a
			} else {
				require.NotContains(t, results, a.ID)
				results[a.ID] = a
			}
		}
	}
	keys := []string{"A"}
	if pair {
		keys = append(keys, "B")
	}
	require.Len(t, calls, 2*len(keys))
	require.Len(t, results, len(calls))
	seen := make(map[string]bool)
	for _, wait := range calls {
		require.Contains(t, results, wait.ID)
		args, _ := wait.Args.(map[string]any)
		if args["tool"] != "wait" {
			continue
		}
		response, _ := results[wait.ID].Response.(map[string]any)
		result, _ := response["result"].(map[string]any)
		delegations, _ := result["delegations"].([]any)
		require.Len(t, delegations, 1, "wait %s: %v", wait.ID, result)
		entry, _ := delegations[0].(map[string]any)
		spawnID, _ := entry["spawnCallId"].(string)
		spawn := calls[spawnID]
		spawnArgs, _ := spawn.Args.(map[string]any)
		require.Equal(t, "spawnAgent", spawnArgs["tool"])
		prompt, _ := spawnArgs["prompt"].(string)
		key := strings.TrimPrefix(prompt, "Review patch ")
		require.Contains(t, keys, key)
		require.NotContains(t, seen, key)
		seen[key] = true
		want := map[string]any{"spawnCallId": spawn.ID, "binding": "reviewer", "status": "completed", "result": "Finding " + key}
		if key == "A" && failA {
			require.Equal(t, "failed", result["status"])
			require.Equal(t, true, response["isError"])
			want["status"] = "errored"
			delete(want, "result")
		} else {
			require.Equal(t, "completed", result["status"])
			require.NotContains(t, response, "isError")
		}
		require.Equal(t, want, entry)
	}
	require.Len(t, seen, len(keys))
}

func createCodexReviewer(t *testing.T, modelURL string) string {
	t.Helper()
	kube := interactionKubeClient(t)
	model := createCodexMockModel(t, kube, modelURL)
	ref := &v1alpha3.ModelConfigReference{Name: model.Name}
	child := &v1alpha3.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "codex-reviewer-", Namespace: "kagent"},
		Spec:       v1alpha3.AgentTemplateSpec{ModelConfig: ref, SystemPrompt: codexReviewerPrompt},
	}
	createSharedTemplate(t, kube, child)
	root := &v1alpha3.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "codex-parent-", Namespace: "kagent", Labels: map[string]string{"kagent.dev/e2e-runtime": "codex"}},
		Spec: v1alpha3.AgentTemplateSpec{
			ModelConfig: ref, SystemPrompt: "Delegate reviews.",
			Tools: []v1alpha3.ToolBinding{{SubAgent: &v1alpha3.SubAgentToolBinding{
				Name: "reviewer", Description: "Review the supplied patch.",
				TemplateRef: &corev1.LocalObjectReference{Name: child.Name},
			}}},
		},
	}
	createAndWaitInteractionTemplateForHarness(t, kube, root, codexE2EHarness)
	return root.Name
}

// Native wait_agent requires the thread ID returned by spawn_agent. Supply
// it dynamically while the real Codex harness handles both operations.
type codexAttributionScript struct {
	pair, failA         bool
	startedA, receivedB chan struct{}
	start, finish       sync.Once
	threads             sync.Map
}

func (s *codexAttributionScript) handler(t *testing.T) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/responses", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read Codex request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		output, err := s.output(body)
		if err != nil {
			t.Errorf("Codex review: %v", err)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		if output == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"Reviewer A unavailable"}}`)
			return
		}
		// mockllm reads the function namespace from the raw response JSON.
		var mock mockllm.OpenAIResponseMock
		raw := fmt.Sprintf(`{"match":{"match_type":"contains","input":""},"response":{
			"object":"response","created_at":1,"model":"gpt-5.2-codex",
			"output":[%s],"tools":[],"usage":{"input_tokens":8,"output_tokens":3,"total_tokens":11}}}`, output)
		if err := json.Unmarshal([]byte(raw), &mock); err != nil {
			t.Errorf("decode response fixture: %v", err)
			http.Error(w, "invalid response", http.StatusInternalServerError)
			return
		}
		mock.Response.ID = "resp_" + mock.Response.Output[0].ID
		r.Body = io.NopCloser(bytes.NewReader(body))
		mockllm.NewOpenAIResponseProvider([]mockllm.OpenAIResponseMock{mock}).Handle(w, r)
	})
	return mux
}

func (s *codexAttributionScript) output(body []byte) (string, error) {
	var req struct {
		Input []struct {
			Type, Role      string
			Content, Output json.RawMessage
			CallID          string `json:"call_id"`
		}
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return "", fmt.Errorf("decode Responses request: %w", err)
	}
	var user string
	results := make(map[string]json.RawMessage)
	for _, item := range req.Input {
		if item.Role == "user" {
			user = string(item.Content)
		}
		if item.Type == "function_call_output" {
			raw := item.Output
			var text string
			if json.Unmarshal(raw, &text) == nil {
				raw = []byte(text)
			}
			results[item.CallID] = raw
		}
	}
	message := func(key, text string) string {
		return fmt.Sprintf(`{"id":"msg_%s","type":"message","status":"completed","role":"assistant",
			"content":[{"type":"output_text","text":%q,"annotations":[]}]}`, key, text)
	}
	if bytes.Contains(body, []byte(codexReviewerPrompt)) {
		key := "A"
		if strings.Contains(user, "Review patch B") && s.pair {
			key = "B"
		} else if !strings.Contains(user, "Review patch A") {
			return "", fmt.Errorf("reviewer did not receive its patch")
		}
		// Hold A until the parent has received B's result. Hold B until
		// the two requests overlap at the model endpoint.
		if s.pair {
			wait := s.startedA
			if key == "A" {
				s.start.Do(func() { close(s.startedA) })
				wait = s.receivedB
			}
			select {
			case <-wait:
			case <-time.After(20 * time.Second):
				return "", fmt.Errorf("reviewer %s did not overlap its sibling", key)
			}
		}
		if key == "A" && s.failA {
			return "", nil
		}
		return message(key, "Finding "+key), nil
	}

	call := func(id, name, args string) string {
		return fmt.Sprintf(`{"id":"fc_%s","type":"function_call","status":"completed","call_id":%q,
			"namespace":"multi_agent_v1","name":%q,"arguments":%q}`, id, id, name, args)
	}
	keys := []string{"A"}
	if s.pair {
		keys = append(keys, "B")
	}
	threads := make(map[string]string)
	for _, key := range keys {
		id := "spawn_" + key
		raw, ok := results[id]
		if !ok {
			return call(id, "spawn_agent", fmt.Sprintf(`{"agent_type":"reviewer","message":"Review patch %s"}`, key)), nil
		}
		var spawn struct {
			ID string `json:"agent_id"`
		}
		if err := json.Unmarshal(raw, &spawn); err != nil {
			return "", fmt.Errorf("decode %s: %w", id, err)
		}
		if spawn.ID == "" || spawn.ID == threads["A"] {
			return "", fmt.Errorf("missing or reused thread for %s", id)
		}
		threads[key] = spawn.ID
		s.threads.Store(spawn.ID, true)
	}
	for _, key := range slices.Backward(keys) {
		id := "wait_" + key
		raw, ok := results[id]
		if !ok {
			return call(id, "wait_agent", fmt.Sprintf(`{"targets":[%q],"timeout_ms":15000}`, threads[key])), nil
		}
		var wait struct {
			Status map[string]struct{ Completed, Errored string }
		}
		if err := json.Unmarshal(raw, &wait); err != nil {
			return "", fmt.Errorf("decode %s: %w", id, err)
		}
		status := wait.Status[threads[key]]
		if key == "A" && s.failA {
			if status.Errored == "" {
				return "", fmt.Errorf("parent did not receive A's failure")
			}
		} else if status.Completed != "Finding "+key {
			return "", fmt.Errorf("parent did not receive %s's finding", key)
		}
		if key == "B" {
			s.finish.Do(func() { close(s.receivedB) })
		}
	}
	return message("final", codexParentReply), nil
}
