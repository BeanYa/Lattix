import { describe, expect, it } from 'vitest'

import { availableClientPlatforms, clientPlatformLabels } from './client-platforms'

describe('subscription client platforms', () => {
  it('lists Linux alongside the other platforms', () => {
    expect(
      availableClientPlatforms([
        { platform: 'macos' },
        { platform: 'linux' },
        { platform: 'android' },
        { platform: 'linux' },
      ]),
    ).toEqual(['android', 'macos', 'linux'])
    expect(clientPlatformLabels.linux).toBe('Linux')
  })

  it('ignores unknown platforms', () => {
    expect(availableClientPlatforms([{ platform: 'plan9' }, { platform: 'universal' }])).toEqual([
      'universal',
    ])
  })
})
