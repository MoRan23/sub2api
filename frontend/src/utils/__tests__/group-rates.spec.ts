import { describe, expect, it } from 'vitest'
import { siteMinutes, validatePeriods } from '../group-rates'

describe('group pricing periods', () => {
  it('converts site time across dates, including DST gaps', () => {
    const shanghai = siteMinutes('Asia/Shanghai')
    expect(shanghai.toISO('2026-12-24T00:30')).toBe('2026-12-23T16:30:00.000Z')
    expect(shanghai.fromISO('2026-12-23T16:30:00Z')).toBe('2026-12-24T00:30')
    const ny = siteMinutes('America/New_York')
    expect(ny.toISO('2026-03-08T02:30')).toBe('')
    expect(ny.toISO('2026-03-08T03:30')).toBe('2026-03-08T07:30:00.000Z')
  })

  it('rejects invalid or overlapping active periods without changing the draft order', () => {
    const first = { starts_at: '2026-12-23T23:30:00Z', ends_at: '2026-12-24T01:00:00Z', enabled: true, rate_multiplier: 1 }
    const next = { ...first, starts_at: first.ends_at, ends_at: '2026-12-24T02:00:00Z' }
    const periods = [next, first, { ...first, enabled: false }]
    expect(validatePeriods(periods)).toBeUndefined()
    expect(periods[0]).toBe(next)
    expect(validatePeriods([first, first])).toBe('overlap')
    expect(validatePeriods([{ ...first, rate_multiplier: 0 }])).toBe('invalidRate')
    expect(validatePeriods([{ ...first, starts_at: '' }])).toBe('invalidTime')
  })
})
