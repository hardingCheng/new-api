package relay

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
)

// 临时诊断钩子：上游对 Responses 请求返回
// "Missing namespace for function_call ..." 400 时，落盘这一次的请求体，
// 用来判断 namespace 字段是在哪一跳丢掉的。默认关闭，只在 <dir>/on 文件
// 存在时记录；任何失败都只写日志，绝不影响给客户端的响应。
const (
	namespaceProbeDefaultDir  = "/data/ns-probe"
	namespaceProbeSwitchFile  = "on"
	namespaceProbeMaxCaptures = 20
	namespaceProbeMaxBodySize = 256 * 1024
	namespaceProbeFilePrefix  = "ns-"
)

func namespaceProbeDir() string {
	if dir := os.Getenv("NS_PROBE_DIR"); dir != "" {
		return dir
	}
	return namespaceProbeDefaultDir
}

func namespaceProbeEnabled() bool {
	info, err := os.Stat(filepath.Join(namespaceProbeDir(), namespaceProbeSwitchFile))
	return err == nil && !info.IsDir()
}

// isNamespaceValidationError 只认上游那张 400 错误：
// 状态码 400 且错误文案里带 namespace（"Missing namespace for function_call"）。
func isNamespaceValidationError(apiErr *types.NewAPIError) bool {
	if apiErr == nil || apiErr.StatusCode != 400 {
		return false
	}
	return strings.Contains(strings.ToLower(apiErr.Error()), "namespace")
}

type nsProbeItem struct {
	Type         string `json:"type,omitempty"`
	Name         string `json:"name,omitempty"`
	CallID       string `json:"call_id,omitempty"`
	HasNamespace bool   `json:"has_namespace"`
	Namespace    string `json:"namespace,omitempty"`
}

// nsProbeBody 是请求体的结构摘要：只看得到 namespace 在哪、哪些 item 带、
// 哪些不带，不展开业务内容。
type nsProbeBody struct {
	Available            bool          `json:"available"`
	Valid                bool          `json:"valid"`
	Size                 int           `json:"size"`
	Truncated            bool          `json:"truncated"`
	ContainsNamespaceKey bool          `json:"contains_namespace_key"`
	TopLevelKeys         []string      `json:"top_level_keys,omitempty"`
	InputItems           []nsProbeItem `json:"input_items,omitempty"`
	Tools                []nsProbeItem `json:"tools,omitempty"`
	Raw                  any           `json:"raw,omitempty"`
}

type nsProbeRecord struct {
	CapturedAt        string      `json:"captured_at"`
	RequestID         string      `json:"request_id"`
	UpstreamRequestID string      `json:"upstream_request_id"`
	ChannelID         int         `json:"channel_id"`
	Model             string      `json:"model"`
	OriginModel       string      `json:"origin_model"`
	UserID            int         `json:"user_id"`
	Group             string      `json:"group"`
	StatusCode        int         `json:"status_code"`
	Error             string      `json:"error"`
	Inbound           nsProbeBody `json:"inbound"`
	Outbound          nsProbeBody `json:"outbound"`
}

