import { describe, expect, it } from 'vitest'
import { formatBalanceRechargeMultiplier, roundBalanceAmount } from '../paymentMultiplier'

describe('balance recharge multiplier display', () => {
  it('rounds the ordinary wallet before calculating the gift on that credit', () => {
    const credit = roundBalanceAmount(1.38 * 7.25, 2)
    expect(credit).toBe(10.01)
    expect(roundBalanceAmount(credit * 7.1234 / 100, 8)).toBe(0.71305234)
    expect(roundBalanceAmount(-2.175, 2)).toBe(-2.18)
  })

  it('formats balance recharge multiplier with up to six decimals', () => {
    expect(formatBalanceRechargeMultiplier(0.140845)).toBe('0.140845')
    expect(formatBalanceRechargeMultiplier(0.15)).toBe('0.15')
    expect(formatBalanceRechargeMultiplier(0.5)).toBe('0.50')
    expect(formatBalanceRechargeMultiplier(1)).toBe('1.00')
    expect(formatBalanceRechargeMultiplier(0.1408454)).toBe('0.140845')
    expect(formatBalanceRechargeMultiplier(Number.NaN)).toBe('1.00')
  })
})
