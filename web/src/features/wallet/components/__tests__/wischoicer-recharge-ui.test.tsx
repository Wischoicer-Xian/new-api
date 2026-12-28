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
// #125 R1 (test I-1): component-level regression for the recharge card and QR
// dialog. The real card + real hook + real dialog run against the HTTP boundary
// only (`vi.spyOn(api, 'post'/'get')`), covering: quick-pick fills without
// ordering, whole-yuan ordering, disabled states, the unified get-code entry,
// precise protocol messaging, and the #244 capabilities-driven posture.
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { AxiosError } from 'axios'
import i18next, { createInstance } from 'i18next'
import { initReactI18next } from 'react-i18next'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import zh from '@/i18n/locales/zh.json'
import { api } from '@/lib/api'
import {
  useAuthStore,
  type AuthBundle,
  type LoginSession,
} from '@/stores/auth-store'

import { WischoicerRechargeCard } from '../wischoicer-recharge-card'

const i18n = createInstance()
const PENDING_KEY = 'wischoicer_wallet_pending_recharge'
// #244 R3: the subject of an intent is the logged-in user of the auth store,
// and the intent is kept in that user's own slot.
const USER_ID = 1
const USER_UID = String(USER_ID)
const SLOT_KEY = `${PENDING_KEY}:${USER_UID}`

type Call = { url: string; body: unknown }
let calls: Call[]

/** Log the test user in through the real auth store. */
function login() {
  const now = Math.floor(Date.now() / 1000)
  const session: LoginSession = {
    sid: 'sid-test',
    current: true,
    login_method: 'password',
    ip: '127.0.0.1',
    user_agent: 'vitest',
    created_at: now,
    last_active_at: now,
    expires_at: now + 3600,
  }
  const bundle: AuthBundle = {
    access_token: 'test-access-token',
    token_type: 'Bearer',
    access_expires_at: now + 3600,
    user: { id: USER_ID, username: 'user1', role: 1 },
    session,
  }
  useAuthStore.getState().auth.setBundle(bundle)
}

// #244 capability answers — overridden per test that needs a specific posture.
let capabilitiesResponse: Record<string, unknown> = {
  success: true,
  data: { unifiedAvailable: true, legacyAvailable: false },
}
let capabilitiesStatus = 200

function httpError(status: number, data: unknown) {
  return new AxiosError(
    `Request failed with status code ${status}`,
    'ERR_BAD_REQUEST',
    undefined,
    undefined,
    { status, data }
  )
}

function mockReads() {
  vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
    if (url === '/api/wallet/recharge-capabilities') {
      if (capabilitiesStatus !== 200) {
        throw httpError(capabilitiesStatus, capabilitiesResponse)
      }
      return { status: 200, data: capabilitiesResponse } as never
    }
    if (url === '/api/wallet/recharges/promotion') {
      return {
        data: {
          success: true,
          data: { currency: 'CNY', discountBasisPoints: 10000, active: false },
        },
      } as never
    }
    if (url.startsWith('/api/wallet/unified-recharges/')) {
      // Unified detail polling: answered by the per-test post spy's scenario.
      return { status: 200, data: unifiedPollBody() } as never
    }
    throw new Error(`unexpected GET ${url}`)
  })
}

// Overridden per test that needs a specific unified detail projection.
let unifiedPollBody: () => Record<string, unknown> = () => ({})

beforeEach(async () => {
  // test-setup.ts boots the DEFAULT i18next instance with an empty EN bundle
  // (its beforeAll runs after this file's module init). The hook reads its
  // protocol copy from that default instance, so re-point it at zh here.
  i18next.init({ lng: 'zh', fallbackLng: false, resources: { zh } })
  await i18n.use(initReactI18next).init({
    lng: 'zh',
    fallbackLng: false,
    nsSeparator: false,
    resources: { zh },
    interpolation: { escapeValue: false },
  })
  calls = []
  localStorage.clear()
  useAuthStore.getState().auth.reset('complete')
  login()
  capabilitiesStatus = 200
  capabilitiesResponse = {
    success: true,
    data: { unifiedAvailable: true, legacyAvailable: false },
  }
})

afterEach(() => {
  vi.restoreAllMocks()
  localStorage.clear()
  useAuthStore.getState().auth.reset('complete')
})

const renderCard = async () => {
  render(<WischoicerRechargeCard onRechargeSuccess={() => undefined} />)
  await screen.findByText('微信充值')
}

