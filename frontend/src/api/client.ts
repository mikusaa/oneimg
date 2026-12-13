import type {
  CreatedPersonalAccessToken,
  CreateTokenRequest,
  CreateUserRequest,
  DashboardStats,
  Image,
  ImageImportRequest,
  ListImagesData,
  ListUsersData,
  ManagedUser,
  PersonalAccessToken,
  Problem,
  SettingsPatch,
  StorageBucket,
  StorageConnectionTestRequest,
  StorageRequest,
  Tag,
  TagUsage,
  TrendPoint,
  UpdateMeRequest,
  UpdateUserData,
  UploadBatch,
  User,
} from './generated/types.gen'
import { client as generatedClient } from './generated/client.gen'
import * as sdk from './generated/sdk.gen'

export type { CreatedPersonalAccessToken, CreateTokenRequest, DashboardStats, FieldProblem, Image, ManagedUser, PersonalAccessToken, Problem, StorageBucket, StorageConfig, StorageConnectionTestRequest, StorageRequest, Tag, TagUsage, TrendPoint, UploadBatch, User } from './generated/types.gen'

/** GET /me/passkeys 的列表项（OpenAPI 里还是通用 DataEnvelope） */
export interface PasskeyRecord {
  id: number
  name: string
  created_at: string
  last_used_at: string | null
}

/** 上传趋势的统计粒度：day 为最近 30 天，week 为 12 周，month 为 12 个月，year 为 5 年 */
export type TrendPeriod = 'day' | 'week' | 'month' | 'year'

export type Envelope<T> = { data: T; meta?: { pagination?: { page: number; page_size: number; total: number; total_pages: number } } }

export type SdkResult<T = unknown> = {
  data?: T
  error?: unknown
  response?: Response
}

export class ApiError extends Error {
  problem: Problem
  /** 服务器通过 Retry-After 建议等待的秒数 */
  retryAfter?: number
  constructor(problem: Problem, retryAfter?: number) {
    super(problem?.detail || 'API request failed')
    this.name = 'ApiError'
    this.problem = problem
    this.retryAfter = retryAfter
  }
}

export function parseRetryAfter(value: string | null): number | undefined {
  if (!value) return undefined
  const trimmed = value.trim()
  if (!trimmed) return undefined
  const seconds = Number(trimmed)
  if (Number.isFinite(seconds) && seconds > 0) return Math.ceil(seconds)
  const timestamp = Date.parse(trimmed)
  if (!Number.isNaN(timestamp)) {
    const diff = Math.ceil((timestamp - Date.now()) / 1000)
    return diff > 0 ? diff : undefined
  }
  return undefined
}

/** 接口错误的提示文字：429 说明限流等待时间，其他带 Retry-After 的保留服务器 detail 并附重试提示 */
export const errorMessage = (error: unknown, fallback: string) => {
  if (!(error instanceof ApiError)) return fallback
  if (error.problem?.status === 429) {
    return error.retryAfter ? `操作太频繁，请 ${error.retryAfter} 秒后再试` : '操作太频繁，请稍后再试'
  }
  const detail = error.problem?.detail || fallback
  if (error.retryAfter) return `${detail}（请约 ${error.retryAfter} 秒后重试）`
  return detail
}

/** 字段级错误：{ 字段名: 提示 } */
export const fieldErrors = (error: unknown): Record<string, string> => {
  if (!(error instanceof ApiError)) return {}
  return Object.fromEntries((error.problem?.errors ?? []).map(item => [item.field, item.message]))
}

const baseURL = (import.meta.env?.VITE_API_BASE_URL || '').replace(/\/$/, '')

/** 接口返回的站内地址（如 avatar_url）加上 API 基础地址 */
export const resolveApiURL = (path: string) => (path.startsWith('/api/') ? `${baseURL}${path}` : path)

