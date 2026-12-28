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
// #244: the recharge-history dialog reads the NEW read-only history endpoints
// (`GET /api/wallet/recharge-history`), never the removed legacy order list.
// These tests pin the HTTP contract (only cursor + limit are ever sent), the
// column/field rendering, the 503 "temporarily unavailable" state (never an
// empty "no records"), and the 400 invalid-cursor restart from the first page.
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { AxiosError } from 'axios'
import i18next, { createInstance } from 'i18next'
import { initReactI18next } from 'react-i18next'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import zh from '@/i18n/locales/zh.json'
import { api } from '@/lib/api'

import { WischoicerRechargeHistoryDialog } from '../dialogs/wischoicer-recharge-history-dialog'

const i18n = createInstance()

function httpError(status: number, data: unknown) {
  return new AxiosError(
    `Request failed with status code ${status}`,
    'ERR_BAD_REQUEST',
    undefined,
    undefined,
    { status, data }
  )
}

// URL → response for GET /api/wallet/recharge-history*. Overridden per test.
let historyResponses: Map<string, { status: number; body: unknown }>
let getCalls: string[]

function record(overrides: Record<string, unknown>) {
  return {
    orderNo: 'H-DEFAULT',
    amountCents: 5000,
    currency: 'CNY',
    status: 'SUCCESS',
    createTime: 1798000000,
    payAmountCents: 5000,
    ...overrides,
  }
}

function page(items: unknown[], nextCursor = '') {
  return { status: 200, body: { success: true, data: { items, nextCursor } } }
}

beforeEach(async () => {
  i18next.init({ lng: 'zh', fallbackLng: false, resources: { zh } })
  await i18n.use(initReactI18next).init({
    lng: 'zh',
    fallbackLng: false,
    nsSeparator: false,
    resources: { zh },
    interpolation: { escapeValue: false },
  })
  historyResponses = new Map()
  getCalls = []
  vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
    getCalls.push(url)
    const res = historyResponses.get(url)
    if (!res) throw new Error(`unexpected GET ${url}`)
    if (res.status !== 200) {
      throw httpError(res.status, res.body)
    }
    return { status: res.status, data: res.body } as never
  })
})

afterEach(() => {
  vi.restoreAllMocks()
})

const LIST_URL = '/api/wallet/recharge-history?limit=20'

const renderDialog = async () => {
  render(
    <WischoicerRechargeHistoryDialog open onOpenChange={() => undefined} />
  )
  await screen.findByText('充值记录')
}

it('lists records via the NEW history endpoint, sending only cursor + limit', async () => {
  historyResponses.set(
    LIST_URL,
    page([
      record({
        orderNo: 'H-SUCCESS',
        status: 'SUCCESS',
        createTime: 1798000000,
        paidTime: 1798000100,
        payAmountCents: 4500,
        discountBasisPoints: 9000,
        quota: 'SHOULD_NOT_SURFACE',
      }),
      record({
        orderNo: 'H-PENDING',
        amountCents: 10000,
        payAmountCents: 10000,
        status: 'PENDING_PAYMENT',
        createTime: 1798001000,
      }),
    ])
  )

  await renderDialog()

  // Both records render with their status labels.
  expect(screen.getByText('充值成功')).toBeVisible()
  expect(screen.getByText('待支付')).toBeVisible()
  // The row shows the order numbers (copyable) and the amount.
  expect(screen.getByText('H-SUCCESS')).toBeVisible()
  expect(screen.getByText('H-PENDING')).toBeVisible()
  expect(screen.getByText('¥50.00')).toBeVisible()
  // A discounted order adds the authoritative actual-payment line; the safe
  // projection dropped the internal `quota` field.
  expect(screen.getByText('实付: ¥45.00')).toBeVisible()
  expect(screen.queryByText('SHOULD_NOT_SURFACE')).toBeNull()
  // Only the allowed parameters were ever sent: limit on the first page.
  expect(getCalls).toEqual(['/api/wallet/recharge-history?limit=20'])
})

