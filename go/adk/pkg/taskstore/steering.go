package taskstore

import (
	"context"
	"iter"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/kagent-dev/kagent/go/adk/pkg/steering"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
)

// steer never enters the SDK's send admission or creates a second executor.
func (e *settledExecutor) steer(ctx context.Context, req *a2a.SendMessageRequest) (any, error) {
	target, err := apia2a.SteeringTarget(req)
	if err != nil {
		return nil, err
	}
	m := req.Message
	var run *steering.Run
	e.mu.Lock()
	if !e.draining {
		for _, state := range e.pending[m.TaskID] {
			if state.contextID == m.ContextID && !state.canceled.Load() && !state.failed.Load() {
				run = state.run
				break
			}
		}
	}
	e.mu.Unlock()
	outcome := apia2a.SteeringDeclined
	if run != nil {
		outcome, err = run.Send(ctx, target, steering.Correction{ID: m.ID, Text: m.Parts[0].Text()})
		if err != nil {
			return nil, a2a.ErrInternalError
		}
	}
	return apia2a.SteeringResponse(m, target, outcome), nil
}

// steeringEvents funnels receipt updates and native events through the same
// SDK writer. An adapter can block on a tool while the caller reads a receipt.
func steeringEvents(run *steering.Run, abort context.CancelCauseFunc, input *a2asrv.ExecutorContext, events iter.Seq2[a2a.Event, error]) iter.Seq2[a2a.Event, error] {
	if run == nil {
		return events
	}
	return func(yield func(a2a.Event, error) bool) {
		type result struct {
			event a2a.Event
			err   error
		}
		stream := make(chan result)
		stop := make(chan struct{})
		done := make(chan struct{})
		advance := make(chan struct{})
		var panicked any
		go func() {
			defer close(done)
			defer close(stream)
			defer func() { panicked = recover() }()
			for ev, err := range events {
				select {
				case <-stop:
					return
				case stream <- result{ev, err}:
				}
				select {
				case <-stop:
					return
				case <-advance:
				}
			}
		}()
		defer func() {
			run.Close()
			close(stop)
			select {
			case <-done:
			default:
				abort(context.Canceled)
				<-done
			}
			// Preserve the SDK's panic handler on the calling goroutine.
			if panicked != nil {
				panic(panicked)
			}
		}()
		for {
			select {
			case <-run.Changes():
				state := run.Snapshot()
				if state.RunID != "" {
					update := a2a.NewStatusUpdateEvent(input, a2a.TaskStateWorking, nil)
					state.Attach(update)
					if !yield(update, nil) {
						return
					}
				}
			case v, ok := <-stream:
				if !ok {
					return
				}
				if v.err != nil || boundaryEvent(v.event) {
					run.Close()
				}
				if !yield(v.event, v.err) {
					return
				}
				advance <- struct{}{}
			}
		}
	}
}
