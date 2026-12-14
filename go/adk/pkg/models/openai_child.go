package models

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/openai/openai-go/v3"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/kagent-dev/kagent/go/adk/pkg/outputschema"
)

// WithChildOutput scopes validation to one AsTool child. Concurrent invocations
// share the immutable contract, never a response buffer.
func (m *OpenAIModel) WithChildOutput(contract *outputschema.ChildContract) *OpenAIModel {
	child := *m
	child.childOutput = contract
	return &child
}

// childCompletion keeps unvalidated answers out of the ADK event stream. The
// normal converter discards refusals and decodes function arguments into maps.
func (m *OpenAIModel) childCompletion(ctx context.Context, params openai.ChatCompletionNewParams, stream bool) (*model.LLMResponse, error) {
	var completion *openai.ChatCompletion
	var err error
	if stream {
		completion, err = m.collectChildStream(ctx, params)
	} else {
		completion, err = m.Client.Chat.Completions.New(ctx, params, openAIPassthroughOpts(ctx, m)...)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil || completion == nil || len(completion.Choices) != 1 {
		return nil, outputschema.ErrInvalidChildOutput
	}
	choice := completion.Choices[0]
	msg := choice.Message
	if choice.Index != 0 || msg.Refusal != "" || msg.FunctionCall.Name != "" {
		return nil, outputschema.ErrInvalidChildOutput
	}
	switch choice.FinishReason {
	case "stop":
		if len(msg.ToolCalls) != 0 {
			return nil, outputschema.ErrInvalidChildOutput
		}
		return m.childAnswer(msg.Content, completion.Usage)
	case "tool_calls":
		if len(msg.ToolCalls) == 0 {
			return nil, outputschema.ErrInvalidChildOutput
		}
		ids := make(map[string]bool, len(msg.ToolCalls))
		for _, call := range msg.ToolCalls {
			if call.Type != openAIToolTypeFunction || call.ID == "" || ids[call.ID] || call.Function.Name == "" {
				return nil, outputschema.ErrInvalidChildOutput
			}
			ids[call.ID] = true
			if !json.Valid([]byte(call.Function.Arguments)) {
				return nil, outputschema.ErrInvalidChildOutput
			}
		}
		// Preserve ordinary tool calls without emitting intermediate prose.
		completion.Choices[0].Message.Content = ""
		return chatCompletionToLLMResponse(completion), nil
	default:
		return nil, outputschema.ErrInvalidChildOutput
	}
}

func (m *OpenAIModel) childAnswer(raw string, usage openai.CompletionUsage) (*model.LLMResponse, error) {
	if err := m.childOutput.Validate(raw); err != nil {
		return nil, outputschema.ErrInvalidChildOutput
	}
	return &model.LLMResponse{
		Content:       genai.NewContentFromText(strings.TrimSpace(raw), genai.RoleModel),
		TurnComplete:  true,
		FinishReason:  genai.FinishReasonStop,
		UsageMetadata: chatUsageToGenai(usage),
	}, nil
}

// A child may stream even when the root runs without streaming. Keep the raw
// argument fragments until the provider finishes, including a usage-only tail.
func (m *OpenAIModel) collectChildStream(ctx context.Context, params openai.ChatCompletionNewParams) (*openai.ChatCompletion, error) {
	params.StreamOptions = openai.ChatCompletionStreamOptionsParam{IncludeUsage: openai.Bool(true)}
	stream := m.Client.Chat.Completions.NewStreaming(ctx, params, openAIPassthroughOpts(ctx, m)...)
	defer stream.Close()
	var acc openai.ChatCompletionAccumulator
	finished := false
	for stream.Next() {
		chunk := stream.Current()
		if len(chunk.Choices) > 0 {
			if finished || len(chunk.Choices) != 1 || chunk.Choices[0].Index != 0 || chunk.Choices[0].Delta.FunctionCall.Name != "" {
				return nil, outputschema.ErrInvalidChildOutput
			}
			finished = chunk.Choices[0].FinishReason != ""
		}
		if !acc.AddChunk(chunk) {
			return nil, outputschema.ErrInvalidChildOutput
		}
	}
	if stream.Err() != nil || !finished {
		return nil, outputschema.ErrInvalidChildOutput
	}
	return &acc.ChatCompletion, nil
}
