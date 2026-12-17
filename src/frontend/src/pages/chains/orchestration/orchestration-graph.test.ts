import { describe, expect, it } from 'vitest'
import type { Server } from '@/lib/types'
import { CARD_H, CARD_W } from '../chain-wizard/chain-canvas'
import {
  COL_GAP,
  TRIGGER_CONFIG_H,
  TRIGGER_H,
  TRIGGER_W,
  addServer,
  addTrigger,
  autoLayout,
  canConnect,
  clearGraph,
  connect,
  createEditorState,
  editorTriggerConfig,
  moveNode,
  removeEdge,
  removeNode,
  serverEligibility,
  setServerListenPort,
  setThresholdUnit,
  setThresholdValue,
  setTimeoutUnit,
  setTimeoutValue,
  toSavePayload,
  triggerHeight,
  triggerLabel,
  triggerSource,
  validateGraph,
  validateGraphIssues,
} from './orchestration-graph'

const makeServer = (overrides: Partial<Server> = {}): Server =>
  ({
    id: 7,
    alias: 'Root-JP',
    kind: 'managed',
    connection_state: 'online',
    machine_type: 'direct',
    addresses: ['198.51.100.7'],
    address: '198.51.100.7',
    learned_addr: '',
    allowed_ports: [],
    country_code: 'JP',
    location: 'Tokyo',
    non_direct: false,
    ...overrides,
  }) as unknown as Server

