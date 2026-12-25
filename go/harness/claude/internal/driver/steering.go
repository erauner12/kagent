package driver

import (
	"context"
	"encoding/json"

	"github.com/kagent-dev/kagent/go/adk/pkg/steering"
)

// Claude 2.1.285 can turn a late stdin write into a new turn. Use the existing
// authenticated tool hooks to place user input alongside the exact root result.
// Stdin still closes after the prompt so Claude waits for background agents.
type steerableTurn struct {
	active  map[rootTool]bool
	target  rootTool
	pending steering.Correction
	done    <-chan struct{}
}

type rootTool struct{ session, id, name string }

func (h hookInput) tool() rootTool { return rootTool{h.SessionID, h.ToolID, h.ToolName} }

func (b *ApprovalBroker) beginSteering(ctx context.Context) func() {
	if !steering.Enabled(ctx) {
		return func() {}
	}
	turn := &steerableTurn{active: make(map[rootTool]bool), done: ctx.Done()}
	b.mu.Lock()
	b.turn = turn
	b.mu.Unlock()
	closeRun := steering.Register(ctx, func(request context.Context, c steering.Correction) error {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.turn != turn || ctx.Err() != nil || request.Err() != nil || len(turn.active) != 1 || turn.pending.ID != "" {
			return steering.ErrRejected
		}
		for tool := range turn.active {
			turn.target = tool
		}
		turn.pending = c
		return nil
	})
	return func() {
		closeRun()
		b.mu.Lock()
		b.turn = nil
		b.mu.Unlock()
		if ctx.Err() == nil && turn.pending.ID != "" {
			steering.Failed(ctx, turn.pending.ID)
		}
	}
}

func (turn *steerableTurn) finishTool(input hookInput) hookSpecificOutput {
	tool := input.tool()
	delete(turn.active, tool)
	if turn.pending.ID == "" || turn.target != tool {
		return hookSpecificOutput{}
	}
	select {
	case <-turn.done:
		return hookSpecificOutput{}
	default:
	}
	// Marshal quotes newlines and escapes delimiters in Claude's reminder.
	quoted, err := json.Marshal(turn.pending.Text)
	if err != nil {
		return hookSpecificOutput{}
	}
	turn.pending = steering.Correction{}
	return hookSpecificOutput{Event: input.Event, AdditionalContext: "User correction to the current task: " + string(quoted)}
}
