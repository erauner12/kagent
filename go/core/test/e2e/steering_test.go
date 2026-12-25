package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	a2apb "github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"github.com/a2aproject/a2a-go/v2/a2apb/v1/pbconv"
	"github.com/google/uuid"
	"github.com/kagent-dev/mockllm"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	"github.com/kagent-dev/kagent/go/api/v1alpha3"
	"github.com/kagent-dev/kagent/go/core/test/e2efixture"
)

func TestSessionSteering(t *testing.T) {
	t.Parallel()
	forEachHarness(t, func(t *testing.T, h testHarness) {
		t.Parallel()
		t.Run("Given an active tool, when another prompt arrives, assert that ordinary sends remain busy", func(t *testing.T) {
			f := newSteeringFixture(t, h, false)
			task, _ := f.run(t, nil, func(_ *a2a.Task, _ string) {
				_, req := e2efixture.NewMessageRequest(t, f.marker)
				req.Tenant, req.Message.ContextId = f.tenant, f.sessionID
				_, err := f.client.SendMessage(f.ctx, req)
				require.Equal(t, codes.FailedPrecondition, status.Code(err))
			})
			f.checkDecision(t, task, 0)
		})
		t.Run("Given an active tool, when steered, assert that the next decision sees the correction once", func(t *testing.T) {
			f := newSteeringFixture(t, h, false)
			var receipt *apia2a.SteeringReceipt
			task, _ := f.run(t, nil, func(active *a2a.Task, run string) {
				receipt = f.correct(t, active, run, apia2a.SteeringAccepted)
			})
			require.Equal(t, receipt, apia2a.SteeringFromMetadata(task.Metadata).Latest)
			f.checkDecision(t, task, 1)
		})
		t.Run("Given a lost receipt, when reconnecting, assert that GetTask recovers it without resending", func(t *testing.T) {
			f := newSteeringFixture(t, h, false)
			task, _ := f.run(t, nil, func(active *a2a.Task, run string) {
				req := f.correction(t, active, run)
				// Simulate losing only the reply after the server accepted the RPC.
				conn := e2efixture.Conn(t, interactionTarget(t), grpc.WithUnaryInterceptor(dropSteeringReply))
				_, err := a2apb.NewA2AServiceClient(conn).SendMessage(f.ctx, req)
				require.Equal(t, status.Error(codes.Unavailable, "lost steering reply"), err)
				fresh := a2apb.NewA2AServiceClient(e2efixture.Conn(t, interactionTarget(t)))
				require.EventuallyWithT(t, func(c *assert.CollectT) {
					task, err := fresh.GetTask(f.ctx, &a2apb.GetTaskRequest{Tenant: f.tenant, Id: string(active.ID)})
					require.NoError(c, err)
					receipt := apia2a.SteeringFromMetadata(task.GetMetadata().AsMap()).Latest
					require.Equal(c, &apia2a.SteeringReceipt{RunID: run, CorrectionID: req.Message.MessageId, Outcome: apia2a.SteeringAccepted}, receipt)
				}, 10*time.Second, 100*time.Millisecond)
			})
			f.checkDecision(t, task, 1)
		})
		t.Run("Given approval resumed the same task, when steering its previous run, assert that the correction is rejected", func(t *testing.T) {
			f := newSteeringFixture(t, h, true)
			paused, old := f.run(t, nil, nil)
			require.Equal(t, a2a.TaskStateInputRequired, paused.Status.State)
			require.Zero(t, f.calls.Load())
			assertActorSuspended(t, f.interactionFixture)
			task, _ := f.run(t, paused, func(active *a2a.Task, run string) {
				require.Equal(t, paused.ID, active.ID)
				require.NotEqual(t, old, run)
				f.correct(t, active, old, apia2a.SteeringDeclined)
			})
			f.checkDecision(t, task, 0)
		})
		t.Run("Given an accepted correction, when canceled, assert that it cannot leak into the next task", func(t *testing.T) {
			f := newSteeringFixture(t, h, false)
			var receipt *apia2a.SteeringReceipt
			task, run := f.run(t, nil, func(active *a2a.Task, run string) {
				receipt = f.correct(t, active, run, apia2a.SteeringAccepted)
				req, err := pbconv.ToProtoCancelTaskRequest(&a2a.CancelTaskRequest{Tenant: f.tenant, ID: active.ID})
				require.NoError(t, err)
				canceled, err := f.client.CancelTask(f.ctx, req)
				require.NoError(t, err)
				require.Equal(t, string(active.ID), canceled.Id)
			})
			require.Equal(t, a2a.TaskStateCanceled, task.Status.State)
			require.Equal(t, receipt, apia2a.SteeringFromMetadata(task.Metadata).Latest)
			f.correct(t, task, run, apia2a.SteeringDeclined)
			before := len(f.model.Requests("", ""))
			_, _, next := f.send(t, "What is 2+2?")
			require.NotEqual(t, task.ID, next.ID)
			require.Equal(t, a2a.TaskStateCompleted, next.Status.State, e2efixture.TaskText(next))
			require.Contains(t, e2efixture.TaskText(next), "The answer is 4.")
			calls := f.model.Requests("", "")[before:]
			require.NotEmpty(t, calls)
			for _, call := range calls {
				require.NotContains(t, string(call.Body), f.marker)
			}
		})
	})
}

