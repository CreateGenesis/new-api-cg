package relay

import (
	"net/http"
	"strconv"
	"strings"
)

// Let a channel expose its cache-creation usage fields as HTTP headers.
// The same field in a later SSE event cannot supply an initial header.
func mshUpstreamHeaders(headers http.Header) (short, long string) {
	return mshCacheBucketHeader(headers, cacheWrite5mHeader, "claude_cache_creation_5_m_tokens", "ephemeral_5m_input_tokens"),
		mshCacheBucketHeader(headers, cacheWrite1hHeader, "claude_cache_creation_1_h_tokens", "ephemeral_1h_input_tokens")
}

func mshCacheBucketHeader(headers http.Header, native, field, ephemeral string) string {
	if value := headers.Get(native); value != "" {
		return value
	}
	for _, name := range []string{field, ephemeral} {
		dashed := strings.ReplaceAll(name, "_", "-")
		for _, key := range []string{name, dashed, "X-Vllm-" + dashed} {
			value := strings.TrimSpace(headers.Get(key))
			if _, err := strconv.ParseUint(value, 10, 63); err == nil {
				return value
			}
		}
	}
	return ""
}
