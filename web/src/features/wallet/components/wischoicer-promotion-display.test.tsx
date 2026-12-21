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
import { act, render, screen } from '@testing-library/react'
import { createInstance } from 'i18next'
import { I18nextProvider, initReactI18next } from 'react-i18next'
import { beforeEach, expect, it, vi } from 'vitest'

import en from '@/i18n/locales/en.json'
import zh from '@/i18n/locales/zh.json'
import { api } from '@/lib/api'

import { WischoicerRechargeHistoryDialog } from '../components/dialogs/wischoicer-recharge-history-dialog'
import { WischoicerRechargeQrDialog } from '../components/dialogs/wischoicer-recharge-qr-dialog'
import { WischoicerRechargeCard } from '../components/wischoicer-recharge-card'

const i18n = createInstance()

beforeEach(async () => {
  await i18n.use(initReactI18next).init({
    lng: 'zh',
    fallbackLng: false,
    nsSeparator: false,
    resources: { en, zh },
    interpolation: { escapeValue: false },
  })
})

const renderWithI18n = (ui: React.ReactNode) =>
  render(<I18nextProvider i18n={i18n}>{ui}</I18nextProvider>)

const order = {
  orderNo: 'ORD-98',
  amountCents: 5000,
  currency: 'CNY',
  status: 'PENDING_PAYMENT',
  codeUrl: 'weixin://wxpay/test',
  expireTime: Math.floor(Date.now() / 1000) + 600,
  payAmountCents: 4500,
  discountBasisPoints: 9000,
  quota: 123456,
  serviceToken: 'secret-token',
  internalCode: 'PROMOTION_UNAVAILABLE',
  billingService: 'wischoicer-billing',
}

const promotion = {
  currency: 'CNY',
  campaignName: '九折活动',
  discountBasisPoints: 9000,
  startAt: 1700000000,
  endAt: 1700086400,
  active: true,
}

// The card's hook is mocked at the module boundary so these tests lock the
// display contract (not the idempotency wiring covered by the hook's bun tests).
const hookState = {
  available: true as boolean | null,
  order: null as Record<string, unknown> | null,
  phase: 'pending_payment',
  remainingSeconds: 600,
  expired: false,
  creating: false,
  error: null as string | null,
  promotion: null as Record<string, unknown> | null,
  promotionLoading: false,
  promotionUnavailable: false,
  createOrder: vi.fn(async () => false),
  reset: vi.fn(),
  clearError: vi.fn(),
}

vi.mock('../hooks/use-wischoicer-recharge', () => ({
  useWischoicerRecharge: () => hookState,
}))

beforeEach(() => {
  hookState.available = true
  hookState.order = null
  hookState.phase = 'pending_payment'
  hookState.creating = false
  hookState.error = null
  hookState.promotion = null
  hookState.promotionLoading = false
  hookState.promotionUnavailable = false
  hookState.createOrder = vi.fn(async () => false)
  vi.spyOn(api, 'get').mockResolvedValue({
    data: { success: true, data: { items: [], nextCursor: '' } },
  } as never)
})

it('shows the campaign label, name, end time and undiscounted balance when a promotion is active', async () => {
  hookState.promotion = promotion
  renderWithI18n(<WischoicerRechargeCard onRechargeSuccess={vi.fn()} />)

  expect(screen.getByText('活动')).toBeVisible()
  expect(screen.getByText('九折活动')).toBeVisible()
  expect(screen.getByText(/活动截止/)).toBeVisible()
  expect(screen.getByText('到账余额不打折')).toBeVisible()
  // No order yet: no savings / payment lines.
  expect(screen.queryByText('本次节省')).toBeNull()
})

it('shows credited balance, WeChat payment and savings from authoritative order fields', async () => {
  hookState.promotion = promotion
  hookState.order = order
  const { container } = renderWithI18n(
    <WischoicerRechargeCard onRechargeSuccess={vi.fn()} />
  )

  expect(screen.getByText('充值余额')).toBeVisible()
  expect(screen.getByText('微信实付')).toBeVisible()
  expect(screen.getByText('¥50.00')).toBeVisible()
  expect(screen.getByText('¥45.00')).toBeVisible()
  expect(screen.getByText('本次节省')).toBeVisible()
  expect(screen.getByText('¥5.00')).toBeVisible()
  // Defense in depth: nothing leaked from the raw API payload into the DOM.
  const text = container.textContent ?? ''
  for (const unsafe of [
    'quota',
    '123456',
    'secret-token',
    'PROMOTION_UNAVAILABLE',
    'wischoicer-billing',
    'token',
  ]) {
    expect(text).not.toContain(unsafe)
  }
})

