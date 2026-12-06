package relay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSimulatedCacheWriteSettlementAndWireUsage(t *testing.T) {
	redisServer := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: redisServer.Addr(), MaxRetries: -1})
	oldRedis, oldRedisEnabled := common.RDB, common.RedisEnabled
	oldBatch, oldLog := common.BatchUpdateEnabled, common.LogConsumeEnabled
	common.RDB, common.RedisEnabled = client, true
	common.BatchUpdateEnabled, common.LogConsumeEnabled = true, false
	t.Cleanup(func() {
		common.RDB, common.RedisEnabled = oldRedis, oldRedisEnabled
		common.BatchUpdateEnabled, common.LogConsumeEnabled = oldBatch, oldLog
		_ = client.Close()
	})

	chatInput := `{"messages":[{"role":"user","content":"` + strings.Repeat("red green blue yellow ", 256) + `"}]}`
	responsesInput := `{"input":"` + strings.Repeat("red green blue yellow ", 256) + `"}`
	chatUsage := `{"choices":[],"usage":{"prompt_tokens":300,"completion_tokens":10,"total_tokens":310}}`
	responsesUsage := `{"status":"completed","usage":{"input_tokens":300,"output_tokens":10,"total_tokens":310}}`
	claudeUsage := `{"type":"message","usage":{"input_tokens":300,"output_tokens":10}}`

	for i, tc := range []struct {
		name, request, response, writePath, hitPath, totalPath string
		format                                                 types.RelayFormat
		mode                                                   int
		stream                                                 bool
	}{
		{"chat JSON", chatInput, chatUsage, "usage.prompt_tokens_details.cache_write_tokens", "usage.prompt_tokens_details.cached_tokens", "usage.prompt_tokens", types.RelayFormatOpenAI, relayconstant.RelayModeChatCompletions, false},
		{"chat SSE", chatInput, "data: " + chatUsage + "\n\ndata: [DONE]\n\n", "usage.prompt_tokens_details.cache_write_tokens", "usage.prompt_tokens_details.cached_tokens", "usage.prompt_tokens", types.RelayFormatOpenAI, relayconstant.RelayModeChatCompletions, true},
		{"responses JSON", responsesInput, responsesUsage, "usage.input_tokens_details.cache_write_tokens", "usage.input_tokens_details.cached_tokens", "usage.input_tokens", types.RelayFormatOpenAIResponses, relayconstant.RelayModeResponses, false},
		{"responses SSE", responsesInput, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + responsesUsage + "}\n\n", "response.usage.input_tokens_details.cache_write_tokens", "response.usage.input_tokens_details.cached_tokens", "response.usage.input_tokens", types.RelayFormatOpenAIResponses, relayconstant.RelayModeResponses, true},
		{"messages JSON", chatInput, claudeUsage, "usage.cache_creation.ephemeral_1h_input_tokens", "usage.cache_read_input_tokens", "usage.input_tokens", types.RelayFormatClaude, 0, false},
		{"messages SSE", chatInput, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":300,\"output_tokens\":10}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", "usage.cache_creation.ephemeral_1h_input_tokens", "usage.cache_read_input_tokens", "usage.input_tokens", types.RelayFormatClaude, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, call := range []struct {
				countHits, interrupted, showUsage bool
				requestedTTL, writes, hits, quota int
			}{
				{false, true, true, 3600, 0, 0, 350},
				{false, false, true, 3600, 256, 0, 606},
				{false, false, true, 300, 0, 0, 350},
				{true, false, true, 300, 0, 256, 120},
				{true, false, false, 300, 0, 256, 120},
			} {
				if !tc.stream && call.interrupted {
					continue
				}
				response := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(response)
				c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
				settler := &recordedSettlement{}
				settings := dto.SimulatedModelCacheSettings{WriteBilling: true, CountWriteCacheHits: call.countHits}
				info := &relaycommon.RelayInfo{
					RelayFormat: tc.format, RelayMode: tc.mode, IsStream: tc.stream, ShouldIncludeUsage: call.showUsage,
					OriginModelName: "kimi-k3.1-pro", UserId: i + 1, UsingGroup: "default", Billing: settler,
					ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 11, UpstreamModelName: "kimi-k3.1-pro",
						ChannelOtherSettings: dto.ChannelOtherSettings{SimulatedModelCache: &settings}},
				}
				_, err := helper.ModelPriceHelper(c, info, 300, &types.TokenCountMeta{})
				require.NoError(t, err)
				require.NotNil(t, info.TieredBillingSnapshot)
				recorder := newChannelOutputRecorder(c.Writer, info, false, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
				recorder.cacheWrite = service.PrepareSimulatedCacheWrite(tc.format, info.UpstreamModelName, []byte(tc.request), settings, call.requestedTTL)
				wire := tc.response
				if tc.stream && tc.format == types.RelayFormatOpenAI && !call.showUsage {
					wire = "data: [DONE]\n\n"
				}
				if call.interrupted {
					info.StreamStatus = relaycommon.NewStreamStatus()
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, io.ErrUnexpectedEOF)
				}
				_, err = recorder.WriteString(wire)
				require.NoError(t, err)
				usage := &dto.Usage{PromptTokens: 300, CompletionTokens: 10, TotalTokens: 310, UpstreamInputReported: true}
				require.Nil(t, recorder.finish(c, info, usage))
				service.PostTextConsumeQuota(c, info, usage, nil)
				logged, ok := common.GetContextKeyType[*model.RecordConsumeLogParams](c, constant.ContextKeyConsumeLog)
				require.True(t, ok)
				if call.interrupted {
					assert.False(t, info.SimulatedCacheWriteSettled)
					assert.Equal(t, "stream_interrupted", info.SimulatedCacheWriteAudit["bypass_reason"])
					continue
				}
				assert.Equal(t, []int{call.quota}, settler.settled)
				assert.Equal(t, call.quota, logged.Quota)
				assert.EqualValues(t, call.writes, gjson.Get(logged.Other.JSONString(), "cache_creation_tokens_1h").Int())
				if !call.showUsage && tc.stream && tc.format == types.RelayFormatOpenAI {
					assert.Equal(t, "data: [DONE]\n\n", response.Body.String())
					continue
				}
				payload := response.Body.Bytes()
				if tc.stream {
					payload, ok = simulatedModelCacheSSEData(splitSimulatedModelCacheSSEChunks(payload)[0])
					require.True(t, ok)
				}
				assert.EqualValues(t, call.writes, gjson.GetBytes(payload, tc.writePath).Int())
				assert.EqualValues(t, call.hits, gjson.GetBytes(payload, tc.hitPath).Int())
				wantInput := 300
				if tc.format == types.RelayFormatClaude {
					wantInput -= call.hits + call.writes
				}
				assert.EqualValues(t, wantInput, gjson.GetBytes(payload, tc.totalPath).Int())
				if tc.format == types.RelayFormatOpenAI && !tc.stream {
					assert.Equal(t, fmt.Sprint(call.writes), response.Header().Get(cacheWrite1hHeader))
				}
				if tc.format == types.RelayFormatOpenAIResponses {
					path := "prompt_cache_options.ttl"
					if tc.stream {
						path = "response." + path
					}
					assert.Equal(t, "1h", gjson.GetBytes(payload, path).String())
				}
			}
		})
	}
}

type uncertainCacheWriteSettlement struct{ recordedSettlement }

func (s *uncertainCacheWriteSettlement) Settle(quota int) error {
	_ = s.recordedSettlement.Settle(quota)
	return errors.New("settlement confirmation lost")
}