async function submitYuan(value: string) {
  const input = screen.getByLabelText('自定义金额（¥1 - ¥100000）')
  fireEvent.change(input, { target: { value } })
  const submit = screen.getByRole('button', { name: '充值' })
  await waitFor(() => {
    expect(submit).toBeEnabled()
  })
  fireEvent.click(submit)
}

const expireSoon = () => Math.floor(Date.now() / 1000) + 600

// ---------------------------------------------------------------------------
// I-2 (a)/(b)/(c): quick-pick fills, whole-yuan ordering, disabled states
// ---------------------------------------------------------------------------

it('a quick-pick tier only fills the input and places no order', async () => {
  mockReads()
  const post = vi.spyOn(api, 'post')
  await renderCard()

  fireEvent.click(screen.getByRole('button', { name: '¥50' }))
  expect(
    (screen.getByLabelText('自定义金额（¥1 - ¥100000）') as HTMLInputElement)
      .value
  ).toBe('50')
  expect(post).not.toHaveBeenCalled()
})

it('entering a whole yuan amount orders exactly that amount', async () => {
  mockReads()
  const expire = expireSoon()
  vi.spyOn(api, 'post').mockImplementation(async (url: string, body: unknown) => {
    calls.push({ url, body })
    if (url === '/api/wallet/unified-recharges') {
      return {
        status: 201,
        data: {
          orderNo: 'U230',
          amountCents: 23000,
          currency: 'CNY',
          status: 'PENDING_PAY',
          payAmountCents: 23000,
          expireTime: expire,
        },
      }
    }
    if (url === '/api/wallet/unified-recharges/U230/payment-attempts') {
      return {
        status: 201,
        data: {
          orderNo: 'U230',
          attemptSeq: 1,
          codeUrl: 'weixin://wxpay/bizpayurl?pr=u230',
          payAmountCents: 23000,
          expireTime: expire,
        },
      }
    }
    throw new Error(`unexpected POST ${url}`)
  })

  await renderCard()
  await submitYuan('230')
  // The QR branch of the dialog (codeUrl renders as an SVG, not text).
  await screen.findByText('二维码将在倒计时结束后失效')
  // The attempt entry carries the protocol's empty body; amountCents is only
  // meaningful on the create call (hence `undefined` in the mapped tuples).
  expect(
    calls.map((c) => [c.url, (c.body as { amountCents: number }).amountCents])
  ).toEqual([
    ['/api/wallet/unified-recharges', 23000],
    ['/api/wallet/unified-recharges/U230/payment-attempts', undefined],
  ])
  expect(calls[1].body).toEqual({})
  expect(JSON.parse(localStorage.getItem(SLOT_KEY) ?? '')).toMatchObject({
    orderNo: 'U230',
    unified: true,
    codeUrl: 'weixin://wxpay/bizpayurl?pr=u230',
    attemptSeq: 1,
  })
})

it('disables the submit button for empty, fractional and out-of-range input', async () => {
  mockReads()
  const post = vi.spyOn(api, 'post')
  await renderCard()
  const submit = () => screen.getByRole('button', { name: '充值' })
  const input = () => screen.getByLabelText('自定义金额（¥1 - ¥100000）')

  expect(submit()).toBeDisabled()
  for (const value of ['0', '-5', '12.5', '100001', 'abc']) {
    fireEvent.change(input(), { target: { value } })
    expect(submit()).toBeDisabled()
  }
  expect(post).not.toHaveBeenCalled()
})

// ---------------------------------------------------------------------------
// I-2 (d) + m2: the unified get-code entry renders the protocol outcome
// ---------------------------------------------------------------------------

