// API 类型定义

export type ProxyRuntimeClearanceMode = 'none' | 'manual' | 'flaresolverr'

export interface SettingsProxyRuntimeClearance {
  enabled: boolean
  mode: ProxyRuntimeClearanceMode
  cf_cookies: string
  cf_clearance: string
  has_cf_cookies: boolean
  has_cf_clearance: boolean
  user_agent: string
  flaresolverr_url: string
  timeout_sec: number
  refresh_interval: number
  warm_up_on_start: boolean
}

export interface SettingsProxyRuntimeSettings {
  enabled: boolean
  mode: 'direct' | 'system' | 'configured'
  configured_proxy_url: string
  resource_proxy_url: string
  skip_ssl_verify: boolean
  clearance: SettingsProxyRuntimeClearance
}

export interface ProxyRuntimeClearance extends SettingsProxyRuntimeClearance {
  browser: string
}

export interface ProxyRuntimeSettings extends SettingsProxyRuntimeSettings {
  reset_session_status_codes: number[]
  clearance: ProxyRuntimeClearance
}

export interface ProxyRuntimeStatus {
  enabled: boolean
  mode?: 'direct' | 'system' | 'configured'
  configured_proxy_url?: string
  mode_error?: string
  proxy_source?: string
  has_proxy: boolean
  skip_ssl_verify?: boolean
  clearance_enabled: boolean
  clearance_mode: string
  has_clearance_bundle: boolean
  cached_clearance_hosts: string[]
}

export interface ClearanceTestResult {
  ok: boolean
  status: string
  latency_ms: number
  has_cookies: boolean
  user_agent: string
  error?: string | null
  runtime?: ProxyRuntimeStatus
}

export interface SettingsGenBoxPush {
  enabled: boolean
  base_url: string
  source_id: string
  push_key: string
  has_push_key: boolean
  timeout_secs: number
  auto_push_after_studio: boolean
}

export interface Settings {
  proxy_runtime: SettingsProxyRuntimeSettings
  base_url: string
  refresh_account_interval_minute: number
  image_retention_hours: number
  log_retention_hours: number
  image_cleanup_interval_minutes: number
  log_cleanup_interval_minutes: number
  console_request_timeout_secs: number
  image_poll_timeout_secs: number
  image_stream_timeout_secs: number
  image_poll_initial_wait_secs: number
  image_poll_interval_secs: number
  image_account_concurrency: number
  image_task_workers: number
  image_task_queue_size: number
  image_response_processing_concurrency: number
  image_response_processing_queue_size: number
  thread_tokens: number
  image_max_n: number
  gif_models: string[]
  account_processing_concurrency: number
  image_account_retry_enabled: boolean
  image_upscale_enabled: boolean
  image_resolution_2k_enabled: boolean
  image_resolution_4k_enabled: boolean
  image_upscale_engine: 'sharp_lanczos3' | 'pillow_lanczos'
  image_max_account_attempts: number
  image_policy_cooldown_enabled: boolean
  image_policy_violation_threshold: number
  image_policy_cooldown_minutes: number
  image_remove_conversation_after_result: boolean
  image_settle_enabled: boolean
  image_settle_secs: number
  auto_remove_invalid_accounts: boolean
  auto_remove_rate_limited_accounts: boolean
  log_levels: string[]
  global_system_prompt: string
  sensitive_words: string[]
  ai_review: {
    enabled: boolean
    base_url: string
    api_key: string
    has_api_key: boolean
    model: string
    prompt: string
  }
  image_storage: {
    enabled: boolean
    mode: 'local' | 'webdav' | 'both' | 'r2' | 'cfbed'
    webdav_url: string
    webdav_username: string
    webdav_password: string
    has_webdav_password: boolean
    webdav_root_path: string
    public_base_url: string
    cfbed_endpoints: Array<{
      id: string
      api_url: string
      password: string
      has_password: boolean
    }>
  }
  genbox_push: SettingsGenBoxPush
  third_party_apps: {
    infinite_canvas: {
      enabled: boolean
      url: string
    }
  }
}

export interface SettingsFieldMetadata {
  source: 'default' | 'configured' | 'environment'
  default?: unknown
  min?: number | null
  max?: number | null
  options: string[]
  unit?: string | null
  read_only: boolean
  restart_required: boolean
  sensitive: boolean
}

export interface SettingsView {
  schema_version: number
  generated_at: string
  revision: string
  settings: Settings
  fields: Record<string, SettingsFieldMetadata>
}

export interface SettingsMutationResult extends SettingsView {
  changed_fields: string[]
  restart_required: boolean
}

export interface LogEntry {
  time: string
  level: 'INFO' | 'WARNING' | 'ERROR' | 'CRITICAL' | 'DEBUG'
  message: string
  row_id?: string
  req_id?: string
  tags?: string[]
  account_id?: string
  text?: string
  layer?: 'system' | 'chat' | 'reverse' | 'other'
  lane?: string
  model?: string
  kind?: string
  stage?: string
  served_label?: string
}

export interface AdminLogGroup {
  id: string
  row_ids: string[]
  status: 'success' | 'error' | 'timeout' | 'in_progress'
  account_id: string
  model: string
  lane: string
  terminal_kind: string
  started_at: string
  ended_at: string
  user_preview: string
  assistant_preview: string
  count: number
}

export interface LogsResponse {
  total: number
  limit: number
  logs: LogEntry[]
}

