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
import axios, { type AxiosResponse } from 'axios'

import { api } from '@/lib/api'

import type {
  RedemptionRequest,
  PaymentRequest,
  AmountRequest,
  AffiliateTransferRequest,
  ApiResponse,
  TopupInfoResponse,
  RedemptionResponse,
  AmountResponse,
  PaymentResponse,
  StripePaymentResponse,
  AffiliateCodeResponse,
  AffiliateTransferResponse,
  BillingHistoryResponse,
  CompleteOrderRequest,
  CreemPaymentRequest,
  CreemPaymentResponse,
  WaffoPaymentRequest,
  WaffoPaymentResponse,
  WaffoPancakePaymentRequest,
  WaffoPancakePaymentResponse,
  WischoicerCreateRechargeRequest,
  WischoicerRechargeResponse,
  WischoicerRechargeListResponse,
  WischoicerRechargePromotionResponse,
} from './types'

// ============================================================================
// Wallet API Functions
// ============================================================================

/**
 * Check if API response is successful
 */
export function isApiSuccess(response: ApiResponse): boolean {
  return response.success === true || response.message === 'success'
}

/**
 * Get topup configuration info
 */
export async function getTopupInfo(): Promise<TopupInfoResponse> {
  const res = await api.get('/api/user/topup/info')
  return res.data
}

/**
 * Redeem a topup code
 */
export async function redeemTopupCode(
  request: RedemptionRequest
): Promise<RedemptionResponse> {
  const res = await api.post('/api/user/topup', request)
  return res.data
}

/**
 * Calculate payment amount for regular payment
 */
export async function calculateAmount(
  request: AmountRequest
): Promise<AmountResponse> {
  const res = await api.post('/api/user/amount', request, {
    skipBusinessError: true,
  } as Record<string, unknown>)
  return res.data
}

/**
 * Calculate payment amount for Stripe payment
 */
export async function calculateStripeAmount(
  request: AmountRequest
): Promise<AmountResponse> {
  const res = await api.post('/api/user/stripe/amount', request, {
    skipBusinessError: true,
  } as Record<string, unknown>)
  return res.data
}

/**
 * Calculate payment amount for Waffo payment
 */
export async function calculateWaffoAmount(
  request: AmountRequest
): Promise<AmountResponse> {
  const res = await api.post('/api/user/waffo/amount', request, {
    skipBusinessError: true,
  } as Record<string, unknown>)
  return res.data
}

/**
 * Request regular payment
 */
export async function requestPayment(
  request: PaymentRequest
): Promise<PaymentResponse> {
  const res = await api.post('/api/user/pay', request, {
    skipBusinessError: true,
  } as Record<string, unknown>)
  return {
    ...res.data,
    url: res.data.url || (res as unknown as { url?: string }).url,
  }
}

/**
 * Request Stripe payment
 */
export async function requestStripePayment(
  request: PaymentRequest
): Promise<StripePaymentResponse> {
  const res = await api.post('/api/user/stripe/pay', request, {
    skipBusinessError: true,
  } as Record<string, unknown>)
  return res.data
}

/**
 * Request Creem payment
 */
export async function requestCreemPayment(
  request: CreemPaymentRequest
): Promise<CreemPaymentResponse> {
  const res = await api.post('/api/user/creem/pay', request, {
    skipBusinessError: true,
  } as Record<string, unknown>)
  return res.data
}

/**
 * Request Waffo payment
 */
export async function requestWaffoPayment(
  request: WaffoPaymentRequest
): Promise<WaffoPaymentResponse> {
  const res = await api.post('/api/user/waffo/pay', request, {
    skipBusinessError: true,
  } as Record<string, unknown>)
  return res.data
}

/**
 * Calculate payment amount for Waffo Pancake payment
 */
export async function calculateWaffoPancakeAmount(
  request: AmountRequest
): Promise<AmountResponse> {
  const res = await api.post('/api/user/waffo-pancake/amount', request, {
    skipBusinessError: true,
  } as Record<string, unknown>)
  return res.data
}