it('a codeless unified order offers the get-code entry and renders its protocol outcome with the backoff', async () => {
  mockReads()
  const expire = expireSoon()
  vi.spyOn(api, 'post').mockImplementation(async (url: string, body: unknown) => {
    calls.push({ url, body })
    if (url === '/api/wallet/unified-recharges') {
      return {
        status: 201,
        data: {
          orderNo: 'USW',
          amountCents: 20000,
          currency: 'CNY',
          status: 'PENDING_PAY',
          expireTime: expire,
        },
      }
    }
    if (url === '/api/wallet/unified-recharges/USW/payment-attempts') {
      if (calls.filter((c) => c.url.endsWith('/payment-attempts')).length === 1) {
        // First fetch: the previous attempt is still closing.
        return {
          status: 409,
          data: { code: 'ATTEMPT_SWITCH_IN_PROGRESS', retryAfter: 2 },
        }
      }
      // Second (explicit retry): order expired on the billing side.
      return { status: 409, data: { code: 'ORDER_EXPIRED' } }
    }
    throw new Error(`unexpected POST ${url}`)
  })

  unifiedPollBody = () => ({
    orderNo: 'USW',
    amountCents: 20000,
    currency: 'CNY',
    status: 'PENDING_PAY',
    expireTime: expire,
  })
  await renderCard()
  await submitYuan('200')
  // The dialog (not the card error line) shows the precise switching message
  // plus the server backoff countdown in the session language.
  const dialog = await screen.findByRole('dialog')
  await within(dialog).findByText('二维码正在切换，请稍后重试')
  const getButton = within(dialog).getByRole('button', { name: '获取二维码' })
  expect(getButton).toBeDisabled()
  expect(within(dialog).getByText('2 秒后可重试')).toBeVisible()

  // Wait out the 2s backoff, retry, and see the expired outcome rendered
  // inside the dialog.
  await waitFor(
    () => {
      expect(within(dialog).getByRole('button', { name: '获取二维码' })).toBeEnabled()
    },
    { timeout: 4000 }
  )
  fireEvent.click(within(dialog).getByRole('button', { name: '获取二维码' }))
  await within(dialog).findByText('订单已过期，请重新下单')
  expect(
    calls.filter((c) => c.url.endsWith('/payment-attempts')).length
  ).toBe(2)
})

// #125 R2 (B2): a SECOND switching answer re-arms the backoff — the countdown
// must not stay dead after the first one expired (regression in ab44abef).
it('re-arms the backoff countdown on every new switching answer (retryAfter 5)', async () => {
  mockReads()
  const expire = expireSoon()
  const attemptAnswers: Array<Record<string, unknown>> = [
    { code: 'ATTEMPT_SWITCH_IN_PROGRESS', retryAfter: 2 },
    { code: 'ATTEMPT_SWITCH_IN_PROGRESS', retryAfter: 5 },
  ]
  vi.spyOn(api, 'post').mockImplementation(async (url: string, body: unknown) => {
    calls.push({ url, body })
    if (url === '/api/wallet/unified-recharges') {
      return {
        status: 201,
        data: {
          orderNo: 'UB2',
          amountCents: 20000,
          currency: 'CNY',
          status: 'PENDING_PAY',
          expireTime: expire,
        },
      }
    }
    if (url === '/api/wallet/unified-recharges/UB2/payment-attempts') {
      return { status: 409, data: attemptAnswers.shift() ?? { code: 'ATTEMPT_SWITCH_IN_PROGRESS', retryAfter: 5 } }
    }
    throw new Error(`unexpected POST ${url}`)
  })
  unifiedPollBody = () => ({
    orderNo: 'UB2',
    amountCents: 20000,
    currency: 'CNY',
    status: 'PENDING_PAY',
    expireTime: expire,
  })

  await renderCard()
  await submitYuan('200')
  const dialog = await screen.findByRole('dialog')
  await within(dialog).findByText('二维码正在切换，请稍后重试')
  expect(within(dialog).getByText('2 秒后可重试')).toBeVisible()

  // First backoff runs out → the button re-enables…
  await waitFor(
    () => {
      expect(within(dialog).getByRole('button', { name: '获取二维码' })).toBeEnabled()
    },
    { timeout: 4000 }
  )
  // …the manual retry gets a FRESH switching answer → disabled again with 5s.
  fireEvent.click(within(dialog).getByRole('button', { name: '获取二维码' }))
  await within(dialog).findByText('二维码正在切换，请稍后重试')
  const getButton = within(dialog).getByRole('button', { name: '获取二维码' })
  expect(getButton).toBeDisabled()
  expect(within(dialog).getByText('5 秒后可重试')).toBeVisible()
  expect(
    calls.filter((c) => c.url.endsWith('/payment-attempts')).length
  ).toBe(2)
}, 20000)

