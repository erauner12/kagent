package a2a

import (
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"
)

func TestSteeringTarget(t *testing.T) {
	request := func() *a2a.SendMessageRequest {
		return NewSteeringRequest(&a2a.Task{ID: "task", ContextID: "session"}, "run", "correction", "check production")
	}
	run, err := SteeringTarget(request())
	require.NoError(t, err)
	require.Equal(t, "run", run)
	for name, edit := range map[string]func(*a2a.Message){
		"extension omitted": func(m *a2a.Message) { m.Extensions = nil },
		"no run":            func(m *a2a.Message) { m.Metadata = nil },
		"no task":           func(m *a2a.Message) { m.TaskID = "" },
		"no context":        func(m *a2a.Message) { m.ContextID = "" },
		"no correction":     func(m *a2a.Message) { m.ID = " " },
		"agent":             func(m *a2a.Message) { m.Role = a2a.MessageRoleAgent },
		"empty":             func(m *a2a.Message) { m.Parts[0] = a2a.NewTextPart(" ") },
		"too long":          func(m *a2a.Message) { m.Parts[0] = a2a.NewTextPart(strings.Repeat("x", 4097)) },
		"more parts":        func(m *a2a.Message) { m.Parts = append(m.Parts, a2a.NewTextPart("and staging")) },
	} {
		t.Run(name, func(t *testing.T) {
			req := request()
			edit(req.Message)
			require.True(t, DeclaresSteering(req))
			_, err := SteeringTarget(req)
			require.ErrorIs(t, err, a2a.ErrInvalidParams)
		})
	}
}

func TestSteeringSendConfiguration(t *testing.T) {
	task := &a2a.Task{ID: "task", ContextID: "session"}
	req := NewSteeringRequest(task, "run", "correction", "check production")
	req.Config = &a2a.SendMessageConfig{}
	run, err := SteeringTarget(req)
	require.NoError(t, err)
	require.Equal(t, "run", run)

	for name, config := range map[string]*a2a.SendMessageConfig{
		"output modes": {AcceptedOutputModes: []string{"text/plain"}},
		"push":         {PushConfig: &a2a.PushConfig{}},
		"history":      {HistoryLength: new(0)},
		"immediate":    {ReturnImmediately: true},
	} {
		t.Run(name, func(t *testing.T) {
			req.Config = config
			_, err := SteeringTarget(req)
			require.ErrorIs(t, err, a2a.ErrInvalidParams)
		})
	}
}
