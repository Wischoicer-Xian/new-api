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
// precise protocol messaging, and the legacy capability posture (I-1).
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { AxiosError } from 'axios'
import i18next, { createInstance } from 'i18next'
import { I18nextProvider, initReactI18next } from 'react-i18next'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import zh from '@/i18n/locales/zh.json'
import { api } from '@/lib/api'

import { WischoicerRechargeCard } from '../wischoicer-recharge-card'

const i18n = createInstance()
const PENDING_KEY = 'wischoicer_wallet_pending_recharge'
const UNIFIED_UNAVAILABLE_KEY = 'wischoicer_wallet_unified_unavailable'

type Call = { url: string; body: unknown }
let calls: Call[]

function httpError(status: number, data: unknown) {
  return new AxiosError(
    'Request failed with status code ' + status,
    'ERR_BAD_REQUEST',
    undefined,
    undefined,
    { status, data }
  )
}

function mockReads() {
  vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
    if (url.startsWith('/api/wallet/recharges?')) {
      return {
        data: { success: true, data: { items: [], nextCursor: '' } },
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
    if (url.startsWith('/api/wallet/unified-recharges/')) {
      // Unified detail polling: answered by the per-test post spy's scenario.
      return { status: 200, data: unifiedPollBody() } as never
    }
    throw new Error('unexpected GET ' + url)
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
  sessionStorage.clear()
  localStorage.setItem('uid', 'U1')
})

afterEach(() => {
  vi.restoreAllMocks()
  localStorage.clear()
  sessionStorage.clear()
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
    throw new Error('unexpected POST ' + url)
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
  expect(JSON.parse(localStorage.getItem(PENDING_KEY) ?? '')).toMatchObject({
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
    throw new Error('unexpected POST ' + url)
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
  // The dialog shows the precise switching message plus the server backoff
  // (the automatic first fetch surfaced it through the hook's error state).
  // The copy shows twice (card error line + dialog message div) — findAll.
  await screen.findAllByText('二维码正在切换，请稍后重试')
  const getButton = screen.getByRole('button', { name: '获取二维码' })
  expect(getButton).toBeDisabled()
  expect(screen.getByText(/重试倒计时|Retrying/)).toBeVisible()

  // Wait out the 2s backoff, retry, and see the expired outcome rendered.
  await waitFor(
    () => {
      expect(screen.getByRole('button', { name: '获取二维码' })).toBeEnabled()
    },
    { timeout: 4000 }
  )
  fireEvent.click(screen.getByRole('button', { name: '获取二维码' }))
  // The expired outcome renders on the card error line AND the dialog message.
  await screen.findAllByText('订单已过期，请重新下单')
  expect(
    calls.filter((c) => c.url.endsWith('/payment-attempts')).length
  ).toBe(2)
})

// ---------------------------------------------------------------------------
// I-1: the legacy capability posture
// ---------------------------------------------------------------------------

it('renders the legacy posture from the session flag: six direct-order tiers, no custom input', async () => {
  mockReads()
  const expire = expireSoon()
  sessionStorage.setItem(UNIFIED_UNAVAILABLE_KEY, '1')
  vi.spyOn(api, 'post').mockImplementation(async (url: string, body: unknown) => {
    calls.push({ url, body })
    if (url === '/api/wallet/recharges') {
      return {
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
    throw new Error('unexpected POST ' + url)
  })

  await renderCard()
  // Honest legacy copy; no unified whole-yuan invitation or custom input.
  expect(screen.getByText('单笔充值最低 ¥10，最高 ¥500')).toBeVisible()
  expect(
    screen.queryByLabelText('自定义金额（¥1 - ¥100000）')
  ).toBeNull()
  expect(screen.queryByText('单笔充值支持 ¥1 至 ¥100000 的任意整数元')).toBeNull()

  // One click orders directly on the legacy chain.
  fireEvent.click(screen.getByRole('button', { name: '¥50' }))
  await screen.findByText('二维码将在倒计时结束后失效')
  expect(calls.map((c) => c.url)).toEqual(['/api/wallet/recharges'])
})

it('switches to the legacy posture after a live 404 and skips the probe next time', async () => {
  mockReads()
  const expire = expireSoon()
  vi.spyOn(api, 'post').mockImplementation(async (url: string, body: unknown) => {
    calls.push({ url, body })
    if (url === '/api/wallet/unified-recharges') {
      throw httpError(404, { code: 'NOT_FOUND', message: '充值入口暂不可用' })
    }
    if (url === '/api/wallet/recharges') {
      return {
        data: {
          success: true,
          data: {
            orderNo: 'LEG-R',
            amountCents: (body as { amountCents: number }).amountCents,
            currency: 'CNY',
            status: 'PENDING_PAYMENT',
            codeUrl: 'weixin://wxpay/bizpayurl?pr=legr',
            expireTime: expire,
          },
        },
      }
    }
    throw new Error('unexpected POST ' + url)
  })

  await renderCard()
  // First order: unified-first probe → 404 → legacy success.
  await submitYuan('50')
  await screen.findByText('二维码将在倒计时结束后失效')
  expect(calls[0].url).toBe('/api/wallet/unified-recharges')
  expect(calls[1].url).toBe('/api/wallet/recharges')
  expect(sessionStorage.getItem(UNIFIED_UNAVAILABLE_KEY)).toBe('1')

  // Second order (a new intent amount on the same session): no second probe.
  // Close the open dialog before starting the second intent — otherwise the
  // overlay keeps the card inert and the tier button is unreachable.
  fireEvent.click(screen.getByRole('button', { name: '关闭' }))
  // The card has switched to the legacy posture: no custom input any more, the
  // ¥100 tier orders directly, and NO second unified probe is fired.
  expect(screen.queryByLabelText('自定义金额（¥1 - ¥100000）')).toBeNull()
  fireEvent.click(screen.getByRole('button', { name: '¥100' }))
  await screen.findByText('二维码将在倒计时结束后失效')
  const unifiedCalls = calls.filter((c) => c.url === '/api/wallet/unified-recharges')
  expect(unifiedCalls.length).toBe(1)
})
