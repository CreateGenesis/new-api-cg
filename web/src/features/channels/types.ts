/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { z } from 'zod'

// ============================================================================
// Channel Schema & Types
// ============================================================================

export const channelInfoSchema = z.object({
  is_multi_key: z.boolean().default(false),
  multi_key_size: z.number().default(0),
  multi_key_status_list: z.record(z.string(), z.number()).optional(),
  multi_key_disabled_reason: z.record(z.string(), z.string()).optional(),
  multi_key_disabled_time: z.record(z.string(), z.number()).optional(),
  multi_key_moonshot_quota_status: z
    .record(
      z.string(),
      z.object({
        five_hour_until: z.number().optional(),
        weekly_until: z.number().optional(),
        monthly_no_subscription: z.boolean().optional(),
      })
    )
    .optional(),
  multi_key_polling_index: z.number().default(0),
  multi_key_affinity_ttl_seconds: z.number().default(3600),
  multi_key_least_requests_window_seconds: z.number().default(60),
  multi_key_cache_affinity_threshold_percent: z
    .number()
    .int()
    .min(0)
    .max(100)
    .default(35),
  multi_key_mode: z
    .enum([
      'random',
      'polling',
      'affinity',
      'least_requests',
      'cache_affinity_least_requests',
    ])
    .default('random'),
  channel_overload_protection: z
    .object({
      enabled: z.boolean().default(false),
      requests_per_second: z.number().int().min(0).default(0),
      requests_per_minute: z.number().int().min(0).default(0),
      tokens_per_minute: z.number().int().min(0).default(0),
      concurrent_requests: z.number().int().min(0).default(0),
      recovery_seconds: z.number().int().min(0).max(86400).default(2),
    })
    .default({
      enabled: false,
      requests_per_second: 0,
      requests_per_minute: 0,
      tokens_per_minute: 0,
      concurrent_requests: 0,
      recovery_seconds: 2,
    }),
  multi_key_overload_protection: z
    .object({
      enabled: z.boolean().default(false),
      requests_per_second: z.number().int().min(0).default(0),
      requests_per_minute: z.number().int().min(0).default(0),
      tokens_per_minute: z
        .number()
        .int()
        .min(0)
        .max(Number.MAX_SAFE_INTEGER)
        .default(0),
      concurrent_requests: z.number().int().min(0).default(0),
      recovery_seconds: z.number().int().min(0).max(86400).default(2),
    })
    .default({
      enabled: false,
      requests_per_second: 0,
      requests_per_minute: 0,
      tokens_per_minute: 0,
      concurrent_requests: 0,
      recovery_seconds: 2,
    }),
})

export type ChannelInfo = z.infer<typeof channelInfoSchema>

/** One limit of a balance, such as a usage window that resets. */
const channelBalanceWindowSchema = z.object({
  name: z.union([z.string(), z.record(z.string(), z.string())]),
  used: z.number(),
  limit: z.number(),
  unit: z.string().nullish(),
  /** Unix seconds. */
  resetAt: z.number().nullish(),
})

const channelBalanceResultSchema = z.object({
  /** In `currency`; null when the upstream reports only windows. */
  amount: z.number().nullish(),
  currency: z.string().nullish(),
  unlimited: z.boolean().nullish(),
  windows: z.array(channelBalanceWindowSchema).nullish(),
  /** The last failed query, kept beside the last good result. */
  error: z.string().nullish(),
})

export const channelBalanceDetailSchema = channelBalanceResultSchema.extend({
  /** The balance of each key of a multi-key channel, by key index. */
  keys: z.record(z.string(), channelBalanceResultSchema).nullish(),
})

export type ChannelBalanceWindow = z.infer<typeof channelBalanceWindowSchema>
export type ChannelBalanceResult = z.infer<typeof channelBalanceResultSchema>
export type ChannelBalanceDetail = z.infer<typeof channelBalanceDetailSchema>

