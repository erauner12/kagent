package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/kagent-dev/mockllm"
	"github.com/openai/openai-go/v3"
)

func adkReviewModel(t *testing.T, p *reviewProbe) http.Handler {
	t.Helper()
	call := func(id, prompt string) openai.ChatCompletionMessageToolCallUnion {
		return openai.ChatCompletionMessageToolCallUnion{
			ID: id, Type: "function",
			Function: openai.ChatCompletionMessageFunctionToolCallFunction{
				Name: "reviewer", Arguments: fmt.Sprintf(`{"request":%q}`, prompt),
			},
		}
	}
	calls := []openai.ChatCompletionMessageToolCallUnion{call("A", reviewRequestA)}
	if p.pair {
		calls = append(calls, call("B", reviewRequestB))
	}
	rule := func(id, prompt, reply string, tools ...openai.ChatCompletionMessageToolCallUnion) mockllm.OpenAIMock {
		// mockllm compares the role before the SDK fills its JSON default.
		match := openai.UserMessage(prompt)
		match.OfUser.Role = "user"
		if prompt == "" {
			match = openai.ToolMessage("", "")
			match.OfTool.Role = "tool"
		}
		finish := "stop"
		if len(tools) > 0 {
			finish = "tool_calls"
		}
		return mockllm.OpenAIMock{
			Name:  id,
			Match: mockllm.OpenAIRequestMatch{MatchType: mockllm.MatchTypeContains, Message: match},
			Response: openai.ChatCompletion{
				ID: "chatcmpl-" + id, Object: "chat.completion", Model: "gpt-4.1-mini",
				Choices: []openai.ChatCompletionChoice{{
					FinishReason: finish,
					Message:      openai.ChatCompletionMessage{Role: "assistant", Content: reply, ToolCalls: tools},
				}},
			},
		}
	}
	provider := mockllm.NewOpenAIProvider([]mockllm.OpenAIMock{
		rule("seed", reviewSeed, reviewSeedReply),
		rule("delegate", reviewStart, "", calls...),
		rule("child_a", reviewRequestA, reviewReplyA),
		rule("child_b", reviewRequestB, reviewReplyB),
		rule("continue", "", reviewFinal),
	})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		var request openai.ChatCompletionNewParams
		if err := json.NewDecoder(io.TeeReader(r.Body, &body)).Decode(&request); err != nil {
			t.Errorf("decode ADK chat request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		// ADK merges replies in call order, even when B finishes first.
		for _, message := range request.Messages {
			if tool := message.OfTool; tool != nil {
				text := tool.Content.OfString.Value
				var failure struct {
					IsError bool `json:"isError"`
					Error   string
				}
				if json.Unmarshal([]byte(text), &failure) == nil && failure.IsError {
					p.received(tool.ToolCallID, failure.Error, true)
				} else {
					p.received(tool.ToolCallID, text, false)
				}
			}
		}
		r.Body = io.NopCloser(&body)
		provider.Handle(w, r)
	})
	return mux
}
