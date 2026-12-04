package relay

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsNamespaceValidationError(t *testing.T) {
	tests := []struct {
		name string
		err  *types.NewAPIError
		want bool
	}{
		{
			name: "318 upstream 400 missing namespace",
			err: types.NewErrorWithStatusCode(
				fmt.Errorf("Missing namespace for function_call 'js'. It does not exist in the default namespace."),
				types.ErrorCodeBadResponse,
				http.StatusBadRequest,
			),
			want: true,
		},
		{
			name: "namespace wording but not 400",
			err: types.NewErrorWithStatusCode(
				fmt.Errorf("Missing namespace for function_call 'js'"),
				types.ErrorCodeBadResponse,
				http.StatusInternalServerError,
			),
			want: false,
		},
		{
			name: "400 without namespace wording",
			err: types.NewErrorWithStatusCode(
				fmt.Errorf("invalid request: model not found"),
				types.ErrorCodeBadResponse,
				http.StatusBadRequest,
			),
			want: false,
		},
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isNamespaceValidationError(tt.err))
		})
	}
}

func TestSummarizeNamespaceBody(t *testing.T) {
	body := []byte(`{
		"model": "gpt-6.2-sol",
		"input": [
			{"type": "message", "role": "user"},
			{"type": "function_call", "name": "js", "call_id": "call_1", "namespace": "mcp__cua_repl", "arguments": "{}"},
			{"type": "function_call", "name": "js", "call_id": "call_2", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "call_1"}
		],
		"tools": [
			{"type": "function", "name": "js", "namespace": "mcp__cua_repl"},
			{"type": "function", "name": "js_reset"}
		],
		"namespaces": {"mcp__cua_repl": {}}
	}`)

	sum := summarizeNamespaceBody(body)
	require.True(t, sum.Available)
	require.True(t, sum.Valid)
	assert.True(t, sum.ContainsNamespaceKey)
	assert.Equal(t, []string{"input", "model", "namespaces", "tools"}, sum.TopLevelKeys)
	require.Len(t, sum.InputItems, 4)
	assert.True(t, sum.InputItems[1].HasNamespace)
	assert.Equal(t, "mcp__cua_repl", sum.InputItems[1].Namespace)
	assert.Equal(t, "js", sum.InputItems[1].Name)
	assert.Equal(t, "call_1", sum.InputItems[1].CallID)
	assert.False(t, sum.InputItems[2].HasNamespace)
	require.Len(t, sum.Tools, 2)
	assert.True(t, sum.Tools[0].HasNamespace)
	assert.False(t, sum.Tools[1].HasNamespace)
}

func TestSummarizeNamespaceBodyEdgeCases(t *testing.T) {
	assert.False(t, summarizeNamespaceBody(nil).Available)

	invalid := summarizeNamespaceBody([]byte(`{"input": [`))
	assert.True(t, invalid.Available)
	assert.False(t, invalid.Valid)
	assert.NotEmpty(t, invalid.Raw)
}

func TestDumpNamespaceFailureWritesOnlyWhenEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	t.Setenv("NS_PROBE_DIR", dir)
	apiErr := types.NewErrorWithStatusCode(
		assert.AnError,
		types.ErrorCodeBadResponse,
		http.StatusBadRequest,
	)

	newContext := func() *gin.Context {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":[]}`))
		c.Set(common.RequestIdKey, "req-test")
		return c
	}
	info := &relaycommon.RelayInfo{
		ChannelMeta:     &relaycommon.ChannelMeta{ChannelId: 130},
		UserId:          201,
		UsingGroup:      "default",
		OriginModelName: "gpt-6.2-sol",
	}

	dumpNamespaceFailure(newContext(), info, []byte(`{"input":[]}`), apiErr)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "switch file absent: nothing may be written")

	require.NoError(t, os.WriteFile(filepath.Join(dir, namespaceProbeSwitchFile), nil, 0o600))

	for range namespaceProbeMaxCaptures + 5 {
		dumpNamespaceFailure(newContext(), info, []byte(`{"input":[]}`), apiErr)
	}
	entries, err = os.ReadDir(dir)
	require.NoError(t, err)
	captures := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			captures++
		}
	}
	assert.Equal(t, namespaceProbeMaxCaptures, captures, "rotation must cap the capture directory")

	var captured string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") {
			captured = filepath.Join(dir, entry.Name())
			break
		}
	}
	require.NotEmpty(t, captured)
	data, err := os.ReadFile(captured)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"channel_id":130`)
	assert.Contains(t, string(data), `"request_id":"req-test"`)
}
