package taskstore

import (
	"context"
	"iter"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	sdktaskstore "github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/stretchr/testify/require"

	"github.com/kagent-dev/kagent/go/adk/pkg/steering"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
)

func TestReceiptSurvivesLostResponseDuringBlockedTool(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	calls := make(chan string, 2)
	wrapper := (&Store{}).WrapExecutor(a2asrv.AgentExecutorFunc(func(ctx context.Context, in *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
		return func(yield func(a2a.Event, error) bool) {
			defer steering.Register(ctx, func(_ context.Context, c steering.Correction) error {
				calls <- c.Text
				return nil
			})()
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
			yield(a2a.NewStatusUpdateEvent(in, a2a.TaskStateCompleted, nil), nil)
		}
	}), "", nil)
	tasks := recordingStore{sdktaskstore.NewInMemory(nil), &sync.Mutex{}, map[a2a.Text][]a2a.TaskState{}}
	h := a2asrv.NewHandler(wrapper, a2asrv.WithTaskStore(tasks), a2asrv.WithCallInterceptors(wrapper))
	call := func() context.Context {
		c, _ := a2asrv.NewCallContext(ctx, a2asrv.NewServiceParams(map[string][]string{a2a.SvcParamExtensions: {apia2a.SteeringExtensionURI}}))
		return c
	}
	original := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("check staging"))
	var run string
	var received, finished bool
	for event, err := range h.SendStreamingMessage(call(), &a2a.SendMessageRequest{Message: original}) {
		require.NoError(t, err)
		status, ok := event.(*a2a.TaskStatusUpdateEvent)
		if !ok {
			continue
		}
		state := apia2a.SteeringFromMetadata(status.Metadata)
		if run == "" && state.RunID != "" {
			run = state.RunID
			req := apia2a.NewSteeringRequest(&a2a.Task{ID: status.TaskID, ContextID: status.ContextID}, run, "correct", "check production")
			_, err := h.SendMessage(call(), req)
			require.NoError(t, err)
		}
		if state.Latest != nil && !received {
			task, err := h.GetTask(call(), &a2a.GetTaskRequest{ID: status.TaskID})
			require.NoError(t, err)
			require.Equal(t, a2a.TaskStateWorking, task.Status.State)
			require.Equal(t, &apia2a.SteeringReceipt{RunID: run, CorrectionID: "correct", Outcome: "accepted"}, apia2a.SteeringFromMetadata(task.Metadata).Latest)
			received = true
			unblock()
		}
		if status.Status.State.Terminal() {
			require.Equal(t, a2a.TaskStateCompleted, status.Status.State)
			require.Empty(t, state.RunID)
			require.Equal(t, "correct", state.Latest.CorrectionID)
			finished = true
		}
	}
	require.True(t, received && finished)
	require.Len(t, calls, 1)
	require.Equal(t, "check production", <-calls)
}

func TestSteeringPreservesExecutorPanic(t *testing.T) {
	_, abort := context.WithCancelCause(t.Context())
	defer abort(nil)
	_, run := steering.Start(t.Context(), nil)
	stream := steeringEvents(run, abort, &a2asrv.ExecutorContext{}, func(func(a2a.Event, error) bool) {
		panic("driver failure")
	})
	require.PanicsWithValue(t, "driver failure", func() {
		stream(func(a2a.Event, error) bool { return true })
	})
}
