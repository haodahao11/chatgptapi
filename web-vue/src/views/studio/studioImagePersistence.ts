import type { StudioConversation, StudioReferenceImage } from '@/components/studio/types'
import { limitStudioConversationHistory } from './studioConversationHistory'

const DATABASE_NAME = 'chatgpt2api-studio'
const DATABASE_VERSION = 1
const IMAGE_STORE = 'reference-images'

type StoredStudioImage = {
  id: string
  dataUrl: string
}

type StudioImageWrite = {
  source: StudioReferenceImage
  key: string
  dataUrl: string
}

// 只记录仍被会话持有的对象；参考图释放后缓存随对象一起回收。
const persistedImages = new WeakMap<StudioReferenceImage, { key: string; dataUrl: string }>()

function openDatabase(): Promise<IDBDatabase> {
  return new Promise((resolve, reject) => {
    if (typeof indexedDB === 'undefined') {
      reject(new Error('当前浏览器不支持 IndexedDB，无法保存参考图'))
      return
    }
    const request = indexedDB.open(DATABASE_NAME, DATABASE_VERSION)
    request.onupgradeneeded = () => {
      const database = request.result
      if (!database.objectStoreNames.contains(IMAGE_STORE)) {
        database.createObjectStore(IMAGE_STORE, { keyPath: 'id' })
      }
    }
    request.onsuccess = () => resolve(request.result)
    request.onerror = () => reject(request.error || new Error('打开本地图片存储失败'))
    request.onblocked = () => reject(new Error('本地图片存储正在升级，请关闭其他项目标签页后重试'))
  })
}

function storeImages(
  database: IDBDatabase,
  images: StudioImageWrite[],
  retainedIds?: Set<string>,
): Promise<void> {
  return new Promise((resolve, reject) => {
    const transaction = database.transaction(IMAGE_STORE, 'readwrite')
    const store = transaction.objectStore(IMAGE_STORE)
    const writesByKey = new Map(images.map((image) => [image.key, image]))
    for (const image of writesByKey.values()) {
      const cached = persistedImages.get(image.source)
      if (cached?.key === image.key && cached.dataUrl === image.dataUrl) {
        // 检查键仍然存在，避免用户清理站点存储后留下悬空引用。
        const request = store.getKey(image.key)
        request.onsuccess = () => {
          if (request.result === undefined) store.put({ id: image.key, dataUrl: image.dataUrl })
        }
      } else {
        store.put({ id: image.key, dataUrl: image.dataUrl })
      }
    }
    if (retainedIds) {
      // 清理只遍历键，避免 getAll 将所有 Base64 图片再次载入内存。
      const request = store.openKeyCursor()
      request.onsuccess = () => {
        const cursor = request.result
        if (!cursor) return
        if (!retainedIds.has(String(cursor.primaryKey))) store.delete(cursor.primaryKey)
        cursor.continue()
      }
    }
    transaction.oncomplete = () => {
      for (const image of images) {
        if (writesByKey.get(image.key)?.dataUrl === image.dataUrl) {
          persistedImages.set(image.source, { key: image.key, dataUrl: image.dataUrl })
          image.source.storageKey = image.key
        } else {
          persistedImages.delete(image.source)
        }
      }
      resolve()
    }
    transaction.onerror = () => reject(transaction.error || new Error('保存参考图失败'))
    transaction.onabort = () => reject(transaction.error || new Error('保存参考图失败'))
  })
}

function readImages(database: IDBDatabase, ids: string[]): Promise<Map<string, StoredStudioImage>> {
  return new Promise((resolve, reject) => {
    const transaction = database.transaction(IMAGE_STORE, 'readonly')
    const store = transaction.objectStore(IMAGE_STORE)
    const images = new Map<string, StoredStudioImage>()
    for (const id of new Set(ids)) {
      const request = store.get(id)
      request.onsuccess = () => {
        const image = request.result as StoredStudioImage | undefined
        if (image) images.set(id, image)
      }
    }
    transaction.oncomplete = () => resolve(images)
    transaction.onerror = () => reject(transaction.error || new Error('读取参考图失败'))
    transaction.onabort = () => reject(transaction.error || new Error('读取参考图失败'))
  })
}

function studioReferences(conversations: StudioConversation[]) {
  const references: StudioReferenceImage[] = []
  for (const conversation of conversations) {
    for (const message of conversation.messages) {
      for (const image of message.referenceImages || []) references.push(image)
    }
  }
  return references
}

export async function hydrateStudioReferenceImages(conversations: StudioConversation[]): Promise<void> {
  const references = studioReferences(conversations)
  if (!references.length) return
  const database = await openDatabase()
  try {
    const inlineImages = references.filter((reference) => reference.dataUrl).map((source) => ({
      source,
      key: source.storageKey || source.id,
      dataUrl: source.dataUrl,
    }))
    if (inlineImages.length) await storeImages(database, inlineImages)
    const missing = references.filter((reference) => !reference.dataUrl && reference.storageKey)
    const storedImages = await readImages(database, missing.map((reference) => reference.storageKey!))
    for (const reference of missing) {
      const stored = storedImages.get(reference.storageKey!)
      if (stored) {
        reference.dataUrl = stored.dataUrl
        persistedImages.set(reference, { key: reference.storageKey!, dataUrl: stored.dataUrl })
      }
    }
  } finally {
    database.close()
  }
}

export async function createStudioConversationStorageSnapshot(
  conversations: StudioConversation[],
): Promise<StudioConversation[]> {
  const images: StudioImageWrite[] = []
  const retainedIds = new Set<string>()
  let referenceCount = 0
  const snapshot: StudioConversation[] = limitStudioConversationHistory(conversations).map((conversation) => ({
    ...conversation,
    messages: conversation.messages.slice(-160).map((message) => ({
      ...message,
      status: message.status === 'streaming' || message.status === 'sending' ? 'done' : message.status,
      referenceImages: message.referenceImages?.map((source) => {
        referenceCount += 1
        const key = source.storageKey || source.id
        retainedIds.add(key)
        if (source.dataUrl) images.push({ source, key, dataUrl: source.dataUrl })
        return { ...source, storageKey: key, dataUrl: '' }
      }),
    })),
  }))
  if (!referenceCount) return snapshot
  const database = await openDatabase()
  try {
    await storeImages(database, images, retainedIds)
  } finally {
    database.close()
  }
  return snapshot
}
