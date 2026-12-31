import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import { hasTelemetry, setTelemetry } from '@/utils/fleet'
import ImageCheckPanel from '@/components/ImageCheckPanel.vue'

describe('fleet telemetry provider', () => {
  it('adds and removes only Booty provider', () => {
    const f = { spec: { template: { spec: { config: [{ name: 'other' }] } } } }
    setTelemetry(f, { name: 'booty-telemetry', inline: [] })
    setTelemetry(f, { name: 'booty-telemetry', inline: [] })
    expect(hasTelemetry(f)).toBe(true)
    expect((f.spec.template.spec as { config: unknown[] }).config).toHaveLength(2)
    setTelemetry(f, null)
    expect(hasTelemetry(f)).toBe(false)
  })
})

describe('ImageCheckPanel', () => {
  it('shows block reasons', () => {
    const w = mount(ImageCheckPanel, {
      props: {
        report: {
          image: 'img:1',
          state: 'done',
          startedAt: '',
          vulnerabilities: { counts: { CRITICAL: 1 }, total: 1 },
          signature: { checked: true, verified: false },
          decision: { blocked: true, reasons: ['1 vulnerabilities at or above CRITICAL'] }
        }
      }
    })
    expect(w.find('[data-test="image-check-reasons"]').text()).toContain('CRITICAL')
    expect(w.text()).toContain('not verified')
  })
})
