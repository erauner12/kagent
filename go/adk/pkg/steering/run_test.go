package steering

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
)

func TestSteeringRuns(t *testing.T) {
	ctx, r := Start(t.Context(), nil)
	require.Empty(t, r.Snapshot().RunID)
	var calls []string
	end := Register(ctx, func(_ context.Context, c Correction) error {
		calls = append(calls, c.ID)
		switch c.ID {
		case "blocked":
			return ErrRejected
		case "lost":
			return errors.New("lost connection")
		}
		return nil
	})
	id := r.Snapshot().RunID
	require.NotEmpty(t, id)
	for _, test := range []struct{ id, input, want string }{
		{"old", "one", "not_accepted"}, {id, "one", "accepted"}, {id, "two", "accepted"},
		{id, "one", "not_accepted"}, {id, "blocked", "not_accepted"},
	} {
		outcome, err := r.Send(ctx, test.id, Correction{ID: test.input})
		require.NoError(t, err)
		require.Equal(t, test.want, outcome)
		if test.input == "two" {
			Failed(ctx, "one")
			require.Equal(t, "two", r.Snapshot().Latest.CorrectionID)
			require.Equal(t, "accepted", r.Snapshot().Latest.Outcome)
			Failed(ctx, "two")
			require.Equal(t, "failed", r.Snapshot().Latest.Outcome)
		}
	}
	outcome, err := r.Send(ctx, id, Correction{ID: "lost"})
	require.Error(t, err)
	require.Empty(t, outcome)
	require.Equal(t, []string{"one", "two", "blocked", "lost"}, calls)
	end()
	last := r.Finish()
	require.Empty(t, last.RunID)
	require.Equal(t, apia2a.SteeringDeclined, last.Latest.Outcome)
	next, resumed := Start(ctx, last.Latest)
	defer Register(next, func(context.Context, Correction) error { t.Fatal("steered a resumed run"); return nil })()
	require.NotEqual(t, id, resumed.Snapshot().RunID)
	outcome, err = resumed.Send(ctx, id, Correction{ID: "late"})
	require.NoError(t, err)
	require.Equal(t, "not_accepted", outcome)
	require.Equal(t, last.Latest, resumed.Snapshot().Latest)
}

func TestClosingRunInterruptsConcurrentCorrection(t *testing.T) {
	ctx, r := Start(t.Context(), nil)
	entered := make(chan struct{})
	Register(ctx, func(c context.Context, _ Correction) error {
		close(entered)
		<-c.Done()
		return c.Err()
	})
	id := r.Snapshot().RunID
	done := make(chan error, 1)
	go func() { _, err := r.Send(ctx, id, Correction{ID: "1"}); done <- err }()
	<-entered
	outcome, err := r.Send(ctx, id, Correction{ID: "2"})
	require.NoError(t, err)
	require.Equal(t, "not_accepted", outcome)
	require.Empty(t, r.Finish().RunID)
	require.ErrorIs(t, <-done, context.Canceled)
}
