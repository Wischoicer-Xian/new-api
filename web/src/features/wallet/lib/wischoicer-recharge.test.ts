/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
// Self-test for the Wischoicer wallet recharge pure logic. Run with:
//   cd web/default && bun test src/features/wallet/lib/wischoicer-recharge.test.ts
//
// Covers every backend status path, the clientRequestId idempotency/recovery
// invariant, countdown/expiry, RMB formatting, and the no-leak projection.
import { afterEach, beforeEach, describe, expect, it } from 'bun:test'

import {
  WISCHOICER_PENDING_RECHARGE_KEY,
  WISCHOICER_RECHARGE_MAX_CENTS,
  WISCHOICER_RECHARGE_MIN_CENTS,
  WISCHOICER_RECHARGE_TIERS_CENTS,
  WISCHOICER_UNIFIED_MAX_CENTS,
  WISCHOICER_UNIFIED_MIN_CENTS,
  clearPendingRecharge,
  formatCentsAsYuan,
  formatCountdown,
  getCountdown,
  getWischoicerRechargePhase,
  isWischoicerRechargeTerminal,
  isWischoicerRechargeTier,
  isWischoicerUnifiedAmountCents,
  isIntentForUser,
  newClientRequestId,
  parseWischoicerPaymentAttempt,
  readPendingRecharge,
  resolveCreateIntent,
  resolveRecoveryAction,
  SAFE_PROMOTION_KEYS,
  SAFE_RECHARGE_VIEW_KEYS,
  authoritativePayAmountCents,
  rechargeSavingsCents,
  toSafePromotion,
  toSafeRechargeList,
  toSafeRechargeView,
  writePendingRecharge,
} from './wischoicer-recharge'

// Ensure a localStorage is present for the persistence helpers. If a real one
// already exists (e.g. happy-dom registered globally by a sibling test file in
// the same process), reuse + clear it; otherwise install an in-memory shim.
function installFakeLocalStorage() {
  const existing = (globalThis as { localStorage?: Storage }).localStorage
  if (existing) {
    existing.clear()
    return
  }
  const store = new Map<string, string>()
  const ls: Storage = {
    get length() {
      return store.size
    },
    clear: () => store.clear(),
    getItem: (k: string) => (store.has(k) ? (store.get(k) as string) : null),
    key: (i: number) => [...store.keys()][i] ?? null,
    removeItem: (k: string) => {
      store.delete(k)
    },
    setItem: (k: string, v: string) => {
      store.set(k, String(v))
    },
  }
  ;(globalThis as { localStorage?: Storage }).localStorage = ls
}

describe('wischoicer recharge — tiers (#125 six quick-pick shortcuts)', () => {
  it('exposes exactly the six server tiers and no ¥1 test tier', () => {
    expect([...WISCHOICER_RECHARGE_TIERS_CENTS]).toEqual([
      1000, 2000, 5000, 10000, 20000, 50000,
    ])
    expect(WISCHOICER_RECHARGE_TIERS_CENTS).not.toContain(100)
  })

  it('quick-pick edges bound the tier range', () => {
    expect(WISCHOICER_RECHARGE_MIN_CENTS).toBe(1000)
    expect(WISCHOICER_RECHARGE_MAX_CENTS).toBe(50000)
  })

  it('accepts only the six tiers as quick picks and rejects tampered / test amounts', () => {
    for (const cents of WISCHOICER_RECHARGE_TIERS_CENTS) {
      expect(isWischoicerRechargeTier(cents)).toBe(true)
    }
    // ¥1 test amount (100) and arbitrary amounts are not quick picks — they
    // go through the unified whole-yuan check instead.
    expect(isWischoicerRechargeTier(100)).toBe(false)
    expect(isWischoicerRechargeTier(23000)).toBe(false)
    expect(isWischoicerRechargeTier(0)).toBe(false)
    expect(isWischoicerRechargeTier(-5000)).toBe(false)
  })
})