func TestSimulatedCacheWriteChatRelay(t *testing.T) {
	service.InitHttpClient()
	oldStreamTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldStreamTimeout })
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	oldRedis, oldEnabled := common.RDB, common.RedisEnabled
	oldBatch, oldLog := common.BatchUpdateEnabled, common.LogConsumeEnabled
	common.RDB, common.RedisEnabled = client, true
	common.BatchUpdateEnabled, common.LogConsumeEnabled = true, false
	t.Cleanup(func() {
		common.RDB, common.RedisEnabled = oldRedis, oldEnabled
		common.BatchUpdateEnabled, common.LogConsumeEnabled = oldBatch, oldLog
		_ = client.Close()
	})

	for _, test := range []struct {
		name, cacheOption, bypassReason                      string
		nativeWrite, uncertain, redisDown, stream            bool
		channel, upstreamStatus, wantQuota, write5m, write1h int
	}{
		{name: "local 1h", cacheOption: `{"mode":"implicit","ttl":"1h"}`, channel: 30, wantQuota: 606, write1h: 256},
		{name: "default 5m", channel: 31, wantQuota: 350, write5m: 256},
		{name: "local 5m SSE", channel: 38, stream: true, wantQuota: 350, write5m: 256},
		{name: "local 1h SSE", channel: 39, stream: true, cacheOption: `{"mode":"implicit","ttl":"1h"}`, wantQuota: 606, write1h: 256},
		{name: "upstream owns write", cacheOption: `{"ttl":"5m"}`, channel: 32, nativeWrite: true, wantQuota: 606, write1h: 256},
		{name: "invalid TTL", cacheOption: `{"ttl":"30m"}`, channel: 33},
		{name: "upstream failure", channel: 34, upstreamStatus: http.StatusBadGateway},
		{name: "after upstream failure", channel: 34, wantQuota: 350, write5m: 256},
		{name: "uncertain debit", cacheOption: `{"ttl":"1h"}`, channel: 35, uncertain: true, wantQuota: 606, bypassReason: "settlement_unconfirmed"},
		{name: "retry after uncertain debit", channel: 35, wantQuota: 350, bypassReason: "write_in_progress"},
		{name: "redis unavailable", channel: 36, redisDown: true, wantQuota: 350, bypassReason: "redis_unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			captured := make(chan []byte, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				captured <- body
				w.Header().Set("Content-Type", "application/json")
				if test.upstreamStatus != 0 {
					w.WriteHeader(test.upstreamStatus)
					_, _ = io.WriteString(w, `{"error":{"message":"upstream failed","type":"server_error"}}`)
					return
				}
				if test.nativeWrite {
					w.Header().Set(cacheWrite5mHeader, "0")
					w.Header().Set(cacheWrite1hHeader, "256")
				}
				if test.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, strings.Join([]string{
						`data: {"id":"chat-test","object":"chat.completion.chunk","model":"kimi-k3.1-pro","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`,
						`data: {"id":"chat-test","object":"chat.completion.chunk","model":"kimi-k3.1-pro","choices":[],"usage":{"prompt_tokens":300,"completion_tokens":10,"total_tokens":310}}`,
						"data: [DONE]", "",
					}, "\n\n"))
					return
				}
				_, _ = io.WriteString(w, `{"id":"chat-test","object":"chat.completion","model":"kimi-k3.1-pro","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":300,"completion_tokens":10,"total_tokens":310}}`)
			}))
			defer upstream.Close()
			if test.redisDown {
				common.RedisEnabled = false
				t.Cleanup(func() { common.RedisEnabled = true })
			}

			response := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(response)
			const modelName = "kimi-k3.1-pro"
			body := `{"model":"kimi-k3.1-pro","messages":[{"role":"user","content":"` +
				strings.Repeat("red green blue yellow ", 256) + `"}]`
			if test.cacheOption != "" {
				body += `,"prompt_cache_options":` + test.cacheOption
			}
			if test.stream {
				body += `,"stream":true,"stream_options":{"include_usage":true}`
			}
			body += "}"
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, modelName)
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
			common.SetContextKey(c, constant.ContextKeyChannelId, test.channel)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
			common.SetContextKey(c, constant.ContextKeyChannelKey, "upstream-key")
			common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
			common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{MshCacheWriteHeaders: test.stream})
			common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{
				SimulatedModelCache: &dto.SimulatedModelCacheSettings{WriteBilling: true},
			})
			req, err := helper.GetAndValidateRequest(c, types.RelayFormatOpenAI)
			require.NoError(t, err)
			info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, req, nil)
			require.NoError(t, err)
			_, err = helper.ModelPriceHelper(c, info, 300, &types.TokenCountMeta{})
			require.NoError(t, err)
			settler := &recordedSettlement{}
			info.Billing = settler
			if test.uncertain {
				uncertain := &uncertainCacheWriteSettlement{}
				info.Billing, settler = uncertain, &uncertain.recordedSettlement
			}

			apiErr := TextHelper(c, info)
			if test.upstreamStatus != 0 {
				require.NotNil(t, apiErr)
				assert.Equal(t, test.upstreamStatus, apiErr.StatusCode)
				assert.Empty(t, settler.settled)
				return
			}
			if test.wantQuota == 0 {
				require.NotNil(t, apiErr)
				assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
				assert.Empty(t, captured)
				assert.Empty(t, settler.settled)
				return
			}
			require.Nil(t, apiErr)
			require.Len(t, captured, 1)
			assert.False(t, gjson.GetBytes(<-captured, "prompt_cache_options").Exists())
			assert.Equal(t, []int{test.wantQuota}, settler.settled)
			result := response.Result()
			defer result.Body.Close()
			if test.stream {
				assert.Empty(t, result.Header.Get(cacheWrite5mHeader))
				assert.Empty(t, result.Header.Get(cacheWrite1hHeader))
			} else {
				assert.Equal(t, fmt.Sprint(test.write5m), result.Header.Get(cacheWrite5mHeader))
				assert.Equal(t, fmt.Sprint(test.write1h), result.Header.Get(cacheWrite1hHeader))
			}
			payload := response.Body.Bytes()
			if test.stream {
				assert.Contains(t, response.Body.String(), "data: [DONE]\n\n")
				frames := splitSimulatedModelCacheSSEChunks(payload)
				require.GreaterOrEqual(t, len(frames), 3)
				var ok bool
				payload, ok = simulatedModelCacheSSEData(frames[len(frames)-2])
				require.True(t, ok)
			}
			assert.EqualValues(t, test.write5m+test.write1h, gjson.GetBytes(payload, "usage.prompt_tokens_details.cache_write_tokens").Int())
			if test.bypassReason != "" {
				assert.Equal(t, test.bypassReason, info.SimulatedCacheWriteAudit["bypass_reason"])
			}
		})
	}
}

func TestMshBufferedResponseSpill(t *testing.T) {
	for _, test := range []struct {
		name     string
		discard  bool
		overflow bool
	}{
		{name: "replay"},
		{name: "discard", discard: true},
		{name: "size limit", discard: true, overflow: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(response)
			c.Writer.Header().Set("X-Before", "retained")
			writer := newMshResponseWriter(c.Writer)
			writer.limit = 1 << 20
			defer writer.close()

			const header = "Msh-Usage-Cache-Write-Tokens-1h"
			writer.WriteHeader(http.StatusAccepted)
			writer.Header().Set("Content-Type", "application/json")
			prefix := `{"text":"` + strings.Repeat("worker", 16*1024)
			trailer := strings.Repeat("usage", 40*1024) + `"}`
			written, err := writer.WriteString(prefix)
			require.NoError(t, err)
			require.Len(t, prefix, written)
			writer.Flush()
			written, err = writer.Write([]byte(trailer))
			require.NoError(t, err)
			require.Len(t, trailer, written)
			require.NotNil(t, writer.file)
			spilledFile := writer.file.Name()
			writer.Header().Set(header, "256")
			assert.False(t, writer.Written())
			assert.False(t, response.Flushed)
			assert.Empty(t, response.Header().Get(header))
			assert.Zero(t, response.Body.Len())

			if test.overflow {
				_, err := writer.Write(make([]byte, 1<<20))
				require.Error(t, err)
				assert.ErrorIs(t, writer.flushResponse(), err)
			}
			if test.discard {
				writer.close()
				assert.NoFileExists(t, spilledFile)
				assert.Empty(t, response.Header().Get(header))
				assert.Zero(t, response.Body.Len())
				return
			}

			require.NoError(t, writer.flushResponse())
			writer.close()
			assert.NoFileExists(t, spilledFile)
			result := response.Result()
			defer result.Body.Close()
			assert.Equal(t, http.StatusAccepted, result.StatusCode)
			assert.Equal(t, "retained", result.Header.Get("X-Before"))
			assert.Equal(t, "256", result.Header.Get(header))
			assert.True(t, response.Body.String() == prefix+trailer, "replay changed the response body")
			assert.True(t, response.Flushed)
		})
	}
}

func setupMshRelayTest(t *testing.T) {
	t.Helper()
	service.InitHttpClient()
	oldBatch, oldLog, oldForceStream := common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.ForceStreamOption
	oldStreamTimeout := constant.StreamingTimeout
	common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.ForceStreamOption = true, false, false
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.ForceStreamOption = oldBatch, oldLog, oldForceStream
		constant.StreamingTimeout = oldStreamTimeout
	})
}

const (
	mshRelayTestModel = "kimi-k3.1-pro"
	mshRelayHeader5m  = "Msh-Usage-Cache-Write-Tokens-5m"
	mshRelayHeader1h  = "Msh-Usage-Cache-Write-Tokens-1h"
)

func newMshRelayTestContext(t *testing.T, url, path, body string, format types.RelayFormat, channelType int, enabled bool) (*gin.Context, *relaycommon.RelayInfo, *httptest.ResponseRecorder) {
	t.Helper()
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(c, constant.ContextKeyOriginalModel, mshRelayTestModel)
	common.SetContextKey(c, constant.ContextKeyChannelType, channelType)
	common.SetContextKey(c, constant.ContextKeyChannelId, 37)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, url)
	common.SetContextKey(c, constant.ContextKeyChannelKey, "upstream-key")
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{MshCacheWriteHeaders: enabled})
	req, err := helper.GetAndValidateRequest(c, format)
	require.NoError(t, err)
	info, err := relaycommon.GenRelayInfo(c, format, req, nil)
	require.NoError(t, err)
	_, err = helper.ModelPriceHelper(c, info, 300, &types.TokenCountMeta{})
	require.NoError(t, err)
	info.Billing = &recordedSettlement{}
	return c, info, response
}

