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
// ============================================================================
// Wischoicer WeChat Native wallet recharge — pure browser-side logic
// ============================================================================
//
// Browser-safe mirror of the WIS-547 contract / WIS-550 wallet façade
// (`POST/GET /api/wallet/recharges*`). The new-api wallet backend is the single
// authority on amount tiers, ownership and status; this module only:
//   - mirrors the six server tiers (¥10–¥500) for quick-pick rendering, plus
//     the unified whole-yuan bounds (¥1–¥100000) and the fail-closed
//     capability-driven channel selector (#244) that decides which chain —
//     unified or explicit legacy compat — an order may be placed on,
//   - maps the backend order status string to a small user-facing phase,
//   - mints/persists the per-order clientRequestId idempotency key so retries
//     and page refreshes never create a duplicate order,
//   - projects ONLY browser-safe fields off any API response (defense in depth:
//     quota / token / internal error codes / service names are dropped here and
//     can never reach the UI, even if a downstream ever leaked them),
//   - reads the authoritative payAmountCents / discountBasisPoints frozen on
//     the order response; never derives a payment amount from a discount.
//
// This file is dependency-free so it can be unit-tested directly with Bun.

/** Six quick-pick RMB tiers in cents (¥10 / ¥20 / ¥50 / ¥100 / ¥200 / ¥500).
 * #125: on the unified posture these are quick-fill shortcuts only — the user
 * may enter any whole yuan amount within the unified bounds below. On the
 * legacy posture (capability probe says the unified façade is off) the same
 * six buttons order directly, matching the pre-#125 interaction. UI mirror of
 * the server whitelist (`common.WischoicerRechargeAllowedAmountCents`); the
 * server still enforces it. ¥1 (100 cents) is a server-side test-only path and
 * is intentionally absent. */
export const WISCHOICER_RECHARGE_TIERS_CENTS = [
  1000, 2000, 5000, 10000, 20000, 50000,
] as const
/** Legacy-posture tier edges in cents (¥10–¥500): the honest copy bounds while
 * the unified façade is unavailable. */
export const WISCHOICER_RECHARGE_MIN_CENTS = 1000
export const WISCHOICER_RECHARGE_MAX_CENTS = 50000

/** Unified-checkout amount bounds in cents (mirror of the server's
 * `IsUnifiedRechargeQuantityAllowed`, #116 Q14=A): any whole yuan from ¥1 to
 * ¥100000. The server authoritatively enforces these; this check is the UI
 * guard so an out-of-range entry never leaves the browser. */
export const WISCHOICER_UNIFIED_MIN_CENTS = 100
export const WISCHOICER_UNIFIED_MAX_CENTS = 10_000_000

/** Whether an amount (in cents) is a valid unified-checkout recharge: a whole
 * yuan (no decimals, no fractional yuan) between ¥1 and ¥100000 inclusive. */
export function isWischoicerUnifiedAmountCents(amountCents: number): boolean {
  return (
    Number.isInteger(amountCents) &&
    amountCents >= WISCHOICER_UNIFIED_MIN_CENTS &&
    amountCents <= WISCHOICER_UNIFIED_MAX_CENTS &&
    amountCents % 100 === 0
  )
}

/** Backend order status strings. Legacy Token-A façade projects the five
 * `PENDING_PAYMENT`-family values; the unified-checkout façade (#125) projects
 * billing's 12-value `aggregateStatus` enum. Both vocabularies map into the
 * same small user-facing phase below. */
export const WischoicerRechargeStatus = {
  PendingPayment: 'PENDING_PAYMENT',
  Crediting: 'CREDITING',
  Success: 'SUCCESS',
  Closed: 'CLOSED',
  CreditFailed: 'CREDIT_FAILED',
} as const

