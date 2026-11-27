package relay

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// isClaudeThinkingSignatureError 判断上游 400 是否是历史 thinking 块签名校验失败：
// 签名不是这家上游签的(会话中途换过渠道)或同一个签名块被客户端重复回传。
func isClaudeThinkingSignatureError(err *types.NewAPIError) bool {
	if err == nil || err.StatusCode != http.StatusBadRequest || err.GetErrorType() == types.ErrorTypeNewAPIError {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "signature") && strings.Contains(message, "thinking")
}

type claudeContentBlockHead struct {
	Type      string `json:"type"`
	Signature string `json:"signature"`
}

// rectifyClaudeThinkingSignatures 处理签名校验失败的请求体，只动历史 thinking 块：
//   - 当前轮(请求以 assistant 预填结尾，或以回答该 assistant 工具调用的 tool_result 结尾)
//     的 assistant 消息必须原样保留 thinking 块，只去掉其中重复的签名块；
//   - 其余 assistant 消息里的 thinking / redacted_thinking 块全部去掉；
//     去掉后内容为空的 assistant 消息整条去掉(相邻同角色消息上游会自动合并)。
//
// 客户的文字、工具调用、工具结果、system、参数都不改。返回 changed=false 表示没有可处理的块。
func rectifyClaudeThinkingSignatures(body []byte) (rectified []byte, changed bool, err error) {
	var request map[string]json.RawMessage
	if err := common.Unmarshal(body, &request); err != nil {
		return nil, false, err
	}
	rawMessages, ok := request["messages"]
	if !ok {
		return nil, false, nil
	}
	var messages []map[string]json.RawMessage
	if err := common.Unmarshal(rawMessages, &messages); err != nil {
		return nil, false, err
	}

	roles := make([]string, len(messages))
	blocks := make([][]json.RawMessage, len(messages))
	for i, message := range messages {
		_ = common.Unmarshal(message["role"], &roles[i])
		var content []json.RawMessage
		if common.Unmarshal(message["content"], &content) == nil {
			blocks[i] = content
		}
	}

	current := currentTurnAssistantIndex(roles, blocks)
	kept := make([]map[string]json.RawMessage, 0, len(messages))
	for i, message := range messages {
		if roles[i] != "assistant" || blocks[i] == nil {
			kept = append(kept, message)
			continue
		}
		filtered := make([]json.RawMessage, 0, len(blocks[i]))
		seen := map[string]bool{}
		for _, block := range blocks[i] {
			var head claudeContentBlockHead
			_ = common.Unmarshal(block, &head)
			isThinking := head.Type == "thinking" || head.Type == "redacted_thinking"
			if !isThinking {
				filtered = append(filtered, block)
				continue
			}
			if i != current {
				changed = true
				continue
			}
			if head.Signature != "" && seen[head.Signature] {
				changed = true
				continue
			}
			seen[head.Signature] = true
			filtered = append(filtered, block)
		}
		if len(filtered) == len(blocks[i]) {
			kept = append(kept, message)
			continue
		}
		if len(filtered) == 0 {
			continue
		}
		content, err := common.Marshal(filtered)
		if err != nil {
			return nil, false, err
		}
		message["content"] = content
		kept = append(kept, message)
	}
	if !changed {
		return nil, false, nil
	}
	if request["messages"], err = common.Marshal(kept); err != nil {
		return nil, false, err
	}
	if rectified, err = common.Marshal(request); err != nil {
		return nil, false, err
	}
	return rectified, true, nil
}

// currentTurnAssistantIndex 返回上游要求原样回传 thinking 的 assistant 消息下标，没有则 -1。
func currentTurnAssistantIndex(roles []string, blocks [][]json.RawMessage) int {
	last := len(roles) - 1
	if last < 0 {
		return -1
	}
	if roles[last] == "assistant" {
		return last
	}
	if last < 1 || roles[last] != "user" || roles[last-1] != "assistant" {
		return -1
	}
	for _, block := range blocks[last] {
		var head claudeContentBlockHead
		if common.Unmarshal(block, &head) == nil && head.Type == "tool_result" {
			return last - 1
		}
	}
	return -1
}
