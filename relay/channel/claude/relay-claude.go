package claude

import (
	"cmp"
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/sjson"
)

func stopReasonClaude2OpenAI(reason string) string {
	return relayconvert.StopReasonClaudeToOpenAI(reason)
}

func maybeMarkClaudeRefusal(c *gin.Context, info *relaycommon.RelayInfo, stopReason string) {
	if c == nil {
		return
	}
	if strings.EqualFold(stopReason, "refusal") {
		info.PerformanceBusinessRejection = true
		common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "claude_stop_reason=refusal")
	}
}

func StreamResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.ChatCompletionsStreamResponse {
	return relayconvert.StreamResponseClaude2OpenAI(claudeResponse)
}

func ResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.OpenAITextResponse {
	return relayconvert.ResponseClaude2OpenAI(claudeResponse)
}

type ClaudeResponseInfo = relayconvert.ClaudeResponseInfo

func cacheCreationTokensForOpenAIUsage(usage *dto.Usage) int {
	if usage == nil {
		return 0
	}
	openAIUsage := relayconvert.UsageFromClaudeUsage(usage)
	if openAIUsage == nil {
		return 0
	}
	return openAIUsage.PromptTokens - usage.PromptTokens - usage.PromptTokensDetails.CachedTokens
}

func buildOpenAIStyleUsageFromClaudeUsage(usage *dto.Usage) dto.Usage {
	mapped := relayconvert.UsageFromClaudeUsage(usage)
	if mapped == nil {
		return dto.Usage{}
	}
	return *mapped
}

func claudeBillingUsage(usage *dto.ClaudeUsage) *dto.BillingUsage {
	if usage == nil {
		return nil
	}
	billing := dto.NewClaudeMessagesBillingUsage(usage)
	if billing != nil && usage.BillingUsage != nil {
		billing.Estimated = usage.BillingUsage.Estimated
		billing.AnthropicInputCacheNormalized = usage.BillingUsage.AnthropicInputCacheNormalized
	}
	return billing
}

func claudeBillingUsageFromSemanticUsage(usage *dto.Usage) *dto.BillingUsage {
	if usage == nil {
		return nil
	}
	claudeUsage := buildMessageDeltaPatchUsage(nil, &ClaudeResponseInfo{Usage: usage})
	return claudeBillingUsage(claudeUsage)
}

func setClaudeResponseBillingUsage(response *dto.ClaudeResponse) {
	if response == nil {
		return
	}
	if response.Usage != nil {
		normalized := response.Usage.BillingUsage != nil && response.Usage.BillingUsage.AnthropicInputCacheNormalized
		response.Usage.BillingUsage = claudeBillingUsage(response.Usage)
		if response.Usage.BillingUsage != nil {
			response.Usage.BillingUsage.AnthropicInputCacheNormalized = normalized
		}
	}
	if response.Message != nil && response.Message.Usage != nil {
		normalized := response.Message.Usage.BillingUsage != nil && response.Message.Usage.BillingUsage.AnthropicInputCacheNormalized
		response.Message.Usage.BillingUsage = claudeBillingUsage(response.Message.Usage)
		if response.Message.Usage.BillingUsage != nil {
			response.Message.Usage.BillingUsage.AnthropicInputCacheNormalized = normalized
		}
	}
}

func buildMessageDeltaPatchUsage(claudeResponse *dto.ClaudeResponse, claudeInfo *ClaudeResponseInfo) *dto.ClaudeUsage {
	return relayconvert.BuildMessageDeltaPatchUsage(claudeResponse, claudeInfo)
}

func shouldSkipClaudeMessageDeltaUsagePatch(info *relaycommon.RelayInfo) bool {
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled {
		return true
	}
	if info == nil {
		return false
	}
	return info.ChannelSetting.PassThroughBodyEnabled
}

func patchClaudeMessageDeltaUsageData(data string, usage *dto.ClaudeUsage) string {
	return relayconvert.PatchClaudeMessageDeltaUsageData(data, usage)
}