function csrfToken(): string | undefined {
  if (typeof document === 'undefined') return undefined
  const value = document.cookie.split('; ').find(item => item.startsWith('oneimg-csrf='))?.slice('oneimg-csrf='.length)
  return value ? decodeURIComponent(value) : undefined
}

generatedClient.setConfig({ baseUrl: `${baseURL}/api/v1`, credentials: 'include' })
generatedClient.interceptors.request.use(request => {
  if (['GET', 'HEAD', 'OPTIONS'].includes(request.method.toUpperCase())) return request
  const token = csrfToken()
  if (!token) return request
  request.headers.set('X-OneImg-CSRF', token)
  return request
})

export { generatedClient }

export function apiFetch(input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers)
  const method = (init.method || 'GET').toUpperCase()
  if (!['GET', 'HEAD', 'OPTIONS'].includes(method)) {
    const token = csrfToken()
    if (token) headers.set('X-OneImg-CSRF', token)
  }
  let target = typeof input === 'string' ? input : input.toString()
  if (target.startsWith('/api/v1/')) target = `${baseURL}${target}`
  return fetch(target, { ...init, headers, credentials: 'include' })
}

function parseQueryParams<T extends Record<string, unknown>>(query: string): T | undefined {
  if (!query) return undefined
  const params = new URLSearchParams(query)
  const result: Record<string, string | string[]> = {}
  for (const [key, value] of params.entries()) {
    const existing = result[key]
    if (existing === undefined) {
      result[key] = value
    } else if (Array.isArray(existing)) {
      existing.push(value)
    } else {
      result[key] = [existing, value]
    }
  }
  return Object.keys(result).length > 0 ? (result as T) : undefined
}

export function unwrapSdkResponse<T>(result: SdkResult): Envelope<T> {
  const { data, error, response } = result
  if (!response && error instanceof Error) {
    throw error
  }
  if (error !== undefined || (response && !response.ok)) {
    const retryAfter = parseRetryAfter(response?.headers.get('Retry-After') ?? null)
    const problem: Problem =
      error && typeof error === 'object' && !Array.isArray(error)
        ? ({ ...(response ? { status: response.status } : {}), ...(error as Record<string, unknown>) } as Problem)
        : ({ status: response?.status ?? 0 } as Problem)
    throw new ApiError(problem, retryAfter)
  }
  if (response?.status === 204) {
    return { data: undefined as T }
  }
  return (data ?? { data: undefined }) as Envelope<T>
}

async function unwrapEnvelope<T>(promise: Promise<SdkResult>): Promise<Envelope<T>> {
  return unwrapSdkResponse<T>(await promise)
}

async function unwrapData<T>(promise: Promise<SdkResult>): Promise<T> {
  return (await unwrapEnvelope<T>(promise)).data
}