/** Unified-checkout `aggregateStatus` enum (#101/#125; billing §D.2). */
export const WischoicerUnifiedRechargeStatus = {
  PendingPay: 'PENDING_PAY',
  Closed: 'CLOSED',
  PaymentSuccessFulfilling: 'PAYMENT_SUCCESS_FULFILLING',
  Fulfilling: 'FULFILLING',
  Completed: 'COMPLETED',
  PaymentException: 'PAYMENT_EXCEPTION',
  FulfillingRetrying: 'FULFILLING_RETRYING',
  AwaitingManualRefund: 'AWAITING_MANUAL_REFUND',
  RefundFencing: 'REFUND_FENCING',
  RefundVerifying: 'REFUND_VERIFYING',
  RefundBlockedReview: 'REFUND_BLOCKED_REVIEW',
  Refunded: 'REFUNDED',
} as const

export type WischoicerRechargeStatusValue =
  (typeof WischoicerRechargeStatus)[keyof typeof WischoicerRechargeStatus]

/** Small, stable user-facing phase the UI branches on. Unknown backend values
 * collapse to `'unknown'` and are treated as "still processing, keep polling"
 * with a neutral label — never as success or failure. `refunded` is a terminal
 * phase only the unified checkout can reach (money went back to WeChat). */
export type WischoicerRechargePhase =
  | 'pending_payment'
  | 'crediting'
  | 'success'
  | 'closed'
  | 'credit_failed'
  | 'refunded'
  | 'unknown'

export function getWischoicerRechargePhase(
  status: string | undefined | null
): WischoicerRechargePhase {
  switch (status) {
    case WischoicerRechargeStatus.PendingPayment:
    case WischoicerUnifiedRechargeStatus.PendingPay:
      return 'pending_payment'
    case WischoicerRechargeStatus.Crediting:
    case WischoicerUnifiedRechargeStatus.PaymentSuccessFulfilling:
    case WischoicerUnifiedRechargeStatus.Fulfilling:
    case WischoicerUnifiedRechargeStatus.FulfillingRetrying:
      return 'crediting'
    case WischoicerRechargeStatus.Success:
    case WischoicerUnifiedRechargeStatus.Completed:
      return 'success'
    case WischoicerRechargeStatus.Closed:
    case WischoicerUnifiedRechargeStatus.Closed:
      return 'closed'
    case WischoicerRechargeStatus.CreditFailed:
    case WischoicerUnifiedRechargeStatus.PaymentException:
      return 'credit_failed'
    case WischoicerUnifiedRechargeStatus.Refunded:
      return 'refunded'
    default:
      // Refund-in-flight states (AWAITING_MANUAL_REFUND / REFUND_FENCING /
      // REFUND_VERIFYING / REFUND_BLOCKED_REVIEW) are still moving — keep
      // polling under the neutral phase instead of faking a terminal answer.
      return 'unknown'
  }
}

/** Terminal phases: no further transitions expected, stop polling. */
export function isWischoicerRechargeTerminal(
  phase: WischoicerRechargePhase
): boolean {
  return (
    phase === 'success' ||
    phase === 'closed' ||
    phase === 'credit_failed' ||
    phase === 'refunded'
  )
}

// ---------------------------------------------------------------------------
// Amount formatting (RMB). amountCents is always an integer — never float.
// ---------------------------------------------------------------------------

/** Format integer cents as a yuan string with two decimals, e.g. 5000 -> "50.00". */
export function formatCentsAsYuan(cents: number): string {
  if (!Number.isFinite(cents)) return '0.00'
  return (cents / 100).toFixed(2)
}

// ---------------------------------------------------------------------------
// Idempotency: stable clientRequestId + pending-order recovery
// ---------------------------------------------------------------------------

/** localStorage key holding the single in-flight pending order, so a page
 * refresh recovers it instead of placing a duplicate. */
export const WISCHOICER_PENDING_RECHARGE_KEY =
  'wischoicer_wallet_pending_recharge'

