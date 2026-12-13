export const SUPER_ADMIN_ID = 1
export const ROLE_ADMIN = 1
export const ROLE_USER = 3

export interface PermissionSubject {
  readonly id?: number | string | null
  readonly ID?: number | string | null
  readonly role?: number | string | null
  readonly Role?: number | string | null
  readonly permission?: { readonly codes?: readonly string[]; readonly Codes?: readonly string[] } | null
  readonly Permission?: { readonly codes?: readonly string[]; readonly Codes?: readonly string[] } | null
}

export interface StoredUser {
  id?: number
  ID?: number
  username?: string
  avatar_url?: string | null
  role?: number
  Role?: number
  password_change_required?: boolean
  bootstrap_verification_required?: boolean
  permission?: { codes?: string[]; Codes?: string[]; bucket_ids?: number[] }
  Permission?: { codes?: string[]; Codes?: string[]; bucket_ids?: number[] }
}

export interface OwnedMedia {
  readonly user_id?: number | string | null
}

export const getStoredUser = (): StoredUser => {
  try {
    const parsed: unknown = JSON.parse(localStorage.getItem('userInfo') || '{}')
    return parsed && typeof parsed === 'object' ? (parsed as StoredUser) : {}
  } catch {
    return {}
  }
}

export const getPermissionCodes = (user: PermissionSubject | null | undefined = getStoredUser()): readonly string[] => {
  const permission = user?.permission || user?.Permission
  return permission?.codes || permission?.Codes || []
}

export const isSuperAdmin = (user: PermissionSubject | null | undefined = getStoredUser()): boolean => Number(user?.id ?? user?.ID) === SUPER_ADMIN_ID

export const hasPermission = (code: string, user: PermissionSubject | null | undefined = getStoredUser()): boolean => {
  if (isSuperAdmin(user)) return true
  if (Number(user?.role ?? user?.Role) !== ROLE_ADMIN) return false
  const codes = getPermissionCodes(user)
  return codes.includes('*') || codes.includes(code)
}

export const hasAnyPermission = (codes: readonly string[], user: PermissionSubject | null | undefined = getStoredUser()): boolean => codes.some(code => hasPermission(code, user))

/** 与后端 CanAccessImage 一致：超级管理员的文件只有本人能管理，他人的文件需要对应权限码 */
export const canManageImage = (image: OwnedMedia | null | undefined, permission: string, user: PermissionSubject | null | undefined = getStoredUser()): boolean => {
  if (!image) return false
  if (isSuperAdmin(user)) return true
  if (Number(image.user_id) === SUPER_ADMIN_ID) return false
  if (Number(image.user_id) === Number(user?.id)) return true
  return hasPermission(permission, user)
}