type mshStreamFlushObserver struct {
	gin.ResponseWriter
	firstFlush chan struct{}
	once       sync.Once
}

func (w *mshStreamFlushObserver) Flush() {
	w.ResponseWriter.Flush()
	if w.Size() > 0 {
		w.once.Do(func() { close(w.firstFlush) })
	}
}

func TestMshCacheWriteHeadersChatRelay(t *testing.T) {
	setupMshRelayTest(t)

	const (
		modelName    = mshRelayTestModel
		header5m     = mshRelayHeader5m
		header1h     = mshRelayHeader1h
		write5m      = `,"prompt_tokens_details":{"cache_write_tokens":256},"cache_creation":{"ephemeral_5m_input_tokens":256,"ephemeral_1h_input_tokens":0}`
		write1h      = `,"prompt_tokens_details":{"cache_write_tokens":256},"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":256}`
		writeBoth    = `,"prompt_tokens_details":{"cache_write_tokens":256},"cache_creation":{"ephemeral_5m_input_tokens":128,"ephemeral_1h_input_tokens":128}`
		writeTotal   = `,"prompt_tokens_details":{"cache_write_tokens":256}`
		writeZero    = `,"prompt_tokens_details":{"cache_write_tokens":0}`
		flatSplit    = writeTotal + `,"claude_cache_creation_5_m_tokens":256,"claude_cache_creation_1_h_tokens":0`
		flatDefaults = writeTotal + `,"claude_cache_creation_5_m_tokens":0,"claude_cache_creation_1_h_tokens":0`
		invalidSplit = `,"prompt_tokens_details":{"cache_write_tokens":256},"cache_creation":{"ephemeral_5m_input_tokens":-1,"ephemeral_1h_input_tokens":257}`
	)

	for _, test := range []struct {
		name, cacheUsage, in5m, in1h, alias5m, want5m, want1h string
		stream, includeUsage, omitOptions, disabled           bool
	}{
		{name: "JSON real split overrides requested TTL", cacheUsage: write5m, want5m: "256", want1h: "0"},
		{name: "JSON preserves native headers", cacheUsage: write5m, in5m: "0", in1h: "256", want5m: "0", want1h: "256"},
		{name: "JSON explicit zero total", cacheUsage: writeZero, want5m: "0", want1h: "0"},
		{name: "JSON upstream flat counters", cacheUsage: flatSplit, want5m: "256", want1h: "0"},
		{name: "JSON default flat zeros contradict the aggregate", cacheUsage: flatDefaults},
		{name: "JSON invalid split", cacheUsage: invalidSplit},
		{name: "JSON unknown split", cacheUsage: writeTotal},
		{name: "JSON partial native header and total", cacheUsage: writeTotal, in5m: "64", want5m: "64", want1h: "192"},
		{name: "SSE only native 1h header", stream: true, includeUsage: true, cacheUsage: writeTotal, in1h: "200", want1h: "200"},
		{name: "JSON missing cache usage"},
		{name: "SSE actual split in terminal usage", stream: true, includeUsage: true, cacheUsage: writeBoth},
		{name: "SSE maps upstream alias to the first response", stream: true, alias5m: "128", want5m: "128"},
		{name: "SSE client opts out of usage", stream: true, cacheUsage: write1h},
		{name: "SSE client omits stream options", stream: true, omitOptions: true, cacheUsage: write1h},
		{name: "SSE preserves native headers", stream: true, includeUsage: true, cacheUsage: write1h, in5m: "256", in1h: "0", want5m: "256", want1h: "0"},
		{name: "SSE unknown split", stream: true, includeUsage: true, cacheUsage: writeTotal},
		{name: "SSE disabled with usage", stream: true, includeUsage: true, cacheUsage: write5m, disabled: true},
		{name: "SSE disabled without usage", stream: true, cacheUsage: write5m, disabled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			usage := `{"prompt_tokens":300,"completion_tokens":10,"total_tokens":310` + test.cacheUsage + `}`
			captured := make(chan []byte, 1)
			firstFlush := make(chan struct{})
			firstFlushBeforeUsage := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				captured <- body
				if test.in5m != "" {
					w.Header().Set(header5m, test.in5m)
				}
				if test.in1h != "" {
					w.Header().Set(header1h, test.in1h)
				}
				if test.alias5m != "" {
					w.Header().Set("X-Vllm-Claude-Cache-Creation-5-M-Tokens", test.alias5m)
				}
				if !test.stream {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"id":"chat-test","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":%s}`, modelName, usage)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, `data: {"id":"chat-test","object":"chat.completion.chunk","model":%q,"choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`+"\n\n", modelName)
				_, _ = fmt.Fprintf(w, `data: {"id":"chat-test","object":"chat.completion.chunk","model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n", modelName)
				_ = http.NewResponseController(w).Flush()
				// The gateway must flush assistant content before the upstream
				// releases the terminal usage frame.
				select {
				case <-firstFlush:
					close(firstFlushBeforeUsage)
				case <-r.Context().Done():
					return
				}
				if gjson.GetBytes(body, "stream_options.include_usage").Bool() {
					_, _ = fmt.Fprintf(w, `data: {"id":"chat-test","object":"chat.completion.chunk","model":%q,"choices":[],"usage":%s}`+"\n\n", modelName, usage)
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer upstream.Close()

			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"prompt_cache_options":{"mode":"implicit","ttl":"1h"},"stream":%t`, modelName, test.stream)
			if test.stream && !test.omitOptions {
				body += fmt.Sprintf(`,"stream_options":{"include_usage":%t}`, test.includeUsage)
			}
			c, info, response := newMshRelayTestContext(t, upstream.URL, "/v1/chat/completions", body+"}", types.RelayFormatOpenAI, constant.ChannelTypeOpenAI, !test.disabled)
			if test.stream {
				ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
				defer cancel()
				c.Request = c.Request.WithContext(ctx)
				c.Writer = &mshStreamFlushObserver{ResponseWriter: c.Writer, firstFlush: firstFlush}
			}

			require.Nil(t, TextHelper(c, info))
			require.Len(t, captured, 1)
			upstreamRequest := <-captured
			assert.Equal(t, "1h", gjson.GetBytes(upstreamRequest, "prompt_cache_options.ttl").String())
			result := response.Result()
			defer result.Body.Close()
			assert.Equal(t, http.StatusOK, result.StatusCode)
			assert.Equal(t, test.want5m, result.Header.Get(header5m))
			assert.Equal(t, test.want1h, result.Header.Get(header1h))
			assert.Contains(t, response.Body.String(), `"content":"ok"`)
			if test.stream {
				select {
				case <-firstFlushBeforeUsage:
				default:
					t.Fatal("the upstream reached completion without seeing the assistant content flush")
				}
				assert.Equal(t, !test.omitOptions, gjson.GetBytes(upstreamRequest, "stream_options").Exists())
				assert.Equal(t, test.includeUsage, gjson.GetBytes(upstreamRequest, "stream_options.include_usage").Bool())
				assert.Contains(t, response.Body.String(), "data: [DONE]\n\n")
				assert.Equal(t, test.includeUsage, strings.Contains(response.Body.String(), `"prompt_tokens":300`))
			}
		})
	}
}