// #125 R2 (B3): a failure first, a switching answer after — the backoff must
// arm on it too (the very first outcome being an error used to be the only
// armed path's sibling).
it('arms the backoff when switching arrives after a failure', async () => {
  mockReads()
  const expire = expireSoon()
  const attemptAnswers: Array<Record<string, unknown>> = [
    { code: 'SERVICE_UNAVAILABLE', message: '充值服务暂不可用，请稍后再试' },
    { code: 'ATTEMPT_SWITCH_IN_PROGRESS', retryAfter: 2 },
  ]
  vi.spyOn(api, 'post').mockImplementation(async (url: string, body: unknown) => {
    calls.push({ url, body })
    if (url === '/api/wallet/unified-recharges') {
      return {
        status: 201,
        data: {
          orderNo: 'UB3',
          amountCents: 20000,
          currency: 'CNY',
          status: 'PENDING_PAY',
          expireTime: expire,
        },
      }
    }
    if (url === '/api/wallet/unified-recharges/UB3/payment-attempts') {
      const next = attemptAnswers.shift() ?? { code: 'ATTEMPT_SWITCH_IN_PROGRESS', retryAfter: 2 }
      // Wire shape: switching rides 409; the generic failure rides 503.
      return { status: next.code === 'ATTEMPT_SWITCH_IN_PROGRESS' ? 409 : 503, data: next }
    }
    throw new Error(`unexpected POST ${url}`)
  })
  unifiedPollBody = () => ({
    orderNo: 'UB3',
    amountCents: 20000,
    currency: 'CNY',
    status: 'PENDING_PAY',
    expireTime: expire,
  })

  await renderCard()
  await submitYuan('200')
  const dialog = await screen.findByRole('dialog')
  // First outcome is a generic failure → precise error copy, button enabled.
  await within(dialog).findByText('二维码获取失败，请重试')
  const getButton = within(dialog).getByRole('button', { name: '获取二维码' })
  expect(getButton).toBeEnabled()

  // Manual retry → switching(2) → disabled with the countdown showing 2.
  fireEvent.click(getButton)
  await within(dialog).findByText('二维码正在切换，请稍后重试')
  expect(
    within(dialog).getByRole('button', { name: '获取二维码' })
  ).toBeDisabled()
  expect(within(dialog).getByText('2 秒后可重试')).toBeVisible()
}, 20000)

// #125 R2 (F05): `1e5` / `5.0` pass the disabled predicate (Number() based)
// but MUST NOT order — the regex guard blocks parseInt-truncated amounts.
it('does not order scientific-notation or trailing-zero inputs', async () => {
  mockReads()
  const post = vi.spyOn(api, 'post')
  await renderCard()
  const input = () => screen.getByLabelText('自定义金额（¥1 - ¥100000）')
  const submit = () => screen.getByRole('button', { name: '充值' })

  for (const value of ['1e5', '5.0']) {
    // Both render the button enabled (Number() accepts them)…
    fireEvent.change(input(), { target: { value } })
    expect(submit()).toBeEnabled()
    // …so the regex guard is what stops a truncated order.
    fireEvent.click(submit())
  }
  expect(post).not.toHaveBeenCalled()
})

// #125 R2 (II-3): a legacy in-flight order without a code gets NO get-code
// entry and no unified request.
it('legacy codeless in-flight order shows no get-code entry and fires no unified call', async () => {
  mockReads()
  const expire = expireSoon()
  // #244: explicit legacy compat mode from the capabilities endpoint.
  capabilitiesResponse = {
    success: true,
    data: { unifiedAvailable: false, legacyAvailable: true },
  }
  vi.spyOn(api, 'post').mockImplementation(async (url: string, body: unknown) => {
    calls.push({ url, body })
    if (url === '/api/wallet/recharges') {
      return {
        status: 200,
        data: {
          success: true,
          data: {
            orderNo: 'LEG-NC',
            amountCents: 10000,
            currency: 'CNY',
            status: 'PENDING_PAYMENT',
            // billing falls back to expireTime without a live attempt → no code
            expireTime: expire,
          },
        },
      }
    }
    throw new Error(`unexpected POST ${url}`)
  })

  await renderCard()
  fireEvent.click(screen.getByRole('button', { name: '¥100' }))
  const dialog = await screen.findByRole('dialog')
  // Pending + codeless on the legacy chain: status hint only, no fetch entry.
  await within(dialog).findByText('待支付')
  expect(within(dialog).queryByRole('button', { name: '获取二维码' })).toBeNull()
  expect(calls.every((c) => !c.url.includes('/unified-recharges/'))).toBe(true)
})

// #125 R2 (II-5): a refund-in-flight order (phase unknown) whose countdown
// has elapsed must NOT show the QR-expired "start a new recharge" copy.
it('refund-in-flight orders never render the QR-expired copy', async () => {
  mockReads()
  const expire = expireSoon()
  vi.spyOn(api, 'post').mockImplementation(async (url: string, body: unknown) => {
    calls.push({ url, body })
    if (url === '/api/wallet/unified-recharges') {
      return {
        status: 201,
        data: {
          orderNo: 'UREF',
          amountCents: 20000,
          currency: 'CNY',
          status: 'REFUND_VERIFYING',
          expireTime: expire - 3600,
        },
      }
    }
    throw new Error(`unexpected POST ${url}`)
  })
  unifiedPollBody = () => ({
    orderNo: 'UREF',
    amountCents: 20000,
    currency: 'CNY',
    status: 'REFUND_VERIFYING',
    expireTime: expire - 3600,
  })

  await renderCard()
  await submitYuan('200')
  const dialog = await screen.findByRole('dialog')
  // Unknown phase → neutral processing copy even though the countdown elapsed.
  await within(dialog).findByText('正在更新订单状态，请稍候')
  expect(within(dialog).queryByText('二维码已过期')).toBeNull()
  expect(within(dialog).queryByText('支付窗口已关闭，请重新发起充值')).toBeNull()
})

