import type { SubUser } from './types'

/** OnlineReadout 是用户卡片/命令面板/看板共用的在线双读数解析结果。 */
export interface OnlineReadout {
  /** 后端是否提供双读数（事项 26 新后端）。 */
  dual: boolean
  /** 是否存在可信新鲜遥测样本；false 时前端显示 —（旧后端或无可信样本）。 */
  hasSample: boolean
  ips: number | null
  devices: number | null
  unidentified: boolean
  unidentifiedIps: number
}

const hasOwn = (value: object, key: string) => Object.prototype.hasOwnProperty.call(value, key)

export function onlineReadout(user: SubUser | null | undefined): OnlineReadout {
  if (!user) {
    return {
      dual: false,
      hasSample: false,
      ips: null,
      devices: null,
      unidentified: false,
      unidentifiedIps: 0,
    }
  }
  const dual = hasOwn(user, 'online_ip_count') || hasOwn(user, 'online_device_count')
  if (!dual) {
    // 旧后端只提供 online_connections（IP 数），无法提供设备/新鲜度读数。
    return {
      dual: false,
      hasSample: typeof user.online_connections === 'number',
      ips: null,
      devices: null,
      unidentified: false,
      unidentifiedIps: 0,
    }
  }
  const sample = user.online_has_sample === true && typeof user.online_ip_count === 'number'
  return {
    dual: true,
    hasSample: sample,
    ips: sample ? (user.online_ip_count ?? null) : null,
    devices:
      sample && typeof user.online_device_count === 'number' ? user.online_device_count : null,
    unidentified: user.online_unidentified === true,
    unidentifiedIps: user.online_unidentified_ip_count ?? 0,
  }
}

/** isUserOnline 判断账号是否有在线连接（页头/筛选按账号口径）。 */
export function isUserOnline(user: SubUser | null | undefined): boolean {
  if (!user) return false
  const readout = onlineReadout(user)
  if (readout.dual) {
    // 设备在线独立于客户端 IP：仅中继可见的真实连接 IP 为 0 但设备为 1，仍算在线。
    return readout.hasSample && ((readout.ips ?? 0) > 0 || (readout.devices ?? 0) > 0)
  }
  return typeof user.online_connections === 'number' && user.online_connections > 0
}