describe('orchestration editor model', () => {
  it('空编排以当前服务器为根并保留初始地址与端口', () => {
    const state = createEditorState({
      chainId: 1,
      seq: 0,
      activeServerId: 7,
      initialAddress: '198.51.100.7',
      initialListenPort: '443',
    })
    expect(state.nodes).toHaveLength(1)
    expect(state.nodes[0]).toMatchObject({
      kind: 'server',
      serverId: 7,
      isRoot: true,
      address: '198.51.100.7',
      listenPort: '443',
      x: 0,
      y: -CARD_H / 2,
    })
    expect(toSavePayload(state)).toEqual({ chain_id: 1, seq: 0, nodes: [], edges: [] })
  })

  it('添加备选与触发器后可通过校验并生成载荷', () => {
    let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
    state = addServer(state, 8)
    state = addTrigger(state, { subject: 'self', action: 'ban_suspected' })
    const root = state.nodes[0]
    const trigger = state.nodes.find((node) => node.kind === 'trigger')!
    const backup = state.nodes.find((node) => node.kind === 'server' && node.serverId === 8)!
    state = connect(state, root.key, trigger.key)
    state = connect(state, trigger.key, backup.key)
    expect(validateGraph(state)).toEqual([])
    const payload = toSavePayload(state)
    expect(payload.nodes).toHaveLength(3)
    const triggerIndex = payload.nodes.findIndex((node) => node.kind === 'trigger')
    const backupIndex = payload.nodes.findIndex((node) => node.kind === 'server' && !node.is_root)
    expect(payload.edges).toEqual([
      { from: 0, to: triggerIndex },
      { from: triggerIndex, to: backupIndex },
    ])
    expect(payload.nodes[0].is_root).toBe(true)
    expect(payload.nodes[triggerIndex]).toMatchObject({
      kind: 'trigger',
      subject: 'self',
      action: 'ban_suspected',
    })
  })

  it('原节点恢复添加即连根且优先级默认 1', () => {
    let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
    state = addServer(state, 8)
    state = addTrigger(state, { subject: 'root', action: 'recovered' })
    const recovery = state.nodes.find((node) => node.subject === 'root')!
    expect(recovery.priority).toBe('1')
    expect(state.edges).toContainEqual({ from: recovery.key, to: state.nodes[0].key })
    expect(recovery.x).toBeLessThan(state.nodes[0].x)
  })

  it('触发器保持单目标：连到新服务器时重指，恢复触发器只能连根，禁止指向自身所属服务器', () => {
    let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
    state = addServer(state, 8)
    state = addServer(state, 9)
    state = addTrigger(state, { subject: 'self', action: 'ban_banned' })
    const root = state.nodes[0]
    const trigger = state.nodes.find((node) => node.kind === 'trigger')!
    const [backupA, backupB] = state.nodes.filter((node) => node.kind === 'server' && !node.isRoot)
    state = connect(state, root.key, trigger.key)
    state = connect(state, trigger.key, backupA.key)
    state = connect(state, trigger.key, backupB.key)
    const outgoing = state.edges.filter((edge) => edge.from === trigger.key)
    expect(outgoing).toHaveLength(1)
    expect(outgoing[0].to).toBe(backupB.key)
    // 禁止指向所属服务器（root -> trigger -> root）
    expect(canConnect(state, trigger.key, root.key).ok).toBe(false)
    expect(connect(state, trigger.key, root.key).edges).toEqual(state.edges)
    // 恢复触发器只能指向根。
    state = addTrigger(state, { subject: 'root', action: 'recovered' })
    const recovery = state.nodes.find((node) => node.subject === 'root')!
    expect(canConnect(state, recovery.key, backupA.key).ok).toBe(false)
    expect(connect(state, recovery.key, backupA.key).edges).toEqual(state.edges)
    expect(canConnect(state, root.key, recovery.key).ok).toBe(false)
  })

  it('根与当前运行服务器不可删除；已切换状态清空图后校验仍可通过', () => {
    let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
    state = addServer(state, 8)
    const root = state.nodes[0]
    const backup = state.nodes[1]
    expect(removeNode(state, root.key)).toBe(state)
    const asActive = { ...state, activeServerId: 8 }
    expect(removeNode(asActive, backup.key)).toBe(asActive)
    const cleared = clearGraph(asActive)
    expect(cleared.nodes).toHaveLength(1)
    expect(cleared.edges).toEqual([])
    expect(validateGraph(cleared)).toEqual([])
    expect(toSavePayload(cleared)).toEqual({ chain_id: 1, seq: 0, nodes: [], edges: [] })
  })

  it('非根环与重复条件会被拒绝并标记问题节点', () => {
    let loop = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
    loop = addServer(loop, 8)
    loop = addServer(loop, 9)
    loop = addTrigger(loop, { subject: 'self', action: 'ban_banned' })
    loop = addTrigger(loop, { subject: 'self', action: 'ban_suspected' })
    loop = addTrigger(loop, { subject: 'self', action: 'agent_offline' })
    const lroot = loop.nodes[0]
    const [lt1, lt2, lt3] = loop.nodes.filter((node) => node.kind === 'trigger')
    const [la, lb] = loop.nodes.filter((node) => node.kind === 'server' && !node.isRoot)
    loop = connect(loop, lroot.key, lt1.key)
    loop = connect(loop, lt1.key, la.key)
    loop = connect(loop, la.key, lt2.key)
    loop = connect(loop, lt2.key, lb.key)
    loop = connect(loop, lb.key, lt3.key)
    loop = connect(loop, lt3.key, la.key)
    const issues = validateGraphIssues(loop)
    const cycleIssue = issues.find((issue) => issue.message.includes('非根环'))
    expect(cycleIssue).toBeTruthy()
    expect(cycleIssue?.nodeKeys?.length).toBeGreaterThan(0)
  })

  it('自动布局按列实际宽度留对称间距并纵向居中', () => {
    let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
    state = addServer(state, 8)
    state = addTrigger(state, { subject: 'self', action: 'ban_banned' })
    const root = state.nodes[0]
    const trigger = state.nodes.find((node) => node.kind === 'trigger')!
    const backup = state.nodes.find((node) => node.kind === 'server' && node.serverId === 8)!
    state = connect(state, root.key, trigger.key)
    state = connect(state, trigger.key, backup.key)
    state = autoLayout(state)
    const pRoot = state.nodes.find((node) => node.key === root.key)!
    const pTrig = state.nodes.find((node) => node.key === trigger.key)!
    const pBack = state.nodes.find((node) => node.key === backup.key)!
    expect(pRoot.x).toBe(0)
    expect(pTrig.x).toBe(CARD_W + COL_GAP)
    expect(pBack.x).toBe(CARD_W + COL_GAP + TRIGGER_W + COL_GAP)
    // 每列单节点围绕 y=0 居中，端口中线对齐 y=0
    expect(pRoot.y + CARD_H / 2).toBe(0)
    expect(pTrig.y + TRIGGER_H / 2).toBe(0)
    expect(pBack.y + CARD_H / 2).toBe(0)
  })

  it('手动拖拽与连线/删边不触发自动重排，拖入定位落在指定坐标中心', () => {
    let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
    state = addTrigger(state, { subject: 'self', action: 'ban_suspected' }, { x: 500, y: 200 })
    const trig = state.nodes.find((node) => node.kind === 'trigger')!
    expect(trig.x).toBe(Math.round(500 - TRIGGER_W / 2))
    expect(trig.y).toBe(Math.round(200 - TRIGGER_H / 2))
    state = addServer(state, 8, { x: 850, y: 240 })
    const backup = state.nodes.find((node) => node.serverId === 8)!
    state = moveNode(state, backup.key, 920, 310)
    state = connect(state, state.nodes[0].key, trig.key)
    state = connect(state, trig.key, backup.key)
    expect(state.nodes.find((node) => node.key === backup.key)).toMatchObject({ x: 920, y: 310 })
    state = removeEdge(state, trig.key, backup.key)
    expect(state.nodes.find((node) => node.key === backup.key)).toMatchObject({ x: 920, y: 310 })
  })

  it('上下文校验覆盖 NAT 端口段、跨跳复用、非直连封禁触发器、节点定位', () => {
    const serverMap = new Map<number, Server>([
      [
        7,
        makeServer({ id: 7, alias: 'Root', allowed_ports: [{ pub_start: 10000, pub_end: 10010 }] }),
      ],
      [8, makeServer({ id: 8, alias: 'Backup-NonDirect', non_direct: true })],
      [9, makeServer({ id: 9, alias: 'Backup-OtherHop' })],
      [10, makeServer({ id: 10, alias: 'External-Exit', kind: 'external' })],
      [11, makeServer({ id: 11, alias: 'Exit-NAT', machine_type: 'nat', allowed_ports: [] })],
    ])
    let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
    state = setServerListenPort(state, 's0', '20000')
    state = addServer(state, 8)
    state = addTrigger(state, { subject: 'self', action: 'ban_suspected' })
    state = addTrigger(state, { subject: 'self', action: 'agent_offline' })
    const [tSelf, tOffline] = state.nodes.filter((n) => n.kind === 'trigger')
    const backup = state.nodes.find((n) => n.serverId === 8)!
    state = connect(state, 's0', tSelf.key)
    state = connect(state, tSelf.key, backup.key)
    // 非直连托管节点不允许 ban 触发器，但允许 Agent 离线/流量负载触发器。
    expect(canConnect(state, backup.key, tSelf.key, { serverMap }).ok).toBe(false)
    expect(canConnect(state, backup.key, tOffline.key, { serverMap }).ok).toBe(true)
    state = connect(state, backup.key, tOffline.key)
    state = connect(state, tOffline.key, 's0')

    const issues = validateGraphIssues(state, {
      seq: 0,
      totalHops: 2,
      hopRole: 'entry',
      primaryIsExternal: false,
      serverMap,
      blockedServerIds: new Set([8]),
    })
    expect(issues.some((i) => i.message.includes('可用段内') && i.nodeKeys?.includes('s0'))).toBe(
      true,
    )
    expect(
      issues.some((i) => i.message.includes('其他跳') && i.nodeKeys?.includes(backup.key)),
    ).toBe(true)
    // 现有 graph 中 backup 仍通过 root 的 ban 触发器作为目标；非直连只影响 ban 的所有者校验。
    expect(
      issues.some((i) => i.message.includes('非直连') && i.nodeKeys?.includes(tSelf.key)),
    ).toBe(false)

    // 列表资格检查
    expect(serverEligibility(serverMap.get(7)!, state, { hopRole: 'entry' })).toEqual({
      eligible: false,
      reason: '已在图中',
    })
    expect(
      serverEligibility(serverMap.get(9)!, state, {
        hopRole: 'entry',
        blockedServerIds: new Set([9]),
      }),
    ).toEqual({ eligible: false, reason: '其他跳已用' })
    expect(serverEligibility(serverMap.get(10)!, state, { hopRole: 'entry' })).toEqual({
      eligible: false,
      reason: '仅可作出口',
    })
    expect(serverEligibility(serverMap.get(11)!, state, { hopRole: 'entry' })).toEqual({
      eligible: false,
      reason: '无入站能力',
    })
  })

  it('触发器入边唯一：上游改连时替换原来源', () => {
    let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
    state = addServer(state, 8)
    state = addTrigger(state, { subject: 'self', action: 'ban_suspected' })
    const root = state.nodes[0]
    const spare = state.nodes[1]
    const trigger = state.nodes.find((node) => node.kind === 'trigger')!
    state = connect(state, root.key, trigger.key)
    expect(state.edges.filter((edge) => edge.to === trigger.key)).toHaveLength(1)
    const next = connect(state, spare.key, trigger.key)
    const after = next.edges.filter((edge) => edge.to === trigger.key)
    expect(after).toHaveLength(1)
    expect(after[0].from).toBe(spare.key)
  })

  it('Agent 离线与流量负载触发器带默认配置并保持卡片高度/载荷透传', () => {
    let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
    state = addServer(state, 8)
    state = addTrigger(state, { subject: 'self', action: 'agent_offline' })
    state = addTrigger(state, { subject: 'self', action: 'traffic_load' })
    const [offline, traffic] = state.nodes.filter((n) => n.kind === 'trigger')
    expect(offline).toMatchObject({
      priority: '',
      timeoutValue: '5',
      timeoutUnit: 'minute',
    })
    expect(traffic).toMatchObject({
      priority: '',
      thresholdValue: '80',
      thresholdUnit: 'percent',
    })
    expect(triggerHeight(offline)).toBe(TRIGGER_CONFIG_H)
    expect(triggerHeight(traffic)).toBe(TRIGGER_CONFIG_H)
    expect(triggerHeight({ kind: 'trigger', action: 'ban_banned' })).toBe(TRIGGER_H)
    expect(triggerLabel(offline)).toBe('Agent 离线')
    expect(triggerSource(offline)).toBe('本机')
    const root = state.nodes[0]
    const backup = state.nodes.find((n) => n.serverId === 8)!
    state = connect(state, root.key, offline.key)
    state = connect(state, offline.key, backup.key)
    state = connect(state, root.key, traffic.key)
    state = connect(state, traffic.key, backup.key)
    const payload = toSavePayload(state)
    const triggerPayloads = payload.nodes.filter((n) => n.kind === 'trigger')
    expect(triggerPayloads[0].config).toEqual({ timeout_value: 5, timeout_unit: 'minute' })
    expect(triggerPayloads[1].config).toEqual({ threshold_value: 80, threshold_unit: 'percent' })
    expect(editorTriggerConfig(offline)).toEqual({ timeout_value: 5, timeout_unit: 'minute' })
  })

  it('Agent 离线/流量负载配置校验范围与小数/单位', () => {
    const base = () => {
      let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
      state = addServer(state, 8)
      state = addTrigger(state, { subject: 'self', action: 'agent_offline' })
      state = addTrigger(state, { subject: 'self', action: 'traffic_load' })
      const [offline, traffic] = state.nodes.filter((n) => n.kind === 'trigger')
      const root = state.nodes[0]
      const backup = state.nodes.find((n) => n.serverId === 8)!
      state = connect(state, root.key, offline.key)
      state = connect(state, offline.key, backup.key)
      state = connect(state, root.key, traffic.key)
      state = connect(state, traffic.key, backup.key)
      return { state, offline, traffic, backup }
    }
    const { state, offline, traffic, backup } = base()
    // 默认有效。
    expect(validateGraph(state)).toEqual([])
    // 9 秒低于 10 秒下限。
    let invalid = setTimeoutUnit(setTimeoutValue(state, offline.key, '9'), offline.key, 'second')
    expect(validateGraphIssues(invalid).some((i) => i.message.includes('10 秒到 24 小时'))).toBe(
      true,
    )
    // 25 小时超过 24 小时上限。
    invalid = setTimeoutUnit(setTimeoutValue(state, offline.key, '25'), offline.key, 'hour')
    expect(validateGraphIssues(invalid).some((i) => i.message.includes('10 秒到 24 小时'))).toBe(
      true,
    )
    // 10 秒 / 24 小时边界有效。
    expect(validateGraph(setTimeoutValue(state, offline.key, '10'))).toEqual([])
    expect(
      validateGraph(setTimeoutUnit(setTimeoutValue(state, offline.key, '24'), offline.key, 'hour')),
    ).toEqual([])
    // 流量百分比超过 100 拒绝；小数 GB/TB 允许；上限 1000000 拒绝。
    expect(
      validateGraphIssues(setThresholdValue(state, traffic.key, '100.1')).some((i) =>
        i.message.includes('(0, 100]'),
      ),
    ).toBe(true)
    expect(
      validateGraph(
        setThresholdValue(setThresholdUnit(state, traffic.key, 'GB'), traffic.key, '0.5'),
      ),
    ).toEqual([])
    expect(
      validateGraph(
        setThresholdValue(setThresholdUnit(state, traffic.key, 'TB'), traffic.key, '1.5'),
      ),
    ).toEqual([])
    expect(
      validateGraphIssues(
        setThresholdValue(setThresholdUnit(state, traffic.key, 'TB'), traffic.key, '1000000.1'),
      ).some((i) => i.message.includes('(0, 1000000]')),
    ).toBe(true)
    // 非法空值/负数。
    expect(validateGraphIssues(setTimeoutValue(state, offline.key, '')).length).toBeGreaterThan(0)
    expect(validateGraphIssues(setThresholdValue(state, traffic.key, '-1')).length).toBeGreaterThan(
      0,
    )
    // 外部直链节点不允许连接 self 触发器。
    const externals = new Map<number, Server>([
      [7, makeServer({ id: 7 })],
      [8, makeServer({ id: 8, alias: 'External', kind: 'external' })],
    ])
    expect(canConnect(state, backup.key, offline.key, { serverMap: externals }).ok).toBe(false)
  })

  it('外部直链节点拒绝连接离线和流量触发器', () => {
    const serverMap = new Map<number, Server>([
      [7, makeServer({ id: 7 })],
      [8, makeServer({ id: 8, alias: 'External', kind: 'external' })],
    ])
    let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 7 })
    state = addServer(state, 8)
    state = addTrigger(state, { subject: 'self', action: 'agent_offline' })
    state = addTrigger(state, { subject: 'self', action: 'traffic_load' })
    const [offline, traffic] = state.nodes.filter((n) => n.kind === 'trigger')
    const external = state.nodes.find((n) => n.serverId === 8)!
    expect(canConnect(state, external.key, offline.key, { serverMap })).toEqual({
      ok: false,
      reason: '外部直链节点没有 Agent 与主机流量统计',
    })
    expect(canConnect(state, external.key, traffic.key, { serverMap }).ok).toBe(false)
  })
})