func TestMshCacheWriteHeadersResponsesAndMessagesRelay(t *testing.T) {
	setupMshRelayTest(t)
	const responses = `{"id":"resp_test","object":"response","status":"completed","model":"kimi-k3.1-pro","output":[{"id":"msg_test","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"prompt_cache_options":{"mode":"implicit","ttl":"5m"},"usage":{"input_tokens":300,"output_tokens":10,"total_tokens":310,"input_tokens_details":{"cache_write_tokens":256}}}`
	const messagesUsage = `"input_tokens":204,"cache_creation_input_tokens":96,"cache_read_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":32,"ephemeral_1h_input_tokens":64}`
	const message = `{"id":"msg_test","type":"message","role":"assistant","model":"kimi-k3.1-pro","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"output_tokens":10,` + messagesUsage + `}}`
	responsesStream := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + responses + "}\n\n"
	messagesStream := strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_test","type":"message","role":"assistant","model":"kimi-k3.1-pro","content":[],"usage":{"output_tokens":0,` + messagesUsage + `}}}`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		`data: {"type":"content_block_stop","index":0}`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":10,"cache_creation_input_tokens":96}}`,
		`data: {"type":"message_stop"}`,
		"",
	}, "\n\n")
	const responsesRequest = `{"model":"kimi-k3.1-pro","input":"hello","prompt_cache_options":{"mode":"implicit","ttl":"1h"}`
	const messagesRequest = `{"model":"kimi-k3.1-pro","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"cache_control":{"type":"ephemeral","ttl":"1h"}`
	const chatRequest = `{"model":"kimi-k3.1-pro","max_tokens":32,"messages":[{"role":"user","content":"hello"}]`

	for _, test := range []struct {
		name, path, upstreamPath, request, response, want5m, want1h, payload string
		format                                                               types.RelayFormat
		channelType                                                          int
		stream                                                               bool
		relay                                                                func(*gin.Context, *relaycommon.RelayInfo) *types.NewAPIError
	}{
		{"Responses JSON", "/v1/responses", "/v1/responses", responsesRequest, responses, "256", "0", `"text":"ok"`, types.RelayFormatOpenAIResponses, constant.ChannelTypeOpenAI, false, ResponsesHelper},
		{"Responses SSE", "/v1/responses", "/v1/responses", responsesRequest, responsesStream, "", "", `"delta":"ok"`, types.RelayFormatOpenAIResponses, constant.ChannelTypeOpenAI, true, ResponsesHelper},
		{"Messages JSON", "/v1/messages", "/v1/messages", messagesRequest, message, "32", "64", `"text":"ok"`, types.RelayFormatClaude, constant.ChannelTypeAnthropic, false, ClaudeHelper},
		{"Messages SSE", "/v1/messages", "/v1/messages", messagesRequest, messagesStream, "", "", `"text":"ok"`, types.RelayFormatClaude, constant.ChannelTypeAnthropic, true, ClaudeHelper},
		{"Messages upstream to Chat Completions SSE", "/v1/chat/completions", "/v1/messages", chatRequest, messagesStream, "", "", `"content":"ok"`, types.RelayFormatOpenAI, constant.ChannelTypeAnthropic, true, TextHelper},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != test.upstreamPath {
					http.NotFound(w, r)
					return
				}
				contentType := "application/json"
				if test.stream {
					contentType = "text/event-stream"
				}
				w.Header().Set("Content-Type", contentType)
				_, _ = io.WriteString(w, test.response)
			}))
			defer upstream.Close()

			body := test.request + fmt.Sprintf(`,"stream":%t}`, test.stream)
			c, info, response := newMshRelayTestContext(t, upstream.URL, test.path, body, test.format, test.channelType, true)
			require.Nil(t, test.relay(c, info))
			result := response.Result()
			defer result.Body.Close()
			assert.Equal(t, http.StatusOK, result.StatusCode)
			assert.Equal(t, test.want5m, result.Header.Get(mshRelayHeader5m))
			assert.Equal(t, test.want1h, result.Header.Get(mshRelayHeader1h))
			assert.Contains(t, response.Body.String(), test.payload)
		})
	}
}

type failAfterWriteResponseWriter struct {
	gin.ResponseWriter
	successfulWrites int
	writes           int
	err              error
}

type closeAwareStreamBody struct {
	first  []byte
	served bool
	closed chan struct{}
	once   sync.Once
}

func (b *closeAwareStreamBody) Read(data []byte) (int, error) {
	if !b.served {
		b.served = true
		return copy(data, b.first), nil
	}
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *closeAwareStreamBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func (w *failAfterWriteResponseWriter) Write(data []byte) (int, error) {
	w.writes++
	if w.writes > w.successfulWrites {
		return 0, w.err
	}
	return w.ResponseWriter.Write(data)
}

func TestChannelOutputRecorderDoesNotRetryEmptyStreamWithoutInputUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		OriginModelName: "gpt-test",
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, true, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	_, err := recorder.WriteString(": ping\n\ndata: {\"choices\":[],\"usage\":null}\n\ndata: [DONE]\n\n")
	require.NoError(t, err)
	assert.Empty(t, response.Body.String())

	require.Nil(t, recorder.finish(ctx, info, &dto.Usage{}))
	assert.Contains(t, response.Body.String(), "[DONE]")
}

func TestUsageEstimationRepairsG16AnthropicUsageWithoutChangingCacheTotal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat: types.RelayFormatClaude,
		Request:     &dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "user", Content: "hello"}}},
		ChannelMeta: &relaycommon.ChannelMeta{ChannelOtherSettings: dto.ChannelOtherSettings{
			AnthropicInputIncludesCache: true,
			UsageEstimation: &dto.UsageEstimationSettings{
				Enabled: true, ModelFamily: dto.UsageEstimationModelFamilyGLM, OutputMultiplier: 2,
			},
		}},
	}
	recorder := newChannelOutputRecorder(c.Writer, info, false, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	c.Writer = recorder
	body := `{"type":"message","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":84,"cache_read_input_tokens":17664,"cache_creation_input_tokens":0,"output_tokens":0}}`
	_, err := recorder.WriteString(body)
	require.NoError(t, err)
	usage := &dto.Usage{
		PromptTokens: 84, InputTokens: 84, UsageSemantic: service.UsageSemanticAnthropic,
		PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 17664},
		BillingUsage:        dto.NewClaudeMessagesBillingUsage(&dto.ClaudeUsage{InputTokens: 84, CacheReadInputTokens: 17664}),
	}

	require.Nil(t, recorder.finish(c, info, usage))
	normalized := service.NormalizeUsageForBilling(usage)
	assert.Equal(t, 17748, normalized.InputTokens.TotalInputTokens)
	assert.Greater(t, normalized.OutputTokens, 0)
	assert.Contains(t, response.Body.String(), `"input_tokens":84`)
	assert.Contains(t, response.Body.String(), `"cache_read_input_tokens":17664`)
	assert.NotContains(t, response.Body.String(), `"output_tokens":0`)
	assert.NotNil(t, info.UsageEstimationAudit)
}

func TestUsageEstimationRepairsTNTUsageWithG16AndTNTEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:             types.RelayFormatClaude,
		FinalRequestRelayFormat: types.RelayFormatOpenAI,
		Request:                 &dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "user", Content: "hello"}}},
		ChannelMeta: &relaycommon.ChannelMeta{ChannelOtherSettings: dto.ChannelOtherSettings{
			AnthropicInputIncludesCache: true,
			TNTTencentOpenAIConversion:  true,
			UsageEstimation: &dto.UsageEstimationSettings{
				Enabled: true, ModelFamily: dto.UsageEstimationModelFamilyKimi, OutputMultiplier: 1.5,
			},
		}},
	}
	recorder := newChannelOutputRecorder(c.Writer, info, false, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	c.Writer = recorder
	_, err := recorder.WriteString(`{"type":"message","content":[{"type":"text","text":"TNT ok"}],"usage":{"input_tokens":84,"cache_read_input_tokens":17664,"output_tokens":0}}`)
	require.NoError(t, err)
	openAIBilling := dto.NewOpenAIChatBillingUsage(&dto.Usage{PromptTokens: 17748, InputTokens: 17748, TotalTokens: 17748})
	usage := &dto.Usage{
		PromptTokens: 84, InputTokens: 84, UsageSemantic: service.UsageSemanticAnthropic,
		PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 17664},
		BillingUsage:        openAIBilling,
	}

	require.Nil(t, recorder.finish(c, info, usage))
	normalized := service.NormalizeUsageForBilling(usage)
	assert.Equal(t, 17748, normalized.InputTokens.TotalInputTokens)
	assert.Greater(t, normalized.OutputTokens, 0)
	require.NotNil(t, usage.BillingUsage)
	require.NotNil(t, usage.BillingUsage.OpenAIUsage)
	assert.Greater(t, usage.BillingUsage.OpenAIUsage.CompletionTokens, 0)
	assert.Contains(t, response.Body.String(), `"input_tokens":84`)
	assert.Contains(t, response.Body.String(), `"cache_read_input_tokens":17664`)
	assert.NotNil(t, info.UsageEstimationAudit)
}

func TestUsageEstimationRepairsStreamingTNTG16Usage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:             types.RelayFormatClaude,
		FinalRequestRelayFormat: types.RelayFormatOpenAI,
		IsStream:                true,
		ShouldIncludeUsage:      true,
		Request:                 &dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "user", Content: "hello"}}},
		ChannelMeta: &relaycommon.ChannelMeta{ChannelOtherSettings: dto.ChannelOtherSettings{
			AnthropicInputIncludesCache: true,
			TNTTencentOpenAIConversion:  true,
			UsageEstimation: &dto.UsageEstimationSettings{
				Enabled: true, ModelFamily: dto.UsageEstimationModelFamilyKimi,
			},
		}},
	}
	recorder := newChannelOutputRecorder(c.Writer, info, false, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	c.Writer = recorder

	_, err := recorder.WriteString("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":84,\"cache_read_input_tokens\":17664}}}\n\n")
	require.NoError(t, err)
	_, err = recorder.WriteString("data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"TNT stream\"}}\n\n")
	require.NoError(t, err)
	_, err = recorder.WriteString("data: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":84,\"cache_read_input_tokens\":17664,\"output_tokens\":0}}\n\n")
	require.NoError(t, err)
	_, err = recorder.WriteString("data: [DONE]\n\n")
	require.NoError(t, err)

	usage := &dto.Usage{
		PromptTokens: 84, InputTokens: 84, UsageSemantic: service.UsageSemanticAnthropic,
		PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 17664},
		BillingUsage: dto.NewClaudeMessagesBillingUsage(&dto.ClaudeUsage{
			InputTokens: 84, CacheReadInputTokens: 17664,
		}),
	}
	require.Nil(t, recorder.finish(c, info, usage))
	normalized := service.NormalizeUsageForBilling(usage)
	assert.Equal(t, 17748, normalized.InputTokens.TotalInputTokens)
	assert.Greater(t, normalized.OutputTokens, 0)
	assert.Contains(t, response.Body.String(), `"input_tokens":84`)
	assert.Contains(t, response.Body.String(), `"cache_read_input_tokens":17664`)
	assert.NotContains(t, response.Body.String(), `"output_tokens":0`)
	assert.NotNil(t, info.UsageEstimationAudit)
}

