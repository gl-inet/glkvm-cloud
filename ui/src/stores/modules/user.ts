/*
 * @Author: LPY
 * @Date: 2025-05-29 18:43:46
 * @LastEditors: LPY
 * @LastEditTime: 2026-02-04 11:54:46
 * @FilePath: \glkvm-cloud\ui\src\stores\modules\user.ts
 * @Description: 用户相关状态存储
 */

import { ref } from 'vue'
import { message } from 'ant-design-vue'
import { defineStore } from 'pinia'
import { LocalStorageKeys, useLocalStorage } from '@/hooks/useLocalStorage'
import { reqLogin, reqLogout, reqUserInfo } from '@/api/user'
import router from '@/router'
import { UserInfo, type LoginParams } from '@/models/user'
import { useAppStore } from './app'

export const useUserStore = defineStore('user', () => {
    // 用户信息
    const userInfo = ref<UserInfo>(null)
    // 是否已完成至少一次登录态探测（由服务端 HttpOnly sid Cookie 决定）
    const authChecked = ref(false)

    /** 仅清除本地内存会话态，不跳转 */
    const clearSessionState = () => {
        userInfo.value = null
        authChecked.value = true
    }

    /** 获取用户信息 */
    const fetchUserInfo = async () => {
        try {
            const res = await reqUserInfo()
            userInfo.value = res.data
            authChecked.value = true
        } catch (error) {
            userInfo.value = null
            authChecked.value = true
            throw error
        }
    }

    /** 登录 */
    const login = async (credentials: LoginParams) => {
        const params: LoginParams = {
            username: credentials.username,
            password: credentials.password,
            authMethod: credentials.authMethod,
            totpCode: credentials.totpCode,
            rememberDevice: credentials.rememberDevice,
        }

        const data = await reqLogin(params)
        // 后端在需要 2FA 时返回 twoFactorRequired=true 且不携带 token，
        // 此时不应建立会话；交由调用方弹出 TOTP 输入框后再次调用 login。
        if (data.data?.twoFactorRequired && !data.data?.token) {
            return { twoFactorRequired: true }
        }
        // 服务端已在 /api/login 响应中写入 HttpOnly sid Cookie，这里直接拉取用户信息
        await fetchUserInfo()
        return { twoFactorRequired: false }
    }

    /** 合并登出方法，不可导出使用 */
    const logout = () => {
        clearSessionState()

        // 清除侧边栏状态
        useAppStore().resetManualSetting()
        useLocalStorage(LocalStorageKeys.SIDEBAR_MANUAL_CONTROL_KEY).removeValue()

        // 登出
        if (router.currentRoute.value.path !== '/login') {
            router.push({ path: '/login' })
        }
    }

    /** 自动登出 */
    const autoLogout = () => {
        logout()
    }

    /** 手动登出 */
    const manualLogout = async () => {
        try {
            await reqLogout()
            logout()
        } catch (error: any) {
            // Keep current page when server logout fails because the HttpOnly
            // sid cookie cannot be cleared client-side.
            console.log(error)
            if (error?.isAxiosError && error.response?.status !== 403 && !error.response?.data?.message) {
                message.error('Logout failed')
            }
        }
    }

    return {
        userInfo,
        authChecked,
        clearSessionState,
        fetchUserInfo,
        login,
        autoLogout,
        manualLogout,
    }
})
