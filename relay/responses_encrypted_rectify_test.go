package relay

import (
	"errors"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRectifyResponsesEncryptedContent(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantChanged bool
		want        string
	}{
		{
			name: "history reasoning items removed, messages and tool calls kept",
			body: `{"model":"gpt-6.2-astra","store":false,"input":[` +
				`{"type":"message","role":"system","content":[{"type":"input_text","text":"be brief"}]},` +
				`{"type":"message","role":"user","content":[{"type":"input_text","text":"list files"}]},` +
				`{"type":"reasoning","id":"rs_001","summary":[],"encrypted_content":"gAAA-old"},` +
				`{"type":"function_call","id":"fc_001","call_id":"call_1","name":"ls","arguments":"{}"},` +
				`{"type":"function_call_output","call_id":"call_1","output":"a.txt"},` +
				`{"type":"reasoning","id":"rs_002","summary":[],"encrypted_content":"gAAA-new"},` +
				`{"type":"message","role":"user","content":[{"type":"input_text","text":"now cat it"}]}]}`,
			wantChanged: true,
			want: `{"model":"gpt-6.2-astra","store":false,"input":[` +
				`{"type":"message","role":"system","content":[{"type":"input_text","text":"be brief"}]},` +
				`{"type":"message","role":"user","content":[{"type":"input_text","text":"list files"}]},` +
				`{"type":"function_call","id":"fc_001","call_id":"call_1","name":"ls","arguments":"{}"},` +
				`{"type":"function_call_output","call_id":"call_1","output":"a.txt"},` +
				`{"type":"message","role":"user","content":[{"type":"input_text","text":"now cat it"}]}]}`,
		},
		{
			name:        "no reasoning items leaves body untouched",
			body:        `{"model":"gpt-6.2-astra","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`,
			wantChanged: false,
		},
		{
			name:        "string input is not an item array",
			body:        `{"model":"gpt-6.2-astra","input":"hi"}`,
			wantChanged: false,
		},
		{
			name:        "only reasoning items returns unchanged",
			body:        `{"model":"gpt-6.2-astra","input":[{"type":"reasoning","id":"rs_001","encrypted_content":"gAAA"}]}`,
			wantChanged: false,
		},
		{
			name:        "request without input",
			body:        `{"model":"gpt-6.2-astra","previous_response_id":"resp_1"}`,
			wantChanged: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, changed, err := rectifyResponsesEncryptedContent([]byte(tt.body))
			require.NoError(t, err)
			assert.Equal(t, tt.wantChanged, changed)
			if tt.wantChanged {
				assert.JSONEq(t, tt.want, string(got))
			} else {
				assert.Nil(t, got)
			}
		})
	}
}

func TestIsResponsesEncryptedContentError(t *testing.T) {
	upstream := func(status int, message string) *types.NewAPIError {
		return types.WithOpenAIError(types.OpenAIError{Type: "invalid_request_error", Message: message}, status)
	}
	tests := []struct {
		name string
		err  *types.NewAPIError
		want bool
	}{
		{"nil", nil, false},
		{"verified failed", upstream(http.StatusBadRequest, "The encrypted content for item rs_0 could not be verified."), true},
		{"organization mismatch", upstream(http.StatusBadRequest, "Encrypted content organization_id did not match the target organization."), true},
		{"upstream wrapper text", upstream(http.StatusBadRequest, "Upstream encrypted content error (details redacted)"), true},
		{"other 400", upstream(http.StatusBadRequest, "invalid tools"), false},
		{"encrypted text on 500", upstream(http.StatusInternalServerError, "encrypted content boom"), false},
		{"local error", types.NewErrorWithStatusCode(errors.New("encrypted content boom"), types.ErrorCodeInvalidRequest, http.StatusBadRequest), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isResponsesEncryptedContentError(tt.err))
		})
	}
}