func TestUsageEstimationPreservesErrorFinishReason(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:        types.RelayFormatOpenAI,
		ShouldIncludeUsage: true,
		Request:            &dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "user", Content: "hello"}}},
		ChannelMeta: &relaycommon.ChannelMeta{ChannelOtherSettings: dto.ChannelOtherSettings{
			UsageEstimation: &dto.UsageEstimationSettings{Enabled: true, ModelFamily: dto.UsageEstimationModelFamilyGLM},
		}},
	}
	recorder := newChannelOutputRecorder(c.Writer, info, true, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	c.Writer = recorder
	_, err := recorder.WriteString(`{"id":"x","choices":[{"message":{"reasoning_content":"head"},"finish_reason":"error"}],"usage":{"prompt_tokens":0,"completion_tokens":26973,"total_tokens":26973}}`)
	require.NoError(t, err)
	usage := &dto.Usage{CompletionTokens: 26973, OutputTokens: 26973, TotalTokens: 26973, UpstreamInputReported: true, UpstreamOutputReported: true}

	require.Nil(t, recorder.finish(c, info, usage))
	assert.Contains(t, response.Body.String(), `"finish_reason":"error"`)
	assert.Greater(t, usage.PromptTokens, 0)
	assert.Equal(t, 26973, usage.CompletionTokens)
}

func TestUsageEstimationRetriesZeroOutputWithoutEffectiveText(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat: types.RelayFormatOpenAI,
		RelayMode:   relayconstant.RelayModeChatCompletions,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelOtherSettings: dto.ChannelOtherSettings{
			UsageEstimation: &dto.UsageEstimationSettings{
				Enabled: true, ModelFamily: dto.UsageEstimationModelFamilyKimi,
			},
		}},
	}
	recorder := newChannelOutputRecorder(c.Writer, info, false, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	c.Writer = recorder

	_, err := recorder.WriteString(`{"choices":[{"message":{"content":""}}],"usage":{"prompt_tokens":33,"completion_tokens":0,"total_tokens":33}}`)
	require.NoError(t, err)

	usage := &dto.Usage{
		PromptTokens: 33, TotalTokens: 33,
		UpstreamInputReported: true, UpstreamOutputReported: true,
	}
	policyErr := recorder.finish(c, info, usage)
	require.NotNil(t, policyErr)
	assert.Equal(t, http.StatusServiceUnavailable, policyErr.StatusCode)
	assert.Equal(t, types.ErrorCodeChannelZeroOutput, policyErr.GetErrorCode())
	assert.Zero(t, usage.CompletionTokens)
	assert.Empty(t, response.Body.String())
}

func TestUsageEstimationBuffersZeroOutputStreamBeforeRetry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		RelayFormat:        types.RelayFormatOpenAI,
		RelayMode:          relayconstant.RelayModeChatCompletions,
		IsStream:           true,
		ShouldIncludeUsage: true,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelOtherSettings: dto.ChannelOtherSettings{
			UsageEstimation: &dto.UsageEstimationSettings{
				Enabled: true, ModelFamily: dto.UsageEstimationModelFamilyKimi,
			},
		}},
	}
	recorder := newChannelOutputRecorder(c.Writer, info, false, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	c.Writer = recorder

	_, err := recorder.WriteString("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
	require.NoError(t, err)
	_, err = recorder.WriteString("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":33,\"completion_tokens\":0,\"total_tokens\":33}}\n\ndata: [DONE]\n\n")
	require.NoError(t, err)

	usage := &dto.Usage{
		PromptTokens: 33, TotalTokens: 33,
		UpstreamInputReported: true, UpstreamOutputReported: true,
	}
	policyErr := recorder.finish(c, info, usage)
	require.NotNil(t, policyErr)
	assert.Equal(t, http.StatusServiceUnavailable, policyErr.StatusCode)
	assert.Equal(t, types.ErrorCodeChannelZeroOutput, policyErr.GetErrorCode())
	assert.Zero(t, usage.CompletionTokens)
	assert.Empty(t, response.Body.String())
}

func TestChannelOutputRecorderRetriesEmptyNonStreamWithInputUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		OriginModelName: "gpt-test",
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, true, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	_, err := recorder.WriteString(`{"choices":[{"message":{"role":"assistant","content":""}}],"usage":{"prompt_tokens":5,"completion_tokens":0,"total_tokens":5}}`)
	require.NoError(t, err)
	assert.Empty(t, response.Body.String())

	policyErr := recorder.finish(ctx, info, &dto.Usage{PromptTokens: 5, TotalTokens: 5})
	require.NotNil(t, policyErr)
	assert.Equal(t, types.ErrorCodeChannelZeroOutput, policyErr.GetErrorCode())
	assert.Empty(t, response.Body.String())
}

func TestChannelOutputRecorderRetriesEmptyContentWithNonzeroInputUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		OriginModelName: "gpt-test",
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, true, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	_, err := recorder.WriteString(`{"choices":[{"message":{"role":"assistant","content":""}}],"usage":{"prompt_tokens":5,"completion_tokens":12,"total_tokens":17}}`)
	require.NoError(t, err)
	usage := &dto.Usage{PromptTokens: 5, CompletionTokens: 12, TotalTokens: 17}

	policyErr := recorder.finish(ctx, info, usage)
	require.NotNil(t, policyErr)
	assert.Equal(t, types.ErrorCodeChannelZeroOutput, policyErr.GetErrorCode())
	assert.Equal(t, 12, usage.CompletionTokens)
	assert.Empty(t, response.Body.String())
}

func TestKimiK3HiddenReasoningOnlyResponseRetriesWithNonzeroInputUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:        types.RelayFormatOpenAI,
		RelayMode:          relayconstant.RelayModeChatCompletions,
		OriginModelName:    "kimi-k3",
		KimiK3HideThinking: true,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:       constant.ChannelTypeOpenAI,
			UpstreamModelName: "kimi-k3",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				KimiK3OfficialCompatibility: true,
			},
		},
	}
	info.ActivateKimiK3OfficialCompatibility()
	recorder := newChannelOutputRecorder(ctx.Writer, info, true, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	_, err := recorder.WriteString(`{"choices":[{"message":{"role":"assistant","content":"","reasoning_content":null}}],"usage":{"prompt_tokens":5,"completion_tokens":12,"total_tokens":17}}`)
	require.NoError(t, err)
	usage := &dto.Usage{PromptTokens: 5, CompletionTokens: 12, TotalTokens: 17}

	policyErr := recorder.finish(ctx, info, usage)
	require.NotNil(t, policyErr)
	assert.Equal(t, types.ErrorCodeChannelZeroOutput, policyErr.GetErrorCode())
	assert.Empty(t, response.Body.String())
}

func TestChannelOutputRecorderRetriesEmptyOutputWithExplicitZeroInputUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		OriginModelName: "gpt-test",
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, true, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	_, err := recorder.WriteString(`{"choices":[{"message":{"role":"assistant","content":""}}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`)
	require.NoError(t, err)
	policyErr := recorder.finish(ctx, info, &dto.Usage{})

	require.NotNil(t, policyErr)
	assert.Equal(t, types.ErrorCodeChannelZeroOutput, policyErr.GetErrorCode())
	assert.Empty(t, response.Body.String())
}

func TestChannelOutputRecorderDoesNotRejectMissingUsageWithTokenLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		OriginModelName: "gpt-test",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-test",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				UsageTokenLimit: &dto.UsageTokenLimitSettings{InputTokens: 1_000_000, OutputTokens: 1_000_000},
			},
		},
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, false, true, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	_, err := recorder.WriteString(`{"choices":[{"message":{"role":"assistant","content":"hello"}}]}`)
	require.NoError(t, err)
	require.Nil(t, recorder.finish(ctx, info, &dto.Usage{}))
	assert.Contains(t, response.Body.String(), "hello")
}