export const channelSchema = z.object({
  id: z.number(),
  type: z.number(),
  key: z.string(),
  openai_organization: z.string().nullish(),
  test_model: z.string().nullish(),
  status: z.number(), // 1: enabled, 0: manual disabled, 2: auto disabled
  name: z.string(),
  weight: z.number().nullish(),
  created_time: z.number(),
  test_time: z.number(),
  response_time: z.number(), // in milliseconds
  base_url: z.string().nullish(),
  other: z.string().default(''),
  balance: z.number().default(0), // in USD
  balance_updated_time: z.number(),
  balance_detail: channelBalanceDetailSchema.nullish(),
  models: z.string().default(''),
  group: z.string().default('default'),
  used_quota: z.number().default(0),
  model_mapping: z.string().nullish(),
  status_code_mapping: z.string().nullish(),
  priority: z.number().nullish(),
  auto_ban: z.number().nullish(),
  other_info: z.string().default(''),
  tag: z.string().nullish(),
  setting: z.string().nullish(),
  param_override: z.string().nullish(),
  header_override: z.string().nullish(),
  remark: z.string().default(''),
  max_input_tokens: z.number().default(0),
  channel_info: channelInfoSchema.default({
    is_multi_key: false,
    multi_key_size: 0,
    multi_key_polling_index: 0,
    multi_key_affinity_ttl_seconds: 3600,
    multi_key_least_requests_window_seconds: 60,
    multi_key_cache_affinity_threshold_percent: 35,
    multi_key_mode: 'random',
    channel_overload_protection: {
      enabled: false,
      requests_per_second: 0,
      requests_per_minute: 0,
      tokens_per_minute: 0,
      concurrent_requests: 0,
      recovery_seconds: 2,
    },
    multi_key_overload_protection: {
      enabled: false,
      requests_per_second: 0,
      requests_per_minute: 0,
      tokens_per_minute: 0,
      concurrent_requests: 0,
      recovery_seconds: 2,
    },
  }),
  settings: z.string().default('{}'), // other_settings JSON
})

export type Channel = z.infer<typeof channelSchema>

// ============================================================================
// Channel Settings Types
// ============================================================================

export interface ChannelSettings {
  task_plugin_key?: string
  task_extend_plugin_keys?: string[]
  /** Request processing instance ids, in the order they run. */
  request_plugins?: string[]
  force_format?: boolean
  thinking_to_content?: boolean
  /** One proxy URL per line; requests prefer the least-active proxy. */
  proxy?: string
  proxy_fallback_direct?: boolean
  pass_through_body_enabled?: boolean
  responses_websocket_enabled?: boolean
  msh_cache_write_headers?: boolean
  system_prompt?: string
  system_prompt_override?: boolean
  http_protocol?: 'auto' | 'http1' | string
  http2_connection_shards?: number
  tls_insecure_skip_verify?: boolean
}

export type StreamInterruptionBillingMode =
  | 'input_only_free'
  | 'all_interrupted_free'

