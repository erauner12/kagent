package a2a

import (
	"context"
	"sync"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/kagent-dev/kagent/go/adk/pkg/steering"
)

type correctionKey struct{}

// One correction can wait for the next model call in this invocation only.
type modelCorrection struct {
	mu      sync.Mutex
	session session.Session
	input   *steering.Correction
	stop    func()
}

func withSteering(ctx context.Context) (context.Context, func()) {
	if !steering.Enabled(ctx) {
		return ctx, func() {}
	}
	slot := &modelCorrection{}
	ctx = context.WithValue(ctx, correctionKey{}, slot)
	return ctx, func() {
		if slot.stop == nil {
			return
		}
		slot.stop()
		slot.mu.Lock()
		pending := slot.input
		slot.mu.Unlock()
		if pending != nil && ctx.Err() == nil {
			steering.Failed(ctx, pending.ID)
		}
	}
}

func (s *modelCorrection) accept(ctx context.Context, c steering.Correction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || s.input != nil {
		return steering.ErrRejected
	}
	s.input = &c
	return nil
}

func newSteeringPlugin(root string, store session.Service) (*plugin.Plugin, error) {
	return plugin.New(plugin.Config{
		Name: "kagent_steering",
		// The model callback exposes only a view of the session. Retain the
		// live root session here so appending also updates its in-memory state.
		BeforeRunCallback: func(ctx agent.InvocationContext) (*genai.Content, error) {
			if slot, _ := ctx.Value(correctionKey{}).(*modelCorrection); slot != nil && ctx.Agent().Name() == root && ctx.Session().ID() == ContextIDFromContext(ctx) {
				// Register after ADK's submitted task snapshot, which replaces metadata.
				slot.session = ctx.Session()
				slot.stop = steering.Register(ctx, slot.accept)
			}
			return nil, nil
		},
		BeforeModelCallback: func(ctx agent.Context, req *model.LLMRequest) (*model.LLMResponse, error) {
			slot, _ := ctx.Value(correctionKey{}).(*modelCorrection)
			if slot == nil || ctx.AgentName() != root || ctx.SessionID() != ContextIDFromContext(ctx) {
				return nil, nil
			}
			slot.mu.Lock()
			c := slot.input
			slot.input = nil
			slot.mu.Unlock()
			if c == nil || steering.Closed(ctx) {
				return nil, nil
			}
			// ADK has already built this request from session history. Append
			// the correction once to each so later calls see it from history.
			event := session.NewEvent(ctx, ctx.InvocationID())
			event.Author = "user"
			event.Content = genai.NewContentFromText(c.Text, genai.RoleUser)
			if err := store.AppendEvent(ctx, slot.session, event); err != nil {
				steering.Failed(ctx, c.ID)
				return nil, err
			}
			req.Contents = append(req.Contents, event.Content)
			return nil, nil
		},
	})
}
