package relay

import (
	"errors"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRectifyClaudeThinkingSignatures(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantChanged bool
		want        string
	}{
		{
			name: "historical thinking removed, current tool loop thinking kept",
			body: `{"model":"claude-opus-5-5","max_tokens":10,"thinking":{"type":"adaptive"},"messages":[` +
				`{"role":"user","content":"task"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"old"},{"type":"tool_use","id":"t1","name":"ls","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"a.txt"}]},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"cur"},{"type":"tool_use","id":"t2","name":"cat","input":{"p":"a.txt"}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"hi","cache_control":{"type":"ephemeral"}}]}]}`,
			wantChanged: true,
			want: `{"model":"claude-opus-5-5","max_tokens":10,"thinking":{"type":"adaptive"},"messages":[` +
				`{"role":"user","content":"task"},` +
				`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"ls","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"a.txt"}]},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"cur"},{"type":"tool_use","id":"t2","name":"cat","input":{"p":"a.txt"}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t2","content":"hi","cache_control":{"type":"ephemeral"}}]}]}`,
		},
		{
			name: "duplicate signature in current turn deduplicated",
			body: `{"messages":[{"role":"user","content":"q"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"s1"},{"type":"thinking","thinking":"","signature":"s1"},{"type":"tool_use","id":"t1","name":"ls","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"x"}]}]}`,
			wantChanged: true,
			want: `{"messages":[{"role":"user","content":"q"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"s1"},{"type":"tool_use","id":"t1","name":"ls","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"x"}]}]}`,
		},
		{
			name: "previous plain turn thinking removed when conversation ends with new user text",
			body: `{"messages":[{"role":"user","content":"q1"},` +
				`{"role":"assistant","content":[{"type":"redacted_thinking","data":"xx"},{"type":"text","text":"a1"}]},` +
				`{"role":"user","content":[{"type":"text","text":"q2"}]}]}`,
			wantChanged: true,
			want: `{"messages":[{"role":"user","content":"q1"},` +
				`{"role":"assistant","content":[{"type":"text","text":"a1"}]},` +
				`{"role":"user","content":[{"type":"text","text":"q2"}]}]}`,
		},
		{
			name: "assistant message holding only thinking is dropped",
			body: `{"messages":[{"role":"user","content":"q1"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"s"}]},` +
				`{"role":"user","content":"q2"}]}`,
			wantChanged: true,
			want:        `{"messages":[{"role":"user","content":"q1"},{"role":"user","content":"q2"}]}`,
		},
		{
			name: "assistant prefill keeps its thinking",
			body: `{"messages":[{"role":"user","content":"q"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"s"},{"type":"text","text":"Sure"}]}]}`,
			wantChanged: false,
		},
		{
			name:        "no thinking blocks leaves body untouched",
			body:        `{"messages":[{"role":"user","content":"q"},{"role":"assistant","content":"a"},{"role":"user","content":"q2"}]}`,
			wantChanged: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, changed, err := rectifyClaudeThinkingSignatures([]byte(tt.body))
			require.NoError(t, err)
			assert.Equal(t, tt.wantChanged, changed)
			if tt.wantChanged {
				assert.JSONEq(t, tt.want, string(got))
			}
		})
	}
}

func TestIsClaudeThinkingSignatureError(t *testing.T) {
	upstream := func(status int, message string) *types.NewAPIError {
		return types.WithClaudeError(types.ClaudeError{Type: "invalid_request_error", Message: message}, status)
	}
	tests := []struct {
		name string
		err  *types.NewAPIError
		want bool
	}{
		{"invalid signature", upstream(http.StatusBadRequest, "messages.1.content.0: Invalid `signature` in `thinking` block"), true},
		{"duplicate signature", upstream(http.StatusBadRequest, "messages.3.content.0: duplicate `messages.3.content.0.signature` — the same signed thinking block appears more than once"), true},
		{"other 400", upstream(http.StatusBadRequest, "claude-opus-5-5 does not support forced tool_choice"), false},
		{"signature text on 500", upstream(http.StatusInternalServerError, "Invalid `signature` in `thinking` block"), false},
		{"local error", types.NewErrorWithStatusCode(errors.New("Invalid signature in thinking block"), types.ErrorCodeInvalidRequest, http.StatusBadRequest), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isClaudeThinkingSignatureError(tt.err))
		})
	}
}
