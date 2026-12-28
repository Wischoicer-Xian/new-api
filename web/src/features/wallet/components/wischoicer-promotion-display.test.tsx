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
import { act, render, screen, within } from '@testing-library/react'
import { createInstance } from 'i18next'
import { I18nextProvider, initReactI18next } from 'react-i18next'
import { beforeEach, expect, it, vi } from 'vitest'

import en from '@/i18n/locales/en.json'
import zh from '@/i18n/locales/zh.json'
import { api } from '@/lib/api'
import { formatTimestampToDate } from '@/lib/format'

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

const formatExpectedDate = (seconds: number) => formatTimestampToDate(seconds)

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
  capabilities: null as Record<string, unknown> | null,
  order: null as Record<string, unknown> | null,
  phase: 'pending_payment',
  remainingSeconds: 600,
  expired: false,
  creating: false,
  isUnified: false,
  pendingVerification: false,
  // #244: no persisted intent is held and mount recovery is idle.
  heldIntent: null,
  recovering: false,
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
    status: 200,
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

// #99：充值记录跨产品只读互通。工作台完成的充值与未支付关闭单按真实 createTime
// 显示「创建时间」；已支付单再显示「支付时间」；另一产品发起的在途单没有可续付二维码，
// 也不把二维码过期时间冒充创建时间；记录不标来源、不带内部字段。
it('shows real creation time for mixed workbench/API history, never a source or a cross-product QR', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    status: 200,
    data: {
      success: true,
      data: {
        items: [
          {
            ...order,
            orderNo: 'API-PEND',
            status: 'PENDING_PAYMENT',
            createTime: 1_700_000_000,
            expireTime: 1_700_000_900,
            codeUrl: 'weixin://own',
          },
          {
            ...order,
            orderNo: 'WB-PAID',
            status: 'SUCCESS',
            amountCents: 10000,
            payAmountCents: 10000,
            discountBasisPoints: 10000,
            createTime: 1_700_000_100,
            paidTime: 1_700_000_500,
            codeUrl: '',
            expireTime: 0,
          },
          {
            ...order,
            orderNo: 'WB-CLOSED',
            status: 'CLOSED',
            createTime: 1_700_000_200,
            paidTime: 0,
            codeUrl: '',
            expireTime: 0,
            source: 'workbench',
          },
          {
            ...order,
            orderNo: 'WB-PEND',
            status: 'PENDING_PAYMENT',
            createTime: 1_700_000_300,
            codeUrl: 'weixin://cross-link-leak',
            expireTime: 1_700_001_200,
          },
        ],
        nextCursor: '',
      },
    },
  } as never)
  renderWithI18n(
    <WischoicerRechargeHistoryDialog open onOpenChange={vi.fn()} />
  )

  await screen.findByText('WB-CLOSED')
  // Every row carries a real creation time; closed unpaid rows are no longer time-less.
  const created = screen.getAllByText(/^创建时间:/)
  expect(created).toHaveLength(4)
  expect(created[0]).toHaveTextContent(formatExpectedDate(1_700_000_000))
  expect(created[1]).toHaveTextContent(formatExpectedDate(1_700_000_100))
  expect(created[2]).toHaveTextContent(formatExpectedDate(1_700_000_200))
  expect(created[3]).toHaveTextContent(formatExpectedDate(1_700_000_300))
  // Paid orders additionally show the payment time; the QR window is never a
  // stand-in for a create time once createTime exists.
  expect(screen.getAllByText(/^支付时间:/)).toHaveLength(1)
  expect(screen.queryByText(/^有效期至:/)).toBeNull()
  // The closed unpaid row has a creation time but no payment time.
  const closedRow = screen.getByText('WB-CLOSED').closest('.rounded-lg')
  expect(closedRow).not.toBeNull()
  expect(closedRow).toHaveTextContent('创建时间:')
  expect(closedRow).not.toHaveTextContent('支付时间:')
  // #99 跨端只读：工作台发起的在途单即使下游误带 codeUrl/expireTime，
  // 历史弹窗也不渲染任何二维码或续付入口，且不拿过期时间当创建时间。
  const crossLinkRow = screen.getByText('WB-PEND').closest('.rounded-lg')
  expect(crossLinkRow).not.toBeNull()
  expect(crossLinkRow).toHaveTextContent('创建时间:')
  expect(crossLinkRow).not.toHaveTextContent('有效期至:')
  expect(crossLinkRow?.querySelector('img, canvas, a')).toBeNull()
  expect(within(crossLinkRow as HTMLElement).queryByRole('link')).toBeNull()
  expect(within(crossLinkRow as HTMLElement).queryByRole('img')).toBeNull()
  // Only the order-number copy button is present; no resume/QR action.
  expect(within(crossLinkRow as HTMLElement).getAllByRole('button')).toHaveLength(1)
  const text = (document.body.textContent ?? '').toLowerCase()
  for (const unsafe of ['quota', '123456', 'source', '来源', 'workbench', 'token', 'weixin://', '二维码', '续付']) {
    expect(text).not.toContain(unsafe)
  }
})

