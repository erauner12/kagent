package a2a

import (
	"context"
	"iter"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/stretchr/testify/require"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/agenttool"
	"google.golang.org/genai"

	"github.com/kagent-dev/kagent/go/adk/pkg/steering"
)

type steeringModel struct {
	usageTestModel
	counts []int
	onCall func()
}

func (m *steeringModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	count := 0
	for _, content := range req.Contents {
		for _, part := range content.Parts {
			if part.Text == "check production" {
				count++
			}
		}
	}
	m.counts = append(m.counts, count)
	if m.onCall != nil {
		m.onCall()
		m.onCall = nil
	}
	return m.usageTestModel.GenerateContent(ctx, req, stream)
}

func TestSteeringOnlyChangesTheRootRequest(t *testing.T) {
	t.Run("active", func(t *testing.T) { checkRootCorrection(t, false) })
	t.Run("canceled before the next decision", func(t *testing.T) { checkRootCorrection(t, true) })
}

func checkRootCorrection(t *testing.T, cancel bool) {
	t.Helper()
	ctx, run := steering.Start(t.Context(), nil)
	childModel := &steeringModel{usageTestModel: usageTestModel{responses: []model.LLMResponse{usageResponse("child result", 1, 1, 2), usageResponse("child result", 1, 1, 2)}}}
	child, err := llmagent.New(llmagent.Config{Name: "child", Model: childModel})
	require.NoError(t, err)
	call := usageResponse("", 1, 1, 2)
	call.Content.Parts = []*genai.Part{genai.NewPartFromFunctionCall("child", map[string]any{"request": "review"})}
	parentModel := &steeringModel{usageTestModel: usageTestModel{responses: []model.LLMResponse{call, call, usageResponse("answer", 1, 1, 2)}}}
	var outcome string
	var sendErr error
	parentModel.onCall = func() {
		outcome, sendErr = run.Send(ctx, run.Snapshot().RunID, steering.Correction{ID: "c", Text: "check production"})
		if cancel {
			run.Close()
		}
	}
	parent, err := llmagent.New(llmagent.Config{Name: "parent", Model: parentModel, Tools: []tool.Tool{agenttool.New(child, nil)}})
	require.NoError(t, err)
	executor := newUsageExecutor(t, parent)
	input := &a2asrv.ExecutorContext{TaskID: "task", ContextID: "session", Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("check staging"))}
	var state a2a.TaskState
	for ev, err := range executor.Execute(ctx, input) {
		require.NoError(t, err)
		if task, ok := ev.(*a2a.Task); ok && task.Status.State == a2a.TaskStateSubmitted {
			require.Empty(t, run.Snapshot().RunID, "the submitted snapshot replaces any earlier run marker")
		}
		if update, ok := ev.(*a2a.TaskStatusUpdateEvent); ok {
			state = update.Status.State
		}
	}
	require.Equal(t, a2a.TaskStateCompleted, state)
	require.NoError(t, sendErr)
	require.Equal(t, "accepted", outcome)
	if cancel {
		require.Equal(t, []int{0, 0, 0}, parentModel.counts)
	} else {
		require.Equal(t, []int{0, 1, 1}, parentModel.counts)
	}
	require.Equal(t, []int{0, 0}, childModel.counts)
}
