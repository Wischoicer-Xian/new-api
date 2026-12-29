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
  canReuseIntentKey,
  classifyWischoicerCreateOutcome,
  clearPendingRecharge,
  formatCentsAsYuan,
  formatCountdown,
  getCountdown,
  getWischoicerRechargePhase,
  isWischoicerRechargeTerminal,
  isWischoicerUnifiedAmountCents,
  isIntentForUser,
  inspectPendingRecharge,
  isLaterPaymentCode,
  markPendingRechargeRetried,
  newClientRequestId,
  parseWischoicerHistoryDetail,
  parseWischoicerHistoryPage,
  parseWischoicerPaymentAttempt,
  parseWischoicerUnifiedOrder,
  pendingRechargeStorageKey,
  readPendingRecharge,
  resolveCreateIntent,
  resolveRecoveryAction,
  resolveWischoicerOrderChannel,
  SAFE_PROMOTION_KEYS,
  SAFE_RECHARGE_VIEW_KEYS,
  authoritativePayAmountCents,
  onPendingRechargeChange,
  rechargeSavingsCents,
  toSafePromotion,
  toSafeRechargeCapabilities,
  toSafeRechargeList,
  toSafeRechargeView,
  writePendingRecharge,
  withPaymentCodeSwitch,
  withPendingRechargeSlot,
  type PersistedPendingRecharge,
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

  it('every tier value is also a valid unified whole-yuan amount', () => {
    // The quick picks are a subset of the unified input domain: a tier button
    // can pre-fill the unified input without tripping its validation.
    for (const cents of WISCHOICER_RECHARGE_TIERS_CENTS) {
      expect(isWischoicerUnifiedAmountCents(cents)).toBe(true)
    }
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
  // #244 R3: an intent always has a subject — the logged-in user it belongs
  // to — and lives in that user's own storage slot.
  const USER = '1'
  const OTHER_USER = '2'

  beforeEach(() => {
    installFakeLocalStorage()
  })
  afterEach(() => {
    installFakeLocalStorage()
  })

  it('mints a unique key per call within the 1–64 char server limit', () => {
    const a = newClientRequestId()
    const b = newClientRequestId()
    expect(a).not.toBe(b)
    expect(a.length).toBeGreaterThan(0)
    expect(a.length).toBeLessThanOrEqual(64)
    expect(b.length).toBeLessThanOrEqual(64)
  })

  it('persists and recovers the in-flight intent of its user so a refresh does not re-create it', () => {
    expect(readPendingRecharge(USER)).toBeNull()
    const order = {
      orderNo: 'ORD123',
      clientRequestId: newClientRequestId(),
      amountCents: 10000,
      expireTime: 1_700_000_000,
      uid: USER,
    }
    expect(writePendingRecharge(order)).toBe(true)
    expect(readPendingRecharge(USER)).toEqual(order)
  })

  it('persists the intent BEFORE the orderNo is known (lost-response shape)', () => {
    // createOrder writes {clientRequestId, amountCents, uid} before the POST;
    // if the response drops, the record has no orderNo and must round-trip.
    expect(readPendingRecharge(USER)).toBeNull()
    expect(
      writePendingRecharge({
        clientRequestId: 'rc-pre',
        amountCents: 5000,
        uid: USER,
      })
    ).toBe(true)
    const read = readPendingRecharge(USER)
    expect(read).toEqual({
      clientRequestId: 'rc-pre',
      amountCents: 5000,
      uid: USER,
    })
    expect(read?.orderNo).toBeUndefined()
    expect(read?.expireTime).toBeUndefined()
  })

  it('never stores an intent without a subject: there is no slot it could be reliably kept in (#244 R3)', () => {
    expect(
      writePendingRecharge({
        clientRequestId: 'rc-no-subject',
        amountCents: 5000,
      })
    ).toBe(false)
    expect(readPendingRecharge(USER)).toBeNull()
    // Nor is anything read without a ready identity.
    expect(readPendingRecharge(null)).toBeNull()
    expect(
      (globalThis as { localStorage: Storage }).localStorage.getItem(
        WISCHOICER_PENDING_RECHARGE_KEY
      )
    ).toBeNull()
  })

  it.each(['rejects', 'silently drops'])(
    'reports "not stored" when the storage %s the write (#244 R3)',
    (failure) => {
      // Quota / private mode: the write may throw, or succeed on the surface
      // and not land. Both must read as "not stored" — the caller then sends
      // no order.
      const real = (globalThis as { localStorage: Storage }).localStorage
      const descriptor = Object.getOwnPropertyDescriptor(
        globalThis,
        'localStorage'
      )
      Object.defineProperty(globalThis, 'localStorage', {
        configurable: true,
        value: new Proxy(real, {
          get(target, property) {
            if (property === 'setItem') {
              return () => {
                if (failure === 'rejects') {
                  throw new Error('QuotaExceededError')
                }
              }
            }
            const value = Reflect.get(target, property, target)
            return typeof value === 'function' ? value.bind(target) : value
          },
        }),
      })
      try {
        const stored = writePendingRecharge({
          clientRequestId: 'rc-unstored',
          amountCents: 5000,
          uid: USER,
        })
        expect(stored).toBe(false)
        expect(readPendingRecharge(USER)).toBeNull()
      } finally {
        if (descriptor) {
          Object.defineProperty(globalThis, 'localStorage', descriptor)
        }
      }
    }
  )

  it("keeps one slot per user: another user neither reads nor clears this user's intent (#244 R3)", () => {
    writePendingRecharge({
      clientRequestId: 'rc-of-one',
      amountCents: 5000,
      uid: USER,
    })
    expect(readPendingRecharge(OTHER_USER)).toBeNull()
    expect(
      clearPendingRecharge({ clientRequestId: 'rc-of-one' }, OTHER_USER)
    ).toBe(false)
    // Without a ready identity nothing is cleared at all.
    expect(clearPendingRecharge({ clientRequestId: 'rc-of-one' }, null)).toBe(
      false
    )
    expect(readPendingRecharge(USER)?.clientRequestId).toBe('rc-of-one')
  })

  it('clears nothing without a ready identity — not a record of the previous build that names no user (#244 R3)', () => {
    const ls = (globalThis as { localStorage: Storage }).localStorage
    ls.setItem(
      WISCHOICER_PENDING_RECHARGE_KEY,
      JSON.stringify({ clientRequestId: 'rc-no-subject', amountCents: 5000 })
    )
    expect(
      clearPendingRecharge({ clientRequestId: 'rc-no-subject' }, null)
    ).toBe(false)
    expect(readPendingRecharge(USER)).toEqual({
      clientRequestId: 'rc-no-subject',
      amountCents: 5000,
    })
  })

  it('clears ONLY the record whose request key matches — a newer intent in the slot stays (#244 R3)', () => {
    writePendingRecharge({
      clientRequestId: 'rc-earlier',
      amountCents: 5000,
      uid: USER,
      orderNo: 'ORD-EARLIER',
    })
    writePendingRecharge({
      clientRequestId: 'rc-newer',
      amountCents: 10000,
      uid: USER,
    })
    // A late answer for the earlier intent must not take the newer one with it.
    expect(clearPendingRecharge({ clientRequestId: 'rc-earlier' }, USER)).toBe(
      false
    )
    expect(readPendingRecharge(USER)).toEqual({
      clientRequestId: 'rc-newer',
      amountCents: 10000,
      uid: USER,
    })
    expect(clearPendingRecharge({ clientRequestId: 'rc-newer' }, USER)).toBe(
      true
    )
    expect(readPendingRecharge(USER)).toBeNull()
  })

  it('never lets another request key replace a record whose result is unknown (#244 R3)', () => {
    writePendingRecharge({
      clientRequestId: 'rc-unverified',
      amountCents: 10000,
      uid: USER,
      unified: true,
    })
    // Another tab of the same user still owes a write for an EARLIER order:
    // that answer must not take the slot over.
    expect(
      writePendingRecharge({
        clientRequestId: 'rc-earlier-order',
        amountCents: 5000,
        uid: USER,
        unified: true,
        orderNo: 'ORD-EARLIER',
      })
    ).toBe(false)
    expect(readPendingRecharge(USER)).toEqual({
      clientRequestId: 'rc-unverified',
      amountCents: 10000,
      uid: USER,
      unified: true,
    })
    // The record's own answer is still welcome: the same request key.
    expect(
      writePendingRecharge({
        clientRequestId: 'rc-unverified',
        amountCents: 10000,
        uid: USER,
        unified: true,
        orderNo: 'ORD-UNVERIFIED',
      })
    ).toBe(true)
    expect(readPendingRecharge(USER)?.orderNo).toBe('ORD-UNVERIFIED')
  })

  it('never lets a NEW intent take over a record whose result is unknown, not even from its pre-POST write (#244 R3)', () => {
    writePendingRecharge({
      clientRequestId: 'rc-unverified-first',
      amountCents: 10000,
      uid: USER,
      unified: true,
    })
    // Another tab of the same user read an EMPTY slot a moment ago and is
    // about to place its own order. Its pre-POST write must not be the one
    // that lands — or two orders would be in flight under two keys.
    expect(
      writePendingRecharge({
        clientRequestId: 'rc-new-in-other-tab',
        amountCents: 5000,
        uid: USER,
        unified: true,
      })
    ).toBe(false)
    expect(readPendingRecharge(USER)).toEqual({
      clientRequestId: 'rc-unverified-first',
      amountCents: 10000,
      uid: USER,
      unified: true,
    })
  })

  it('records that a request under a key was repeated — and a later write for the same order drops the marker (#244 R3)', () => {
    writePendingRecharge({
      clientRequestId: 'rc-repeated',
      amountCents: 10000,
      uid: USER,
      unified: true,
    })
    expect(
      writePendingRecharge({
        clientRequestId: 'rc-repeated',
        amountCents: 10000,
        uid: USER,
        unified: true,
        retried: true,
      })
    ).toBe(true)
    expect(readPendingRecharge(USER)).toEqual({
      clientRequestId: 'rc-repeated',
      amountCents: 10000,
      uid: USER,
      unified: true,
      retried: true,
    })
    // The record's own answer names the order — nothing is unknown any more,
    // so the resolved record carries no marker.
    expect(
      writePendingRecharge({
        clientRequestId: 'rc-repeated',
        amountCents: 10000,
        uid: USER,
        unified: true,
        orderNo: 'ORD-REPEATED',
      })
    ).toBe(true)
    expect(readPendingRecharge(USER)).toEqual({
      clientRequestId: 'rc-repeated',
      amountCents: 10000,
      uid: USER,
      unified: true,
      orderNo: 'ORD-REPEATED',
    })
  })

  it('lets a newer intent take over from a RESOLVED record: a known order is a pointer, not an unknown result (#244 R3)', () => {
    writePendingRecharge({
      clientRequestId: 'rc-resolved',
      amountCents: 5000,
      uid: USER,
      unified: true,
      orderNo: 'ORD-RESOLVED',
    })
    expect(
      writePendingRecharge({
        clientRequestId: 'rc-next',
        amountCents: 3000,
        uid: USER,
        unified: true,
      })
    ).toBe(true)
    expect(readPendingRecharge(USER)?.clientRequestId).toBe('rc-next')
  })

  it('never lets a LATE answer for an earlier order displace the newer RESOLVED record either (#244 R3)', () => {
    writePendingRecharge({
      clientRequestId: 'rc-resolved',
      amountCents: 5000,
      uid: USER,
      unified: true,
      orderNo: 'ORD-RESOLVED',
    })
    // Another tab of the same user moved on: its new intent replaced the
    // resolved pointer, and its own order answered.
    writePendingRecharge({
      clientRequestId: 'rc-next',
      amountCents: 3000,
      uid: USER,
      unified: true,
    })
    expect(
      writePendingRecharge({
        clientRequestId: 'rc-next',
        amountCents: 3000,
        uid: USER,
        unified: true,
        orderNo: 'ORD-NEXT',
      })
    ).toBe(true)
    // The first tab's recovery read was in flight all along. Its answer for
    // the EARLIER order is a write that names an order — it never takes the
    // slot from another intent, resolved or not.
    expect(
      writePendingRecharge({
        clientRequestId: 'rc-resolved',
        amountCents: 5000,
        uid: USER,
        unified: true,
        orderNo: 'ORD-RESOLVED',
      })
    ).toBe(false)
    expect(readPendingRecharge(USER)).toEqual({
      clientRequestId: 'rc-next',
      amountCents: 3000,
      uid: USER,
      unified: true,
      orderNo: 'ORD-NEXT',
    })
  })

  it("moves a record of the previous build that names this user into this user's slot, dropping the old copy only once the new one is there", () => {
    const ls = (globalThis as { localStorage: Storage }).localStorage
    const legacy = {
      clientRequestId: 'rc-legacy-mine',
      amountCents: 5000,
      uid: USER,
      orderNo: 'ORD-LEGACY',
    }
    ls.setItem(WISCHOICER_PENDING_RECHARGE_KEY, JSON.stringify(legacy))

    expect(readPendingRecharge(USER)).toEqual(legacy)
    expect(
      JSON.parse(ls.getItem(pendingRechargeStorageKey(USER)) ?? 'null')
    ).toEqual(legacy)
    expect(ls.getItem(WISCHOICER_PENDING_RECHARGE_KEY)).toBeNull()
  })

  it('returns a record of the previous build WITHOUT a subject where it lies — never moved, never cleared (#244 R3)', () => {
    const ls = (globalThis as { localStorage: Storage }).localStorage
    const unknown = {
      clientRequestId: 'rc-legacy-unknown',
      amountCents: 5000,
      unified: true,
    }
    ls.setItem(WISCHOICER_PENDING_RECHARGE_KEY, JSON.stringify(unknown))

    // Without a ready identity it is nobody's.
    expect(readPendingRecharge(null)).toBeNull()
    expect(readPendingRecharge(USER)).toEqual(unknown)
    expect(ls.getItem(pendingRechargeStorageKey(USER))).toBeNull()
    // Nothing can be authoritatively known about it: it is never removed.
    expect(
      clearPendingRecharge({ clientRequestId: 'rc-legacy-unknown' }, USER)
    ).toBe(false)
    expect(ls.getItem(WISCHOICER_PENDING_RECHARGE_KEY)).not.toBeNull()

    // A record with a KNOWN order names an order this build cannot show to be
    // the current user's: under another account's session the server answers
    // "not found" for it too, so that answer must not cost the owner the
    // pointer. It is only ever read, never removed by this build.
    const known = {
      clientRequestId: 'rc-legacy-known',
      amountCents: 5000,
      unified: true,
      orderNo: 'ORD-LEGACY',
    }
    ls.setItem(WISCHOICER_PENDING_RECHARGE_KEY, JSON.stringify(known))
    expect(
      clearPendingRecharge({ clientRequestId: 'rc-legacy-known' }, USER)
    ).toBe(false)
    expect(
      JSON.parse(ls.getItem(WISCHOICER_PENDING_RECHARGE_KEY) ?? 'null')
    ).toEqual(known)
  })

  it('clears a record of the previous build only when it names this very user (#244 R3)', () => {
    const ls = (globalThis as { localStorage: Storage }).localStorage
    ls.setItem(
      WISCHOICER_PENDING_RECHARGE_KEY,
      JSON.stringify({
        clientRequestId: 'rc-legacy-mine',
        amountCents: 5000,
        uid: USER,
        orderNo: 'ORD-LEGACY-MINE',
      })
    )
    expect(
      clearPendingRecharge({ clientRequestId: 'rc-legacy-mine' }, OTHER_USER)
    ).toBe(false)
    expect(
      clearPendingRecharge({ clientRequestId: 'rc-legacy-mine' }, USER)
    ).toBe(true)
    expect(ls.getItem(WISCHOICER_PENDING_RECHARGE_KEY)).toBeNull()
  })

  it('leaves a record of the previous build that names ANOTHER user exactly where it is', () => {
    const ls = (globalThis as { localStorage: Storage }).localStorage
    const ofOther = {
      clientRequestId: 'rc-of-other',
      amountCents: 5000,
      uid: OTHER_USER,
    }
    ls.setItem(WISCHOICER_PENDING_RECHARGE_KEY, JSON.stringify(ofOther))

    expect(readPendingRecharge(USER)).toBeNull()
    expect(clearPendingRecharge({ clientRequestId: 'rc-of-other' }, USER)).toBe(
      false
    )
    expect(
      JSON.parse(ls.getItem(WISCHOICER_PENDING_RECHARGE_KEY) ?? 'null')
    ).toEqual(ofOther)
  })

  it("lets this user's own slot decide over the previous build's single slot", () => {
    const ls = (globalThis as { localStorage: Storage }).localStorage
    ls.setItem(
      WISCHOICER_PENDING_RECHARGE_KEY,
      JSON.stringify({
        clientRequestId: 'rc-stale-tab',
        amountCents: 5000,
        uid: USER,
      })
    )
    const own = { clientRequestId: 'rc-own', amountCents: 10000, uid: USER }
    writePendingRecharge(own)

    expect(readPendingRecharge(USER)).toEqual(own)
    // Not the same record: the old copy is not this write's to remove.
    expect(ls.getItem(WISCHOICER_PENDING_RECHARGE_KEY)).not.toBeNull()
  })

  it('ignores corrupt persisted data instead of crashing', () => {
    const ls = (globalThis as { localStorage: Storage }).localStorage
    ls.setItem(pendingRechargeStorageKey(USER), '{not json')
    expect(readPendingRecharge(USER)).toBeNull()
    ls.setItem(
      pendingRechargeStorageKey(USER),
      JSON.stringify({ orderNo: 123, clientRequestId: 'x' })
    )
    expect(readPendingRecharge(USER)).toBeNull()
  })

  it('survives a lost unified create response without producing a duplicate order', () => {
    // R2 P1 scenario: server created the order but the response dropped.
    // 1) createOrder persisted the intent BEFORE the POST (no orderNo yet,
    //    unified channel flag already written).
    writePendingRecharge({
      clientRequestId: 'rc-lost',
      amountCents: 5000,
      uid: USER,
      unified: true,
    })
    const capsUnified = { unifiedAvailable: true, legacyAvailable: false }
    // 2) On retry the SAME amount on the unified channel MUST reuse the SAME
    //    key (idempotent re-fetch), never mint a new one that would create a
    //    second pending order.
    const retry = resolveCreateIntent(
      readPendingRecharge(USER),
      5000,
      'unified'
    )
    expect(retry).toEqual({
      kind: 'create',
      clientRequestId: 'rc-lost',
      reused: true,
    })
    // 3) On refresh the orderNo is still unknown, so recovery re-POSTs on the
    //    unified channel with the same key instead of abandoning the order the
    //    server already created.
    expect(resolveRecoveryAction(readPendingRecharge(USER), capsUnified)).toBe(
      'repost-unified'
    )
  })

  it('never replays or overwrites a key-only LEGACY intent (#244)', () => {
    // A legacy intent whose create response dropped (no orderNo): the server
    // may already hold an order under this key. Mount recovery must NOT
    // re-POST it, and NO create attempt — same amount, other amount, other
    // channel — may replay the key or mint a new one over the intent.
    writePendingRecharge({
      clientRequestId: 'rc-legacy',
      amountCents: 5000,
      uid: USER,
    })
    const capsCompat = { unifiedAvailable: false, legacyAvailable: true }
    const capsUnified = { unifiedAvailable: true, legacyAvailable: false }
    const intent = readPendingRecharge(USER)
    expect(resolveRecoveryAction(intent, capsCompat)).toBe(
      'pending-verification'
    )
    expect(resolveRecoveryAction(intent, capsUnified)).toBe(
      'pending-verification'
    )
    for (const [amount, channel] of [
      [5000, 'legacy'],
      [10000, 'legacy'],
      [5000, 'unified'],
    ] as const) {
      const decision = resolveCreateIntent(intent, amount, channel, true)
      expect(decision).toEqual({ kind: 'blocked', reason: 'unknown-result' })
    }
    // The persisted record is untouched: same key, same amount, no channel
    // flag rewritten onto the unified chain.
    expect(readPendingRecharge(USER)).toEqual({
      clientRequestId: 'rc-legacy',
      amountCents: 5000,
      uid: USER,
    })
  })

  it('re-POSTs a key-only UNIFIED intent only as the identical request (#244)', () => {
    writePendingRecharge({
      clientRequestId: 'rc-uni',
      amountCents: 5000,
      uid: USER,
      unified: true,
    })
    const intent = readPendingRecharge(USER)
    // Identical request: same key (idempotent on the server).
    expect(resolveCreateIntent(intent, 5000, 'unified', true)).toEqual({
      kind: 'create',
      clientRequestId: 'rc-uni',
      reused: true,
    })
    // Any other amount, or the legacy channel: refused — never a new key.
    expect(resolveCreateIntent(intent, 10000, 'unified', true)).toEqual({
      kind: 'blocked',
      reason: 'unknown-result',
    })
    expect(resolveCreateIntent(intent, 5000, 'legacy', true)).toEqual({
      kind: 'blocked',
      reason: 'unknown-result',
    })
  })

  it('never replaces an orderNo intent whose order could not be read (#244)', () => {
    // The order exists (orderNo known) but its channel is off / unreadable:
    // the intent is kept, not overwritten by a new order.
    const held = {
      clientRequestId: 'rc-held',
      amountCents: 5000,
      unified: true,
      orderNo: 'U-HELD',
    }
    expect(resolveCreateIntent(held, 5000, 'unified', false)).toEqual({
      kind: 'blocked',
      reason: 'unresolved-order',
    })
    expect(resolveCreateIntent(held, 10000, 'unified', false)).toEqual({
      kind: 'blocked',
      reason: 'unresolved-order',
    })
    // Once the order is resolved the ordinary rules apply: same amount on its
    // own channel reuses the key, a different amount starts a new intent.
    expect(resolveCreateIntent(held, 5000, 'unified', true)).toEqual({
      kind: 'create',
      clientRequestId: 'rc-held',
      reused: true,
    })
    const other = resolveCreateIntent(held, 10000, 'unified', true)
    expect(other.kind).toBe('create')
    expect(other).not.toMatchObject({ clientRequestId: 'rc-held' })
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
  const capsUnified = { unifiedAvailable: true, legacyAvailable: false }
  const capsCompat = { unifiedAvailable: false, legacyAvailable: true }
  // W/U/K = 1/0/0: read-only stop-order — history readable, nothing orderable.
  const capsBothOff = { unifiedAvailable: false, legacyAvailable: false }

  const asCreate = (decision: ReturnType<typeof resolveCreateIntent>) => {
    if (decision.kind !== 'create') {
      throw new Error(`expected a create decision, got ${decision.kind}`)
    }
    return decision
  }

  it('resolveCreateIntent reuses the same key for a resolved same-amount intent on its own channel', () => {
    expect(
      resolveCreateIntent(
        {
          clientRequestId: 'rc-same',
          amountCents: 5000,
          orderNo: 'U1',
          unified: true,
        },
        5000,
        'unified',
        true
      )
    ).toEqual({ kind: 'create', clientRequestId: 'rc-same', reused: true })
  })

  it('resolveCreateIntent mints a fresh key for a different amount on a resolved intent', () => {
    const decision = asCreate(
      resolveCreateIntent(
        {
          clientRequestId: 'rc-same',
          amountCents: 5000,
          orderNo: 'U1',
          unified: true,
        },
        10000,
        'unified',
        true
      )
    )
    expect(decision.reused).toBe(false)
    expect(decision.clientRequestId).not.toBe('rc-same')
    expect(decision.clientRequestId.length).toBeGreaterThan(0)
  })

  it('resolveCreateIntent mints a fresh key when there is no prior intent', () => {
    const decision = asCreate(resolveCreateIntent(null, 20000, 'unified'))
    expect(decision.reused).toBe(false)
    expect(decision.clientRequestId.length).toBeGreaterThan(0)
  })

  it('resolveCreateIntent never re-routes a legacy intent onto the unified chain (#244)', () => {
    // A key-only legacy intent is refused outright (unknown result — see the
    // idempotency suite); a resolved legacy intent never hands its idempotency
    // key to a unified create attempt: that is a new intent with a fresh key.
    expect(
      resolveCreateIntent(
        { clientRequestId: 'rc-legacy', amountCents: 5000 },
        5000,
        'unified',
        true
      )
    ).toEqual({ kind: 'blocked', reason: 'unknown-result' })
    const rerouted = asCreate(
      resolveCreateIntent(
        { clientRequestId: 'rc-legacy', amountCents: 5000, orderNo: 'L1' },
        5000,
        'unified',
        true
      )
    )
    expect(rerouted.reused).toBe(false)
    expect(rerouted.clientRequestId).not.toBe('rc-legacy')
  })

  it('canReuseIntentKey allows the compat chain to re-fetch only a known legacy order (#244)', () => {
    // A legacy intent with an orderNo may be idempotently re-fetched on the
    // legacy chain; a key-only legacy intent may never be replayed there.
    expect(
      canReuseIntentKey(
        { clientRequestId: 'rc-a', amountCents: 5000, orderNo: 'L1' },
        5000,
        'legacy'
      )
    ).toBe(true)
    expect(
      canReuseIntentKey(
        { clientRequestId: 'rc-b', amountCents: 5000 },
        5000,
        'legacy'
      )
    ).toBe(false)
    // A unified intent is never reused on the compat chain.
    expect(
      canReuseIntentKey(
        {
          clientRequestId: 'rc-c',
          amountCents: 5000,
          orderNo: 'U1',
          unified: true,
        },
        5000,
        'legacy'
      )
    ).toBe(false)
  })

  it('resolveRecoveryAction returns none for no intent', () => {
    expect(resolveRecoveryAction(null, capsUnified)).toBe('none')
  })

  it('resolveRecoveryAction reads a legacy orderNo through the NEW history detail on every readable posture (#244)', () => {
    const legacyIntent = {
      clientRequestId: 'rc',
      amountCents: 5000,
      orderNo: 'L1',
    }
    expect(resolveRecoveryAction(legacyIntent, capsCompat)).toBe('get-history')
    expect(resolveRecoveryAction(legacyIntent, capsUnified)).toBe('get-history')
    // Read-only stop-order: the history chain stays mounted, so the stock
    // legacy order is still readable (viewing it is not ordering).
    expect(resolveRecoveryAction(legacyIntent, capsBothOff)).toBe('get-history')
  })

  it('resolveRecoveryAction reads a unified orderNo only while unified is available', () => {
    const unifiedIntent = {
      clientRequestId: 'rc',
      amountCents: 5000,
      orderNo: 'U1',
      unified: true,
    }
    expect(resolveRecoveryAction(unifiedIntent, capsUnified)).toBe(
      'get-unified'
    )
    // A unified order keeps its own channel — never downgraded to the
    // history/legacy view. And when the unified route is not mounted (U off:
    // compat mode, read-only stop-order, unknown probe) there is no blind GET
    // whose route 404 would read as "order gone": the intent is held instead.
    expect(resolveRecoveryAction(unifiedIntent, capsCompat)).toBe('hold')
    expect(resolveRecoveryAction(unifiedIntent, capsBothOff)).toBe('hold')
    expect(resolveRecoveryAction(unifiedIntent, null)).toBe('hold')
  })

  it('resolveRecoveryAction re-POSTs a key-only unified intent only while unified is available', () => {
    const keyOnlyUnified = {
      clientRequestId: 'rc',
      amountCents: 5000,
      unified: true,
    }
    expect(resolveRecoveryAction(keyOnlyUnified, capsUnified)).toBe(
      'repost-unified'
    )
    // Unified unavailable (compat mode / stop-order) → keep for verification,
    // never downgrade to the legacy chain. Unknown capabilities → fail closed.
    expect(resolveRecoveryAction(keyOnlyUnified, capsCompat)).toBe('hold')
    expect(resolveRecoveryAction(keyOnlyUnified, capsBothOff)).toBe('hold')
    expect(resolveRecoveryAction(keyOnlyUnified, null)).toBe('hold')
  })

  it('resolveRecoveryAction keeps a key-only legacy intent for verification on any posture (#244)', () => {
    const keyOnly = { clientRequestId: 'rc', amountCents: 5000 }
    expect(resolveRecoveryAction(keyOnly, capsCompat)).toBe(
      'pending-verification'
    )
    expect(resolveRecoveryAction(keyOnly, capsUnified)).toBe(
      'pending-verification'
    )
    expect(resolveRecoveryAction(keyOnly, null)).toBe('pending-verification')
  })

  it('isIntentForUser only matches an intent attributed to the current user', () => {
    expect(
      isIntentForUser(
        { clientRequestId: 'rc', amountCents: 5000, uid: 'A' },
        'A'
      )
    ).toBe(true)
    // Mismatched user, missing uid, or null current uid must never match — a
    // foreign intent, one of the previous build without a subject, or any
    // intent without a ready identity is never reused, replayed or cleared.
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
  const USER = '42'
  beforeEach(() => {
    installFakeLocalStorage()
    globalThis.sessionStorage?.clear()
  })
  afterEach(() => {
    installFakeLocalStorage()
    globalThis.sessionStorage?.clear()
  })

  it('persists and reads back the unified flag with the intent', () => {
    writePendingRecharge({
      clientRequestId: 'crid-unified',
      amountCents: 23000,
      uid: USER,
      orderNo: '2A7B9C00000000000000',
      expireTime: 1798002000,
      unified: true,
    })
    const pending = readPendingRecharge(USER)
    expect(pending?.unified).toBe(true)
    expect(pending?.orderNo).toBe('2A7B9C00000000000000')
  })

  it('leaves the flag absent for legacy intents', () => {
    writePendingRecharge({
      clientRequestId: 'crid-legacy',
      amountCents: 5000,
      uid: USER,
    })
    const pending = readPendingRecharge(USER)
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

// ---------------------------------------------------------------------------
// #244 — capabilities probe, fail-closed channel selection, history endpoints
// ---------------------------------------------------------------------------

describe('wischoicer recharge — capabilities probe (#244)', () => {
  it('parses a 200 success envelope into the two flags', () => {
    expect(
      toSafeRechargeCapabilities(200, {
        success: true,
        data: { unifiedAvailable: true, legacyAvailable: false },
      })
    ).toEqual({ unifiedAvailable: true, legacyAvailable: false })
    expect(
      toSafeRechargeCapabilities(200, {
        success: true,
        data: { unifiedAvailable: false, legacyAvailable: true },
      })
    ).toEqual({ unifiedAvailable: false, legacyAvailable: true })
  })

  it('fails closed on any non-200 status', () => {
    expect(toSafeRechargeCapabilities(404, { success: false })).toBeNull()
    expect(
      toSafeRechargeCapabilities(500, {
        success: true,
        data: { unifiedAvailable: true, legacyAvailable: false },
      })
    ).toBeNull()
    expect(toSafeRechargeCapabilities(0, undefined)).toBeNull()
  })

  it('fails closed on a malformed or non-success 200 envelope', () => {
    // Missing flags.
    expect(
      toSafeRechargeCapabilities(200, { success: true, data: {} })
    ).toBeNull()
    // Wrong flag types (truthy non-boolean must not pass).
    expect(
      toSafeRechargeCapabilities(200, {
        success: true,
        data: { unifiedAvailable: 1, legacyAvailable: true },
      })
    ).toBeNull()
    // success envelope without data.
    expect(toSafeRechargeCapabilities(200, { success: true })).toBeNull()
    // success:false (e.g. 401 mapped into an envelope).
    expect(
      toSafeRechargeCapabilities(200, {
        success: false,
        data: { unifiedAvailable: true, legacyAvailable: false },
      })
    ).toBeNull()
  })
})

describe('wischoicer recharge — channel selection (#244)', () => {
  it('orders unified whenever the server reports it available', () => {
    expect(
      resolveWischoicerOrderChannel({
        unifiedAvailable: true,
        legacyAvailable: true,
      })
    ).toBe('unified')
    expect(
      resolveWischoicerOrderChannel({
        unifiedAvailable: true,
        legacyAvailable: false,
      })
    ).toBe('unified')
  })

  it('allows a new legacy order only in the explicit compat mode', () => {
    expect(
      resolveWischoicerOrderChannel({
        unifiedAvailable: false,
        legacyAvailable: true,
      })
    ).toBe('legacy')
  })

  it('returns null (no order at all) for unknown capabilities or both chains off', () => {
    expect(resolveWischoicerOrderChannel(null)).toBeNull()
    expect(
      resolveWischoicerOrderChannel({
        unifiedAvailable: false,
        legacyAvailable: false,
      })
    ).toBeNull()
  })
})

describe('wischoicer recharge — history list endpoint (#244)', () => {
  it('projects a page through the safe view and keeps the opaque cursor verbatim', () => {
    const result = parseWischoicerHistoryPage(200, {
      success: true,
      data: {
        items: [
          {
            orderNo: 'H1',
            amountCents: 5000,
            currency: 'CNY',
            status: 'SUCCESS',
            createTime: 1798000000,
            payAmountCents: 4500,
            discountBasisPoints: 9000,
            quota: 'SHOULD_NOT_SURFACE',
          },
        ],
        nextCursor: 'signed-cursor-abc',
      },
    })
    expect(result.kind).toBe('page')
    if (result.kind !== 'page') return
    expect(result.items).toHaveLength(1)
    expect(result.items[0]).toEqual({
      orderNo: 'H1',
      amountCents: 5000,
      currency: 'CNY',
      status: 'SUCCESS',
      createTime: 1798000000,
      payAmountCents: 4500,
      discountBasisPoints: 9000,
    })
    expect(result.nextCursor).toBe('signed-cursor-abc')
  })

  it('treats an empty first page as a real page with a terminal cursor', () => {
    const result = parseWischoicerHistoryPage(200, {
      success: true,
      data: { items: [], nextCursor: '' },
    })
    expect(result).toEqual({ kind: 'page', items: [], nextCursor: '' })
  })

  it('maps 400 to invalidCursor and 503 to unavailable', () => {
    expect(
      parseWischoicerHistoryPage(400, {
        success: false,
        code: 'INVALID_ARGUMENT',
      })
    ).toEqual({
      kind: 'invalidCursor',
    })
    expect(
      parseWischoicerHistoryPage(503, {
        success: false,
        code: 'UPSTREAM_UNAVAILABLE',
      })
    ).toEqual({ kind: 'unavailable' })
  })

  it('treats a broken 200 envelope as an error, never an empty page', () => {
    expect(parseWischoicerHistoryPage(200, { success: true })).toEqual({
      kind: 'error',
    })
    expect(parseWischoicerHistoryPage(200, { success: false })).toEqual({
      kind: 'error',
    })
  })
})

/** What the server really answers for an unmounted `/api/…` route: its
 * not-found fallback (SetWebRouter → controller.RelayNotFound) writes the
 * OpenAI-style `{error:{…}}` envelope — neither the legacy `{success:false}`
 * nor the unified flat top-level `{code}` one. The browser must read it as
 * "service unavailable", never as an authoritative "order gone". */
function routeMissBody(method: string, path: string) {
  return {
    error: {
      message: `Invalid URL (${method} ${path})`,
      type: 'invalid_request_error',
      param: '',
      code: '',
    },
  }
}

describe('wischoicer recharge — history detail endpoint (#244)', () => {
  it('projects a detail through the safe view including a live legacy codeUrl', () => {
    const result = parseWischoicerHistoryDetail(200, {
      success: true,
      data: {
        orderNo: 'L1',
        amountCents: 10000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        createTime: 1798000000,
        expireTime: 1798003600,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=live',
        token: 'SHOULD_NOT_SURFACE',
      },
    })
    expect(result).toEqual({
      kind: 'order',
      order: {
        orderNo: 'L1',
        amountCents: 10000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        createTime: 1798000000,
        expireTime: 1798003600,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=live',
      },
    })
  })

  it('discriminates the authoritative 404 from 503 and other non-answers', () => {
    // The handler's own not-found: the browser envelope on 404.
    expect(
      parseWischoicerHistoryDetail(404, {
        success: false,
        message: '订单不存在',
      })
    ).toEqual({ kind: 'notFound' })
    expect(
      parseWischoicerHistoryDetail(503, {
        success: false,
        message: '充值服务暂不可用，请稍后再试',
      })
    ).toEqual({ kind: 'unavailable' })
    expect(parseWischoicerHistoryDetail(500, {})).toEqual({
      kind: 'unavailable',
    })
    expect(parseWischoicerHistoryDetail(401, { success: false })).toEqual({
      kind: 'error',
    })
  })

  it('never reads a route-level 404 (endpoint not mounted) as "order gone" (#244)', () => {
    // The route itself is missing (wallet façade switched off after the
    // capability probe). Production answers the server's generic not-found
    // envelope (OpenAI-style `{error:{…}}`, no `success` key) — pinned on the
    // Go side by TestWalletRouteMiss_AnswersGenericNotFoundEnvelope.
    for (const body of [
      routeMissBody('GET', '/api/wallet/recharge-history/L1'),
      { error: { code: 'NOT_FOUND', message: '订单不存在' } },
      '404 page not found\n',
      undefined,
      null,
      '<html>404</html>',
      { error: 'not found' },
    ]) {
      expect(parseWischoicerHistoryDetail(404, body)).toEqual({
        kind: 'unavailable',
      })
    }
    // No response at all (network / timeout) and gateway failures are not
    // answers either.
    expect(parseWischoicerHistoryDetail(0, undefined)).toEqual({
      kind: 'unavailable',
    })
    expect(parseWischoicerHistoryDetail(504, { success: false })).toEqual({
      kind: 'unavailable',
    })
  })

  it('treats a broken 200 envelope as an error', () => {
    expect(
      parseWischoicerHistoryDetail(200, { success: true, data: {} })
    ).toEqual({ kind: 'error' })
  })
})

describe('wischoicer recharge — unified order GET (#244)', () => {
  const order = { orderNo: 'U1', amountCents: 5000, status: 'PENDING_PAY' }

  it('projects a 200 order resource through the safe view', () => {
    expect(
      parseWischoicerUnifiedOrder(200, {
        ...order,
        quota: 500000,
        owner: 'USER/x',
      })
    ).toEqual({
      kind: 'order',
      order: {
        orderNo: 'U1',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAY',
      },
    })
  })

  it('takes only the flat NOT_FOUND envelope as the authoritative not-found', () => {
    expect(
      parseWischoicerUnifiedOrder(404, {
        code: 'NOT_FOUND',
        message: '订单不存在',
      })
    ).toEqual({ kind: 'notFound' })
  })

  it('holds the intent on a route-level 404, 5xx, timeout or malformed 200 (#244)', () => {
    // U switched off after the capability probe: the unified route is not
    // mounted and the server answers its generic not-found envelope — the
    // service is unavailable, the order is NOT gone. (The nested `code` of
    // that envelope must not be mistaken for the flat NOT_FOUND one.)
    for (const body of [
      routeMissBody('GET', '/api/wallet/unified-recharges/U1'),
      '404 page not found\n',
      undefined,
      { message: 'x' },
    ]) {
      expect(parseWischoicerUnifiedOrder(404, body)).toEqual({
        kind: 'unavailable',
      })
    }
    expect(parseWischoicerUnifiedOrder(0, undefined)).toEqual({
      kind: 'unavailable',
    })
    expect(
      parseWischoicerUnifiedOrder(503, { code: 'SERVICE_UNAVAILABLE' })
    ).toEqual({ kind: 'unavailable' })
    expect(parseWischoicerUnifiedOrder(200, {})).toEqual({ kind: 'error' })
    expect(parseWischoicerUnifiedOrder(401, { code: 'UNAUTHORIZED' })).toEqual({
      kind: 'error',
    })
  })
})

describe('wischoicer recharge — create-order outcome (#244)', () => {
  /** The top-level string `message` of a refusal body, as the classifier
   * projects it (anything else — plain text, nested messages — is null). */
  const serverMessage = (body: unknown): string | null =>
    typeof body === 'object' &&
    body !== null &&
    'message' in body &&
    typeof body.message === 'string'
      ? body.message
      : null

  const legacyOrder = {
    success: true,
    data: {
      orderNo: 'L1',
      amountCents: 5000,
      currency: 'CNY',
      status: 'PENDING_PAYMENT',
      codeUrl: 'weixin://wxpay/bizpayurl?pr=l1',
    },
  }
  const unifiedOrder = {
    orderNo: 'U1',
    amountCents: 5000,
    currency: 'CNY',
    status: 'PENDING_PAY',
    clientRequestId: 'rc-1',
  }

  it('projects the order off a successful legacy / unified create', () => {
    expect(classifyWischoicerCreateOutcome('legacy', 200, legacyOrder)).toEqual(
      {
        kind: 'order',
        order: {
          orderNo: 'L1',
          amountCents: 5000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          codeUrl: 'weixin://wxpay/bizpayurl?pr=l1',
        },
      }
    )
    expect(
      classifyWischoicerCreateOutcome('unified', 201, unifiedOrder)
    ).toEqual({
      kind: 'order',
      order: {
        orderNo: 'U1',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAY',
      },
    })
  })

  // Legacy browser envelope {success:false,message}; unified flat {code,message}.
  const refusals = [
    ['legacy', 400, { success: false, message: '充值金额不在可选档位内' }],
    ['legacy', 401, { success: false, message: '请先登录' }],
    ['legacy', 404, { success: false, message: '充值入口暂不可用' }],
    ['legacy', 404, routeMissBody('POST', '/api/wallet/recharges')],
    ['legacy', 404, '404 page not found\n'],
    // Post-insert business refusals where billing closed the order for
    // release: no live order remains under the key.
    [
      'legacy',
      409,
      {
        success: false,
        message: '已达账户额度上限，请消耗后再充值或联系客服',
      },
    ],
    ['legacy', 403, { success: false, message: '账户当前不可用，请联系客服' }],
    [
      'unified',
      400,
      { code: 'INVALID_ARGUMENT', message: '充值金额或参数有误，请刷新重试' },
    ],
    ['unified', 401, { code: 'UNAUTHORIZED', message: '请先登录' }],
    ['unified', 404, { code: 'NOT_FOUND', message: '充值入口暂不可用' }],
    ['unified', 404, routeMissBody('POST', '/api/wallet/unified-recharges')],
    ['unified', 404, '404 page not found\n'],
    [
      'unified',
      409,
      { code: 'PRICE_VERSION_CHANGED', message: '价格已变更，请刷新后重试' },
    ],
    [
      'unified',
      409,
      {
        code: 'WALLET_MAPPING_NOT_FOUND',
        message: '账户尚未关联统一账号，请联系客服',
      },
    ],
    ['unified', 429, { success: false, message: 'too many requests' }],
  ] as const

  it('treats every gate that runs BEFORE persistence as an authoritative refusal of a FIRST request', () => {
    for (const [channel, status, body] of refusals) {
      const outcome = classifyWischoicerCreateOutcome(channel, status, body)
      expect(outcome.kind).toBe('rejected')
      // Only the server's safe user message survives (plain text never does;
      // the route-miss envelope nests its message under `error`).
      expect(outcome).toEqual({
        kind: 'rejected',
        message: serverMessage(body),
      })
    }
  })

  it('never treats a REPEATED request as refused — only an order answers it', () => {
    // A refusal speaks for the request that just ran, never for the earlier
    // attempt whose answer was lost: auth (401), a withdrawn route (404) and
    // the rate limiter (429) answer before the create logic is reached, and
    // the read-phase refusals (400 / 409) sit on both sides of the server's
    // idempotent lookup. Every one of them MUST keep the intent on its
    // original key — an authoritative "no order" would free the browser to
    // place a second order next to the one the lost attempt may have left.
    for (const [channel, status, body] of refusals) {
      expect(
        classifyWischoicerCreateOutcome(channel, status, body, true),
        `${channel} ${status}`
      ).toEqual({
        kind: 'unknown',
        message: serverMessage(body),
      })
    }
  })

  it('projects the order off a repeated request — the original one returned for its key', () => {
    expect(
      classifyWischoicerCreateOutcome('unified', 201, unifiedOrder, true)
    ).toEqual({
      kind: 'order',
      order: {
        orderNo: 'U1',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAY',
      },
    })
    expect(
      classifyWischoicerCreateOutcome('legacy', 200, legacyOrder, true)
    ).toEqual({
      kind: 'order',
      order: {
        orderNo: 'L1',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        codeUrl: 'weixin://wxpay/bizpayurl?pr=l1',
      },
    })
  })

  it('treats a possibly-persisted request as UNKNOWN: the intent must be kept', () => {
    // The first order may already be in the database: timeout, no response,
    // 5xx (also covers a reserve/prepay failure after the insert — the order
    // stays CREATING and the worker resumes it), or a 2xx without an order.
    const unknowns = [
      ['legacy', 0, undefined],
      ['legacy', 0, { success: false, message: 'never written' }],
      ['legacy', 408, undefined],
      ['legacy', 500, { success: false, message: '充值失败，请稍后再试' }],
      ['legacy', 502, undefined],
      [
        'legacy',
        503,
        { success: false, message: '充值服务暂不可用，请稍后再试' },
      ],
      ['legacy', 504, undefined],
      ['legacy', 200, { success: false, message: 'unexpected' }],
      ['legacy', 200, { success: true, data: {} }],
      ['legacy', 200, undefined],
      ['unified', 0, undefined],
      ['unified', 408, undefined],
      [
        'unified',
        500,
        { code: 'INTERNAL_ERROR', message: '充值失败，请稍后再试' },
      ],
      ['unified', 502, undefined],
      [
        'unified',
        503,
        {
          code: 'SERVICE_UNAVAILABLE',
          message: '充值服务暂不可用，请稍后再试',
        },
      ],
      ['unified', 504, undefined],
      ['unified', 201, { orderNo: '' }],
      ['unified', 201, undefined],
      ['unified', 200, { code: 'NOT_FOUND' }],
    ] as const
    for (const [channel, status, body] of unknowns) {
      expect(classifyWischoicerCreateOutcome(channel, status, body)).toEqual({
        kind: 'unknown',
        message:
          body && typeof body === 'object' && 'message' in body
            ? body.message
            : null,
      })
    }
  })

  it('never leaks internal fields off a create response', () => {
    const outcome = classifyWischoicerCreateOutcome('legacy', 200, {
      success: true,
      data: { ...legacyOrder.data, quota: 500000, token: 'secret' },
    })
    expect(outcome).toEqual({
      kind: 'order',
      order: {
        orderNo: 'L1',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        codeUrl: 'weixin://wxpay/bizpayurl?pr=l1',
      },
    })
  })
})

// #244 R3: the slot of one user — told apart, never downgraded, changed under
// one lock.
describe('wischoicer recharge — the slot of one user: told apart, never downgraded, changed under one lock (#244 R3)', () => {
  const USER = '7'
  const OTHER = '8'
  const slot = pendingRechargeStorageKey(USER)
  const CODE = 'weixin://wxpay/bizpayurl?pr='

  type Section = () => unknown
  type Manager = {
    request: (name: string, section: Section) => Promise<unknown>
  }
  type Lib = Pick<
    typeof import('./wischoicer-recharge'),
    | 'inspectPendingRecharge'
    | 'newClientRequestId'
    | 'withPendingRechargeSlot'
    | 'writePendingRecharge'
  >

  /** Replace `navigator` by one whose `locks` is `locks` (undefined: no such
   * property; null: present but absent, as test DOMs have it). Returns the undo. */
  function setLocks(locks: Manager | null | undefined): () => void {
    const target = globalThis as { navigator?: unknown }
    const before = Object.getOwnPropertyDescriptor(target, 'navigator')
    Object.defineProperty(target, 'navigator', {
      configurable: true,
      writable: true,
      value: { locks },
    })
    return () => {
      if (before) {
        Object.defineProperty(target, 'navigator', before)
      } else {
        delete target.navigator
      }
    }
  }

  /** An exclusive lock manager modelled on the Web Locks API: one holder per
   * name, granted in the order asked for, held until the callback's promise
   * settles. Every "tab" of these tests asks the same manager. */
  function webLocks() {
    const tails = new Map<string, Promise<unknown>>()
    const asked: string[] = []
    const manager: Manager = {
      request: (name, section) => {
        asked.push(name)
        const run = (tails.get(name) ?? Promise.resolve()).then(() => section())
        const settled = run.then(
          () => undefined,
          () => undefined
        )
        tails.set(name, settled)
        return run
      },
    }
    return { manager, asked }
  }

  /** Make storage operation `method` answer what `answer` returns — or throws
   * — for every key containing `keyIncludes` (only that exact key when
   * `exact`); other keys and operations go to the real storage. Counts the
   * calls it answered. */
  function intercept(
    method: 'getItem' | 'setItem' | 'removeItem',
    keyIncludes: string,
    answer: () => unknown,
    exact = false
  ) {
    const real = (globalThis as { localStorage: Storage }).localStorage
    const descriptor = Object.getOwnPropertyDescriptor(
      globalThis,
      'localStorage'
    )
    let answered = 0
    const proxy = new Proxy(real, {
      get(target, property) {
        if (property !== method) {
          const value = Reflect.get(target, property, target)
          return typeof value === 'function' ? value.bind(target) : value
        }
        return (...args: unknown[]) => {
          const carry = Reflect.get(target, method) as (
            ...a: unknown[]
          ) => unknown
          const hit = exact
            ? String(args[0]) === keyIncludes
            : String(args[0]).includes(keyIncludes)
          if (!hit) {
            return Reflect.apply(carry, target, args)
          }
          answered += 1
          return answer()
        }
      },
    })
    Object.defineProperty(globalThis, 'localStorage', {
      configurable: true,
      value: proxy,
    })
    return {
      get answered() {
        return answered
      },
      undo: () => {
        if (descriptor) {
          Object.defineProperty(globalThis, 'localStorage', descriptor)
        }
      },
    }
  }

  /** `addEventListener` / `removeEventListener` for `storage` events only,
   * whatever the runner put on the global. */
  function eventTarget() {
    const target = globalThis as unknown as Record<string, unknown>
    const names = ['addEventListener', 'removeEventListener'] as const
    const saved = names.map(
      (name) => [name, Object.getOwnPropertyDescriptor(target, name)] as const
    )
    type Handler = (event: { key: string | null }) => void
    const handlers = new Set<Handler>()
    const define = (name: string, value: unknown) =>
      Object.defineProperty(target, name, {
        configurable: true,
        writable: true,
        value,
      })
    define('addEventListener', (type: string, handler: Handler) => {
      if (type === 'storage') handlers.add(handler)
    })
    define('removeEventListener', (type: string, handler: Handler) => {
      if (type === 'storage') handlers.delete(handler)
    })
    return {
      emit: (key: string | null) => {
        for (const handler of handlers) handler({ key })
      },
      restore: () => {
        for (const [name, descriptor] of saved) {
          if (descriptor) define(name, descriptor.value)
          else delete target[name]
        }
      },
    }
  }

  const resolved = (
    extra: Partial<PersistedPendingRecharge> = {}
  ): PersistedPendingRecharge => ({
    clientRequestId: 'rc-resolved',
    amountCents: 5000,
    uid: USER,
    unified: true,
    orderNo: 'ORD-RESOLVED',
    ...extra,
  })

  /** A gate the test opens by hand. */
  function gate() {
    let open = (): void => {}
    const promise = new Promise<void>((resolve) => {
      open = resolve
    })
    return { promise, open: () => open() }
  }

  beforeEach(installFakeLocalStorage)

  it('tells an empty slot, a record, and a slot that cannot be read apart', () => {
    expect(inspectPendingRecharge(USER)).toEqual({ state: 'empty' })
    writePendingRecharge({
      clientRequestId: 'rc-read',
      amountCents: 5000,
      uid: USER,
    })
    expect(inspectPendingRecharge(USER)).toEqual({
      state: 'record',
      record: { clientRequestId: 'rc-read', amountCents: 5000, uid: USER },
    })
    // Corrupt JSON is nothing there — reading it did work.
    globalThis.localStorage.setItem(slot, '{not json')
    expect(inspectPendingRecharge(USER)).toEqual({ state: 'empty' })

    // Reading it fails: whether an intent is in the slot is then unknown.
    globalThis.localStorage.setItem(slot, JSON.stringify(resolved()))
    const failing = intercept('getItem', slot, () => {
      throw new Error('SecurityError: The operation is insecure.')
    })
    try {
      expect(inspectPendingRecharge(USER)).toEqual({ state: 'unavailable' })
    } finally {
      failing.undo()
    }
    // Nothing to read with: no user.
    expect(inspectPendingRecharge(null)).toEqual({ state: 'unavailable' })
  })

  it('a slot that cannot be read is not "empty" for the previous build’s slot either', () => {
    const legacy = JSON.stringify(resolved())
    // Only an EMPTY own slot falls back to the previous build's single slot.
    globalThis.localStorage.setItem(WISCHOICER_PENDING_RECHARGE_KEY, legacy)
    expect(inspectPendingRecharge(USER)).toEqual({
      state: 'record',
      record: resolved(),
    })
    globalThis.localStorage.setItem(WISCHOICER_PENDING_RECHARGE_KEY, legacy)
    const failing = intercept('getItem', slot, () => {
      throw new Error('SecurityError: The operation is insecure.')
    })
    try {
      expect(inspectPendingRecharge(USER)).toEqual({ state: 'unavailable' })
    } finally {
      failing.undo()
    }
    // The same goes for the previous build's slot once it is consulted — with
    // the user's own slot reading fine and empty (the single slot's key is the
    // prefix of every user's slot key: only that one key is made to fail).
    globalThis.localStorage.removeItem(slot)
    globalThis.localStorage.removeItem(WISCHOICER_PENDING_RECHARGE_KEY)
    const legacyFailing = intercept(
      'getItem',
      WISCHOICER_PENDING_RECHARGE_KEY,
      () => {
        throw new Error('SecurityError: The operation is insecure.')
      },
      true
    )
    try {
      expect({
        answered: legacyFailing.answered,
        slot: inspectPendingRecharge(USER),
      }).toEqual({
        answered: 0,
        slot: { state: 'unavailable' },
      })
      expect(legacyFailing.answered).toBe(1)
    } finally {
      legacyFailing.undo()
    }
  })

  it('writes nothing over a slot that cannot be read — not even a brand-new intent', () => {
    globalThis.localStorage.setItem(slot, JSON.stringify(resolved()))
    const before = globalThis.localStorage.getItem(slot)
    const failing = intercept('getItem', slot, () => {
      throw new Error('SecurityError: The operation is insecure.')
    })
    try {
      expect(
        writePendingRecharge({
          clientRequestId: 'rc-over-it',
          amountCents: 10000,
          uid: USER,
        })
      ).toBe(false)
    } finally {
      failing.undo()
    }
    // The record that could not be read is exactly as it was.
    expect(globalThis.localStorage.getItem(slot)).toBe(before)

    // A write that cannot be carried out stored nothing.
    const unwritable = intercept('setItem', slot, () => {
      throw new Error('QuotaExceededError')
    })
    try {
      expect(
        writePendingRecharge({
          clientRequestId: 'rc-new',
          amountCents: 5000,
          uid: USER,
        })
      ).toBe(false)
    } finally {
      unwritable.undo()
    }
    expect(readPendingRecharge(USER)?.clientRequestId).toBe('rc-resolved')
  })

  it('a record never goes backwards: a stale key-only write does not turn a resolved record into an unknown result again', () => {
    writePendingRecharge(resolved())
    expect(
      writePendingRecharge({
        clientRequestId: 'rc-resolved',
        amountCents: 5000,
        uid: USER,
      })
    ).toBe(false)
    expect(readPendingRecharge(USER)).toEqual(resolved())
  })

  it('a record never goes backwards: a stale key-only write does not drop the repeat marker another tab put on record', () => {
    // Tab A read the key-only record; tab B then registered the repeat. Tab
    // A's write of what IT read must not un-register it — a refusal arriving
    // late for the first request would then clear a request still in flight.
    writePendingRecharge({
      clientRequestId: 'rc-repeated',
      amountCents: 5000,
      uid: USER,
      unified: true,
    })
    const staleSnapshot = readPendingRecharge(USER) as PersistedPendingRecharge
    markPendingRechargeRetried('rc-repeated', USER)
    expect(writePendingRecharge({ ...staleSnapshot })).toBe(true)
    expect(readPendingRecharge(USER)).toEqual({
      clientRequestId: 'rc-repeated',
      amountCents: 5000,
      uid: USER,
      unified: true,
      retried: true,
    })
  })

  it.each<{
    name: string
    written: Partial<PersistedPendingRecharge>
    onRecord: Partial<PersistedPendingRecharge>
  }>([
    {
      name: 'an older number',
      written: { attemptSeq: 2, codeUrl: `${CODE}older` },
      onRecord: { attemptSeq: 3, codeUrl: `${CODE}3` },
    },
    {
      name: 'no number',
      written: { codeUrl: `${CODE}unnumbered` },
      onRecord: { attemptSeq: 3, codeUrl: `${CODE}3` },
    },
    {
      name: 'the same number',
      written: { attemptSeq: 3, codeUrl: `${CODE}rival` },
      onRecord: { attemptSeq: 3, codeUrl: `${CODE}3` },
    },
    {
      name: 'a later number',
      written: { attemptSeq: 4, codeUrl: `${CODE}4` },
      onRecord: { attemptSeq: 4, codeUrl: `${CODE}4` },
    },
  ])(
    'a code on record is replaced only by one provably later — not by $name',
    ({ written, onRecord }) => {
      writePendingRecharge(
        resolved({ codeUrl: `${CODE}3`, attemptSeq: 3, expireTime: 100 })
      )
      // The other fields of the write (a fresher expiry) always go on record.
      expect(
        writePendingRecharge(resolved({ ...written, expireTime: 200 }))
      ).toBe(true)
      expect(readPendingRecharge(USER)).toEqual(
        resolved({ ...onRecord, expireTime: 200 })
      )
    }
  )

  it('a code on record is not dragged along to another order', () => {
    writePendingRecharge(resolved({ codeUrl: `${CODE}3`, attemptSeq: 3 }))
    expect(
      writePendingRecharge(
        resolved({ orderNo: 'ORD-OTHER', codeUrl: `${CODE}9`, attemptSeq: 9 })
      )
    ).toBe(true)
    expect(readPendingRecharge(USER)).toEqual(
      resolved({ orderNo: 'ORD-OTHER', codeUrl: `${CODE}9`, attemptSeq: 9 })
    )
  })

  it.each([
    {
      name: 'numbered after numbered, later',
      next: { attemptSeq: 4 },
      held: { attemptSeq: 3 },
      later: true,
    },
    {
      name: 'numbered after unnumbered',
      next: { attemptSeq: 1 },
      held: {},
      later: true,
    },
    {
      name: 'numbered after numbered, equal',
      next: { attemptSeq: 3 },
      held: { attemptSeq: 3 },
      later: false,
    },
    {
      name: 'numbered after numbered, earlier',
      next: { attemptSeq: 2 },
      held: { attemptSeq: 3 },
      later: false,
    },
    {
      name: 'unnumbered after numbered',
      next: {},
      held: { attemptSeq: 3 },
      later: false,
    },
    { name: 'unnumbered after unnumbered', next: {}, held: {}, later: false },
  ])('isLaterPaymentCode: $name → $later', ({ next, held, later }) => {
    expect(isLaterPaymentCode(next, held)).toBe(later)
  })

  it('markPendingRechargeRetried: the key-only record of this user is marked, its other fields stay, and a second ask writes nothing', () => {
    const keyOnly: PersistedPendingRecharge = {
      clientRequestId: 'rc-repeat-me',
      amountCents: 5000,
      uid: USER,
      unified: true,
    }
    writePendingRecharge(keyOnly)
    expect(markPendingRechargeRetried(keyOnly.clientRequestId, USER)).toEqual({
      ...keyOnly,
      retried: true,
    })
    // Already on record — asking again changes nothing, so nothing is written.
    const written = intercept('setItem', slot, () => {
      throw new Error('must not write')
    })
    try {
      expect(markPendingRechargeRetried(keyOnly.clientRequestId, USER)).toEqual(
        { ...keyOnly, retried: true }
      )
    } finally {
      written.undo()
    }
  })

  it('markPendingRechargeRetried: a record that names its order needs no marker — it is returned as it is and nothing is written', () => {
    writePendingRecharge(resolved())
    const written = intercept('setItem', slot, () => {
      throw new Error('must not write')
    })
    try {
      expect(markPendingRechargeRetried('rc-resolved', USER)).toEqual(
        resolved()
      )
    } finally {
      written.undo()
    }
  })

  it.each([
    {
      name: 'a record that names another user',
      put: () =>
        globalThis.localStorage.setItem(
          slot,
          JSON.stringify({
            clientRequestId: 'rc-asked',
            amountCents: 5000,
            uid: OTHER,
          })
        ),
    },
    {
      name: 'a record of the previous build that names no user',
      put: () =>
        globalThis.localStorage.setItem(
          WISCHOICER_PENDING_RECHARGE_KEY,
          JSON.stringify({ clientRequestId: 'rc-asked', amountCents: 5000 })
        ),
    },
    {
      name: 'a record under another key',
      put: () =>
        writePendingRecharge({
          clientRequestId: 'rc-someone-elses',
          amountCents: 5000,
          uid: USER,
        }),
    },
    {
      name: 'no record at all — the tab holding it moved on meanwhile',
      put: () => {},
    },
  ])(
    'markPendingRechargeRetried answers null, and leaves the slots as they are, for $name',
    ({ put }) => {
      put()
      const snapshot = [
        globalThis.localStorage.getItem(slot),
        globalThis.localStorage.getItem(WISCHOICER_PENDING_RECHARGE_KEY),
      ]
      expect(markPendingRechargeRetried('rc-asked', USER)).toBeNull()
      expect([
        globalThis.localStorage.getItem(slot),
        globalThis.localStorage.getItem(WISCHOICER_PENDING_RECHARGE_KEY),
      ]).toEqual(snapshot)
    }
  )

  it('markPendingRechargeRetried answers null while the slot cannot be read or written', () => {
    writePendingRecharge({
      clientRequestId: 'rc-repeat-me',
      amountCents: 5000,
      uid: USER,
    })
    const unreadable = intercept('getItem', slot, () => {
      throw new Error('SecurityError: The operation is insecure.')
    })
    try {
      expect(markPendingRechargeRetried('rc-repeat-me', USER)).toBeNull()
    } finally {
      unreadable.undo()
    }
    const unwritable = intercept('setItem', slot, () => {
      throw new Error('QuotaExceededError')
    })
    try {
      expect(markPendingRechargeRetried('rc-repeat-me', USER)).toBeNull()
    } finally {
      unwritable.undo()
    }
    expect(readPendingRecharge(USER)).toEqual({
      clientRequestId: 'rc-repeat-me',
      amountCents: 5000,
      uid: USER,
    })
  })

  it('sections of one user’s slot run one at a time; another user’s slot is not held up', async () => {
    const held = gate()
    const undo = setLocks(undefined)
    try {
      const events: string[] = []
      const first = withPendingRechargeSlot(USER, async () => {
        events.push('first:start')
        await held.promise
        events.push('first:end')
        return 'first'
      })
      const second = withPendingRechargeSlot(USER, () => {
        events.push('second')
        return 'second'
      })
      const bystander = withPendingRechargeSlot(OTHER, () => {
        events.push('other user')
        return 'other'
      })
      await Promise.resolve()
      await Promise.resolve()
      expect(events).toEqual(['first:start', 'other user'])
      held.open()
      expect(await Promise.all([first, second, bystander])).toEqual([
        'first',
        'second',
        'other',
      ])
      expect(events).toEqual([
        'first:start',
        'other user',
        'first:end',
        'second',
      ])
    } finally {
      // Open the gate whatever happened above: a section left waiting would
      // keep this tab's queue for that lock name busy for every test after it.
      held.open()
      undo()
    }
  })

  it('a section that throws hands its error to the caller and does not keep the slot locked', async () => {
    const undo = setLocks(undefined)
    try {
      await expect(
        withPendingRechargeSlot(USER, () => {
          throw new Error('boom')
        })
      ).rejects.toThrow('boom')
      expect(await withPendingRechargeSlot(USER, () => 'next')).toBe('next')
    } finally {
      undo()
    }
  })

  it('where the Web Locks API is there the slot lock is asked of it by name and held until the section settles', async () => {
    const { manager, asked } = webLocks()
    const held = gate()
    const undo = setLocks(manager)
    try {
      const section = withPendingRechargeSlot(USER, async () => {
        await held.promise
        return 'section'
      })
      // The same lock, asked for through the API directly.
      let rivals = 0
      const rival = manager.request(
        `${WISCHOICER_PENDING_RECHARGE_KEY}:lock:${USER}`,
        () => {
          rivals += 1
          return 'rival'
        }
      )
      const otherUser = withPendingRechargeSlot(OTHER, () => 'other')
      await Promise.resolve()
      await Promise.resolve()
      await Promise.resolve()
      expect({ asked: [...asked], rivals }).toEqual({
        asked: [
          `${WISCHOICER_PENDING_RECHARGE_KEY}:lock:${USER}`,
          `${WISCHOICER_PENDING_RECHARGE_KEY}:lock:${USER}`,
          `${WISCHOICER_PENDING_RECHARGE_KEY}:lock:${OTHER}`,
        ],
        rivals: 0,
      })
      held.open()
      expect(await Promise.all([section, rival, otherUser])).toEqual([
        'section',
        'rival',
        'other',
      ])
      expect(rivals).toBe(1)
    } finally {
      held.open()
      undo()
    }
  })

  it('a lock request the API itself does not grant falls back to this tab: the section still runs, exactly once', async () => {
    let grants = 0
    const manager: Manager = {
      request: () => {
        grants += 1
        return Promise.reject(new Error('AbortError: the request was aborted'))
      },
    }
    const undo = setLocks(manager)
    try {
      let ran = 0
      expect(
        await withPendingRechargeSlot(USER, () => {
          ran += 1
          return 'ran'
        })
      ).toBe('ran')
      expect({ grants, ran }).toEqual({ grants: 1, ran: 1 })
    } finally {
      undo()
    }
  })

  it('a section that throws inside the API’s callback is its caller’s error — the fallback does not run it a second time', async () => {
    const { manager } = webLocks()
    const undo = setLocks(manager)
    try {
      let ran = 0
      await expect(
        withPendingRechargeSlot(USER, () => {
          ran += 1
          throw new Error('boom')
        })
      ).rejects.toThrow('boom')
      expect(ran).toBe(1)
    } finally {
      undo()
    }
  })

  /** This tab's copy of the lib. */
  const here: Lib = {
    inspectPendingRecharge,
    newClientRequestId,
    withPendingRechargeSlot,
    writePendingRecharge,
  }

  /** A second copy of the module — its own in-tab queue, the same storage and
   * the same lock API: another tab of the same user. */
  async function otherTab(): Promise<Lib> {
    return (await import('./wischoicer-recharge?tab=2')) as unknown as Lib
  }

  /** One tab deciding on an empty slot whether to mint a key — with a wait
   * between reading the slot and writing it. */
  const decide = (lib: Lib) =>
    lib.withPendingRechargeSlot(USER, async () => {
      const seen = lib.inspectPendingRecharge(USER).state
      await Promise.resolve()
      if (seen !== 'empty') return 'joined'
      return lib.writePendingRecharge({
        clientRequestId: lib.newClientRequestId(),
        amountCents: 5000,
        uid: USER,
      })
        ? 'minted'
        : 'refused'
    })

  it('two tabs of one user never interleave a read-decide-write of the slot where the Web Locks API is there', async () => {
    const tab = await otherTab()
    const { manager } = webLocks()
    const undo = setLocks(manager)
    try {
      expect(await Promise.all([decide(here), decide(tab)])).toEqual([
        'minted',
        'joined',
      ])
      expect(readPendingRecharge(USER)?.amountCents).toBe(5000)
    } finally {
      undo()
    }
  })

  it('without the Web Locks API the lock reaches no further than this tab: two tabs do interleave', async () => {
    const tab = await otherTab()
    const undo = setLocks(null)
    try {
      // Both tabs read the slot EMPTY. The record rule below still keeps the
      // second key off the record — but that tab decided on a stale read and
      // must tell its user to try again instead of joining the first request.
      expect(await Promise.all([decide(here), decide(tab)])).toEqual([
        'minted',
        'refused',
      ])
    } finally {
      undo()
    }
  })

  it('codes of one order are switched one at a time — the lock is held across the request; another order’s switch is not held up', async () => {
    const { manager, asked } = webLocks()
    const held = gate()
    const undo = setLocks(manager)
    try {
      const events: string[] = []
      const first = withPaymentCodeSwitch('ORD-1', async () => {
        events.push('one:start')
        await held.promise
        events.push('one:end')
        return 'one'
      })
      const sameOrder = withPaymentCodeSwitch('ORD-1', () => {
        events.push('one:again')
        return 'again'
      })
      const otherOrder = withPaymentCodeSwitch('ORD-2', () => {
        events.push('two')
        return 'two'
      })
      await Promise.resolve()
      await Promise.resolve()
      await Promise.resolve()
      expect(events).toEqual(['one:start', 'two'])
      held.open()
      expect(await Promise.all([first, sameOrder, otherOrder])).toEqual([
        'one',
        'again',
        'two',
      ])
      expect(events).toEqual(['one:start', 'two', 'one:end', 'one:again'])
      expect(asked).toEqual([
        `${WISCHOICER_PENDING_RECHARGE_KEY}:code:ORD-1`,
        `${WISCHOICER_PENDING_RECHARGE_KEY}:code:ORD-1`,
        `${WISCHOICER_PENDING_RECHARGE_KEY}:code:ORD-2`,
      ])
    } finally {
      held.open()
      undo()
    }
  })

  it('a change to the slot is announced to this user’s listeners in this tab — not to another user’s, not when a write was refused', () => {
    const calls = { user: 0, other: 0 }
    const stopUser = onPendingRechargeChange(USER, () => {
      calls.user += 1
    })
    const stopOther = onPendingRechargeChange(OTHER, () => {
      calls.other += 1
    })
    try {
      writePendingRecharge({
        clientRequestId: 'rc-notice',
        amountCents: 5000,
        uid: USER,
      })
      expect(calls).toEqual({ user: 1, other: 0 })
      writePendingRecharge(resolved({ clientRequestId: 'rc-notice' }))
      expect(calls).toEqual({ user: 2, other: 0 })
      // A stale write that is refused changed nothing.
      expect(
        writePendingRecharge({
          clientRequestId: 'rc-notice',
          amountCents: 5000,
          uid: USER,
        })
      ).toBe(false)
      expect(calls.user).toBe(2)
      // Nor did a removal that found no record of its own.
      expect(
        clearPendingRecharge({ clientRequestId: 'rc-someone-elses' }, USER)
      ).toBe(false)
      expect(calls.user).toBe(2)
      expect(clearPendingRecharge({ clientRequestId: 'rc-notice' }, USER)).toBe(
        true
      )
      expect(calls).toEqual({ user: 3, other: 0 })
      stopUser()
      writePendingRecharge({
        clientRequestId: 'rc-after',
        amountCents: 5000,
        uid: USER,
      })
      expect(calls).toEqual({ user: 3, other: 0 })
    } finally {
      stopUser()
      stopOther()
    }
  })

  it('another tab’s change — a storage event for this user’s slot, the previous build’s slot, or a clearing one — reaches the listener; other keys and a stopped listener do not', () => {
    const events = eventTarget()
    let told = 0
    const stop = onPendingRechargeChange(USER, () => {
      told += 1
    })
    try {
      events.emit(slot)
      events.emit(WISCHOICER_PENDING_RECHARGE_KEY)
      events.emit(null)
      expect(told).toBe(3)
      events.emit('theme')
      events.emit(pendingRechargeStorageKey(OTHER))
      expect(told).toBe(3)
      stop()
      events.emit(slot)
      expect(told).toBe(3)
    } finally {
      stop()
      events.restore()
    }
  })
})