it('falls back to an honestly labelled validity window only when the façade has no createTime', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    status: 200,
    data: {
      success: true,
      data: {
        items: [
          { ...order, orderNo: 'LEGACY', createTime: 0, expireTime: 1_700_000_900 },
        ],
      },
    },
  } as never)
  renderWithI18n(<WischoicerRechargeHistoryDialog open onOpenChange={vi.fn()} />)
  await screen.findByText('LEGACY')
  expect(screen.queryByText(/^创建时间:/)).toBeNull()
  expect(screen.getByText(/^有效期至:/)).toBeVisible()
})


it('shows the actual payment line only for discounted history orders and never a recharge source', async () => {
  vi.spyOn(api, 'get').mockResolvedValue({
    status: 200,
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

// #99 混合分页：工作台单与 API 单在同一资金归属下按游标拼接，不漏不重；
// 跨页记录不标来源，内部字段仍被 toSafeRechargeList 白名单挡掉。
it('appends a mixed cursor page without duplicates or internal fields', async () => {
  const getSpy = vi.spyOn(api, 'get').mockImplementation((url: string) => {
    const cursor = new URL(url, 'http://localhost').searchParams.get('cursor')
    if (cursor === 'C1') {
      return Promise.resolve({
        status: 200,
        data: {
          success: true,
          data: {
            items: [
              { ...order, orderNo: 'PAGE2-W', status: 'SUCCESS', createTime: 1_700_000_300, paidTime: 1_700_000_400, source: 'workbench', quota: 999 },
            ],
            nextCursor: '',
          },
        },
      } as never)
    }
    return Promise.resolve({
      status: 200,
      data: {
        success: true,
        data: {
          items: [
            { ...order, orderNo: 'PAGE1-A', status: 'PENDING_PAYMENT', createTime: 1_700_000_000, codeUrl: 'weixin://own' },
            { ...order, orderNo: 'PAGE1-W', status: 'SUCCESS', createTime: 1_700_000_100, paidTime: 1_700_000_200 },
          ],
          nextCursor: 'C1',
        },
      },
    } as never)
  })
  const { container } = renderWithI18n(
    <WischoicerRechargeHistoryDialog open onOpenChange={vi.fn()} />
  )
  await screen.findByText('PAGE1-A')
  const loadMore = screen.getByRole('button', { name: '加载更多' })
  await act(async () => { loadMore.click() })
  await screen.findByText('PAGE2-W')
  expect(getSpy).toHaveBeenCalledWith(expect.stringContaining('cursor=C1'), expect.anything())
  // Rows render in the dialog portal; assert the mixed page actually appended
  // exactly one new row instead of leaving an unused query behind.
  const rows = document.querySelectorAll('.rounded-lg')
  expect(rows).toHaveLength(3)
  expect(screen.getAllByText(/^创建时间:/)).toHaveLength(3)
  expect(screen.getAllByText(/^支付时间:/)).toHaveLength(2)
  expect(screen.getAllByRole('code')).toHaveLength(3)
  const text = (container.textContent ?? '').toLowerCase()
  expect(text).not.toContain('quota')
  expect(text).not.toContain('source')
  expect(text).not.toContain('999')
})