func TestChannelOutputRecorderRejectsZeroOutputWithoutEstimation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		OriginModelName: "gpt-test",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-test",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				UsageTokenLimit: &dto.UsageTokenLimitSettings{OutputTokens: 1_000_000},
			},
		},
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, false, true, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder
	ctx.Writer.Header().Set("Content-Type", "application/json")

	_, err := recorder.WriteString(`{"choices":[{"message":{"role":"assistant","content":"hello world"}}],"usage":{"prompt_tokens":5,"completion_tokens":0,"total_tokens":5}}`)
	require.NoError(t, err)
	usage := &dto.Usage{PromptTokens: 5, TotalTokens: 5}

	policyErr := recorder.finish(ctx, info, usage)

	require.NotNil(t, policyErr)
	assert.Equal(t, types.ErrorCodeChannelZeroOutput, policyErr.GetErrorCode())
	assert.False(t, usage.Estimated)
	assert.Zero(t, usage.CompletionTokens)
	assert.Equal(t, 5, usage.TotalTokens)
	assert.Empty(t, response.Body.String())
}

func TestChannelOutputRecorderUsesBillingUsageForStrictValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		OriginModelName: "gpt-test",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-test",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				UsageTokenLimit: &dto.UsageTokenLimitSettings{OutputTokens: 1_000_000},
			},
		},
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, false, true, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	_, err := recorder.WriteString(`{"choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":5,"completion_tokens":9,"total_tokens":14}}`)
	require.NoError(t, err)
	usage := &dto.Usage{
		PromptTokens:     5,
		CompletionTokens: 9,
		TotalTokens:      14,
		BillingUsage: &dto.BillingUsage{
			Source:   dto.BillingUsageSourceOAIChat,
			Semantic: dto.BillingUsageSemanticOpenAI,
			OpenAIUsage: &dto.Usage{
				PromptTokens: 5,
				TotalTokens:  5,
			},
		},
	}

	policyErr := recorder.finish(ctx, info, usage)

	require.NotNil(t, policyErr)
	assert.Equal(t, types.ErrorCodeChannelZeroOutput, policyErr.GetErrorCode())
	assert.False(t, usage.Estimated)
	assert.Equal(t, 9, usage.CompletionTokens)
	assert.Empty(t, response.Body.String())
}

