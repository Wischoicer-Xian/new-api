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
import { afterEach, beforeEach, describe, expect, it, mock } from 'bun:test'
// Hook-level tests for useWischoicerRecharge — the wiring pure-logic tests
// cannot reach: idempotent reuse across a lost-response retry, terminal routing
// of an immediate SUCCESS on create/retry, mount-recovery balance refresh, and
// the A→B cross-user guard that stops one user's intent being re-POSTed under
// another user's session.
//
// Run with: cd web/default && bun test src/features/wallet/hooks/use-wischoicer-recharge.test.ts
import { resolve } from 'node:path'

import { GlobalRegistrator } from '@happy-dom/global-registrator'
import { act, createElement } from 'react'
import { createRoot } from 'react-dom/client'

import i18next from 'i18next'

import zh from '@/i18n/locales/zh.json'
import {
  useAuthStore,
  type AuthBundle,
  type LoginSession,
} from '@/stores/auth-store'

// Provide a DOM (window / document / localStorage / ...) for React + the hook.
GlobalRegistrator.register()
// Real zh bundle on i18next's default instance — the hook maps protocol
// outcomes to user copy through it, so exact message assertions are possible.
i18next.init({ lng: 'zh', fallbackLng: false, resources: { zh } })
// Tell React this is an act environment so effects flush inside act().
;(
  globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT: boolean }
).IS_REACT_ACT_ENVIRONMENT = true

// The previous build's single slot; since #244 R3 it only holds records that
// build wrote, and this build only reads it.
const PENDING_KEY = 'wischoicer_wallet_pending_recharge'
// Legacy cache the login flow no longer writes — never the subject of an intent.
const LEGACY_UID_KEY = 'uid'
// #244 R3: one intent slot per logged-in user, so an account switch on a
// shared browser neither replays nor clears the previous user's intent.
const slotKey = (uid: string) => `${PENDING_KEY}:${uid}`
const USER_A = 1
const USER_B = 2
const apiPath = resolve(import.meta.dir, '../api.ts')

// Mock the wallet api module the hook imports. Each test configures the returns.
const api = {
  // Legacy compat POST (only called in explicit compat mode, #244).
  create: mock<(req: unknown) => Promise<unknown>>(),
  // #244 capability probe → resolved {status, body}, never throws.
  capabilities: mock<() => Promise<unknown>>(),
  // #244 history detail → resolved {status, body}, never throws.
  historyDetail: mock<(orderNo: string) => Promise<unknown>>(),
  promotion: mock<() => Promise<unknown>>(),
  // #125 unified-checkout façade mocks ({status, body} results, never throw).
  unifiedCreate: mock<(req: unknown) => Promise<unknown>>(),
  unifiedGet: mock<(orderNo: string) => Promise<unknown>>(),
  unifiedAttempt: mock<(orderNo: string) => Promise<unknown>>(),
}

await mock.module(apiPath, () => ({
  createWischoicerRecharge: (req: unknown) => api.create(req),
  getWischoicerRechargeCapabilities: () => api.capabilities(),
  getWischoicerRechargeHistoryDetail: (orderNo: string) =>
    api.historyDetail(orderNo),
  getWischoicerRechargePromotion: () => api.promotion(),
  createWischoicerUnifiedRecharge: (req: unknown) => api.unifiedCreate(req),
  getWischoicerUnifiedRecharge: (orderNo: string) => api.unifiedGet(orderNo),
  createWischoicerUnifiedPaymentAttempt: (orderNo: string) =>
    api.unifiedAttempt(orderNo),
}))

const hookModule = await import('./use-wischoicer-recharge')
const { useWischoicerRecharge } = hookModule

interface Harness<T> {
  result: { current: T }
  unmount: () => void
}

// Hooks a test mounted but did not unmount (it failed half-way). Their poll
// timers would keep firing into the next test's mocks, so afterEach unmounts
// whatever is left.
const mountedHooks: Array<() => void> = []

function renderHook<T>(fn: () => T): Harness<T> {
  const container = document.createElement('div')
  document.body.appendChild(container)
  const result = { current: undefined as unknown as T }
  const Comp = () => {
    result.current = fn()
    return null
  }
  const root = createRoot(container)
  act(() => {
    root.render(createElement(Comp))
  })
  let unmounted = false
  const unmount = () => {
    if (unmounted) return
    unmounted = true
    const at = mountedHooks.indexOf(unmount)
    if (at >= 0) mountedHooks.splice(at, 1)
    act(() => {
      root.unmount()
    })
  }
  mountedHooks.push(unmount)
  return { result, unmount }
}

function parseStored(raw: string | null): Record<string, unknown> | null {
  return raw ? (JSON.parse(raw) as Record<string, unknown>) : null
}

/** The intent slot of one user — exactly what that user's next mount reads. */
function readSlot(uid: string): Record<string, unknown> | null {
  return parseStored(globalThis.localStorage.getItem(slotKey(uid)))
}

/** The previous build's single slot. */
function readLegacyPending(): Record<string, unknown> | null {
  return parseStored(globalThis.localStorage.getItem(PENDING_KEY))
}

/** The intent the logged-in user's hook reads: their own slot, else the
 * previous build's single slot. */
function readPending(uid?: string): Record<string, unknown> | null {
  const subject = uid ?? String(useAuthStore.getState().auth.user?.id ?? '')
  return (subject ? readSlot(subject) : null) ?? readLegacyPending()
}

/** Persist an intent the way the hook does: into its owner's slot. A record
 * without a `uid` goes to the previous build's single slot. */
function seedPending(intent: Record<string, unknown>) {
  const uid = typeof intent.uid === 'string' ? intent.uid : undefined
  globalThis.localStorage.setItem(
    uid ? slotKey(uid) : PENDING_KEY,
    JSON.stringify(intent)
  )
}

/** Log a user in through the real auth store — the only identity the hook
 * may read (#244 R3). */
function loginAs(id: number) {
  const now = Math.floor(Date.now() / 1000)
  const session: LoginSession = {
    sid: `sid-${id}`,
    current: true,
    login_method: 'password',
    ip: '127.0.0.1',
    user_agent: 'bun-test',
    created_at: now,
    last_active_at: now,
    expires_at: now + 3600,
  }
  const bundle: AuthBundle = {
    access_token: `test-access-token-${id}`,
    token_type: 'Bearer',
    access_expires_at: now + 3600,
    user: { id, username: `user${id}`, role: 1 },
    session,
  }
  useAuthStore.getState().auth.setBundle(bundle)
}

function logout() {
  useAuthStore.getState().auth.reset('complete')
}

let tokenIssue = 0

/** Renew the access token of the signed-in user — same session, same user, a
 * DIFFERENT credential string. (A renewal that re-issues the identical token
 * could not tell a regression that mistakes a new token for a login switch.) */
function renewToken(id: number) {
  if (useAuthStore.getState().auth.user?.id !== id) loginAs(id)
  const current = useAuthStore.getState().auth
  tokenIssue += 1
  current.setBundle({
    access_token: `test-access-token-${id}-renewed-${tokenIssue}`,
    token_type: 'Bearer',
    access_expires_at: Math.floor(Date.now() / 1000) + 3600,
    user: current.user as AuthBundle['user'],
    session: current.session as LoginSession,
  })
}

/** Write the legacy `uid` cache; only tests about that cache itself use it. */
function setLegacyUid(uid: string) {
  globalThis.localStorage.setItem(LEGACY_UID_KEY, uid)
}

// #244 capability probe answers (resolved {status, body} shapes).
const CAPS_UNIFIED = {
  status: 200,
  body: {
    success: true,
    data: { unifiedAvailable: true, legacyAvailable: false },
  },
}
const CAPS_COMPAT = {
  status: 200,
  body: {
    success: true,
    data: { unifiedAvailable: false, legacyAvailable: true },
  },
}
const CAPS_BOTH_OFF = {
  status: 200,
  body: {
    success: true,
    data: { unifiedAvailable: false, legacyAvailable: false },
  },
}
const CAPS_404 = { status: 404, body: { success: false, message: 'not found' } }

// Default to an authenticated user (A, logged in through the auth store, with
// NO legacy `uid` cache — the state of every session the login flow creates);
// tests that need another user or no user override.
beforeEach(() => {
  globalThis.localStorage.clear()
  logout()
  loginAs(USER_A)
  // Reset, not just clear: a test that failed half-way may leave queued
  // one-shot answers behind, which must not answer the next test's requests.
  for (const endpoint of Object.values(api)) endpoint.mockReset()
  // 默认无活动；测试用 mockResolvedValueOnce 覆盖。
  api.promotion.mockResolvedValue({
    success: true,
    data: { currency: 'CNY', discountBasisPoints: 10000, active: false },
  })
  // #244 默认：目标生产姿态 {unified:true, legacy:false} — 下单只走统一链。
  api.capabilities.mockResolvedValue(CAPS_UNIFIED)
  // 防御性默认：统一链 404 / 历史详情 404（用例按需覆盖）。
  api.unifiedCreate.mockResolvedValue({ status: 404, body: undefined })
  api.unifiedGet.mockResolvedValue({ status: 404, body: undefined })
  api.unifiedAttempt.mockResolvedValue({ status: 404, body: undefined })
  // Mirrors the real handler body: the browser envelope, no machine code.
  api.historyDetail.mockResolvedValue({
    status: 404,
    body: { success: false, message: '订单不存在' },
  })
})

afterEach(() => {
  for (const unmount of mountedHooks.splice(0)) unmount()
  globalThis.localStorage.clear()
  logout()
})

const settle = async (ms = 20) => {
  await act(async () => {
    await new Promise((r) => setTimeout(r, ms))
  })
}

/** Wait for an explicit condition instead of a fixed sleep. */
const waitUntil = async (condition: () => boolean, timeoutMs = 8000) => {
  const deadline = Date.now() + timeoutMs
  while (!condition()) {
    if (Date.now() > deadline) {
      throw new Error('waitUntil: condition not met in time')
    }
    await act(async () => {
      await new Promise((r) => setTimeout(r, 10))
    })
  }
}

const PENDING_VERIFICATION_ZH =
  zh.translation[
    'Your previous recharge is pending verification. Please check your recharge history or contact support.'
  ]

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

describe('useWischoicerRecharge — idempotency wiring', () => {
  it('persists the intent before the POST and reuses the id on a lost unified-response retry', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedCreate.mockRejectedValueOnce(new Error('network down'))
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'ORD1',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
      },
    })
    api.unifiedAttempt.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'ORD1',
        attemptSeq: 1,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=x',
        expireTime: expire,
      },
    })

    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )

    // The promotion-config probe must settle before ordering is unblocked
    // (fail-closed #98); these tests exercise the idempotency wiring below it.
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    const afterFail = readPending()
    expect(afterFail).not.toBeNull()
    expect(afterFail?.amountCents).toBe(5000)
    expect(afterFail?.uid).toBe(String(USER_A))
    expect(afterFail?.unified).toBe(true)
    const firstId = afterFail?.clientRequestId

    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    const retryReq = api.unifiedCreate.mock.calls[1][0] as {
      clientRequestId: string
    }
    expect(retryReq.clientRequestId).toBe(firstId)

    unmount()
  })

  it('a lost LEGACY response keeps the original key + channel and blocks every retry (#244)', async () => {
    // 反例「首笔已落库但响应丢失」：the first legacy POST was persisted on the
    // server, only its response was lost. The browser cannot know that, so the
    // result is UNKNOWN: the original key and channel stay persisted and no
    // ordinary retry, amount change, reset, refresh or channel switch may
    // overwrite the intent or place a second order.
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    api.create.mockRejectedValueOnce(new Error('network down'))

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    const kept = readPending()
    const firstId = kept?.clientRequestId
    // Key-only, on the legacy channel (no unified flag), owned by this user.
    expect(kept).toEqual({
      clientRequestId: firstId,
      amountCents: 5000,
      uid: String(USER_A),
    })
    expect(result.current.pendingVerification).toBe(true)
    expect(result.current.heldIntent).toEqual({
      clientRequestId: firstId,
      amountCents: 5000,
      channel: 'legacy',
      reason: 'unknown-result',
    })
    // The copy says "pending verification" — never an invitation to retry.
    expect(result.current.error).toBe(PENDING_VERIFICATION_ZH)

    // Same amount and another amount alike: no second POST, the record is
    // left exactly as it is, and the UI's reset does not discard it either.
    for (const amount of [5000, 10000]) {
      await act(async () => {
        ok = await result.current.createOrder(amount)
      })
      expect(ok).toBe(false)
    }
    await act(async () => {
      result.current.reset()
    })
    expect(api.create.mock.calls.length).toBe(1)
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    expect(readPending()).toEqual(kept)
    unmount()

    // Refresh after the server switched the ordering channel to unified: the
    // legacy intent is still held — never replayed, never re-routed.
    api.capabilities.mockResolvedValue(CAPS_UNIFIED)
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'U-SHOULD-NOT-EXIST',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAY',
      },
    })
    const refreshed = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect(refreshed.result.current.pendingVerification).toBe(true)
    expect(refreshed.result.current.heldIntent?.clientRequestId).toBe(firstId)
    ok = true
    await act(async () => {
      ok = await refreshed.result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.create.mock.calls.length).toBe(1)
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    expect(readPending()).toEqual(kept)
    refreshed.unmount()
  })

  it.each([400, 401, 403, 404, 409, 429])(
    'an authoritative legacy refusal (%i) leaves no unknown intent — a retry starts a fresh key',
    async (status) => {
      // Every gate behind these statuses runs BEFORE the order is persisted
      // (or closes it for release), so the server states "no order under this
      // key": nothing is pending verification and the user may simply retry.
      api.capabilities.mockResolvedValue(CAPS_COMPAT)
      api.create
        .mockResolvedValueOnce({
          status,
          body:
            status === 404
              ? routeMissBody('POST', '/api/wallet/recharges')
              : { success: false, message: 'refused' },
        })
        .mockResolvedValue({
          status: 200,
          body: {
            success: true,
            data: {
              orderNo: 'LEG-RETRY',
              amountCents: 5000,
              currency: 'CNY',
              status: 'PENDING_PAYMENT',
              codeUrl: 'weixin://wxpay/bizpayurl?pr=retry',
              expireTime: Math.floor(Date.now() / 1000) + 600,
            },
          },
        })

      const { result, unmount } = renderHook(() => useWischoicerRecharge())
      await settle()

      let ok = true
      await act(async () => {
        ok = await result.current.createOrder(5000)
      })
      expect(ok).toBe(false)
      const firstReq = api.create.mock.calls[0][0] as {
        clientRequestId: string
      }
      expect(result.current.pendingVerification).toBe(false)
      expect(result.current.heldIntent).toBeNull()
      expect(readPending()).toBeNull()

      await act(async () => {
        ok = await result.current.createOrder(5000)
      })
      expect(ok).toBe(true)
      expect(api.create.mock.calls.length).toBe(2)
      const secondReq = api.create.mock.calls[1][0] as {
        clientRequestId: string
      }
      expect(secondReq.clientRequestId).not.toBe(firstReq.clientRequestId)
      expect(result.current.isUnified).toBe(false)
      expect(api.unifiedCreate.mock.calls.length).toBe(0)
      unmount()
    }
  )

  it.each([0, 408, 500, 502, 503, 504])(
    'an unknown legacy result (%i) holds the original key — never a second POST',
    async (status) => {
      api.capabilities.mockResolvedValue(CAPS_COMPAT)
      api.create.mockResolvedValue({
        status,
        body:
          status === 0
            ? undefined
            : { success: false, message: '充值服务暂不可用，请稍后再试' },
      })

      const { result, unmount } = renderHook(() => useWischoicerRecharge())
      await settle()

      let ok = true
      await act(async () => {
        ok = await result.current.createOrder(5000)
      })
      expect(ok).toBe(false)
      const kept = readPending()
      expect(result.current.heldIntent).toMatchObject({
        clientRequestId: kept?.clientRequestId,
        channel: 'legacy',
        reason: 'unknown-result',
      })
      // Even with the server's own "try again later" copy available, the UI
      // says the result is pending verification instead.
      expect(result.current.error).toBe(PENDING_VERIFICATION_ZH)

      await act(async () => {
        ok = await result.current.createOrder(5000)
      })
      expect(ok).toBe(false)
      expect(api.create.mock.calls.length).toBe(1)
      expect(readPending()).toEqual(kept)
      unmount()
    }
  )

  it('fires onRechargeSuccess exactly once when a create/retry returns an immediate SUCCESS', async () => {
    const now = Math.floor(Date.now() / 1000)
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'ORD-PAID',
        amountCents: 5000,
        currency: 'CNY',
        status: 'COMPLETED',
        paidTime: now,
      },
    })

    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )

    // Let the promotion-config probe settle first, then seed the dropped-create
    // intent (no orderNo). Seeding after mount keeps the mount-recovery path out
    // of the way so this test exercises the explicit retry (createOrder) path:
    // retrying with the same id gets back an order that is already paid/credited.
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })
    seedPending({
      clientRequestId: 'rc-immediate',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
    })

    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    // Reused the persisted id (no duplicate order), and terminal routing fired.
    const req = api.unifiedCreate.mock.calls[0][0] as {
      clientRequestId: string
    }
    expect(req.clientRequestId).toBe('rc-immediate')
    expect(onSuccess).toHaveBeenCalledTimes(1)
    expect(readPending()).toBeNull()

    unmount()
  })
})

describe('useWischoicerRecharge — recovery & cross-user ownership', () => {
  it('fires onRechargeSuccess exactly once when mount recovery finds SUCCESS', async () => {
    const now = Math.floor(Date.now() / 1000)
    seedPending({
      clientRequestId: 'rc-recovered',
      amountCents: 5000,
      uid: String(USER_A),
      orderNo: 'ORD-S',
      expireTime: now + 100,
    })
    // #244: a legacy-origin orderNo is recovered through the NEW history
    // detail endpoint, never the removed legacy order GET.
    api.historyDetail.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'ORD-S',
          amountCents: 5000,
          currency: 'CNY',
          status: 'SUCCESS',
          paidTime: now,
        },
      },
    })

    const onSuccess = mock()
    const { unmount } = renderHook(() => useWischoicerRecharge(onSuccess))

    await act(async () => {
      await new Promise((r) => setTimeout(r, 50))
    })

    expect(api.historyDetail.mock.calls.length).toBe(1)
    expect(api.historyDetail.mock.calls[0][0]).toBe('ORD-S')
    expect(api.create.mock.calls.length).toBe(0)
    expect(api.unifiedGet.mock.calls.length).toBe(0)
    expect(onSuccess).toHaveBeenCalledTimes(1)
    expect(readPending()).toBeNull()
    unmount()
  })

  it("never re-POSTs another user's leftover intent on an A→B switch, and does not discard it either", async () => {
    // User B is now logged in on the same browser, but the intent belongs to A.
    const recordOfA = {
      clientRequestId: 'rc-A',
      amountCents: 5000,
      uid: String(USER_A),
    }
    seedPending(recordOfA)
    loginAs(USER_B)

    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )

    await settle(50)

    // A's intent must NOT be recovered — neither re-POSTed nor read under B…
    expect(api.create).not.toHaveBeenCalled()
    expect(api.unifiedCreate).not.toHaveBeenCalled()
    expect(api.historyDetail).not.toHaveBeenCalled()
    expect(api.unifiedGet).not.toHaveBeenCalled()
    expect(onSuccess).not.toHaveBeenCalled()
    expect(result.current.heldIntent).toBeNull()
    // …and it is not B's to discard: A finds it again, untouched (#244 R3).
    expect(readSlot(String(USER_A))).toEqual(recordOfA)
    expect(readSlot(String(USER_B))).toBeNull()

    unmount()
  })
})

describe('useWischoicerRecharge — promotion config fail-closed (#98)', () => {
  it.each([
    { name: 'non-success response', value: { success: false, message: '价格暂不可用，请稍后再试' } },
    { name: 'empty response', value: undefined },
    { name: 'invalid discount payload', value: { success: true, data: { campaignName: 'bad', discountBasisPoints: 0, active: true } } },
  ])('disables ordering on $name without creating an order', async ({ value }) => {
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    api.promotion.mockResolvedValue(value)

    const { result, unmount } = renderHook(() => useWischoicerRecharge())

    await act(async () => {
      await new Promise((r) => setTimeout(r, 50))
    })
    expect(result.current.promotionUnavailable).toBe(true)
    expect(result.current.promotion).toBeNull()

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.create).not.toHaveBeenCalled()
    expect(readPending()).toBeNull()
    unmount()
  })

  it('keeps ordering enabled when the config says full price', async () => {
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    api.create.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'ORD-FULL',
          amountCents: 5000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          payAmountCents: 5000,
          discountBasisPoints: 10000,
        },
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50))
    })
    expect(result.current.promotionUnavailable).toBe(false)
    expect(result.current.promotion?.active).toBe(false)

    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    // 权威实付字段随订单投影进 state；hook 不自行推算折扣。
    expect(result.current.order?.payAmountCents).toBe(5000)
    expect(result.current.order?.discountBasisPoints).toBe(10000)
    unmount()
  })
})

describe('useWischoicerRecharge — promotion config in flight (#98 O1)', () => {
  it('blocks createOrder while the config is in flight and unblocks once it lands at full price', async () => {
    let resolvePromotion!: (value: unknown) => void
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    api.promotion.mockImplementation(
      () => new Promise((resolve) => { resolvePromotion = resolve })
    )

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })
    expect(result.current.promotionLoading).toBe(true)
    expect(result.current.promotionUnavailable).toBe(false)

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.create).not.toHaveBeenCalled()
    expect(readPending()).toBeNull()

    await act(async () => {
      resolvePromotion({
        success: true,
        data: { currency: 'CNY', discountBasisPoints: 10000, active: false },
      })
      await new Promise((r) => setTimeout(r, 20))
    })
    expect(result.current.promotionLoading).toBe(false)
    expect(result.current.promotionUnavailable).toBe(false)

    // 无活动配置正常返回（active=false）时必须恢复可下单。
    api.create.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'ORD-LOAD',
          amountCents: 5000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          payAmountCents: 5000,
          discountBasisPoints: 10000,
        },
      },
    })
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    expect(api.create).toHaveBeenCalledTimes(1)
    unmount()
  })
})

describe('useWischoicerRecharge — unified checkout (#125)', () => {
  it('routes the create through the unified façade and fills the QR code', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: '2A7B9C00000000000000',
        amountCents: 23000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        payAmountCents: 23000,
        expireTime: expire,
        createTime: expire - 60,
        clientRequestId: 'crid-1',
      },
    })
    api.unifiedAttempt.mockResolvedValue({
      status: 201,
      body: {
        orderNo: '2A7B9C00000000000000',
        attemptSeq: 1,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=abc',
        payAmountCents: 23000,
        expireTime: expire,
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })

    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(23000)
    })
    expect(ok).toBe(true)
    // The legacy chain must never see a unified-routed intent.
    expect(api.create.mock.calls.length).toBe(0)
    expect(api.unifiedCreate.mock.calls.length).toBe(1)
    // The QR code was fetched right after the order was created.
    expect(api.unifiedAttempt.mock.calls.length).toBe(1)
    expect(api.unifiedAttempt.mock.calls[0][0]).toBe('2A7B9C00000000000000')
    expect(result.current.order?.codeUrl).toBe('weixin://wxpay/bizpayurl?pr=abc')
    // The persisted intent records the unified channel for recovery.
    const pending = readPending()
    expect(pending?.unified).toBe(true)
    expect(pending?.orderNo).toBe('2A7B9C00000000000000')

    unmount()
  })

  it('accepts a non-tier whole-yuan amount on the unified chain', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedCreate.mockImplementation((req: unknown) => {
      const body = (
        req as { amountCents: number; clientRequestId: string }
      ).amountCents
      return Promise.resolve({
        status: 201,
        body: {
          orderNo: 'U17',
          amountCents: body,
          currency: 'CNY',
          status: 'PENDING_PAY',
          expireTime: expire,
        },
      })
    })
    api.unifiedAttempt.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'U17',
        attemptSeq: 1,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=17',
        expireTime: expire,
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })

    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(1700) // ¥17 — rejected by the six tiers
    })
    expect(ok).toBe(true)
    expect(api.unifiedCreate.mock.calls[0][0]).toMatchObject({
      amountCents: 1700,
    })

    unmount()
  })

  it('orders on the legacy chain ONLY in explicit compat mode, with no unified attempt (#244)', async () => {
    // Server reports unifiedAvailable:false + legacyAvailable:true (compat
    // switch on): a NEW legacy order is allowed — but no unified POST is ever
    // fired for it.
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    api.create.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'LEG1',
          amountCents: 5000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          codeUrl: 'weixin://wxpay/bizpayurl?pr=legacy',
          expireTime: Math.floor(Date.now() / 1000) + 600,
        },
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })
    expect(result.current.available).toBe(true)
    expect(result.current.capabilities).toEqual({
      unifiedAvailable: false,
      legacyAvailable: true,
    })

    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    expect(api.create.mock.calls.length).toBe(1)
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    // The legacy order already carries a code: no attempt call is needed.
    expect(api.unifiedAttempt.mock.calls.length).toBe(0)
    expect(result.current.order?.codeUrl).toBe(
      'weixin://wxpay/bizpayurl?pr=legacy'
    )
    // The intent stays on the legacy channel (no unified flag).
    const pending = readPending()
    expect(pending?.unified).toBeUndefined()
    expect(pending?.orderNo).toBe('LEG1')

    unmount()
  })

  it('recovers a lost unified create response idempotently on the unified channel', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'UREC1',
        amountCents: 10000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
        clientRequestId: 'crid-recover',
      },
    })
    api.unifiedAttempt.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'UREC1',
        attemptSeq: 1,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=rec',
        expireTime: expire,
      },
    })
    // The intent exists without an orderNo: the create response was lost.
    seedPending({
      clientRequestId: 'crid-recover',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 30))
    })

    // Recovery re-POSTed on the unified channel with the SAME key, then
    // fetched the code — the legacy chain was never touched.
    expect(api.unifiedCreate.mock.calls.length).toBe(1)
    expect(api.unifiedCreate.mock.calls[0][0]).toMatchObject({
      clientRequestId: 'crid-recover',
      amountCents: 10000,
    })
    expect(api.create.mock.calls.length).toBe(0)
    expect(api.unifiedAttempt.mock.calls.length).toBe(1)
    expect(result.current.order?.codeUrl).toBe('weixin://wxpay/bizpayurl?pr=rec')

    unmount()
  })

  it('surfaces a switching 409 as a safe retryable message and keeps the order', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'USW1',
        amountCents: 20000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
      },
    })
    api.unifiedAttempt.mockResolvedValue({
      status: 409,
      body: { code: 'ATTEMPT_SWITCH_IN_PROGRESS', retryAfter: 3 },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })

    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(20000)
    })
    expect(ok).toBe(true)
    expect(result.current.error).not.toBeNull()
    // The order stays alive for polling / a manual retry from the dialog.
    expect(result.current.order?.orderNo).toBe('USW1')
    const pending = readPending()
    expect(pending?.unified).toBe(true)
    expect(pending?.orderNo).toBe('USW1')

    unmount()
  })

  it('rejects a fractional / out-of-range amount before any request', async () => {
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })

    for (const cents of [0, -1700, 1050, 17.5, 10_000_100]) {
      let ok = true
      await act(async () => {
        ok = await result.current.createOrder(cents)
      })
      expect(ok).toBe(false)
    }
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    expect(api.create.mock.calls.length).toBe(0)
    // A rejected amount must not leave a stale intent behind.
    expect(readPending()).toBeNull()

    unmount()
  })
})