func normalizeAnthropicInputUsage(info *relaycommon.RelayInfo, response *dto.ClaudeResponse) bool {
	if info == nil || response == nil {
		return false
	}
	options := info.ConvOptions()
	if options == nil || !options.Claude.AnthropicInputIncludesCache {
		return false
	}

	normalized := false
	if response.Message != nil && hasAnthropicInputUsage(response.Message.Usage) {
		normalized = relayconvert.NormalizeAnthropicInputIncludesCache(response.Message.Usage) || normalized
	}
	if hasAnthropicInputUsage(response.Usage) {
		normalized = relayconvert.NormalizeAnthropicInputIncludesCache(response.Usage) || normalized
	}
	return normalized
}

func anthropicInputCacheCompatibilityEnabled(info *relaycommon.RelayInfo) bool {
	if info == nil {
		return false
	}
	options := info.ConvOptions()
	return options != nil && options.Claude.AnthropicInputIncludesCache
}

func hasAnthropicInputUsage(usage *dto.ClaudeUsage) bool {
	if usage == nil {
		return false
	}
	if usage.InputTokens != 0 || usage.CacheReadInputTokens != 0 || usage.CacheCreationInputTokens != 0 ||
		usage.ClaudeCacheCreation5mTokens != 0 || usage.ClaudeCacheCreation1hTokens != 0 {
		return true
	}
	return usage.CacheCreation != nil &&
		(usage.CacheCreation.Ephemeral5mInputTokens != 0 || usage.CacheCreation.Ephemeral1hInputTokens != 0)
}

func FormatClaudeResponseInfo(claudeResponse *dto.ClaudeResponse, oaiResponse *dto.ChatCompletionsStreamResponse, claudeInfo *ClaudeResponseInfo) bool {
	return relayconvert.FormatClaudeResponseInfo(claudeResponse, oaiResponse, claudeInfo)
}

func HandleStreamResponseData(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, data string) *types.NewAPIError {
	return handleStreamResponseData(c, info, claudeInfo, nil, nil, data)
}

