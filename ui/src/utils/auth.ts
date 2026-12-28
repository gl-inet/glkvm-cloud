/*
 * @Author: LPY
 * @Date: 2025-06-25 09:55:49
 * @LastEditors: LPY
 * @LastEditTime: 2026-01-29 11:00:55
 * @FilePath: \glkvm-cloud\ui\src\utils\auth.ts
 * @Description: 权限模块方法 (sid cookie is HttpOnly and managed by the server)
 */

// Kept as no-ops for backwards compatibility; the browser carries the HttpOnly
// sid cookie automatically on same-origin requests.
export function getCookieToken () {
    return ''
}

export function setCookieToken (_token: string) {
    // Managed by server Set-Cookie (HttpOnly; SameSite=Lax)
}

export function removeCookieToken () {
    // Cleared by server on POST /api/logout
}
