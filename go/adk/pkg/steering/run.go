// Package steering connects an opted-in task to its active root execution.
package steering

import (
	"context"
	"errors"
	"sync"

	"github.com/google/uuid"

	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
)

// ErrRejected means the input definitely did not reach the adapter.
var ErrRejected = errors.New("correction not accepted")

type Correction struct{ ID, Text string }
type key struct{}

// Run lives for one execution, even when approval resumes the same task.
type Run struct {
	mu      sync.Mutex
	pending sync.WaitGroup
	id      string
	closed  bool
	send    func(context.Context, Correction) error
	seen    map[string]bool
	sending string
	cancel  context.CancelFunc
	failed  bool
	latest  *apia2a.SteeringReceipt
	changed chan struct{}
}

func Start(ctx context.Context, last *apia2a.SteeringReceipt) (context.Context, *Run) {
	r := &Run{id: uuid.NewString(), changed: make(chan struct{}, 1), seen: make(map[string]bool), latest: last}
	return context.WithValue(ctx, key{}, r), r
}

func Enabled(ctx context.Context) bool { return ctx.Value(key{}) != nil }

// Closed also covers the interval between CancelTask and native cancellation.
func Closed(ctx context.Context) bool {
	r, _ := ctx.Value(key{}).(*Run)
	if r == nil || ctx.Err() != nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// Register opens admission only after the harness has a native target.
func Register(ctx context.Context, send func(context.Context, Correction) error) func() {
	r, _ := ctx.Value(key{}).(*Run)
	if r == nil {
		return func() {}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.send != nil {
		return func() {}
	}
	r.send = send
	r.notify()
	return r.Close
}

func (r *Run) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	r.send = nil
	if r.cancel != nil {
		r.cancel()
	}
}

// Finish stops admission and joins the one in-flight handler before the final save.
func (r *Run) Finish() apia2a.SteeringState {
	r.Close()
	r.pending.Wait()
	return r.Snapshot()
}

func (r *Run) Changes() <-chan struct{} { return r.changed }

func (r *Run) notify() {
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

func (r *Run) Snapshot() apia2a.SteeringState {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := apia2a.SteeringState{Latest: r.latest}
	if r.send != nil {
		s.RunID = r.id
	}
	return s
}

// Send never queues a correction or retries uncertain delivery. Keep IDs only
// for this run so a repeated ID cannot be submitted to the harness twice.
func (r *Run) Send(ctx context.Context, id string, c Correction) (string, error) {
	r.mu.Lock()
	if id != r.id || r.send == nil || r.sending != "" || r.seen[c.ID] {
		r.mu.Unlock()
		return apia2a.SteeringDeclined, nil
	}
	send := r.send
	r.seen[c.ID] = true
	r.sending = c.ID
	r.failed = false
	ctx, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	r.pending.Add(1)
	defer r.pending.Done()
	r.mu.Unlock()

	err := send(ctx, c)
	cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sending = ""
	r.cancel = nil
	outcome := apia2a.SteeringAccepted
	switch {
	case errors.Is(err, ErrRejected):
		outcome = apia2a.SteeringDeclined
	case r.failed:
		outcome = apia2a.SteeringFailed
	case err != nil:
		return "", err
	}
	r.latest = &apia2a.SteeringReceipt{CorrectionID: c.ID, RunID: r.id, Outcome: outcome}
	r.notify()
	return outcome, nil
}

// Failed records a known rejection, even if the adapter acknowledged the write.
func Failed(ctx context.Context, id string) {
	r, _ := ctx.Value(key{}).(*Run)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == r.sending {
		r.failed = true
		return
	}
	if r.latest != nil && r.latest.RunID == r.id && r.latest.CorrectionID == id {
		r.latest = &apia2a.SteeringReceipt{RunID: r.id, CorrectionID: id, Outcome: apia2a.SteeringFailed}
		r.notify()
	}
}
