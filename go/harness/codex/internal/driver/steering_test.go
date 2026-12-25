package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kagent-dev/kagent/go/adk/pkg/steering"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

func TestCodexSteering(t *testing.T) {
	for _, tc := range []struct {
		name, response, outcome string
	}{
		{"Given a running turn, when Codex confirms its ID, assert that the correction is accepted", `"result":{"turnId":"turn-1"}`, apia2a.SteeringAccepted},
		{"Given a stale turn, when Codex refuses the correction, assert that it is declined", `"error":{"code":-32600,"message":"no active turn to steer"}`, apia2a.SteeringDeclined},
		{"Given a running turn, when Codex reports an internal error, assert that delivery remains unknown", `"error":{"code":-32603,"message":"internal error"}`, ""},
		{"Given a running turn, when Codex reports a different ID, assert that delivery remains unknown", `"result":{"turnId":"other"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			executable := filepath.Join(directory, "codex")
			capture := filepath.Join(directory, "steer")
			// Interleave a notification and an elicitation with the reply. A second
			// reader competing for frames would lose or reject one of these events.
			script := `#!/bin/sh
read initialize
echo '{"id":1,"result":{}}'
read initialized
read thread
echo '{"id":2,"result":{"thread":{"id":"thread-1"}}}'
read turn
echo '{"id":3,"result":{"turn":{"id":"turn-1"}}}'
read -r steer
printf '%s\n' "$steer" > "$CAPTURE"
id=$(printf '%s' "$steer" | sed 's/.*"id":\([^,]*\),.*/\1/')
echo '{"id":"steer:previous","result":{"turnId":"turn-1"}}'
echo '{"method":"item/agentMessage/delta","params":{"threadId":"thread-1","turnId":"turn-1","itemId":"text","delta":"working"}}'
echo '{"id":9,"method":"mcpServer/elicitation/request","params":{"threadId":"thread-1","turnId":"turn-1","serverName":"clock"}}'
read -r response
case "$response" in *'"id":9'*'"action":"decline"'*) ;; *) exit 1 ;; esac
printf '{"id":%s,%s}\n' "$id" "$REPLY"
echo '{"method":"turn/completed","params":{"threadId":"thread-1","turn":{"id":"turn-1","status":"completed"}}}'
while read ignored; do exit 1; done
`
			require.NoError(t, os.WriteFile(executable, []byte(script), 0o700))
			driver := NewProcessDriver(ProcessConfig{
				Executable: executable, Workspace: directory, MaxFrameBytes: 4096, MaxStderrBytes: 1024,
				Environment: append(os.Environ(), "CAPTURE="+capture, "REPLY="+tc.response), InterruptGrace: time.Second,
			})
			sink := &recordingSink{}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx, run := steering.Start(ctx, nil)
			done := make(chan error, 1)
			go func() {
				_, err := driver.Run(ctx, runtime.Turn{Prompt: "begin"}, sink)
				done <- err
			}()
			select {
			case <-run.Changes():
			case err := <-done:
				t.Fatalf("driver stopped before steering: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			runID := run.Snapshot().RunID
			require.NotEmpty(t, runID)
			outcome, err := run.Send(ctx, runID, steering.Correction{ID: "edit", Text: "use the second region"})
			if tc.outcome == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.outcome, outcome)
			require.NoError(t, <-done)
			require.Equal(t, "working", sink.text.String())
			require.Empty(t, run.Snapshot().RunID)
			frame, err := os.ReadFile(capture)
			require.NoError(t, err)
			var request rpcMessage
			require.NoError(t, json.Unmarshal(frame, &request))
			require.Equal(t, "turn/steer", request.Method)
			require.JSONEq(t, `{"threadId":"thread-1","expectedTurnId":"turn-1","clientUserMessageId":"edit","input":[{"type":"text","text":"use the second region"}]}`, string(request.Params))
		})
	}
}

func TestCodexInterruptDuringSteering(t *testing.T) {
	t.Run("Given a pending interruption, when a late steering receipt arrives first, assert that the interrupt still receives its reply", func(t *testing.T) {
		frames := `{"id":"steer:late","result":{"turnId":"turn-1"}}
{"id":4,"result":{}}
`
		client := newRPCClient(nopWriteCloser{Buffer: &bytes.Buffer{}}, strings.NewReader(frames), 4096)
		response, err := client.call(t.Context(), 4, "turn/interrupt", nil, nil)
		require.NoError(t, err)
		require.JSONEq(t, "{}", string(response))
	})
}