export interface ChannelOtherSettings {
  azure_responses_version?: string
  vertex_key_type?: 'json' | 'api_key'
  vertex_project_id?: string
  vertex_api_version?: 'v1' | 'v1beta1'
  openrouter_enterprise?: boolean
  aws_key_type?: 'ak_sk' | 'api_key'
  aws_api_type?: 'invoke_model' | 'mantle'
  allow_service_tier?: boolean
  disable_store?: boolean
  allow_safety_identifier?: boolean
  allow_include_obfuscation?: boolean
  allow_inference_geo?: boolean
  allow_speed?: boolean
  claude_beta_query?: boolean
  ollama_openai_chat?: boolean
  clear_volcengine_traits?: boolean
  disable_task_polling_sleep?: boolean
  deepseek_v4_request_sanitization?: boolean
  deepseek_v4_official_compatibility?: boolean
  tnt_tencent_openai_conversion?: boolean
  anthropic_input_includes_cache?: boolean
  kimi_k3_official_compatibility?: boolean
  glm_5_3_official_compatibility?: boolean
  cache_usage_validation_split?: boolean
  retry_zero_output?: boolean
  usage_estimation?: {
    enabled?: boolean
    model_family?: 'glm' | 'kimi' | 'deepseek'
    input_multiplier?: number
    output_multiplier?: number
  }
  disable_stream?: boolean
  disable_non_stream?: boolean
  disable_video_understanding?: boolean
  video_compatibility?: {
    enabled?: boolean
    fps?: number
    max_frames?: number
    max_side?: number
    pixel_percent?: number
    jpeg_quality?: number
  }
  usage_token_limit?: {
    input_tokens?: number
    output_tokens?: number
  }
  simulated_model_cache?: {
    enabled?: boolean
    write_billing?: boolean
    count_write_cache_hits?: boolean
    ttl_seconds?: number
    min_match_ratio?: number
    multimodal?: {
      enabled?: boolean
      image_tokens_per_megapixel?: number
      video_tokens_per_second_megapixel?: number
      audio_tokens_per_second?: number
      file_tokens_per_mib?: number
      image_fallback_tokens?: number
      video_fallback_tokens?: number
      audio_fallback_tokens?: number
      file_fallback_tokens?: number
    }
  }
  status_code_retry?: {
    enabled?: boolean
    retry_times?: number
    retry_interval_ms?: number
    status_codes?: string
  }
  group_scheduling?: {
    enabled: boolean
    groups: string[]
    cost_factor?: number
    probe_models: string[]
    interval_seconds?: number
    timeout_seconds?: number
  }
  input_token_routing?: {
    enabled?: boolean
    glm_5_2_mode?: boolean
    kimi_k3_mode?: boolean
    min_tokens?: number
    max_tokens?: number
    ranges?: Array<{
      min_tokens?: number
      max_tokens?: number
    }>
  }
  stream_interruption_billing?: {
    mode?: StreamInterruptionBillingMode
  }
  upstream_model_update_check_enabled?: boolean
  upstream_model_update_auto_sync_enabled?: boolean
  upstream_model_update_ignored_models?: string[]
  upstream_model_update_last_check_time?: number
  upstream_model_update_last_detected_models?: string[]
  advanced_custom?: AdvancedCustomConfig
  /** The values of the bound plugin's channel settings (type 61). */
  plugin_config?: Record<string, unknown>
}

export interface AdvancedCustomConfig {
  advanced_routes?: AdvancedCustomRoute[]
}

export interface AdvancedCustomRoute {
  incoming_path?: string
  upstream_path?: string
  converter?: AdvancedCustomConverter
  models?: string[]
  auth?: AdvancedCustomRouteAuth
  pass_through_body_enabled?: boolean
}

export interface AdvancedCustomRouteAuth {
  type?: AdvancedCustomAuthType
  name?: string
  value?: string
}

export type AdvancedCustomConverter =
  | 'none'
  | 'anthropic_messages_to_openai_chat_completions'
  | 'openai_chat_completions_to_anthropic_messages'
  | 'openai_chat_completions_to_openai_responses'
  | 'openai_responses_to_openai_chat_completions'
  | 'openai_responses_to_gemini_generate_content'
  | 'gemini_generate_content_to_openai_chat_completions'
  | 'openai_chat_completions_to_gemini_generate_content'
  | 'claude_messages_to_openai_responses'
  | 'gemini_generate_content_to_openai_responses'

export type AdvancedCustomAuthType = 'none' | 'header' | 'query'

// ============================================================================
// API Response Types
// ============================================================================

export interface GetChannelsResponse {
  success: boolean
  message?: string
  data?: {
    items: Channel[]
    total: number
    page: number
    page_size: number
    type_counts?: Record<string, number>
  }
}

export interface SearchChannelsResponse {
  success: boolean
  message?: string
  data?: {
    items: Channel[]
    total: number
    type_counts?: Record<string, number>
  }
}

export interface GetChannelResponse {
  success: boolean
  message?: string
  data?: Channel
}

export interface ChannelOpsResponse {
  success: boolean
  message?: string
  data?: {
    retry_times: number
    request_policy?: {
      automatic_disable: boolean
      source: string
    }
  }
}

export interface ChannelTestResponse {
  success: boolean
  message?: string
  error_code?: string
  time?: number
  data?: {
    response_time?: number
    error?: string
  }
}

export interface ChannelBalanceResponse {
  success: boolean
  message?: string
  balance?: number
  balance_detail?: ChannelBalanceDetail | null
  currency?: string
  raw_response?: string
}

export interface FetchModelsResponse {
  success: boolean
  message?: string
  data?: string[]
}

export interface CopyChannelResponse {
  success: boolean
  message?: string
  data?: {
    id: number
  }
}

// ============================================================================
// Multi-Key Management Types
// ============================================================================