describe('wischoicer recharge — unified whole-yuan bounds (#125 Q14=A)', () => {
  it('mirrors the server bounds 1..100000 yuan in cents', () => {
    expect(WISCHOICER_UNIFIED_MIN_CENTS).toBe(100)
    expect(WISCHOICER_UNIFIED_MAX_CENTS).toBe(10_000_000)
  })

  it('accepts any whole yuan inside 1..100000 including non-tier amounts', () => {
    expect(isWischoicerUnifiedAmountCents(100)).toBe(true) // ¥1
    expect(isWischoicerUnifiedAmountCents(1700)).toBe(true) // ¥17 — six tiers reject this
    expect(isWischoicerUnifiedAmountCents(23000)).toBe(true) // ¥230 spec amount
    expect(isWischoicerUnifiedAmountCents(10_000_000)).toBe(true) // ¥100000 upper bound
  })

  it('rejects zero, negatives, fractional yuan, non-integers and the upper bound +1', () => {
    expect(isWischoicerUnifiedAmountCents(0)).toBe(false)
    expect(isWischoicerUnifiedAmountCents(-100)).toBe(false)
    expect(isWischoicerUnifiedAmountCents(1050)).toBe(false) // ¥10.5 fractional yuan
    expect(isWischoicerUnifiedAmountCents(17.5)).toBe(false) // non-integer cents
    expect(isWischoicerUnifiedAmountCents(10_000_100)).toBe(false) // ¥100001
    expect(isWischoicerUnifiedAmountCents(Number.NaN)).toBe(false)
    expect(isWischoicerUnifiedAmountCents(Number.POSITIVE_INFINITY)).toBe(false)
  })
})

describe('wischoicer recharge — status state machine', () => {
  it('maps every backend status to its user-facing phase', () => {
    expect(getWischoicerRechargePhase('PENDING_PAYMENT')).toBe(
      'pending_payment'
    )
    expect(getWischoicerRechargePhase('CREDITING')).toBe('crediting')
    expect(getWischoicerRechargePhase('SUCCESS')).toBe('success')
    expect(getWischoicerRechargePhase('CLOSED')).toBe('closed')
    expect(getWischoicerRechargePhase('CREDIT_FAILED')).toBe('credit_failed')
  })

  it('maps the unified aggregateStatus enum onto the same phases (#125)', () => {
    // Pending pay: still awaiting the scan.
    expect(getWischoicerRechargePhase('PENDING_PAY')).toBe('pending_payment')
    // Fulfillment family: money received, crediting in progress.
    expect(getWischoicerRechargePhase('PAYMENT_SUCCESS_FULFILLING')).toBe(
      'crediting'
    )
    expect(getWischoicerRechargePhase('FULFILLING')).toBe('crediting')
    expect(getWischoicerRechargePhase('FULFILLING_RETRYING')).toBe('crediting')
    expect(getWischoicerRechargePhase('COMPLETED')).toBe('success')
    expect(getWischoicerRechargePhase('CLOSED')).toBe('closed')
    // Settlement anomaly is a user-facing failure.
    expect(getWischoicerRechargePhase('PAYMENT_EXCEPTION')).toBe(
      'credit_failed'
    )
  })

  it('maps REFUNDED to its own terminal phase and refund-in-flight states to unknown', () => {
    expect(getWischoicerRechargePhase('REFUNDED')).toBe('refunded')
    for (const inFlight of [
      'AWAITING_MANUAL_REFUND',
      'REFUND_FENCING',
      'REFUND_VERIFYING',
      'REFUND_BLOCKED_REVIEW',
    ]) {
      expect(getWischoicerRechargePhase(inFlight)).toBe('unknown')
    }
  })

  it('collapses unknown / missing status to a neutral phase (not success)', () => {
    expect(getWischoicerRechargePhase('SOMETHING_NEW')).toBe('unknown')
    expect(getWischoicerRechargePhase(undefined)).toBe('unknown')
    expect(getWischoicerRechargePhase(null)).toBe('unknown')
    expect(getWischoicerRechargePhase('')).toBe('unknown')
  })

  it('treats success / closed / credit_failed / refunded as terminal', () => {
    expect(isWischoicerRechargeTerminal('success')).toBe(true)
    expect(isWischoicerRechargeTerminal('closed')).toBe(true)
    expect(isWischoicerRechargeTerminal('credit_failed')).toBe(true)
    expect(isWischoicerRechargeTerminal('refunded')).toBe(true)
    // Pending, crediting and unknown must keep polling.
    expect(isWischoicerRechargeTerminal('pending_payment')).toBe(false)
    expect(isWischoicerRechargeTerminal('crediting')).toBe(false)
    expect(isWischoicerRechargeTerminal('unknown')).toBe(false)
  })
})