func handleStreamResponseData(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, stopFilter *relayconvert.KimiK3ClaudeStreamStopFilter, thinkingFilter *relayconvert.KimiK3ClaudeStreamThinkingFilter, data string) *types.NewAPIError {
	var claudeResponse dto.ClaudeResponse
	err := common.UnmarshalJsonStr(data, &claudeResponse)
	if err != nil {
		common.SysLog(common.LogText("error unmarshalling stream response: %s", err.Error()))
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if claudeError := claudeResponse.GetClaudeError(); claudeError != nil && claudeError.Type != "" {
		return types.WithClaudeError(*claudeError, http.StatusInternalServerError)
	}
	if claudeResponse.Type == "message_start" && claudeResponse.Message != nil {
		info.ObserveResponseModel(claudeResponse.Message.Model)
	}
	if claudeResponse.StopReason != "" {
		maybeMarkClaudeRefusal(c, info, claudeResponse.StopReason)
	}
	if claudeResponse.Delta != nil && claudeResponse.Delta.StopReason != nil {
		maybeMarkClaudeRefusal(c, info, *claudeResponse.Delta.StopReason)
	}
	if claudeResponse.Type == "message_stop" {
		info.StreamStatus.MarkCompleted()
	}
	claudeInfo.PreserveNormalizedAnthropicBilling = anthropicInputCacheCompatibilityEnabled(info)
	usageNormalized := normalizeAnthropicInputUsage(info, &claudeResponse)
	if usageNormalized {
		setClaudeResponseBillingUsage(&claudeResponse)
	}
	for _, filteredResponse := range stopFilter.Filter(&claudeResponse) {
		unfilteredResponse := filteredResponse
		filteredResponse = thinkingFilter.Filter(unfilteredResponse)
		if filteredResponse == nil {
			FormatClaudeResponseInfo(unfilteredResponse, nil, claudeInfo)
			continue
		}
		eventData := data
		if usageNormalized || stopFilter != nil || thinkingFilter != nil {
			encoded, marshalErr := common.Marshal(filteredResponse)
			if marshalErr != nil {
				return types.NewError(marshalErr, types.ErrorCodeBadResponseBody)
			}
			eventData = string(encoded)
		}
		if filteredResponse.Type == "message_stop" && info != nil && info.StreamStatus != nil {
			info.StreamStatus.MarkProtocolEnd("message_stop")
		}
		if filteredResponse.StopReason != "" {
			maybeMarkClaudeRefusal(c, info, filteredResponse.StopReason)
		}
		if filteredResponse.Delta != nil && filteredResponse.Delta.StopReason != nil {
			maybeMarkClaudeRefusal(c, info, *filteredResponse.Delta.StopReason)
		}
		countClaudeStreamBillableTools(info, filteredResponse)
		if info.RelayFormat == types.RelayFormatClaude {
			FormatClaudeResponseInfo(filteredResponse, nil, claudeInfo)

			if filteredResponse.Type == "message_start" {
				// message_start, 获取usage
				if filteredResponse.Message != nil {
					info.UpstreamModelName = filteredResponse.Message.Model
					filteredResponse.Message.Model = info.DownstreamModelName(filteredResponse.Message.Model)
					if stopFilter != nil || filteredResponse.Message.Model != info.UpstreamModelName {
						encoded, marshalErr := common.Marshal(filteredResponse)
						if marshalErr != nil {
							return types.NewError(marshalErr, types.ErrorCodeBadResponseBody)
						}
						eventData = string(encoded)
					}
				}
			} else if filteredResponse.Type == "message_delta" {
				// 确保 message_delta 的 usage 包含完整的 input_tokens 和 cache 相关字段
				// 解决 AWS Bedrock 等上游返回的 message_delta 缺少这些字段的问题
				if !shouldSkipClaudeMessageDeltaUsagePatch(info) {
					eventData = patchClaudeMessageDeltaUsageData(eventData, buildMessageDeltaPatchUsage(filteredResponse, claudeInfo))
				}
			}
			if err := helper.ClaudeChunkData(c, *filteredResponse, eventData); err != nil {
				if helper.HandleStreamClientDisconnect(c, info, nil, err) {
					return nil
				}
				return types.NewError(err, types.ErrorCodeBadResponse)
			}
		} else if info.RelayFormat == types.RelayFormatOpenAI {
			state, err := claudeToChatStreamState(info)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}
			response, err := state.ConvertChunk(filteredResponse)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}

			if !FormatClaudeResponseInfo(filteredResponse, response, claudeInfo) {
				continue
			}
			if response == nil {
				continue
			}
			response.Model = info.DownstreamModelName(response.Model)

			err = helper.ObjectData(c, response)
			if err != nil {
				if helper.HandleStreamClientDisconnect(c, info, nil, err) {
					return nil
				}
				logger.LogError(c, common.LogText("send_stream_response_failed: %s", err.Error()))
				return types.NewError(err, types.ErrorCodeBadResponse)
			}
		} else if info.RelayFormat == types.RelayFormatGemini {
			state, err := claudeToGeminiStreamState(info)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}
			results, err := service.ConvertStreamResponseChunk(c, info, state, filteredResponse)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}
			if !FormatClaudeResponseInfo(&claudeResponse, nil, claudeInfo) {
				return nil
			}
			countClaudeStreamBillableTools(info, &claudeResponse)
			if sendErr := sendGeminiStreamResults(c, results); sendErr != nil {
				return sendErr
			}
		}
	}
	return nil
}

func claudeToChatStreamState(info *relaycommon.RelayInfo) (*relayconvert.ClaudeToChatStreamState, error) {
	if info != nil && info.ClaudeToChatStreamState != nil {
		state, ok := info.ClaudeToChatStreamState.(*relayconvert.ClaudeToChatStreamState)
		if !ok || state == nil {
			return nil, fmt.Errorf("invalid Claude-to-Chat stream state %T", info.ClaudeToChatStreamState)
		}
		return state, nil
	}

	state := relayconvert.NewClaudeToChatStreamState()
	if info != nil {
		info.ClaudeToChatStreamState = state
	}
	return state, nil
}