export interface KeyStatus {
  index: number
  status: number // 1: enabled, 2: manual disabled, 3: auto disabled
  disabled_time?: number
  reason?: string
  key_preview?: string
  masked_key: string
  recovery_time?: number
  quota_window?: string
}

export type MultiKeyConfirmAction = {
  type:
    | 'enable'
    | 'disable'
    | 'delete'
    | 'enable-all'
    | 'disable-all'
    | 'delete-disabled'
  keyIndex?: number
}

export interface MultiKeyStatusResponse {
  success: boolean
  message?: string
  data?: {
    keys: KeyStatus[]
    total: number
    page: number
    page_size: number
    total_pages: number
    enabled_count: number
    manual_disabled_count: number
    auto_disabled_count: number
  }
}

export interface MultiKeyKeyResponse {
  success: boolean
  message?: string
  data?: {
    key: string
  }
}

// ============================================================================
// API Request Parameters
// ============================================================================

export type ChannelSortBy =
  | 'id'
  | 'name'
  | 'priority'
  | 'balance'
  | 'response_time'
  | 'test_time'

export type ChannelSortOrder = 'asc' | 'desc'

export interface GetChannelsParams {
  p?: number
  page_size?: number
  status?: string // 'enabled', 'disabled', or empty for all
  type?: number
  group?: string
  id_sort?: boolean
  tag_mode?: boolean
  sort_by?: ChannelSortBy
  sort_order?: ChannelSortOrder
}

export interface SearchChannelsParams {
  keyword?: string
  group?: string
  model?: string
  status?: string
  type?: number
  id_sort?: boolean
  tag_mode?: boolean
  sort_by?: ChannelSortBy
  sort_order?: ChannelSortOrder
  p?: number
  page_size?: number
}

export interface ChannelTestParams {
  test_model?: string
}

export interface CopyChannelParams {
  suffix?: string
  reset_balance?: boolean
}

export interface MultiKeyManageParams {
  channel_id: number
  action:
    | 'get_key_status'
    | 'disable_key'
    | 'enable_key'
    | 'enable_all_keys'
    | 'disable_all_keys'
    | 'delete_key'
    | 'delete_disabled_keys'
  key_index?: number
  page?: number
  page_size?: number
  status?: number // 1=enabled, 2=manual_disabled, 3=auto_disabled
}

export interface BatchDeleteParams {
  ids: number[]
}

export interface BatchSetTagParams {
  ids: number[]
  tag: string | null
}

export interface TagOperationParams {
  tag: string
  new_tag?: string
  priority?: number
  weight?: number
  model_mapping?: string
  models?: string
  groups?: string
}

// ============================================================================
// Form Data Types
// ============================================================================

export interface ChannelFormData {
  name: string
  type: number
  base_url: string
  key: string
  openai_organization?: string
  models: string
  group: string
  model_mapping?: string
  priority?: number
  weight?: number
  test_model?: string
  auto_ban?: number
  status: number
  status_code_mapping?: string
  tag?: string
  remark?: string
  setting?: string
  param_override?: string
  header_override?: string
  header_rewrite_preset_id?: string
  header_rewrite?: string
  settings?: string
  other?: string
  // Multi-key specific
  multi_key_mode?: 'single' | 'batch' | 'multi_to_single'
  multi_key_type?:
    | 'random'
    | 'polling'
    | 'affinity'
    | 'least_requests'
    | 'cache_affinity_least_requests'
  multi_key_affinity_ttl_seconds?: number
  multi_key_least_requests_window_seconds?: number
  multi_key_cache_affinity_threshold_percent?: number
  batch_add_set_key_prefix_2_name?: boolean
}

// ============================================================================
// Add Channel Request (special structure)
// ============================================================================

export interface AddChannelRequest {
  mode: 'single' | 'batch' | 'multi_to_single'
  multi_key_mode?:
    | 'random'
    | 'polling'
    | 'affinity'
    | 'least_requests'
    | 'cache_affinity_least_requests'
  multi_key_affinity_ttl_seconds?: number
  multi_key_least_requests_window_seconds?: number
  multi_key_cache_affinity_threshold_percent?: number
  batch_add_set_key_prefix_2_name?: boolean
  channel: Partial<Channel>
}
