/*
 * @Author: LPY
 * @Date: 2025-06-03 10:36:35
 * @LastEditors: LPY
 * @LastEditTime: 2026-01-29 11:15:07
 * @FilePath: \glkvm-cloud\ui\src\models\request.ts
 * @Description: 请求相关类型声明
 */
export enum RequestErrorCodeEnum {
  SUCCESS = 'OK',
  AUTH_REQUIRED = 'AUTH_REQUIRED',
  AUTH_EXPIRED = 'AUTH_EXPIRED'
}

export const RequestErrorCodeMap = new Map([
    
])

export const NotNeedHandledRequestErrorCodeList = [
    RequestErrorCodeEnum.AUTH_REQUIRED,
]