func TestChannelOutputRecorderAppliesInputLimitToBodyAndBilling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		OriginModelName: "gpt-test",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-test",
			ChannelOtherSettings: dto.ChannelOtherSettings{UsageTokenLimit: &dto.UsageTokenLimitSettings{
				InputTokens: 100,
			}},
		},
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, false, true, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder
	ctx.Writer.Header().Set("Content-Type", "application/json")

	_, err := recorder.WriteString(`{"choices":[{"message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":1000,"completion_tokens":10,"total_tokens":1010}}`)
	require.NoError(t, err)
	usage := &dto.Usage{
		PromptTokens:     1000,
		CompletionTokens: 10,
		TotalTokens:      1010,
		BillingUsage: dto.NewOpenAIChatBillingUsage(&dto.Usage{
			PromptTokens:     1000,
			CompletionTokens: 10,
			TotalTokens:      1010,
		}),
	}

	require.Nil(t, recorder.finish(ctx, info, usage))
	assert.GreaterOrEqual(t, usage.PromptTokens, 30)
	assert.LessOrEqual(t, usage.PromptTokens, 95)
	assert.Equal(t, usage.PromptTokens+10, usage.TotalTokens)
	require.NotNil(t, usage.BillingUsage)
	require.NotNil(t, usage.BillingUsage.OpenAIUsage)
	assert.Equal(t, usage.PromptTokens, usage.BillingUsage.OpenAIUsage.PromptTokens)
	assert.Equal(t, usage.TotalTokens, usage.BillingUsage.OpenAIUsage.TotalTokens)
	require.NotNil(t, info.UsageTokenLimitAudit)
	require.NotNil(t, info.UsageTokenLimitAudit.Input)
	assert.Equal(t, 1000, info.UsageTokenLimitAudit.Input.Original)

	var payload struct {
		Usage dto.Usage `json:"usage"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &payload))
	assert.Equal(t, usage.PromptTokens, payload.Usage.PromptTokens)
	assert.Equal(t, usage.TotalTokens, payload.Usage.TotalTokens)
}

func TestChannelOutputRecorderPreservesFirstStatusCodeBeforeCommit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		OriginModelName: "gpt-test",
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, true, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	recorder.WriteHeader(299)
	recorder.WriteHeader(201)
	_, err := recorder.WriteString(`{"choices":[{"message":{"content":"hello"}}]}`)
	require.NoError(t, err)
	recorder.WriteHeader(202)

	require.Nil(t, recorder.finish(ctx, info, &dto.Usage{CompletionTokens: 1, TotalTokens: 1}))
	assert.Equal(t, 299, response.Code)
}

func TestChannelOutputRecorderCommitsFirstEffectiveStreamOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:        types.RelayFormatOpenAI,
		RelayMode:          relayconstant.RelayModeChatCompletions,
		IsStream:           true,
		ShouldIncludeUsage: false,
		OriginModelName:    "gpt-test",
		ChannelMeta:        &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, true, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	_, err := recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
	require.NoError(t, err)
	assert.Contains(t, response.Body.String(), "hello")

	_, err = recorder.WriteString("data: [DONE]\n\n")
	require.NoError(t, err)
	usage := &dto.Usage{PromptTokens: 10, TotalTokens: 10}
	require.Nil(t, recorder.finish(ctx, info, usage))

	assert.Zero(t, usage.CompletionTokens)
	assert.NotContains(t, response.Body.String(), "\"usage\"")
	assert.True(t, strings.HasSuffix(response.Body.String(), "data: [DONE]\n\n"))
}

func TestChannelOutputRecorderRejectsUncommittedStreamZeroUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:        types.RelayFormatOpenAI,
		RelayMode:          relayconstant.RelayModeChatCompletions,
		IsStream:           true,
		ShouldIncludeUsage: true,
		OriginModelName:    "gpt-test",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-test",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				UsageTokenLimit: &dto.UsageTokenLimitSettings{OutputTokens: 1_000_000},
			},
		},
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, false, true, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	_, err := recorder.WriteString("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":0,\"total_tokens\":10}}\n\ndata: [DONE]\n\n")
	require.NoError(t, err)

	policyErr := recorder.finish(ctx, info, &dto.Usage{PromptTokens: 10, TotalTokens: 10})

	require.NotNil(t, policyErr)
	assert.False(t, types.IsSkipRetryError(policyErr))
	assert.Equal(t, types.ErrorCodeChannelZeroOutput, policyErr.GetErrorCode())
	assert.Empty(t, response.Body.String())
}

func TestChannelOutputRecorderReleasesHeldTailWithCompleteUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:        types.RelayFormatOpenAI,
		RelayMode:          relayconstant.RelayModeChatCompletions,
		IsStream:           true,
		ShouldIncludeUsage: true,
		OriginModelName:    "gpt-test",
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-test",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				UsageTokenLimit: &dto.UsageTokenLimitSettings{InputTokens: 1_000_000},
			},
		},
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, false, true, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	_, err := recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
	require.NoError(t, err)
	assert.Contains(t, response.Body.String(), "hello")
	_, err = recorder.WriteString("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\ndata: [DONE]\n\n")
	require.NoError(t, err)

	require.Nil(t, recorder.finish(ctx, info, &dto.Usage{PromptTokens: 10, CompletionTokens: 2, TotalTokens: 12}))
	assert.Contains(t, response.Body.String(), "hello")
	assert.True(t, strings.HasSuffix(response.Body.String(), "data: [DONE]\n\n"))
}

func TestChannelOutputRecorderCommitsKimiReasoningImmediately(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		OriginModelName: "kimi-k3",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:       constant.ChannelTypeOpenAI,
			UpstreamModelName: "kimi-k3",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				KimiK3OfficialCompatibility: true,
			},
		},
	}
	info.ActivateKimiK3OfficialCompatibility()
	recorder := newChannelOutputRecorder(
		ctx.Writer,
		info,
		true,
		false,
		responseRetryPolicy(operation_setting.ResponseContentMatchPrefix, "[内容已过滤]"),
		64*1024,
	)
	ctx.Writer = recorder

	_, err := recorder.WriteString("data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking\"}}]}\n\n")
	require.NoError(t, err)
	assert.Contains(t, response.Body.String(), "thinking")
	assert.True(t, recorder.committed)
}

func TestChannelOutputRecorderCommitsNonVisibleSemanticOutputImmediately(t *testing.T) {
	tests := []struct {
		name      string
		format    types.RelayFormat
		relayMode int
		event     string
		want      string
	}{
		{
			name:      "OpenAI reasoning",
			format:    types.RelayFormatOpenAI,
			relayMode: relayconstant.RelayModeChatCompletions,
			event:     `{"choices":[{"delta":{"reasoning_content":"thinking"}}]}`,
			want:      "thinking",
		},
		{
			name:      "OpenAI tool call",
			format:    types.RelayFormatOpenAI,
			relayMode: relayconstant.RelayModeChatCompletions,
			event:     `{"choices":[{"delta":{"tool_calls":[{"function":{"name":"lookup","arguments":"{}"}}]}}]}`,
			want:      "lookup",
		},
		{
			name:      "Responses reasoning",
			format:    types.RelayFormatOpenAIResponses,
			relayMode: relayconstant.RelayModeResponses,
			event:     `{"type":"response.reasoning_summary_text.delta","delta":"thinking"}`,
			want:      "thinking",
		},
		{
			name:      "Responses tool call",
			format:    types.RelayFormatOpenAIResponses,
			relayMode: relayconstant.RelayModeResponses,
			event:     `{"type":"response.function_call_arguments.delta","delta":"{}"}`,
			want:      "function_call",
		},
		{
			name:   "Claude thinking",
			format: types.RelayFormatClaude,
			event:  `{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"thinking"}}`,
			want:   "thinking",
		},
		{
			name:   "Claude tool use",
			format: types.RelayFormatClaude,
			event:  `{"type":"content_block_start","content_block":{"type":"tool_use","name":"lookup","input":{}}}`,
			want:   "lookup",
		},
		{
			name:   "Gemini thought",
			format: types.RelayFormatGemini,
			event:  `{"candidates":[{"content":{"parts":[{"text":"thinking","thought":true}]}}]}`,
			want:   "thinking",
		},
		{
			name:   "Gemini function call",
			format: types.RelayFormatGemini,
			event:  `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{}}}]}}]}`,
			want:   "lookup",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			response := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(response)
			info := &relaycommon.RelayInfo{
				RelayFormat:     test.format,
				RelayMode:       test.relayMode,
				IsStream:        true,
				OriginModelName: "test-model",
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "test-model"},
			}
			recorder := newChannelOutputRecorder(
				ctx.Writer,
				info,
				true,
				false,
				responseRetryPolicy(operation_setting.ResponseContentMatchPrefix, "[内容已过滤]"),
				64*1024,
			)
			ctx.Writer = recorder

			_, err := recorder.WriteString("data: " + test.event + "\n\n")
			require.NoError(t, err)
			assert.True(t, recorder.committed)
			assert.Contains(t, response.Body.String(), test.want)
		})
	}
}

func TestChannelOutputRecorderKeepsKimiWhitespaceContentUnderPrefixInspection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		OriginModelName: "kimi-k3",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:       constant.ChannelTypeOpenAI,
			UpstreamModelName: "kimi-k3",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				KimiK3OfficialCompatibility: true,
			},
		},
	}
	info.ActivateKimiK3OfficialCompatibility()
	recorder := newChannelOutputRecorder(
		ctx.Writer,
		info,
		true,
		false,
		responseRetryPolicy(operation_setting.ResponseContentMatchPrefix, "[内容已过滤]"),
		64*1024,
	)
	ctx.Writer = recorder

	_, err := recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"  \"}}]}\n\n")
	require.NoError(t, err)
	assert.False(t, recorder.committed)

	_, err = recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"[内容已过滤]\"}}]}\n\n")
	require.ErrorIs(t, err, errResponseContentMatched)
	assert.Empty(t, response.Body.String())
}

func TestChannelOutputRecorderReleasesContentAsSoonAsNoRuleCanMatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		OriginModelName: "test-model",
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "test-model"},
	}
	recorder := newChannelOutputRecorder(
		ctx.Writer,
		info,
		false,
		false,
		responseRetryPolicy(operation_setting.ResponseContentMatchPrefix, "内容已过滤"),
		64*1024,
	)
	ctx.Writer = recorder

	_, err := recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"内\"}}]}\n\n")
	require.NoError(t, err)
	assert.False(t, recorder.committed)
	assert.Empty(t, response.Body.String())

	_, err = recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"容正常\"}}]}\n\n")
	require.NoError(t, err)
	assert.True(t, recorder.committed)
	assert.Contains(t, response.Body.String(), `"content":"内"`)
	assert.Contains(t, response.Body.String(), `"content":"容正常"`)
}

func TestChannelOutputRecorderTreatsCommittedWriteFailureAsClientDisconnect(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	connectionReset := errors.New("write: connection reset by peer")
	failingWriter := &failAfterWriteResponseWriter{
		ResponseWriter:   c.Writer,
		successfulWrites: 1,
		err:              connectionReset,
	}
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		OriginModelName: "kimi-k3",
		StreamStatus:    relaycommon.NewStreamStatus(),
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "kimi-k3",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				KimiK3OfficialCompatibility: true,
			},
		},
	}
	recorder := newChannelOutputRecorder(failingWriter, info, true, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	c.Writer = recorder

	_, err := recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
	require.NoError(t, err)
	assert.Contains(t, response.Body.String(), "first")

	_, err = recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"second\"}}]}\n\n")
	require.ErrorIs(t, err, connectionReset)
	require.Nil(t, recorder.finish(c, info, &dto.Usage{CompletionTokens: 1, TotalTokens: 1}))
	assert.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.Snapshot().EndReason)
	assert.NotContains(t, response.Body.String(), "second")
}

func TestChannelOutputRecorderPreservesInterruptedStreamWithoutUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	status := relaycommon.NewStreamStatus()
	status.RequireProtocolEnd()
	status.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		OriginModelName: "gpt-test",
		StreamStatus:    status,
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-test",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				UsageTokenLimit: &dto.UsageTokenLimitSettings{InputTokens: 100},
			},
		},
	}
	recorder := newChannelOutputRecorder(c.Writer, info, false, true, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	c.Writer = recorder

	_, err := recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
	require.NoError(t, err)
	usage := &dto.Usage{PromptTokens: 1000, CompletionTokens: 10, TotalTokens: 1010, Estimated: true}
	require.Nil(t, recorder.finish(c, info, usage))

	assert.Contains(t, response.Body.String(), "partial")
	assert.Equal(t, relaycommon.StreamEndReasonEOF, status.Snapshot().EndReason)
	assert.True(t, status.IsInterrupted())
	assert.GreaterOrEqual(t, usage.PromptTokens, 30)
	assert.LessOrEqual(t, usage.PromptTokens, 95)
	assert.Equal(t, 10, usage.CompletionTokens)
	assert.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
	require.NotNil(t, info.UsageTokenLimitAudit)
	require.NotNil(t, info.UsageTokenLimitAudit.Input)
}

func TestChannelOutputRecorderMarksCanceledRequestAsClientGone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	requestContext, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(requestContext)
	status := relaycommon.NewStreamStatus()
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		OriginModelName: "gpt-test",
		StreamStatus:    status,
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-test",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				UsageTokenLimit: &dto.UsageTokenLimitSettings{OutputTokens: 40},
			},
		},
	}
	recorder := newChannelOutputRecorder(c.Writer, info, false, true, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	c.Writer = recorder

	_, err := recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
	require.NoError(t, err)
	cancel()
	usage := &dto.Usage{PromptTokens: 10, CompletionTokens: 500, TotalTokens: 510, Estimated: true}
	require.Nil(t, recorder.finish(c, info, usage))

	assert.Equal(t, relaycommon.StreamEndReasonClientGone, status.Snapshot().EndReason)
	assert.ErrorIs(t, status.Snapshot().EndError, context.Canceled)
	assert.Equal(t, 10, usage.PromptTokens)
	assert.GreaterOrEqual(t, usage.CompletionTokens, 12)
	assert.LessOrEqual(t, usage.CompletionTokens, 38)
	assert.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
	require.NotNil(t, info.UsageTokenLimitAudit)
	require.NotNil(t, info.UsageTokenLimitAudit.Output)
}

func TestChannelOutputRecorderDoesNotOverrideInterruptedEmptyStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	status := relaycommon.NewStreamStatus()
	status.RequireProtocolEnd()
	status.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		RelayMode:       relayconstant.RelayModeChatCompletions,
		IsStream:        true,
		OriginModelName: "gpt-test",
		StreamStatus:    status,
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-test",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				UsageTokenLimit: &dto.UsageTokenLimitSettings{InputTokens: 1_000_000},
			},
		},
	}
	recorder := newChannelOutputRecorder(c.Writer, info, true, true, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	c.Writer = recorder

	require.Nil(t, recorder.finish(c, info, &dto.Usage{}))
	assert.Equal(t, relaycommon.StreamEndReasonEOF, status.Snapshot().EndReason)
	assert.Empty(t, response.Body.String())
}

func TestChannelOutputRecorderHandlesTCPResetAfterVisibleStreamOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previousStreamingTimeout })
	type handlerResult struct {
		policyErr  *types.NewAPIError
		endReason  relaycommon.StreamEndReason
		upstreamID int
	}
	resultChan := make(chan handlerResult, 1)
	upstreamClosed := make(chan struct{})

	router := gin.New()
	router.POST("/v1/chat/completions", func(c *gin.Context) {
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			RelayMode:       relayconstant.RelayModeChatCompletions,
			IsStream:        true,
			OriginModelName: "kimi-k3",
			ChannelMeta: &relaycommon.ChannelMeta{
				UpstreamModelName: "kimi-k3",
				ChannelOtherSettings: dto.ChannelOtherSettings{
					KimiK3OfficialCompatibility: true,
				},
			},
		}
		recorder := newChannelOutputRecorder(c.Writer, info, true, false, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
		c.Writer = recorder
		upstreamBody := &closeAwareStreamBody{
			first:  []byte("data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n"),
			closed: upstreamClosed,
		}
		resp := &http.Response{Body: upstreamBody}
		_ = helper.StreamScannerHandler(c, resp, info, func(data string, result *helper.StreamResult) {
			if err := helper.StringData(c, data); err != nil {
				result.Error(err)
			}
		})
		_, _ = recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"after-reset\"}}]}\n\n")
		policyErr := recorder.finish(c, info, &dto.Usage{CompletionTokens: 1, TotalTokens: 1})
		resultChan <- handlerResult{
			policyErr:  policyErr,
			endReason:  info.StreamStatus.Snapshot().EndReason,
			upstreamID: info.ReceivedResponseCount,
		}
	})

	server := httptest.NewUnstartedServer(router)
	server.EnableHTTP2 = false
	server.Start()
	t.Cleanup(server.Close)
	address := server.Listener.Addr().String()
	connection, err := net.DialTimeout("tcp", address, 2*time.Second)
	require.NoError(t, err)
	tcpConnection := connection.(*net.TCPConn)
	request := fmt.Sprintf("POST /v1/chat/completions HTTP/1.1\r\nHost: %s\r\nContent-Length: 0\r\nConnection: keep-alive\r\n\r\n", address)
	_, err = io.WriteString(tcpConnection, request)
	require.NoError(t, err)

	reader := bufio.NewReader(tcpConnection)
	visibleOutput := false
	for !visibleOutput {
		line, readErr := reader.ReadString('\n')
		require.NoError(t, readErr)
		visibleOutput = strings.Contains(line, "first")
	}
	require.NoError(t, tcpConnection.SetLinger(0))
	require.NoError(t, tcpConnection.Close())

	select {
	case <-upstreamClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream body was not closed after the client reset")
	}
	select {
	case result := <-resultChan:
		require.Nil(t, result.policyErr)
		assert.Equal(t, relaycommon.StreamEndReasonClientGone, result.endReason)
		assert.Equal(t, 1, result.upstreamID)
	case <-time.After(2 * time.Second):
		t.Fatal("relay handler did not return after the client reset")
	}
}

func TestChannelOutputRecorderDropsTerminalTailAfterCommittedZeroUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	response := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(response)
	info := &relaycommon.RelayInfo{
		RelayFormat:        types.RelayFormatOpenAI,
		RelayMode:          relayconstant.RelayModeChatCompletions,
		IsStream:           true,
		ShouldIncludeUsage: true,
		OriginModelName:    "gpt-test",
		StreamStatus:       relaycommon.NewStreamStatus(),
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-test",
			ChannelOtherSettings: dto.ChannelOtherSettings{
				UsageTokenLimit: &dto.UsageTokenLimitSettings{OutputTokens: 1_000_000},
			},
		},
	}
	recorder := newChannelOutputRecorder(ctx.Writer, info, false, true, operation_setting.ResponseContentRetryPolicy{}, 64*1024)
	ctx.Writer = recorder

	_, err := recorder.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
	require.NoError(t, err)
	assert.Contains(t, response.Body.String(), "hello")
	_, err = recorder.WriteString("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":0,\"total_tokens\":10}}\n\ndata: [DONE]\n\n")
	require.NoError(t, err)
	usage := &dto.Usage{PromptTokens: 10, TotalTokens: 10}
	policyErr := recorder.finish(ctx, info, usage)

	require.NotNil(t, policyErr)
	assert.True(t, types.IsSkipRetryError(policyErr))
	assert.Equal(t, types.ErrorCodeChannelZeroOutput, policyErr.GetErrorCode())
	assert.NotContains(t, response.Body.String(), `"usage"`)
	assert.NotContains(t, response.Body.String(), "[DONE]")
	snapshot := info.StreamStatus.Snapshot()
	require.Len(t, snapshot.Errors, 1)
	assert.Equal(t, service.ErrUpstreamUsageMissingOutput.Error(), snapshot.Errors[0].Message)
}

func TestObserveChannelOutputPayloadRecognizesSupportedProtocols(t *testing.T) {
	tests := []struct {
		name      string
		format    types.RelayFormat
		relayMode int
		payload   string
	}{
		{
			name:      "OpenAI chat text",
			format:    types.RelayFormatOpenAI,
			relayMode: relayconstant.RelayModeChatCompletions,
			payload:   `{"choices":[{"message":{"content":"hello"}}]}`,
		},
		{
			name:      "OpenAI completion text",
			format:    types.RelayFormatOpenAI,
			relayMode: relayconstant.RelayModeCompletions,
			payload:   `{"choices":[{"text":"hello"}]}`,
		},
		{
			name:      "Responses text delta",
			format:    types.RelayFormatOpenAIResponses,
			relayMode: relayconstant.RelayModeResponses,
			payload:   `{"type":"response.output_text.delta","delta":"hello"}`,
		},
		{
			name:    "Claude tool use",
			format:  types.RelayFormatClaude,
			payload: `{"content":[{"type":"tool_use","name":"search","input":{}}]}`,
		},
		{
			name:    "Gemini function call",
			format:  types.RelayFormatGemini,
			payload: `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"search","args":{}}}]}}]}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var payload map[string]any
			require.NoError(t, common.UnmarshalJsonStr(test.payload, &payload))
			var output strings.Builder

			assert.True(t, observeChannelOutputPayload(test.format, test.relayMode, payload, &output))
			assert.NotEmpty(t, output.String())
		})
	}

	var empty map[string]any
	require.NoError(t, common.UnmarshalJsonStr(`{"choices":[{"delta":{"role":"assistant","content":""}}]}`, &empty))
	var output strings.Builder
	assert.False(t, observeChannelOutputPayload(types.RelayFormatOpenAI, relayconstant.RelayModeChatCompletions, empty, &output))
}