export const api = {
  getPublicConfig: () => unwrapData<Record<string, unknown>>(sdk.getPublicConfig()),
  login: (body: { username: string; password: string }) => unwrapData<User>(sdk.login({ body })),
  register: (body: { username: string; password: string }) => unwrapData<User>(sdk.register({ body })),
  logout: () => unwrapData<void>(sdk.logout()),
  me: () => unwrapData<User>(sdk.getMe()),
  updateMe: (body: Record<string, unknown>) => unwrapData<{ user: User; reauthentication_required: boolean }>(sdk.updateMe({ body: body as UpdateMeRequest })),
  listTags: () => unwrapData<TagUsage[]>(sdk.listTags()),
  createTag: (name: string) => unwrapData<Tag>(sdk.createTag({ body: { name } })),
  updateTag: (id: number, name: string) => unwrapData<Tag>(sdk.updateTag({ path: { id }, body: { name } })),
  deleteTag: (id: number) => unwrapData<void>(sdk.deleteTag({ path: { id } })),
  listImages: (query = '') => unwrapData<Image[]>(sdk.listImages({ query: parseQueryParams<NonNullable<ListImagesData['query']>>(query) })),
  /** 带分页信息的图片列表 */
  listImagesPage: (query = '') => unwrapEnvelope<Image[]>(sdk.listImages({ query: parseQueryParams<NonNullable<ListImagesData['query']>>(query) })),
  getImage: (id: number) => unwrapData<Image>(sdk.getImage({ path: { id } })),
  deleteImage: (id: number) => unwrapData<void>(sdk.deleteImage({ path: { id } })),
  addImageTag: (imageId: number, tagId: number) => unwrapData<void>(sdk.addImageTag({ path: { image_id: imageId, tag_id: tagId } })),
  removeImageTag: (imageId: number, tagId: number) => unwrapData<void>(sdk.removeImageTag({ path: { image_id: imageId, tag_id: tagId } })),
  updateImageTags: (body: { image_ids: number[]; add_tag_ids?: number[]; remove_tag_ids?: number[] }) => unwrapData<unknown>(sdk.updateImageTags({ body })),
  listImageStorages: () => unwrapData<{ id: number; name: string; type: string; disabled: boolean }[]>(sdk.listImageStorages()),
  uploadImages: (form: FormData, onProgress?: (value: number) => void) => uploadWithProgress<UploadBatch>(`${baseURL}/api/v1/images`, form, onProgress),
  importImage: (body: Record<string, unknown>) => unwrapData<Image>(sdk.importImage({ body: body as ImageImportRequest })),
  uploadOptions: () => unwrapData<Record<string, unknown>>(sdk.getUploadOptions()),
  dashboardStats: () => unwrapData<DashboardStats>(sdk.getDashboardStats()),
  imageStats: (period: TrendPeriod) => unwrapData<TrendPoint[]>(sdk.getImageStats({ query: { period } })),
  listBuckets: () => unwrapData<StorageBucket[]>(sdk.listStorageBuckets()),
  createBucket: (body: StorageRequest) => unwrapData<StorageBucket>(sdk.createStorageBucket({ body })),
  /** config 只需包含要修改的字段，密钥类字段留空表示不变 */
  updateBucket: (id: number, body: StorageRequest) => unwrapData<StorageBucket>(sdk.updateStorageBucket({ path: { id }, body })),
  /** purgeObjects 为 true 时同时清理未被其他记录引用的远端文件 */
  deleteBucket: (id: number, purgeObjects = false) => unwrapData<void>(sdk.deleteStorageBucket({ path: { id }, query: purgeObjects ? { purge_objects: true } : undefined })),
  setBucketDisabled: (id: number, disabled: boolean) => unwrapData<StorageBucket>(disabled ? sdk.disableStorageBucket({ path: { id } }) : sdk.enableStorageBucket({ path: { id } })),
  testBucketConnection: (body: StorageConnectionTestRequest) => unwrapData<{ detail: string }>(sdk.testStorageConnection({ body })),
  listUsers: (query = '') => unwrapData<User[]>(sdk.listUsers({ query: parseQueryParams<NonNullable<ListUsersData['query']>>(query) })),
  /** 带分页信息的用户列表 */
  listUsersPage: (query = '') => unwrapEnvelope<ManagedUser[]>(sdk.listUsers({ query: parseQueryParams<NonNullable<ListUsersData['query']>>(query) })),
  createUser: (body: { username: string; password: string; role: number }) => unwrapData<User>(sdk.createUser({ body: body as CreateUserRequest })),
  /** 改用户名或角色；改为普通用户时后端会清空功能权限 */
  updateUser: (id: number, body: { username?: string; role?: number }) => unwrapData<User>(sdk.updateUser({ path: { id }, body: body as UpdateUserData['body'] })),
  setUserPermissions: (id: number, body: { codes: string[]; bucket_ids: number[] }) => unwrapData<User>(sdk.updateUserPermissions({ path: { id }, body })),
  resetUserPassword: (id: number) => unwrapData<{ new_password: string }>(sdk.resetUserPassword({ path: { id } })),
  revokeUserPasskeys: (id: number) => unwrapData<void>(sdk.revokeUserPasskeys({ path: { id } })),
  deleteUser: (id: number) => unwrapData<void>(sdk.deleteUser({ path: { id } })),
  /** 上传后服务器裁成正方形并转为 WebP，返回更新后的用户 */
  updateMyAvatar: (file: File) => unwrapData<User>(sdk.updateMyAvatar({ body: { avatar: file } })),
  deleteMyAvatar: () => unwrapData<User>(sdk.deleteMyAvatar()),
  listPasskeys: () => unwrapData<PasskeyRecord[]>(sdk.listPasskeys()),
  passkeyRegistrationOptions: (body: { name: string; current_password: string }) => unwrapData<{ options: unknown }>(sdk.createPasskeyRegistrationOptions({ body })),
  passkeyRegistrationVerify: (body: unknown) => unwrapData<unknown>(sdk.verifyPasskeyRegistration({ body: body as Record<string, unknown> })),
  renamePasskey: (id: number, name: string) => unwrapData<unknown>(sdk.renamePasskey({ path: { id }, body: { name } })),
  revokePasskey: (id: number, currentPassword: string) => unwrapData<void>(sdk.revokePasskey({ path: { id }, body: { current_password: currentPassword } })),
  passkeyLoginOptions: () => unwrapData<{ options: unknown }>(sdk.createPasskeyLoginOptions()),
  passkeyLoginVerify: (body: unknown) => unwrapData<User>(sdk.verifyPasskeyLogin({ body: body as Record<string, unknown> })),
  listTokens: () => unwrapData<PersonalAccessToken[]>(sdk.listPersonalTokens()),
  createToken: (body: CreateTokenRequest) => unwrapData<CreatedPersonalAccessToken>(sdk.createPersonalToken({ body })),
  revokeToken: (id: number) => unwrapData<unknown>(sdk.revokePersonalToken({ path: { id } })),
  getSettings: (groups = '') => unwrapData<Record<string, unknown>>(sdk.getSettings(groups ? { query: { groups } } : undefined)),
  updateSettings: (body: Record<string, unknown>) => unwrapData<Record<string, unknown>>(sdk.updateSettings({ body: body as SettingsPatch })),
}

