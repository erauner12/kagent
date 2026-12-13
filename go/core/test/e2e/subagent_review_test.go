package e2e_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kagent-dev/kagent/go/api/v1alpha3"
	"github.com/kagent-dev/kagent/go/core/test/e2efixture"
)

// Place conversation markers beyond the prefix used by the Go ADK for session_name.
const (
	reviewPriorMarker   = "PRIOR_USER_81"
	reviewCurrentMarker = "CURRENT_USER_63"
	reviewSeed          = "Remember this for the next turn: " + reviewPriorMarker
	reviewSeedReply     = "PRIOR_ASSISTANT_72"
	reviewStart         = "Delegate the following review: " + reviewCurrentMarker
	reviewInstruction   = "Use the REVIEWER_54 rubric."
	reviewRequestA      = "Assess REQUEST_A_45"
	reviewRequestB      = "Assess REQUEST_B_36"
	reviewReplyA        = "FINDING_A_27"
	reviewReplyB        = "FINDING_B_18"
	reviewFinal         = "Coordinator resumed."
)

// TestPortableAsTool exercises the same Shared binding through the public A2A
// API. Only inference is scripted. The controller and harness perform delegation.
func TestPortableAsTool(t *testing.T) {
	t.Parallel()
	target := interactionTarget(t)
	forEachHarness(t, func(t *testing.T, h testHarness) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			pair, fail bool
		}{
			{"Given a prior turn, when the parent delegates, assert that the reviewer gets a fresh conversation", false, false},
			{"Given two calls to one reviewer, when B answers first, assert that both results match their calls", true, false},
			{"Given two calls to one reviewer, when B fails, assert that A succeeds and the parent continues", true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := &reviewProbe{t: t, pair: tc.pair, fail: tc.fail, enteredA: make(chan struct{}), finishedB: make(chan struct{})}
				root, _ := createReviewTemplates(t, h, p, v1alpha3.SubAgentModeAsTool)
				fixture := newInteractionFixtureForTemplate(t, h, target, root)
				_, _, seed := fixture.send(t, reviewSeed)
				require.Equalf(t, a2atype.TaskStateCompleted, seed.Status.State, "%s", e2efixture.TaskText(seed))
				require.Contains(t, e2efixture.TaskText(seed), reviewSeedReply)

				_, _, task := fixture.send(t, reviewStart)

				require.Equalf(t, a2atype.TaskStateCompleted, task.Status.State, "%s", e2efixture.TaskText(task))
				require.Contains(t, e2efixture.TaskText(task), reviewFinal)
				persisted := getTask(t, fixture, task.ID)
				require.Equal(t, a2atype.TaskStateCompleted, persisted.Status.State)
				assertReviewOperations(t, h, taskToolEvents(persisted), tc.pair)
				p.assertCalls(true)
			})
		}
	})
}

// GetTask pairs native operations. Codex records a spawn and a wait
// separately, so only the model-side assertion verifies the thread's result.
func assertReviewOperations(t *testing.T, h testHarness, events []toolEvent, pair bool) {
	t.Helper()
	var want []toolEvent
	add := func(name, id string) {
		want = append(want, toolEvent{name: name, id: id, partType: "function_call"}, toolEvent{name: name, id: id, partType: "function_response"})
	}
	for _, id := range []string{"A", "B"} {
		if id == "B" && !pair {
			break
		}
		switch h.name {
		case claudeE2EHarness:
			add("Agent", "toolu_review_"+id)
		case codexE2EHarness:
			add("Agent", "spawn_"+id)
			add("Agent", "wait_"+id)
		default:
			add("reviewer", id)
		}
	}
	require.ElementsMatch(t, want, events)
}

