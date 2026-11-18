import apiClient from './client'

const SEARCH_TRANSPORT_TIMEOUT_MS = 630_000

export interface OpenAIV1SearchSource {
  title: string
  url: string
  snippet: string
  source_type: string
}

export interface OpenAIV1SearchImageGroup {
  queries: string[]
  aspect_ratio?: string
  num_per_query?: number
}

export interface OpenAIV1SearchResult {
  conversation_id: string
  status: string
  answer: string
  sources: OpenAIV1SearchSource[]
  image_groups: OpenAIV1SearchImageGroup[]
  assistant_message_id: string
  create_time: number
  _account_email?: string
}

export interface OpenAIV1ChatFilePartFile {
  /** 后端附件 id（att_ 前缀，由 POST /v1/attachments 返回） */
  file_id: string
  name: string
  size: number
  mime: string
}

export type OpenAIV1ChatContentPart =
  | { type: 'text'; text: string }
  | { type: 'image_url'; image_url: { url: string } }
  | { type: 'input_image'; image_url?: string; url?: string }
  /** 目标 #355：文档附件 part（后端 normalize_messages 归一成附件引用对象） */
  | { type: 'file'; file: OpenAIV1ChatFilePartFile }

export interface OpenAIV1ChatMessage {
  role: 'system' | 'user' | 'assistant'
  content: string | OpenAIV1ChatContentPart[]
}

export const openaiV1Api = {
  search: (prompt: string) => apiClient.post<{ prompt: string }, OpenAIV1SearchResult>(
    '/v1/search',
    { prompt },
    { timeout: SEARCH_TRANSPORT_TIMEOUT_MS },
  ),
}