function uploadWithProgress<T>(url: string, body: FormData, onProgress?: (value: number) => void): Promise<T> {
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest()
    xhr.open('POST', url)
    xhr.withCredentials = true
    const token = csrfToken()
    if (token) xhr.setRequestHeader('X-OneImg-CSRF', token)
    xhr.upload.onprogress = event => { if (event.lengthComputable) onProgress?.(Math.round(event.loaded / event.total * 100)) }
    xhr.onerror = () => reject(new Error('Network request failed'))
    xhr.onabort = () => reject(new Error('Request aborted'))
    xhr.ontimeout = () => reject(new Error('Request timed out'))
    xhr.onload = () => {
      const retryAfter = parseRetryAfter(xhr.getResponseHeader('Retry-After'))
      let payload: Envelope<T> | Problem | null = null
      try {
        payload = JSON.parse(xhr.responseText || 'null') as Envelope<T> | Problem | null
      } catch {
        payload = null
      }
      if (xhr.status < 200 || xhr.status >= 300) {
        const problem = payload && typeof payload === 'object'
          ? { status: xhr.status, ...payload } as Problem
          : {
              status: xhr.status,
              detail: xhr.status === 413 ? '上传文件过大，超出服务器限制' : `服务器响应异常（HTTP ${xhr.status}）`,
            } as Problem
        return reject(new ApiError(problem, retryAfter))
      }
      if (!payload || typeof payload !== 'object' || !('data' in payload)) {
        return reject(new ApiError({ status: xhr.status, detail: '服务器返回了无法解析的响应' } as Problem, retryAfter))
      }
      resolve((payload as Envelope<T>).data)
    }
    xhr.send(body)
  })
}

export default api
