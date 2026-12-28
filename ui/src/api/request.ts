/*
 * @Author: LPY
 * @Date: 2025-06-03 09:29:03
 * @LastEditors: LPY
 * @LastEditTime: 2026-01-29 11:15:24
 * @FilePath: \glkvm-cloud\ui\src\api\request.ts
 * @Description: 请求统一配置文件
 */
import { NotNeedHandledRequestErrorCodeList, RequestErrorCodeEnum } from '@/models/request'
import { showErrorMessage } from './requestError'
import { HttpService } from 'gl-web-main'
import type { AxiosResponse } from 'axios'
import { useUserStore } from '@/stores/modules/user'

export const httpService = new HttpService(
    {timeout: 30000},
    config => {
        return config
    },
    response => {
        const code = response.data.code
        if (code === RequestErrorCodeEnum.AUTH_EXPIRED) {
            useUserStore().autoLogout()
            return Promise.reject(response.data)
        }
        if (code === RequestErrorCodeEnum.AUTH_REQUIRED) {
            const userStore = useUserStore()
            // If the user was already signed in (e.g. logged out in another tab),
            // redirect back to /login; initial unauthenticated probes stay silent.
            if (userStore.userInfo) {
                userStore.autoLogout()
            } else {
                userStore.clearSessionState()
            }
            return Promise.reject(response.data)
        }

        if (code !== RequestErrorCodeEnum.SUCCESS) {
            if (!NotNeedHandledRequestErrorCodeList.includes(code)) {
                showErrorMessage(response.data)
            }
            return Promise.reject(response.data)
        }
        
        return response as AxiosResponse
    },
    error => {
        console.log('请求错误', error)
        const data = error?.response?.data
        if (data && typeof data === 'object' && data.message) {
            showErrorMessage(data)
        } else if (error?.response?.status === 403) {
            showErrorMessage(
                { code: 'FORBIDDEN' as RequestErrorCodeEnum, message: 'Request rejected (403)' },
                { translate: false },
            )
        } else if (error?.message) {
            showErrorMessage(
                { code: 'NETWORK_ERROR' as RequestErrorCodeEnum, message: error.message },
                { translate: false },
            )
        }
        return Promise.reject(error)
    },
)

export const { httpApiPrefixCloudBasic } = httpService
export default httpService.request