export interface PersistedPendingRecharge {
  clientRequestId: string
  amountCents: number
  /** The authenticated user this intent belongs to (same value the app sends as
   * the `New-Api-User` header). Recovery MUST NOT re-POST an intent whose uid
   * does not match the current user, or user A's leftover intent would be
   * turned into user B's order under B's session. */
  uid?: string
  /** Filled once the create-order response arrives. Absent while the response
   * is in flight — in that case mount recovery re-POSTs by clientRequestId
   * (idempotent re-fetch) ONLY for a unified intent while unified is
   * available; a legacy intent without an orderNo is kept for verification
   * and never re-POSTed (#244). */
  orderNo?: string
  /** Unix seconds — filled from the create-order response's expireTime. */
  expireTime?: number
  /** #125: true when the intent was placed on the unified-checkout façade
   * (`/api/wallet/unified-recharges`). Recovery/polling must use the matching
   * channel — a unified order is invisible to the legacy view until billing's
   * two-table adapter is enabled. Absent = legacy origin: recovery reads the
   * NEW history detail endpoint and a key-only intent is never re-POSTed
   * (#244). Written BEFORE the unified POST (a lost create response must
   * recover on the unified channel, R1 I1). */
  unified?: boolean
  /** #125 R1 (B-1): the QR code fetched for this order, persisted so a page
   * refresh keeps showing the live code instead of issuing a new one — every
   * payment-attempts call may close the previous code and burn a switch. */
  codeUrl?: string
  /** #125 R1 (B-1): the attempt sequence the persisted codeUrl belongs to. */
  attemptSeq?: number
}

/** Mint a fresh idempotency key (1–64 chars, the server's limit). One per order
 * intent: reused across retries of the SAME intent, never across different
 * amounts (a different amount with the same key is rejected as ORDER_CONFLICT). */
export function newClientRequestId(): string {
  if (
    typeof crypto !== 'undefined' &&
    typeof crypto.randomUUID === 'function'
  ) {
    return crypto.randomUUID()
  }
  // Fallback when crypto.randomUUID is unavailable. Good enough as an
  // idempotency key (high-entropy, monotonic-ish); not used for secrets.
  return `rc-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`
}

function safeLocalStorage(): Storage | null {
  try {
    const g = globalThis as {
      localStorage?: Storage
      window?: { localStorage?: Storage }
    }
    // Prefer the global (the standard browser location, and an assignable slot
    // under test runners); fall back to window.localStorage for completeness.
    if (g.localStorage) return g.localStorage
    if (g.window?.localStorage) return g.window.localStorage
  } catch {
    /* localStorage may throw in private mode / sandboxed contexts */
  }
  return null
}

/** Read the persisted in-flight intent, or null if none / corrupt. Only
 * `clientRequestId` + `amountCents` are required; `orderNo` / `expireTime` are
 * absent until the create-order response arrives. */
export function readPendingRecharge(): PersistedPendingRecharge | null {
  const ls = safeLocalStorage()
  if (!ls) return null
  let raw: string | null = null
  try {
    raw = ls.getItem(WISCHOICER_PENDING_RECHARGE_KEY)
  } catch {
    return null
  }
  if (!raw) return null
  try {
    const parsed = JSON.parse(raw) as Record<string, unknown>
    if (
      typeof parsed.clientRequestId === 'string' &&
      parsed.clientRequestId.length > 0 &&
      typeof parsed.amountCents === 'number'
    ) {
      const out: PersistedPendingRecharge = {
        clientRequestId: parsed.clientRequestId,
        amountCents: parsed.amountCents,
      }
      if (typeof parsed.uid === 'string' && parsed.uid.length > 0) {
        out.uid = parsed.uid
      }
      if (typeof parsed.orderNo === 'string' && parsed.orderNo.length > 0) {
        out.orderNo = parsed.orderNo
      }
      if (typeof parsed.expireTime === 'number') {
        out.expireTime = parsed.expireTime
      }
      if (parsed.unified === true) {
        out.unified = true
      }
      if (typeof parsed.codeUrl === 'string' && parsed.codeUrl.length > 0) {
        out.codeUrl = parsed.codeUrl
      }
      if (typeof parsed.attemptSeq === 'number' && Number.isFinite(parsed.attemptSeq)) {
        out.attemptSeq = parsed.attemptSeq
      }
      return out
    }
  } catch {
    /* corrupt JSON — treat as absent */
  }
  return null
}

/** Persist the in-flight intent so refresh/retry can recover it. The intent is
 * written BEFORE the create POST (with just clientRequestId + amountCents) and
 * upgraded with orderNo / expireTime once the response arrives. Silent on
 * failure (storage unavailable). */
