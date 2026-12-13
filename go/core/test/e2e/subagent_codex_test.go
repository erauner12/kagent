package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/kagent-dev/mockllm"
)

// Codex assigns a thread ID to each spawn. The next model request carries
// that ID, so a static fixture cannot name the target of wait_agent.
func codexReviewModel(t *testing.T, p *reviewProbe) http.Handler {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/responses", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read Codex request: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		output, err := codexReviewOutput(p, body)
		if err != nil {
			t.Errorf("Codex delegation: %v", err)
			http.Error(w, "unexpected delegation", http.StatusBadRequest)
			return
		}
		// mockllm reads the namespace of a function call from its raw JSON.
		var mock mockllm.OpenAIResponseMock
		raw := fmt.Sprintf(`{"match":{"match_type":"contains","input":""},"response":{
			"object":"response","created_at":1,"model":"gpt-5.2-codex",
			"output":[%s],"tools":[],"usage":{"input_tokens":8,"output_tokens":3,"total_tokens":11}}}`, output)
		if err := json.Unmarshal([]byte(raw), &mock); err != nil {
			t.Errorf("decode Codex response fixture: %v", err)
			http.Error(w, "invalid response", http.StatusInternalServerError)
			return
		}
		mock.Response.ID = "resp_" + mock.Response.Output[0].ID
		r.Body = io.NopCloser(bytes.NewReader(body))
		mockllm.NewOpenAIResponseProvider([]mockllm.OpenAIResponseMock{mock}).Handle(w, r)
	})
	return mux
}

func codexReviewOutput(p *reviewProbe, body []byte) (string, error) {
	var request struct {
		Instructions string
		Input        []struct {
			Role, Type string
			Content    json.RawMessage
			CallID     string `json:"call_id"`
			Output     json.RawMessage
		}
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return "", fmt.Errorf("decode Responses input: %w", err)
	}
	child := strings.Contains(request.Instructions, reviewInstruction)
	var user string
	results := make(map[string]json.RawMessage)
	for _, item := range request.Input {
		switch item.Role {
		case "developer", "system":
			child = child || bytes.Contains(item.Content, []byte(reviewInstruction))
		case "user":
			user = string(item.Content)
		}
		if item.Type == "function_call_output" {
			if _, exists := results[item.CallID]; exists {
				return "", fmt.Errorf("duplicate output for %q", item.CallID)
			}
			results[item.CallID] = item.Output
		}
	}

	message := func(id, text string) string {
		return fmt.Sprintf(`{"id":"msg_%s","type":"message","status":"completed","role":"assistant",
			"content":[{"type":"output_text","text":%q,"annotations":[]}]}`, id, text)
	}
	if child {
		switch {
		case strings.Contains(user, reviewRequestA):
			return message("A", reviewReplyA), nil
		case strings.Contains(user, reviewRequestB):
			return message("B", reviewReplyB), nil
		default:
			return "", fmt.Errorf("reviewer did not receive its request")
		}
	}
	if len(results) == 0 {
		if strings.Contains(user, reviewSeed) {
			return message("seed", reviewSeedReply), nil
		}
		if !strings.Contains(user, reviewStart) {
			return "", fmt.Errorf("unexpected parent request")
		}
	}

	call := func(id, name, args string) string {
		return fmt.Sprintf(`{"id":"fc_%s","type":"function_call","status":"completed","call_id":%q,
			"namespace":"multi_agent_v1","name":%q,"arguments":%q}`, id, id, name, args)
	}
	threads := make(map[string]string)
	reviews := []struct{ key, request string }{{"A", reviewRequestA}, {"B", reviewRequestB}}
	if !p.pair {
		reviews = reviews[:1]
	}
	for _, review := range reviews {
		id := "spawn_" + review.key
		output, ok := results[id]
		if !ok {
			return call(id, "spawn_agent", fmt.Sprintf(`{"agent_type":"reviewer","message":%q}`, review.request)), nil
		}
		var spawn struct {
			ID string `json:"agent_id"`
		}
		if err := decodeCodexOutput(output, &spawn); err != nil {
			return "", fmt.Errorf("decode %s: %w", id, err)
		}
		if spawn.ID == "" || spawn.ID == threads["A"] {
			return "", fmt.Errorf("missing or reused thread ID for %s", id)
		}
		threads[review.key] = spawn.ID
	}
	// A wait may return just one finished thread. Ask for B first, then A,
	// and credit a result only on the turn in which it first appears.
	wait := func(key string) string {
		return call("wait_"+key, "wait_agent", fmt.Sprintf(`{"targets":[%q],"timeout_ms":15000}`, threads[key]))
	}
	key := "A"
	if p.pair && results["wait_A"] == nil {
		key = "B"
	}
	output, ok := results["wait_"+key]
	if !ok {
		return wait(key), nil
	}
	if err := observeCodexWait(p, key, threads[key], output); err != nil {
		return "", err
	}
	if key == "B" {
		return wait("A"), nil
	}
	return message("final", reviewFinal), nil
}

func observeCodexWait(p *reviewProbe, key, thread string, output json.RawMessage) error {
	var result struct {
		TimedOut bool `json:"timed_out"`
		Status   map[string]struct{ Completed, Errored string }
	}
	if err := decodeCodexOutput(output, &result); err != nil {
		return fmt.Errorf("decode wait for %s: %w", key, err)
	}
	status, ok := result.Status[thread]
	if result.TimedOut || !ok || len(result.Status) != 1 {
		return fmt.Errorf("wait did not settle the thread spawned for %s", key)
	}
	switch {
	case status.Completed != "" && status.Errored == "":
		p.received(key, status.Completed, false)
	case status.Errored != "" && status.Completed == "":
		p.received(key, status.Errored, true)
	default:
		return fmt.Errorf("missing or ambiguous terminal outcome for %s", key)
	}
	return nil
}

func decodeCodexOutput(raw json.RawMessage, dst any) error {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		raw = []byte(text)
	}
	return json.Unmarshal(raw, dst)
}
