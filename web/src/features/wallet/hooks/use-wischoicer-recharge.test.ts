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

// Provide a DOM (window / document / localStorage / ...) for React + the hook.
GlobalRegistrator.register()
// Real zh bundle on i18next's default instance — the hook maps protocol
// outcomes to user copy through it, so exact message assertions are possible.
i18next.init({ lng: 'zh', fallbackLng: false, resources: { zh } })
// Tell React this is an act environment so effects flush inside act().
;(
  globalThis as unknown as { IS_REACT_ACT_ENVIRONMENT: boolean }
).IS_REACT_ACT_ENVIRONMENT = true

const PENDING_KEY = 'wischoicer_wallet_pending_recharge'
const UID_KEY = 'uid'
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

const { useWischoicerRecharge } = await import('./use-wischoicer-recharge')

interface Harness<T> {
  result: { current: T }
  unmount: () => void
}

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
  return {
    result,
    unmount: () =>
      act(() => {
        root.unmount()
      }),
  }
}

function readPending(): Record<string, unknown> | null {
  const raw = globalThis.localStorage.getItem(PENDING_KEY)
  return raw ? (JSON.parse(raw) as Record<string, unknown>) : null
}

function setUid(uid: string) {
  globalThis.localStorage.setItem(UID_KEY, uid)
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

// Default to an authenticated user; tests that need a different user override.
beforeEach(() => {
  globalThis.localStorage.clear()
  setUid('U1')
  api.create.mockClear()
  api.capabilities.mockClear()
  api.historyDetail.mockClear()
  api.promotion.mockClear()
  api.unifiedCreate.mockClear()
  api.unifiedGet.mockClear()
  api.unifiedAttempt.mockClear()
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
  api.historyDetail.mockResolvedValue({
    status: 404,
    body: { success: false, code: 'ORDER_NOT_FOUND' },
  })
})

afterEach(() => {
  globalThis.localStorage.clear()
})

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
    expect(afterFail?.uid).toBe('U1')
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

  it('never replays a lost LEGACY response: a same-amount compat retry mints a fresh key (#244)', async () => {
    // Explicit legacy compat mode. The first legacy POST's response was lost,
    // so the intent is key-only; #244 forbids replaying it — a retry starts a
    // NEW intent with a fresh key (the kept order stays verifiable in history).
    api.capabilities.mockResolvedValue(CAPS_COMPAT)
    const expire = Math.floor(Date.now() / 1000) + 600
    api.create
      .mockRejectedValueOnce(new Error('network down'))
      .mockResolvedValue({
        success: true,
        data: {
          orderNo: 'LEG-RETRY',
          amountCents: 5000,
          currency: 'CNY',
          status: 'PENDING_PAYMENT',
          codeUrl: 'weixin://wxpay/bizpayurl?pr=retry',
          expireTime: expire,
        },
      })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })

    let ok = true
    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(false)
    const firstId = readPending()?.clientRequestId

    await act(async () => {
      ok = await result.current.createOrder(5000)
    })
    expect(ok).toBe(true)
    expect(api.create.mock.calls.length).toBe(2)
    const secondReq = api.create.mock.calls[1][0] as { clientRequestId: string }
    expect(secondReq.clientRequestId).not.toBe(firstId)
    // The active order is the fresh legacy one; its intent carries no unified
    // flag, and the legacy chain never saw a unified attempt.
    expect(result.current.isUnified).toBe(false)
    expect(api.unifiedCreate.mock.calls.length).toBe(0)

    unmount()
  })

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
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'rc-immediate',
        amountCents: 5000,
        uid: 'U1',
        unified: true,
      })
    )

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
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'rc-recovered',
        amountCents: 5000,
        uid: 'U1',
        orderNo: 'ORD-S',
        expireTime: now + 100,
      })
    )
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

  it('never re-POSTs another user leftover intent on an A→B switch', async () => {
    // User B is now logged in on the same browser, but the intent belongs to A.
    setUid('B')
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({ clientRequestId: 'rc-A', amountCents: 5000, uid: 'A' })
    )

    const onSuccess = mock()
    const { unmount } = renderHook(() => useWischoicerRecharge(onSuccess))

    await act(async () => {
      await new Promise((r) => setTimeout(r, 50))
    })

    // A's intent must NOT be recovered — neither re-POSTed nor read under B.
    expect(api.create).not.toHaveBeenCalled()
    expect(api.unifiedCreate).not.toHaveBeenCalled()
    expect(api.historyDetail).not.toHaveBeenCalled()
    expect(api.unifiedGet).not.toHaveBeenCalled()
    expect(onSuccess).not.toHaveBeenCalled()
    // The foreign intent is discarded so it can't bite a later recovery either.
    expect(readPending()).toBeNull()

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
      success: true,
      data: {
        orderNo: 'ORD-FULL',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        payAmountCents: 5000,
        discountBasisPoints: 10000,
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
      success: true,
      data: {
        orderNo: 'ORD-LOAD',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        payAmountCents: 5000,
        discountBasisPoints: 10000,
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
      success: true,
      data: {
        orderNo: 'LEG1',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        codeUrl: 'weixin://wxpay/bizpayurl?pr=legacy',
        expireTime: Math.floor(Date.now() / 1000) + 600,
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
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'crid-recover',
        amountCents: 10000,
        uid: 'U1',
        unified: true,
      })
    )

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
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'crid-code',
        amountCents: 10000,
        uid: 'U1',
        unified: true,
        orderNo: 'RECO1',
        expireTime: expire,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=kept',
        attemptSeq: 1,
      })
    )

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
})

