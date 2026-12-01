package relay

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// isResponsesEncryptedContentError 判断上游 400 是否是回放的加密推理块校验失败：
// encrypted_content 在密码学上绑定生成它的上游 organization，客户端把上一家上游生成的
// reasoning item 回放到另一家上游时，上游无法验证，返回 400 invalid_encrypted_content
// 或 "The encrypted content ... could not be verified" 一类文案。
func isResponsesEncryptedContentError(err *types.NewAPIError) bool {
	if err == nil || err.StatusCode != http.StatusBadRequest || err.GetErrorType() == types.ErrorTypeNewAPIError {
		return false
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "invalid_encrypted_content") {
		return true
	}
	return strings.Contains(message, "encrypted") && strings.Contains(message, "content")
}

// responsesItemHead 只用来读 input 里每个 item 的 type。
type responsesItemHead struct {
	Type string `json:"type"`
}

// rectifyResponsesEncryptedContent 处理加密块校验失败的 /v1/responses 请求体：
//   - 只从 input 数组里去掉 type="reasoning" 的 item（rs_... + encrypted_content）；
//   - message、function_call、function_call_output、system 指令、工具 schema、参数一律不动；
//   - input 是字符串、没有 reasoning item、或去掉后数组为空时返回 changed=false。
//
// 去掉的只是本次请求里的一次性推理回放，上游下一轮仍会返回新的加密块；客户看到的效果
// 等同自己重试一次。
func rectifyResponsesEncryptedContent(body []byte) (rectified []byte, changed bool, err error) {
	var request map[string]json.RawMessage
	if err := common.Unmarshal(body, &request); err != nil {
		return nil, false, err
	}
	rawInput, ok := request["input"]
	if !ok {
		return nil, false, nil
	}
	var items []json.RawMessage
	if err := common.Unmarshal(rawInput, &items); err != nil {
		// input 可以是单个字符串（无 item 可处理）
		return nil, false, nil
	}
	kept := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		var head responsesItemHead
		_ = common.Unmarshal(item, &head)
		if head.Type == "reasoning" {
			changed = true
			continue
		}
		kept = append(kept, item)
	}
	if !changed || len(kept) == 0 {
		return nil, false, nil
	}
	newInput, err := common.Marshal(kept)
	if err != nil {
		return nil, false, err
	}
	request["input"] = newInput
	out, err := common.Marshal(request)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}