func dropSteeringReply(ctx context.Context, method string, req, reply any, conn *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	err := invoke(ctx, method, req, reply, conn, opts...)
	if err == nil && method == a2apb.A2AService_SendMessage_FullMethodName {
		return status.Error(codes.Unavailable, "lost steering reply")
	}
	return err
}

type steeringFixture struct {
	*interactionFixture
	model          *modelRecorder
	marker, result string
	calls          atomic.Int32
	entered        chan struct{}
	release        func()
	before         int
}

func newSteeringFixture(t *testing.T, h testHarness, approval bool) *steeringFixture {
	t.Helper()
	target := interactionTarget(t)
	held := make(chan struct{})
	f := &steeringFixture{
		marker: "correction-" + uuid.NewString(), result: "sum-" + uuid.NewString(), entered: make(chan struct{}),
		release: sync.OnceFunc(func() { close(held) }),
	}
	var requests atomic.Int32
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "steering", Version: "1"}, nil)
	type numbers struct {
		A int `json:"a"`
		B int `json:"b"`
	}
	mcpsdk.AddTool(server, &mcpsdk.Tool{Name: "add_numbers", Description: "Add two numbers"}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, n numbers) (*mcpsdk.CallToolResult, any, error) {
		if f.calls.Add(1) != 1 {
			return nil, nil, fmt.Errorf("duplicate add_numbers")
		}
		f.before = int(requests.Load())
		close(f.entered)
		if !approval {
			select {
			case <-held:
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: fmt.Sprintf("%d %s", n.A+n.B, f.result)}}}, nil, nil
	})
	mcpURL := startLocalMCPFixture(t, server)
	agent := e2efixture.CreateMCPAgent(t, e2efixture.KubeClient(t), e2efixture.MCPAgent{
		Runtime: h.runtime(), Harness: h.name, Labels: h.labels(), RequireApproval: approval,
		Server: &v1alpha3.RemoteMCPServer{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "steer-", Namespace: "kagent"},
			Spec:       v1alpha3.RemoteMCPServerSpec{Description: "Steering test", Protocol: v1alpha3.RemoteMCPServerProtocolStreamableHttp, URL: mcpURL},
		},
		StartModel: func(t *testing.T, cfg mockllm.Config) string {
			t.Helper()
			// Match user corrections as well as tool results. The recorder below
			// checks the actual model input independently of the scripted reply.
			raw, err := interactionMocks.ReadFile("mocks/invoke_agent.json")
			require.NoError(t, err)
			raw = bytes.ReplaceAll(raw, []byte("What is 3+3?"), []byte(f.marker))
			raw = bytes.ReplaceAll(raw, []byte("The answer is 6."), []byte("Correction received. The result is 8."))
			var extra mockllm.Config
			require.NoError(t, json.Unmarshal(raw, &extra))
			if responses := cfg.OpenAIResponse; len(responses) > 0 {
				require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf("%q", f.result)), &responses[len(responses)-1].Match.Input))
			}
			cfg.OpenAI = append(extra.OpenAI, cfg.OpenAI...)
			cfg.OpenAIResponse = append(extra.OpenAIResponse, cfg.OpenAIResponse...)
			cfg.Anthropic = append(extra.Anthropic, cfg.Anthropic...)
			f.model = startModelRecorder(t, mockLLMProxy(t, e2efixture.StartMockLLM(t, cfg)), func(body []byte) error {
				requests.Add(1)
				// A deferred tool can precede the resumed native run. Hold its
				// model response so the new run remains active for the stale send.
				if approval && bytes.Contains(body, []byte(f.result)) {
					select {
					case <-held:
					case <-t.Context().Done():
						return t.Context().Err()
					}
				}
				return nil
			})
			return f.model.URL
		},
	})
	f.interactionFixture = newInteractionFixtureForTemplate(t, h, target, agent.Name)
	f.ctx = metadata.AppendToOutgoingContext(f.ctx, strings.ToLower(a2a.SvcParamExtensions), apia2a.SteeringExtensionURI+","+apia2a.HITLExtensionURI)
	t.Cleanup(f.release)
	return f
}