func claudeToGeminiStreamState(info *relaycommon.RelayInfo) (*relayconvert.ResponseStreamState, error) {
	if info != nil && info.ChatToGeminiStreamState != nil {
		state, ok := info.ChatToGeminiStreamState.(*relayconvert.ResponseStreamState)
		if !ok || state == nil {
			return nil, fmt.Errorf("invalid Claude-to-Gemini stream state %T", info.ChatToGeminiStreamState)
		}
		return state, nil
	}

	state, err := relayconvert.NewResponseStreamState(types.RelayFormatClaude, types.RelayFormatGemini, relayconvert.ResponseStreamOptions{})
	if err != nil {
		return nil, err
	}
	if info != nil {
		info.ChatToGeminiStreamState = state
	}
	return state, nil
}

func sendGeminiStreamResults(c *gin.Context, results []relayconvert.ResponseResult) *types.NewAPIError {
	for _, result := range results {
		geminiResponse, ok := result.Value.(*dto.GeminiChatResponse)
		if !ok {
			return types.NewError(fmt.Errorf("expected Gemini stream response, got %T", result.Value), types.ErrorCodeBadResponseBody)
		}
		if geminiResponse == nil {
			continue
		}
		data, err := common.Marshal(geminiResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		c.Render(-1, common.CustomEvent{Data: "data: " + string(data)})
		_ = helper.FlushWriter(c)
	}
	return nil
}

func countClaudeStreamBillableTools(info *relaycommon.RelayInfo, claudeResponse *dto.ClaudeResponse) {
	if claudeResponse == nil {
		return
	}
	if claudeResponse.Type == "content_block_start" && claudeResponse.ContentBlock != nil {
		countClaudeContentBlockTools(info, claudeResponse.ContentBlock)
	}
	if claudeResponse.Type == "message_delta" && claudeResponse.Usage != nil {
		// message_delta usage is cumulative, so the last report wins.
		recordClaudeServerToolUse(info, claudeResponse.Usage.ServerToolUse)
	}
}

// countClaudeContentBlockTools counts the billable tool calls of one content
// block. On a channel whose upstream prices search itself
// (WebSearchBillingKey), every web_search_tool_result that carries results
// bills one search: usage.server_tool_use replaces that count when reported,
// and it stands when a stream ends before message_delta.
func countClaudeContentBlockTools(info *relaycommon.RelayInfo, block *dto.ClaudeMediaMessage) {
	switch block.Type {
	case "tool_use":
		info.CountBillableToolCall(dto.BuildInCallToolUse, block.Name)
	case "web_search_tool_result":
		if _, delivered := block.Content.([]any); delivered && info.WebSearchBillingKey != "" {
			info.CountBillableToolCall(dto.BuildInCallWebSearchCall, "")
		}
	}
}

// recordClaudeServerToolUse bills the server tool requests Anthropic reports
// in usage.server_tool_use. Searches and fetches use the channel's own keys
// when its adaptor sets them; otherwise web_fetch, code_execution, and
// tool_search have no built-in price and bill only once an operator prices
// them.
func recordClaudeServerToolUse(info *relaycommon.RelayInfo, serverToolUse *dto.ClaudeServerToolUse) {
	if info == nil || serverToolUse == nil {
		return
	}
	for name, count := range map[string]int{
		cmp.Or(info.WebSearchBillingKey, dto.BuildInToolWebSearch): serverToolUse.WebSearchRequests,
		cmp.Or(info.WebFetchBillingKey, "web_fetch"):               serverToolUse.WebFetchRequests,
		"code_execution": serverToolUse.CodeExecutionRequests,
		"tool_search":    serverToolUse.ToolSearchRequests,
	} {
		if count > 0 {
			info.SetBillableToolCount(name, count)
		}
	}
}

func HandleStreamFinalResponse(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo) {
	_, usageEstimationEnabled := info.UsageEstimationSettings()
	// Claude input_tokens excludes cache reads and writes, so a fully cached
	// prompt reports zero input; the prompt is uncounted only when the total
	// with cache is zero as well. Zero output is uncounted only when content
	// was streamed, so a refusal before any output keeps its zeros.
	missingInputUsage := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage).PromptTokens == 0
	missingOutputUsage := claudeInfo.Usage.CompletionTokens == 0 && claudeInfo.ResponseText.Len() > 0
	if (missingInputUsage || missingOutputUsage || !claudeInfo.Done) && !usageEstimationEnabled {
		if common.DebugEnabled {
			common.SysLog(common.LogText("claude response usage is not complete, maybe upstream error"))
		}
		// 只补缺失字段，不整份覆盖——保留 message_start 已拿到的 cache 字段
		fallback := service.ResponseText2Usage(c, claudeInfo.ResponseText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		// Each tool_use block costs about 40 output tokens beyond its name and JSON
		// input (measured on Claude Haiku 4.5 and Sonnet 5 agent turns).
		fallback.CompletionTokens += claudeInfo.ToolUseCount * 40
		if missingOutputUsage ||
			(!claudeInfo.Done && fallback.CompletionTokens > claudeInfo.Usage.CompletionTokens) {
			claudeInfo.Usage.CompletionTokens = fallback.CompletionTokens
		}
		if missingInputUsage {
			claudeInfo.Usage.PromptTokens = fallback.PromptTokens
		}
		claudeInfo.Usage.TotalTokens = claudeInfo.Usage.PromptTokens + claudeInfo.Usage.CompletionTokens
		claudeInfo.Usage.Estimated = true
	}
	if claudeInfo.Usage != nil {
		claudeInfo.Usage.UsageSemantic = "anthropic"
	}
	relayconvert.FinalizeClaudeStreamBillingUsage(claudeInfo)
	if claudeInfo.Usage != nil && claudeInfo.Usage.BillingUsage == nil {
		claudeInfo.Usage.BillingUsage = claudeBillingUsageFromSemanticUsage(claudeInfo.Usage)
	}
	if claudeInfo.Usage != nil && claudeInfo.Usage.Estimated && claudeInfo.Usage.BillingUsage != nil {
		claudeInfo.Usage.BillingUsage.Estimated = true
	}

	if info.RelayFormat == types.RelayFormatClaude {
		//
	} else if info.RelayFormat == types.RelayFormatOpenAI {
		if claudeInfo.Usage != nil {
			openAIUsage := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
			claudeInfo.Usage = &openAIUsage
		}
		if info.ShouldIncludeUsage {
			usage := dto.Usage{}
			if claudeInfo.Usage != nil {
				usage = *claudeInfo.Usage
			}
			response := helper.GenerateFinalUsageResponse(claudeInfo.ResponseId, claudeInfo.Created, info.UpstreamModelName, usage)
			err := helper.ObjectData(c, response)
			if err != nil {
				common.SysLog(common.LogText("send final response failed: %s", err.Error()))
			}
		}
		helper.Done(c)
	} else if info.RelayFormat == types.RelayFormatGemini {
		state, err := claudeToGeminiStreamState(info)
		if err != nil {
			common.SysLog(common.LogText("error creating Gemini stream state: %s", err.Error()))
			return
		}
		results, err := service.FinalizeStreamResponse(c, info, state)
		if err != nil {
			common.SysLog(common.LogText("error finalizing Gemini stream response: %s", err.Error()))
			return
		}
		if sendErr := sendGeminiStreamResults(c, results); sendErr != nil {
			common.SysLog(common.LogText("send final Gemini stream response failed: %s", sendErr.Error()))
		}
	}
}

func ClaudeStreamHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	claudeInfo := &ClaudeResponseInfo{
		ResponseId:   helper.GetResponseID(c),
		Created:      common.GetTimestamp(),
		Model:        info.UpstreamModelName,
		ResponseText: strings.Builder{},
		Usage:        &dto.Usage{},
	}
	var err *types.NewAPIError
	var stopFilter *relayconvert.ClaudeStreamStopFilter
	var thinkingFilter *relayconvert.KimiK3ClaudeStreamThinkingFilter
	if info.IsOfficialCompatibility() {
		stopSequences := relayconvert.StopSequencesFromRequest(info.Request)
		if info.IsGLM53OfficialCompatibility() {
			stopFilter = relayconvert.NewGLM53ClaudeStreamStopFilter(stopSequences)
		} else {
			stopFilter = relayconvert.NewClaudeStreamStopFilter(stopSequences)
		}
		if info.KimiK3HideThinking {
			thinkingFilter = relayconvert.NewKimiK3ClaudeStreamThinkingFilter()
		}
	}
	info.RequireStreamProtocolEnd()
	streamRetryErr := helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		err = handleStreamResponseData(c, info, claudeInfo, stopFilter, thinkingFilter, data)
		if err != nil {
			sr.Stop(err)
		}
	})
	info.StreamStatus.RequireTerminal()
	if err != nil {
		return nil, err
	}
	if streamRetryErr != nil {
		return nil, streamRetryErr
	}
	if info.StreamStatus != nil && info.StreamStatus.IsClientGone() {
		if info.RelayFormat == types.RelayFormatOpenAI && claudeInfo.Usage != nil {
			openAIUsage := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
			return &openAIUsage, nil
		}
		return claudeInfo.Usage, nil
	}

	HandleStreamFinalResponse(c, info, claudeInfo)
	return claudeInfo.Usage, nil
}

