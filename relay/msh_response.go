package relay

import (
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

type mshResponse struct {
	downstream gin.ResponseWriter
	buffer     *mshResponseWriter
	upstream5m string
	upstream1h string
}

func beginMshResponse(c *gin.Context, info *relaycommon.RelayInfo, upstream *http.Response, stream bool) *mshResponse {
	if !info.MshCacheWriteHeadersEnabled() || upstream == nil || c.Writer.Written() {
		return nil
	}
	short, long := mshUpstreamHeaders(upstream.Header)
	if stream && short == "" && long == "" {
		return nil
	}
	m := &mshResponse{downstream: c.Writer, upstream5m: short, upstream1h: long}
	if stream || short != "" && long != "" {
		// SSE can only carry counters known before its first flush.
		if short != "" {
			c.Header(cacheWrite5mHeader, short)
		}
		if long != "" {
			c.Header(cacheWrite1hHeader, long)
		}
		return m
	}
	info.MshCacheWriteUsage = &relaycommon.MshCacheWriteUsage{}
	m.buffer = newMshResponseWriter(c.Writer)
	c.Writer = m.buffer
	return m
}

func (m *mshResponse) deliver(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	if m == nil || m.buffer == nil {
		return nil
	}
	if err := c.Request.Context().Err(); err != nil {
		helper.HandleStreamClientDisconnect(c, info, nil, err)
		return nil
	}
	usage := *info.MshCacheWriteUsage
	if info.StreamStatus != nil && info.StreamStatus.IsInterrupted() {
		usage = relaycommon.MshCacheWriteUsage{}
	}
	short, long := usage.WithNative(m.upstream5m, m.upstream1h)
	if short != "" {
		m.buffer.Header().Set(cacheWrite5mHeader, short)
	}
	if long != "" {
		m.buffer.Header().Set(cacheWrite1hHeader, long)
	}
	if err := m.buffer.flushResponse(); err != nil {
		if helper.HandleStreamClientDisconnect(c, info, nil, err) || m.downstream.Written() {
			logger.LogWarn(c, "Msh response delivery failed: "+err.Error())
			return nil // The upstream completed and its usage still needs settlement.
		}
		return types.NewError(err, types.ErrorCodeBadResponseBody, types.ErrOptionWithSkipRetry())
	}
	return nil
}

func (m *mshResponse) close(c *gin.Context) {
	if m == nil {
		return
	}
	if m.buffer != nil {
		m.buffer.close()
		c.Writer = m.downstream
	} else if !m.downstream.Written() {
		// A rejected attempt may retry on a different channel.
		m.downstream.Header().Del(cacheWrite5mHeader)
		m.downstream.Header().Del(cacheWrite1hHeader)
	}
}

func (w *channelOutputRecorder) reportSimulatedMshUsage(info *relaycommon.RelayInfo, usage *dto.Usage) {
	if usage == nil || info == nil || info.ChannelMeta == nil || info.MshCacheWriteUsage == nil {
		return
	}
	// Only the simulated-cache settlement can establish a local write. A
	// confirmed prefix hit can also establish zero new writes.
	if !info.SimulatedCacheWriteSettled && !(w.cacheWrite.Read > 0 && w.cacheWrite.Write == 0) {
		return
	}
	observed := info.MshCacheWriteUsage
	if info.SimulatedCacheWriteSettled || observed.FiveMinutes == "" && observed.OneHour == "" {
		observed.FiveMinutes = strconv.Itoa(cacheWrite5m(usage))
		observed.OneHour = strconv.Itoa(usage.ClaudeCacheCreation1hTokens)
	}
}
