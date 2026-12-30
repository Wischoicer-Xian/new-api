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
// These call new-api's OWN wallet UserAuth façade, authenticated by the
// session — they never reach billing directly. `skipBusinessError` is set so
// the hook can map the server's already-safe user messages; polling/recovery
// requests pass `disableDuplicate` to bypass GET de-duplication.
//
// #244: the legacy order routes (POST/GET /api/wallet/recharges,
// GET /api/wallet/recharges/:orderNo) are REMOVED by default (server switch
// WISCHOICER_LEGACY_ORDER_ROUTES_ENABLED, default OFF). The legacy POST stays
// here ONLY for the explicit compat mode the capabilities endpoint reports
// (unifiedAvailable:false + legacyAvailable:true); listing and detail reads
// go through the new read-only recharge-history routes below.
//
// Every call in this section resolves {status, body} (`callWischoicerWallet`,
// status 0 when no response arrived) and never rejects on an HTTP error: the
// hook must read the HTTP status to tell an authoritative answer (a business
// refusal, a not-found envelope) from "the service did not answer" (route
// 404, 503, timeout) — a lost answer must never be mistaken for "no order".
// ============================================================================

/**
 * Create (or idempotently re-fetch) a legacy WeChat Native recharge order.
 * #244: ONLY called in explicit legacy compat mode (capabilities report
 * unifiedAvailable:false AND legacyAvailable:true). Never a fallback.
 *
 * Resolves `{status, body}` on every HTTP outcome like the other wallet
 * calls: the caller must tell an authoritative refusal (4xx — the server
 * states no order exists under the request key) from an unknown result
 * (timeout / network / 5xx — the order may already be persisted), and the
 * HTTP status is the only carrier of that distinction on this envelope.
 * Only a non-HTTP failure rejects.
 */
export async function createWischoicerRecharge(
  request: WischoicerCreateRechargeRequest
): Promise<WischoicerWalletCall> {
  return callWischoicerWallet(() =>
    api.post('/api/wallet/recharges', request, {
      skipBusinessError: true,
      skipErrorHandler: true,
    } as Record<string, unknown>)
  )
}

/**
 * Read the recharge ordering capabilities (#244,
 * GET /api/wallet/recharge-capabilities): `unifiedAvailable` / `legacyAvailable`.
 * The hook must fail closed on anything but a 200 success envelope, so this
 * resolves {status, body} like the unified calls — it never throws on HTTP
 * error statuses. Never cached (no-store on the server; `disableDuplicate`
 * bypasses client-side GET de-duplication).
 */
export async function getWischoicerRechargeCapabilities(): Promise<WischoicerWalletCall> {
  return callWischoicerWallet(() =>
    api.get('/api/wallet/recharge-capabilities', {
      skipBusinessError: true,
      skipErrorHandler: true,
      disableDuplicate: true,
    } as Record<string, unknown>)
  )
}

/**
 * List recharge order history with opaque cursor pagination (#244,
 * GET /api/wallet/recharge-history). Only `cursor` + `limit` are ever sent —
 * the server scopes by session and rejects any other parameter. Resolves
 * {status, body} so the dialog can tell 400 (bad/expired cursor → restart from
 * the first page) and 503 (billing unavailable → safe notice, never an empty
 * list) from a real page.
 */
export async function listWischoicerRechargeHistory(
  opts: {
    cursor?: string
    limit?: number
  } = {}
): Promise<WischoicerWalletCall> {
  const params = new URLSearchParams()
  if (opts.cursor) {
    params.set('cursor', opts.cursor)
  }
  params.set('limit', String(opts.limit ?? 20))
  return callWischoicerWallet(() =>
    api.get(`/api/wallet/recharge-history?${params.toString()}`, {
      skipBusinessError: true,
      skipErrorHandler: true,
      disableDuplicate: true,
    } as Record<string, unknown>)
  )
}

/**
 * Read a single recharge order from the new history detail endpoint (#244,
 * GET /api/wallet/recharge-history/:orderNo) — the replacement for the removed
 * legacy order GET, used for legacy-origin order recovery and polling. The
 * detail carries `codeUrl` for a still-valid legacy pending order.
 */
export async function getWischoicerRechargeHistoryDetail(
  orderNo: string
): Promise<WischoicerWalletCall> {
  return callWischoicerWallet(() =>
    api.get(`/api/wallet/recharge-history/${encodeURIComponent(orderNo)}`, {
      skipBusinessError: true,
      skipErrorHandler: true,
      disableDuplicate: true,
    } as Record<string, unknown>)
  )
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

// ============================================================================
// Wischoicer unified checkout (#125) — `/api/wallet/unified-recharges*`.
//
// The unified façade speaks the flat WAC protocol (no success/data envelope),
// and the hook must distinguish HTTP 404 (façade unmounted) from business
// errors. #244: a 404 or ANY other unified failure is final — the legacy POST
// is never a fallback. So these calls resolve BOTH success and failure into a
// plain {status, body} result instead of throwing.
// ============================================================================

/** A resolved (never-thrown) wallet-façade HTTP result: 2xx keeps the parsed
 * body, any HTTP error resolves with its status + error body, and only a
 * non-HTTP failure rejects. Shared by the unified, capabilities and history
 * session routes. */
export interface WischoicerWalletCall {
  status: number
  body: Record<string, unknown> | undefined
}

/** Resolve an axios call into a plain {status, body}: 2xx keeps the parsed
 * body, any HTTP error resolves with its status + error body, and only a
 * non-HTTP failure rejects. */
async function callWischoicerWallet(
  request: () => Promise<AxiosResponse>
): Promise<WischoicerWalletCall> {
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
 * order resource object; every other status (incl. 404) is a final failure —
 * the caller never falls back to legacy (#244).
 */
export async function createWischoicerUnifiedRecharge(
  request: WischoicerCreateRechargeRequest
): Promise<WischoicerWalletCall> {
  return callWischoicerWallet(() =>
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
): Promise<WischoicerWalletCall> {
  return callWischoicerWallet(() =>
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
): Promise<WischoicerWalletCall> {
  return callWischoicerWallet(() =>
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