func HandleClaudeResponseData(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, httpResp *http.Response, data []byte) *types.NewAPIError {
	var claudeResponse dto.ClaudeResponse
	err := common.Unmarshal(data, &claudeResponse)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if claudeError := claudeResponse.GetClaudeError(); claudeError != nil && claudeError.Type != "" {
		return types.WithClaudeError(*claudeError, http.StatusInternalServerError)
	}
	info.ObserveResponseModel(claudeResponse.Model)
	claudeInfo.PreserveNormalizedAnthropicBilling = anthropicInputCacheCompatibilityEnabled(info)
	usageNormalized := normalizeAnthropicInputUsage(info, &claudeResponse)
	if usageNormalized {
		setClaudeResponseBillingUsage(&claudeResponse)
	}
	originalTextContent := make([]string, len(claudeResponse.Content))
	for index := range claudeResponse.Content {
		originalTextContent[index] = claudeResponse.Content[index].GetText()
	}
	stopResponseFiltered := false
	if info.IsOfficialCompatibility() {
		stopSequences := relayconvert.StopSequencesFromRequest(info.Request)
		if info.IsGLM53OfficialCompatibility() {
			_, stopResponseFiltered = relayconvert.ApplyGLM53StopToClaudeResponse(&claudeResponse, stopSequences)
		} else {
			stopResponseFiltered = relayconvert.ApplyStopToClaudeResponse(&claudeResponse, stopSequences) != ""
		}
		if info.KimiK3HideThinking {
			relayconvert.HideKimiK3ClaudeThinking(&claudeResponse)
		}
	}
	claudeResponse.Model = info.DownstreamModelName(claudeResponse.Model)
	maybeMarkClaudeRefusal(c, info, claudeResponse.StopReason)
	if claudeInfo.Usage == nil {
		claudeInfo.Usage = &dto.Usage{}
	}
	if claudeResponse.Usage != nil {
		claudeInfo.Usage.PromptTokens = claudeResponse.Usage.InputTokens
		claudeInfo.Usage.CompletionTokens = claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.TotalTokens = claudeResponse.Usage.InputTokens + claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.UsageSemantic = "anthropic"
		claudeInfo.Usage.BillingUsage = claudeBillingUsage(claudeResponse.Usage)
		if !claudeInfo.PreserveNormalizedAnthropicBilling && claudeInfo.Usage.BillingUsage != nil {
			claudeInfo.Usage.BillingUsage.AnthropicInputCacheNormalized = false
		}
		claudeInfo.Usage.PromptTokensDetails.CachedTokens = claudeResponse.Usage.CacheReadInputTokens
		claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens = claudeResponse.Usage.CacheCreationInputTokens
		claudeInfo.Usage.ClaudeCacheCreation5mTokens = claudeResponse.Usage.GetCacheCreation5mTokens()
		claudeInfo.Usage.ClaudeCacheCreation1hTokens = claudeResponse.Usage.GetCacheCreation1hTokens()
	}
	var responseData []byte
	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		openaiResponse := ResponseClaude2OpenAI(&claudeResponse)
		openaiResponse.Model = info.DownstreamModelName(openaiResponse.Model)
		if claudeInfo.Usage != nil {
			openaiResponse.Usage = buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
		}
		responseData, err = common.Marshal(openaiResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatOpenAIResponses:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatOpenAIResponses, &claudeResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responsesResponse, ok := convertResult.Value.(*dto.OpenAIResponsesResponse)
		if !ok {
			return types.NewError(fmt.Errorf("expected OpenAI Responses response, got %T", convertResult.Value), types.ErrorCodeBadResponseBody)
		}
		if responseID := helper.GetResponseID(c); responseID != "" {
			responsesResponse.ID = responseID
		}
		responseData, err = common.Marshal(responsesResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatClaude:
		if usageNormalized || info.IsKimiK3OfficialCompatibility() || claudeResponse.Model != info.GetUpstreamModelName() {
			responseData, err = common.Marshal(claudeResponse)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}
		} else if stopResponseFiltered && info.IsGLM53OfficialCompatibility() {
			responseData = data
			for index := range claudeResponse.Content {
				text := claudeResponse.Content[index].GetText()
				if text == originalTextContent[index] {
					continue
				}
				responseData, err = sjson.SetBytes(responseData, fmt.Sprintf("content.%d.text", index), text)
				if err != nil {
					return types.NewError(err, types.ErrorCodeBadResponseBody)
				}
			}
		} else {
			responseData = data
		}
	case types.RelayFormatGemini:
		{
			convertResult, convertErr := service.ConvertResponse(c, info, types.RelayFormatGemini, &claudeResponse)
			if convertErr != nil {
				return types.NewError(convertErr, types.ErrorCodeBadResponseBody)
			}
			geminiResponse, ok := convertResult.Value.(*dto.GeminiChatResponse)
			if !ok {
				return types.NewError(fmt.Errorf("expected Gemini generateContent response, got %T", convertResult.Value), types.ErrorCodeBadResponseBody)
			}
			responseData, err = common.Marshal(geminiResponse)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}
		}
	}

	for i := range claudeResponse.Content {
		countClaudeContentBlockTools(info, &claudeResponse.Content[i])
	}
	if claudeResponse.Usage != nil {
		recordClaudeServerToolUse(info, claudeResponse.Usage.ServerToolUse)
	}
	service.IOCopyBytesGracefully(c, httpResp, responseData)
	return nil
}

func ClaudeHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	claudeInfo := &ClaudeResponseInfo{
		ResponseId:   helper.GetResponseID(c),
		Created:      common.GetTimestamp(),
		Model:        info.UpstreamModelName,
		ResponseText: strings.Builder{},
		Usage:        &dto.Usage{},
	}
	responseBody, err := info.ReadUsageResponseBody(resp)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	logger.LogDebug(c, "responseBody: %s", responseBody)
	handleErr := HandleClaudeResponseData(c, info, claudeInfo, resp, responseBody)
	if handleErr != nil {
		return nil, handleErr
	}
	if info.RelayFormat == types.RelayFormatOpenAI {
		if claudeInfo.Usage == nil {
			return nil, nil
		}
		openAIUsage := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
		return &openAIUsage, nil
	}
	return claudeInfo.Usage, nil
}