describe('wischoicer recharge — RMB formatting', () => {
  it('formats integer cents as yuan with two decimals', () => {
    expect(formatCentsAsYuan(5000)).toBe('50.00')
    expect(formatCentsAsYuan(10000)).toBe('100.00')
    expect(formatCentsAsYuan(20000)).toBe('200.00')
    expect(formatCentsAsYuan(50000)).toBe('500.00')
    expect(formatCentsAsYuan(100)).toBe('1.00')
  })

  it('never surfaces a raw quota integer', () => {
    // amountCents is always a money amount in cents, never the internal quota.
    expect(formatCentsAsYuan(5000)).not.toMatch(/^\d{6,}$/)
  })
})

describe('wischoicer recharge — clientRequestId idempotency & recovery', () => {
  beforeEach(installFakeLocalStorage)
  afterEach(() => {
    clearPendingRecharge()
  })

  it('mints a unique key per call within the 1–64 char server limit', () => {
    const a = newClientRequestId()
    const b = newClientRequestId()
    expect(a).not.toBe(b)
    expect(a.length).toBeGreaterThan(0)
    expect(a.length).toBeLessThanOrEqual(64)
    expect(b.length).toBeLessThanOrEqual(64)
  })

  it('persists and recovers the in-flight order so refresh does not re-create', () => {
    expect(readPendingRecharge()).toBeNull()
    const order = {
      orderNo: 'ORD123',
      clientRequestId: newClientRequestId(),
      amountCents: 10000,
      expireTime: 1_700_000_000,
    }
    writePendingRecharge(order)
    expect(readPendingRecharge()).toEqual(order)
  })

  it('persists the intent BEFORE the orderNo is known (lost-response shape)', () => {
    // createOrder writes {clientRequestId, amountCents} before the POST; if the
    // response drops, the row has no orderNo and must still round-trip.
    expect(readPendingRecharge()).toBeNull()
    writePendingRecharge({ clientRequestId: 'rc-pre', amountCents: 5000 })
    const read = readPendingRecharge()
    expect(read).not.toBeNull()
    expect(read).toEqual({ clientRequestId: 'rc-pre', amountCents: 5000 })
    expect(read?.orderNo).toBeUndefined()
    expect(read?.expireTime).toBeUndefined()
  })

  it('clears the persisted order on terminal resolution', () => {
    writePendingRecharge({
      orderNo: 'ORD456',
      clientRequestId: 'rc-x',
      amountCents: 5000,
      expireTime: 1_700_000_000,
    })
    expect(readPendingRecharge()).not.toBeNull()
    clearPendingRecharge()
    expect(readPendingRecharge()).toBeNull()
  })

  it('ignores corrupt persisted data instead of crashing', () => {
    const ls = (globalThis as { localStorage: Storage }).localStorage
    ls.setItem(WISCHOICER_PENDING_RECHARGE_KEY, '{not json')
    expect(readPendingRecharge()).toBeNull()
    ls.setItem(
      WISCHOICER_PENDING_RECHARGE_KEY,
      JSON.stringify({ orderNo: 123, clientRequestId: 'x' })
    )
    expect(readPendingRecharge()).toBeNull()
  })

  it('survives a lost create response without producing a duplicate order', () => {
    // R2 P1 scenario: server created the order but the response dropped.
    // 1) createOrder persisted the intent BEFORE the POST (no orderNo yet).
    writePendingRecharge({ clientRequestId: 'rc-lost', amountCents: 5000 })
    // 2) On retry the SAME amount MUST reuse the SAME key (idempotent re-fetch),
    //    never mint a new one that would create a second pending order.
    const retry = resolveCreateIntent(readPendingRecharge(), 5000)
    expect(retry).toEqual({ clientRequestId: 'rc-lost', reused: true })
    // 3) On refresh the orderNo is still unknown, so recovery re-POSTs with the
    //    same key instead of abandoning the order the server already created.
    expect(resolveRecoveryAction(readPendingRecharge())).toBe('repost')
  })
})

