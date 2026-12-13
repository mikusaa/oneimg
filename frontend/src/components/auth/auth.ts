/** 用户在系统弹窗里取消、超时或换了设备时不提示错误 */
export const isPasskeyCancellation = (error: unknown) => {
  const value = error as { name?: string; code?: string; cause?: { name?: string } } | null
  const name = value?.cause?.name || value?.name
  return name === 'NotAllowedError' || name === 'AbortError' || value?.code === 'ERROR_CEREMONY_ABORTED'
}

const hasUnsafePathChars = (text: string) =>
  !text.startsWith('/') || text.startsWith('//') || text.includes('\\') || /[\u0000-\u001f\u007f]/.test(text)

/** 登录后返回的站内地址；只接受以单个 / 开头的同源路径，避免跳到其他网站 */
export const safeRedirect = (value: unknown) => {
  if (typeof value !== 'string') return '/'
  if (hasUnsafePathChars(value)) return '/'
  const baseOrigin = typeof window !== 'undefined' && window.location?.origin ? window.location.origin : 'http://localhost'
  let parsed: URL
  try {
    parsed = new URL(value, baseOrigin)
  } catch {
    return '/'
  }
  if (parsed.origin !== baseOrigin || hasUnsafePathChars(parsed.pathname)) return '/'
  let decodedPathname: string
  try {
    decodedPathname = decodeURIComponent(parsed.pathname)
  } catch {
    return '/'
  }
  if (hasUnsafePathChars(decodedPathname)) return '/'
  if (
    parsed.pathname === '/login' || parsed.pathname.startsWith('/login/')
    || parsed.pathname === '/register' || parsed.pathname.startsWith('/register/')
    || decodedPathname === '/login' || decodedPathname.startsWith('/login/')
    || decodedPathname === '/register' || decodedPathname.startsWith('/register/')
  ) {
    return '/'
  }
  return parsed.pathname + parsed.search + parsed.hash
}

/** 与后端一致：用户名 3–50 个字符，密码 6–72 个字节 */
export const usernameError = (value: string) => {
  const length = [...value.trim()].length
  if (!length) return '请填写用户名'
  return length < 3 || length > 50 ? '用户名需要 3–50 个字符' : ''
}

/** 后端按字节计算密码长度（中文等字符占 3 个字节） */
export const passwordError = (value: string) => {
  if (!value) return '请填写密码'
  const bytes = new TextEncoder().encode(value).length
  return bytes < 6 || bytes > 72 ? '密码需要 6–72 个字节（中文等每字按 3 个字节计）' : ''
}
