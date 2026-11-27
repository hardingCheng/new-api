package relay

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/chatdump"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
)

func ClaudeHelper(c *gin.Context, info *relaycommon.RelayInfo) (newAPIError *types.NewAPIError) {

	info.InitChannelMeta(c)

	claudeReq, ok := info.Request.(*dto.ClaudeRequest)

	if !ok {
		return types.NewErrorWithStatusCode(fmt.Errorf("invalid request type, expected *dto.ClaudeRequest, got %T", info.Request), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}

	request, err := common.DeepCopy(claudeReq)
	if err != nil {
		return types.NewError(fmt.Errorf("failed to copy request to ClaudeRequest: %w", err), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}

	err = helper.ModelMappedHelper(c, info, request)
	if err != nil {
		return types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ApplyReasoningModelSuffix(c, info, request); err != nil {
		return newConvertRequestFailedError(c, info, err)
	}

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)

	// chatdump：根据上游模型名判定是否抓取
	dumpSession := chatdump.NewSessionForUser(request.Model, info.UserId)
	if dumpSession.Enabled() {
		dumpSession.SetMeta(map[string]any{
			"upstream_model": request.Model,
			"origin_model":   info.OriginModelName,
			"user_id":        info.UserId,
			"user_email":     info.UserEmail,
			"token_id":       info.TokenId,
			"channel_id":     info.ChannelId,
			"channel_type":   info.ChannelType,
			"relay_format":   string(info.RelayFormat),
			"stream":         info.IsStream || (request.Stream != nil && *request.Stream),
			"ip":             c.ClientIP(),
			"user_agent":     c.Request.UserAgent(),
			"request_path":   info.RequestURLPath,
			"client_headers": chatdump.ExtractClientHeaders(c.GetHeader),
		})
		c.Set("chatdump_session", dumpSession)
		defer dumpSession.Flush()
	}
	if info.ChannelSetting.SystemPrompt != "" {
		if request.System == nil {
			request.SetStringSystem(info.ChannelSetting.SystemPrompt)
		} else if info.ChannelSetting.SystemPromptOverride {
			common.SetContextKey(c, constant.ContextKeySystemPromptOverride, true)
			if request.IsStringSystem() {
				existing := strings.TrimSpace(request.GetStringSystem())
				if existing == "" {
					request.SetStringSystem(info.ChannelSetting.SystemPrompt)
				} else {
					request.SetStringSystem(info.ChannelSetting.SystemPrompt + "\n" + existing)
				}
			} else {
				systemContents := request.ParseSystem()
				newSystem := dto.ClaudeMediaMessage{Type: dto.ContentTypeText}
				newSystem.SetText(info.ChannelSetting.SystemPrompt)
				if len(systemContents) == 0 {
					request.System = []dto.ClaudeMediaMessage{newSystem}
				} else {
					request.System = append([]dto.ClaudeMediaMessage{newSystem}, systemContents...)
				}
			}
		}
	}

	if !model_setting.GetGlobalSettings().PassThroughRequestEnabled &&
		!info.ChannelSetting.PassThroughBodyEnabled &&
		service.ShouldChatCompletionsUseResponsesGlobal(info.ChannelId, info.ChannelType, info.OriginModelName) {
		usage, newApiErr := textRequestViaResponses(c, info, adaptor, request)
		if newApiErr != nil {
			return newApiErr
		}

		service.PostTextConsumeQuota(c, info, usage, nil)
		return nil
	}

	var requestBody io.Reader
	// 发给上游的请求体，上游报 thinking 签名错误时据此整流重发
	var outboundJSON []byte
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled || info.ChannelSetting.PassThroughBodyEnabled {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		if body, berr := storage.Bytes(); berr == nil {
			outboundJSON = body
			dumpSession.SetRequest(body)
		}
		requestBody = common.NewReplayableBodyReader(storage)
	} else {
		convertedRequest, err := adaptor.ConvertClaudeRequest(c, info, request)
		if err != nil {
			return newConvertRequestFailedError(c, info, err)
		}
		// thinking→reasoning_effort 桥接：见 relay/claude_thinking_bridge.go（默认关闭，按渠道开启）
		applyClaudeThinkingBridgeIfNeeded(info, request, convertedRequest)
		relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)
		jsonData, err := common.Marshal(convertedRequest)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}

		// remove disabled fields for Claude API
		jsonData, err = relaycommon.RemoveDisabledFields(jsonData, info.ChannelOtherSettings, info.ChannelSetting.PassThroughBodyEnabled)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}

		// apply param override
		if len(info.ParamOverride) > 0 {
			jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
			if err != nil {
				return newAPIErrorFromParamOverride(err)
			}
		}

		logger.LogDebug(c, "requestBody: %s", jsonData)
		dumpSession.SetRequest(jsonData)
		body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
		if err != nil {
			return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		defer closer.Close()
		outboundJSON = jsonData
		jsonData = nil
		requestBody = body
	}

	statusCodeMappingStr := c.GetString("status_code_mapping")
	var httpResp *http.Response
	resp, err := adaptor.DoRequest(c, info, requestBody)
	if err != nil {
		dumpSession.SetError("do_request_failed: " + err.Error())
		return types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}

	if resp != nil {
		httpResp = resp.(*http.Response)
		info.IsStream = info.IsStream || strings.HasPrefix(httpResp.Header.Get("Content-Type"), "text/event-stream")
		dumpSession.SetMeta(map[string]any{"stream": info.IsStream})
		if httpResp.StatusCode != http.StatusOK {
			newAPIError = service.RelayErrorHandler(c.Request.Context(), httpResp, false)
			if isClaudeThinkingSignatureError(newAPIError) && outboundJSON != nil {
				if rectified, changed, rerr := rectifyClaudeThinkingSignatures(outboundJSON); rerr == nil && changed {
					logger.LogWarn(c, fmt.Sprintf("thinking signature rejected by channel #%d, resending once without historical thinking blocks: %s", info.ChannelId, newAPIError.Error()))
					service.RequestPolicy(c).AddEvent(service.PolicyEvent{ChannelID: info.ChannelId, Status: newAPIError.StatusCode, ErrorSource: "upstream",
						Decision: service.PolicyDecision{Action: "retry", Reason: "thinking_signature_rectified", Source: "relay"}})
					dumpSession.SetMeta(map[string]any{"thinking_signature_rectified": true})
					dumpSession.SetRequest(rectified)
					retryBody, retryCloser, berr := relaycommon.NewOutboundJSONBody(rectified)
					if berr != nil {
						return types.NewError(berr, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
					}
					defer retryCloser.Close()
					resp, err = adaptor.DoRequest(c, info, retryBody)
					if err != nil {
						dumpSession.SetError("do_request_failed: " + err.Error())
						return types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
					}
					httpResp = resp.(*http.Response)
					info.IsStream = info.IsStream || strings.HasPrefix(httpResp.Header.Get("Content-Type"), "text/event-stream")
					newAPIError = nil
					if httpResp.StatusCode != http.StatusOK {
						newAPIError = service.RelayErrorHandler(c.Request.Context(), httpResp, false)
					}
				}
			}
		}
		if httpResp.StatusCode != http.StatusOK {
			// reset status code 重置状态码
			service.ResetStatusCode(newAPIError, statusCodeMappingStr)
			if newAPIError != nil {
				dumpSession.SetError(fmt.Sprintf("upstream_status=%d %s", httpResp.StatusCode, newAPIError.Error()))
			}
			return newAPIError
		}
	}

	usage, newAPIError := adaptor.DoResponse(c, httpResp, info)
	if newAPIError != nil {
		dumpSession.SetError("do_response_failed: " + newAPIError.Error())
		// reset status code 重置状态码
		service.ResetStatusCode(newAPIError, statusCodeMappingStr)
		return newAPIError
	}

	if u, ok := usage.(*dto.Usage); ok && u != nil {
		dumpSession.SetUsage(u)
	}

	service.PostTextConsumeQuota(c, info, usage.(*dto.Usage), nil)
	return nil
}