func summarizeNamespaceBody(body []byte) nsProbeBody {
	if len(body) == 0 {
		return nsProbeBody{Available: false}
	}
	sum := nsProbeBody{
		Available:            true,
		Size:                 len(body),
		ContainsNamespaceKey: strings.Contains(string(body), `"namespace"`),
	}
	if len(body) > namespaceProbeMaxBodySize {
		body = body[:namespaceProbeMaxBodySize]
		sum.Truncated = true
	}
	if !json.Valid(body) {
		sum.Raw = string(body)
		return sum
	}
	sum.Valid = true
	sum.Raw = json.RawMessage(body)

	var payload map[string]json.RawMessage
	if err := common.Unmarshal(body, &payload); err != nil {
		return sum
	}
	sum.TopLevelKeys = make([]string, 0, len(payload))
	for key := range payload {
		sum.TopLevelKeys = append(sum.TopLevelKeys, key)
	}
	slices.Sort(sum.TopLevelKeys)

	for _, key := range []string{"input", "tools"} {
		raw, ok := payload[key]
		if !ok {
			continue
		}
		var items []json.RawMessage
		if err := common.Unmarshal(raw, &items); err != nil {
			continue
		}
		for _, rawItem := range items {
			var fields map[string]json.RawMessage
			if err := common.Unmarshal(rawItem, &fields); err != nil {
				continue
			}
			item := nsProbeItem{}
			if value, ok := fields["type"]; ok {
				_ = common.Unmarshal(value, &item.Type)
			}
			if value, ok := fields["name"]; ok {
				_ = common.Unmarshal(value, &item.Name)
			}
			if value, ok := fields["call_id"]; ok {
				_ = common.Unmarshal(value, &item.CallID)
			}
			if value, ok := fields["namespace"]; ok {
				_ = common.Unmarshal(value, &item.Namespace)
				item.HasNamespace = item.Namespace != ""
			}
			if key == "input" {
				sum.InputItems = append(sum.InputItems, item)
			} else {
				sum.Tools = append(sum.Tools, item)
			}
		}
	}
	return sum
}

// dumpNamespaceFailure 记录一次 namespace 校验失败。它只读上下文、写一个文件，
// 不返回错误、不 panic、不改响应。
func dumpNamespaceFailure(c *gin.Context, info *relaycommon.RelayInfo, outboundJSON []byte, apiErr *types.NewAPIError) {
	defer func() {
		if r := recover(); r != nil {
			logger.LogWarn(c, fmt.Sprintf("namespace probe: recovered panic: %v", r))
		}
	}()
	if !namespaceProbeEnabled() || info == nil || apiErr == nil {
		return
	}

	dir := namespaceProbeDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		logger.LogWarn(c, fmt.Sprintf("namespace probe: mkdir %s failed: %v", dir, err))
		return
	}

	var inbound []byte
	if c != nil && c.Request != nil {
		if storage, err := common.GetBodyStorage(c); err == nil && storage != nil {
			inbound, _ = storage.Bytes()
		}
	}

	record := nsProbeRecord{
		CapturedAt:        time.Now().Format(time.RFC3339Nano),
		RequestID:         c.GetString(common.RequestIdKey),
		UpstreamRequestID: c.GetString(common.UpstreamRequestIdKey),
		ChannelID:         info.ChannelId,
		Model:             info.OriginModelName,
		OriginModel:       info.OriginModelName,
		UserID:            info.UserId,
		Group:             info.UsingGroup,
		StatusCode:        apiErr.StatusCode,
		Error:             apiErr.Error(),
		Inbound:           summarizeNamespaceBody(inbound),
		Outbound:          summarizeNamespaceBody(outboundJSON),
	}

	data, err := common.Marshal(record)
	if err != nil {
		logger.LogWarn(c, fmt.Sprintf("namespace probe: marshal failed: %v", err))
		return
	}

	pruneNamespaceProbeFiles(dir, namespaceProbeMaxCaptures-1)
	safeRequestID := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '-'
		}
	}, record.RequestID)
	if safeRequestID == "" {
		safeRequestID = "unknown"
	}
	name := fmt.Sprintf("%s%s-%s.json", namespaceProbeFilePrefix, time.Now().Format("20060102T150405.000000000"), safeRequestID)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		logger.LogWarn(c, fmt.Sprintf("namespace probe: write %s failed: %v", path, err))
		return
	}
	logger.LogWarn(c, fmt.Sprintf("namespace probe: captured channel #%d request %s -> %s", info.ChannelId, record.RequestID, path))
}

// pruneNamespaceProbeFiles 只保留最新的 keep 个本次探针文件（文件名带时间戳，
// 字典序即时间序），其余删除。
func pruneNamespaceProbeFiles(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, namespaceProbeFilePrefix) && strings.HasSuffix(name, ".json") {
			names = append(names, name)
		}
	}
	if len(names) <= keep {
		return
	}
	slices.Sort(names)
	for _, name := range names[:len(names)-keep] {
		_ = os.Remove(filepath.Join(dir, name))
	}
}