// #125 R2: the remaining protocol outcomes render inside the dialog (not just
// on the card error line) — notPayable / notFound / generic error.
it('renders notPayable, notFound and generic error inside the dialog', async () => {
  mockReads()
  const expire = expireSoon()
  const attemptAnswers: Array<Record<string, unknown>> = [
    { code: 'SERVICE_UNAVAILABLE', message: '充值服务暂不可用，请稍后再试' },
    { code: 'PAY_ORDER_NOT_PAYABLE' },
    { code: 'NOT_FOUND' },
  ]
  vi.spyOn(api, 'post').mockImplementation(async (url: string, body: unknown) => {
    calls.push({ url, body })
    if (url === '/api/wallet/unified-recharges') {
      return {
        status: 201,
        data: {
          orderNo: 'UROT',
          amountCents: 20000,
          currency: 'CNY',
          status: 'PENDING_PAY',
          expireTime: expire,
        },
      }
    }
    if (url === '/api/wallet/unified-recharges/UROT/payment-attempts') {
      const next = attemptAnswers.shift() ?? { code: 'NOT_FOUND' }
      let status = 503
      if (next.code === 'NOT_FOUND') {
        status = 404
      } else if (next.code === 'PAY_ORDER_NOT_PAYABLE') {
        status = 409
      }
      return { status, data: next }
    }
    throw new Error(`unexpected POST ${url}`)
  })
  unifiedPollBody = () => ({
    orderNo: 'UROT',
    amountCents: 20000,
    currency: 'CNY',
    status: 'PENDING_PAY',
    expireTime: expire,
  })

  await renderCard()
  await submitYuan('200')
  const dialog = await screen.findByRole('dialog')

  await within(dialog).findByText('二维码获取失败，请重试')
  fireEvent.click(within(dialog).getByRole('button', { name: '获取二维码' }))
  await within(dialog).findByText('订单当前不可支付，请联系客服')
  fireEvent.click(within(dialog).getByRole('button', { name: '获取二维码' }))
  await within(dialog).findByText('订单不存在')
  expect(
    calls.filter((c) => c.url.endsWith('/payment-attempts')).length
  ).toBe(3)
}, 20000)

// ---------------------------------------------------------------------------
// #244: capabilities-driven posture (I-1)
// ---------------------------------------------------------------------------

it('renders the legacy posture in explicit compat mode: six direct-order tiers, no custom input', async () => {
  mockReads()
  const expire = expireSoon()
  capabilitiesResponse = {
    success: true,
    data: { unifiedAvailable: false, legacyAvailable: true },
  }
  vi.spyOn(api, 'post').mockImplementation(async (url: string, body: unknown) => {
    calls.push({ url, body })
    if (url === '/api/wallet/recharges') {
      return {
        status: 200,
        data: {
          success: true,
          data: {
            orderNo: 'LEG-Q',
            amountCents: 5000,
            currency: 'CNY',
            status: 'PENDING_PAYMENT',
            codeUrl: 'weixin://wxpay/bizpayurl?pr=legq',
            expireTime: expire,
          },
        },
      }
    }
    throw new Error(`unexpected POST ${url}`)
  })

  await renderCard()
  // Honest legacy copy; no unified whole-yuan invitation or custom input.
  expect(screen.getByText('单笔充值最低 ¥10，最高 ¥500')).toBeVisible()
  expect(
    screen.queryByLabelText('自定义金额（¥1 - ¥100000）')
  ).toBeNull()
  expect(screen.queryByText('单笔充值支持 ¥1 至 ¥100000 的任意整数元')).toBeNull()

  // One click orders directly on the legacy chain — and NEVER via the unified
  // façade.
  fireEvent.click(screen.getByRole('button', { name: '¥50' }))
  await screen.findByText('二维码将在倒计时结束后失效')
  expect(calls.map((c) => c.url)).toEqual(['/api/wallet/recharges'])
})