func createReviewTemplates(t *testing.T, h testHarness, p *reviewProbe, mode v1alpha3.SubAgentMode) (string, string) {
	t.Helper()
	var provider http.Handler
	switch h.name {
	case codexE2EHarness:
		// Unlike a batch of tool results, each wait arrives on its own turn.
		// Keep A in flight until the parent actually receives B's outcome.
		p.waitForParent = true
		provider = codexReviewModel(t, p)
	case claudeE2EHarness:
		provider = claudeReviewModel(t, p)
	default:
		provider = adkReviewModel(t, p)
	}
	recorder := startModelRecorder(t, p.observe(provider), nil)
	kube := e2efixture.KubeClient(t)
	model := h.createModel(t, kube, e2efixture.ReachableModelURL(t, recorder.URL), nil)
	ref := &v1alpha3.ModelConfigReference{Name: model.Name}
	child := &v1alpha3.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "reviewer-", Namespace: "kagent"},
		Spec:       v1alpha3.AgentTemplateSpec{SystemPrompt: reviewInstruction, ModelConfig: ref},
	}
	createSharedTemplate(t, kube, child)
	root := &v1alpha3.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "review-parent-", Namespace: "kagent", Labels: h.labels()},
		Spec: v1alpha3.AgentTemplateSpec{
			SystemPrompt: "Delegate reviews and summarize their results.", ModelConfig: ref,
			Tools: []v1alpha3.ToolBinding{{SubAgent: &v1alpha3.SubAgentToolBinding{
				Name: "reviewer", Description: "Review the supplied evidence and return a finding.",
				TemplateRef: &corev1.LocalObjectReference{Name: child.Name}, Mode: mode,
			}}},
		},
	}
	createAndWaitInteractionTemplate(t, h, kube, root)
	return root.Name, child.Name
}

type reviewProbe struct {
	t                   *testing.T
	pair, fail          bool
	enteredA, finishedB chan struct{}
	waitForParent       bool
	mu                  sync.Mutex
	history             bool
	children, replies   []string
}

func (p *reviewProbe) assertCalls(seeded bool) {
	p.t.Helper()
	want := []string{"A"}
	if p.pair {
		want = append(want, "B")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if seeded {
		require.True(p.t, p.history, "parent must see the seeded conversation")
	}
	require.ElementsMatch(p.t, want, p.children)
	require.ElementsMatch(p.t, want, p.replies)
}

// Observe the result on the next parent model request, independently of the
// final text (identical in every case) and the task's persisted tool events.
func (p *reviewProbe) received(id, result string, failed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.waitForParent && id == "B" && !slices.Contains(p.replies, id) {
		close(p.finishedB)
	}
	p.replies = append(p.replies, id)
	assert.NotEmpty(p.t, result)
	assert.Equal(p.t, p.fail && id == "B", failed, "terminal outcome for %s: %q", id, result)
	if id == "A" {
		assert.Contains(p.t, result, reviewReplyA)
		assert.NotContains(p.t, result, reviewReplyB)
	} else {
		assert.NotContains(p.t, result, reviewReplyA)
		if !p.fail {
			assert.Contains(p.t, result, reviewReplyB)
		}
	}
}

// Rendezvous at the child model endpoint. A cannot finish until B has
// responded, and B cannot respond until A is in flight.
func (p *reviewProbe) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			p.t.Errorf("read model request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		input := string(body)
		if !strings.Contains(input, reviewInstruction) {
			if strings.Contains(input, reviewStart) && strings.Contains(input, reviewSeed) && strings.Contains(input, reviewSeedReply) {
				p.mu.Lock()
				p.history = true
				p.mu.Unlock()
			}
			next.ServeHTTP(w, r)
			return
		}
		for _, marker := range []string{reviewPriorMarker, reviewSeedReply, reviewCurrentMarker} {
			if strings.Contains(input, marker) {
				p.t.Errorf("reviewer saw parent marker %q", marker)
			}
		}
		a, b := strings.Contains(input, reviewRequestA), strings.Contains(input, reviewRequestB)
		if a == b || (b && !p.pair) {
			p.t.Errorf("reviewer received unexpected requests: A=%t B=%t", a, b)
			http.Error(w, "wrong reviewer input", http.StatusBadRequest)
			return
		}
		id := "A"
		if b {
			id = "B"
		}
		p.mu.Lock()
		duplicate := slices.Contains(p.children, id)
		p.children = append(p.children, id)
		p.mu.Unlock()
		if duplicate {
			p.t.Errorf("duplicate child inference %s", id)
			http.Error(w, "duplicate invocation", http.StatusBadRequest)
			return
		}
		if p.pair {
			wait := p.enteredA
			if a {
				close(p.enteredA)
				wait = p.finishedB
			}
			select {
			case <-wait:
			case <-r.Context().Done():
				p.t.Errorf("child %s cancelled", id)
				return
			case <-time.After(20 * time.Second):
				p.t.Errorf("child %s did not overlap its sibling", id)
				http.Error(w, "no overlap", http.StatusBadRequest)
				return
			}
		}
		if b && p.fail {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": "invalid_request_error", "message": "Reviewer B unavailable"}})
		} else {
			next.ServeHTTP(w, r)
		}
		if b && !p.waitForParent {
			assert.NoError(p.t, http.NewResponseController(w).Flush())
			close(p.finishedB)
		}
	})
}
