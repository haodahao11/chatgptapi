import type { StudioConversation } from '@/components/studio/types'

export const STUDIO_CONVERSATION_HISTORY_LIMIT = 80

export function limitStudioConversationHistory(conversations: StudioConversation[]): StudioConversation[] {
  const counts = { image: 0, chat: 0 }
  return conversations.filter((conversation) => {
    const count = counts[conversation.lane]
    if (count >= STUDIO_CONVERSATION_HISTORY_LIMIT) return false
    counts[conversation.lane] = count + 1
    return true
  })
}