export function writePendingRecharge(order: PersistedPendingRecharge): void {
  const ls = safeLocalStorage()
  if (!ls) return
  try {
    const payload: Record<string, unknown> = {
      clientRequestId: order.clientRequestId,
      amountCents: order.amountCents,
    }
    if (order.uid) {
      payload.uid = order.uid
    }
    if (order.orderNo) {
      payload.orderNo = order.orderNo
    }
    if (typeof order.expireTime === 'number') {
      payload.expireTime = order.expireTime
    }
    if (order.unified === true) {
      payload.unified = true
    }
    if (order.codeUrl) {
      payload.codeUrl = order.codeUrl
    }
    if (typeof order.attemptSeq === 'number' && Number.isFinite(order.attemptSeq)) {
      payload.attemptSeq = order.attemptSeq
    }
    ls.setItem(WISCHOICER_PENDING_RECHARGE_KEY, JSON.stringify(payload))
  } catch {
    /* ignore quota / private mode */
  }
}

/** Clear the persisted in-flight intent (on terminal success / close / cancel). */
export function clearPendingRecharge(): void {
  const ls = safeLocalStorage()
  if (!ls) return
  try {
    ls.removeItem(WISCHOICER_PENDING_RECHARGE_KEY)
  } catch {
    /* ignore */
  }
}

// ---------------------------------------------------------------------------
// Ordering capabilities (#244) — the fail-closed channel selector
//
// The server reports the ordering posture explicitly via the read-only
// session route GET /api/wallet/recharge-capabilities:
//   unifiedAvailable = W && U, legacyAvailable = W && K
// (W = wallet façade mounted, U = unified switch, K = legacy compat switch).
// The browser keeps NO client-side cache of this answer — every mount
// re-probes, and anything the probe cannot confirm (missing endpoint, 404 /
// 5xx / timeout, malformed body) means NO order may be created and the
// legacy POST is never attempted.
// ---------------------------------------------------------------------------

/** Server-reported ordering capabilities (#244). */
export interface WischoicerRechargeCapabilities {
  unifiedAvailable: boolean
  legacyAvailable: boolean
}

/** Project the capabilities HTTP response down to the two flags. Returns null
 * unless the endpoint answered 200 with a success envelope carrying both
 * booleans — an unknown probe is fail-closed, never "assume unified". */
export function toSafeRechargeCapabilities(
  status: number,
  payload: unknown
): WischoicerRechargeCapabilities | null {
  if (status !== 200) return null
  const o = (payload ?? {}) as Record<string, unknown>
  if (o.success !== true) return null
  const data = (o.data ?? null) as Record<string, unknown> | null
  if (!data) return null
  const unified = data.unifiedAvailable
  const legacy = data.legacyAvailable
  if (typeof unified !== 'boolean' || typeof legacy !== 'boolean') return null
  return { unifiedAvailable: unified, legacyAvailable: legacy }
}

/** The chain a NEW order may be placed on. */
export type WischoicerOrderChannel = 'unified' | 'legacy'

/** Fail-closed channel selection for a NEW order (#244). Unified first
 * whenever the server says it is available; a new LEGACY order exists only in
 * the explicit compat mode (unified off AND legacy on). Capabilities unknown
 * or both chains off → null: no order is created, and the legacy POST is
 * never attempted as a fallback. */
export function resolveWischoicerOrderChannel(
  capabilities: WischoicerRechargeCapabilities | null
): WischoicerOrderChannel | null {
  if (!capabilities) return null
  if (capabilities.unifiedAvailable) return 'unified'
  if (capabilities.legacyAvailable) return 'legacy'
  return null
}

/** Whether a persisted intent's idempotency key may be reused for a create
 * attempt on the given channel (#244). A key-only LEGACY intent is never
 * re-POSTed — no legacy replay, and never re-routed onto the unified chain;
 * a UNIFIED intent may re-post with the same key only on the unified chain.
 * On the legacy compat chain an intent whose orderNo is already known may be
 * idempotently re-fetched (the server returns the original order). */
export function canReuseIntentKey(
  intent: PersistedPendingRecharge,
  amountCents: number,
  channel: WischoicerOrderChannel
): boolean {
  if (intent.amountCents !== amountCents) return false
  if (channel === 'unified') return intent.unified === true
  return Boolean(intent.orderNo) && intent.unified !== true
}

