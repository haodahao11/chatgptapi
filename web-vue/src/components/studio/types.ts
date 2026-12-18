export type StudioComposeMode = 'chat' | 'image' | 'search' | 'file'
export type StudioFileKind = 'ppt' | 'psd'
export type StudioRole = 'user' | 'assistant'
export type StudioMessageStatus = 'sending' | 'streaming' | 'queued' | 'running' | 'done' | 'error'
export type StudioConversationBadgeState = 'running' | 'done' | 'error'
export type StudioConversationLane = 'image' | 'chat'

export interface StudioConversationBadge {
  state: StudioConversationBadgeState
  label: string
  count?: number
}

export interface StudioMessage {
  id: string
  role: StudioRole
  mode: StudioComposeMode
  content: string
  createdAt: string
  status?: StudioMessageStatus
  model?: string
  imageSize?: string
  imageCount?: number
  taskId?: string
  fileTaskId?: string
  fileTaskDeleted?: boolean
  fileKind?: StudioFileKind
  error?: string
  attachments?: string[]
  referenceImages?: StudioReferenceImage[]
  /** 目标 #355：对话非图片文件附件（仅 chat 模式）。与图片 referenceImages/dataUrl 通道相互独立。 */
  chatAttachments?: StudioChatAttachment[]
  inpaintSource?: StudioImageCompareSource
  searchSources?: StudioSearchSource[]
  searchImageGroups?: StudioSearchImageGroup[]
}

export interface StudioSearchSource {
  title?: string
  url?: string
  snippet?: string
}

export interface StudioSearchImageGroup {
  queries: string[]
  aspectRatio?: string
  numPerQuery?: number
}

export interface StudioConversation {
  id: string
  title: string
  createdAt: string
  updatedAt: string
  /** 所属导航历史；旧会话缺少该字段时统一迁移到生图历史。 */
  lane: StudioConversationLane
  messages: StudioMessage[]
}

export interface StudioReferenceImage {
  id: string
  name: string
  type: string
  size: number
  dataUrl: string
  /** 本地 IndexedDB 图片内容键；仅会话持久化使用。 */
  storageKey?: string
}

export type StudioReference = StudioReferenceImage

/**
 * 目标 #355：对话文件附件（非图片）。
 * 上传成功后由后端返回 {id,name,size,mime,sha256}；本类型额外携带 status 供前端展示上传态。
 * 注意：与 StudioReferenceImage（图片 data URL）是【两条独立通道】，不复用 dataUrl。
 */
export type StudioAttachmentStatus = 'uploading' | 'ready' | 'error'

export interface StudioChatAttachment {
  /** 本地临时 id（上传前用于列表渲染），上传成功后不覆盖 file_id 字段 */
  id: string
  /** 后端附件 id（att_ 前缀），上传成功前为空 */
  fileId?: string
  name: string
  size: number
  mime: string
  sha256?: string
  status: StudioAttachmentStatus
  error?: string
}

export interface StudioImageAssetView {
  url: string
  path: string
  width?: number
  height?: number
}

export interface StudioImageCompareSource {
  src: string
  name: string
  localPath?: string
}

export interface StudioImageComparePreview {
  before: StudioImageCompareSource
  after: StudioImageCompareSource
}

export interface StudioImageForm {
  model: string
  size: string
  quality: string
  n: number
  /** 输出格式：png/jpeg/webp 通用，gif/svg 仅 2.6 系列 */
  outputFormat: string
  /** GIF 帧数，空串表示沿用模型默认值 */
  frameCount: string
  /** GIF 每帧间隔毫秒，空串表示沿用模型默认值 */
  frameDurationMs: string
}

export interface StudioPreviewImage {
  src: string
  name: string
  localPath?: string
}