// ---------------------------------------------------------------------------
// #125 R1 — B-1 跨轮询码保留、I-3 分流负例、I-1 会话级探测缓存
// ---------------------------------------------------------------------------

describe('useWischoicerRecharge — unified QR survives the poll (#125 R1 B-1)', () => {
  it('keeps order.codeUrl across a poll tick on the unified chain', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'POLL1',
        amountCents: 23000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
      },
    })
    api.unifiedAttempt.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'POLL1',
        attemptSeq: 1,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=poll1',
        expireTime: expire,
      },
    })
    // The unified detail projection never carries a codeUrl — this is exactly
    // the shape that used to wipe the QR on every poll tick.
    api.unifiedGet.mockResolvedValue({
      status: 200,
      body: {
        orderNo: 'POLL1',
        amountCents: 23000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
        createTime: expire - 600,
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })
    await act(async () => {
      await result.current.createOrder(23000)
    })
    expect(result.current.order?.codeUrl).toBe(
      'weixin://wxpay/bizpayurl?pr=poll1'
    )

    // Let the 3s poller fire once (POLL_INTERVAL_MS=3000).
    await act(async () => {
      await new Promise((r) => setTimeout(r, 3400))
    })
    expect(result.current.order?.codeUrl).toBe(
      'weixin://wxpay/bizpayurl?pr=poll1'
    )
    expect(result.current.phase).toBe('pending_payment')
    expect(api.unifiedGet.mock.calls.length).toBeGreaterThanOrEqual(1)
    expect(api.unifiedAttempt.mock.calls.length).toBe(1)

    unmount()
  }, 20000)

  it('recovers a unified intent with its persisted code without re-fetching', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedGet.mockResolvedValue({
      status: 200,
      body: {
        orderNo: 'RECO1',
        amountCents: 10000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
        createTime: expire - 600,
      },
    })
    // The intent persisted BEFORE the refresh carries the live code (R1 B-1).
    seedPending({
      clientRequestId: 'crid-code',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'RECO1',
      expireTime: expire,
      codeUrl: 'weixin://wxpay/bizpayurl?pr=kept',
      attemptSeq: 1,
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 30))
    })

    expect(api.unifiedGet.mock.calls.length).toBe(1)
    expect(api.unifiedGet.mock.calls[0][0]).toBe('RECO1')
    // No payment-attempts call on mount: the persisted code is still live.
    expect(api.unifiedAttempt.mock.calls.length).toBe(0)
    expect(result.current.order?.codeUrl).toBe('weixin://wxpay/bizpayurl?pr=kept')
    // The unified flag survives the recovery round-trip.
    expect(readPending()?.unified).toBe(true)
    expect(readPending()?.codeUrl).toBe('weixin://wxpay/bizpayurl?pr=kept')

    unmount()
  })

  it('reuses a persisted code only for the very order the recovery answers for — never on another order', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedGet.mockResolvedValue({
      status: 200,
      body: {
        // The answer names ANOTHER order than the record does.
        orderNo: 'RECO-ANSWER',
        amountCents: 10000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
        createTime: expire - 600,
      },
    })
    api.unifiedAttempt.mockResolvedValue({
      status: 201,
      body: {
        attemptSeq: 1,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=fresh',
        expireTime: expire,
      },
    })
    seedPending({
      clientRequestId: 'crid-foreign-code',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'RECO-RECORD',
      expireTime: expire,
      codeUrl: 'weixin://wxpay/bizpayurl?pr=kept',
      attemptSeq: 1,
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)
    // A code is bound to one order (and its amount): it is never shown under
    // another order's name — a fresh one is fetched for the order on screen.
    expect({
      askedFor: api.unifiedGet.mock.calls[0]?.[0] ?? null,
      codeOnScreen: result.current.order?.codeUrl ?? null,
      switches: api.unifiedAttempt.mock.calls.length,
      codeInSlot: readPending()?.codeUrl ?? null,
    }).toEqual({
      askedFor: 'RECO-RECORD',
      codeOnScreen: 'weixin://wxpay/bizpayurl?pr=fresh',
      switches: 1,
      codeInSlot: 'weixin://wxpay/bizpayurl?pr=fresh',
    })
    unmount()
  })
})

describe('useWischoicerRecharge — unified failure boundaries (#125 R1 I-3, #244)', () => {
  it.each([400, 404, 409])(
    'does NOT fall back to legacy on an authoritative unified refusal (%i): the server states no order exists',
    async (status) => {
      api.unifiedCreate.mockResolvedValue({
        status,
        body: { code: 'WALLET_MAPPING_NOT_FOUND', message: '账户尚未关联统一账号，请联系客服' },
      })

      const { result, unmount } = renderHook(() => useWischoicerRecharge())
      await settle()

      let ok = true
      await act(async () => {
        ok = await result.current.createOrder(23000)
      })
      expect(ok).toBe(false)
      // #244: ANY unified failure (incl. 404) is final — the legacy POST is
      // never attempted as a fallback.
      expect(api.create.mock.calls.length).toBe(0)
      expect(result.current.error).toBe('账户尚未关联统一账号，请联系客服')
      expect(api.unifiedCreate.mock.calls.length).toBe(1)
      // Every gate behind a unified 4xx runs before the order is persisted:
      // nothing is unknown, so nothing is held and the user is free to retry
      // with any amount (no lock-in on the refused one).
      expect(readPending()).toBeNull()
      expect(result.current.heldIntent).toBeNull()
      expect(result.current.pendingVerification).toBe(false)
      unmount()
    }
  )

  it.each([500, 503])(
    'does NOT fall back to legacy on an UNKNOWN unified result (%i): the original key is held',
    async (status) => {
      api.unifiedCreate.mockResolvedValue({
        status,
        body: {
          code: 'SERVICE_UNAVAILABLE',
          message: '充值服务暂不可用，请稍后再试',
        },
      })

      const { result, unmount } = renderHook(() => useWischoicerRecharge())
      await settle()

      let ok = true
      await act(async () => {
        ok = await result.current.createOrder(23000)
      })
      expect(ok).toBe(false)
      expect(api.create.mock.calls.length).toBe(0)
      expect(result.current.error).toBe('充值服务暂不可用，请稍后再试')
      expect(api.unifiedCreate.mock.calls.length).toBe(1)
      // The intent stays persisted on the unified channel — held on its
      // original key, only the identical request may be repeated.
      const kept = readPending()
      expect(kept?.unified).toBe(true)
      expect(kept?.orderNo).toBeUndefined()
      expect(result.current.heldIntent).toMatchObject({
        clientRequestId: kept?.clientRequestId,
        amountCents: 23000,
        channel: 'unified',
        reason: 'unknown-result',
      })
      unmount()
    }
  )

  it('polls a unified order only through the unified façade', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'UPOL',
        amountCents: 20000,
        currency: 'CNY',
        status: 'PAYMENT_SUCCESS_FULFILLING',
        expireTime: expire,
      },
    })
    api.unifiedGet.mockResolvedValue({
      status: 200,
      body: {
        orderNo: 'UPOL',
        amountCents: 20000,
        currency: 'CNY',
        status: 'PAYMENT_SUCCESS_FULFILLING',
        expireTime: expire,
        createTime: expire - 600,
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })
    await act(async () => {
      await result.current.createOrder(20000)
    })

    await act(async () => {
      await new Promise((r) => setTimeout(r, 3400))
    })
    expect(api.unifiedGet.mock.calls.length).toBeGreaterThanOrEqual(1)
    expect(api.historyDetail.mock.calls.length).toBe(0)
    expect(result.current.phase).toBe('crediting')

    unmount()
  }, 20000)

  it('recovers a unified intent with an orderNo via the unified GET and keeps the flag', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedGet.mockResolvedValue({
      status: 200,
      body: {
        orderNo: 'UREC2',
        amountCents: 10000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
        createTime: expire - 600,
      },
    })
    api.unifiedAttempt.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'UREC2',
        attemptSeq: 2,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=urec2',
        expireTime: expire,
      },
    })
    seedPending({
      clientRequestId: 'crid-urec2',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'UREC2',
      expireTime: expire,
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 30))
    })

    expect(api.unifiedGet.mock.calls.length).toBe(1)
    expect(api.unifiedGet.mock.calls[0][0]).toBe('UREC2')
    expect(api.historyDetail.mock.calls.length).toBe(0)
    // No persisted code → the QR is fetched on the unified channel.
    expect(api.unifiedAttempt.mock.calls.length).toBe(1)
    expect(result.current.order?.codeUrl).toBe('weixin://wxpay/bizpayurl?pr=urec2')
    expect(readPending()?.unified).toBe(true)

    unmount()
  })

  it('fetchQrCode hits the attempt endpoint and routes alreadyPaid into crediting', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'UPAID',
        amountCents: 20000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
      },
    })
    // First fetch: switching (backoff). Manual retry: alreadyPaid.
    api.unifiedAttempt
      .mockResolvedValueOnce({
        status: 409,
        body: { code: 'ATTEMPT_SWITCH_IN_PROGRESS', retryAfter: 3 },
      })
      .mockResolvedValueOnce({
        status: 200,
        body: {
          orderAlreadyPaid: true,
          orderNo: 'UPAID',
          paymentStatus: 'PAID',
          status: 'PAYMENT_SUCCESS_FULFILLING',
          payAmountCents: 20000,
          expireTime: expire,
        },
      })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })
    await act(async () => {
      await result.current.createOrder(20000)
    })
    expect(api.unifiedAttempt.mock.calls.length).toBe(1)
    expect(result.current.order?.codeUrl).toBeUndefined()

    let attempt: Awaited<ReturnType<typeof result.current.fetchQrCode>>
    await act(async () => {
      attempt = await result.current.fetchQrCode('UPAID')
    })
    expect(attempt?.kind).toBe('alreadyPaid')
    expect(api.unifiedAttempt.mock.calls.length).toBe(2)
    expect(api.unifiedAttempt.mock.calls[1][0]).toBe('UPAID')
    // The order phase advanced from the authoritative paid answer.
    expect(result.current.phase).toBe('crediting')
    expect(result.current.order?.status).toBe('PAYMENT_SUCCESS_FULFILLING')

    unmount()
  })
})

describe('useWischoicerRecharge — capability probe (#244)', () => {
  it('fails closed when the capabilities endpoint answers 404: no ordering, no legacy attempt', async () => {
    api.capabilities.mockResolvedValue(CAPS_404)
    api.create.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'LEG-C',
          amountCents: 5000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          codeUrl: 'weixin://wxpay/bizpayurl?pr=legc',
          expireTime: Math.floor(Date.now() / 1000) + 600,
        },
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })

    expect(result.current.available).toBe(false)
    expect(result.current.capabilities).toBeNull()

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    // No order is created on ANY chain; the legacy POST is never attempted.
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    expect(api.create.mock.calls.length).toBe(0)
    expect(result.current.error).not.toBeNull()
    expect(readPending()).toBeNull()

    unmount()
  })

  it('fails closed when the capabilities endpoint reports both chains off', async () => {
    api.capabilities.mockResolvedValue(CAPS_BOTH_OFF)
    api.create.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'LEG-D',
          amountCents: 5000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          expireTime: Math.floor(Date.now() / 1000) + 600,
        },
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })

    // Wallet mounted and the flags readable, but no ordering channel exists.
    expect(result.current.available).toBe(false)
    expect(result.current.capabilities).toEqual({
      unifiedAvailable: false,
      legacyAvailable: false,
    })

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    expect(api.create.mock.calls.length).toBe(0)
    expect(result.current.error).not.toBeNull()

    unmount()
  })

  it('fails closed on a malformed 200 capabilities body', async () => {
    api.capabilities.mockResolvedValue({
      status: 200,
      body: { success: true, data: { unifiedAvailable: 'yes' } },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })

    expect(result.current.available).toBe(false)
    expect(result.current.capabilities).toBeNull()

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    expect(api.create.mock.calls.length).toBe(0)

    unmount()
  })
})

// ---------------------------------------------------------------------------
// #125 R2 — F30 跨恢复轮询分流、II-4 404 改写、fetchQrCode 失败写 error
// ---------------------------------------------------------------------------

describe('useWischoicerRecharge — R2 additions', () => {
  it('polls a recovered code-carrying unified intent through the unified façade across a tick (F30)', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedGet.mockResolvedValue({
      status: 200,
      body: {
        orderNo: 'F30REC',
        amountCents: 10000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
        createTime: expire - 600,
      },
    })
    seedPending({
      clientRequestId: 'crid-f30',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'F30REC',
      expireTime: expire,
      codeUrl: 'weixin://wxpay/bizpayurl?pr=f30',
      attemptSeq: 1,
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 30))
    })
    // Recovery itself: exactly one unified GET, no code switch.
    expect(api.unifiedGet.mock.calls.length).toBe(1)
    expect(api.unifiedAttempt.mock.calls.length).toBe(0)

    // Cross one poll tick: the recovered intent MUST keep polling unified —
    // the F30 mutant (unifiedRef not set on recovery) polls legacy, where a
    // unified order is invisible forever, so payment status never advances.
    await act(async () => {
      await new Promise((r) => setTimeout(r, 3400))
    })
    expect(api.unifiedGet.mock.calls.length).toBeGreaterThanOrEqual(2)
    expect(api.historyDetail.mock.calls.length).toBe(0)
    expect(result.current.order?.codeUrl).toBe('weixin://wxpay/bizpayurl?pr=f30')

    unmount()
  }, 20000)

  it('keeps the unified intent (never rewritten to legacy) when the unified create result is unknown (#244)', async () => {
    // No HTTP answer at all: the order may already exist under this key.
    api.unifiedCreate.mockRejectedValueOnce(new Error('timeout'))
    api.create.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'LEG-SHOULD-NOT-HAPPEN',
          amountCents: 23000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          expireTime: Math.floor(Date.now() / 1000) + 600,
        },
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(23000)
    })
    expect(ok).toBe(false)
    // The intent survived on the UNIFIED channel (a retry must reuse the same
    // clientRequestId on the unified chain), and the legacy POST never fired.
    const pending = readPending()
    expect(pending).not.toBeNull()
    expect(pending?.clientRequestId).toBeTruthy()
    expect(pending?.unified).toBe(true)
    expect(api.create.mock.calls.length).toBe(0)
    expect(result.current.heldIntent).toMatchObject({
      channel: 'unified',
      reason: 'unknown-result',
    })

    // Another amount would need another key: refused, the record is untouched.
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.unifiedCreate.mock.calls.length).toBe(1)
    expect(api.create.mock.calls.length).toBe(0)
    expect(readPending()).toEqual(pending)

    // The identical request (same key / channel / amount) is idempotent and
    // is the one permitted retry.
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'U-RETRY',
        amountCents: 23000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
      },
    })
    api.unifiedAttempt.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'U-RETRY',
        attemptSeq: 1,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=retry',
        expireTime: expire,
      },
    })
    await act(async () => {
      ok = await result.current.createOrder(23000)
    })
    expect(ok).toBe(true)
    const retryReq = api.unifiedCreate.mock.calls[1][0] as {
      clientRequestId: string
    }
    expect(retryReq.clientRequestId).toBe(pending?.clientRequestId)
    expect(result.current.heldIntent).toBeNull()
    expect(result.current.order?.orderNo).toBe('U-RETRY')

    unmount()
  })

  it('fetchQrCode failures surface their protocol copy through the hook error', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'UFERR',
        amountCents: 20000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
      },
    })
    // Automatic first fetch succeeds; the MANUAL retry hits an expired order.
    api.unifiedAttempt
      .mockResolvedValueOnce({
        status: 201,
        body: {
          orderNo: 'UFERR',
          attemptSeq: 1,
          codeUrl: 'weixin://wxpay/bizpayurl?pr=uferr',
          expireTime: expire,
        },
      })
      .mockResolvedValueOnce({ status: 409, body: { code: 'ORDER_EXPIRED' } })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })
    await act(async () => {
      await result.current.createOrder(20000)
    })
    // Baseline: the successful code cleared any error.
    expect(result.current.error).toBeNull()

    let attempt: Awaited<ReturnType<typeof result.current.fetchQrCode>>
    await act(async () => {
      attempt = await result.current.fetchQrCode('UFERR')
    })
    expect(attempt?.kind).toBe('expired')
    // The manual failure writes the precise protocol copy into hook state.
    expect(result.current.error).toBe('订单已过期，请重新下单')

    unmount()
  })

  it('clears a stale fetch error when a later manual fetch succeeds (S2)', async () => {
    const expire = Math.floor(Date.now() / 1000) + 600
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'US2',
        amountCents: 20000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
      },
    })
    api.unifiedAttempt
      .mockResolvedValueOnce({ status: 503, body: { code: 'SERVICE_UNAVAILABLE' } })
      .mockResolvedValueOnce({
        status: 201,
        body: {
          orderNo: 'US2',
          attemptSeq: 1,
          codeUrl: 'weixin://wxpay/bizpayurl?pr=s2',
          expireTime: expire,
        },
      })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })
    await act(async () => {
      await result.current.createOrder(20000)
    })
    // First (automatic) fetch failed → error copy visible, no code.
    expect(result.current.error).toBe('二维码获取失败，请重试')
    expect(result.current.order?.codeUrl).toBeUndefined()

    // Manual retry succeeds → the code lands AND the stale error is gone.
    let attempt: Awaited<ReturnType<typeof result.current.fetchQrCode>>
    await act(async () => {
      attempt = await result.current.fetchQrCode('US2')
    })
    expect(attempt?.kind).toBe('code')
    expect(result.current.order?.codeUrl).toBe('weixin://wxpay/bizpayurl?pr=s2')
    expect(result.current.error).toBeNull()

    unmount()
  })
})

// ---------------------------------------------------------------------------
// #244 — mount recovery channel rules (legacy orderNo → history detail,
// key-only intents kept for verification, history polling)
// ---------------------------------------------------------------------------

describe('useWischoicerRecharge — mount recovery channel rules (#244)', () => {
  const expireIn = () => Math.floor(Date.now() / 1000) + 600

  it('reads a legacy orderNo through the NEW history detail and shows its live code', async () => {
    const expire = expireIn()
    seedPending({
      clientRequestId: 'rc-legacy-order',
      amountCents: 10000,
      uid: String(USER_A),
      orderNo: 'LEG-REC',
      expireTime: expire,
    })
    api.historyDetail.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'LEG-REC',
          amountCents: 10000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          createTime: expire - 60,
          expireTime: expire,
          codeUrl: 'weixin://wxpay/bizpayurl?pr=hist',
        },
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50))
    })

    expect(api.historyDetail.mock.calls.length).toBe(1)
    expect(api.historyDetail.mock.calls[0][0]).toBe('LEG-REC')
    // The removed legacy order GET is never called, and the unified façade is
    // not touched for a legacy-origin order.
    expect(api.unifiedGet.mock.calls.length).toBe(0)
    expect(api.create.mock.calls.length).toBe(0)
    expect(result.current.order?.orderNo).toBe('LEG-REC')
    expect(result.current.order?.codeUrl).toBe(
      'weixin://wxpay/bizpayurl?pr=hist'
    )
    expect(result.current.phase).toBe('pending_payment')
    expect(result.current.pendingVerification).toBe(false)
    unmount()
  })

  it('keeps a key-only LEGACY intent for verification without any POST (#244)', async () => {
    seedPending({
      clientRequestId: 'rc-legacy-keyonly',
      amountCents: 5000,
      uid: String(USER_A),
    })
    // Explicit compat mode: recovery must STILL not replay the legacy POST.
    api.capabilities.mockResolvedValue(CAPS_COMPAT)

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50))
    })

    expect(result.current.pendingVerification).toBe(true)
    expect(api.create.mock.calls.length).toBe(0)
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    expect(api.historyDetail.mock.calls.length).toBe(0)
    // The intent is kept verbatim (never auto-cleared, never rebuilt).
    const kept = readPending()
    expect(kept?.clientRequestId).toBe('rc-legacy-keyonly')
    expect(kept?.amountCents).toBe(5000)
    expect(kept?.uid).toBe(String(USER_A))
    unmount()
  })

  it('keeps a key-only UNIFIED intent (no repost, no downgrade) when unified is unavailable (#244)', async () => {
    seedPending({
      clientRequestId: 'rc-unified-keyonly',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
    })
    api.capabilities.mockResolvedValue(CAPS_COMPAT)

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50))
    })

    expect(result.current.pendingVerification).toBe(true)
    // Neither chain is attempted: the unknown unified result must not be
    // replayed while unified is off, and must never migrate to legacy.
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    expect(api.create.mock.calls.length).toBe(0)
    const kept = readPending()
    expect(kept?.clientRequestId).toBe('rc-unified-keyonly')
    expect(kept?.unified).toBe(true)
    unmount()
  })

  it('re-POSTs a key-only UNIFIED intent with the SAME key on the unified chain while unified is available (#244)', async () => {
    const expire = expireIn()
    seedPending({
      clientRequestId: 'rc-unified-keyonly2',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
    })
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'UREC-244',
        amountCents: 10000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
      },
    })
    api.unifiedAttempt.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'UREC-244',
        attemptSeq: 1,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=urec244',
        expireTime: expire,
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50))
    })

    expect(api.unifiedCreate.mock.calls.length).toBe(1)
    expect(api.unifiedCreate.mock.calls[0][0]).toMatchObject({
      clientRequestId: 'rc-unified-keyonly2',
      amountCents: 10000,
    })
    expect(api.create.mock.calls.length).toBe(0)
    expect(result.current.pendingVerification).toBe(false)
    expect(result.current.order?.codeUrl).toBe(
      'weixin://wxpay/bizpayurl?pr=urec244'
    )
    unmount()
  })

  it('keeps the intent when the history detail is transiently unavailable (503)', async () => {
    const expire = expireIn()
    seedPending({
      clientRequestId: 'rc-hist-503',
      amountCents: 10000,
      uid: String(USER_A),
      orderNo: 'LEG-503',
      expireTime: expire,
    })
    api.historyDetail.mockResolvedValue({
      status: 503,
      body: { success: false, code: 'UPSTREAM_UNAVAILABLE' },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50))
    })

    // Transient failure: no order applied, no pending-verification notice, and
    // the intent stays persisted for the next mount — held as unresolved, so
    // no new order can replace the one that exists.
    expect(result.current.order).toBeNull()
    expect(result.current.pendingVerification).toBe(false)
    expect(result.current.heldIntent).toEqual({
      clientRequestId: 'rc-hist-503',
      amountCents: 10000,
      channel: 'legacy',
      reason: 'unresolved-order',
      orderNo: 'LEG-503',
    })
    expect(readPending()?.orderNo).toBe('LEG-503')
    // Ordering is refused while the known order cannot be read.
    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.create.mock.calls.length).toBe(0)
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    unmount()
  })

  it.each([
    [
      'route 404 (endpoint not mounted)',
      404,
      routeMissBody('GET', '/api/wallet/recharge-history/L1'),
    ],
    ['route 404 (plain text)', 404, '404 page not found\n'],
    ['empty 404', 404, undefined],
    ['gateway 502', 502, undefined],
  ] as const)(
    'keeps a legacy intent when the history detail answers a non-answer: %s (#244)',
    async (_name, status, body) => {
      seedPending({
        clientRequestId: 'rc-hist-noanswer',
        amountCents: 10000,
        uid: String(USER_A),
        orderNo: 'LEG-NOANSWER',
      })
      api.historyDetail.mockResolvedValue({ status, body })

      const { result, unmount } = renderHook(() => useWischoicerRecharge())
      await settle(50)

      // Not the handler's envelope: the service did not answer — the order is
      // NOT gone, so the intent is kept (held) rather than dropped.
      expect(result.current.heldIntent).toMatchObject({
        orderNo: 'LEG-NOANSWER',
        reason: 'unresolved-order',
      })
      expect(readPending()?.orderNo).toBe('LEG-NOANSWER')
      unmount()
    }
  )

  it('keeps a legacy intent when the history detail times out (#244)', async () => {
    seedPending({
      clientRequestId: 'rc-hist-timeout',
      amountCents: 10000,
      uid: String(USER_A),
      orderNo: 'LEG-TIMEOUT',
    })
    api.historyDetail.mockRejectedValueOnce(new Error('timeout'))

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)

    expect(result.current.order).toBeNull()
    expect(result.current.heldIntent).toMatchObject({
      orderNo: 'LEG-TIMEOUT',
      reason: 'unresolved-order',
    })
    expect(result.current.recovering).toBe(false)
    expect(readPending()?.orderNo).toBe('LEG-TIMEOUT')
    unmount()
  })

  it("drops a stale legacy intent only on the handler's authoritative 404 envelope", async () => {
    const expire = expireIn()
    seedPending({
      clientRequestId: 'rc-hist-404',
      amountCents: 10000,
      uid: String(USER_A),
      orderNo: 'LEG-GONE',
      expireTime: expire,
    })
    // Default historyDetail mock answers 404 ORDER_NOT_FOUND.

    const { unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50))
    })

    expect(api.historyDetail.mock.calls.length).toBe(1)
    expect(readPending()).toBeNull()
    unmount()
  })

  it('polls a compat-mode legacy order through the history detail endpoint', async () => {
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    const expire = expireIn()
    api.create.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'LEG-POLL',
          amountCents: 20000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          codeUrl: 'weixin://wxpay/bizpayurl?pr=poll',
          expireTime: expire,
        },
      },
    })
    api.historyDetail.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'LEG-POLL',
          amountCents: 20000,
          currency: 'CNY',
          status: 'CREDITING',
          createTime: expire - 60,
          expireTime: expire,
        },
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })
    await act(async () => {
      await result.current.createOrder(20000)
    })

    // Cross one poll tick: the legacy-origin order must poll the NEW history
    // detail endpoint, never the removed legacy GET nor the unified façade.
    await act(async () => {
      await new Promise((r) => setTimeout(r, 3400))
    })
    expect(api.historyDetail.mock.calls.length).toBeGreaterThanOrEqual(1)
    expect(api.historyDetail.mock.calls[0][0]).toBe('LEG-POLL')
    expect(api.unifiedGet.mock.calls.length).toBe(0)
    expect(result.current.phase).toBe('crediting')

    unmount()
  }, 20000)
})