describe('useWischoicerRecharge — unified failure boundaries (#125 R1 I-3, #244)', () => {
  it.each([400, 404, 409, 500, 503])(
    'does NOT fall back to legacy when the unified façade answers %i',
    async (status) => {
      api.unifiedCreate.mockResolvedValue({
        status,
        body: { code: 'WALLET_MAPPING_NOT_FOUND', message: '账户尚未关联统一账号，请联系客服' },
      })

      const { result, unmount } = renderHook(() => useWischoicerRecharge())
      await act(async () => {
        await new Promise((r) => setTimeout(r, 20))
      })

      let ok = true
      await act(async () => {
        ok = await result.current.createOrder(23000)
      })
      expect(ok).toBe(false)
      // #244: ANY unified failure (incl. 404) is final — the legacy POST is
      // never attempted as a fallback.
      expect(api.create.mock.calls.length).toBe(0)
      expect(result.current.error).not.toBeNull()
      // The intent stays persisted for a unified-channel retry.
      expect(readPending()?.unified).toBe(true)
      expect(api.unifiedCreate.mock.calls.length).toBe(1)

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
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'crid-urec2',
        amountCents: 10000,
        uid: 'U1',
        unified: true,
        orderNo: 'UREC2',
        expireTime: expire,
      })
    )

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
      success: true,
      data: {
        orderNo: 'LEG-C',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        codeUrl: 'weixin://wxpay/bizpayurl?pr=legc',
        expireTime: Math.floor(Date.now() / 1000) + 600,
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
      success: true,
      data: {
        orderNo: 'LEG-D',
        amountCents: 5000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        expireTime: Math.floor(Date.now() / 1000) + 600,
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
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'crid-f30',
        amountCents: 10000,
        uid: 'U1',
        unified: true,
        orderNo: 'F30REC',
        expireTime: expire,
        codeUrl: 'weixin://wxpay/bizpayurl?pr=f30',
        attemptSeq: 1,
      })
    )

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

  it('keeps the unified intent (never rewritten to legacy) when the unified create fails (#244)', async () => {
    api.unifiedCreate.mockResolvedValue({ status: 404, body: undefined })
    api.create.mockResolvedValue({
      success: true,
      data: {
        orderNo: 'LEG-SHOULD-NOT-HAPPEN',
        amountCents: 23000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        expireTime: Math.floor(Date.now() / 1000) + 600,
      },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 20))
    })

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
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'rc-legacy-order',
        amountCents: 10000,
        uid: 'U1',
        orderNo: 'LEG-REC',
        expireTime: expire,
      })
    )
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
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'rc-legacy-keyonly',
        amountCents: 5000,
        uid: 'U1',
      })
    )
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
    expect(kept?.uid).toBe('U1')
    unmount()
  })

  it('keeps a key-only UNIFIED intent (no repost, no downgrade) when unified is unavailable (#244)', async () => {
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'rc-unified-keyonly',
        amountCents: 10000,
        uid: 'U1',
        unified: true,
      })
    )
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
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'rc-unified-keyonly2',
        amountCents: 10000,
        uid: 'U1',
        unified: true,
      })
    )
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
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'rc-hist-503',
        amountCents: 10000,
        uid: 'U1',
        orderNo: 'LEG-503',
        expireTime: expire,
      })
    )
    api.historyDetail.mockResolvedValue({
      status: 503,
      body: { success: false, code: 'UPSTREAM_UNAVAILABLE' },
    })

    const { result, unmount } = renderHook(() => useWischoicerRecharge())
    await act(async () => {
      await new Promise((r) => setTimeout(r, 50))
    })

    // Transient failure: no order applied, no pending-verification notice, and
    // the intent stays persisted for the next mount.
    expect(result.current.order).toBeNull()
    expect(result.current.pendingVerification).toBe(false)
    expect(readPending()?.orderNo).toBe('LEG-503')
    unmount()
  })

  it('drops a stale legacy intent when the history detail answers 404', async () => {
    const expire = expireIn()
    globalThis.localStorage.setItem(
      PENDING_KEY,
      JSON.stringify({
        clientRequestId: 'rc-hist-404',
        amountCents: 10000,
        uid: 'U1',
        orderNo: 'LEG-GONE',
        expireTime: expire,
      })
    )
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
      success: true,
      data: {
        orderNo: 'LEG-POLL',
        amountCents: 20000,
        currency: 'CNY',
        status: 'PENDING_PAYMENT',
        codeUrl: 'weixin://wxpay/bizpayurl?pr=poll',
        expireTime: expire,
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