func TestKimiK3OfficialOutputPolicyAcceptsReasoningOnlyResponses(t *testing.T) {
	tests := []struct {
		name      string
		format    types.RelayFormat
		relayMode int
		payload   string
	}{
		{
			name:      "OpenAI Chat reasoning only",
			format:    types.RelayFormatOpenAI,
			relayMode: relayconstant.RelayModeChatCompletions,
			payload:   `{"choices":[{"message":{"content":"","reasoning_content":"thinking"}}]}`,
		},
		{
			name:      "Responses reasoning only",
			format:    types.RelayFormatOpenAIResponses,
			relayMode: relayconstant.RelayModeResponses,
			payload:   `{"output":[{"type":"reasoning","content":[{"type":"summary_text","text":"thinking"}]}]}`,
		},
		{
			name:    "Anthropic thinking only",
			format:  types.RelayFormatClaude,
			payload: `{"content":[{"type":"thinking","thinking":"thinking"}]}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var payload map[string]any
			require.NoError(t, common.UnmarshalJsonStr(test.payload, &payload))
			var output strings.Builder
			assert.True(t, observeChannelOutputPayload(test.format, test.relayMode, payload, &output))
			assert.NotEmpty(t, output.String())
		})
	}
}

func TestKimiK3OfficialOutputPolicyAcceptsVisibleTextAndTools(t *testing.T) {
	tests := []struct {
		name      string
		format    types.RelayFormat
		relayMode int
		payload   string
	}{
		{
			name:      "OpenAI Chat text",
			format:    types.RelayFormatOpenAI,
			relayMode: relayconstant.RelayModeChatCompletions,
			payload:   `{"choices":[{"message":{"content":"answer"}}]}`,
		},
		{
			name:      "Responses tool",
			format:    types.RelayFormatOpenAIResponses,
			relayMode: relayconstant.RelayModeResponses,
			payload:   `{"output":[{"type":"function_call","name":"lookup","arguments":"{}"}]}`,
		},
		{
			name:    "Anthropic tool",
			format:  types.RelayFormatClaude,
			payload: `{"content":[{"type":"tool_use","name":"lookup","input":{}}]}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var payload map[string]any
			require.NoError(t, common.UnmarshalJsonStr(test.payload, &payload))
			var output strings.Builder
			assert.True(t, observeChannelOutputPayload(test.format, test.relayMode, payload, &output))
			assert.NotEmpty(t, output.String())
		})
	}
}

func TestGeminiOutputEventWithUsageIsNotHeldAsTerminalTail(t *testing.T) {
	event := []byte("data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"hello\"}]}}],\"usageMetadata\":{\"candidatesTokenCount\":0}}\n\n")

	assert.False(t, isChannelOutputStreamTailEvent(types.RelayFormatGemini, event))
}