func (f *steeringFixture) correction(t *testing.T, task *a2a.Task, run string) *a2apb.SendMessageRequest {
	t.Helper()
	req, err := pbconv.ToProtoSendMessageRequest(apia2a.NewSteeringRequest(task, run, uuid.NewString(), f.marker))
	require.NoError(t, err)
	req.Tenant = f.tenant
	return req
}

func (f *steeringFixture) correct(t *testing.T, task *a2a.Task, run, outcome string) *apia2a.SteeringReceipt {
	t.Helper()
	req := f.correction(t, task, run)
	response, err := f.client.SendMessage(f.ctx, req)
	require.NoError(t, err)
	reply, err := pbconv.FromProtoSendMessageResponse(response)
	require.NoError(t, err)
	require.IsType(t, &a2a.Message{}, reply)
	require.Equal(t, task.TaskInfo(), reply.TaskInfo())
	receipt := apia2a.SteeringFromMetadata(reply.Meta()).Latest
	require.Equal(t, &apia2a.SteeringReceipt{RunID: run, CorrectionID: req.Message.MessageId, Outcome: outcome}, receipt)
	return receipt
}

// Observe the public run ID and wait for a real tool call before taking action.
// The callback must finish (including the receipt) before the fixture releases.
func (f *steeringFixture) run(t *testing.T, paused *a2a.Task, act func(*a2a.Task, string)) (*a2a.Task, string) {
	t.Helper()
	_, req := e2efixture.NewMessageRequest(t, e2efixture.MCPPrompt)
	req.Message.ContextId = f.sessionID
	if paused != nil {
		approval, err := apia2a.ParseToolApprovalRequest(paused.Status.Message)
		require.NoError(t, err)
		require.NotNil(t, approval)
		require.Len(t, approval.Tools, 1)
		reply := a2a.NewMessageForTask(a2a.MessageRoleUser, paused, a2a.NewTextPart("Approved"))
		require.NoError(t, apia2a.AttachHITL(reply, apia2a.ToolApprovalResponse{Type: apia2a.HITLTypeToolApprovalResponse, Approvals: []apia2a.ToolApproval{{ID: approval.Tools[0].ID, Approved: true}}}))
		req, err = pbconv.ToProtoSendMessageRequest(&a2a.SendMessageRequest{Message: reply})
		require.NoError(t, err)
	}
	req.Tenant = f.tenant
	var id a2a.TaskID
	var run string
	var end a2a.TaskState
	for response, err := range sendStreamingMessageWithRetry(f.ctx, f.client, req) {
		require.NoError(t, err)
		require.Empty(t, end, "extra event after task stopped")
		event, err := pbconv.FromProtoStreamResponse(response)
		require.NoError(t, err)
		if id == "" {
			id = event.TaskInfo().TaskID
		}
		require.Equal(t, a2a.TaskInfo{TaskID: id, ContextID: f.contextID}, event.TaskInfo())
		if current := apia2a.SteeringFromMetadata(event.Meta()).RunID; current != "" && run == "" {
			run = current
			if act != nil {
				select {
				case <-f.entered:
				case <-time.After(time.Minute):
					t.Fatal("add_numbers did not start")
				}
				active := getTask(t, f.interactionFixture, id)
				require.Equal(t, run, apia2a.SteeringFromMetadata(active.Metadata).RunID)
				act(active, run)
				f.release()
			}
		}
		var state a2a.TaskState
		switch e := event.(type) {
		case *a2a.Task:
			state = e.Status.State
		case *a2a.TaskStatusUpdateEvent:
			state = e.Status.State
		}
		if state.Terminal() || state == a2a.TaskStateInputRequired {
			end = state
		}
	}
	task := getTask(t, f.interactionFixture, id)
	require.NotEmpty(t, run, "missing run ID, task: %s", e2efixture.TaskText(task))
	require.NotEmpty(t, end)
	require.Equal(t, end, task.Status.State)
	require.Empty(t, apia2a.SteeringFromMetadata(task.Metadata).RunID)
	return task, run
}

func (f *steeringFixture) checkDecision(t *testing.T, task *a2a.Task, markers int) {
	t.Helper()
	require.Equal(t, a2a.TaskStateCompleted, task.Status.State, e2efixture.TaskText(task))
	require.EqualValues(t, 1, f.calls.Load())
	assertTaskHistory(t, f.interactionFixture, task.ID)
	calls := f.model.Requests("", "")[f.before:]
	require.NotEmpty(t, calls)
	// Check the first decision after MCP starts. A correction on a later turn
	// or a scripted answer independent of the input cannot satisfy this.
	var input struct{ Messages, Input json.RawMessage }
	require.NoError(t, json.Unmarshal(calls[0].Body, &input))
	prompt := string(input.Messages) + string(input.Input)
	require.Contains(t, prompt, f.result)
	require.Equal(t, markers, strings.Count(prompt, f.marker), prompt)
}
