import apiClient from './client'

export interface UserKeyConcurrency {
  current: number | null
  label: string
  tone: 'muted' | 'warning' | 'danger'
}

export interface UserKeyImageCooldown {
  status: 'normal' | 'violating'
  label: string
  tone: 'muted' | 'warning' | 'danger'
  violations: number
  blocked_until: string | null
  last_failure_code: string
  last_failure_reason: string
  last_request_id: string
  triggered_at: string | null
  can_clear: boolean
}

export interface UserKey {
  id: string
  name: string
  role: 'user' | 'admin'
  enabled: boolean
  allow_chat: boolean
  allow_image: boolean
  image_cooldown?: UserKeyImageCooldown | null
  chat_limit: number
  image_limit: number
  chat_used: number
  image_used: number
  chat_reserved: number
  image_reserved: number
  chat_needs_review: number
  image_needs_review: number
  chat_available: number
  image_available: number
  concurrency_limit: number
  concurrency?: UserKeyConcurrency | null
  key_value?: string | null
  created_at?: string | null
  first_used_at?: string | null
  status: 'normal' | 'invalid'
}

export interface UserKeysResponse {
  items: UserKey[]
}

export interface UserKeyFilter {
  keyword: string
  status: 'all' | 'normal' | 'invalid'
  created_date: string | null
  timezone_offset_minutes: number
}

export interface UserKeyPageResponse extends UserKeysResponse {
  total: number
  page: number
  page_size: number
  total_chat_remaining: number
  total_image_remaining: number
  image_policy_cooldown_enabled: boolean
}

export interface UserKeyImportResponse {
  items: UserKey[]
}

export interface UserKeyCreatePayload {
  name: string
  count: number
  allow_chat: boolean
  allow_image: boolean
  chat_limit: number
  image_limit: number
  concurrency_limit: number
}

export interface UserKeyCreateResponse {
  items: UserKey[]
  raw_keys: string[]
}

export interface UserKeyUpdatePayload {
  name?: string
  enabled?: boolean
  key?: string
  allow_chat?: boolean
  allow_image?: boolean
  clear_image_cooldown?: boolean
  chat_limit?: number
  image_limit?: number
  concurrency_limit?: number
}

export interface UserKeyUpdateResponse {
  item: UserKey
}

export interface UserKeyDeleteResponse {
  deleted_ids: string[]
}

export interface UserKeyBatchUpdatePayload {
  ids: string[]
  all: boolean
  filter?: UserKeyFilter
  excluded_ids?: string[]
  updates: UserKeyUpdatePayload
}

export interface UserKeyBatchDeletePayload {
  ids: string[]
  all: boolean
  filter?: UserKeyFilter
  excluded_ids?: string[]
}

export interface UserKeyBatchResult {
  items: UserKey[]
  deleted_ids: string[]
}

export const userKeysApi = {
  page: (params: UserKeyFilter & { page: number; page_size: number }, signal?: AbortSignal) =>
    apiClient.get<never, UserKeyPageResponse>('/api/auth/users', { params, signal }),
  list: (keyword: string = '') =>
    apiClient.get<never, UserKeysResponse>('/api/auth/users', { params: { keyword } }),

  export: (keyword: string = '') =>
    apiClient.get<never, string>('/api/auth/users/export', {
      params: { keyword },
      responseType: 'text',
    }),

  import: (content: string) =>
    apiClient.post<{ content: string }, UserKeyImportResponse>('/api/auth/users/import', { content }),

  create: (payload: UserKeyCreatePayload) =>
    apiClient.post<UserKeyCreatePayload, UserKeyCreateResponse>('/api/auth/users', payload),

  update: (keyId: string, updates: UserKeyUpdatePayload) =>
    apiClient.post<UserKeyUpdatePayload, UserKeyUpdateResponse>(`/api/auth/users/${keyId}`, updates),

  delete: (keyId: string) =>
    apiClient.delete<never, UserKeyDeleteResponse>(`/api/auth/users/${keyId}`),

  batchUpdate: (payload: UserKeyBatchUpdatePayload) =>
    apiClient.post<UserKeyBatchUpdatePayload, UserKeyBatchResult>('/api/auth/users/batch-update', payload),

  batchDelete: (payload: UserKeyBatchDeletePayload) =>
    apiClient.post<UserKeyBatchDeletePayload, UserKeyBatchResult>('/api/auth/users/batch-delete', payload),
}