/**
 * Request Waffo Pancake payment
 */
export async function requestWaffoPancakePayment(
  request: WaffoPancakePaymentRequest
): Promise<WaffoPancakePaymentResponse> {
  const res = await api.post('/api/user/waffo-pancake/pay', request, {
    skipBusinessError: true,
  } as Record<string, unknown>)
  return res.data
}

/**
 * Get affiliate code
 */
export async function getAffiliateCode(): Promise<AffiliateCodeResponse> {
  const res = await api.get('/api/user/aff')
  return res.data
}

/**
 * Transfer affiliate quota to balance
 */
export async function transferAffiliateQuota(
  request: AffiliateTransferRequest
): Promise<AffiliateTransferResponse> {
  const res = await api.post('/api/user/aff_transfer', request)
  return res.data
}

/**
 * Get billing history for current user
 */
export async function getUserBillingHistory(
  page: number,
  pageSize: number,
  keyword?: string
): Promise<ApiResponse<BillingHistoryResponse>> {
  const params = new URLSearchParams({
    p: page.toString(),
    page_size: pageSize.toString(),
  })
  if (keyword) {
    params.append('keyword', keyword)
  }
  const res = await api.get(`/api/user/topup/self?${params.toString()}`)
  return res.data
}

/**
 * Get billing history for all users (admin only)
 */
export async function getAllBillingHistory(
  page: number,
  pageSize: number,
  keyword?: string
): Promise<ApiResponse<BillingHistoryResponse>> {
  const params = new URLSearchParams({
    p: page.toString(),
    page_size: pageSize.toString(),
  })
  if (keyword) {
    params.append('keyword', keyword)
  }
  const res = await api.get(`/api/user/topup?${params.toString()}`)
  return res.data
}

/**
 * Complete a pending order (admin only)
 */
export async function completeOrder(
  request: CompleteOrderRequest
): Promise<ApiResponse> {
  const res = await api.post('/api/user/topup/complete', request)
  return res.data
}

// ============================================================================
// Wischoicer WeChat Native wallet recharge (WIS-545 S5)
//
// These call new-api's OWN wallet UserAuth façade (`/api/wallet/recharges*`,
// WIS-550 PR#19), authenticated by the session — they never reach billing
// directly. `skipBusinessError` is set so the hook can map the server's
// already-safe user messages; polling/recovery requests pass
// `disableDuplicate` to bypass GET de-duplication.
// ============================================================================

/**
 * Create (or idempotently re-fetch) a WeChat Native recharge order.
 */
export async function createWischoicerRecharge(
  request: WischoicerCreateRechargeRequest
): Promise<WischoicerRechargeResponse> {
  const res = await api.post('/api/wallet/recharges', request, {
    skipBusinessError: true,
  } as Record<string, unknown>)
  return res.data
}

/**
 * Get a single recharge order by orderNo (ownership is enforced server-side).
 */
export async function getWischoicerRecharge(
  orderNo: string
): Promise<WischoicerRechargeResponse> {
  const res = await api.get(
    `/api/wallet/recharges/${encodeURIComponent(orderNo)}`,
    {
      skipBusinessError: true,
      disableDuplicate: true,
    } as Record<string, unknown>
  )
  return res.data
}

/**
 * List recharge order history with cursor pagination.
 */
export async function listWischoicerRecharges(
  opts: {
    cursor?: string
    limit?: number
  } = {}
): Promise<WischoicerRechargeListResponse> {
  const params = new URLSearchParams()
  if (opts.cursor) {
    params.set('cursor', opts.cursor)
  }
  params.set('limit', String(opts.limit ?? 20))
  const res = await api.get(`/api/wallet/recharges?${params.toString()}`, {
    skipBusinessError: true,
    disableDuplicate: true,
  } as Record<string, unknown>)
  return res.data
}

/**
 * Read the current recharge promotion config (read-only, fail-closed). A
 * non-success response means pricing is unavailable: callers must disable
 * ordering rather than assume a default discount.
 */
