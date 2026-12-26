import apiClient, { clearAuthToken, setAuthToken } from './client'

export type AuthRole = 'admin' | 'user' | 'unknown'
export type AuthCapability = 'admin_console' | 'studio'

export interface AuthSubject {
  id: string
  name: string
  role: AuthRole
}

export interface AuthCapabilities {
  admin_console: boolean
  studio: boolean
}

export interface AuthQuotaView {
  allow_chat: boolean
  allow_image: boolean
  chat_remaining: number
  image_remaining: number
  chat_reserved: number
  image_reserved: number
  chat_needs_review: number
  image_needs_review: number
  concurrency_limit: number
}

export interface AuthView {
  schema_version: 1
  authenticated: boolean
  version: string
  subject: AuthSubject | null
  capabilities: AuthCapabilities
  quota?: AuthQuotaView | null
  home_route: '/login' | '/' | '/studio'
}

export interface LoginRequest {
  password: string
}

export const authApi = {
  async login(data: LoginRequest) {
    setAuthToken(data.password)
    try {
      return await apiClient.post<never, AuthView>('/auth/login')
    } catch (error) {
      clearAuthToken()
      throw error
    }
  },

  logout: () => {
    clearAuthToken()
    return Promise.resolve({ ok: true })
  },

  checkAuth: () => apiClient.get<never, AuthView>('/auth/status', { timeout: 8000 }),
}