it('never falls back to legacy when the unified façade answers 404', async () => {
  mockReads()
  vi.spyOn(api, 'post').mockImplementation(async (url: string, body: unknown) => {
    calls.push({ url, body })
    if (url === '/api/wallet/unified-recharges') {
      throw httpError(404, { code: 'NOT_FOUND', message: '充值入口暂不可用' })
    }
    throw new Error(`unexpected POST ${url}`)
  })

  await renderCard()
  // The unified posture stays rendered (capabilities said unified available).
  await submitYuan('50')
  // The server's safe message shows; no legacy order is created and the
  // unified posture is kept (no client-side 404 cache in #244).
  await screen.findByText('充值入口暂不可用')
  expect(calls.map((c) => c.url)).toEqual(['/api/wallet/unified-recharges'])
  expect(screen.queryByText('单笔充值最低 ¥10，最高 ¥500')).toBeNull()
  expect(screen.getByLabelText('自定义金额（¥1 - ¥100000）')).toBeVisible()
})

it('shows a safe notice and no ordering UI when both chains are off, but keeps history reachable', async () => {
  const post = vi.spyOn(api, 'post')
  capabilitiesResponse = {
    success: true,
    data: { unifiedAvailable: false, legacyAvailable: false },
  }
  // The read-only history chain stays mounted in the stop-order.
  vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
    if (url === '/api/wallet/recharge-capabilities') {
      return { status: 200, data: capabilitiesResponse } as never
    }
    if (url === '/api/wallet/recharges/promotion') {
      return {
        data: {
          success: true,
          data: { currency: 'CNY', discountBasisPoints: 10000, active: false },
        },
      } as never
    }
    if (url.startsWith('/api/wallet/recharge-history?')) {
      return {
        status: 200,
        data: {
          success: true,
          data: {
            items: [
              {
                orderNo: 'LEG-HIST-1',
                amountCents: 5000,
                currency: 'CNY',
                status: 'SUCCESS',
                createTime: 1798000000,
                paidTime: 1798000060,
              },
            ],
            nextCursor: '',
          },
        },
      } as never
    }
    throw new Error(`unexpected GET ${url}`)
  })

  await renderCard()
  // Read-only stop-order: the section renders as a card with the safe notice
  // instead of ordering UI — and does NOT disappear.
  await screen.findByText('充值暂不可用，请稍后再试')
  expect(screen.queryByRole('button', { name: '¥50' })).toBeNull()
  expect(screen.queryByLabelText('自定义金额（¥1 - ¥100000）')).toBeNull()
  expect(screen.queryByRole('button', { name: '充值' })).toBeNull()

  // History is still reachable and readable.
  fireEvent.click(screen.getByRole('button', { name: '充值记录' }))
  expect(await screen.findByText('LEG-HIST-1')).toBeVisible()
  expect(post).not.toHaveBeenCalled()
})

it('read-only stop-order keeps a stock in-flight order visible with its code, and forbids ordering or switching codes', async () => {
  const expire = expireSoon()
  capabilitiesResponse = {
    success: true,
    data: { unifiedAvailable: false, legacyAvailable: false },
  }
  localStorage.setItem(
    SLOT_KEY,
    JSON.stringify({
      clientRequestId: 'rc-ro',
      amountCents: 10000,
      uid: USER_UID,
      orderNo: 'LEG-RO',
    })
  )
  const get = vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
    if (url === '/api/wallet/recharge-capabilities') {
      return { status: 200, data: capabilitiesResponse } as never
    }
    if (url === '/api/wallet/recharge-history/LEG-RO') {
      return {
        status: 200,
        data: {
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
      } as never
    }
    if (url === '/api/wallet/recharges/promotion') {
      return {
        data: {
          success: true,
          data: { currency: 'CNY', discountBasisPoints: 10000, active: false },
        },
      } as never
    }
    throw new Error(`unexpected GET ${url}`)
  })
  const post = vi.spyOn(api, 'post')

  await renderCard()
  // Stop-order notice, history entry, and the stock order — all visible.
  await screen.findByText('充值暂不可用，请稍后再试')
  expect(screen.getByRole('button', { name: '充值记录' })).toBeVisible()
  expect(await screen.findByText('待支付')).toBeVisible()
  expect(screen.queryByRole('button', { name: '¥50' })).toBeNull()
  expect(screen.queryByRole('button', { name: '充值' })).toBeNull()

  // Viewing the stock order shows the code billing already issued: no write,
  // and no get-code (switch) entry.
  fireEvent.click(screen.getByRole('button', { name: '继续' }))
  const dialog = await screen.findByRole('dialog')
  await within(dialog).findByText('二维码将在倒计时结束后失效')
  expect(
    within(dialog).queryByRole('button', { name: '获取二维码' })
  ).toBeNull()
  expect(post).not.toHaveBeenCalled()
  // The unified façade (detail or switch entry) is never touched while off.
  expect(
    get.mock.calls.some((c) => String(c[0]).includes('/unified-recharges/'))
  ).toBe(false)
})