it('hides the promotion block and savings wording when there is no promotion', async () => {
  hookState.promotion = {
    currency: 'CNY',
    discountBasisPoints: 10000,
    active: false,
  }
  hookState.order = {
    ...order,
    payAmountCents: 5000,
    discountBasisPoints: 10000,
  }
  const { container } = renderWithI18n(
    <WischoicerRechargeCard onRechargeSuccess={vi.fn()} />
  )

  expect(screen.queryByText('活动')).toBeNull()
  expect(screen.queryByText('到账余额不打折')).toBeNull()
  expect(screen.queryByText('本次节省')).toBeNull()
  // No discount: pay equals the credited balance.
  expect(screen.getAllByText('¥50.00').length).toBeGreaterThanOrEqual(2)
  expect(screen.queryByText('¥45.00')).toBeNull()
  expect(container.textContent ?? '').not.toContain('quota')
})

it('shows price unavailable and disables ordering without creating an order', async () => {
  hookState.promotionUnavailable = true
  renderWithI18n(<WischoicerRechargeCard onRechargeSuccess={vi.fn()} />)

  expect(screen.getByText('价格暂不可用，请稍后再试')).toBeVisible()
  const tier = screen.getByRole('button', { name: '¥50' })
  expect(tier).toBeDisabled()
  await act(async () => {
    tier.click()
  })
  expect(hookState.createOrder).not.toHaveBeenCalled()
})

it('keeps ordering disabled while the promotion config is in flight, then orderable on a full-price config', async () => {
  hookState.promotionLoading = true
  const first = renderWithI18n(<WischoicerRechargeCard onRechargeSuccess={vi.fn()} />)
  const tier = screen.getByRole('button', { name: '¥50' })
  expect(tier).toBeDisabled()
  await act(async () => {
    tier.click()
  })
  expect(hookState.createOrder).not.toHaveBeenCalled()
  first.unmount()

  // Config lands with no active campaign: ordering must be available again.
  hookState.promotionLoading = false
  hookState.promotion = { currency: 'CNY', discountBasisPoints: 10000, active: false }
  renderWithI18n(<WischoicerRechargeCard onRechargeSuccess={vi.fn()} />)
  expect(screen.getByRole('button', { name: '¥50' })).toBeEnabled()
})

it('shows credited balance and discounted payment in the QR dialog', () => {
  renderWithI18n(
    <WischoicerRechargeQrDialog
      open
      onOpenChange={vi.fn()}
      order={order as never}
      phase='pending_payment'
      remainingSeconds={600}
      expired={false}
      onReset={vi.fn()}
    />
  )
  expect(screen.getByText('充值余额')).toBeVisible()
  expect(screen.getByText('优惠后实付')).toBeVisible()
  expect(screen.getByText('¥45.00')).toBeVisible()
  // 面值只在「充值余额」出现一次：重复的面值行已按展示稿移除。
  expect(screen.getAllByText('¥50.00')).toHaveLength(1)
  expect(screen.queryByText(/^金额/)).toBeNull()
})

it('shows the actual payment line only for discounted history orders and never a recharge source', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    data: {
      success: true,
      data: {
        items: [
          order,
          { ...order, orderNo: 'ORD-99', payAmountCents: 5000, discountBasisPoints: 10000 },
        ],
      },
    },
  } as never)
  const { container } = renderWithI18n(
    <WischoicerRechargeHistoryDialog open onOpenChange={vi.fn()} />
  )

  await screen.findByText('ORD-98')
  expect(screen.getByText('实付: ¥45.00')).toBeVisible()
  // Only one discounted order → exactly one actual-payment line.
  expect(screen.getAllByText(/实付/)).toHaveLength(1)
  const text = container.textContent ?? ''
  for (const unsafe of [
    'quota',
    '123456',
    'secret-token',
    'PROMOTION_UNAVAILABLE',
    'wischoicer-billing',
    'billing',
    'token',
    '充值来源',
    'source',
  ]) {
    expect(text).not.toContain(unsafe)
  }
})
