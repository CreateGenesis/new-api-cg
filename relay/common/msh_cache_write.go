package common

import (
	"io"
	"net/http"
	"strconv"

	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/tidwall/gjson"
)

func (info *RelayInfo) MshCacheWriteHeadersEnabled() bool {
	if info == nil || info.ChannelMeta == nil || !info.ChannelSetting.MshCacheWriteHeaders || info.ClientWs != nil {
		return false
	}
	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		return info.RelayMode == relayconstant.RelayModeChatCompletions || info.RelayMode == relayconstant.RelayModeResponses
	case types.RelayFormatOpenAIResponses, types.RelayFormatOpenAIResponsesCompaction, types.RelayFormatClaude, types.RelayFormatGemini:
		return true
	}
	return false
}

// MshCacheWriteUsage is response metadata. Empty counts mean unreported.
type MshCacheWriteUsage struct {
	FiveMinutes string
	OneHour     string
	appliedTTL  string
	total       string
}

func cacheTokenCount(value gjson.Result) (int64, bool) {
	count, err := strconv.ParseUint(value.Raw, 10, 63)
	return int64(count), err == nil && value.Type == gjson.Number
}

// Observe reads raw usage before conversion or client-side usage filtering.
func (m *MshCacheWriteUsage) Observe(payload string) {
	if m == nil {
		return
	}
	root := gjson.Parse(payload)
	response := root.Get("response")
	if response.IsObject() {
		root = response
	} else if message := root.Get("message"); message.IsObject() {
		root = message
	}
	// Responses echoes the effective TTL. It can arrive in response.created
	// before response.completed supplies the corresponding write count.
	if response.IsObject() || root.Get("object").String() == "response" || root.Get("usage.input_tokens_details").IsObject() {
		if ttl := root.Get("prompt_cache_options.ttl"); ttl.Exists() {
			m.appliedTTL = ttl.String()
		}
	}
	usage := root.Get("usage")
	if !usage.IsObject() {
		return
	}
	split := usage.Get("cache_creation")
	if !split.Exists() {
		split = usage.Get("prompt_tokens_details.cache_creation")
	}
	if !split.Exists() {
		split = usage.Get("input_tokens_details.cache_creation")
	}
	totalField := usage.Get("prompt_tokens_details.cache_write_tokens")
	if !totalField.Exists() {
		totalField = usage.Get("input_tokens_details.cache_write_tokens")
	}
	if !totalField.Exists() {
		totalField = usage.Get("cache_creation_input_tokens")
	}
	total, validTotal := cacheTokenCount(totalField)
	short := split.Get("ephemeral_5m_input_tokens")
	long := split.Get("ephemeral_1h_input_tokens")
	if !split.Exists() {
		short = usage.Get("claude_cache_creation_5_m_tokens")
		long = usage.Get("claude_cache_creation_1_h_tokens")
		// Some upstream DTOs always serialize flat counters with zero defaults.
		if validTotal && total > 0 && (!short.Exists() || short.Raw == "0") && (!long.Exists() || long.Raw == "0") {
			short, long = gjson.Result{}, gjson.Result{}
		}
	}
	hasSplit := split.Exists() || short.Exists() || long.Exists()
	if !hasSplit && !totalField.Exists() {
		return
	}
	previous5m, previous1h := m.FiveMinutes, m.OneHour
	m.FiveMinutes, m.OneHour = "", ""
	m.total = ""
	if totalField.Exists() && !validTotal || split.Exists() && !split.IsObject() {
		return
	}
	if !hasSplit {
		m.total = strconv.FormatInt(total, 10)
		switch {
		case total == 0:
			m.FiveMinutes, m.OneHour = "0", "0"
		case m.appliedTTL == "5m":
			m.FiveMinutes, m.OneHour = strconv.FormatInt(total, 10), "0"
		case m.appliedTTL == "1h":
			m.FiveMinutes, m.OneHour = "0", strconv.FormatInt(total, 10)
		default:
			// A sparse message_delta can repeat the total from message_start.
			a, errA := strconv.ParseInt(previous5m, 10, 64)
			b, errB := strconv.ParseInt(previous1h, 10, 64)
			if errA == nil && errB == nil && total-a == b {
				m.FiveMinutes, m.OneHour = previous5m, previous1h
			}
		}
		return
	}
	a, has5m := cacheTokenCount(short)
	b, has1h := cacheTokenCount(long)
	if short.Exists() && !has5m || long.Exists() && !has1h {
		return
	}
	if validTotal {
		if a > total-b || has5m && has1h && a != total-b {
			return
		}
		// Only fill an absent bucket when the reported counts exhaust the total.
		if a == total-b {
			has5m, has1h = true, true
		}
	}
	if has5m {
		m.FiveMinutes = strconv.FormatInt(a, 10)
	}
	if has1h {
		m.OneHour = strconv.FormatInt(b, 10)
	}
	if validTotal {
		m.total = strconv.FormatInt(total, 10)
	}
}

// WithNative fills a missing Kimi bucket from a native counterpart only when
// its reported aggregate leaves an unambiguous remainder.
func (m MshCacheWriteUsage) WithNative(short, long string) (string, string) {
	if short == "" && long == "" {
		return m.FiveMinutes, m.OneHour
	}
	if short != "" && long != "" {
		return short, long
	}
	known, observed, missing := short, m.FiveMinutes, m.OneHour
	if long != "" {
		known, observed, missing = long, m.OneHour, m.FiveMinutes
	}
	n, err := strconv.ParseUint(known, 10, 63)
	total, totalErr := strconv.ParseUint(m.total, 10, 63)
	switch {
	case err != nil:
		missing = ""
	case totalErr == nil && n <= total:
		missing = strconv.FormatUint(total-n, 10)
	case totalErr == nil || observed != "" && observed != strconv.FormatUint(n, 10):
		missing = ""
	}
	if short != "" {
		return short, missing
	}
	return missing, long
}

// ReadUsageResponseBody observes raw JSON before protocol conversion drops vendor fields.
func (info *RelayInfo) ReadUsageResponseBody(resp *http.Response) ([]byte, error) {
	body, err := io.ReadAll(resp.Body)
	if err == nil && info != nil && info.ChannelMeta != nil && info.MshCacheWriteUsage != nil {
		info.MshCacheWriteUsage.Observe(string(body))
	}
	return body, err
}