// ---------------------------------------------------------------------------
// Intent decisions (pure) — the core idempotency / recovery invariants
// ---------------------------------------------------------------------------

/** localStorage key the app stores the authenticated user id under — the same
 * value sent as the `New-Api-User` request header, so it matches the identity
 * the wallet façade derives from UserAuth. */
const WISCHOICER_USER_ID_STORAGE_KEY = 'uid'

/** Read the current authenticated user id, or null if absent/unreadable. */
export function getCurrentWischoicerUserId(): string | null {
  const ls = safeLocalStorage()
  if (!ls) return null
  try {
    const uid = ls.getItem(WISCHOICER_USER_ID_STORAGE_KEY)
    return uid && uid.length > 0 ? uid : null
  } catch {
    return null
  }
}

/** Whether a persisted intent belongs to the given user. An intent with no
 * recorded uid (e.g. written before this guard existed) or a null current uid
 * never matches — so a stale or foreign intent is never reused or re-POSTed. */
export function isIntentForUser(
  intent: PersistedPendingRecharge | null,
  uid: string | null
): boolean {
  if (!intent || !uid) return false
  return intent.uid === uid
}

export interface CreateIntentDecision {
  clientRequestId: string
  /** true when an in-flight intent for the SAME amount is being reused, so the
   * server returns the original order instead of creating a duplicate (the
   * invariant that survives a dropped create response). */
  reused: boolean
}

/** Decide which clientRequestId to use for a create attempt on the given
 * channel. The same intent (same amount, result unknown) MUST reuse the
 * persisted idempotency key — that is what stops a retry / page refresh from
 * creating a duplicate order when the first response was lost. #244: what
 * counts as reusable depends on the channel (see `canReuseIntentKey`) — a
 * key-only LEGACY intent is never replayed or re-routed, so it always starts
 * a fresh key. Pure on purpose: this decision is the thing the tests lock
 * down. */
export function resolveCreateIntent(
  persisted: PersistedPendingRecharge | null,
  amountCents: number,
  channel: WischoicerOrderChannel
): CreateIntentDecision {
  if (persisted && canReuseIntentKey(persisted, amountCents, channel)) {
    return { clientRequestId: persisted.clientRequestId, reused: true }
  }
  return { clientRequestId: newClientRequestId(), reused: false }
}

/** How to recover an in-flight intent on mount (#244). With the orderNo known
 * the order is GETted on its own channel: a unified order through the unified
 * façade, a legacy-origin order through the NEW history detail endpoint (the
 * legacy GET no longer exists). A key-only intent (create response lost) is
 * re-POSTed ONLY on the unified chain while the server reports unified
 * available; a key-only LEGACY intent is never re-POSTed on any chain — it
 * stays persisted for authorized verification and the UI shows a safe
 * "pending verification" notice. Pure on purpose: this decision is what the
 * tests lock down. */
export type RecoveryAction =
  | 'none'
  | 'get-history'
  | 'get-unified'
  | 'repost-unified'
  | 'pending-verification'

export function resolveRecoveryAction(
  persisted: PersistedPendingRecharge | null,
  capabilities: WischoicerRechargeCapabilities | null
): RecoveryAction {
  if (!persisted) return 'none'
  if (persisted.orderNo) {
    return persisted.unified === true ? 'get-unified' : 'get-history'
  }
  if (persisted.unified === true && capabilities?.unifiedAvailable) {
    return 'repost-unified'
  }
  return 'pending-verification'
}

// ---------------------------------------------------------------------------
// Countdown / expiry (expireTime is Unix seconds from the wallet façade)
// ---------------------------------------------------------------------------

export interface CountdownState {
  remainingSeconds: number
  expired: boolean
}

/** Compute remaining seconds and whether the order window has elapsed. */
export function getCountdown(
  expireTimeSeconds: number,
  nowSeconds: number
): CountdownState {
  if (!Number.isFinite(expireTimeSeconds) || !Number.isFinite(nowSeconds)) {
    return { remainingSeconds: 0, expired: true }
  }
  const remaining = Math.max(0, Math.floor(expireTimeSeconds - nowSeconds))
  return { remainingSeconds: remaining, expired: remaining <= 0 }
}