describe('wischoicer recharge — countdown / expiry', () => {
  it('counts down remaining seconds and flips to expired at zero', () => {
    const now = 1_700_000_000
    expect(getCountdown(now + 125, now)).toEqual({
      remainingSeconds: 125,
      expired: false,
    })
    expect(getCountdown(now + 1, now)).toEqual({
      remainingSeconds: 1,
      expired: false,
    })
    expect(getCountdown(now, now)).toEqual({
      remainingSeconds: 0,
      expired: true,
    })
    expect(getCountdown(now - 10, now)).toEqual({
      remainingSeconds: 0,
      expired: true,
    })
  })

  it('treats non-finite expireTime as already expired', () => {
    expect(getCountdown(Number.NaN, 1).expired).toBe(true)
  })

  it('formats seconds as MM:SS', () => {
    expect(formatCountdown(125)).toBe('02:05')
    expect(formatCountdown(59)).toBe('00:59')
    expect(formatCountdown(0)).toBe('00:00')
    expect(formatCountdown(-5)).toBe('00:00')
  })
})

describe('wischoicer recharge — intent decisions (pure)', () => {
  it('resolveCreateIntent reuses the same key for an in-flight same-amount intent', () => {
    const decision = resolveCreateIntent(
      { clientRequestId: 'rc-same', amountCents: 5000 },
      5000
    )
    expect(decision.reused).toBe(true)
    expect(decision.clientRequestId).toBe('rc-same')
  })

  it('resolveCreateIntent mints a fresh key for a different amount (new intent)', () => {
    const decision = resolveCreateIntent(
      { clientRequestId: 'rc-same', amountCents: 5000 },
      10000
    )
    expect(decision.reused).toBe(false)
    expect(decision.clientRequestId).not.toBe('rc-same')
    expect(decision.clientRequestId.length).toBeGreaterThan(0)
  })

  it('resolveCreateIntent mints a fresh key when there is no prior intent', () => {
    const decision = resolveCreateIntent(null, 20000)
    expect(decision.reused).toBe(false)
    expect(decision.clientRequestId.length).toBeGreaterThan(0)
  })

  it('resolveRecoveryAction routes by whether the orderNo is known', () => {
    expect(resolveRecoveryAction(null)).toBe('none')
    expect(
      resolveRecoveryAction({ clientRequestId: 'rc', amountCents: 5000 })
    ).toBe('repost')
    expect(
      resolveRecoveryAction({
        clientRequestId: 'rc',
        amountCents: 5000,
        orderNo: 'ORD1',
      })
    ).toBe('get')
  })

  it('isIntentForUser only matches an intent attributed to the current user', () => {
    expect(
      isIntentForUser(
        { clientRequestId: 'rc', amountCents: 5000, uid: 'A' },
        'A'
      )
    ).toBe(true)
    // Mismatched user, missing uid, or null current uid must never match — so a
    // foreign / stale intent is never reused or re-POSTed.
    expect(
      isIntentForUser(
        { clientRequestId: 'rc', amountCents: 5000, uid: 'A' },
        'B'
      )
    ).toBe(false)
    expect(
      isIntentForUser({ clientRequestId: 'rc', amountCents: 5000 }, 'A')
    ).toBe(false)
    expect(
      isIntentForUser(
        { clientRequestId: 'rc', amountCents: 5000, uid: 'A' },
        null
      )
    ).toBe(false)
    expect(isIntentForUser(null, 'A')).toBe(false)
  })
})