// ---------------------------------------------------------------------------
// #244 (review R2): an unknown create result keeps its original key and
// channel; a stop-order keeps its recovery entry — no blind read of a route
// that is not mounted, no dropped intent on a non-answer, no code switch or
// new order while read-only.
// ---------------------------------------------------------------------------

describe('useWischoicerRecharge — stop-order & unknown-result recovery (#244)', () => {
  const expireIn = () => Math.floor(Date.now() / 1000) + 600
  const seed = seedPending

  it('read-only stop-order (W/U/K = 1/0/0) keeps a stock legacy order readable and orders nothing', async () => {
    // The read-only history chain stays mounted in the stop-order: the stock
    // legacy order (with its still-valid code) is viewable, while both
    // ordering chains are gone.
    api.capabilities.mockResolvedValue(CAPS_BOTH_OFF)
    const expire = expireIn()
    seed({
      clientRequestId: 'rc-ro',
      amountCents: 10000,
      uid: String(USER_A),
      orderNo: 'LEG-RO',
      expireTime: expire,
    })
    api.historyDetail.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'LEG-RO',
          amountCents: 10000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          createTime: expire - 60,
          expireTime: expire,
          codeUrl: 'weixin://wxpay/bizpayurl?pr=ro',
        },
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)

    expect(result.current.available).toBe(false)
    expect(api.historyDetail.mock.calls.length).toBe(1)
    expect(result.current.order?.orderNo).toBe('LEG-RO')
    expect(result.current.order?.codeUrl).toBe('weixin://wxpay/bizpayurl?pr=ro')
    expect(result.current.heldIntent).toBeNull()

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.create.mock.calls.length).toBe(0)
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    expect(api.unifiedAttempt.mock.calls.length).toBe(0)
    unmount()
  })

  it('read-only stop-order keeps a key-only legacy intent for verification, with its request key', async () => {
    api.capabilities.mockResolvedValue(CAPS_BOTH_OFF)
    seed({
      clientRequestId: 'rc-ro-key',
      amountCents: 5000,
      uid: String(USER_A),
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)

    expect(result.current.pendingVerification).toBe(true)
    expect(result.current.heldIntent).toEqual({
      clientRequestId: 'rc-ro-key',
      amountCents: 5000,
      channel: 'legacy',
      reason: 'unknown-result',
    })
    expect(readPending()).toEqual({
      clientRequestId: 'rc-ro-key',
      amountCents: 5000,
      uid: String(USER_A),
    })
    expect(api.create.mock.calls.length).toBe(0)
    expect(api.unifiedCreate.mock.calls.length).toBe(0)
    expect(api.historyDetail.mock.calls.length).toBe(0)
    unmount()
  })

  it('U off: a known unified order is held (no blind GET, no code switch); U back: it recovers', async () => {
    api.capabilities.mockResolvedValue(CAPS_BOTH_OFF)
    const expire = expireIn()
    seed({
      clientRequestId: 'rc-uoff',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'U-OFF',
      expireTime: expire,
    })

    // The unified route is not mounted while U is off: reading it would answer
    // a route 404 that says nothing about the order. So nothing is read.
    const off = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect(api.unifiedGet.mock.calls.length).toBe(0)
    expect(api.unifiedAttempt.mock.calls.length).toBe(0)
    expect(off.result.current.order).toBeNull()
    expect(off.result.current.heldIntent).toEqual({
      clientRequestId: 'rc-uoff',
      amountCents: 10000,
      channel: 'unified',
      reason: 'unresolved-order',
      orderNo: 'U-OFF',
    })
    expect(off.result.current.pendingVerification).toBe(false)
    expect(readPending()).toMatchObject({
      clientRequestId: 'rc-uoff',
      orderNo: 'U-OFF',
      unified: true,
    })
    off.unmount()

    // The switch is restored (a later page load probes it again).
    api.capabilities.mockResolvedValue(CAPS_UNIFIED)
    api.unifiedGet.mockResolvedValue({
      status: 200,
      body: {
        orderNo: 'U-OFF',
        amountCents: 10000,
        currency: 'CNY',
        status: 'PENDING_PAY',
        expireTime: expire,
      },
    })
    api.unifiedAttempt.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'U-OFF',
        attemptSeq: 1,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=uoff',
        expireTime: expire,
      },
    })
    const back = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect(api.unifiedGet.mock.calls.length).toBe(1)
    expect(back.result.current.order?.orderNo).toBe('U-OFF')
    expect(back.result.current.heldIntent).toBeNull()
    expect(back.result.current.isUnified).toBe(true)
    back.unmount()
  })

  it('read-only stop-order forbids switching codes: the payment-attempts entry is never called while unified is off', async () => {
    // U off with legacy compat on: ordering exists on the legacy chain, but a
    // unified order's code is neither fetched nor switched.
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    seed({
      clientRequestId: 'rc-uro',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'U-RO',
      codeUrl: 'weixin://wxpay/bizpayurl?pr=kept',
      attemptSeq: 1,
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect(api.unifiedGet.mock.calls.length).toBe(0)

    let fetched: unknown = null
    await act(async () => {
      fetched = await result.current.fetchQrCode('U-RO')
    })
    expect(api.unifiedAttempt.mock.calls.length).toBe(0)
    expect(fetched).toEqual({ kind: 'error' })
    unmount()
  })

  it('read-only stop-order: an order this session HAS on screen never reaches the payment-attempts entry either (unified is off)', async () => {
    // U off with legacy compat on: a legacy order is adopted and shown — it is
    // the one state in which a current intent exists while unified is off.
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    const expire = Math.floor(Date.now() / 1000) + 600
    seedPending({
      clientRequestId: 'rc-legacy-on-screen',
      amountCents: 5000,
      uid: String(USER_A),
      orderNo: 'LEG-ON-SCREEN',
      expireTime: expire,
    })
    api.historyDetail.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'LEG-ON-SCREEN',
          amountCents: 5000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          createTime: expire - 60,
          expireTime: expire,
          codeUrl: 'weixin://wxpay/bizpayurl?pr=legacy-live',
        },
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => result.current.order?.orderNo === 'LEG-ON-SCREEN')

    // A direct call against the backstop (the card offers no such entry for
    // a legacy order): the switch entry is a write on a chain that is off.
    let fetched: unknown = null
    await act(async () => {
      fetched = await result.current.fetchQrCode('LEG-ON-SCREEN')
    })
    expect({
      fetched,
      switches: api.unifiedAttempt.mock.calls.length,
      attemptResult: result.current.attemptResult,
      liveCodeKept: result.current.order?.codeUrl,
    }).toEqual({
      fetched: { kind: 'error' },
      switches: 0,
      attemptResult: { kind: 'error' },
      liveCodeKept: 'weixin://wxpay/bizpayurl?pr=legacy-live',
    })
    unmount()
  })

  it.each([
    ['timeout', null],
    ['no response', { status: 0, body: undefined }],
    [
      '503',
      {
        status: 503,
        body: {
          code: 'SERVICE_UNAVAILABLE',
          message: '充值服务暂不可用，请稍后再试',
        },
      },
    ],
    [
      'route 404 (façade switched off after the probe)',
      {
        status: 404,
        body: routeMissBody('GET', '/api/wallet/unified-recharges/U-HELD'),
      },
    ],
  ] as const)(
    'a known unified order that cannot be read (%s) is held, never dropped',
    async (_name, answer) => {
      seed({
        clientRequestId: 'rc-unread',
        amountCents: 10000,
        uid: String(USER_A),
        unified: true,
        orderNo: 'U-UNREAD',
      })
      if (answer) {
        api.unifiedGet.mockResolvedValue(answer)
      } else {
        api.unifiedGet.mockRejectedValue(new Error('timeout'))
      }

      const { result, unmount } = renderHook(() => useWischoicerRecharge())
      await settle(50)

      expect(result.current.order).toBeNull()
      expect(result.current.heldIntent).toMatchObject({
        clientRequestId: 'rc-unread',
        channel: 'unified',
        reason: 'unresolved-order',
        orderNo: 'U-UNREAD',
      })
      expect(result.current.recovering).toBe(false)
      expect(readPending()?.orderNo).toBe('U-UNREAD')

      // Another order must not replace one that exists but cannot be read.
      let ok = true
      await act(async () => {
        ok = await result.current.createOrder(5000)
      })
      expect(ok).toBe(false)
      expect(api.unifiedCreate.mock.calls.length).toBe(0)
      expect(api.create.mock.calls.length).toBe(0)
      expect(readPending()?.orderNo).toBe('U-UNREAD')
      unmount()
    }
  )

  it('drops a unified intent only on the authoritative flat NOT_FOUND envelope', async () => {
    seed({
      clientRequestId: 'rc-gone',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'U-GONE',
    })
    api.unifiedGet.mockResolvedValue({
      status: 404,
      body: { code: 'NOT_FOUND', message: '订单不存在' },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)

    expect(api.unifiedGet.mock.calls.length).toBe(1)
    expect(result.current.heldIntent).toBeNull()
    expect(readPending()).toBeNull()
    unmount()
  })

  // #244 (review R2): a refusal of the REPEATED attempt speaks only for that
  // attempt. Auth (401), a withdrawn route (404), the rate limiter (429) and
  // the read-phase refusals (400 / 409) all sit around the server's idempotent
  // lookup, so none of them proves the lost attempt left no order. Only an
  // order answers a repeated request; the intent keeps its original key.
  it.each([
    [
      '400 INVALID_ARGUMENT',
      400,
      { code: 'INVALID_ARGUMENT', message: '订单参数有误' },
    ],
    [
      '401 UNAUTHORIZED (session expired overnight)',
      401,
      { code: 'UNAUTHORIZED', message: '未登录且未提供访问令牌' },
    ],
    [
      '404 route withdrawn (server not-found envelope)',
      404,
      routeMissBody('POST', '/api/wallet/unified-recharges'),
    ],
    ['404 route withdrawn (plain text)', 404, '404 page not found\n'],
    [
      '409 PRICE_VERSION_CHANGED',
      409,
      { code: 'PRICE_VERSION_CHANGED', message: '价格已变更，请刷新后重试' },
    ],
    [
      '429 rate limited',
      429,
      { code: 'RATE_LIMITED', message: '请求过于频繁，请稍后重试' },
    ],
    [
      '503 SERVICE_UNAVAILABLE',
      503,
      { code: 'SERVICE_UNAVAILABLE', message: '充值服务暂不可用，请稍后再试' },
    ],
  ])(
    'a mount-time identical unified re-POST answered with %s keeps the intent on its original key',
    async (_label, status, body) => {
      seed({
        clientRequestId: 'rc-refused-again',
        amountCents: 10000,
        uid: String(USER_A),
        unified: true,
      })
      api.unifiedCreate.mockResolvedValue({ status, body })

      const { result, unmount } = renderHook(() => useWischoicerRecharge())
      await settle(50)

      expect(api.unifiedCreate.mock.calls).toEqual([
        [{ clientRequestId: 'rc-refused-again', amountCents: 10000 }],
      ])
      expect(result.current.heldIntent).toEqual({
        clientRequestId: 'rc-refused-again',
        amountCents: 10000,
        channel: 'unified',
        reason: 'unknown-result',
      })
      expect(result.current.pendingVerification).toBe(true)
      expect(readPending()).toEqual({
        clientRequestId: 'rc-refused-again',
        amountCents: 10000,
        uid: String(USER_A),
        unified: true,
        retried: true,
      })
      unmount()
    }
  )

  it('after a refused identical re-POST only the same amount is re-POSTed, with the ORIGINAL key — and it adopts exactly the order that answers', async () => {
    seed({
      clientRequestId: 'rc-refused-again',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
    })
    api.unifiedCreate.mockResolvedValue({
      status: 429,
      body: { code: 'RATE_LIMITED', message: '请求过于频繁，请稍后重试' },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect(api.unifiedCreate.mock.calls.length).toBe(1)

    // Another amount: refused before any request — a new key would be a new
    // order next to the one the lost attempt may have left.
    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.unifiedCreate.mock.calls.length).toBe(1)
    expect(readPending()).toEqual({
      clientRequestId: 'rc-refused-again',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
      retried: true,
    })

    // The same amount: the identical request under the original key. A
    // refusal of THIS attempt (still rate limited) keeps the intent exactly
    // as it was — it still says nothing about the lost attempt.
    await act(async () => {
      ok = await result.current.createOrder(10000)
    })
    expect(ok).toBe(false)
    expect(api.unifiedCreate.mock.calls).toEqual([
      [{ clientRequestId: 'rc-refused-again', amountCents: 10000 }],
      [{ clientRequestId: 'rc-refused-again', amountCents: 10000 }],
    ])
    expect(result.current.heldIntent).toEqual({
      clientRequestId: 'rc-refused-again',
      amountCents: 10000,
      channel: 'unified',
      reason: 'unknown-result',
    })
    expect(readPending()).toEqual({
      clientRequestId: 'rc-refused-again',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
      retried: true,
    })

    // Same amount again, and this time the server's answer is the order of
    // the FIRST (lost) attempt — adopted as is, under the very same key.
    api.unifiedCreate.mockResolvedValue({
      status: 201,
      body: {
        orderNo: 'U-FROM-LOST-ATTEMPT',
        amountCents: 10000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        expireTime: expireIn(),
      },
    })
    await act(async () => {
      ok = await result.current.createOrder(10000)
    })
    expect(ok).toBe(true)
    expect(api.unifiedCreate.mock.calls).toEqual([
      [{ clientRequestId: 'rc-refused-again', amountCents: 10000 }],
      [{ clientRequestId: 'rc-refused-again', amountCents: 10000 }],
      [{ clientRequestId: 'rc-refused-again', amountCents: 10000 }],
    ])
    expect(result.current.heldIntent).toBeNull()
    expect(result.current.order?.orderNo).toBe('U-FROM-LOST-ATTEMPT')
    expect(readPending()).toMatchObject({
      clientRequestId: 'rc-refused-again',
      orderNo: 'U-FROM-LOST-ATTEMPT',
    })
    unmount()
  })

  it('a mount-time identical unified re-POST whose result is unknown holds the intent on the same key', async () => {
    seed({
      clientRequestId: 'rc-stale-unknown',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
    })
    api.unifiedCreate.mockRejectedValue(new Error('timeout'))

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)

    expect(api.unifiedCreate.mock.calls.length).toBe(1)
    expect(result.current.heldIntent).toEqual({
      clientRequestId: 'rc-stale-unknown',
      amountCents: 10000,
      channel: 'unified',
      reason: 'unknown-result',
    })
    expect(result.current.pendingVerification).toBe(true)
    expect(readPending()).toEqual({
      clientRequestId: 'rc-stale-unknown',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
      retried: true,
    })

    // Only the identical request may follow; another amount is refused.
    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.unifiedCreate.mock.calls.length).toBe(1)
    unmount()
  })

  it('a key-only unified intent never migrates to the legacy chain when the ordering channel switches (#244)', async () => {
    seed({
      clientRequestId: 'rc-uni-key',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
    })
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    api.create.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'LEG-SHOULD-NOT-EXIST',
          amountCents: 10000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          expireTime: expireIn(),
        },
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)

    expect(api.create.mock.calls.length).toBe(0)
    expect(result.current.heldIntent).toEqual({
      clientRequestId: 'rc-uni-key',
      amountCents: 10000,
      channel: 'unified',
      reason: 'unknown-result',
    })

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(10000)
    })
    expect(ok).toBe(false)
    expect(api.create.mock.calls.length).toBe(0)
    expect(readPending()).toEqual({
      clientRequestId: 'rc-uni-key',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
    })
    unmount()
  })

  it('refuses createOrder while mount recovery of a persisted intent is in flight', async () => {
    seed({
      clientRequestId: 'rc-inflight',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
    })
    let resolveRepost!: (value: unknown) => void
    api.unifiedCreate.mockImplementation(
      () =>
        new Promise((resolve) => {
          resolveRepost = resolve
        })
    )

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(20)
    expect(result.current.recovering).toBe(true)

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(10000)
    })
    expect(ok).toBe(false)
    // Only the recovery's own identical POST exists — never a racing second.
    expect(api.unifiedCreate.mock.calls.length).toBe(1)

    await act(async () => {
      resolveRepost({
        status: 503,
        body: {
          code: 'SERVICE_UNAVAILABLE',
          message: '充值服务暂不可用，请稍后再试',
        },
      })
      await new Promise((r) => setTimeout(r, 20))
    })
    expect(result.current.recovering).toBe(false)
    expect(result.current.heldIntent?.reason).toBe('unknown-result')
    unmount()
  })

  it('a failed re-fetch of a KNOWN order keeps it: not held, the intent keeps its orderNo', async () => {
    // The order is known (its orderNo is persisted and it is on screen), so
    // the same tier re-fetches it with the SAME key. A lost re-fetch answer
    // says nothing new about that order: it is not an unknown result.
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    const expire = expireIn()
    seed({
      clientRequestId: 'rc-known',
      amountCents: 5000,
      uid: String(USER_A),
      orderNo: 'LEG-KNOWN',
      expireTime: expire,
    })
    api.historyDetail.mockResolvedValue({
      status: 200,
      body: {
        success: true,
        data: {
          orderNo: 'LEG-KNOWN',
          amountCents: 5000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          createTime: expire - 60,
          expireTime: expire,
          codeUrl: 'weixin://wxpay/bizpayurl?pr=known',
        },
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect(result.current.order?.orderNo).toBe('LEG-KNOWN')

    api.create.mockRejectedValueOnce(new Error('network down'))
    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    const req = api.create.mock.calls[0][0] as { clientRequestId: string }
    expect(req.clientRequestId).toBe('rc-known')
    expect(api.create.mock.calls.length).toBe(1)

    expect(result.current.heldIntent).toBeNull()
    expect(result.current.pendingVerification).toBe(false)
    expect(result.current.order?.orderNo).toBe('LEG-KNOWN')
    expect(result.current.error).not.toBe(PENDING_VERIFICATION_ZH)
    expect(readPending()).toMatchObject({
      clientRequestId: 'rc-known',
      orderNo: 'LEG-KNOWN',
    })
    unmount()
  })
})

// ---------------------------------------------------------------------------
// #244 R3 (second review): the subject of an intent is the logged-in user of
// the auth store — never a localStorage cache — and an answer that arrives
// late for an earlier intent or an earlier login state is never written back.
// ---------------------------------------------------------------------------
/** #244 R3: the lib as the tests reach it without depending on what a build
 * exports — a build without the slot lock writes directly, as every writer of
 * that build did. */
const rechargeLib = (await import('../lib/wischoicer-recharge')) as unknown as {
  writePendingRecharge: (record: Record<string, unknown>) => boolean
  withPendingRechargeSlot?: <T>(uid: string, section: () => T) => Promise<T>
}

describe('useWischoicerRecharge — subject = login state, late answers (#244 R3)', () => {
  const expireIn = () => Math.floor(Date.now() / 1000) + 600
  const UNAVAILABLE = {
    status: 503,
    body: {
      code: 'SERVICE_UNAVAILABLE',
      message: '充值服务暂不可用，请稍后再试',
    },
  }
  /** A create answer (201) or a unified read (200) for `orderNo`. */
  const unifiedOrder = (
    status: number,
    orderNo: string,
    amountCents: number,
    orderStatus: string
  ) => {
    const expireTime = expireIn()
    return {
      status,
      body: {
        orderNo,
        amountCents,
        currency: 'CNY',
        status: orderStatus,
        createTime: expireTime - 600,
        expireTime,
        ...(orderStatus === 'COMPLETED' ? { paidTime: expireIn() } : {}),
      },
    }
  }
  const qrCode = (orderNo: string) => ({
    status: 201,
    body: {
      orderNo,
      attemptSeq: 1,
      codeUrl: `weixin://wxpay/bizpayurl?pr=${orderNo}`,
      expireTime: expireIn(),
    },
  })
  const postedKeys = () =>
    api.unifiedCreate.mock.calls.map(
      ([req]) => (req as { clientRequestId: string }).clientRequestId
    )

  it('logged in WITHOUT the legacy uid cache: a same-amount retry after an unknown unified result re-POSTs the ORIGINAL key only (#244 R3)', async () => {
    // The state of every session the login flow creates: a user in the auth
    // store and no `uid` in localStorage.
    expect(globalThis.localStorage.getItem(LEGACY_UID_KEY)).toBeNull()
    api.unifiedCreate.mockResolvedValue(UNAVAILABLE)

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    const originalKey = readPending()?.clientRequestId
    expect(result.current.pendingVerification).toBe(true)

    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)

    const keys = postedKeys()
    expect({
      posts: keys.length,
      distinctKeys: new Set(keys).size,
    }).toEqual({ posts: 2, distinctKeys: 1 })
    // Still the very same record: never cleared, never rebuilt, and it names
    // the logged-in user as its subject. (It also records — #244 R3 — that the
    // request under this key went out a second time.)
    expect(readPending()).toEqual({
      clientRequestId: originalKey,
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      retried: true,
    })
    expect(result.current.heldIntent?.clientRequestId).toBe(originalKey)
    unmount()
  })

  it('logged in WITHOUT the legacy uid cache: a refresh recovers the unverified intent with the ORIGINAL key only (#244 R3)', async () => {
    api.unifiedCreate.mockResolvedValue(UNAVAILABLE)

    const first = renderHook(() => useWischoicerRecharge())
    await settle()
    await act(async () => {
      await first.result.current.createOrder(5000)
    })
    const originalKey = readPending()?.clientRequestId
    first.unmount()

    // Refresh: same login state, same browser storage.
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-R3-REFRESH', 5000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockResolvedValue(qrCode('ORD-R3-REFRESH'))
    const refreshed = renderHook(() => useWischoicerRecharge())
    await settle(50)

    // Mount recovery repeats the identical request — never a new key.
    expect(postedKeys()).toEqual([originalKey, originalKey])
    expect(refreshed.result.current.order?.orderNo).toBe('ORD-R3-REFRESH')
    expect(refreshed.result.current.heldIntent).toBeNull()
    expect(readPending()).toMatchObject({
      clientRequestId: originalKey,
      orderNo: 'ORD-R3-REFRESH',
      uid: String(USER_A),
    })
    refreshed.unmount()
  })

  it('logged in WITHOUT the legacy uid cache: a refresh while the unified chain is off keeps the unverified intent held on its original key (#244 R3)', async () => {
    api.unifiedCreate.mockResolvedValue(UNAVAILABLE)

    const first = renderHook(() => useWischoicerRecharge())
    await settle()
    await act(async () => {
      await first.result.current.createOrder(5000)
    })
    const kept = readPending()
    first.unmount()

    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    const refreshed = renderHook(() => useWischoicerRecharge())
    await settle(50)

    expect(refreshed.result.current.pendingVerification).toBe(true)
    expect(refreshed.result.current.heldIntent?.clientRequestId).toBe(
      kept?.clientRequestId
    )
    let ok = true
    await act(async () => {
      ok = await refreshed.result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    // One POST ever — the lost one; nothing on either chain since.
    expect(api.unifiedCreate.mock.calls.length).toBe(1)
    expect(api.create).not.toHaveBeenCalled()
    expect(readPending()).toEqual(kept)
    refreshed.unmount()
  })

  it('a legacy uid cache naming ANOTHER user does not redefine the subject: the intent is recorded for the logged-in user and reused (#244 R3)', async () => {
    setLegacyUid('999')
    api.unifiedCreate.mockResolvedValue(UNAVAILABLE)

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    // The subject on record is the login state, not the stale cache.
    expect(readPending()?.uid).toBe(String(USER_A))

    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    const keys = postedKeys()
    expect({
      posts: keys.length,
      distinctKeys: new Set(keys).size,
    }).toEqual({ posts: 2, distinctKeys: 1 })
    unmount()
  })

  it('no ready identity: createOrder places no order and leaves every persisted intent untouched (#244 R3)', async () => {
    logout()
    seedPending({
      clientRequestId: 'rc-of-user-b',
      amountCents: 5000,
      uid: String(USER_B),
      unified: true,
    })
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-NO-IDENTITY', 5000, 'PENDING_PAY')
    )

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.unifiedCreate).not.toHaveBeenCalled()
    expect(api.create).not.toHaveBeenCalled()
    expect(result.current.error).toBe(
      zh.translation[
        'Recharge is temporarily unavailable, please try again later'
      ]
    )
    expect(readSlot(String(USER_B))?.clientRequestId).toBe('rc-of-user-b')
    expect(readLegacyPending()).toBeNull()
    unmount()
  })

  it('no ready identity: the identity gate answers first — before the price gate — and nothing is written (#244 R3)', async () => {
    // Later gates refuse too, each with its own copy. The identity gate comes
    // before all of them: without a subject none of them is even consulted.
    logout()
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    api.promotion.mockResolvedValue({
      success: false,
      message: '价格暂不可用，请稍后再试',
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => result.current.promotionUnavailable === true)

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    expect(api.unifiedCreate).not.toHaveBeenCalled()
    expect(api.create).not.toHaveBeenCalled()
    expect(result.current.error).toBe(
      zh.translation[
        'Recharge is temporarily unavailable, please try again later'
      ]
    )
    // "Nobody" owns no slot: nothing was written, nowhere.
    expect(readLegacyPending()).toBeNull()
    unmount()
  })

  it.each(['rejects', 'silently drops'])(
    'an intent that the storage %s before the POST places no order (#244 R3)',
    async (failure) => {
      // Quota / private mode: a write may throw, or succeed on the surface
      // and not land. Either way the intent could not be recovered if the
      // answer were lost, so nothing may be sent.
      const realStorage = globalThis.localStorage
      const storageDescriptor = Object.getOwnPropertyDescriptor(
        globalThis,
        'localStorage'
      )
      Object.defineProperty(globalThis, 'localStorage', {
        configurable: true,
        value: new Proxy(realStorage, {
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
      api.unifiedCreate.mockResolvedValue(
        unifiedOrder(201, 'ORD-UNSTORED', 5000, 'PENDING_PAY')
      )

      const { result, unmount } = renderHook(() => useWischoicerRecharge())
      await settle()
      try {
        let ok = true
        await act(async () => {
          ok = await result.current.createOrder(5000)
        })
        expect(ok).toBe(false)
        expect(api.unifiedCreate).not.toHaveBeenCalled()
        expect(result.current.error).toBe(
          zh.translation[
            'Recharge is temporarily unavailable, please try again later'
          ]
        )
        // Nothing was sent, so there is no unknown result to verify.
        expect(result.current.pendingVerification).toBe(false)
        expect(result.current.heldIntent).toBeNull()
      } finally {
        unmount()
        if (storageDescriptor) {
          Object.defineProperty(globalThis, 'localStorage', storageDescriptor)
        }
      }
    }
  )

  it("account switch A→B: B neither replays nor clears A's unverified intent, orders with B's own key, and A returns to the original key (#244 R3)", async () => {
    api.unifiedCreate.mockResolvedValue(UNAVAILABLE)

    const asA = renderHook(() => useWischoicerRecharge())
    await settle()
    await act(async () => {
      await asA.result.current.createOrder(5000)
    })
    const recordA = readSlot(String(USER_A))
    const keyA = recordA?.clientRequestId
    asA.unmount()

    // B signs in on the same browser.
    loginAs(USER_B)
    const asB = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect(asB.result.current.heldIntent).toBeNull()
    expect(asB.result.current.pendingVerification).toBe(false)
    // Nothing of A's is read or sent under B's session (the one create is
    // A's own lost request).
    expect({
      create: api.unifiedCreate.mock.calls.length,
      unifiedGet: api.unifiedGet.mock.calls.length,
      historyDetail: api.historyDetail.mock.calls.length,
    }).toEqual({ create: 1, unifiedGet: 0, historyDetail: 0 })

    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-OF-B', 5000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockResolvedValue(qrCode('ORD-OF-B'))
    let ok = false
    await act(async () => {
      ok = await asB.result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    const keyB = postedKeys().at(-1)
    expect(keyB).not.toBe(keyA)
    expect(readSlot(String(USER_B))).toMatchObject({
      clientRequestId: keyB,
      orderNo: 'ORD-OF-B',
      uid: String(USER_B),
    })
    // A's unverified record is exactly as A left it.
    expect(readSlot(String(USER_A))).toEqual(recordA)
    asB.unmount()

    // A signs back in: the original intent, the original key.
    api.unifiedCreate.mockResolvedValue(UNAVAILABLE)
    loginAs(USER_A)
    const backA = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect(postedKeys().slice(2)).toEqual([keyA])
    expect(backA.result.current.heldIntent?.clientRequestId).toBe(keyA)
    expect(backA.result.current.pendingVerification).toBe(true)
    // A's recovery repeated the request under the original key — on record.
    expect(readSlot(String(USER_A))).toEqual({ ...recordA, retried: true })
    backA.unmount()
  })

  it('the login state changing while a create is in flight: the late answer of the previous user is not written back (#244 R3)', async () => {
    // A's create answer is suspended…
    let answerOfA!: (value: unknown) => void
    api.unifiedCreate
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            answerOfA = resolve
          })
      )
      .mockResolvedValue(
        unifiedOrder(201, 'ORD-OF-B-LIVE', 5000, 'PENDING_PAY')
      )
    api.unifiedAttempt.mockResolvedValue(qrCode('ORD-OF-B-LIVE'))

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    const inFlight: Array<Promise<boolean>> = []
    act(() => {
      inFlight.push(result.current.createOrder(5000))
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)
    const keyA = postedKeys()[0]

    // …the session is switched to B before it arrives, and B orders.
    loginAs(USER_B)
    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    const keyB = postedKeys()[1]
    expect(keyB).not.toBe(keyA)

    // A's answer arrives now: it may not touch B's order or B's record, and
    // A's own record stays the unverified one A will find again.
    await act(async () => {
      answerOfA(unifiedOrder(201, 'ORD-OF-A-LATE', 5000, 'PENDING_PAY'))
      await inFlight[0]
    })
    expect(result.current.order?.orderNo).toBe('ORD-OF-B-LIVE')
    expect(result.current.heldIntent).toBeNull()
    expect(readSlot(String(USER_B))).toMatchObject({
      clientRequestId: keyB,
      orderNo: 'ORD-OF-B-LIVE',
    })
    expect(readSlot(String(USER_A))).toEqual({
      clientRequestId: keyA,
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
    })
    unmount()
  })

  it('a late poll answer for the PREVIOUS order never clears the newer unverified intent — its retry sends only its own original key (#244 R3)', async () => {
    api.unifiedCreate
      .mockResolvedValueOnce(
        unifiedOrder(201, 'ORD-A-POLL', 5000, 'PENDING_PAY')
      )
      .mockResolvedValue(UNAVAILABLE)
    api.unifiedAttempt.mockResolvedValue(qrCode('ORD-A-POLL'))
    // Every poll of order A stays suspended; the test releases the first one.
    const answerPolls: Array<(value: unknown) => void> = []
    api.unifiedGet.mockImplementation(
      () =>
        new Promise((resolve) => {
          answerPolls.push(resolve)
        })
    )

    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )
    await settle()
    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    expect(result.current.order?.orderNo).toBe('ORD-A-POLL')
    await waitUntil(() => answerPolls.length >= 1)

    // Another amount while A's poll is still suspended: B's answer is lost.
    await act(async () => {
      ok = await result.current.createOrder(10000)
    })
    expect(ok).toBe(false)
    const keyB = readPending()?.clientRequestId
    expect(result.current.pendingVerification).toBe(true)

    // Only now does A's poll answer: paid.
    await act(async () => {
      answerPolls[0](unifiedOrder(200, 'ORD-A-POLL', 5000, 'COMPLETED'))
      await new Promise((r) => setTimeout(r, 20))
    })
    const newerKeyKept = readPending()?.clientRequestId === keyB
    const orderAfterLateAnswer = result.current.order?.orderNo ?? null
    const heldAfterLateAnswer =
      result.current.heldIntent?.clientRequestId ?? null

    // The retry repeats B's identical request.
    await act(async () => {
      ok = await result.current.createOrder(10000)
    })
    expect(ok).toBe(false)
    const keysOfSecondAmount = api.unifiedCreate.mock.calls
      .filter(([req]) => (req as { amountCents: number }).amountCents === 10000)
      .map(([req]) => (req as { clientRequestId: string }).clientRequestId)
    expect({
      newerKeyKept,
      orderAfterLateAnswer,
      heldAfterLateAnswer,
      secondAmountPosts: keysOfSecondAmount.length,
      secondAmountDistinctKeys: new Set(keysOfSecondAmount).size,
    }).toEqual({
      newerKeyKept: true,
      orderAfterLateAnswer: null,
      heldAfterLateAnswer: keyB,
      secondAmountPosts: 2,
      secondAmountDistinctKeys: 1,
    })
    // A was really paid: the balance refresh still fires — once — while
    // nothing of A is written back.
    expect(onSuccess).toHaveBeenCalledTimes(1)
    unmount()
  }, 20000)

  it('an order dismissed while its poll is in flight is not brought back by the late answer (#244 R3)', async () => {
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-A-DISMISSED', 5000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockResolvedValue(qrCode('ORD-A-DISMISSED'))
    const answerPolls: Array<(value: unknown) => void> = []
    api.unifiedGet.mockImplementation(
      () =>
        new Promise((resolve) => {
          answerPolls.push(resolve)
        })
    )

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    await waitUntil(() => answerPolls.length >= 1)

    // The user dismisses the order while its poll is still suspended.
    await act(async () => {
      result.current.reset()
    })
    expect(result.current.order).toBeNull()
    expect(readPending()).toBeNull()

    // Only now the poll answers: still pending.
    await act(async () => {
      answerPolls[0](unifiedOrder(200, 'ORD-A-DISMISSED', 5000, 'PENDING_PAY'))
      await new Promise((r) => setTimeout(r, 20))
    })
    expect({
      order: result.current.order?.orderNo ?? null,
      persisted: readPending()?.clientRequestId ?? null,
    }).toEqual({ order: null, persisted: null })
    unmount()
  }, 20000)

  it('an order dismissed while its CREATE is in flight keeps its intent on record: a lost answer is still held on the original key (#244 R3)', async () => {
    let answerCreate!: (value: unknown) => void
    api.unifiedCreate.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          answerCreate = resolve
        })
    )
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let creating: Promise<boolean> = Promise.resolve(true)
    act(() => {
      creating = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)
    const originalKey = readPending()?.clientRequestId

    // The user dismisses the order while the request is still suspended. The
    // record is all there is: the server may already hold an order under it.
    await act(async () => {
      result.current.reset()
    })
    const recordAfterDismiss = readPending()?.clientRequestId ?? null

    // Only now the answer arrives — and it is lost.
    let ok = true
    await act(async () => {
      answerCreate(UNAVAILABLE)
      ok = await creating
      await new Promise((r) => setTimeout(r, 20))
    })
    expect({
      recordAfterDismiss,
      ok,
      held: result.current.heldIntent?.clientRequestId ?? null,
      pendingVerification: result.current.pendingVerification,
      record: readPending()?.clientRequestId ?? null,
    }).toEqual({
      recordAfterDismiss: originalKey,
      ok: false,
      held: originalKey,
      pendingVerification: true,
      record: originalKey,
    })
    // The identical retry repeats the original key and no other.
    await act(async () => {
      await result.current.createOrder(5000)
    })
    expect(postedKeys()).toEqual([originalKey, originalKey])
    unmount()
  }, 20000)

  it("a late SUCCESS of the PREVIOUS user's order refreshes nothing under the new login state, and clears no record", async () => {
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-A-PAID-LATE', 5000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockResolvedValue(qrCode('ORD-A-PAID-LATE'))
    const answerPolls: Array<(value: unknown) => void> = []
    api.unifiedGet.mockImplementation(
      () =>
        new Promise((resolve) => {
          answerPolls.push(resolve)
        })
    )

    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )
    await settle()
    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    await waitUntil(() => answerPolls.length >= 1)

    // Another user signs in before the answer arrives.
    loginAs(USER_B)
    await act(async () => {
      answerPolls[0](unifiedOrder(200, 'ORD-A-PAID-LATE', 5000, 'COMPLETED'))
      await new Promise((r) => setTimeout(r, 20))
    })

    // The paid order was the previous user's: no balance refresh for this
    // session, and the answer clears nothing — A's record is A's to settle.
    expect({
      successCallbacks: onSuccess.mock.calls.length,
      recordOfA: readSlot(String(USER_A))?.orderNo ?? null,
      recordOfB: readSlot(String(USER_B)),
    }).toEqual({
      successCallbacks: 0,
      recordOfA: 'ORD-A-PAID-LATE',
      recordOfB: null,
    })
    unmount()
  }, 20000)

  it('a late create answer for the PREVIOUS order never clears the newer unverified intent (#244 R3)', async () => {
    let answerRefetch!: (value: unknown) => void
    api.unifiedCreate
      .mockResolvedValueOnce(
        unifiedOrder(201, 'ORD-A-REFETCH', 5000, 'PENDING_PAY')
      )
      // The same-amount re-fetch of order A stays suspended.
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            answerRefetch = resolve
          })
      )
      .mockResolvedValue(UNAVAILABLE)
    api.unifiedAttempt.mockResolvedValue(qrCode('ORD-A-REFETCH'))

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    const reFetch: Array<Promise<boolean>> = []
    act(() => {
      reFetch.push(result.current.createOrder(5000))
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 2)

    await act(async () => {
      ok = await result.current.createOrder(10000)
    })
    expect(ok).toBe(false)
    const keyB = readPending()?.clientRequestId
    expect(result.current.pendingVerification).toBe(true)

    // The re-fetch of A answers only now: paid.
    let reFetchOk = true
    await act(async () => {
      answerRefetch(unifiedOrder(201, 'ORD-A-REFETCH', 5000, 'COMPLETED'))
      reFetchOk = await reFetch[0]
    })
    expect({
      newerKeyKept: readPending()?.clientRequestId === keyB,
      orderAfterLateAnswer: result.current.order?.orderNo ?? null,
      heldAfterLateAnswer: result.current.heldIntent?.clientRequestId ?? null,
    }).toEqual({
      newerKeyKept: true,
      orderAfterLateAnswer: null,
      heldAfterLateAnswer: keyB,
    })
    expect(reFetchOk).toBe(false)
    unmount()
  })

  it('a late QR-code answer for the PREVIOUS order is not written over the newer intent (#244 R3)', async () => {
    let answerCode!: (value: unknown) => void
    api.unifiedCreate
      .mockResolvedValueOnce(
        unifiedOrder(201, 'ORD-A-CODE', 5000, 'PENDING_PAY')
      )
      .mockResolvedValue(UNAVAILABLE)
    api.unifiedAttempt.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          answerCode = resolve
        })
    )

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    const firstCreate: Array<Promise<boolean>> = []
    act(() => {
      firstCreate.push(result.current.createOrder(5000))
    })
    await waitUntil(() => api.unifiedAttempt.mock.calls.length === 1)

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(10000)
    })
    expect(ok).toBe(false)
    const keyB = readPending()?.clientRequestId
    const errorOfB = result.current.error

    // A's code arrives only now.
    let firstOk = true
    await act(async () => {
      answerCode(qrCode('ORD-A-CODE'))
      firstOk = await firstCreate[0]
    })
    expect({
      order: result.current.order?.orderNo ?? null,
      attemptResult: result.current.attemptResult?.kind ?? null,
      newerKeyKept: readPending()?.clientRequestId === keyB,
      errorUnchanged: result.current.error === errorOfB,
    }).toEqual({
      order: null,
      attemptResult: null,
      newerKeyKept: true,
      errorUnchanged: true,
    })
    // The late code is not the order the session moved on with.
    expect(firstOk).toBe(false)
    unmount()
  })

  it('two tabs of one user: the late recovery of the earlier order in one tab neither replaces nor clears the newer unverified intent written in the other (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-x-resolved',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-X-TWO-TABS',
    })
    // Tab 1 mounts first; its read of the order stays suspended.
    let answerTab1!: (value: unknown) => void
    api.unifiedGet
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            answerTab1 = resolve
          })
      )
      .mockResolvedValue(
        unifiedOrder(200, 'ORD-X-TWO-TABS', 5000, 'PENDING_PAY')
      )
    api.unifiedAttempt.mockResolvedValue(qrCode('ORD-X-TWO-TABS'))
    api.unifiedCreate.mockResolvedValue(UNAVAILABLE)

    const tab1 = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => api.unifiedGet.mock.calls.length === 1)
    // Tab 2 mounts, recovers the order, and the user moves on to another
    // amount there — whose answer is lost.
    const tab2 = renderHook(() => useWischoicerRecharge())
    await waitUntil(
      () => tab2.result.current.order?.orderNo === 'ORD-X-TWO-TABS'
    )
    let ok = true
    await act(async () => {
      ok = await tab2.result.current.createOrder(10000)
    })
    expect(ok).toBe(false)
    const keyY = readPending()?.clientRequestId
    expect(tab2.result.current.pendingVerification).toBe(true)

    // Only now tab 1's read answers: the earlier order was paid.
    await act(async () => {
      answerTab1(unifiedOrder(200, 'ORD-X-TWO-TABS', 5000, 'COMPLETED'))
      await new Promise((r) => setTimeout(r, 20))
    })
    const slotAfterLateRecovery = readPending()?.clientRequestId ?? null

    // Tab 2's retry repeats its own identical request.
    await act(async () => {
      ok = await tab2.result.current.createOrder(10000)
    })
    const keysOfSecondAmount = api.unifiedCreate.mock.calls
      .filter(([req]) => (req as { amountCents: number }).amountCents === 10000)
      .map(([req]) => (req as { clientRequestId: string }).clientRequestId)
    expect({
      newerKeyKept: slotAfterLateRecovery === keyY,
      retryPosts: keysOfSecondAmount.length,
      retryDistinctKeys: new Set(keysOfSecondAmount).size,
    }).toEqual({ newerKeyKept: true, retryPosts: 2, retryDistinctKeys: 1 })
    tab1.unmount()
    tab2.unmount()
  }, 20000)

  it('two tabs of one user: the late recovery of the earlier order in one tab does not displace the newer RESOLVED intent written in the other (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-x-pointer',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-X-POINTER',
    })
    // Tab 1 mounts first; its read of the order stays suspended.
    let answerTab1!: (value: unknown) => void
    api.unifiedGet
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            answerTab1 = resolve
          })
      )
      .mockImplementation((orderNo: string) =>
        Promise.resolve(
          orderNo === 'ORD-Y-POINTER'
            ? unifiedOrder(200, 'ORD-Y-POINTER', 2000, 'PENDING_PAY')
            : unifiedOrder(200, 'ORD-X-POINTER', 5000, 'PENDING_PAY')
        )
      )
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-Y-POINTER', 2000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockImplementation((orderNo: string) =>
      Promise.resolve(qrCode(orderNo))
    )

    const tab1 = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => api.unifiedGet.mock.calls.length === 1)
    // Tab 2 mounts, recovers the order; the user dismisses it there and
    // orders another amount.
    const tab2 = renderHook(() => useWischoicerRecharge())
    await waitUntil(
      () => tab2.result.current.order?.orderNo === 'ORD-X-POINTER'
    )
    act(() => {
      tab2.result.current.reset()
    })
    let ok = false
    await act(async () => {
      ok = await tab2.result.current.createOrder(2000)
    })
    expect(ok).toBe(true)
    const newerRecord = readPending()
    expect(newerRecord).toMatchObject({
      amountCents: 2000,
      orderNo: 'ORD-Y-POINTER',
    })

    // Only now tab 1's read answers: the earlier order is still unpaid.
    await act(async () => {
      answerTab1(unifiedOrder(200, 'ORD-X-POINTER', 5000, 'PENDING_PAY'))
      await new Promise((r) => setTimeout(r, 20))
    })
    // A refresh of tab 1 reads the slot: it must find the order that was
    // placed LAST, not the one dismissed before it.
    tab1.unmount()
    const tab3 = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => tab3.result.current.recovering === false)
    await waitUntil(() => tab3.result.current.order !== null)
    expect({
      newerRecordKept: readPending()?.orderNo ?? null,
      refreshedOrder: tab3.result.current.order?.orderNo ?? null,
      createPosts: api.unifiedCreate.mock.calls.length,
    }).toEqual({
      newerRecordKept: 'ORD-Y-POINTER',
      refreshedOrder: 'ORD-Y-POINTER',
      createPosts: 1,
    })
    tab2.unmount()
    tab3.unmount()
  }, 20000)

  it('two tabs of one user: a recovery that arrives late shows the live code the other tab already fetched for this very order — the switch entry is not hit again (#244 R3)', async () => {
    // The create response of this intent was lost; two tabs are open on it.
    seedPending({
      clientRequestId: 'rc-shared-key-only',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
    })
    // Tab 1 mounts first; its capability probe stays suspended.
    let answerTab1!: (value: unknown) => void
    api.capabilities
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            answerTab1 = resolve
          })
      )
      .mockResolvedValue(CAPS_UNIFIED)
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-SHARED-KEY', 5000, 'PENDING_PAY')
    )
    // Every switch answers with a code of its own — and closes the previous
    // one, which the user may already be scanning in the other tab.
    let switches = 0
    api.unifiedAttempt.mockImplementation((orderNo: string) => {
      switches += 1
      return Promise.resolve({
        status: 201,
        body: {
          orderNo,
          attemptSeq: switches,
          codeUrl: `weixin://wxpay/bizpayurl?pr=${orderNo}-${switches}`,
          expireTime: expireIn(),
        },
      })
    })

    const tab1 = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => api.capabilities.mock.calls.length === 1)
    // Tab 2 mounts, repeats the identical request and gets its code.
    const tab2 = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => tab2.result.current.order?.codeUrl !== undefined)
    const codeOfTab2 = tab2.result.current.order?.codeUrl
    expect({
      switchesSoFar: switches,
      codeInSlot: readPending()?.codeUrl,
    }).toEqual({ switchesSoFar: 1, codeInSlot: codeOfTab2 })

    // Tab 1's probe lands only now: its recovery of the same intent is the
    // late one. The code in the slot is still the live one.
    await act(async () => {
      answerTab1(CAPS_UNIFIED)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 2)
    await waitUntil(
      () => tab1.result.current.order?.orderNo === 'ORD-SHARED-KEY'
    )
    await settle(50)
    expect({
      switches,
      sameCodeInBothTabs: tab1.result.current.order?.codeUrl === codeOfTab2,
      codeInSlot: readPending()?.codeUrl,
    }).toEqual({
      switches: 1,
      sameCodeInBothTabs: true,
      codeInSlot: codeOfTab2,
    })
    tab1.unmount()
    tab2.unmount()
  }, 20000)

  it('two earlier intents answering late in turn: the balance is refreshed once per intent — never a second time for the first (#244 R3)', async () => {
    api.unifiedCreate
      .mockResolvedValueOnce(
        unifiedOrder(201, 'ORD-CREDIT-X', 5000, 'PENDING_PAY')
      )
      .mockResolvedValueOnce(
        unifiedOrder(201, 'ORD-CREDIT-Y', 10000, 'PENDING_PAY')
      )
      .mockResolvedValue(UNAVAILABLE)
    api.unifiedAttempt.mockImplementation((orderNo: string) =>
      Promise.resolve(qrCode(orderNo))
    )
    const answerPolls: Array<{
      orderNo: string
      resolve: (value: unknown) => void
    }> = []
    api.unifiedGet.mockImplementation(
      (orderNo: string) =>
        new Promise((resolve) => {
          answerPolls.push({ orderNo, resolve })
        })
    )

    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )
    await settle()
    await act(async () => {
      await result.current.createOrder(5000)
    })
    // Two reads of the first order are in flight at once (a slow network).
    const pollsOf = (orderNo: string) =>
      answerPolls.filter((p) => p.orderNo === orderNo)
    await waitUntil(() => pollsOf('ORD-CREDIT-X').length >= 2)
    // The user moves on to another amount, whose own read then stays in
    // flight too — and on to a third, whose answer is lost.
    await act(async () => {
      await result.current.createOrder(10000)
    })
    await waitUntil(() => pollsOf('ORD-CREDIT-Y').length >= 1)
    await act(async () => {
      await result.current.createOrder(20000)
    })
    expect(result.current.pendingVerification).toBe(true)
    expect(onSuccess.mock.calls.length).toBe(0)

    // First order credited, second order credited, then the first order's
    // older read repeats the news about the first order.
    const refreshesAfter: Array<number> = []
    for (const [at, answer] of [
      [
        pollsOf('ORD-CREDIT-X')[0],
        unifiedOrder(200, 'ORD-CREDIT-X', 5000, 'COMPLETED'),
      ],
      [
        pollsOf('ORD-CREDIT-Y')[0],
        unifiedOrder(200, 'ORD-CREDIT-Y', 10000, 'COMPLETED'),
      ],
      [
        pollsOf('ORD-CREDIT-X')[1],
        unifiedOrder(200, 'ORD-CREDIT-X', 5000, 'COMPLETED'),
      ],
    ] as const) {
      await act(async () => {
        at.resolve(answer)
        await new Promise((r) => setTimeout(r, 20))
      })
      refreshesAfter.push(onSuccess.mock.calls.length)
    }
    expect(refreshesAfter).toEqual([1, 2, 2])
    // Nothing of the late answers came back on screen or into the slot.
    expect(result.current.order).toBeNull()
    expect(readPending()?.amountCents).toBe(20000)
    unmount()
  }, 20000)

  it('an out-of-order poll answer never moves an order that already reached a terminal phase back to live (#244 R3)', async () => {
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-OUT-OF-ORDER', 5000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockResolvedValue(qrCode('ORD-OUT-OF-ORDER'))
    const answerPolls: Array<(value: unknown) => void> = []
    api.unifiedGet.mockImplementation(
      () =>
        new Promise((resolve) => {
          answerPolls.push(resolve)
        })
    )

    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )
    await settle()
    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    // Two reads of the same order are in flight at once (a slow network).
    await waitUntil(() => answerPolls.length >= 2)

    // The NEWER read answers first: paid.
    await act(async () => {
      answerPolls[1](unifiedOrder(200, 'ORD-OUT-OF-ORDER', 5000, 'COMPLETED'))
      await new Promise((r) => setTimeout(r, 20))
    })
    const afterPaid = {
      phase: result.current.phase,
      persisted: readPending()?.clientRequestId ?? null,
      successCallbacks: onSuccess.mock.calls.length,
    }
    // The OLDER read answers last: it saw the order before the payment.
    await act(async () => {
      answerPolls[0](unifiedOrder(200, 'ORD-OUT-OF-ORDER', 5000, 'PENDING_PAY'))
      await new Promise((r) => setTimeout(r, 20))
    })
    expect({
      afterPaid,
      phaseAfterLateAnswer: result.current.phase,
      orderStatus: result.current.order?.status ?? null,
      successCallbacks: onSuccess.mock.calls.length,
    }).toEqual({
      afterPaid: { phase: 'success', persisted: null, successCallbacks: 1 },
      phaseAfterLateAnswer: 'success',
      orderStatus: 'COMPLETED',
      successCallbacks: 1,
    })
    unmount()
  }, 20000)

  it.each([
    ['COMPLETED', [1, 1]],
    ['FULFILLING', [0, 0]],
  ])(
    'a late paid discovery of the PREVIOUS order refreshes the balance only once it is CREDITED, and only once — order status %s (#244 R3)',
    async (orderStatus, expectedRefreshes) => {
      api.unifiedCreate
        .mockResolvedValueOnce(
          unifiedOrder(201, 'ORD-A-LATE-PAID', 5000, 'PENDING_PAY')
        )
        .mockResolvedValue(UNAVAILABLE)
      api.unifiedAttempt.mockResolvedValueOnce(qrCode('ORD-A-LATE-PAID'))
      let answerCode!: (value: unknown) => void
      api.unifiedAttempt.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            answerCode = resolve
          })
      )
      const answerPolls: Array<(value: unknown) => void> = []
      api.unifiedGet.mockImplementation(
        () =>
          new Promise((resolve) => {
            answerPolls.push(resolve)
          })
      )

      const onSuccess = mock()
      const { result, unmount } = renderHook(() =>
        useWischoicerRecharge(onSuccess)
      )
      await settle()
      let ok = false
      await act(async () => {
        ok = await result.current.createOrder(5000)
      })
      expect(ok).toBe(true)
      await waitUntil(() => answerPolls.length >= 1)
      // A manual code request for the same order is in flight as well.
      let codeAttempt: Promise<unknown> = Promise.resolve(null)
      act(() => {
        codeAttempt = result.current.fetchQrCode('ORD-A-LATE-PAID')
      })
      await waitUntil(() => api.unifiedAttempt.mock.calls.length === 2)

      // The user moves on to another amount; its answer is lost.
      await act(async () => {
        ok = await result.current.createOrder(10000)
      })
      expect(ok).toBe(false)
      const keyB = readPending()?.clientRequestId

      // Only now do both requests for A answer: paid.
      await act(async () => {
        answerCode({
          status: 200,
          body: { orderAlreadyPaid: true, status: orderStatus },
        })
        await codeAttempt
      })
      const afterFirst = onSuccess.mock.calls.length
      await act(async () => {
        answerPolls[0](unifiedOrder(200, 'ORD-A-LATE-PAID', 5000, orderStatus))
        await new Promise((r) => setTimeout(r, 20))
      })
      expect({
        refreshes: [afterFirst, onSuccess.mock.calls.length],
        orderOnScreen: result.current.order?.orderNo ?? null,
        newerKeyKept: readPending()?.clientRequestId === keyB,
      }).toEqual({
        refreshes: expectedRefreshes,
        orderOnScreen: null,
        newerKeyKept: true,
      })
      unmount()
    },
    20000
  )

  it("the login state changing while mount recovery is in flight: the late answer is not applied and neither user's record is touched (#244 R3)", async () => {
    const expireTime = expireIn()
    const recordA = {
      clientRequestId: 'rc-a-recovering',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-A-RECOVERING',
      expireTime,
    }
    seedPending(recordA)
    let answerRead!: (value: unknown) => void
    api.unifiedGet.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          answerRead = resolve
        })
    )

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => api.unifiedGet.mock.calls.length === 1)
    expect(result.current.recovering).toBe(true)

    loginAs(USER_B)
    await act(async () => {
      answerRead(unifiedOrder(200, 'ORD-A-RECOVERING', 5000, 'PENDING_PAY'))
      await new Promise((r) => setTimeout(r, 20))
    })

    expect(result.current.recovering).toBe(false)
    expect(result.current.order).toBeNull()
    expect(result.current.heldIntent).toBeNull()
    expect(readSlot(String(USER_A))).toEqual(recordA)
    expect(readSlot(String(USER_B))).toBeNull()
    unmount()
  })

  it('an unattributed record of the previous build whose result is unknown is never replayed, never cleared, and blocks every order (#244 R3)', async () => {
    // Written by the build that had no reliable subject: no `uid`, key only.
    const legacy = {
      clientRequestId: 'rc-legacy-unknown',
      amountCents: 5000,
      unified: true,
    }
    seedPending(legacy)

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)

    expect(result.current.pendingVerification).toBe(true)
    expect(result.current.heldIntent?.clientRequestId).toBe('rc-legacy-unknown')
    expect(api.unifiedCreate).not.toHaveBeenCalled()

    // Same amount and another amount alike: no POST on any chain; the UI's
    // reset does not discard the record either.
    for (const amount of [5000, 10000]) {
      let ok = true
      await act(async () => {
        ok = await result.current.createOrder(amount)
      })
      expect(ok).toBe(false)
    }
    await act(async () => {
      result.current.reset()
    })
    expect(api.unifiedCreate).not.toHaveBeenCalled()
    expect(api.create).not.toHaveBeenCalled()
    expect(readLegacyPending()).toEqual(legacy)
    unmount()
  })

  it("a held intent says when it cannot be shown to be this session's — the UI must offer no retry for it (#244 R3)", async () => {
    // A key-only record of the previous build: no subject.
    seedPending({
      clientRequestId: 'rc-no-subject-held',
      amountCents: 5000,
      unified: true,
    })
    const first = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect({
      pendingVerification: first.result.current.pendingVerification,
      held: first.result.current.heldIntent?.clientRequestId ?? null,
      unattributed: first.result.current.heldIntent?.unattributed ?? false,
    }).toEqual({
      pendingVerification: true,
      held: 'rc-no-subject-held',
      unattributed: true,
    })
    // …and the identical re-POST is refused for it every time.
    let ok = true
    await act(async () => {
      ok = await first.result.current.createOrder(5000)
    })
    expect({ ok, posts: api.unifiedCreate.mock.calls.length }).toEqual({
      ok: false,
      posts: 0,
    })
    first.unmount()

    // This user's OWN unverified intent keeps the ordinary, retryable hold.
    globalThis.localStorage.clear()
    api.unifiedCreate.mockResolvedValue(UNAVAILABLE)
    const second = renderHook(() => useWischoicerRecharge())
    await settle()
    await act(async () => {
      await second.result.current.createOrder(5000)
    })
    expect({
      pendingVerification: second.result.current.pendingVerification,
      unattributed: second.result.current.heldIntent?.unattributed ?? false,
      posts: api.unifiedCreate.mock.calls.length,
    }).toEqual({ pendingVerification: true, unattributed: false, posts: 1 })
    second.unmount()
  })

  it("an unattributed record with a known order is read — never re-POSTed — and, once the server confirms the order under this session, kept in this user's slot (#244 R3)", async () => {
    const expireTime = expireIn()
    seedPending({
      clientRequestId: 'rc-legacy-known',
      amountCents: 5000,
      unified: true,
      orderNo: 'ORD-LEGACY-KNOWN',
      expireTime,
    })
    api.unifiedGet.mockResolvedValue(
      unifiedOrder(200, 'ORD-LEGACY-KNOWN', 5000, 'PENDING_PAY')
    )

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)

    expect(result.current.order?.orderNo).toBe('ORD-LEGACY-KNOWN')
    expect(api.unifiedGet.mock.calls.map(([orderNo]) => orderNo)).toEqual([
      'ORD-LEGACY-KNOWN',
    ])
    expect(api.unifiedCreate).not.toHaveBeenCalled()
    expect(readSlot(String(USER_A))).toMatchObject({
      clientRequestId: 'rc-legacy-known',
      orderNo: 'ORD-LEGACY-KNOWN',
      uid: String(USER_A),
    })
    expect(readLegacyPending()).toBeNull()
    unmount()
  })

  it("an unattributed record with a KNOWN order that is not this session's stays where it is, holds nobody, and does not block this session's own order (#244 R3)", async () => {
    const legacy = {
      clientRequestId: 'rc-legacy-foreign',
      amountCents: 5000,
      unified: true,
      orderNo: 'ORD-LEGACY-FOREIGN',
    }
    seedPending(legacy)
    // Under this account's session the server answers "not found" for an order
    // that is not this account's — the same answer it gives for a gone order.
    api.unifiedGet.mockResolvedValue({
      status: 404,
      body: { code: 'NOT_FOUND', message: 'not found' },
    })
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-MINE', 3000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockResolvedValue(qrCode('ORD-MINE'))

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect(result.current.heldIntent).toBeNull()
    expect(result.current.order).toBeNull()

    // Ordering goes on for this account, under its own request key.
    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(3000)
    })
    const posted = api.unifiedCreate.mock.calls.map(
      ([req]) => (req as { clientRequestId: string }).clientRequestId
    )
    expect({
      ordered: ok,
      posts: posted.length,
      postedTheLegacyKey: posted.includes('rc-legacy-foreign'),
      legacyRecord: readLegacyPending()?.clientRequestId ?? null,
      ownRecord: readSlot(String(USER_A))?.orderNo ?? null,
    }).toEqual({
      ordered: true,
      posts: 1,
      postedTheLegacyKey: false,
      legacyRecord: 'rc-legacy-foreign',
      ownRecord: 'ORD-MINE',
    })
    unmount()
  })

  it.each([
    [
      'the read does not answer (503)',
      () => api.unifiedGet.mockResolvedValue({ status: 503, body: undefined }),
    ],
    [
      'its chain is switched off',
      () => api.capabilities.mockResolvedValue(CAPS_BOTH_OFF),
    ],
  ])(
    'an unattributed record with a KNOWN order holds nobody while %s: it stays where it is (#244 R3)',
    async (_case, arrange) => {
      const legacy = {
        clientRequestId: 'rc-legacy-unreadable',
        amountCents: 5000,
        unified: true,
        orderNo: 'ORD-LEGACY-UNREADABLE',
      }
      seedPending(legacy)
      arrange()

      const { result, unmount } = renderHook(() => useWischoicerRecharge())
      await settle(50)
      expect({
        held: result.current.heldIntent?.clientRequestId ?? null,
        legacyRecord: readLegacyPending()?.clientRequestId ?? null,
      }).toEqual({ held: null, legacyRecord: 'rc-legacy-unreadable' })
      unmount()
    }
  )

  it.each([
    ['mount recovery', 'mount'],
    ['the retry button', 'retry'],
  ])(
    'a refusal arriving late for the FIRST request never clears a key whose request was repeated in another tab — the retry keeps the original key (%s) (#244 R3)',
    async (_label, repeatedVia) => {
      let answerFirst!: (value: unknown) => void
      api.unifiedCreate
        .mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              answerFirst = resolve
            })
        )
        // Tab B's identical re-POST and its retry: both answers lost.
        .mockResolvedValue(UNAVAILABLE)

      const tabA = renderHook(() => useWischoicerRecharge())
      // For the retry-button variant tab B is open BEFORE the first request;
      // for the other it opens on the unverified intent.
      const tabB =
        repeatedVia === 'retry'
          ? renderHook(() => useWischoicerRecharge())
          : null
      await settle()
      let first: Promise<boolean> = Promise.resolve(true)
      act(() => {
        first = tabA.result.current.createOrder(5000)
      })
      await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)
      const originalKey = postedKeys()[0]

      // Tab B repeats the identical request — and that answer is lost too.
      const other = tabB ?? renderHook(() => useWischoicerRecharge())
      if (tabB) {
        await act(async () => {
          await tabB.result.current.createOrder(5000)
        })
      }
      await waitUntil(() => other.result.current.pendingVerification)
      expect(postedKeys()).toEqual([originalKey, originalKey])

      // Only now the FIRST request is refused (a gate before persistence) —
      // which says nothing about the request that was repeated meanwhile.
      let firstOk = true
      await act(async () => {
        answerFirst({
          status: 429,
          body: { code: 'RATE_LIMITED', message: '请求过于频繁，请稍后再试' },
        })
        firstOk = await first
      })
      const recordAfterLateRefusal = readPending()?.clientRequestId ?? null

      // Tab B retries the same amount.
      await act(async () => {
        await other.result.current.createOrder(5000)
      })
      const keys = postedKeys()
      expect({
        firstOk,
        recordAfterLateRefusal,
        heldInA: tabA.result.current.heldIntent?.clientRequestId ?? null,
        posts: keys.length,
        distinctKeys: new Set(keys).size,
        recordNow: readPending()?.clientRequestId ?? null,
      }).toEqual({
        firstOk: false,
        recordAfterLateRefusal: originalKey,
        heldInA: originalKey,
        posts: 3,
        distinctKeys: 1,
        recordNow: originalKey,
      })
      tabA.unmount()
      other.unmount()
    },
    20000
  )

  it('a token renewal of the SAME user while a create is in flight is no login switch: the answer is applied (#244 R3)', async () => {
    let answerCreate!: (value: unknown) => void
    api.unifiedCreate
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            answerCreate = resolve
          })
      )
      .mockResolvedValue({ status: 503, body: undefined })
    api.unifiedAttempt.mockImplementation((orderNo: string) =>
      Promise.resolve(qrCode(orderNo))
    )

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let creating: Promise<boolean> = Promise.resolve(false)
    act(() => {
      creating = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)
    const keyA = postedKeys()[0]

    // The session's access token is renewed for the very same user: the
    // credential string changes, the login state does not.
    const tokenBefore = useAuthStore.getState().auth.accessToken
    await act(async () => {
      renewToken(USER_A)
    })
    const tokenRenewed =
      useAuthStore.getState().auth.accessToken !== tokenBefore
    let ok = false
    await act(async () => {
      answerCreate(unifiedOrder(201, 'ORD-A-RENEWED', 5000, 'PENDING_PAY'))
      ok = await creating
      await new Promise((r) => setTimeout(r, 20))
    })
    expect({
      tokenRenewed,
      ok,
      orderOnScreen: result.current.order?.orderNo ?? null,
      record: readSlot(String(USER_A))?.orderNo ?? null,
    }).toEqual({
      tokenRenewed: true,
      ok: true,
      orderOnScreen: 'ORD-A-RENEWED',
      record: 'ORD-A-RENEWED',
    })
    expect(postedKeys()).toEqual([keyA])
    unmount()
  })

  it("a re-fetch of a record another tab wrote never puts the order on screen under that record's key — and clears nothing of it (#244 R3)", async () => {
    seedPending({
      clientRequestId: 'rc-x-shared-screen',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-X-SHARED-SCREEN',
    })
    let xStatus = 'PENDING_PAY'
    api.unifiedGet.mockImplementation((orderNo: string) =>
      Promise.resolve(
        orderNo === 'ORD-X-SHARED-SCREEN'
          ? unifiedOrder(200, 'ORD-X-SHARED-SCREEN', 5000, xStatus)
          : unifiedOrder(200, 'ORD-Y-OTHER-TAB', 2000, 'PENDING_PAY')
      )
    )
    api.unifiedAttempt.mockImplementation((orderNo: string) =>
      Promise.resolve(qrCode(orderNo))
    )
    // Tab B's new order, then tab A's failed re-fetch of it.
    api.unifiedCreate
      .mockResolvedValueOnce(
        unifiedOrder(201, 'ORD-Y-OTHER-TAB', 2000, 'PENDING_PAY')
      )
      .mockResolvedValueOnce(UNAVAILABLE)
    const onSuccess = mock()

    const tabA = renderHook(() => useWischoicerRecharge(onSuccess))
    const tabB = renderHook(() => useWischoicerRecharge(onSuccess))
    await waitUntil(
      () => tabA.result.current.order?.orderNo === 'ORD-X-SHARED-SCREEN'
    )
    await waitUntil(
      () => tabB.result.current.order?.orderNo === 'ORD-X-SHARED-SCREEN'
    )
    // Tab B orders another amount: the slot now names that order.
    let ok = false
    await act(async () => {
      ok = await tabB.result.current.createOrder(2000)
    })
    expect(ok).toBe(true)
    const recordOfY = readPending()
    expect(recordOfY).toMatchObject({
      amountCents: 2000,
      orderNo: 'ORD-Y-OTHER-TAB',
    })

    // Tab A still shows X, but clicking Y's amount re-fetches Y's record —
    // and that read does not answer.
    await act(async () => {
      ok = await tabA.result.current.createOrder(2000)
    })
    expect(ok).toBe(false)
    const afterFailedRefetch = {
      orderOnScreen: tabA.result.current.order?.orderNo ?? null,
      heldOrder: tabA.result.current.heldIntent?.orderNo ?? null,
      record: readPending()?.orderNo ?? null,
    }
    // X is paid meanwhile. Nothing in tab A may settle or clear Y's record.
    xStatus = 'COMPLETED'
    await settle(3400)
    expect({
      afterFailedRefetch,
      recordAfterXPaid: readPending()?.orderNo ?? null,
      createPosts: api.unifiedCreate.mock.calls.length,
    }).toEqual({
      afterFailedRefetch: {
        orderOnScreen: null,
        heldOrder: 'ORD-Y-OTHER-TAB',
        record: 'ORD-Y-OTHER-TAB',
      },
      recordAfterXPaid: 'ORD-Y-OTHER-TAB',
      createPosts: 2,
    })
    tabA.unmount()
    tabB.unmount()
  }, 20000)

  it.each([
    ['PENDING_PAY', 0],
    ['COMPLETED', 1],
  ])(
    'two tabs: a recovery that arrives after the other tab moved the slot to another intent is not applied — order status %s (#244 R3)',
    async (lateStatus, expectedRefreshes) => {
      seedPending({
        clientRequestId: 'rc-x-displaced',
        amountCents: 5000,
        uid: String(USER_A),
        unified: true,
        orderNo: 'ORD-X-DISPLACED',
      })
      // Tab 1 mounts first; its read of the order stays suspended.
      let answerTab1!: (value: unknown) => void
      api.unifiedGet
        .mockImplementationOnce(
          () =>
            new Promise((resolve) => {
              answerTab1 = resolve
            })
        )
        .mockImplementation((orderNo: string) =>
          Promise.resolve(
            unifiedOrder(
              200,
              orderNo,
              orderNo === 'ORD-Y-DISPLACED' ? 2000 : 5000,
              'PENDING_PAY'
            )
          )
        )
      api.unifiedCreate.mockResolvedValue(
        unifiedOrder(201, 'ORD-Y-DISPLACED', 2000, 'PENDING_PAY')
      )
      api.unifiedAttempt.mockImplementation((orderNo: string) =>
        Promise.resolve(qrCode(orderNo))
      )
      const onSuccess = mock()

      const tab1 = renderHook(() => useWischoicerRecharge(onSuccess))
      await waitUntil(() => api.unifiedGet.mock.calls.length === 1)
      // Tab 2 recovers the order; the user dismisses it there and orders
      // another amount.
      const tab2 = renderHook(() => useWischoicerRecharge(onSuccess))
      await waitUntil(
        () => tab2.result.current.order?.orderNo === 'ORD-X-DISPLACED'
      )
      act(() => {
        tab2.result.current.reset()
      })
      await act(async () => {
        await tab2.result.current.createOrder(2000)
      })
      const switchedBefore = api.unifiedAttempt.mock.calls.map(
        ([orderNo]) => orderNo
      )
      // Tab 2 fetched the code of the order it recovered, then Y's.
      expect(switchedBefore).toEqual(['ORD-X-DISPLACED', 'ORD-Y-DISPLACED'])

      // Only now tab 1's read answers.
      await act(async () => {
        answerTab1(
          unifiedOrder(200, 'ORD-X-DISPLACED', 5000, lateStatus as string)
        )
        await new Promise((r) => setTimeout(r, 20))
      })
      expect({
        orderInTab1: tab1.result.current.order?.orderNo ?? null,
        switched: api.unifiedAttempt.mock.calls.map(([orderNo]) => orderNo),
        record: readPending()?.orderNo ?? null,
        refreshes: onSuccess.mock.calls.length,
      }).toEqual({
        orderInTab1: null,
        switched: ['ORD-X-DISPLACED', 'ORD-Y-DISPLACED'],
        record: 'ORD-Y-DISPLACED',
        refreshes: expectedRefreshes,
      })
      tab1.unmount()
      tab2.unmount()
    },
    20000
  )

  it('clicking the same amount again re-fetches the known order but keeps the code that is already live — no second switch (#244 R3)', async () => {
    const liveCode = 'weixin://wxpay/bizpayurl?pr=already-live'
    seedPending({
      clientRequestId: 'rc-same-again',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-SAME-AGAIN',
      codeUrl: liveCode,
      attemptSeq: 1,
    })
    api.unifiedGet.mockResolvedValue(
      unifiedOrder(200, 'ORD-SAME-AGAIN', 5000, 'PENDING_PAY')
    )
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-SAME-AGAIN', 5000, 'PENDING_PAY')
    )
    let switches = 0
    api.unifiedAttempt.mockImplementation((orderNo: string) => {
      switches += 1
      return Promise.resolve({
        status: 201,
        body: {
          orderNo,
          attemptSeq: switches + 1,
          codeUrl: `weixin://wxpay/bizpayurl?pr=switched-${switches}`,
          expireTime: expireIn(),
        },
      })
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => result.current.order?.orderNo === 'ORD-SAME-AGAIN')
    expect({ switches, code: result.current.order?.codeUrl }).toEqual({
      switches: 0,
      code: liveCode,
    })

    await act(async () => {
      await result.current.createOrder(5000)
    })
    expect({
      switches,
      codeOnScreen: result.current.order?.codeUrl,
      codeInSlot: readPending()?.codeUrl,
      seqInSlot: readPending()?.attemptSeq,
    }).toEqual({
      switches: 0,
      codeOnScreen: liveCode,
      codeInSlot: liveCode,
      seqInSlot: 1,
    })
    unmount()
  })

  it('a switch answering late with an OLDER code never replaces the newer one on record — not on screen, not in the slot (#244 R3)', async () => {
    // Two tabs switched the same order at once on an origin without the Web
    // Locks API (switches are not serialized across tabs there): this tab was
    // issued code 2, the other tab code 3 — and the other tab's answer landed
    // first. Code 2 was closed by code 3.
    seedPending({
      clientRequestId: 'rc-seq-race',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-SEQ-RACE',
      codeUrl: 'weixin://wxpay/bizpayurl?pr=seq-1',
      attemptSeq: 1,
    })
    api.unifiedGet.mockResolvedValue(
      unifiedOrder(200, 'ORD-SEQ-RACE', 5000, 'PENDING_PAY')
    )
    let answerSwitch!: (value: unknown) => void
    api.unifiedAttempt.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          answerSwitch = resolve
        })
    )
    const codeOf = (attemptSeq: number) => ({
      status: 201,
      body: {
        orderNo: 'ORD-SEQ-RACE',
        attemptSeq,
        codeUrl: `weixin://wxpay/bizpayurl?pr=seq-${attemptSeq}`,
        expireTime: expireIn(),
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let switching!: ReturnType<typeof result.current.fetchQrCode>
    act(() => {
      switching = result.current.fetchQrCode('ORD-SEQ-RACE')
    })
    await waitUntil(() => api.unifiedAttempt.mock.calls.length === 1)

    // The other tab's newer code lands on record meanwhile; the screen
    // follows it.
    act(() => {
      rechargeLib.writePendingRecharge({
        clientRequestId: 'rc-seq-race',
        amountCents: 5000,
        uid: String(USER_A),
        unified: true,
        orderNo: 'ORD-SEQ-RACE',
        codeUrl: 'weixin://wxpay/bizpayurl?pr=seq-3',
        attemptSeq: 3,
      })
    })
    await settle(20)
    // Only now does this tab's own switch answer.
    await act(async () => {
      answerSwitch(codeOf(2))
      await switching
      await new Promise((r) => setTimeout(r, 20))
    })
    expect({
      seqInSlot: readPending()?.attemptSeq,
      codeInSlot: readPending()?.codeUrl,
      screen: result.current.order?.codeUrl,
    }).toEqual({
      seqInSlot: 3,
      codeInSlot: 'weixin://wxpay/bizpayurl?pr=seq-3',
      screen: 'weixin://wxpay/bizpayurl?pr=seq-3',
    })
    unmount()
  })

  it('a normal success and a late answer of the SAME intent refresh the balance once in total (#244 R3)', async () => {
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-CREDIT-TWICE', 5000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockImplementation((orderNo: string) =>
      Promise.resolve(qrCode(orderNo))
    )
    const answerPolls: Array<(value: unknown) => void> = []
    api.unifiedGet.mockImplementation(
      () =>
        new Promise((resolve) => {
          answerPolls.push(resolve)
        })
    )
    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )
    await settle()
    await act(async () => {
      await result.current.createOrder(5000)
    })
    // Two reads of the order are in flight at once (a slow network).
    await waitUntil(() => answerPolls.length >= 2)

    // The first answers: credited — the ordinary path refreshes once.
    await act(async () => {
      answerPolls[0](unifiedOrder(200, 'ORD-CREDIT-TWICE', 5000, 'COMPLETED'))
      await new Promise((r) => setTimeout(r, 20))
    })
    expect(result.current.phase).toBe('success')
    await act(async () => {
      result.current.reset()
    })
    // The older read answers afterwards: the same credit, reported again.
    await act(async () => {
      answerPolls[1](unifiedOrder(200, 'ORD-CREDIT-TWICE', 5000, 'COMPLETED'))
      await new Promise((r) => setTimeout(r, 20))
    })
    expect(onSuccess.mock.calls.length).toBe(1)
    unmount()
  }, 20000)

  it('a recovered order that is already terminal fetches no code — its credit still refreshes the balance', async () => {
    seedPending({
      clientRequestId: 'rc-already-done',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-ALREADY-DONE',
    })
    api.unifiedGet.mockResolvedValue(
      unifiedOrder(200, 'ORD-ALREADY-DONE', 5000, 'COMPLETED')
    )
    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )
    await waitUntil(() => result.current.phase === 'success')
    expect({
      switches: api.unifiedAttempt.mock.calls.length,
      refreshes: onSuccess.mock.calls.length,
      record: readPending(),
    }).toEqual({ switches: 0, refreshes: 1, record: null })
    unmount()
  })

  it("the login state changing while a hold is on screen: nothing of the previous user's hold stays visible (#244 R3)", async () => {
    api.unifiedCreate.mockResolvedValue(UNAVAILABLE)
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    await act(async () => {
      await result.current.createOrder(5000)
    })
    expect(result.current.pendingVerification).toBe(true)
    const recordA = readSlot(String(USER_A))

    // Another user signs in on the card that is still mounted.
    await act(async () => {
      loginAs(USER_B)
    })
    expect({
      held: result.current.heldIntent,
      pendingVerification: result.current.pendingVerification,
      recordOfA: readSlot(String(USER_A)),
      recordOfB: readSlot(String(USER_B)),
    }).toEqual({
      held: null,
      pendingVerification: false,
      recordOfA: recordA,
      recordOfB: null,
    })
    unmount()
  })

  it("A→B→A while a create is in flight: the answer of A's earlier login state is not written back (#244 R3)", async () => {
    let answerOfA!: (value: unknown) => void
    api.unifiedCreate
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            answerOfA = resolve
          })
      )
      .mockResolvedValue({ status: 503, body: undefined })
    let switches = 0
    api.unifiedAttempt.mockImplementation(() => {
      switches += 1
      return Promise.resolve(qrCode('ORD-A-OLD-SESSION'))
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let creating: Promise<boolean> = Promise.resolve(true)
    act(() => {
      creating = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)
    const keyA = postedKeys()[0]

    // A signs out, B signs in, B signs out, A signs back in — all while the
    // request of A's earlier login state is still in flight. A's return is a
    // new login state: its recovery repeats the pending intent under the
    // ORIGINAL key (the repeat answers 503 here, so the intent is then held
    // for verification) — it never mints a key over a result still unknown.
    await act(async () => {
      loginAs(USER_B)
    })
    await act(async () => {
      loginAs(USER_A)
    })
    let ok = true
    await act(async () => {
      answerOfA(unifiedOrder(201, 'ORD-A-OLD-SESSION', 5000, 'PENDING_PAY'))
      ok = await creating
      await new Promise((r) => setTimeout(r, 20))
    })
    expect({
      ok,
      postedKeys: postedKeys(),
      orderOnScreen: result.current.order?.orderNo ?? null,
      switches,
      held: result.current.heldIntent,
      recordOfA: readSlot(String(USER_A)),
      recordOfB: readSlot(String(USER_B)),
    }).toEqual({
      ok: false,
      // The identical request, twice under ONE key.
      postedKeys: [keyA, keyA],
      orderOnScreen: null,
      switches: 0,
      held: {
        clientRequestId: keyA,
        amountCents: 5000,
        channel: 'unified',
        reason: 'unknown-result',
      },
      recordOfA: {
        clientRequestId: keyA,
        amountCents: 5000,
        uid: String(USER_A),
        retried: true,
        unified: true,
      },
      recordOfB: null,
    })
    unmount()
  })

  it('reset clears only the intent this session adopted: a record it never adopted stays (#244 R3)', async () => {
    const expireTime = expireIn()
    const record = {
      clientRequestId: 'rc-never-adopted',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-NEVER-ADOPTED',
      expireTime,
    }
    seedPending(record)
    // The capability probe fails: nothing is recovered, so the hook never
    // adopts the persisted intent.
    api.capabilities.mockResolvedValue(CAPS_404)

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect(result.current.order).toBeNull()

    await act(async () => {
      result.current.reset()
    })
    expect(readSlot(String(USER_A))).toEqual(record)
    unmount()
  })

  it('the subject is ready only with a user AND an access token in the auth store — a legacy uid cache alone is never one', () => {
    logout()
    setLegacyUid('999')
    expect(hookModule.getCurrentWischoicerUserId()).toBeNull()
    // A user without a token cannot send an authenticated request.
    useAuthStore.getState().auth.setUser({
      id: USER_A,
      username: `user${USER_A}`,
      role: 1,
    })
    expect(hookModule.getCurrentWischoicerUserId()).toBeNull()

    loginAs(USER_A)
    expect(hookModule.getCurrentWischoicerUserId()).toBe(String(USER_A))
    // The cache disagrees with the login state and loses.
    expect(globalThis.localStorage.getItem(LEGACY_UID_KEY)).toBe('999')
  })

  it("a key-only LEGACY record of the previous build that names this user becomes this user's own and is held — never replayed", async () => {
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'rc-legacy-mine',
        amountCents: 5000,
        uid: String(USER_A),
      })
    )
    // Explicit compat mode: recovery must STILL not replay the legacy POST.
    api.capabilities.mockResolvedValue(CAPS_COMPAT)

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)

    expect(result.current.heldIntent).toEqual({
      clientRequestId: 'rc-legacy-mine',
      amountCents: 5000,
      channel: 'legacy',
      reason: 'unknown-result',
    })
    expect(api.create).not.toHaveBeenCalled()
    expect(api.unifiedCreate).not.toHaveBeenCalled()
    // The record now lives in this user's slot; the old copy is gone.
    expect(readSlot(String(USER_A))).toEqual({
      clientRequestId: 'rc-legacy-mine',
      amountCents: 5000,
      uid: String(USER_A),
    })
    expect(readLegacyPending()).toBeNull()
    unmount()
  })

  it('a record of the previous build that names ANOTHER user is left exactly where it is', async () => {
    const ofOther = {
      clientRequestId: 'rc-legacy-of-b',
      amountCents: 5000,
      uid: String(USER_B),
      unified: true,
    }
    globalThis.localStorage.setItem(PENDING_KEY, JSON.stringify(ofOther))

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(50)

    expect(result.current.heldIntent).toBeNull()
    expect(api.unifiedCreate).not.toHaveBeenCalled()
    expect(api.unifiedGet).not.toHaveBeenCalled()
    expect(readLegacyPending()).toEqual(ofOther)
    expect(readSlot(String(USER_A))).toBeNull()
    unmount()
  })
})