/** Format a positive second count as `MM:SS`. */
export function formatCountdown(totalSeconds: number): string {
  const s = Math.max(0, Math.floor(totalSeconds))
  const minutes = Math.floor(s / 60)
  const seconds = s % 60
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${pad(minutes)}:${pad(seconds)}`
}

// ---------------------------------------------------------------------------
// Safe projection: the only fields the browser may ever render
// ---------------------------------------------------------------------------

/** Browser-safe recharge view. Mirrors the WIS-550 `walletRechargeView`:
 * amount / orderNo / status / codeUrl / expireTime (+ optional paidTime for
 * forward compatibility if the façade exposes it). Never carries quota, token,
 * internal error codes or service names. */
export interface WischoicerWalletRechargeView {
  orderNo: string
  amountCents: number
  currency: string
  status: string
  codeUrl?: string
  expireTime?: number
  paidTime?: number
  /** 订单真实创建时间（Unix 秒，#99）。充值记录一律按它显示创建时间；
   * 未支付关闭单也有时间，二维码过期时间绝不冒充创建时间。 */
  createTime?: number
  /** 服务端冻结的权威实付（人民币分）；缺省时按充值金额显示。 */
  payAmountCents?: number
  /** 服务端冻结的折扣基点（10000 = 无折扣）；只供展示，不用于计算实付。 */
  discountBasisPoints?: number
}

/** Project an arbitrary API payload down to browser-safe fields. Any extra key
 * the backend might ever return (quota, token, internal code, service name) is
 * dropped here and can never flow into the UI. */
export function toSafeRechargeView(raw: unknown): WischoicerWalletRechargeView {
  const o = (raw ?? {}) as Record<string, unknown>
  const view: WischoicerWalletRechargeView = {
    orderNo: typeof o.orderNo === 'string' ? o.orderNo : '',
    amountCents: typeof o.amountCents === 'number' ? o.amountCents : 0,
    currency: typeof o.currency === 'string' ? o.currency : 'CNY',
    status: typeof o.status === 'string' ? o.status : '',
  }
  if (typeof o.codeUrl === 'string' && o.codeUrl.length > 0) {
    view.codeUrl = o.codeUrl
  }
  if (typeof o.expireTime === 'number') {
    view.expireTime = o.expireTime
  }
  if (typeof o.paidTime === 'number') {
    view.paidTime = o.paidTime
  }
  if (typeof o.createTime === 'number' && Number.isFinite(o.createTime)) {
    view.createTime = o.createTime
  }
  // 权威实付与折扣：只投影服务端订单响应里的字段，浏览器绝不自行推算折扣。
  if (typeof o.payAmountCents === 'number' && Number.isFinite(o.payAmountCents)) {
    view.payAmountCents = o.payAmountCents
  }
  if (typeof o.discountBasisPoints === 'number' && Number.isFinite(o.discountBasisPoints)) {
    view.discountBasisPoints = o.discountBasisPoints
  }
  return view
}

/** Project a whole history page through `toSafeRechargeView`, so the list path
 * gets the same defense in depth as the create/get path — a leaked quota / token
 * / internal field in any item is dropped before it reaches state. */
export function toSafeRechargeList(
  items: unknown
): WischoicerWalletRechargeView[] {
  if (!Array.isArray(items)) return []
  return items.map((item) => toSafeRechargeView(item))
}

/** Known safe keys — used by tests to assert no internal field ever leaks. */
export const SAFE_RECHARGE_VIEW_KEYS = [
  'orderNo',
  'amountCents',
  'currency',
  'status',
  'codeUrl',
  'expireTime',
  'paidTime',
  'createTime',
  'payAmountCents',
  'discountBasisPoints',
] as const

// ---------------------------------------------------------------------------
// New recharge-history endpoints (#244) — GET /api/wallet/recharge-history*
//
// The legacy order list/detail routes are removed by default (compat switch
// K off), so both the history dialog and legacy-origin order recovery read
// these. The response carries the same browser-safe whitelist as the old
// legacy view; `codeUrl` appears in DETAIL responses only, for a still-valid
// legacy pending order. HTTP 400 means the opaque cursor is bad / expired /
// the scope changed; HTTP 503 means billing is temporarily unavailable —
// never an empty "no records".
// ---------------------------------------------------------------------------

/** Discriminated outcome of a history LIST call. */
export type WischoicerHistoryPageResult =
  | { kind: 'page'; items: WischoicerWalletRechargeView[]; nextCursor: string }
  | { kind: 'invalidCursor' }
  | { kind: 'unavailable' }
  | { kind: 'error' }

/** Project a history-list HTTP response. Every item passes through the same
 * safe view as create/get, so a leaked internal field can never reach state.
 * A 200 envelope without usable data is an unknown shape, not an empty page. */
export function parseWischoicerHistoryPage(
  status: number,
  payload: unknown
): WischoicerHistoryPageResult {
  if (status === 200) {
    const o = (payload ?? {}) as Record<string, unknown>
    const data = (o.data ?? null) as Record<string, unknown> | null
    if (o.success === true && data) {
      return {
        kind: 'page',
        items: toSafeRechargeList(data.items),
        nextCursor: typeof data.nextCursor === 'string' ? data.nextCursor : '',
      }
    }
    return { kind: 'error' }
  }
  // 400 INVALID_ARGUMENT: bad / expired cursor or scope changed — the caller
  // restarts from the first page. 503 UPSTREAM_UNAVAILABLE: a safe
  // "temporarily unavailable" state, never an empty list.
  if (status === 400) return { kind: 'invalidCursor' }
  if (status === 503) return { kind: 'unavailable' }
  return { kind: 'error' }
}

/** Discriminated outcome of a history DETAIL call. */
export type WischoicerHistoryDetailResult =
  | { kind: 'order'; order: WischoicerWalletRechargeView }
  | { kind: 'notFound' }
  | { kind: 'unavailable' }
  | { kind: 'error' }

/** Project a history-detail HTTP response (#244). 404 ORDER_NOT_FOUND is
 * definitive (absent or not yours); 503 and everything else are transient —
 * callers must keep a recovery intent persisted instead of dropping it. */
export function parseWischoicerHistoryDetail(
  status: number,
  payload: unknown
): WischoicerHistoryDetailResult {
  if (status === 200) {
    const o = (payload ?? {}) as Record<string, unknown>
    const data = o.data ?? null
    if (o.success === true && data) {
      const order = toSafeRechargeView(data)
      if (order.orderNo) return { kind: 'order', order }
    }
    return { kind: 'error' }
  }
  if (status === 404) return { kind: 'notFound' }
  if (status === 503) return { kind: 'unavailable' }
  return { kind: 'error' }
}

// ---------------------------------------------------------------------------
// Read-only promotion config (#98)
// ---------------------------------------------------------------------------

/** 只读活动配置的安全投影（GET /api/wallet/recharges/promotion）。
 * 10000 基点 = 无活动。绝不含 quota、内部状态码、服务名或 token。 */
export interface WischoicerRechargePromotion {
  currency: string
  campaignName?: string
  discountBasisPoints: number
  startAt?: number
  endAt?: number
  active: boolean
}

export const SAFE_PROMOTION_KEYS = [
  'currency',
  'campaignName',
  'discountBasisPoints',
  'startAt',
  'endAt',
  'active',
] as const

/** Project an arbitrary promotion payload down to display-safe fields.
 * Returns null when the config is invalid (missing / out-of-range discount
 * basis points): that is an unreadable price, never "no promotion" — callers
 * must disable ordering instead of assuming full price. */
export function toSafePromotion(raw: unknown): WischoicerRechargePromotion | null {
  const o = (raw ?? {}) as Record<string, unknown>
  const basisPoints = o.discountBasisPoints
  if (
    typeof basisPoints !== 'number' ||
    !Number.isFinite(basisPoints) ||
    basisPoints < 5000 ||
    basisPoints > 10000
  ) {
    return null
  }
  const view: WischoicerRechargePromotion = {
    currency: typeof o.currency === 'string' ? o.currency : 'CNY',
    discountBasisPoints: basisPoints,
    active: o.active === true && basisPoints !== 10000,
  }
  if (typeof o.campaignName === 'string' && o.campaignName.length > 0) {
    view.campaignName = o.campaignName
  }
  if (typeof o.startAt === 'number' && Number.isFinite(o.startAt)) {
    view.startAt = o.startAt
  }
  if (typeof o.endAt === 'number' && Number.isFinite(o.endAt)) {
    view.endAt = o.endAt
  }
  return view
}

/** 权威实付：只取订单响应的 payAmountCents，缺省回退到充值面值。
 * 绝不拿 discountBasisPoints 或活动配置在前端折算。 */
export function authoritativePayAmountCents(
  order: WischoicerWalletRechargeView
): number {
  return typeof order.payAmountCents === 'number' &&
    Number.isFinite(order.payAmountCents) &&
    order.payAmountCents > 0
    ? order.payAmountCents
    : order.amountCents
}

/** 本次节省 = 充值面值 - 权威实付；无折扣时为 0（不显示节省字样）。 */
export function rechargeSavingsCents(
  order: WischoicerWalletRechargeView
): number {
  return Math.max(0, order.amountCents - authoritativePayAmountCents(order))
}

// ---------------------------------------------------------------------------
// Payment attempt result (#125) — the unified checkout fetches its QR code via
// POST /api/wallet/unified-recharges/:orderNo/payment-attempts (first code and
// re-code share the §E.4 switch entry; each call may advance a real switch).
// ---------------------------------------------------------------------------

/** Discriminated outcome of a payment-attempt call. `switching` carries the
 * server's own backoff (seconds) so retries stay throttled honestly. */
export type WischoicerPaymentAttemptResult =
  | {
      kind: 'code'
      codeUrl: string
      attemptSeq?: number
      expireTime?: number
      payAmountCents?: number
    }
  | { kind: 'alreadyPaid'; status?: string }
  | { kind: 'switching'; retryAfterSeconds: number }
  | { kind: 'expired' }
  | { kind: 'notPayable' }
  | { kind: 'notFound' }
  | { kind: 'error' }

/** Project an HTTP response down to the discriminated attempt outcome. Only
 * fields the browser may render survive; internal codes other than the four
 * documented switch-protocol codes never surface as anything but a generic
 * error. */
export function parseWischoicerPaymentAttempt(
  status: number,
  payload: unknown
): WischoicerPaymentAttemptResult {
  const o = (payload ?? {}) as Record<string, unknown>
  const code = typeof o.code === 'string' ? o.code : ''
  if (status === 201) {
    if (typeof o.codeUrl === 'string' && o.codeUrl.length > 0) {
      const out: WischoicerPaymentAttemptResult & { kind: 'code' } = {
        kind: 'code',
        codeUrl: o.codeUrl,
      }
      if (typeof o.attemptSeq === 'number' && Number.isFinite(o.attemptSeq)) {
        out.attemptSeq = o.attemptSeq
      }
      if (typeof o.expireTime === 'number' && Number.isFinite(o.expireTime)) {
        out.expireTime = o.expireTime
      }
      if (
        typeof o.payAmountCents === 'number' &&
        Number.isFinite(o.payAmountCents)
      ) {
        out.payAmountCents = o.payAmountCents
      }
      return out
    }
    // A 201 without a code is an unknown outcome — never render an empty QR.
    return { kind: 'error' }
  }
  if (status === 200 && o.orderAlreadyPaid === true) {
    return {
      kind: 'alreadyPaid',
      status: typeof o.status === 'string' ? o.status : undefined,
    }
  }
  if (status === 409) {
    if (code === 'ATTEMPT_SWITCH_IN_PROGRESS') {
      const retryAfter =
        typeof o.retryAfter === 'number' && Number.isFinite(o.retryAfter)
          ? o.retryAfter
          : 0
      return { kind: 'switching', retryAfterSeconds: Math.max(0, retryAfter) }
    }
    if (code === 'ORDER_EXPIRED') return { kind: 'expired' }
    if (code === 'PAY_ORDER_NOT_PAYABLE') return { kind: 'notPayable' }
  }
  if (status === 404) return { kind: 'notFound' }
  return { kind: 'error' }
}
