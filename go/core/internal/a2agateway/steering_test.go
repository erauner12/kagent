package a2agateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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

func TestSteeringHTTP(t *testing.T) {
	task := &a2a.Task{ID: "task", ContextID: gatewayTestID, Status: a2a.TaskStatus{State: a2a.TaskStateWorking}}
	apia2a.SteeringState{RunID: "active"}.Attach(task)
	store := &gatewayTestStore{session: gatewayTestSession(), task: task}
	authorizer := &gatewayTestAuthorizer{}
	runtime := &steeringRuntime{}
	handler := NewHTTPHandler(newTestGateway(store, authorizer, &gatewayTestDialer{client: gatewayTestClient(t, runtime)}, ""), httpTestAuthenticator{}, nil)
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "1", "method": "SendMessage", "params": apia2a.NewSteeringRequest(task, "active", "unique", "check FRA1")})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, HTTPPathPrefix+gatewayTestAgent, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer valid")
	req.Header.Set(a2a.SvcParamVersion, string(a2a.Version))
	req.Header.Set(a2a.SvcParamExtensions, apia2a.SteeringExtensionURI)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	require.Equal(t, http.StatusOK, res.Code)
	require.Contains(t, res.Body.String(), `"outcome":"accepted"`)
	require.Contains(t, res.Body.String(), `"correctionId":"unique"`)
	require.NotContains(t, res.Body.String(), "FRA1")
	require.Equal(t, auth.VerbUpdate, authorizer.verb)
	require.Equal(t, 1, runtime.sendCalls)
	require.Zero(t, store.reserveCalls)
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