export async function getWischoicerRechargePromotion(): Promise<WischoicerRechargePromotionResponse> {
  const res = await api.get('/api/wallet/recharges/promotion', {
    skipBusinessError: true,
    skipErrorHandler: true,
    disableDuplicate: true,
  } as Record<string, unknown>)
  return res.data
}

/**
 * Probe whether the wallet recharge façade is mounted. The route is registered
 * only when Token A + the billing base URL are configured (fail-closed), so a
 * 404 here means the bridge is not yet enabled in this environment. Used to
 * gate the WeChat Native section so it never renders a broken UI; never toasts.
 */
export async function isWischoicerRechargeAvailable(): Promise<boolean> {
  try {
    const res = await api.get('/api/wallet/recharges?limit=1', {
      skipErrorHandler: true,
      skipBusinessError: true,
      disableDuplicate: true,
    } as Record<string, unknown>)
    return Boolean(res?.data?.success)
  } catch {
    return false
  }
}

// ============================================================================
// Wischoicer unified checkout (#125) — `/api/wallet/unified-recharges*`.
//
// The unified façade speaks the flat WAC protocol (no success/data envelope),
// and the hook must distinguish HTTP 404 (façade unmounted → fall back to the
// legacy six-tier chain) from business errors. So these calls resolve BOTH
// success and failure into a plain {status, body} result instead of throwing.
// ============================================================================

/** A resolved (never-thrown) unified-façade response. */
export interface WischoicerUnifiedCall {
  status: number
  body: Record<string, unknown> | undefined
}

/** Resolve an axios call into a plain {status, body}: 2xx keeps the parsed
 * body, any HTTP error resolves with its status + error body (the flat WAC
 * {code, message[, retryAfter]}), and only a non-HTTP failure rejects. */
async function callWischoicerUnified(
  request: () => Promise<AxiosResponse>
): Promise<WischoicerUnifiedCall> {
  try {
    const res = await request()
    return {
      status: res.status,
      body: (res.data ?? {}) as Record<string, unknown>,
    }
  } catch (error) {
    if (axios.isAxiosError(error)) {
      return {
        status: error.response?.status ?? 0,
        body: error.response?.data as Record<string, unknown> | undefined,
      }
    }
    throw error
  }
}

/**
 * Create (or idempotently re-fetch) a unified-checkout recharge order. 201 =
 * order resource object; 404 = façade unmounted (caller falls back to legacy).
 */
export async function createWischoicerUnifiedRecharge(
  request: WischoicerCreateRechargeRequest
): Promise<WischoicerUnifiedCall> {
  return callWischoicerUnified(() =>
    api.post('/api/wallet/unified-recharges', request, {
      skipBusinessError: true,
      skipErrorHandler: true,
    } as Record<string, unknown>)
  )
}

/**
 * Get a unified-checkout order by orderNo (ownership enforced server-side).
 */
export async function getWischoicerUnifiedRecharge(
  orderNo: string
): Promise<WischoicerUnifiedCall> {
  return callWischoicerUnified(() =>
    api.get(
      `/api/wallet/unified-recharges/${encodeURIComponent(orderNo)}`,
      {
        skipBusinessError: true,
        skipErrorHandler: true,
        disableDuplicate: true,
      } as Record<string, unknown>
    )
  )
}

/**
 * First code / re-code entry (§E.4): POST …/payment-attempts. 201 = new QR
 * code; 200 = order already paid; 409 = switch-in-progress / expired /
 * not-payable (body carries the protocol code + retryAfter).
 */
export async function createWischoicerUnifiedPaymentAttempt(
  orderNo: string
): Promise<WischoicerUnifiedCall> {
  return callWischoicerUnified(() =>
    api.post(
      `/api/wallet/unified-recharges/${encodeURIComponent(orderNo)}/payment-attempts`,
      {},
      {
        skipBusinessError: true,
        skipErrorHandler: true,
        disableDuplicate: true,
      } as Record<string, unknown>
    )
  )
}
