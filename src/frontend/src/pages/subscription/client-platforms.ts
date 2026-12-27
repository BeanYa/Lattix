export interface ClientPlatformRef {
  platform: string
}

export const clientPlatformLabels: Record<string, string> = {
  all: '全部',
  ios: 'iOS',
  android: 'Android',
  windows: 'Windows',
  macos: 'macOS',
  linux: 'Linux',
  universal: '通用',
}

export const clientPlatformOrder = ['ios', 'android', 'windows', 'macos', 'linux', 'universal']

/** 返回当前客户端列表实际出现的平台，按固定顺序去重。 */
export function availableClientPlatforms(clients: ReadonlyArray<ClientPlatformRef>): string[] {
  return clientPlatformOrder.filter((platform) =>
    clients.some((client) => client.platform === platform),
  )
}
