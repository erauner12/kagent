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
	closed  bool
}

func withSteering(ctx context.Context) (context.Context, func()) {
	if !steering.Enabled(ctx) {
		return ctx, func() {}
	}
	slot := &modelCorrection{}
	ctx = context.WithValue(ctx, correctionKey{}, slot)
	stop := steering.Register(ctx, func(_ context.Context, c steering.Correction) error {
		slot.mu.Lock()
		defer slot.mu.Unlock()
		if slot.closed || slot.input != nil {
			return steering.ErrRejected
		}
		slot.input = &c
		return nil
	})
	return ctx, func() {
		slot.mu.Lock()
		slot.closed = true
		pending := slot.input
		slot.mu.Unlock()
		if pending != nil && ctx.Err() == nil {
			steering.Failed(ctx, pending.ID)
		}
		stop()
	}
}

func newSteeringPlugin(root string, store session.Service) (*plugin.Plugin, error) {
	return plugin.New(plugin.Config{
		Name: "kagent_steering",
		// The model callback exposes only a view of the session. Retain the
		// live root session here so appending also updates its in-memory state.
		BeforeRunCallback: func(ctx agent.InvocationContext) (*genai.Content, error) {
			if slot, _ := ctx.Value(correctionKey{}).(*modelCorrection); slot != nil && ctx.Agent().Name() == root && ctx.Session().ID() == ContextIDFromContext(ctx) {
				slot.session = ctx.Session()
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
			if c == nil {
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