describe('wischoicer recharge — no-leak projection', () => {
  it('keeps only browser-safe fields off a well-formed payload', () => {
    const view = toSafeRechargeView({
      orderNo: 'ORD1',
      amountCents: 5000,
      currency: 'CNY',
      status: 'PENDING_PAYMENT',
      codeUrl: 'weixin://wxpay/bizpayurl?pr=xxx',
      expireTime: 1_700_000_100,
    })
    expect(view).toEqual({
      orderNo: 'ORD1',
      amountCents: 5000,
      currency: 'CNY',
      status: 'PENDING_PAYMENT',
      codeUrl: 'weixin://wxpay/bizpayurl?pr=xxx',
      expireTime: 1_700_000_100,
    })
  })

  it('drops any internal field a downstream might ever leak', () => {
    const view = toSafeRechargeView({
      orderNo: 'ORD2',
      amountCents: 10000,
      currency: 'CNY',
      status: 'SUCCESS',
      // Everything below this line is forbidden in the browser.
      quota: 987654321,
      token: 'super-secret-internal-token',
      code: 'CREDIT_USER_UNAVAILABLE',
      httpStatus: 409,
      serviceName: 'wischoicer-billing',
      newApiUserId: 42,
      internalTrace: '0xaf',
    })
    // No key outside the safe allow-list may survive the projection.
    const allowed = new Set<string>(SAFE_RECHARGE_VIEW_KEYS)
    for (const key of Object.keys(view)) {
      expect(allowed.has(key)).toBe(true)
    }
    // Spot-check the most dangerous fields are absent.
    expect(view).not.toHaveProperty('quota')
    expect(view).not.toHaveProperty('token')
    expect(view).not.toHaveProperty('code')
    expect(view).not.toHaveProperty('serviceName')
    expect(view).not.toHaveProperty('newApiUserId')
    expect(view).not.toHaveProperty('httpStatus')
  })

  it('coerces missing/invalid fields to safe defaults instead of leaking undefined state', () => {
    const view = toSafeRechargeView({ status: 'PENDING_PAYMENT' })
    expect(view.orderNo).toBe('')
    expect(view.amountCents).toBe(0)
    expect(view.currency).toBe('CNY')
    expect(view.status).toBe('PENDING_PAYMENT')
    expect(view.codeUrl).toBeUndefined()
    expect(toSafeRechargeView(null).status).toBe('')
    expect(toSafeRechargeView(undefined).currency).toBe('CNY')
  })

  it('projects paidTime through (forward-compatible with the PR#19 façade)', () => {
    expect(
      toSafeRechargeView({
        orderNo: 'ORD3',
        amountCents: 5000,
        currency: 'CNY',
        status: 'SUCCESS',
        paidTime: 1_700_000_200,
      }).paidTime
    ).toBe(1_700_000_200)
  })

  it('projects createTime (#99) so every history row has a real creation time', () => {
    const closed = toSafeRechargeView({
      orderNo: 'WB-CLOSED',
      amountCents: 5000,
      currency: 'CNY',
      status: 'CLOSED',
      createTime: 1_700_000_200,
      source: 'workbench',
      quota: 1,
    })
    expect(closed.createTime).toBe(1_700_000_200)
    expect(closed).not.toHaveProperty('source')
    expect(closed).not.toHaveProperty('quota')
    // Non-finite / non-number values are dropped rather than leaking NaN.
    expect(
      toSafeRechargeView({ orderNo: 'X', createTime: 'nope' }).createTime
    ).toBeUndefined()
    expect(
      toSafeRechargeView({ orderNo: 'Y', createTime: Number.NaN }).createTime
    ).toBeUndefined()
  })

  it('toSafeRechargeList projects every item and strips internals on the list path', () => {
    const items = toSafeRechargeList([
      {
        orderNo: 'A',
        amountCents: 5000,
        currency: 'CNY',
        status: 'SUCCESS',
        paidTime: 1,
        quota: 987654321,
        token: 't',
      },
      {
        orderNo: 'B',
        amountCents: 10000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        internalTrace: '0xaf',
      },
    ])
    expect(items).toHaveLength(2)
    expect(items[0].orderNo).toBe('A')
    expect(items[0].paidTime).toBe(1)
    expect(items[0]).not.toHaveProperty('quota')
    expect(items[0]).not.toHaveProperty('token')
    expect(items[1]).not.toHaveProperty('internalTrace')
    // Mixed workbench + API orders (#99): createTime survives, source never does.
    const mixed = toSafeRechargeList([
      { orderNo: 'W', amountCents: 1, status: 'SUCCESS', createTime: 10, paidTime: 11, source: 'workbench' },
      { orderNo: 'A', amountCents: 1, status: 'PENDING_PAYMENT', createTime: 12, codeUrl: 'weixin://x' },
    ])
    expect(mixed.map((m) => m.createTime)).toEqual([10, 12])
    for (const m of mixed) {
      expect(m).not.toHaveProperty('source')
      const allowed = new Set<string>(SAFE_RECHARGE_VIEW_KEYS)
      for (const key of Object.keys(m)) expect(allowed.has(key)).toBe(true)
    }
    // Non-array inputs collapse to an empty list, never throw.
    expect(toSafeRechargeList(null)).toEqual([])
    expect(toSafeRechargeList('nope')).toEqual([])
    expect(toSafeRechargeList(undefined)).toEqual([])
  })
})

