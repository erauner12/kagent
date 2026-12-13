package e2e_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/kagent-dev/mockllm"
)

const (
	claudeReviewA = "toolu_review_A"
	claudeReviewB = "toolu_review_B"
)

func claudeReviewModel(t *testing.T, p *reviewProbe) http.Handler {
	t.Helper()
	// Both calls belong to one assistant message. A background Agent returns
	// a launch notification in place of the review.
	call := func(id, prompt string) anthropic.ContentBlockUnion {
		t.Helper()
		input, err := json.Marshal(struct {
			Description string `json:"description"`
			Prompt      string `json:"prompt"`
			Agent       string `json:"subagent_type"`
			Background  bool   `json:"run_in_background"`
		}{"Review the request", prompt, "reviewer", false})
		if err != nil {
			t.Fatalf("encode Claude reviewer call: %v", err)
		}
		return anthropic.ContentBlockUnion{Type: "tool_use", ID: id, Name: "Agent", Input: input}
	}
	calls := []anthropic.ContentBlockUnion{call(claudeReviewA, reviewRequestA)}
	if p.pair {
		calls = append(calls, call(claudeReviewB, reviewRequestB))
	}
	text := func(reply string) anthropic.ContentBlockUnion {
		return anthropic.ContentBlockUnion{Type: "text", Text: reply}
	}
	rule := func(name string, match anthropic.ContentBlockParamUnion, blocks ...anthropic.ContentBlockUnion) mockllm.AnthropicMock {
		stop := anthropic.StopReasonEndTurn
		if blocks[0].Type == "tool_use" {
			stop = anthropic.StopReasonToolUse
		}
		return mockllm.AnthropicMock{
			Name:  name,
			Match: mockllm.AnthropicRequestMatch{MatchType: mockllm.MatchTypeContains, Message: anthropic.NewUserMessage(match)},
			Response: anthropic.Message{
				ID: "msg_" + name, Type: "message", Role: "assistant", Model: "claude-sonnet-4-5",
				Content: blocks, StopReason: stop, Usage: anthropic.Usage{InputTokens: 10, OutputTokens: 4},
			},
		}
	}
	provider := mockllm.NewAnthropicProvider([]mockllm.AnthropicMock{
		rule("seed", anthropic.NewTextBlock(reviewSeed), text(reviewSeedReply)),
		rule("delegate", anthropic.NewTextBlock(reviewStart), calls...),
		rule("child_a", anthropic.NewTextBlock(reviewRequestA), text(reviewReplyA)),
		rule("child_b", anthropic.NewTextBlock(reviewRequestB), text(reviewReplyB)),
		rule("continue", anthropic.NewToolResultBlock(claudeReviewA, "", false), text(reviewFinal)),
		rule("auxiliary", anthropic.NewTextBlock(""), text("OK")),
	})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// mockllm matches a tool_result by ID alone. Inspect what the parent
		// actually received, including the status of each sibling.
		observeClaudeReviews(t, p, body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		provider.Handle(w, r)
	})
	return mux
}

func observeClaudeReviews(t *testing.T, p *reviewProbe, body []byte) {
	t.Helper()
	var request struct {
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
	}
	if err := json.Unmarshal(body, &request); err != nil || len(request.Messages) == 0 {
		t.Errorf("expected a Claude messages request: %v", err)
		return
	}
	last := request.Messages[len(request.Messages)-1]
	if last.Role != "user" || !bytes.Contains(last.Content, []byte(`"tool_result"`)) {
		return
	}
	var blocks []struct {
		Type      string
		ToolUseID string `json:"tool_use_id"`
		IsError   bool   `json:"is_error"`
		Content   json.RawMessage
	}
	if err := json.Unmarshal(last.Content, &blocks); err != nil {
		t.Errorf("decode Claude tool results: %v", err)
		return
	}
	for _, block := range blocks {
		if block.Type != "tool_result" {
			continue
		}
		// Anthropic permits both a string and a sequence of content blocks.
		var reply string
		if json.Unmarshal(block.Content, &reply) != nil {
			var parts []struct{ Type, Text string }
			if err := json.Unmarshal(block.Content, &parts); err != nil {
				t.Errorf("decode Claude tool result %q: %v", block.ToolUseID, err)
				continue
			}
			var lines []string
			for _, part := range parts {
				if part.Type == "text" {
					lines = append(lines, part.Text)
				}
			}
			reply = strings.Join(lines, "\n")
		}
		switch block.ToolUseID {
		case claudeReviewA:
			p.received("A", reply, block.IsError)
		case claudeReviewB:
			p.received("B", reply, block.IsError)
		default:
			t.Errorf("unknown Claude tool result %q", block.ToolUseID)
		}
	}
}