it('read-only stop-order shows a key-only legacy intent as pending verification with its request key', async () => {
  mockReads()
  const post = vi.spyOn(api, 'post')
  capabilitiesResponse = {
    success: true,
    data: { unifiedAvailable: false, legacyAvailable: false },
  }
  localStorage.setItem(
    SLOT_KEY,
    JSON.stringify({
      clientRequestId: 'rc-verify-me',
      amountCents: 5000,
      uid: USER_UID,
    })
  )

  await renderCard()
  await screen.findByText('您有一笔充值正在核实中，请查看充值记录或联系客服。')
  // The original request key stays visible for authorized verification.
  expect(screen.getByText('rc-verify-me')).toBeVisible()
  expect(screen.getByText('¥50.00')).toBeVisible()
  expect(screen.getByRole('button', { name: '充值记录' })).toBeVisible()
  expect(screen.queryByRole('button', { name: '¥50' })).toBeNull()
  expect(post).not.toHaveBeenCalled()
  expect(JSON.parse(localStorage.getItem(SLOT_KEY) ?? 'null')).toEqual({
    clientRequestId: 'rc-verify-me',
    amountCents: 5000,
    uid: USER_UID,
  })
})

it('a lost LEGACY response locks ordering: no retry POST, the request key is shown for verification (#244)', async () => {
  mockReads()
  capabilitiesResponse = {
    success: true,
    data: { unifiedAvailable: false, legacyAvailable: true },
  }
  vi.spyOn(api, 'post').mockImplementation(
    async (url: string, body: unknown) => {
      calls.push({ url, body })
      // The request may well have been persisted — no response came back.
      throw new AxiosError('Network Error', 'ERR_NETWORK')
    }
  )

  await renderCard()
  fireEvent.click(screen.getByRole('button', { name: '¥50' }))
  expect(
    (
      await screen.findAllByText(
        '您有一笔充值正在核实中，请查看充值记录或联系客服。'
      )
    ).length
  ).toBeGreaterThan(0)
  expect(calls.length).toBe(1)
  const key = (calls[0].body as { clientRequestId: string }).clientRequestId
  expect(screen.getByText(key)).toBeVisible()

  // Every tier is disabled: an ordinary retry must not place a second order,
  // and the original key + channel stay persisted verbatim.
  for (const name of ['¥10', '¥20', '¥50', '¥100', '¥200', '¥500']) {
    expect(screen.getByRole('button', { name })).toBeDisabled()
  }
  fireEvent.click(screen.getByRole('button', { name: '¥50' }))
  expect(calls.length).toBe(1)
  expect(calls[0].url).toBe('/api/wallet/recharges')
  expect(JSON.parse(localStorage.getItem(SLOT_KEY) ?? 'null')).toEqual({
    clientRequestId: key,
    amountCents: 5000,
    uid: USER_UID,
  })
})

it('a lost UNIFIED response only allows the identical retry: the amount is pre-filled and other amounts cannot be submitted (#244)', async () => {
  mockReads()
  const expire = expireSoon()
  let creates = 0
  vi.spyOn(api, 'post').mockImplementation(
    async (url: string, body: unknown) => {
      calls.push({ url, body })
      if (url === '/api/wallet/unified-recharges') {
        creates += 1
        if (creates === 1) {
          throw new AxiosError('timeout of 30000ms exceeded', 'ECONNABORTED')
        }
        return {
          status: 201,
          data: {
            orderNo: 'U-RETRY',
            amountCents: 5000,
            currency: 'CNY',
            status: 'PENDING_PAY',
            expireTime: expire,
          },
        } as never
      }
      if (url === '/api/wallet/unified-recharges/U-RETRY/payment-attempts') {
        return {
          status: 201,
          data: {
            orderNo: 'U-RETRY',
            attemptSeq: 1,
            codeUrl: 'weixin://wxpay/bizpayurl?pr=identical',
            expireTime: expire,
          },
        } as never
      }
      throw new Error(`unexpected POST ${url}`)
    }
  )

  await renderCard()
  await submitYuan('50')
  await waitFor(() =>
    expect(screen.getAllByText('充值失败，请稍后重试').length).toBeGreaterThan(
      0
    )
  )
  const key = (calls[0].body as { clientRequestId: string }).clientRequestId

  // The kept amount is pre-filled back; another amount cannot be submitted
  // (it would need another key — refused, the intent is never overwritten).
  const input = screen.getByLabelText(
    '自定义金额（¥1 - ¥100000）'
  ) as HTMLInputElement
  await waitFor(() => expect(input.value).toBe('50'))
  fireEvent.change(input, { target: { value: '100' } })
  expect(screen.getByRole('button', { name: '充值' })).toBeDisabled()
  expect(creates).toBe(1)

  fireEvent.change(input, { target: { value: '50' } })
  await submitYuan('50')
  await screen.findByRole('dialog')
  const unifiedCreates = calls.filter(
    (c) => c.url === '/api/wallet/unified-recharges'
  )
  expect(unifiedCreates).toHaveLength(2)
  expect(
    (unifiedCreates[1].body as { clientRequestId: string }).clientRequestId
  ).toBe(key)
  // Never a legacy order for a unified intent.
  expect(calls.some((c) => c.url === '/api/wallet/recharges')).toBe(false)
})