describe('wischoicer recharge — authoritative payment & promotion config (#98)', () => {
  it('projects only the authoritative pay fields and never derives pay from a discount', () => {
    const view = toSafeRechargeView({
      orderNo: 'ORD-P',
      amountCents: 5000,
      currency: 'CNY',
      status: 'PENDING_PAYMENT',
      payAmountCents: 4500,
      discountBasisPoints: 9000,
      quota: 987654321,
      token: 't',
      serviceName: 'wischoicer-billing',
    })
    expect(view.payAmountCents).toBe(4500)
    expect(view.discountBasisPoints).toBe(9000)
    // 4500 is the frozen server value; a client-side 5000*9000/10000 would
    // coincidentally match here, but the source is the response field only.
    expect(authoritativePayAmountCents(view)).toBe(4500)
    expect(rechargeSavingsCents(view)).toBe(500)
    expect(authoritativePayAmountCents(toSafeRechargeView({
      orderNo: 'ORD-NO-PAY', amountCents: 5000, discountBasisPoints: 0,
    }))).toBe(5000)
    expect(rechargeSavingsCents(toSafeRechargeView({
      orderNo: 'ORD-NO-PAY', amountCents: 5000, discountBasisPoints: 0,
    }))).toBe(0)
    const allowed = new Set<string>(SAFE_RECHARGE_VIEW_KEYS)
    for (const key of Object.keys(view)) {
      expect(allowed.has(key)).toBe(true)
    }
    expect(view).not.toHaveProperty('quota')
    expect(view).not.toHaveProperty('token')
    expect(view).not.toHaveProperty('serviceName')
  })

  it('projects only the display-safe promotion config fields', () => {
    const view = toSafePromotion({
      currency: 'CNY',
      campaignName: '九折活动',
      discountBasisPoints: 9000,
      startAt: 1_700_000_000,
      endAt: 1_700_086_400,
      active: true,
      quota: 987654321,
      token: 't',
      billingService: 'wischoicer-billing',
      internalCode: 'PROMOTION_UNAVAILABLE',
    })
    expect(view.campaignName).toBe('九折活动')
    expect(view.discountBasisPoints).toBe(9000)
    expect(view.startAt).toBe(1_700_000_000)
    expect(view.endAt).toBe(1_700_086_400)
    expect(view.active).toBe(true)
    const allowed = new Set<string>(SAFE_PROMOTION_KEYS)
    for (const key of Object.keys(view)) {
      expect(allowed.has(key)).toBe(true)
    }
    // No activity means full price and no promotion block.
    expect(toSafePromotion({ discountBasisPoints: 10000, active: false })).toEqual({
      currency: 'CNY',
      discountBasisPoints: 10000,
      active: false,
    })
  })

  it('fail-closes on a 200 body with a missing or out-of-range discount (never a default discount)', () => {
    // 无效配置一律返回 null，调用方据此禁用下单，绝不退化成默认折扣。
    expect(toSafePromotion(null)).toBeNull()
    expect(toSafePromotion(undefined)).toBeNull()
    expect(toSafePromotion({ campaignName: 'bad', active: true })).toBeNull()
    expect(toSafePromotion({ discountBasisPoints: 0, active: true })).toBeNull()
    expect(toSafePromotion({ discountBasisPoints: 4999, active: true })).toBeNull()
    expect(toSafePromotion({ discountBasisPoints: 10001, active: true })).toBeNull()
    expect(toSafePromotion({ discountBasisPoints: Number.NaN })).toBeNull()
  })
})