describe('useWischoicerRecharge — one lock per user, answers across tabs (#244 R3, probe regressions)', () => {
  const expireIn = () => Math.floor(Date.now() / 1000) + 600
  const UNAVAILABLE = {
    status: 503,
    body: {
      code: 'SERVICE_UNAVAILABLE',
      message: '充值服务暂不可用，请稍后再试',
    },
  }
  const REFUSED = {
    status: 429,
    body: { code: 'RATE_LIMITED', message: '请求过于频繁，请稍后重试' },
  }
  /** A create answer (201) or a unified read (200) for `orderNo`. */
  const unifiedOrder = (
    status: number,
    orderNo: string,
    amountCents: number,
    orderStatus: string
  ) => {
    const expireTime = expireIn()
    return {
      status,
      body: {
        orderNo,
        amountCents,
        currency: 'CNY',
        status: orderStatus,
        createTime: expireTime - 600,
        expireTime,
        ...(orderStatus === 'COMPLETED' ? { paidTime: expireIn() } : {}),
      },
    }
  }
  /** A code-switch answer. The server numbers every code from 1. */
  const code = (attemptSeq: number, orderNo: string) => ({
    status: 201,
    body: {
      orderNo,
      attemptSeq,
      codeUrl: `weixin://wxpay/bizpayurl?pr=${attemptSeq}`,
      expireTime: expireIn(),
    },
  })
  const postedKeys = () =>
    api.unifiedCreate.mock.calls.map(
      ([req]) => (req as { clientRequestId: string }).clientRequestId
    )
  const switchesOf = (orderNo: string) =>
    api.unifiedAttempt.mock.calls.filter(([asked]) => asked === orderNo).length

  /** A request whose answer the test holds back. */
  function deferred<T>() {
    let give!: (value: T) => void
    const promise = new Promise<T>((resolve) => {
      give = resolve
    })
    return { promise, give }
  }

  /** Run `before` right before storage operation `method` is carried out on
   * a key containing `keyIncludes` — the instant another tab's operation can
   * land between two steps of this tab's read-and-write. Armed for `times`
   * calls; whatever `before` throws is what the storage then answers. */
  function hookStorage(
    method: 'getItem' | 'setItem' | 'removeItem',
    keyIncludes: string,
    times: number,
    before: () => void
  ): () => void {
    const real = globalThis.localStorage
    const descriptor = Object.getOwnPropertyDescriptor(
      globalThis,
      'localStorage'
    )
    let armed = times
    const proxy = new Proxy(real, {
      get(target, property) {
        if (property === method) {
          return (...args: unknown[]) => {
            if (armed > 0 && String(args[0]).includes(keyIncludes)) {
              armed -= 1
              before()
            }
            return Reflect.apply(
              Reflect.get(target, method) as (...a: unknown[]) => unknown,
              target,
              args
            )
          }
        }
        const value = Reflect.get(target, property, target)
        return typeof value === 'function' ? value.bind(target) : value
      },
    })
    Object.defineProperty(globalThis, 'localStorage', {
      configurable: true,
      value: proxy,
    })
    return () => {
      if (descriptor) {
        Object.defineProperty(globalThis, 'localStorage', descriptor)
      }
    }
  }

  /** What another tab writes: through the slot lock of this build (directly
   * on a build that has none). */
  const otherTabWrites = (record: Record<string, unknown>) => {
    const locked = rechargeLib.withPendingRechargeSlot
    return locked
      ? locked(String(USER_A), () => rechargeLib.writePendingRecharge(record))
      : Promise.resolve(rechargeLib.writePendingRecharge(record))
  }

  it('a refusal clearing its key and another tab retrying under that key are serialized — no repeat is registered in the middle of the clear (#244 R3)', async () => {
    // Two tabs, an empty slot. (Mounted in this order on purpose: tab B must
    // not run a mount recovery of the key tab A is about to write.)
    const tabB = renderHook(() => useWischoicerRecharge())
    await settle()
    const tabA = renderHook(() => useWischoicerRecharge())
    await settle()

    const first = deferred<unknown>()
    api.unifiedCreate
      .mockImplementationOnce(() => first.promise)
      .mockResolvedValue(
        unifiedOrder(201, 'ORD-AFTER-THE-CLEAR', 5000, 'PENDING_PAY')
      )
    let sending!: Promise<boolean>
    act(() => {
      sending = tabA.result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)
    const refusedKey = postedKeys()[0]
    expect(readPending()).toEqual({
      clientRequestId: refusedKey,
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
    })

    // Tab B asks for the same amount at the instant tab A's refusal has
    // checked the record and is about to remove it.
    let retry: Promise<boolean> | null = null
    const unhook = hookStorage('removeItem', slotKey(String(USER_A)), 1, () => {
      retry = tabB.result.current.createOrder(5000)
    })
    let refused = true
    await act(async () => {
      first.give(REFUSED)
      refused = await sending
      await settle(30)
    })
    unhook()
    let retried = true
    await act(async () => {
      retried = await retry
      await settle(30)
    })

    // The refusal spoke for the only request that ever went out under that
    // key; what tab B asked for is a new intent with a key of its own.
    const keys = postedKeys()
    expect({
      refused,
      retried,
      postsUnderTheRefusedKey: keys.filter((key) => key === refusedKey).length,
      heldInA: tabA.result.current.heldIntent,
      heldInB: tabB.result.current.heldIntent,
      record:
        readPending()?.clientRequestId === refusedKey
          ? 'the refused key'
          : 'another key',
      orderInB: tabB.result.current.order?.orderNo ?? null,
    }).toEqual({
      refused: false,
      retried: true,
      postsUnderTheRefusedKey: 1,
      heldInA: null,
      heldInB: null,
      record: 'another key',
      orderInB: 'ORD-AFTER-THE-CLEAR',
    })
    tabA.unmount()
    tabB.unmount()
  })

  it('two tabs asking for the same amount on an empty slot are ONE intent: the second request repeats the first key and never replaces the record (#244 R3)', async () => {
    const tabA = renderHook(() => useWischoicerRecharge())
    await settle()
    const tabB = renderHook(() => useWischoicerRecharge())
    await settle()

    // Both requests stay out until the test answers them, in whatever order
    // they went out.
    const answers: Array<(value: unknown) => void> = []
    api.unifiedCreate.mockImplementation(
      () =>
        new Promise((resolve) => {
          answers.push(resolve)
        })
    )
    let sendingA!: Promise<boolean>
    let sendingB: Promise<boolean> | null = null
    // Tab B asks at the instant tab A has checked the slot and is about to
    // write its own key.
    const unhook = hookStorage('setItem', slotKey(String(USER_A)), 1, () => {
      sendingB = tabB.result.current.createOrder(5000)
    })
    act(() => {
      sendingA = tabA.result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 2)
    unhook()

    let okA = false
    let okB = false
    for (const answer of answers) {
      await act(async () => {
        answer(unifiedOrder(201, 'ORD-ONE-INTENT', 5000, 'PENDING_PAY'))
        await settle(20)
      })
    }
    await act(async () => {
      okA = await sendingA
      okB = await sendingB
    })
    const keys = postedKeys()
    expect({
      posts: keys.length,
      distinctKeys: new Set(keys).size,
      okA,
      okB,
      orderInA: tabA.result.current.order?.orderNo ?? null,
      orderInB: tabB.result.current.order?.orderNo ?? null,
      record: readPending()?.orderNo ?? null,
    }).toEqual({
      posts: 2,
      distinctKeys: 1,
      okA: true,
      okB: true,
      orderInA: 'ORD-ONE-INTENT',
      orderInB: 'ORD-ONE-INTENT',
      record: 'ORD-ONE-INTENT',
    })
    tabA.unmount()
    tabB.unmount()
  })

  it('a slot that cannot be READ is not an empty slot: no new key is minted and no order is placed over a result that is still unknown (#244 R3)', async () => {
    api.unifiedCreate.mockResolvedValueOnce(UNAVAILABLE)
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    const unknown = readPending()
    expect(unknown?.clientRequestId).toBeTruthy()

    // The next decision reads the slot and the storage throws; writing works
    // again right after.
    const unhook = hookStorage('getItem', slotKey(String(USER_A)), 2, () => {
      throw new Error(
        'SecurityError: The document is not permitted to use this storage object.'
      )
    })
    await act(async () => {
      ok = await result.current.createOrder(10000)
    })
    unhook()
    // The hold stays too: a slot that cannot be read may well still hold the
    // record it lives on — it is not "gone" (see placeOrder).
    expect({
      ok,
      posts: api.unifiedCreate.mock.calls.length,
      error: result.current.error,
      held: result.current.heldIntent?.clientRequestId ?? null,
      record: readPending(),
    }).toEqual({
      ok: false,
      posts: 1,
      error:
        zh.translation[
          'Recharge is temporarily unavailable, please try again later'
        ],
      held: unknown?.clientRequestId ?? null,
      record: unknown,
    })
    unmount()
  })

  it('a retry registered from an older read never downgrades the record another tab upgraded meanwhile — the order and its code stay on record (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-upgraded-meanwhile',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
    })
    // The repeat never answers.
    api.unifiedCreate.mockImplementation(() => new Promise(() => undefined))
    const { unmount } = renderHook(() => useWischoicerRecharge())

    const upgraded = {
      clientRequestId: 'rc-upgraded-meanwhile',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-UPGRADED',
      codeUrl: 'weixin://wxpay/bizpayurl?pr=2',
      attemptSeq: 2,
    }
    const unhook = hookStorage('setItem', slotKey(String(USER_A)), 1, () => {
      void otherTabWrites(upgraded)
    })
    await settle(60)
    unhook()
    expect({
      posts: postedKeys(),
      record: readPending(),
    }).toEqual({ posts: ['rc-upgraded-meanwhile'], record: upgraded })
    unmount()
  })

  it('a recovery answer that arrives after another tab dismissed the order does not bring its record back — and switches no code (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-dismissed-elsewhere',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-DISMISSED',
    })
    const read = deferred<unknown>()
    api.unifiedGet
      .mockImplementationOnce(() => read.promise)
      .mockResolvedValue(
        unifiedOrder(200, 'ORD-DISMISSED', 5000, 'PENDING_PAY')
      )
    api.unifiedAttempt.mockResolvedValue(code(1, 'ORD-DISMISSED'))
    const tabA = renderHook(() => useWischoicerRecharge())
    await settle()
    expect(tabA.result.current.recovering).toBe(true)

    // Tab B recovers the same order and obtains its code.
    const tabB = renderHook(() => useWischoicerRecharge())
    await settle(50)
    expect(tabB.result.current.order?.orderNo).toBe('ORD-DISMISSED')
    expect(readPending()).toMatchObject({
      clientRequestId: 'rc-dismissed-elsewhere',
      orderNo: 'ORD-DISMISSED',
    })
    await act(async () => {
      tabB.result.current.reset()
    })
    expect(readPending()).toBeNull()

    // Only now does tab A's read answer — with the order still pending.
    await act(async () => {
      read.give(unifiedOrder(200, 'ORD-DISMISSED', 5000, 'PENDING_PAY'))
      await settle(40)
    })
    expect({
      record: readPending(),
      orderInA: tabA.result.current.order?.orderNo ?? null,
      recoveringInA: tabA.result.current.recovering,
      switches: api.unifiedAttempt.mock.calls.length,
    }).toEqual({
      record: null,
      orderInA: null,
      recoveringInA: false,
      switches: 1,
    })
    tabA.unmount()
    tabB.unmount()
  })

  it('a create answer that arrives after the slot moved on to another intent is not applied: nothing stale goes on screen and no code is switched for it (#244 R3)', async () => {
    const first = deferred<unknown>()
    api.unifiedCreate
      .mockImplementationOnce(() => first.promise)
      .mockResolvedValueOnce(
        unifiedOrder(201, 'ORD-MOVED-ON-FROM', 5000, 'PENDING_PAY')
      )
      .mockResolvedValueOnce(
        unifiedOrder(201, 'ORD-MOVED-ON-TO', 10000, 'PENDING_PAY')
      )
    let seq = 0
    api.unifiedAttempt.mockImplementation((orderNo: string) =>
      Promise.resolve(code(++seq, orderNo))
    )
    const tabA = renderHook(() => useWischoicerRecharge())
    await settle()
    let sending!: Promise<boolean>
    act(() => {
      sending = tabA.result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)

    // Tab B mounts: its recovery repeats the key and gets the order.
    const tabB = renderHook(() => useWischoicerRecharge())
    await waitUntil(
      () => tabB.result.current.order?.orderNo === 'ORD-MOVED-ON-FROM'
    )
    // The user moves on in tab B: another amount, a new intent.
    let movedOn = false
    await act(async () => {
      movedOn = await tabB.result.current.createOrder(10000)
      await settle(20)
    })
    expect(movedOn).toBe(true)
    expect(readPending()?.orderNo).toBe('ORD-MOVED-ON-TO')

    // Only now does tab A's own create answer arrive.
    let okA = true
    await act(async () => {
      first.give(unifiedOrder(201, 'ORD-MOVED-ON-FROM', 5000, 'PENDING_PAY'))
      okA = await sending
      await settle(20)
    })
    expect({
      okA,
      orderInA: tabA.result.current.order?.orderNo ?? null,
      record: readPending()?.orderNo ?? null,
      switchesForTheStaleOrder: switchesOf('ORD-MOVED-ON-FROM'),
    }).toEqual({
      okA: false,
      orderInA: null,
      record: 'ORD-MOVED-ON-TO',
      switchesForTheStaleOrder: 1,
    })
    tabA.unmount()
    tabB.unmount()
  })

  it('two tabs showing one order: a code switched in one tab replaces the code on screen in the other (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-code-follow',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-CODE-FOLLOW',
      codeUrl: 'weixin://wxpay/bizpayurl?pr=1',
      attemptSeq: 1,
    })
    // The mount recovery reads the order back.
    api.unifiedGet.mockResolvedValue(
      unifiedOrder(200, 'ORD-CODE-FOLLOW', 5000, 'PENDING_PAY')
    )
    const tabA = renderHook(() => useWischoicerRecharge())
    await settle()
    const tabB = renderHook(() => useWischoicerRecharge())
    await settle()
    expect(tabA.result.current.order?.codeUrl).toBe(
      'weixin://wxpay/bizpayurl?pr=1'
    )
    expect(tabB.result.current.order?.codeUrl).toBe(
      'weixin://wxpay/bizpayurl?pr=1'
    )

    api.unifiedAttempt.mockResolvedValue(code(2, 'ORD-CODE-FOLLOW'))
    await act(async () => {
      await tabB.result.current.fetchQrCode('ORD-CODE-FOLLOW')
      await settle(30)
    })
    expect({
      a: tabA.result.current.order?.codeUrl ?? null,
      b: tabB.result.current.order?.codeUrl ?? null,
      record: readPending()?.codeUrl ?? null,
      switches: api.unifiedAttempt.mock.calls.length,
    }).toEqual({
      a: 'weixin://wxpay/bizpayurl?pr=2',
      b: 'weixin://wxpay/bizpayurl?pr=2',
      record: 'weixin://wxpay/bizpayurl?pr=2',
      switches: 1,
    })
    tabA.unmount()
    tabB.unmount()
  })

  it('two switches asked for one order at once are ONE switch: the one that waited adopts the code the other obtained (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-one-switch',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-ONE-SWITCH',
    })
    // The mount recovery reads the order back.
    api.unifiedGet.mockResolvedValue(
      unifiedOrder(200, 'ORD-ONE-SWITCH', 5000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockImplementation(
      () =>
        new Promise((resolve) =>
          setTimeout(() => resolve(code(1, 'ORD-ONE-SWITCH')), 40)
        )
    )
    // Each mount fetches the code its recovered order lacks.
    const tabA = renderHook(() => useWischoicerRecharge())
    const tabB = renderHook(() => useWischoicerRecharge())
    const firstCode = 'weixin://wxpay/bizpayurl?pr=1'
    await waitUntil(
      () =>
        tabA.result.current.order?.codeUrl === firstCode &&
        tabB.result.current.order?.codeUrl === firstCode
    )
    expect({
      switches: api.unifiedAttempt.mock.calls.length,
      a: tabA.result.current.order?.codeUrl ?? null,
      b: tabB.result.current.order?.codeUrl ?? null,
      record: readPending()?.codeUrl ?? null,
    }).toEqual({
      switches: 1,
      a: firstCode,
      b: firstCode,
      record: firstCode,
    })
    tabA.unmount()
    tabB.unmount()
  })

  it.each([
    {
      name: 'a code that carries no sequence number',
      answer: {
        status: 201,
        body: {
          orderNo: 'ORD-COMPARE',
          codeUrl: 'weixin://wxpay/bizpayurl?pr=unnumbered',
        },
      },
      onRecordAfter: 'weixin://wxpay/bizpayurl?pr=2',
    },
    {
      name: 'a code whose sequence equals the one on record',
      answer: {
        status: 201,
        body: {
          orderNo: 'ORD-COMPARE',
          attemptSeq: 2,
          codeUrl: 'weixin://wxpay/bizpayurl?pr=rival',
        },
      },
      onRecordAfter: 'weixin://wxpay/bizpayurl?pr=2',
    },
  ])(
    'a switch answer that cannot be shown to be LATER than the code on record never replaces it ($name): the code on record is the one shown (#244 R3)',
    async ({ answer, onRecordAfter }) => {
      seedPending({
        clientRequestId: 'rc-compare',
        amountCents: 5000,
        uid: String(USER_A),
        unified: true,
        orderNo: 'ORD-COMPARE',
        codeUrl: 'weixin://wxpay/bizpayurl?pr=1',
        attemptSeq: 1,
      })
      // The mount recovery reads the order back.
      api.unifiedGet.mockResolvedValue(
        unifiedOrder(200, 'ORD-COMPARE', 5000, 'PENDING_PAY')
      )
      const { result, unmount } = renderHook(() => useWischoicerRecharge())
      await settle()
      const switched = deferred<unknown>()
      api.unifiedAttempt.mockImplementationOnce(() => switched.promise)
      let switching!: ReturnType<typeof result.current.fetchQrCode>
      act(() => {
        switching = result.current.fetchQrCode('ORD-COMPARE')
      })
      await waitUntil(() => api.unifiedAttempt.mock.calls.length === 1)

      // While that switch is out, another tab of this user puts a later code
      // on record (on an origin without the Web Locks API the two tabs are
      // not serialized — the code on record simply changes underneath).
      act(() => {
        rechargeLib.writePendingRecharge({
          clientRequestId: 'rc-compare',
          amountCents: 5000,
          uid: String(USER_A),
          unified: true,
          orderNo: 'ORD-COMPARE',
          codeUrl: onRecordAfter,
          attemptSeq: 2,
        })
      })
      await settle(20)
      await act(async () => {
        switched.give(answer)
        await switching
        await settle(20)
      })
      expect({
        screen: result.current.order?.codeUrl ?? null,
        record: readPending()?.codeUrl ?? null,
        seqOnRecord: readPending()?.attemptSeq ?? null,
      }).toEqual({
        screen: onRecordAfter,
        record: onRecordAfter,
        seqOnRecord: 2,
      })
      unmount()
    }
  )

  it('a credit that a late read announces first and the ordinary path announces second refreshes the balance once (#244 R3)', async () => {
    api.unifiedCreate.mockResolvedValueOnce(
      unifiedOrder(201, 'ORD-CREDITED', 5000, 'PENDING_PAY')
    )
    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )
    await settle()
    let ok = false
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)

    // A read of the order goes out and stays out…
    const read = deferred<unknown>()
    api.unifiedAttempt.mockImplementationOnce(() => read.promise)
    const switchesBefore = api.unifiedAttempt.mock.calls.length
    let reading!: ReturnType<typeof result.current.fetchQrCode>
    act(() => {
      reading = result.current.fetchQrCode('ORD-CREDITED')
    })
    await waitUntil(
      () => api.unifiedAttempt.mock.calls.length === switchesBefore + 1
    )
    // …the same amount is asked for again, which takes the order off the
    // screen while its known order is re-fetched…
    const refetch = deferred<unknown>()
    api.unifiedCreate.mockImplementationOnce(() => refetch.promise)
    let refetching!: Promise<boolean>
    act(() => {
      refetching = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 2)
    // …and the late read is the first to learn that the order was paid.
    await act(async () => {
      read.give({
        status: 200,
        body: {
          orderAlreadyPaid: true,
          orderNo: 'ORD-CREDITED',
          status: 'COMPLETED',
        },
      })
      await reading
      await settle(20)
    })
    expect(onSuccess).toHaveBeenCalledTimes(1)
    let refetched = false
    await act(async () => {
      refetch.give(unifiedOrder(201, 'ORD-CREDITED', 5000, 'COMPLETED'))
      refetched = await refetching
      await settle(20)
    })
    expect({
      refetched,
      refreshes: onSuccess.mock.calls.length,
    }).toEqual({ refetched: true, refreshes: 1 })
    unmount()
  })

  it('each paid order refreshes the balance once — also one adopted from another tab under a reused key (#244 R3)', async () => {
    api.unifiedCreate.mockResolvedValueOnce(
      unifiedOrder(201, 'ORD-PAID-FIRST', 5000, 'COMPLETED')
    )
    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )
    await settle()
    await act(async () => {
      await result.current.createOrder(5000)
    })
    expect(onSuccess).toHaveBeenCalledTimes(1)
    await act(async () => {
      result.current.reset()
    })

    // Another tab of this user left an order of the same amount on record;
    // asking for that amount adopts it.
    seedPending({
      clientRequestId: 'rc-of-the-other-tab',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-PAID-SECOND',
    })
    api.unifiedCreate.mockResolvedValueOnce(
      unifiedOrder(201, 'ORD-PAID-SECOND', 5000, 'PENDING_PAY')
    )
    await act(async () => {
      await result.current.createOrder(5000)
    })
    expect(result.current.order?.orderNo).toBe('ORD-PAID-SECOND')

    // A read of it goes out, the order is dismissed, and the read comes
    // back paid.
    const read = deferred<unknown>()
    api.unifiedAttempt.mockImplementationOnce(() => read.promise)
    const switchesBefore = api.unifiedAttempt.mock.calls.length
    let reading!: ReturnType<typeof result.current.fetchQrCode>
    act(() => {
      reading = result.current.fetchQrCode('ORD-PAID-SECOND')
    })
    await waitUntil(
      () => api.unifiedAttempt.mock.calls.length === switchesBefore + 1
    )
    await act(async () => {
      result.current.reset()
    })
    await act(async () => {
      read.give({
        status: 200,
        body: {
          orderAlreadyPaid: true,
          orderNo: 'ORD-PAID-SECOND',
          status: 'COMPLETED',
        },
      })
      await reading
      await settle(20)
    })
    expect(onSuccess).toHaveBeenCalledTimes(2)
    unmount()
  })

  it("a login switch releases the previous user's pending recovery — the user who signed in can place an order at once (#244 R3)", async () => {
    seedPending({
      clientRequestId: 'rc-of-a-recovering',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-OF-A',
    })
    const read = deferred<unknown>()
    api.unifiedGet.mockImplementationOnce(() => read.promise)
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    expect(result.current.recovering).toBe(true)

    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-OF-B-NOW', 5000, 'PENDING_PAY')
    )
    let ok = false
    await act(async () => {
      // Asked the moment the store changed — after the hook's own handler of
      // the switch ran, before React re-rendered for it.
      loginAs(USER_B)
      ok = await result.current.createOrder(5000)
      await settle(20)
    })
    expect({
      ok,
      recovering: result.current.recovering,
      recordOfB: readSlot(String(USER_B))?.orderNo ?? null,
      recordOfA: readSlot(String(USER_A))?.orderNo ?? null,
    }).toEqual({
      ok: true,
      recovering: false,
      recordOfB: 'ORD-OF-B-NOW',
      recordOfA: 'ORD-OF-A',
    })
    unmount()
  })

  it('a login switch runs the recovery for the user who signed in: their pending-verification intent is repeated under its original key, not left silent (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-of-b-held',
      amountCents: 5000,
      uid: String(USER_B),
      unified: true,
    })
    api.unifiedCreate.mockResolvedValue(UNAVAILABLE)
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    expect(result.current.heldIntent).toBeNull()

    await act(async () => {
      loginAs(USER_B)
      await settle(80)
    })
    expect({
      posts: postedKeys(),
      held: result.current.heldIntent?.clientRequestId ?? null,
      pendingVerification: result.current.pendingVerification,
      record: readSlot(String(USER_B)),
    }).toEqual({
      posts: ['rc-of-b-held'],
      held: 'rc-of-b-held',
      pendingVerification: true,
      record: {
        clientRequestId: 'rc-of-b-held',
        amountCents: 5000,
        uid: String(USER_B),
        unified: true,
        retried: true,
      },
    })
    unmount()
  })

  it('a create the new login state starts the moment the store changes is not fenced out by that very switch (#244 R3)', async () => {
    // A listener registered before the hook ran (the app's own) reacts to the
    // login switch by starting the new user's recharge at once.
    let startCreate: (() => void) | null = null
    const stopEarly = useAuthStore.subscribe((state, previous) => {
      if (state.auth.user?.id === USER_B && previous.auth.user?.id !== USER_B) {
        startCreate?.()
      }
    })
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    startCreate = () => {
      void result.current.createOrder(5000)
    }
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-STARTED-AT-THE-SWITCH', 5000, 'PENDING_PAY')
    )
    await act(async () => {
      loginAs(USER_B)
      await settle(60)
    })
    stopEarly()
    expect({
      posts: api.unifiedCreate.mock.calls.length,
      orderOnScreen: result.current.order?.orderNo ?? null,
      record: readSlot(String(USER_B))?.orderNo ?? null,
    }).toEqual({
      posts: 1,
      orderOnScreen: 'ORD-STARTED-AT-THE-SWITCH',
      record: 'ORD-STARTED-AT-THE-SWITCH',
    })
    unmount()
  })

  it('two clicks on one amount while the request is out are ONE request — an authoritative refusal then leaves nothing pending (#244 R3)', async () => {
    api.unifiedCreate.mockResolvedValue(REFUSED)
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let first!: Promise<boolean>
    let second!: Promise<boolean>
    act(() => {
      first = result.current.createOrder(5000)
      second = result.current.createOrder(5000)
    })
    let okFirst = true
    let okSecond = true
    await act(async () => {
      okFirst = await first
      okSecond = await second
      await settle(20)
    })
    expect({
      posts: api.unifiedCreate.mock.calls.length,
      record: readPending(),
      held: result.current.heldIntent,
      pendingVerification: result.current.pendingVerification,
      okFirst,
      okSecond,
      creating: result.current.creating,
    }).toEqual({
      posts: 1,
      record: null,
      held: null,
      pendingVerification: false,
      okFirst: false,
      okSecond: false,
      creating: false,
    })
    unmount()
  })

  /** Another tab of this user holding the slot lock until `release`. */
  function slotLockHeld() {
    const held = deferred<void>()
    const holding = rechargeLib.withPendingRechargeSlot
      ? rechargeLib.withPendingRechargeSlot(String(USER_A), () => held.promise)
      : Promise.resolve()
    return {
      release: async () => {
        held.give()
        await holding
      },
    }
  }

  it('a create answer that waits for the lock while the login state changes is written nowhere: its record stays what the request left, nothing is switched (#244 R3)', async () => {
    let answerCreate!: (value: unknown) => void
    api.unifiedCreate.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          answerCreate = resolve
        })
    )
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let creating: Promise<boolean> = Promise.resolve(true)
    act(() => {
      creating = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)
    const leftBehind = readPending()
    expect(leftBehind?.clientRequestId).toBe(postedKeys()[0])

    // Another tab of this user holds the slot lock when the answer lands ...
    const lock = slotLockHeld()
    await settle()
    await act(async () => {
      answerCreate(
        unifiedOrder(201, 'ORD-AFTER-THE-SWITCH', 5000, 'PENDING_PAY')
      )
      await settle(20)
    })
    // ... and A signs out for B while the answer waits for it.
    await act(async () => {
      loginAs(USER_B)
    })
    await act(async () => {
      await lock.release()
      await settle(20)
    })
    let ok = true
    await act(async () => {
      ok = await creating
    })
    expect({
      ok,
      recordOfA: readPending(String(USER_A)),
      recordOfB: readPending(String(USER_B)),
      orderInB: result.current.order?.orderNo ?? null,
      heldInB: result.current.heldIntent,
      switches: api.unifiedAttempt.mock.calls.length,
    }).toEqual({
      ok: false,
      recordOfA: leftBehind,
      recordOfB: null,
      orderInB: null,
      heldInB: null,
      switches: 0,
    })
    unmount()
  })

  it('a recovery answer that waits for the lock while the login state changes writes nothing: the record is exactly as it was, nothing is switched (#244 R3)', async () => {
    const seed = {
      clientRequestId: 'rc-read-under-a-switch',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-READ-UNDER-A-SWITCH',
    }
    seedPending(seed)
    let answerRead!: (value: unknown) => void
    api.unifiedGet.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          answerRead = resolve
        })
    )
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => api.unifiedGet.mock.calls.length === 1)

    const lock = slotLockHeld()
    await settle()
    await act(async () => {
      answerRead(
        unifiedOrder(200, 'ORD-READ-UNDER-A-SWITCH', 5000, 'PENDING_PAY')
      )
      await settle(20)
    })
    await act(async () => {
      loginAs(USER_B)
    })
    await act(async () => {
      await lock.release()
      await settle(20)
    })
    expect({
      recordOfA: readPending(String(USER_A)),
      recordOfB: readPending(String(USER_B)),
      orderInB: result.current.order?.orderNo ?? null,
      heldInB: result.current.heldIntent,
      recoveringInB: result.current.recovering,
      switches: api.unifiedAttempt.mock.calls.length,
    }).toEqual({
      recordOfA: seed,
      recordOfB: null,
      orderInB: null,
      heldInB: null,
      recoveringInB: false,
      switches: 0,
    })
    unmount()
  })

  it('a refusal that waits for the lock while the login state changes clears nothing — not even its own key-only record (#244 R3)', async () => {
    let answerCreate!: (value: unknown) => void
    api.unifiedCreate.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          answerCreate = resolve
        })
    )
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let creating: Promise<boolean> = Promise.resolve(true)
    act(() => {
      creating = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)
    const leftBehind = readPending()

    const lock = slotLockHeld()
    await settle()
    await act(async () => {
      answerCreate(REFUSED)
      await settle(20)
    })
    await act(async () => {
      loginAs(USER_B)
    })
    await act(async () => {
      await lock.release()
      await settle(20)
    })
    let ok = true
    await act(async () => {
      ok = await creating
    })
    expect({
      ok,
      recordOfA: readPending(String(USER_A)),
      recordOfB: readPending(String(USER_B)),
      heldInB: result.current.heldIntent,
      posts: postedKeys().length,
    }).toEqual({
      ok: false,
      // Left for the user it belongs to: their next sign-in decides about it.
      recordOfA: leftBehind,
      recordOfB: null,
      heldInB: null,
      posts: 1,
    })
    unmount()
  })

  it('a not-found answer that waits for the lock while the login state changes clears nothing (#244 R3)', async () => {
    const seed = {
      clientRequestId: 'rc-gone-under-a-switch',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-GONE-UNDER-A-SWITCH',
    }
    seedPending(seed)
    let answerRead!: (value: unknown) => void
    api.unifiedGet.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          answerRead = resolve
        })
    )
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => api.unifiedGet.mock.calls.length === 1)

    const lock = slotLockHeld()
    await settle()
    await act(async () => {
      // The server's authoritative "no such order".
      answerRead({
        status: 404,
        body: { code: 'NOT_FOUND', message: '订单不存在' },
      })
      await settle(20)
    })
    await act(async () => {
      loginAs(USER_B)
    })
    await act(async () => {
      await lock.release()
      await settle(20)
    })
    expect({
      recordOfA: readPending(String(USER_A)),
      recordOfB: readPending(String(USER_B)),
      heldInB: result.current.heldIntent,
      recoveringInB: result.current.recovering,
    }).toEqual({
      recordOfA: seed,
      recordOfB: null,
      heldInB: null,
      recoveringInB: false,
    })
    unmount()
  })

  it('a code-switch answer that waits for the lock while the login state changes is written nowhere: its code goes on no record (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-switch-under-a-switch',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-SWITCH-UNDER-A-SWITCH',
    })
    api.unifiedGet.mockResolvedValue(
      unifiedOrder(200, 'ORD-SWITCH-UNDER-A-SWITCH', 5000, 'PENDING_PAY')
    )
    let answerSwitch!: (value: unknown) => void
    api.unifiedAttempt.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          answerSwitch = resolve
        })
    )
    const { unmount } = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => api.unifiedAttempt.mock.calls.length === 1)
    const onRecord = readPending()
    expect(onRecord?.orderNo).toBe('ORD-SWITCH-UNDER-A-SWITCH')

    const lock = slotLockHeld()
    await settle()
    await act(async () => {
      answerSwitch(code(1, 'ORD-SWITCH-UNDER-A-SWITCH'))
      await settle(20)
    })
    await act(async () => {
      loginAs(USER_B)
    })
    await act(async () => {
      await lock.release()
      await settle(20)
    })
    expect({
      recordOfA: readPending(String(USER_A)),
      recordOfB: readPending(String(USER_B)),
      switches: api.unifiedAttempt.mock.calls.length,
    }).toEqual({ recordOfA: onRecord, recordOfB: null, switches: 1 })
    unmount()
  })

  it('a code-switch answer never writes its code into another intent’s record — one another tab moved the slot on to meanwhile (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-switched-and-moved-on',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-SWITCHED-AND-MOVED-ON',
    })
    api.unifiedGet.mockResolvedValue(
      unifiedOrder(200, 'ORD-SWITCHED-AND-MOVED-ON', 5000, 'PENDING_PAY')
    )
    let answerSwitch!: (value: unknown) => void
    api.unifiedAttempt.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          answerSwitch = resolve
        })
    )
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => api.unifiedAttempt.mock.calls.length === 1)

    // Another tab of this user moved the slot on to its own intent — the way
    // a create does: its key-only record first, the order with the answer.
    const movedOnTo = {
      clientRequestId: 'rc-moved-on-while-switching',
      amountCents: 10000,
      uid: String(USER_A),
      unified: true,
    }
    await act(async () => {
      await otherTabWrites(movedOnTo)
      await otherTabWrites({
        ...movedOnTo,
        orderNo: 'ORD-MOVED-ON-WHILE-SWITCHING',
      })
    })
    await act(async () => {
      answerSwitch(code(1, 'ORD-SWITCHED-AND-MOVED-ON'))
      await settle(20)
    })
    expect({
      record: readPending(),
      // The answer still belongs to the order this tab has on screen.
      screen: result.current.order
        ? `${result.current.order.orderNo} ${result.current.order.codeUrl}`
        : null,
    }).toEqual({
      record: { ...movedOnTo, orderNo: 'ORD-MOVED-ON-WHILE-SWITCHING' },
      screen: 'ORD-SWITCHED-AND-MOVED-ON weixin://wxpay/bizpayurl?pr=1',
    })
    unmount()
  })

  it('after a login switch a click for the amount of the previous user’s in-flight create places THIS user’s own order — it never joins that request (#244 R3)', async () => {
    let answerOfA!: (value: unknown) => void
    const answerOfB = unifiedOrder(201, 'ORD-OF-B', 5000, 'PENDING_PAY')
    api.unifiedCreate
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            answerOfA = resolve
          })
      )
      .mockResolvedValue(answerOfB)
    api.unifiedAttempt.mockResolvedValue(code(1, 'ORD-OF-B'))
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let creatingA: Promise<boolean> = Promise.resolve(true)
    act(() => {
      creatingA = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)
    const keyA = postedKeys()[0]

    await act(async () => {
      loginAs(USER_B)
    })
    let okB = true
    await act(async () => {
      okB = await result.current.createOrder(5000)
    })
    const keys = postedKeys()
    let okA = true
    await act(async () => {
      answerOfA(unifiedOrder(201, 'ORD-OF-A-LATE', 5000, 'PENDING_PAY'))
      okA = await creatingA
      await settle(20)
    })
    const recordOfB = readPending(String(USER_B))
    expect({
      posts: keys.length,
      distinctKeys: new Set(keys).size,
      firstKey: keys[0],
      secondKeyIsBs: recordOfB?.clientRequestId === keys[1],
      okA,
      okB,
      orderOnScreen: result.current.order?.orderNo ?? null,
      recordOfA: readPending(String(USER_A)),
      recordOfB,
    }).toEqual({
      posts: 2,
      distinctKeys: 2,
      firstKey: keyA,
      secondKeyIsBs: true,
      okA: false,
      okB: true,
      orderOnScreen: 'ORD-OF-B',
      recordOfA: {
        clientRequestId: keyA,
        amountCents: 5000,
        uid: String(USER_A),
        unified: true,
      },
      recordOfB: {
        clientRequestId: keys[1],
        amountCents: 5000,
        uid: String(USER_B),
        unified: true,
        orderNo: 'ORD-OF-B',
        codeUrl: 'weixin://wxpay/bizpayurl?pr=1',
        attemptSeq: 1,
        expireTime: answerOfB.body.expireTime,
      },
    })
    unmount()
  })

  /** An order on screen with its code, and a refresh of that code that stays
   * out until the test answers it. Returns what answers the switch. */
  async function showingCodeWithSwitchOut(orderNo: string) {
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, orderNo, 5000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockResolvedValue(code(1, orderNo))
    const hook = renderHook(() => useWischoicerRecharge())
    await settle()
    let ok = true
    await act(async () => {
      ok = await hook.result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    expect(hook.result.current.order?.codeUrl).toBe(
      'weixin://wxpay/bizpayurl?pr=1'
    )
    let answerSwitch!: (value: unknown) => void
    api.unifiedAttempt.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          answerSwitch = resolve
        })
    )
    let switching!: Promise<unknown>
    act(() => {
      switching = hook.result.current.fetchQrCode(orderNo)
    })
    await waitUntil(() => api.unifiedAttempt.mock.calls.length === 2)
    expect(hook.result.current.fetchingCode).toBe(true)
    return {
      hook,
      settleStale: async () => {
        await act(async () => {
          answerSwitch(code(2, orderNo))
          await switching
        })
      },
    }
  }

  it('a code switch still out when its order is dismissed is no busy state of what comes next: the next order shows its own code at once, and the stale switch settling changes nothing (#244 R3)', async () => {
    const { hook, settleStale } = await showingCodeWithSwitchOut(
      'ORD-DISMISSED-MID-SWITCH'
    )
    const { result, unmount } = hook

    await act(async () => {
      result.current.reset()
    })
    const whenDismissed = result.current.fetchingCode
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-NEXT-AFTER-DISMISS', 10000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockResolvedValue(code(1, 'ORD-NEXT-AFTER-DISMISS'))
    let okNext = true
    await act(async () => {
      okNext = await result.current.createOrder(10000)
    })
    const nextShown = {
      okNext,
      fetching: result.current.fetchingCode,
      orderOnScreen: result.current.order?.orderNo ?? null,
      codeOnScreen: result.current.order?.codeUrl ?? null,
    }
    await settleStale()
    expect({
      whenDismissed,
      nextShown,
      afterTheStaleSwitch: {
        fetching: result.current.fetchingCode,
        orderOnScreen: result.current.order?.orderNo ?? null,
        codeOnScreen: result.current.order?.codeUrl ?? null,
      },
      record: readPending()?.orderNo ?? null,
      switches: api.unifiedAttempt.mock.calls.length,
    }).toEqual({
      whenDismissed: false,
      nextShown: {
        okNext: true,
        fetching: false,
        orderOnScreen: 'ORD-NEXT-AFTER-DISMISS',
        codeOnScreen: 'weixin://wxpay/bizpayurl?pr=1',
      },
      afterTheStaleSwitch: {
        fetching: false,
        orderOnScreen: 'ORD-NEXT-AFTER-DISMISS',
        codeOnScreen: 'weixin://wxpay/bizpayurl?pr=1',
      },
      record: 'ORD-NEXT-AFTER-DISMISS',
      switches: 3,
    })
    unmount()
  })

  it('the login state changing while a code switch is out leaves no busy state to the user who signs in: their order shows its own code at once (#244 R3)', async () => {
    const { hook, settleStale } = await showingCodeWithSwitchOut(
      'ORD-CODE-OF-A-MID-SWITCH'
    )
    const { result, unmount } = hook

    await act(async () => {
      loginAs(USER_B)
    })
    const whenBSignedIn = result.current.fetchingCode
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-CODE-OF-B', 5000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockResolvedValue(code(1, 'ORD-CODE-OF-B'))
    let okB = true
    await act(async () => {
      okB = await result.current.createOrder(5000)
    })
    const bShown = {
      okB,
      fetching: result.current.fetchingCode,
      orderOnScreen: result.current.order?.orderNo ?? null,
      codeOnScreen: result.current.order?.codeUrl ?? null,
    }
    await settleStale()
    expect({
      whenBSignedIn,
      bShown,
      afterTheStaleSwitch: {
        fetching: result.current.fetchingCode,
        orderOnScreen: result.current.order?.orderNo ?? null,
        codeOnScreen: result.current.order?.codeUrl ?? null,
      },
      codeOfAOnRecord: readPending(String(USER_A))?.codeUrl ?? null,
      codeOfBOnRecord: readPending(String(USER_B))?.codeUrl ?? null,
    }).toEqual({
      whenBSignedIn: false,
      bShown: {
        okB: true,
        fetching: false,
        orderOnScreen: 'ORD-CODE-OF-B',
        codeOnScreen: 'weixin://wxpay/bizpayurl?pr=1',
      },
      afterTheStaleSwitch: {
        fetching: false,
        orderOnScreen: 'ORD-CODE-OF-B',
        codeOnScreen: 'weixin://wxpay/bizpayurl?pr=1',
      },
      // The switch of A's order that answered late went on no record.
      codeOfAOnRecord: 'weixin://wxpay/bizpayurl?pr=1',
      codeOfBOnRecord: 'weixin://wxpay/bizpayurl?pr=1',
    })
    unmount()
  })

  it('a create answer that lands after another tab already resolved and dismissed this very intent revives nothing: no record, nothing on screen, no code switch (#244 R3)', async () => {
    const orderNo = 'ORD-DISMISSED-IN-B'
    const first = deferred<unknown>()
    api.unifiedCreate
      .mockImplementationOnce(() => first.promise)
      .mockResolvedValueOnce(unifiedOrder(201, orderNo, 5000, 'PENDING_PAY'))
    let seq = 0
    api.unifiedAttempt.mockImplementation(() =>
      Promise.resolve(code(++seq, orderNo))
    )
    const tabA = renderHook(() => useWischoicerRecharge())
    await settle()
    let sending!: Promise<boolean>
    act(() => {
      sending = tabA.result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)

    // Tab B mounts, recovers the same intent under the same key and gets the
    // order; the user dismisses it there — its record goes.
    const tabB = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => tabB.result.current.order?.orderNo === orderNo)
    await act(async () => {
      tabB.result.current.reset()
    })
    expect(readPending()).toBeNull()
    const switchesBefore = switchesOf(orderNo)

    let okA = true
    await act(async () => {
      first.give(unifiedOrder(201, orderNo, 5000, 'PENDING_PAY'))
      okA = await sending
      await settle(40)
    })
    expect({
      okA,
      record: readPending(),
      orderInA: tabA.result.current.order?.orderNo ?? null,
      extraSwitches: switchesOf(orderNo) - switchesBefore,
      posts: postedKeys().length,
      distinctKeys: new Set(postedKeys()).size,
    }).toEqual({
      okA: false,
      record: null,
      orderInA: null,
      extraSwitches: 0,
      posts: 2,
      distinctKeys: 1,
    })
    tabA.unmount()
    tabB.unmount()
  })

  it('an order dismissed while its KNOWN order is being re-fetched stays dismissed: the late answer revives neither its record nor the order (#244 R3)', async () => {
    const orderNo = 'ORD-REFETCH-DISMISSED'
    seedPending({
      clientRequestId: 'rc-refetch-dismissed',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo,
    })
    api.unifiedGet.mockResolvedValue(
      unifiedOrder(200, orderNo, 5000, 'PENDING_PAY')
    )
    let seq = 0
    api.unifiedAttempt.mockImplementation(() =>
      Promise.resolve(code(++seq, orderNo))
    )
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await waitUntil(
      () =>
        result.current.order?.orderNo === orderNo &&
        result.current.recovering === false
    )
    const refetch = deferred<unknown>()
    api.unifiedCreate.mockImplementationOnce(() => refetch.promise)
    let sending!: Promise<boolean>
    act(() => {
      sending = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)

    await act(async () => {
      result.current.reset()
    })
    expect(readPending()).toBeNull()
    const switchesBefore = switchesOf(orderNo)

    let ok = true
    await act(async () => {
      refetch.give(unifiedOrder(201, orderNo, 5000, 'PENDING_PAY'))
      ok = await sending
      await settle(40)
    })
    expect({
      ok,
      record: readPending(),
      orderOnScreen: result.current.order?.orderNo ?? null,
      extraSwitches: switchesOf(orderNo) - switchesBefore,
    }).toEqual({
      ok: false,
      record: null,
      orderOnScreen: null,
      extraSwitches: 0,
    })
    unmount()
  })

  it('an ask that returns early while a create is in flight does not take that create’s busy flag from it: the flag goes when the order lands (#244 R3)', async () => {
    const orderNo = 'ORD-BUSY-FLAG'
    const first = deferred<unknown>()
    api.unifiedCreate
      .mockImplementationOnce(() => first.promise)
      .mockResolvedValue(REFUSED)
    api.unifiedAttempt.mockResolvedValue(code(1, orderNo))
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let sending!: Promise<boolean>
    act(() => {
      sending = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1)
    expect(result.current.creating).toBe(true)

    // Another amount while the first request is out: refused at once.
    let refused = true
    await act(async () => {
      refused = await result.current.createOrder(10000)
    })
    const busyWhileOut = result.current.creating
    let ok = true
    await act(async () => {
      first.give(unifiedOrder(201, orderNo, 5000, 'PENDING_PAY'))
      ok = await sending
      await settle(40)
    })
    expect({
      refused,
      busyWhileOut,
      ok,
      orderOnScreen: result.current.order?.orderNo ?? null,
      posts: postedKeys().length,
      creating: result.current.creating,
    }).toEqual({
      refused: false,
      busyWhileOut: true,
      ok: true,
      orderOnScreen: orderNo,
      posts: 1,
      creating: false,
    })
    unmount()
  })

  it('a caller passing a new success callback on every render does not restart the recovery each time: one read, then ordering works (#244 R3)', async () => {
    const orderNo = 'ORD-INLINE-CALLBACK'
    seedPending({
      clientRequestId: 'rc-inline-callback',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo,
    })
    // The first few reads answer, so the order does come up should the
    // recovery start over and over; any read beyond them never hears back.
    let reads = 0
    api.unifiedGet.mockImplementation(() => {
      reads += 1
      return reads <= 3
        ? Promise.resolve(unifiedOrder(200, orderNo, 5000, 'PENDING_PAY'))
        : new Promise(() => undefined)
    })
    api.unifiedAttempt.mockResolvedValue(code(1, orderNo))
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, 'ORD-INLINE-CALLBACK-NEW', 10000, 'PENDING_PAY')
    )
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(() => undefined)
    )
    await waitUntil(() => result.current.order?.orderNo === orderNo, 4000)
    await settle(60)
    const readsOfOneOrder = api.unifiedGet.mock.calls.length
    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(10000)
      await settle(20)
    })
    expect({
      readsOfOneOrder,
      recovering: result.current.recovering,
      ok,
      posts: postedKeys().length,
    }).toEqual({ readsOfOneOrder: 1, recovering: false, ok: true, posts: 1 })
    unmount()
  })

  it('a code-switch answer that lands after the order was found paid puts no code on the closed order — on screen or on record (#244 R3)', async () => {
    const orderNo = 'ORD-SWITCH-TERMINAL'
    seedPending({
      clientRequestId: 'rc-switch-terminal',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo,
      codeUrl: 'weixin://wxpay/bizpayurl?pr=1',
      attemptSeq: 1,
    })
    const pollAnswer = deferred<unknown>()
    api.unifiedGet
      .mockImplementationOnce(() =>
        Promise.resolve(unifiedOrder(200, orderNo, 5000, 'PENDING_PAY'))
      )
      .mockImplementationOnce(() => pollAnswer.promise)
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await waitUntil(
      () =>
        result.current.order?.orderNo === orderNo &&
        result.current.recovering === false
    )
    const switched = deferred<unknown>()
    api.unifiedAttempt.mockImplementationOnce(() => switched.promise)
    let switching!: Promise<unknown>
    act(() => {
      switching = result.current.fetchQrCode(orderNo)
    })
    await waitUntil(() => api.unifiedAttempt.mock.calls.length === 1)
    // The first poll tick goes out while the switch still is; it finds the
    // order paid.
    await waitUntil(() => api.unifiedGet.mock.calls.length >= 2, 4500)
    await act(async () => {
      pollAnswer.give(unifiedOrder(200, orderNo, 5000, 'COMPLETED'))
      await settle(30)
    })
    const paid = {
      phase: result.current.phase,
      code: result.current.order?.codeUrl ?? null,
      record: readPending(),
    }
    await act(async () => {
      switched.give(code(2, orderNo))
      await switching
      await settle(30)
    })
    expect({
      paid,
      after: {
        phase: result.current.phase,
        code: result.current.order?.codeUrl ?? null,
        record: readPending(),
        attempt: result.current.attemptResult?.kind ?? null,
      },
    }).toEqual({
      paid: { phase: 'success', code: null, record: null },
      after: {
        phase: 'success',
        code: null,
        record: null,
        attempt: null,
      },
    })
    unmount()
  })

  it('a refusal whose record the storage will not let go is not reported as cleared: the intent is held for what it still is — unresolved (#244 R3)', async () => {
    api.unifiedCreate.mockResolvedValue(REFUSED)
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    const unhook = hookStorage('removeItem', slotKey(String(USER_A)), 1, () => {
      throw new Error('SecurityError: The operation is insecure.')
    })
    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    unhook()
    const leftBehind = readPending()
    expect({
      ok,
      keyOnRecord: leftBehind?.clientRequestId === postedKeys()[0],
      retried: leftBehind?.retried ?? false,
      held: result.current.heldIntent,
      pendingVerification: result.current.pendingVerification,
    }).toEqual({
      ok: false,
      keyOnRecord: true,
      retried: false,
      held: {
        clientRequestId: postedKeys()[0],
        amountCents: 5000,
        channel: 'unified',
        reason: 'unknown-result',
      },
      pendingVerification: true,
    })
    unmount()
  })

  /** Another tab of this user getting `clientRequestId`'s intent its order and
   * the user dismissing that order there: the record names its order, then
   * goes — as `reset` makes it. */
  const otherTabResolvesAndDismisses = async (
    clientRequestId: string,
    orderNo: string
  ) => {
    await otherTabWrites({
      clientRequestId,
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo,
    })
    const locked = rechargeLib.withPendingRechargeSlot
    const remove = () => {
      globalThis.localStorage.removeItem(slotKey(String(USER_A)))
    }
    await (locked ? locked(String(USER_A), remove) : Promise.resolve(remove()))
  }

  it('a hold whose record another tab resolved and dismissed is released — the next ask places a new intent at once, with nothing of the old hold on screen (#244 R3)', async () => {
    api.unifiedCreate.mockResolvedValueOnce(UNAVAILABLE)
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    const heldKey = readPending()?.clientRequestId
    expect(result.current.heldIntent?.clientRequestId).toBe(heldKey)

    await otherTabResolvesAndDismisses(
      heldKey as string,
      'ORD-RESOLVED-ELSEWHERE'
    )
    expect(readPending()).toBeNull()

    const next = deferred<unknown>()
    api.unifiedCreate.mockImplementationOnce(() => next.promise)
    let sending!: Promise<boolean>
    act(() => {
      sending = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 2, 4000)
    // While the new request is out: no hold, and a key of its own.
    const whileOut = {
      held: result.current.heldIntent,
      pendingVerification: result.current.pendingVerification,
      creating: result.current.creating,
      keyIsNew: readPending()?.clientRequestId !== heldKey,
    }
    let placed = false
    await act(async () => {
      next.give(unifiedOrder(201, 'ORD-AFTER-THE-HOLD', 5000, 'PENDING_PAY'))
      placed = await sending
      await settle(20)
    })
    expect({
      whileOut,
      placed,
      orderOnScreen: result.current.order?.orderNo ?? null,
      heldAfter: result.current.heldIntent,
    }).toEqual({
      whileOut: {
        held: null,
        pendingVerification: false,
        creating: true,
        keyIsNew: true,
      },
      placed: true,
      orderOnScreen: 'ORD-AFTER-THE-HOLD',
      heldAfter: null,
    })
    unmount()
  })

  it('a create whose decision waits for the slot lock while the login state changes sends nothing — and the record it wrote for a session that is gone goes away again (#244 R3)', async () => {
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    const lock = slotLockHeld()
    let ok = true
    let sending!: Promise<boolean>
    act(() => {
      sending = result.current.createOrder(5000)
    })
    await settle(20)
    expect(api.unifiedCreate.mock.calls.length).toBe(0)

    await act(async () => {
      loginAs(USER_B)
      await lock.release()
      ok = await sending
      await settle(20)
    })
    expect({
      ok,
      posts: postedKeys().length,
      recordOfA: readSlot(String(USER_A)),
      recordOfB: readSlot(String(USER_B)),
      creating: result.current.creating,
      held: result.current.heldIntent,
      orderOnScreen: result.current.order?.orderNo ?? null,
    }).toEqual({
      ok: false,
      posts: 0,
      recordOfA: null,
      recordOfB: null,
      creating: false,
      held: null,
      orderOnScreen: null,
    })
    unmount()
  })

  it('a record that another tab repeated meanwhile stays: the session that minted it and never sent takes back only what was never repeated (#244 R3)', async () => {
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    const lock = slotLockHeld()
    let ok = true
    let sending!: Promise<boolean>
    act(() => {
      sending = result.current.createOrder(5000)
    })
    await settle(20)
    // Another tab of the first user repeats under the fresh key at the instant
    // this tab — its session gone by now — reads the slot to take that record
    // back: the fourth read of the slot (decide, write, read back, take back).
    let reads = 0
    const real = globalThis.localStorage
    const unhook = hookStorage('getItem', slotKey(String(USER_A)), 4, () => {
      reads += 1
      // Read through the real storage: a read through the hook would arm
      // it again.
      const raw = real.getItem(slotKey(String(USER_A)))
      const minted = raw ? (JSON.parse(raw) as Record<string, unknown>) : null
      if (reads === 4 && minted) {
        rechargeLib.writePendingRecharge({ ...minted, retried: true })
      }
    })
    await act(async () => {
      loginAs(USER_B)
      await lock.release()
      ok = await sending
      await settle(20)
    })
    unhook()
    expect({
      ok,
      posts: postedKeys().length,
      recordOfA: readSlot(String(USER_A)),
    }).toEqual({
      ok: false,
      posts: 0,
      recordOfA: {
        clientRequestId: expect.any(String),
        amountCents: 5000,
        uid: String(USER_A),
        unified: true,
        retried: true,
      },
    })
    unmount()
  })

  it('a refusal that arrives late for an earlier key — the slot moved on to another tab’s unverified intent — clears nothing and holds nothing here; that intent’s retry still sends only its own key (#244 R3)', async () => {
    const first = deferred<unknown>()
    api.unifiedCreate
      .mockImplementationOnce(() => first.promise)
      .mockResolvedValue(UNAVAILABLE)
    const tabA = renderHook(() => useWischoicerRecharge())
    await settle()
    const tabB = renderHook(() => useWischoicerRecharge())
    await settle()
    let sendingA!: Promise<boolean>
    act(() => {
      sendingA = tabA.result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1, 4000)
    const keyA = postedKeys()[0]

    // Another tab got that intent its order and the user dismissed it there;
    // the second tab then asks for another amount, and that answer is lost.
    await otherTabResolvesAndDismisses(keyA, 'ORD-OF-THE-EARLIER-KEY')
    let okB = true
    await act(async () => {
      okB = await tabB.result.current.createOrder(10000)
      await settle(20)
    })
    const recordOfB = readPending()
    expect({
      okB,
      pendingInB: tabB.result.current.pendingVerification,
      keyOfB: recordOfB?.clientRequestId,
    }).toEqual({
      okB: false,
      pendingInB: true,
      keyOfB: postedKeys()[1],
    })

    let okA = true
    await act(async () => {
      first.give(REFUSED)
      okA = await sendingA
      await settle(20)
    })
    const afterTheLateRefusal = {
      heldInA: tabA.result.current.heldIntent,
      record: readPending(),
    }
    let retried = true
    await act(async () => {
      retried = await tabB.result.current.createOrder(10000)
      await settle(20)
    })
    const keysOfB = api.unifiedCreate.mock.calls
      .map(([req]) => req as { amountCents: number; clientRequestId: string })
      .filter((req) => req.amountCents === 10000)
      .map((req) => req.clientRequestId)
    expect({
      okA,
      afterTheLateRefusal,
      retried,
      postsOfB: keysOfB.length,
      distinctKeysOfB: new Set(keysOfB).size,
      recordAtTheEnd: readPending(),
    }).toEqual({
      okA: false,
      afterTheLateRefusal: { heldInA: null, record: recordOfB },
      retried: false,
      postsOfB: 2,
      distinctKeysOfB: 1,
      recordAtTheEnd: { ...recordOfB, retried: true },
    })
    tabA.unmount()
    tabB.unmount()
  })

  it('a pending-verification intent is not repeated while its marker cannot be put on record first — it stays held on its original key (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-marker-unwritable',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
    })
    const unhook = hookStorage('setItem', slotKey(String(USER_A)), 1, () => {
      throw new Error('QuotaExceededError: the storage is full')
    })
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle(80)
    unhook()
    expect({
      posts: postedKeys(),
      held: result.current.heldIntent?.clientRequestId ?? null,
      pendingVerification: result.current.pendingVerification,
      recovering: result.current.recovering,
      record: readPending(),
    }).toEqual({
      posts: [],
      held: 'rc-marker-unwritable',
      pendingVerification: true,
      recovering: false,
      record: {
        clientRequestId: 'rc-marker-unwritable',
        amountCents: 5000,
        uid: String(USER_A),
        unified: true,
      },
    })
    unmount()
  })

  it('an unknown result of a re-fetch for an order this tab does not have on screen holds that order as unreadable — never as an unknown result (#244 R3)', async () => {
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    // Another tab left a record that names its order; nothing of it is on
    // screen here.
    await otherTabWrites({
      clientRequestId: 'rc-known-elsewhere',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-KNOWN-ELSEWHERE',
    })
    api.unifiedCreate.mockResolvedValueOnce(UNAVAILABLE)
    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
      await settle(20)
    })
    expect({
      ok,
      posts: postedKeys(),
      held: result.current.heldIntent,
      pendingVerification: result.current.pendingVerification,
      error: result.current.error,
      record: readPending(),
    }).toEqual({
      ok: false,
      posts: ['rc-known-elsewhere'],
      held: {
        clientRequestId: 'rc-known-elsewhere',
        amountCents: 5000,
        channel: 'unified',
        orderNo: 'ORD-KNOWN-ELSEWHERE',
        reason: 'unresolved-order',
      },
      pendingVerification: false,
      // A unified answer carries the server's own safe copy.
      error: UNAVAILABLE.body.message,
      record: {
        clientRequestId: 'rc-known-elsewhere',
        amountCents: 5000,
        uid: String(USER_A),
        unified: true,
        orderNo: 'ORD-KNOWN-ELSEWHERE',
      },
    })
    unmount()
  })

  it('a key-only unified record that names no user holds whoever signs in: an ask for the same amount is refused with the verification notice — never repeated under this session (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-nobody-unified',
      amountCents: 5000,
      unified: true,
    })
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    expect(result.current.pendingVerification).toBe(true)
    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
      await settle(20)
    })
    expect({
      ok,
      posts: postedKeys(),
      error: result.current.error,
      pendingVerification: result.current.pendingVerification,
      unattributed: result.current.heldIntent?.unattributed ?? false,
      record: readLegacyPending(),
    }).toEqual({
      ok: false,
      posts: [],
      error: PENDING_VERIFICATION_ZH,
      pendingVerification: true,
      unattributed: true,
      record: {
        clientRequestId: 'rc-nobody-unified',
        amountCents: 5000,
        unified: true,
      },
    })
    unmount()
  })

  it('an ask made the moment the login state changes to a user whose own intent is unresolved waits for that user’s recovery: nothing is sent, their order is what appears (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-of-b-unresolved',
      amountCents: 5000,
      uid: String(USER_B),
      unified: true,
      orderNo: 'ORD-OF-B-UNRESOLVED',
    })
    api.unifiedGet.mockResolvedValueOnce(
      unifiedOrder(200, 'ORD-OF-B-UNRESOLVED', 5000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockResolvedValue(code(1, 'ORD-OF-B-UNRESOLVED'))
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let ok = true
    await act(async () => {
      // The instant the store changed — the hook's own handler of the switch
      // has run; React has not re-rendered for it yet.
      loginAs(USER_B)
      ok = await result.current.createOrder(5000)
      await settle(60)
    })
    expect({
      ok,
      createPosts: postedKeys().length,
      orderOnScreen: result.current.order?.orderNo ?? null,
      recovering: result.current.recovering,
      held: result.current.heldIntent,
    }).toEqual({
      ok: false,
      createPosts: 0,
      orderOnScreen: 'ORD-OF-B-UNRESOLVED',
      recovering: false,
      held: null,
    })
    unmount()
  })

  it('the recovery of a login state that was left settles nothing for the one that followed: its late answer leaves their busy state alone (#244 R3)', async () => {
    seedPending({
      clientRequestId: 'rc-busy-a',
      amountCents: 5000,
      uid: String(USER_A),
      unified: true,
      orderNo: 'ORD-BUSY-A',
    })
    seedPending({
      clientRequestId: 'rc-busy-b',
      amountCents: 5000,
      uid: String(USER_B),
      unified: true,
      orderNo: 'ORD-BUSY-B',
    })
    const reads: Array<(value: unknown) => void> = []
    api.unifiedGet.mockImplementation(
      () =>
        new Promise((resolve) => {
          reads.push(resolve)
        })
    )
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await waitUntil(() => reads.length === 1, 4000)
    expect(result.current.recovering).toBe(true)

    await act(async () => {
      loginAs(USER_B)
      await settle(20)
    })
    await waitUntil(() => reads.length === 2, 4000)
    expect(result.current.recovering).toBe(true)

    // The read of the login state that was left answers now.
    await act(async () => {
      reads[0](unifiedOrder(200, 'ORD-BUSY-A', 5000, 'PENDING_PAY'))
      await settle(40)
    })
    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
      await settle(20)
    })
    const whileTheirsIsOut = {
      recovering: result.current.recovering,
      ok,
      posts: postedKeys().length,
      orderOnScreen: result.current.order?.orderNo ?? null,
    }
    await act(async () => {
      reads[1](unifiedOrder(200, 'ORD-BUSY-B', 5000, 'PENDING_PAY'))
      await settle(40)
    })
    expect({
      whileTheirsIsOut,
      after: {
        recovering: result.current.recovering,
        orderOnScreen: result.current.order?.orderNo ?? null,
      },
    }).toEqual({
      whileTheirsIsOut: {
        recovering: true,
        ok: false,
        posts: 0,
        orderOnScreen: null,
      },
      after: { recovering: false, orderOnScreen: 'ORD-BUSY-B' },
    })
    unmount()
  })

  it('a create answer that lands after the slot moved on to a newer intent announces its paid order once — and nothing else (#244 R3)', async () => {
    const first = deferred<unknown>()
    const second = deferred<unknown>()
    api.unifiedCreate
      .mockImplementationOnce(() => first.promise)
      .mockImplementationOnce(() => second.promise)
    const onSuccess = mock()
    const { result, unmount } = renderHook(() =>
      useWischoicerRecharge(onSuccess)
    )
    await settle()
    let sendingA!: Promise<boolean>
    act(() => {
      sendingA = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1, 4000)
    const keyA = postedKeys()[0]
    // Another tab got that intent its order; the user dismissed it there and
    // asks for another amount here.
    await otherTabResolvesAndDismisses(keyA, 'ORD-PAID-AND-DISMISSED')
    let sendingB!: Promise<boolean>
    act(() => {
      sendingB = result.current.createOrder(10000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 2, 4000)

    let okA = true
    await act(async () => {
      first.give(unifiedOrder(201, 'ORD-PAID-AND-DISMISSED', 5000, 'COMPLETED'))
      okA = await sendingA
      await settle(20)
    })
    const afterTheLateAnswer = {
      okA,
      credits: onSuccess.mock.calls.length,
      orderOnScreen: result.current.order?.orderNo ?? null,
      held: result.current.heldIntent,
      record: readPending(),
    }
    let okB = true
    await act(async () => {
      second.give(unifiedOrder(201, 'ORD-NEWER-INTENT', 10000, 'PENDING_PAY'))
      okB = await sendingB
      await settle(20)
    })
    expect({
      afterTheLateAnswer,
      okB,
      creditsAtTheEnd: onSuccess.mock.calls.length,
      orderOnScreen: result.current.order?.orderNo ?? null,
    }).toEqual({
      afterTheLateAnswer: {
        okA: false,
        credits: 1,
        orderOnScreen: null,
        held: null,
        record: {
          clientRequestId: postedKeys()[1],
          amountCents: 10000,
          uid: String(USER_A),
          unified: true,
        },
      },
      okB: true,
      creditsAtTheEnd: 1,
      orderOnScreen: 'ORD-NEWER-INTENT',
    })
    unmount()
  })

  it('the busy flag belongs to the login state that started the create: a request of a login state that was left settles without clearing it (#244 R3)', async () => {
    const first = deferred<unknown>()
    const second = deferred<unknown>()
    api.unifiedCreate
      .mockImplementationOnce(() => first.promise)
      .mockImplementationOnce(() => second.promise)
    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await settle()
    let sendingA!: Promise<boolean>
    act(() => {
      sendingA = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 1, 4000)

    await act(async () => {
      loginAs(USER_B)
      await settle(20)
    })
    const whenBSignedIn = result.current.creating
    let sendingB!: Promise<boolean>
    act(() => {
      sendingB = result.current.createOrder(5000)
    })
    await waitUntil(() => api.unifiedCreate.mock.calls.length === 2, 4000)
    const whileBSitsOut = result.current.creating

    let okA = true
    await act(async () => {
      first.give(unifiedOrder(201, 'ORD-OF-A-EARLIER', 5000, 'PENDING_PAY'))
      okA = await sendingA
      await settle(20)
    })
    const afterASettled = result.current.creating
    let okB = true
    await act(async () => {
      second.give(unifiedOrder(201, 'ORD-OF-B-IN-FLIGHT', 5000, 'PENDING_PAY'))
      okB = await sendingB
      await settle(20)
    })
    expect({
      whenBSignedIn,
      whileBSitsOut,
      okA,
      afterASettled,
      okB,
      atTheEnd: result.current.creating,
      orderOnScreen: result.current.order?.orderNo ?? null,
    }).toEqual({
      whenBSignedIn: false,
      whileBSitsOut: true,
      okA: false,
      afterASettled: true,
      okB: true,
      atTheEnd: false,
      orderOnScreen: 'ORD-OF-B-IN-FLIGHT',
    })
    unmount()
  })

  it('a code switch of a dismissed order that settles while the next order’s own switch is out does not clear that switch’s busy flag (#244 R3)', async () => {
    const dismissed = 'ORD-DISMISSED-MID-SWITCH-2'
    const { hook, settleStale } = await showingCodeWithSwitchOut(dismissed)
    const { result, unmount } = hook
    const next = 'ORD-NEXT-SWITCH-OUT'

    await act(async () => {
      result.current.reset()
    })
    api.unifiedCreate.mockResolvedValue(
      unifiedOrder(201, next, 10000, 'PENDING_PAY')
    )
    api.unifiedAttempt.mockResolvedValue(code(1, next))
    await act(async () => {
      await result.current.createOrder(10000)
    })
    // The next order's own refresh stays out.
    const refresh = deferred<unknown>()
    api.unifiedAttempt.mockImplementationOnce(() => refresh.promise)
    let refreshing!: Promise<unknown>
    act(() => {
      refreshing = result.current.fetchQrCode(next)
    })
    await waitUntil(() => api.unifiedAttempt.mock.calls.length === 4, 4000)
    const beforeTheStaleSwitch = result.current.fetchingCode

    await settleStale()
    const afterTheStaleSwitch = result.current.fetchingCode
    await act(async () => {
      refresh.give(code(2, next))
      await refreshing
    })
    expect({
      beforeTheStaleSwitch,
      afterTheStaleSwitch,
      atTheEnd: result.current.fetchingCode,
      codeOnScreen: result.current.order?.codeUrl ?? null,
      switchesOfTheDismissed: switchesOf(dismissed),
      switchesOfTheNext: switchesOf(next),
    }).toEqual({
      beforeTheStaleSwitch: true,
      afterTheStaleSwitch: true,
      atTheEnd: false,
      codeOnScreen: 'weixin://wxpay/bizpayurl?pr=2',
      switchesOfTheDismissed: 2,
      switchesOfTheNext: 2,
    })
    unmount()
  })
})
