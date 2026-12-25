package a2a

import (
	"context"
	"slices"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

const SteeringExtensionURI = "https://kagent.dev/extensions/steering/v1"

func SteeringExtension() a2a.AgentExtension {
	return a2a.AgentExtension{URI: SteeringExtensionURI, Description: "Correct an active task while its runtime advertises a run ID"}
}

// EnableSteering requires explicit negotiation, including on a resumed task.
func EnableSteering(ctx context.Context) bool {
	exts, ok := a2asrv.ExtensionsFrom(ctx)
	ext := SteeringExtension()
	if !ok || !exts.Requested(&ext) {
		return false
	}
	exts.Activate(&ext)
	return true
}

// SteeringState is a snapshot. A receipt can outlive the run it describes.
type SteeringState struct {
	RunID  string
	Latest *SteeringReceipt
}

type SteeringReceipt struct {
	RunID, CorrectionID, Outcome string
}

const (
	SteeringAccepted = "accepted"
	SteeringDeclined = "not_accepted"
	SteeringFailed   = "failed"
)

func (s SteeringState) Attach(m a2a.MetadataCarrier) {
	value := map[string]any{"runId": s.RunID}
	if r := s.Latest; r != nil {
		value["latest"] = map[string]any{"runId": r.RunID, "correctionId": r.CorrectionID, "outcome": r.Outcome}
	}
	m.SetMeta(SteeringExtensionURI, value)
}

func SteeringFromMetadata(metadata map[string]any) SteeringState {
	data, _ := metadata[SteeringExtensionURI].(map[string]any)
	var s SteeringState
	s.RunID, _ = data["runId"].(string)
	latest, _ := data["latest"].(map[string]any)
	var r SteeringReceipt
	r.RunID, _ = latest["runId"].(string)
	r.CorrectionID, _ = latest["correctionId"].(string)
	r.Outcome, _ = latest["outcome"].(string)
	if r.RunID != "" && r.CorrectionID != "" && (r.Outcome == SteeringAccepted || r.Outcome == SteeringDeclined || r.Outcome == SteeringFailed) {
		s.Latest = &r
	}
	return s
}

// NewSteeringRequest keeps steering separate from ordinary prompts and HITL replies.
func NewSteeringRequest(task *a2a.Task, runID, correctionID, text string) *a2a.SendMessageRequest {
	msg := a2a.NewMessageForTask(a2a.MessageRoleUser, task, a2a.NewTextPart(text))
	msg.ID = correctionID
	msg.Extensions = []string{SteeringExtensionURI}
	msg.SetMeta(SteeringExtensionURI, map[string]any{"runId": runID})
	return &a2a.SendMessageRequest{Message: msg}
}

// DeclaresSteering catches partial requests too. Invalid corrections must never
// reach normal admission, even if their extension list is missing.
func DeclaresSteering(req *a2a.SendMessageRequest) bool {
	if req == nil {
		return false
	}
	if _, ok := req.Metadata[SteeringExtensionURI]; ok {
		return true
	}
	m := req.Message
	if m == nil {
		return false
	}
	_, ok := m.Metadata[SteeringExtensionURI]
	return ok || slices.Contains(m.Extensions, SteeringExtensionURI)
}

func SteeringTarget(req *a2a.SendMessageRequest) (string, error) {
	if req == nil || req.Message == nil || len(req.Metadata) != 0 {
		return "", a2a.ErrInvalidParams
	}
	// Some SDKs serialize an empty configuration even when the caller omitted it.
	if c := req.Config; c != nil && (len(c.AcceptedOutputModes) != 0 || c.HistoryLength != nil || c.PushConfig != nil || c.ReturnImmediately) {
		return "", a2a.ErrInvalidParams
	}
	m := req.Message
	if m.Role != a2a.MessageRoleUser || len(m.ID) > 128 || strings.TrimSpace(m.ID) == "" || m.ContextID == "" || m.TaskID == "" ||
		len(m.ReferenceTasks) != 0 || len(m.Extensions) != 1 || m.Extensions[0] != SteeringExtensionURI ||
		len(m.Metadata) != 1 || len(m.Parts) != 1 || m.Parts[0] == nil || len(m.Parts[0].Metadata) > 0 || len(m.Parts[0].Text()) > 4096 || strings.TrimSpace(m.Parts[0].Text()) == "" {
		return "", a2a.ErrInvalidParams
	}
	target, _ := m.Metadata[SteeringExtensionURI].(map[string]any)
	run, _ := target["runId"].(string)
	if len(target) != 1 || run == "" {
		return "", a2a.ErrInvalidParams
	}
	return run, nil
}

func SteeringResponse(msg *a2a.Message, run, outcome string) *a2a.Message {
	reply := a2a.NewMessageForTask(a2a.MessageRoleAgent, msg, a2a.NewTextPart(outcome))
	reply.Extensions = []string{SteeringExtensionURI}
	SteeringState{Latest: &SteeringReceipt{RunID: run, CorrectionID: msg.ID, Outcome: outcome}}.Attach(reply)
	return reply
}