describe('wischoicer recharge — unified intent flag round-trip (#125)', () => {
  beforeEach(installFakeLocalStorage)
  afterEach(() => {
    clearPendingRecharge()
  })

  it('persists and reads back the unified flag with the intent', () => {
    writePendingRecharge({
      clientRequestId: 'crid-unified',
      amountCents: 23000,
      uid: '42',
      orderNo: '2A7B9C00000000000000',
      expireTime: 1798002000,
      unified: true,
    })
    const pending = readPendingRecharge()
    expect(pending?.unified).toBe(true)
    expect(pending?.orderNo).toBe('2A7B9C00000000000000')
  })

  it('leaves the flag absent for legacy intents', () => {
    writePendingRecharge({ clientRequestId: 'crid-legacy', amountCents: 5000 })
    const pending = readPendingRecharge()
    expect(pending?.unified).toBeUndefined()
  })
})

describe('wischoicer recharge — payment attempt protocol (#125)', () => {
  it('parses a 201 new code with only the renderable fields', () => {
    const result = parseWischoicerPaymentAttempt(201, {
      orderNo: '2A7B9C00000000000000',
      attemptSeq: 2,
      codeUrl: 'weixin://wxpay/bizpayurl?pr=x',
      payAmountCents: 23000,
      expireTime: 1798002000,
      outTradeNo: 'SHOULD_NOT_SURFACE',
    })
    expect(result).toEqual({
      kind: 'code',
      codeUrl: 'weixin://wxpay/bizpayurl?pr=x',
      attemptSeq: 2,
      expireTime: 1798002000,
      payAmountCents: 23000,
    })
  })

  it('treats a 201 without a codeUrl as an unknown outcome, never an empty QR', () => {
    expect(parseWischoicerPaymentAttempt(201, { orderNo: 'X' })).toEqual({
      kind: 'error',
    })
  })

  it('parses the paid branch and the three documented 409 codes', () => {
    expect(
      parseWischoicerPaymentAttempt(200, {
        orderAlreadyPaid: true,
        orderNo: 'X',
        status: 'PAYMENT_SUCCESS_FULFILLING',
      })
    ).toEqual({ kind: 'alreadyPaid', status: 'PAYMENT_SUCCESS_FULFILLING' })
    expect(
      parseWischoicerPaymentAttempt(409, {
        code: 'ATTEMPT_SWITCH_IN_PROGRESS',
        retryAfter: 3,
      })
    ).toEqual({ kind: 'switching', retryAfterSeconds: 3 })
    expect(
      parseWischoicerPaymentAttempt(409, { code: 'ORDER_EXPIRED' })
    ).toEqual({ kind: 'expired' })
    expect(
      parseWischoicerPaymentAttempt(409, { code: 'PAY_ORDER_NOT_PAYABLE' })
    ).toEqual({ kind: 'notPayable' })
  })

  it('maps 404 and unknown codes to non-leaking fallbacks', () => {
    expect(parseWischoicerPaymentAttempt(404, { code: 'NOT_FOUND' })).toEqual({
      kind: 'notFound',
    })
    expect(
      parseWischoicerPaymentAttempt(503, {
        code: 'SERVICE_UNAVAILABLE',
        message: '充值服务暂不可用',
      })
    ).toEqual({ kind: 'error' })
    expect(parseWischoicerPaymentAttempt(409, { code: 'FUTURE_CODE' })).toEqual(
      { kind: 'error' }
    )
  })

  it('defaults a missing retryAfter to zero without crashing', () => {
    expect(
      parseWischoicerPaymentAttempt(409, { code: 'ATTEMPT_SWITCH_IN_PROGRESS' })
    ).toEqual({ kind: 'switching', retryAfterSeconds: 0 })
  })
})
