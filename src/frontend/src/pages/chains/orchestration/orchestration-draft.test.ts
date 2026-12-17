import { describe, expect, it } from 'vitest'
import type { ChainHop, OrchestrationTemplate } from '@/lib/types'
import {
  addServer,
  addTrigger,
  connect,
  createEditorState,
  setThresholdUnit,
  setThresholdValue,
  setTimeoutUnit,
  setTimeoutValue,
} from './orchestration-graph'
import {
  draftFromHop,
  draftFromTemplate,
  graphFromEditorState,
  resolveOrchestrationDraft,
  detachOrchestrationDraft,
  setDraftOverride,
  resetDraftOverride,
  draftOrchestrationDTO,
} from './orchestration-draft'

const template: OrchestrationTemplate = {
  id: 7,
  name: 'shared',
  revision: 2,
  usage_count: 1,
  created_at: '',
  updated_at: '',
  nodes: [
    { kind: 'server', server_id: 1, is_root: true, listen_port: 8443 },
    { kind: 'trigger', subject: 'self', action: 'ban_banned' },
    { kind: 'server', server_id: 2, listen_port: 0 },
  ],
  edges: [
    { from: 0, to: 1 },
    { from: 1, to: 2 },
  ],
}
describe('orchestration drafts', () => {
  it('clones template defaults without address or runtime state and isolates copies', () => {
    const draft = draftFromTemplate(template)
    expect(draft.template_id).toBe(7)
    expect(resolveOrchestrationDraft(draft, template).nodes.map((n) => n.listen_port)).toEqual([
      8443,
      undefined,
      0,
    ])
    draft.nodes[0].listen_port = 10
    draft.edges[0].to = 2
    expect(template.nodes[0].listen_port).toBe(8443)
    expect(template.edges[0].to).toBe(1)
  })
  it('persists explicit empty address and zero port, resets inheritance and detaches a resolved copy', () => {
    let draft = setDraftOverride(draftFromTemplate(template), 1, { address: '', listen_port: 0 })
    expect(resolveOrchestrationDraft(draft, template).nodes[0]).toMatchObject({
      address: '',
      listen_port: 0,
    })
    const detached = detachOrchestrationDraft(draft, template)
    expect(detached.template_id).toBeUndefined()
    expect(detached.nodes[0].listen_port).toBe(0)
    draft = resetDraftOverride(draft, 1, 'listen_port')
    expect(resolveOrchestrationDraft(draft, template).nodes[0].listen_port).toBe(8443)
    expect(draft.overrides).toEqual([{ server_id: 1, address: '' }])
    detached.nodes[0].listen_port = 9
    expect(template.nodes[0].listen_port).toBe(8443)
  })
  it('converts runtime IDs into input indexes while retaining binding and overrides', () => {
    const hop = {
      server_id: 2,
      orchestration: {
        template_id: 7,
        template_revision: 2,
        overrides: [{ server_id: 1, listen_port: 0 }],
        root_server_id: 1,
        active_server_id: 2,
        triggered: true,
        nodes: template.nodes.map((n, i) => ({
          ...n,
          id: 100 + i,
          priority: 0,
          online: true,
          banned: false,
        })),
        edges: [
          { from: 100, to: 101 },
          { from: 101, to: 102 },
        ],
      },
    } as ChainHop
    const draft = draftFromHop(hop)
    expect(draft.edges).toEqual(template.edges)
    expect(draft.overrides).toEqual([{ server_id: 1, listen_port: 0 }])
    const dto = draftOrchestrationDTO(draft, [], 2, template)
    expect(dto.nodes[0].listen_port).toBe(0)
    expect(dto.nodes[2].active).toBe(true)
  })
})

it('copies trigger config through runtime DTO, draft and editor graph serialization', () => {
  const hop = {
    server_id: 1,
    orchestration: {
      root_server_id: 1,
      active_server_id: 1,
      triggered: false,
      nodes: [
        {
          id: 10,
          kind: 'server',
          server_id: 1,
          is_root: true,
          priority: 0,
          online: true,
          banned: false,
        },
        {
          id: 11,
          kind: 'trigger',
          subject: 'self',
          action: 'agent_offline',
          priority: 0,
          config: { timeout_value: 10, timeout_unit: 'second' },
          online: false,
          banned: false,
        },
        { id: 12, kind: 'server', server_id: 2, priority: 0, online: true, banned: false },
        {
          id: 13,
          kind: 'trigger',
          subject: 'self',
          action: 'traffic_load',
          priority: 0,
          config: { threshold_value: 0.5, threshold_unit: 'TB' },
          online: false,
          banned: false,
        },
      ],
      edges: [
        { from: 10, to: 11 },
        { from: 11, to: 12 },
        { from: 10, to: 13 },
        { from: 13, to: 12 },
      ],
    },
  } as ChainHop
  const draft = draftFromHop(hop)
  expect(draft.nodes[1].config).toEqual({ timeout_value: 10, timeout_unit: 'second' })
  expect(draft.nodes[3].config).toEqual({ threshold_value: 0.5, threshold_unit: 'TB' })

  let state = createEditorState({ chainId: 1, seq: 0, activeServerId: 1 })
  state = addServer(state, 2)
  state = addTrigger(state, { subject: 'self', action: 'agent_offline' })
  state = addTrigger(state, { subject: 'self', action: 'traffic_load' })
  const [offline, traffic] = state.nodes.filter((node) => node.kind === 'trigger')
  const root = state.nodes[0]
  const backup = state.nodes.find((node) => node.kind === 'server' && node.serverId === 2)!
  state = setTimeoutUnit(setTimeoutValue(state, offline.key, '20'), offline.key, 'minute')
  state = setThresholdUnit(setThresholdValue(state, traffic.key, '12.5'), traffic.key, 'GB')
  state = connect(state, root.key, offline.key)
  state = connect(state, offline.key, backup.key)
  state = connect(state, root.key, traffic.key)
  state = connect(state, traffic.key, backup.key)
  const graph = graphFromEditorState(state)
  expect(graph.nodes.find((node) => node.action === 'agent_offline')?.config).toEqual({
    timeout_value: 20,
    timeout_unit: 'minute',
  })
  expect(graph.nodes.find((node) => node.action === 'traffic_load')?.config).toEqual({
    threshold_value: 12.5,
    threshold_unit: 'GB',
  })
})

it('uses the newer draft snapshot for resolution, DTO revision and detach when the catalog is older', () => {
  const newer = {
    ...draftFromTemplate(template),
    template_revision: 3,
    nodes: [
      { kind: 'server' as const, server_id: 1, is_root: true, listen_port: 9443, address: '' },
    ],
    edges: [],
  }
  expect(resolveOrchestrationDraft(newer, template).nodes).toHaveLength(1)
  expect(resolveOrchestrationDraft(newer, template).nodes[0].listen_port).toBe(9443)
  expect(draftOrchestrationDTO(newer, [], 1, template).template_revision).toBe(3)
  expect(detachOrchestrationDraft(newer, template).nodes[0].listen_port).toBe(9443)
})