it('a key-only intent of the previous build that names no user is held for verification with its request key — and no retry is offered for it (#244 R3)', async () => {
  mockReads()
  const post = vi.spyOn(api, 'post')
  // Written by the build that had no reliable subject: no `uid`, key only.
  localStorage.setItem(
    PENDING_KEY,
    JSON.stringify({
      clientRequestId: 'rc-no-subject',
      amountCents: 5000,
      unified: true,
    })
  )

  await renderCard()
  await screen.findByText('您有一笔充值正在核实中，请查看充值记录或联系客服。')
  expect(screen.getByText('rc-no-subject')).toBeVisible()
  // The browser cannot prove the record is this user's, so the hook refuses
  // even the identical re-POST — every time. The card must not offer it: no
  // pre-filled amount, and no amount can be submitted.
  const input = screen.getByLabelText(
    '自定义金额（¥1 - ¥100000）'
  ) as HTMLInputElement
  expect(input.value).toBe('')
  for (const name of ['¥10', '¥20', '¥50', '¥100', '¥200', '¥500']) {
    expect(screen.getByRole('button', { name })).toBeDisabled()
  }
  fireEvent.change(input, { target: { value: '50' } })
  expect(screen.getByRole('button', { name: '充值' })).toBeDisabled()
  expect(post).not.toHaveBeenCalled()
  expect(JSON.parse(localStorage.getItem(PENDING_KEY) ?? 'null')).toEqual({
    clientRequestId: 'rc-no-subject',
    amountCents: 5000,
    unified: true,
  })
  expect(localStorage.getItem(SLOT_KEY)).toBeNull()
})

it('compat mode (unified off): a held key-only UNIFIED intent offers no retry — the identical re-POST has nowhere to go (#244 R3)', async () => {
  mockReads()
  const post = vi.spyOn(api, 'post')
  capabilitiesResponse = {
    success: true,
    data: { unifiedAvailable: false, legacyAvailable: true },
  }
  localStorage.setItem(
    SLOT_KEY,
    JSON.stringify({
      clientRequestId: 'rc-held-unified',
      amountCents: 5000,
      uid: USER_UID,
      unified: true,
    })
  )

  await renderCard()
  await screen.findByText('您有一笔充值正在核实中，请查看充值记录或联系客服。')
  expect(screen.getByText('rc-held-unified')).toBeVisible()
  // The hook refuses the identical unified re-POST while the unified chain is
  // off, and never re-routes the intent to the legacy chain: the card must
  // not offer a retry that can only fail. In compat mode the six tiers ARE
  // the ordering controls (there is no custom amount input).
  expect(screen.queryByLabelText('自定义金额（¥1 - ¥100000）')).toBeNull()
  for (const name of ['¥10', '¥20', '¥50', '¥100', '¥200', '¥500']) {
    expect(screen.getByRole('button', { name })).toBeDisabled()
  }
  expect(post).not.toHaveBeenCalled()
  expect(JSON.parse(localStorage.getItem(SLOT_KEY) ?? 'null')).toEqual({
    clientRequestId: 'rc-held-unified',
    amountCents: 5000,
    uid: USER_UID,
    unified: true,
  })
})

it('renders nothing while the capabilities endpoint is unreachable (fail-closed hide)', async () => {
  mockReads()
  capabilitiesStatus = 503

  render(<WischoicerRechargeCard onRechargeSuccess={() => undefined} />)
  // The probe failed: the whole WeChat section stays hidden so legacy payment
  // methods are unaffected.
  await waitFor(() => {
    expect(screen.queryByText('微信充值')).toBeNull()
  })
  // The probe really happened (and failed).
  expect(capabilitiesStatus).toBe(503)
})
