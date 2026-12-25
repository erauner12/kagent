package a2agateway

import (
	"context"
	"errors"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/stretchr/testify/require"

	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	"github.com/kagent-dev/kagent/go/core/pkg/auth"
)

type steeringRuntime struct {
	gatewayTestRuntime
	lost bool
}

func (r *steeringRuntime) SendMessage(_ context.Context, _ a2aclient.ServiceParams, req *a2a.SendMessageRequest) (a2a.SendMessageResult, error) {
	r.sendCalls++
	if r.lost {
		return nil, errors.New("connection lost")
	}
	return apia2a.SteeringResponse(req.Message, "active", "accepted"), nil
}

func TestSteeringAcrossTransports(t *testing.T) {
	for _, protocol := range []a2a.TransportProtocol{a2a.TransportProtocolJSONRPC, a2a.TransportProtocolGRPC} {
		t.Run(string(protocol), func(t *testing.T) {
			task := &a2a.Task{ID: "task", ContextID: gatewayTestID, Status: a2a.TaskStatus{State: a2a.TaskStateWorking}}
			store := &gatewayTestStore{session: gatewayTestSession(), task: task}
			authorizer := &gatewayTestAuthorizer{}
			runtime := &steeringRuntime{}
			gateway := newTestGateway(store, authorizer, &gatewayTestDialer{client: gatewayTestClient(t, runtime)}, "")
			transport := newGatewayTestTransport(t, startCoreTestServer(t, gateway, &httpTestShares{sessionID: gatewayTestID}), protocol)
			params := a2aclient.ServiceParams{a2a.SvcParamVersion: {string(a2a.Version)}, "authorization": {"Bearer valid"}, a2a.SvcParamExtensions: {apia2a.SteeringExtensionURI}}
			request := func() *a2a.SendMessageRequest {
				req := apia2a.NewSteeringRequest(task, "active", "unique", "check production")
				req.Tenant = gatewayTestAgent
				return req
			}

			// A session on an older runtime has no marker, even if the card advertises support.
			reply, err := transport.SendMessage(t.Context(), params, request())
			require.NoError(t, err)
			require.Equal(t, apia2a.SteeringDeclined, apia2a.SteeringFromMetadata(reply.Meta()).Latest.Outcome)
			apia2a.SteeringState{RunID: "active"}.Attach(task)
			params["x-share-token"] = []string{"share"}
			_, err = transport.SendMessage(t.Context(), params, request())
			require.Error(t, err)
			delete(params, "x-share-token")
			mixed := request()
			mixed.Message.Extensions = append(mixed.Message.Extensions, apia2a.HITLExtensionURI)
			_, err = transport.SendMessage(t.Context(), params, mixed)
			require.Error(t, err)
			require.Zero(t, runtime.sendCalls)

			// The JavaScript SDK sends an empty configuration by default.
			correction := request()
			correction.Config = &a2a.SendMessageConfig{}
			reply, err = transport.SendMessage(t.Context(), params, correction)
			require.NoError(t, err)
			require.Equal(t, &apia2a.SteeringReceipt{RunID: "active", CorrectionID: "unique", Outcome: "accepted"}, apia2a.SteeringFromMetadata(reply.Meta()).Latest)
			require.Equal(t, auth.VerbUpdate, authorizer.verb)
			require.Equal(t, 1, runtime.sendCalls)
			require.Zero(t, store.reserveCalls)
		})
	}
}

func TestSteeringNeverBecomesAnOrdinarySend(t *testing.T) {
	task := &a2a.Task{ID: "task", ContextID: gatewayTestID, Status: a2a.TaskStatus{State: a2a.TaskStateWorking}}
	apia2a.SteeringState{RunID: "active"}.Attach(task)
	store := &gatewayTestStore{session: gatewayTestSession(), task: task}
	runtime := &steeringRuntime{lost: true}
	gateway := newTestGateway(store, &gatewayTestAuthorizer{}, &gatewayTestDialer{client: gatewayTestClient(t, runtime)}, "")
	ctx, _ := a2asrv.NewCallContext(gatewayTestContext(), a2asrv.NewServiceParams(map[string][]string{a2a.SvcParamExtensions: {apia2a.SteeringExtensionURI}}))
	request := func(run string) *a2a.SendMessageRequest {
		req := apia2a.NewSteeringRequest(task, run, "unique", "test")
		req.Tenant = gatewayTestAgent
		return req
	}
	_, err := gateway.SendMessage(gatewayTestContext(), request("active"))
	require.ErrorIs(t, err, a2a.ErrInvalidParams)
	_, err = gateway.SendMessage(auth.ShareContextTo(ctx, &auth.ShareContext{SessionID: gatewayTestID}), request("active"))
	require.ErrorIs(t, err, a2a.ErrUnauthorized)
	mixed := request("active")
	mixed.Message.Extensions = append(mixed.Message.Extensions, apia2a.HITLExtensionURI)
	_, err = gateway.SendMessage(ctx, mixed)
	require.ErrorIs(t, err, a2a.ErrInvalidParams)
	for _, err := range gateway.SendStreamingMessage(ctx, request("active")) {
		require.ErrorIs(t, err, a2a.ErrInvalidParams)
	}
	expired, err := gateway.SendMessage(ctx, request("old"))
	require.NoError(t, err)
	require.Equal(t, "not_accepted", apia2a.SteeringFromMetadata(expired.(*a2a.Message).Metadata).Latest.Outcome)
	require.Zero(t, runtime.sendCalls)
	_, err = gateway.SendMessage(ctx, request("active"))
	require.Error(t, err)
	require.Equal(t, 1, runtime.sendCalls)
	require.Zero(t, store.reserveCalls)
	require.Zero(t, store.revokeCalls)
	require.Zero(t, store.reverts)
}