export interface AdminLogStats {
  memory: {
    total: number
    by_level: Record<string, number>
    capacity: number
  }
  active?: {
    source: 'file' | 'memory'
    total: number
  }
  errors: {
    count: number
    recent: LogEntry[]
  }
  chat_count: number
}

export interface AdminLogsResponse extends LogsResponse {
  filters?: {
    level?: string | null
    search?: string | null
    start_time?: string | null
    end_time?: string | null
  }
  groups?: AdminLogGroup[]
  stats: AdminLogStats
}

export interface VersionInfoResponse {
  version: string
  tag: string
  commit: string
}

export interface VersionCheckResponse {
  current_tag: string
  latest_tag: string
  update_available: boolean
  release_url: string
  status_label: string
  status_message: string
  tone: 'success' | 'muted' | 'warning'
  changelog: string
  can_update: boolean
  repository?: string
  image?: string
  update_mode?: 'docker-compose' | string
  update_command?: string
}

export interface UpdateTaskEventResponse {
  id: string
  timestamp: string
  label: string
  message: string
  tone: 'info' | 'success' | 'warning' | 'danger'
}

export interface UpdateTaskResponse {
  task_id: string
  state: 'idle' | 'queued' | 'running' | 'succeeded' | 'failed'
  stage: 'idle' | 'queued' | 'checking' | 'downloading' | 'verifying' | 'installing' | 'syncing' | 'restarting' | 'completed' | 'failed'
  current: number
  total: number
  status_label: string
  message: string
  tone: 'info' | 'success' | 'warning' | 'danger'
  busy: boolean
  current_tag: string
  latest_tag: string
  error: string
  rollback_status?: string
  rollback_message?: string
  updated_at: string
  events: UpdateTaskEventResponse[]
}

export type DashboardTimeRangeKey = '24h' | '7d' | '30d'

export interface DashboardMeta {
  schema_version: number
  generated_at: string
  available_ranges: DashboardTimeRangeKey[]
}

export interface DashboardMetrics {
  status: 'ready' | 'degraded'
  ready: boolean
  stale: boolean
  source: string
  source_revision: string | null
  last_ingested_at: string | null
  freshness_ms: number | null
  checkpoint_at: string | null
  failure_reason: string | null
  retention_days: number
}

export interface DashboardRuntime {
  runtime_mode: 'docker' | 'native'
  instance_name: string
  distribution: string
  kernel_version: string
  architecture: string
  python_version: string
  cpu_capacity: number
  service_started_at: string
  service_uptime_seconds: number
  process_cpu_percent: number | null
  process_memory_bytes: number | null
  process_memory_percent: number | null
  memory_scope: 'container' | 'system' | 'visible'
  memory_percent: number | null
  storage_percent: number | null
  network_rx_bytes_per_sec: number | null
  network_tx_bytes_per_sec: number | null
  heap_alloc_bytes?: number | null
  heap_inuse_bytes?: number | null
  heap_idle_bytes?: number | null
  heap_released_bytes?: number | null
  heap_sys_bytes?: number | null
  num_goroutine?: number
  num_gc?: number
}

export interface DashboardOperations {
  active_requests: number
  image_task_active: number
  image_task_queued: number
  image_response_active: number
  image_response_queued: number
}

export interface DashboardAccountStats {
  total: number
  cumulative_total: number
  active: number
  limited: number
  abnormal: number
  disabled: number
  total_quota: number
  unlimited_quota_count: number
  unknown_quota_count: number
  total_success: number
  total_fail: number
  by_type: Record<string, number>
  healthy: boolean
}

export interface DashboardTotals {
  total: number
  success: number
  final_failed: number
  success_rate: number | null
  avg_success_duration_ms: number | null
}

export interface DashboardBucket {
  label: string
  start_at: string
  end_at: string
  total_calls: number
  success_calls: number
  final_failed_calls: number
  success_rate: number | null
  avg_success_duration_ms: number | null
  switch_count: number
  switch_recovered: number
  switch_recovery_rate: number | null
}

export interface DashboardSwitching {
  requests: number
  count: number
  recovered: number
  recovery_rate: number | null
}

export interface DashboardTrend {
  labels: string[]
  success_requests: number[]
  final_failed_requests: number[]
  success_rate: Array<number | null>
  switch_count: number[]
  model_success_requests: Record<string, number[]>
  model_avg_success_duration_ms: Record<string, Array<number | null>>
}

export interface DashboardWindow {
  requested: DashboardTimeRangeKey
  start_at: string
  end_at: string
  bucket_unit: 'hour' | 'day'
  bucket_count: number
}

export interface DashboardRangeStats {
  time_range: DashboardTimeRangeKey
  window: DashboardWindow
  totals: DashboardTotals
  switching: DashboardSwitching
  buckets: DashboardBucket[]
  trend: DashboardTrend
}

export interface DashboardResponse {
  status: 'ok' | 'degraded'
  healthy: boolean
  version: string
  meta: DashboardMeta
  metrics: DashboardMetrics
  runtime: DashboardRuntime
  operations: DashboardOperations
  accounts: DashboardAccountStats
  storage: {
    application_database: Record<string, unknown>
    image_storage: {
      enabled: boolean
      mode: 'local' | 'webdav' | 'both' | 'r2' | 'cfbed'
      status: 'not_checked'
      available: boolean | null
      image_count: number | null
      image_size_bytes: number | null
    }
  }
  ranges: Record<DashboardTimeRangeKey, DashboardRangeStats>
}
