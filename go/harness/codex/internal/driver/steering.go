package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/kagent-dev/kagent/go/adk/pkg/steering"
)

type steerParams struct {
	ThreadID       string      `json:"threadId"`
	ExpectedTurnID string      `json:"expectedTurnId"`
	MessageID      string      `json:"clientUserMessageId"`
	Input          []textInput `json:"input"`
}

type steerCall struct {
	id    json.RawMessage
	reply chan rpcMessage
}

// Numeric request IDs are reserved for startup and interruption. Demultiplex
// steering replies here so neither a pending approval nor a concurrent cancel
// can consume one in place of the interrupt acknowledgement.
func (c *rpcClient) routeSteerReply(msg rpcMessage) bool {
	if msg.Method != "" || !bytes.HasPrefix(msg.ID, []byte(`"steer:`)) {
		return false
	}
	if call := c.steering.Load(); call != nil && bytes.Equal(msg.ID, call.id) && c.steering.CompareAndSwap(call, nil) {
		call.reply <- msg
	}
	return true // Never let late or duplicate replies reach the turn reader.
}

func (s *processSession) steer(ctx context.Context, correction steering.Correction) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	// Run.Send permits a single in-flight correction per turn.
	call := &steerCall{id: json.RawMessage(`"steer:` + uuid.NewString() + `"`), reply: make(chan rpcMessage, 1)}
	s.client.steering.Store(call)
	defer s.client.steering.CompareAndSwap(call, nil)

	params := steerParams{
		ThreadID: s.translator.threadID, ExpectedTurnID: s.translator.turnID,
		MessageID: correction.ID, Input: []textInput{{Type: "text", Text: correction.Text}},
	}
	msg := rpcMessage{JSONRPC: "2.0", ID: call.id, Method: "turn/steer", Trace: traceContextFromContext(ctx)}
	if err := s.client.writeSteer(ctx, msg, params); err != nil {
		return err
	}

	select {
	case reply := <-call.reply:
		return checkSteerReply(reply, params.ExpectedTurnID)
	case <-ctx.Done():
		// A terminal event can close the run immediately after a valid reply.
		select {
		case reply := <-call.reply:
			return checkSteerReply(reply, params.ExpectedTurnID)
		default:
			return ctx.Err()
		}
	}
}

func checkSteerReply(reply rpcMessage, turnID string) error {
	if reply.Error != nil {
		// Only invalid requests, unknown methods and invalid parameters prove
		// refusal. An internal server error can follow a successful write.
		switch reply.Error.Code {
		case -32600, -32601, -32602:
			if len(reply.Result) == 0 {
				return steering.ErrRejected
			}
		}
		return fmt.Errorf("codex steering failed with RPC code %d", reply.Error.Code)
	}
	var result struct {
		TurnID string `json:"turnId"`
	}
	if json.Unmarshal(reply.Result, &result) != nil || result.TurnID != turnID {
		return fmt.Errorf("codex did not confirm steering the active turn")
	}
	return nil
}

func (c *rpcClient) writeSteer(ctx context.Context, msg rpcMessage, params steerParams) (err error) {
	if !c.writeMu.TryLock() {
		return steering.ErrRejected
	}
	defer c.writeMu.Unlock()
	// Keep a wedged subprocess from blocking cancellation behind a pipe write.
	pipe, ok := c.writer.(interface{ SetWriteDeadline(time.Time) error })
	if !ok || ctx.Err() != nil {
		return steering.ErrRejected
	}
	deadline, _ := ctx.Deadline()
	if err := pipe.SetWriteDeadline(deadline); err != nil {
		return fmt.Errorf("set Codex steering deadline: %w", err)
	}
	defer func() {
		if reset := pipe.SetWriteDeadline(time.Time{}); reset != nil && err == nil {
			err = fmt.Errorf("reset Codex steering deadline: %w", reset)
		}
	}()
	return c.writeLocked(msg, params)
}