it('shows the created and paid times and never the QR expiry as a create time', async () => {
  historyResponses.set(
    LIST_URL,
    page([
      record({
        orderNo: 'H-TIMES',
        status: 'SUCCESS',
        createTime: 1798000000,
        paidTime: 1798000100,
        expireTime: 1798003600,
      }),
    ])
  )

  await renderDialog()

  expect(screen.getByText(/创建时间/)).toBeVisible()
  expect(screen.getByText(/支付时间/)).toBeVisible()
  // expireTime is not shown for an order that already carries a create time.
  expect(screen.queryByText(/有效期至/)).toBeNull()
})

it('keeps the load-more cursor opaque and appends the next page', async () => {
  const nextUrl = '/api/wallet/recharge-history?cursor=CUR-1&limit=20'
  historyResponses.set(LIST_URL, page([record({ orderNo: 'H-P1' })], 'CUR-1'))
  historyResponses.set(
    nextUrl,
    page([record({ orderNo: 'H-P2', amountCents: 10000 })])
  )

  await renderDialog()
  expect(screen.getByText('H-P1')).toBeVisible()

  fireEvent.click(screen.getByRole('button', { name: '加载更多' }))
  await screen.findByText('H-P2')
  // The signed cursor went back verbatim; no extra parameters were added.
  expect(getCalls).toEqual([LIST_URL, nextUrl])
  expect(screen.getByText('H-P1')).toBeVisible()
})

it('shows a safe unavailable state on 503 instead of an empty "no records"', async () => {
  historyResponses.set(LIST_URL, {
    status: 503,
    body: { success: false, code: 'UPSTREAM_UNAVAILABLE' },
  })

  await renderDialog()

  await screen.findByText('充值记录暂时无法加载，请稍后再试')
  expect(screen.queryByText('暂无充值记录')).toBeNull()
})

it('restarts from the first page when the server invalidates the load-more cursor (400)', async () => {
  const staleUrl = '/api/wallet/recharge-history?cursor=STALE&limit=20'
  historyResponses.set(
    LIST_URL,
    page([record({ orderNo: 'H-FIRST' })], 'STALE')
  )
  historyResponses.set(staleUrl, {
    status: 400,
    body: { success: false, code: 'INVALID_ARGUMENT' },
  })

  await renderDialog()
  expect(screen.getByText('H-FIRST')).toBeVisible()

  fireEvent.click(screen.getByRole('button', { name: '加载更多' }))
  // The 400 expired cursor triggers a full restart: the first page is fetched
  // again (no cursor) and replaces the list.
  await waitFor(() => {
    expect(getCalls).toEqual([LIST_URL, staleUrl, LIST_URL])
  })
  expect(screen.getByText('H-FIRST')).toBeVisible()
  // No stale record remains and no error state replaced the list.
  expect(screen.queryByText('加载记录失败')).toBeNull()
})

it('keeps the existing list when a load-more call fails transiently', async () => {
  const nextUrl = '/api/wallet/recharge-history?cursor=CUR-2&limit=20'
  historyResponses.set(LIST_URL, page([record({ orderNo: 'H-KEEP' })], 'CUR-2'))
  historyResponses.set(nextUrl, {
    status: 503,
    body: { success: false, code: 'UPSTREAM_UNAVAILABLE' },
  })

  await renderDialog()
  fireEvent.click(screen.getByRole('button', { name: '加载更多' }))
  await waitFor(() => {
    expect(getCalls).toEqual([LIST_URL, nextUrl])
  })
  // A transient page-2 failure keeps page 1 visible.
  expect(screen.getByText('H-KEEP')).toBeVisible()
  expect(screen.queryByText('暂无充值记录')).toBeNull()
})

it('shows the empty state for a genuinely empty first page', async () => {
  historyResponses.set(LIST_URL, page([]))

  await renderDialog()

  expect(await screen.findByText('暂无充值记录')).toBeVisible()
  expect(screen.getByText('您的充值记录将显示在这里')).toBeVisible()
  // No load-more button on a terminal page.
  expect(screen.queryByRole('button', { name: '加载更多' })).toBeNull()
})

it('renders the dialog copy and hides the load-more entry once the cursor is terminal', async () => {
  historyResponses.set(LIST_URL, page([record({ orderNo: 'H-ONE' })]))

  await renderDialog()

  expect(screen.getByText('您的微信充值订单')).toBeVisible()
  expect(screen.getByText('H-ONE')).toBeVisible()
  expect(screen.queryByRole('button', { name: '加载更多' })).toBeNull()
})
