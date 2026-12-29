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

/** localStorage key an in-flight intent is recovered from after a page
 * refresh, so the refresh never places a duplicate. Since #244 R3 a user's
 * intent lives in that user's own slot (`pendingRechargeStorageKey`); the bare
 * key is the single slot of the previous build — read for migration, never
 * written by this build. */
export const WISCHOICER_PENDING_RECHARGE_KEY =
  'wischoicer_wallet_pending_recharge'

/** #244 R3: the intent slot of one logged-in user. A slot per subject means an
 * account switch on a shared browser neither replays nor clears the previous
 * user's intent. */
export function pendingRechargeStorageKey(uid: string): string {
  return `${WISCHOICER_PENDING_RECHARGE_KEY}:${uid}`
}

export interface PersistedPendingRecharge {
  clientRequestId: string
  amountCents: number
  /** The logged-in user this intent belongs to (`String(AuthUser.id)`). Only
   * an intent attributed to the CURRENT user may ever be re-POSTed or cleared:
   * replaying another user's leftover intent would turn user A's
   * clientRequestId into user B's order under B's session. Absent only on
   * records of the previous build, which could not tell who wrote them — such
   * a record is read, held and left exactly where it is. */
  uid?: string
  /** Filled once the create-order response arrives. Absent while the response
   * is in flight AND after a response was lost — in both cases the create
   * result is unknown, so the key and its channel are kept and nothing may
   * overwrite the intent (#244). The only permitted request for a key-only
   * intent is the identical unified re-POST (idempotent, same key / channel /
   * amount) while the server reports unified available; a key-only LEGACY
   * intent is never re-POSTed and never re-routed. */
  orderNo?: string
  /** #244 R3: an identical request under this key was SENT again after the
   * first one (mount recovery, or the user's retry), and its result is not
   * known yet. A refusal that arrives late for the FIRST request then says
   * nothing about the record — the repeated request may have been served — so
   * the record is kept and held for verification. Dropped once the record
   * names its order. */
  retried?: true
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

/** #244 R3: what a read of the user's slot established. A read that FAILS is
 * not an empty slot: whether a record is in it is then unknown, and nothing
 * may be built on a guess — no new request key, no order. */
export type PendingRechargeSlot =
  | { state: 'record'; record: PersistedPendingRecharge }
  | { state: 'empty' }
  | { state: 'unavailable' }

/** The record stored under `key`, told apart from "nothing there" and from
 * "could not be read". Only `clientRequestId` + `amountCents` are required;
 * `orderNo` / `expireTime` are absent until the create-order response arrives.
 * Corrupt JSON counts as nothing there. */
function readStoredIntentState(
  ls: Storage,
  key: string
): PendingRechargeSlot {
  let raw: string | null = null
  try {
    raw = ls.getItem(key)
  } catch {
    return { state: 'unavailable' }
  }
  if (!raw) return { state: 'empty' }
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
      } else if (parsed.retried === true) {
        // Only a record that does not name its order can be awaiting a repeat.
        out.retried = true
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
      if (
        typeof parsed.attemptSeq === 'number' &&
        Number.isFinite(parsed.attemptSeq)
      ) {
        out.attemptSeq = parsed.attemptSeq
      }
      return { state: 'record', record: out }
    }
  } catch {
    /* corrupt JSON — treat as absent */
  }
  return { state: 'empty' }
}

/** The record stored under `key`, or null if none / corrupt / unreadable. */
function readStoredIntent(
  ls: Storage,
  key: string
): PersistedPendingRecharge | null {
  const slot = readStoredIntentState(ls, key)
  return slot.state === 'record' ? slot.record : null
}

/** Read the in-flight intent of the logged-in user `uid`, told apart from "no
 * intent" and from "could not be read" (#244 R3). The user's own slot decides;
 * only when it is empty does the previous build's single slot count:
 *   - a record it attributed to this user moves into the user's slot;
 *   - a record without a subject is returned where it lies — nothing can prove
 *     whose it is, so it is neither moved nor replayed, only read. (The hook
 *     moves it into the user's slot only once the server confirmed its order
 *     under the current session: from then on it is that user's own record.)
 *   - another user's record is not this user's business: no intent, untouched.
 * Without a ready identity nothing is anyone's — and nothing can be read for
 * them. */
export function inspectPendingRecharge(
  uid: string | null
): PendingRechargeSlot {
  const ls = safeLocalStorage()
  if (!ls || !uid) return { state: 'unavailable' }
  const own = readStoredIntentState(ls, pendingRechargeStorageKey(uid))
  if (own.state !== 'empty') return own
  const legacy = readStoredIntentState(ls, WISCHOICER_PENDING_RECHARGE_KEY)
  if (legacy.state !== 'record') return legacy
  const record = legacy.record
  if (record.uid && record.uid !== uid) return { state: 'empty' }
  if (record.uid) {
    // Best effort: should the copy fail, the record stays readable where it is.
    writePendingRecharge(record)
  }
  return { state: 'record', record }
}

/** The in-flight intent of the logged-in user `uid`, or null when the user has
 * none — or when nothing can be read (#244 R3; `inspectPendingRecharge` tells
 * the two apart). */
export function readPendingRecharge(
  uid: string | null
): PersistedPendingRecharge | null {
  const slot = inspectPendingRecharge(uid)
  return slot.state === 'record' ? slot.record : null
}

/** #244 R3: whether `next` is provably a LATER code than `held`. The server
 * numbers every code it issues (from 1) and each switch closes the previous
 * code, so a code that carries no number cannot be shown to be later than one
 * that does — it is never put over it. */
export function isLaterPaymentCode(
  next: { attemptSeq?: number },
  held: { attemptSeq?: number }
): boolean {
  if (typeof next.attemptSeq !== 'number') return false
  return (
    typeof held.attemptSeq !== 'number' || next.attemptSeq > held.attemptSeq
  )
}

/** Persist the in-flight intent so refresh/retry can recover it. The intent is
 * written BEFORE the create POST (with just clientRequestId + amountCents) and
 * upgraded with orderNo / expireTime once the response arrives.
 *
 * Returns whether the record is RELIABLY stored: the slot could be read, the
 * write did not throw and the slot reads back the same request key. #244 R3:
 * an intent needs a subject (it is stored in that user's slot), and `false`
 * means "not stored" — the caller must then not place the order, because a
 * lost answer could never be recovered. Once the user's slot holds the record,
 * a leftover copy of the same record in the previous build's single slot goes
 * away.
 *
 * A record whose result is unknown owns the slot until an answer for ITS
 * request key arrives: no other request key replaces it (#244 R3). Nor does
 * an ANSWER — a write that names an order — ever take the slot from another
 * intent: the caller may have read the slot a while ago, and another tab of
 * the same user can have written an intent since. Such a write is reported
 * as "not stored". The only write that replaces another intent's record is
 * the one a NEW intent makes before its POST, and only over a RESOLVED
 * record (it names its order and is a pointer).
 *
 * #244 R3: a record never goes backwards. One that names its order is not
 * turned back into a key-only one, and a code on record stays unless the
 * write provably carries a later one — the caller may hold a snapshot older
 * than what another tab put on record since. */
export function writePendingRecharge(order: PersistedPendingRecharge): boolean {
  const uid = order.uid
  if (!uid) return false
  const ls = safeLocalStorage()
  if (!ls) return false
  const key = pendingRechargeStorageKey(uid)
  // A slot that cannot be READ is not an empty one: what it holds is unknown,
  // so nothing is written over it.
  const slot = readStoredIntentState(ls, key)
  if (slot.state === 'unavailable') return false
  const current = slot.state === 'record' ? slot.record : null
  if (current && current.clientRequestId !== order.clientRequestId) {
    // Another intent's record is never replaced here. The one exception is
    // the write a NEW intent makes before its own POST, taking over from a
    // RESOLVED record (it names its order and is only a pointer).
    if (order.orderNo || !current.orderNo) return false
  }
  const same =
    current && current.clientRequestId === order.clientRequestId
      ? current
      : null
  if (same?.orderNo && !order.orderNo) return false
  const keepsCode =
    same?.codeUrl && same.orderNo === order.orderNo
      ? isLaterPaymentCode(order, same)
      : true
  const payload: Record<string, unknown> = {
    clientRequestId: order.clientRequestId,
    amountCents: order.amountCents,
    uid,
  }
  if (order.orderNo) {
    payload.orderNo = order.orderNo
  }
  // A repeat once registered stays registered until the record names its order.
  if (!order.orderNo && (order.retried === true || same?.retried === true)) {
    payload.retried = true
  }
  if (typeof order.expireTime === 'number') {
    payload.expireTime = order.expireTime
  }
  if (order.unified === true) {
    payload.unified = true
  }
  const codeUrl = keepsCode ? order.codeUrl : same?.codeUrl
  const attemptSeq = keepsCode ? order.attemptSeq : same?.attemptSeq
  if (codeUrl) {
    payload.codeUrl = codeUrl
  }
  if (typeof attemptSeq === 'number' && Number.isFinite(attemptSeq)) {
    payload.attemptSeq = attemptSeq
  }
  try {
    ls.setItem(key, JSON.stringify(payload))
  } catch {
    /* quota / private mode */
    return false
  }
  const stored = readStoredIntentState(ls, key)
  if (
    stored.state !== 'record' ||
    stored.record.clientRequestId !== order.clientRequestId
  ) {
    return false
  }
  const legacy = readStoredIntent(ls, WISCHOICER_PENDING_RECHARGE_KEY)
  if (legacy && legacy.clientRequestId === order.clientRequestId) {
    try {
      ls.removeItem(WISCHOICER_PENDING_RECHARGE_KEY)
    } catch {
      /* ignore */
    }
  }
  notifyPendingRechargeChange(uid)
  return true
}

/** #244 R3: put it on record that the request under `clientRequestId` is sent
 * AGAIN — mount recovery, or the user's identical retry — BEFORE it goes out.
 * A refusal that then arrives late for the FIRST request says nothing about
 * the record: the repeated request may have been served, so the record stays
 * and is held for verification.
 *
 * The record is rewritten as the slot holds it NOW, never as some earlier read
 * saw it, and never downwards: one that already names its order is resolved
 * and needs no marker, and one that already carries it is left as it is.
 * Returns the record as it is on record after the call, or null when the slot
 * no longer names this key for this user or could not be written — then
 * nothing is to be sent. Like every read-and-write of the slot, this belongs
 * inside `withPendingRechargeSlot`. */
export function markPendingRechargeRetried(
  clientRequestId: string,
  uid: string
): PersistedPendingRecharge | null {
  const slot = inspectPendingRecharge(uid)
  const record = slot.state === 'record' ? slot.record : null
  if (
    !record ||
    record.clientRequestId !== clientRequestId ||
    !isIntentForUser(record, uid)
  ) {
    return null
  }
  if (record.orderNo || record.retried === true) return record
  return writePendingRecharge({ ...record, uid, retried: true })
    ? { ...record, retried: true }
    : null
}

/** Clear a persisted in-flight intent — ONLY the record whose request key is
 * `match.clientRequestId` (#244 R3: an answer that arrives late for an earlier
 * intent must never delete the newer intent that since took over the slot).
 * The user's own slot and the previous build's single slot are looked at. In
 * the latter, only a record that names this very user is removed: a record of
 * the previous build without a subject can never be shown to be the current
 * user's — its order may belong to whoever signs in next — so it is left for
 * good. A record that cannot be read is not removed either. Returns whether a
 * record was removed. Like every conditional delete of the slot, this belongs
 * inside `withPendingRechargeSlot`. */
export function clearPendingRecharge(
  match: { clientRequestId: string },
  uid: string | null
): boolean {
  const ls = safeLocalStorage()
  if (!ls || !uid) return false
  let removed = false
  for (const key of [
    pendingRechargeStorageKey(uid),
    WISCHOICER_PENDING_RECHARGE_KEY,
  ]) {
    const stored = readStoredIntent(ls, key)
    if (!stored || stored.clientRequestId !== match.clientRequestId) continue
    if (key === WISCHOICER_PENDING_RECHARGE_KEY && stored.uid !== uid) continue
    try {
      ls.removeItem(key)
      removed = true
    } catch {
      /* ignore */
    }
  }
  if (removed) notifyPendingRechargeChange(uid)
  return removed
}

// ---------------------------------------------------------------------------
// Slot coordination (#244 R3): one lock per user, and change notifications
// ---------------------------------------------------------------------------

type LockManager = {
  request: <R>(name: string, callback: () => R | PromiseLike<R>) => Promise<R>
}

const slotLockName = (uid: string) =>
  `${WISCHOICER_PENDING_RECHARGE_KEY}:lock:${uid}`
const codeLockName = (orderNo: string) =>
  `${WISCHOICER_PENDING_RECHARGE_KEY}:code:${orderNo}`

// Without the Web Locks API (insecure origins, test DOMs) sections of one
// name are at least serialized within this tab.
const tabQueues = new Map<string, Promise<void>>()

function inTabQueue<T>(
  name: string,
  section: () => T | PromiseLike<T>
): Promise<T> {
  const run = (tabQueues.get(name) ?? Promise.resolve()).then(section)
  const settled = run.then(
    () => undefined,
    () => undefined
  )
  tabQueues.set(name, settled)
  void settled.then(() => {
    if (tabQueues.get(name) === settled) tabQueues.delete(name)
  })
  return run
}

async function withRechargeLock<T>(
  name: string,
  section: () => T | PromiseLike<T>
): Promise<T> {
  const locks = (globalThis as { navigator?: { locks?: LockManager } })
    .navigator?.locks
  if (!locks) return inTabQueue(name, section)
  let ran = false
  try {
    return await locks.request(name, () => {
      ran = true
      return section()
    })
  } catch (error) {
    // A failure of the section is its caller's. Only a request the API itself
    // did not grant falls back to the in-tab queue.
    if (ran) throw error
    return inTabQueue(name, section)
  }
}

/** #244 R3: run `section` while this user's intent slot is reserved to the
 * caller — across the user's tabs by the Web Locks API, and at least within
 * this tab without it. Every read-decide-write and every conditional delete
 * of the slot goes through here, so two tabs of one user never interleave
 * (a retry registered between another tab's check and its removal, a first
 * write landing between another tab's check and its write). The section is
 * storage work only — nothing waits on the network inside it. */
export function withPendingRechargeSlot<T>(
  uid: string,
  section: () => T
): Promise<T> {
  return withRechargeLock(slotLockName(uid), section)
}

/** #244 R3: run `section` while the codes of ONE order are reserved to the
 * caller. A switch is a network request, so this lock is held across it: a
 * second switch asked for meanwhile waits, and finds the code the first one
 * obtained — every switch closes the previous code, so it adopts that one
 * instead of switching again (see the hook). */
export function withPaymentCodeSwitch<T>(
  orderNo: string,
  section: () => T | PromiseLike<T>
): Promise<T> {
  return withRechargeLock(codeLockName(orderNo), section)
}

type PendingRechargeListener = () => void
const slotListeners = new Map<string, Set<PendingRechargeListener>>()

/** Called by every write and removal of a user's slot made in this tab. A
 * listener that stops listening while it is told is not told again. */
function notifyPendingRechargeChange(uid: string): void {
  const listeners = slotListeners.get(uid)
  if (!listeners) return
  for (const listener of listeners) listener()
}

/** #244 R3: be told when this user's slot may have changed — by a write of
 * this module anywhere in the tab, or by another tab (the `storage` event).
 * A tab still showing an order whose code another tab switched must not keep
 * offering the closed code, so it re-reads the slot on every change. The
 * listener is told nothing about the change: under the slot lock it reads
 * whatever is on record now. Returns the function that stops the notice. */
export function onPendingRechargeChange(
  uid: string,
  listener: PendingRechargeListener
): () => void {
  const listeners = slotListeners.get(uid) ?? new Set<PendingRechargeListener>()
  slotListeners.set(uid, listeners)
  listeners.add(listener)
  const onStorage = (event: StorageEvent) => {
    if (
      event.key === null ||
      event.key === pendingRechargeStorageKey(uid) ||
      event.key === WISCHOICER_PENDING_RECHARGE_KEY
    ) {
      listener()
    }
  }
  const target = globalThis as {
    addEventListener?: (
      type: string,
      handler: (event: StorageEvent) => void
    ) => void
    removeEventListener?: (
      type: string,
      handler: (event: StorageEvent) => void
    ) => void
  }
  target.addEventListener?.('storage', onStorage)
  return () => {
    listeners.delete(listener)
    if (listeners.size === 0) slotListeners.delete(uid)
    target.removeEventListener?.('storage', onStorage)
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

/** Whether a RESOLVED intent's idempotency key (its orderNo is already known)
 * may be reused for a create attempt on the given channel: same amount, on the
 * intent's own channel only, so the server idempotently returns the original
 * order. #244: a legacy intent is never re-routed onto the unified chain and a
 * unified one never downgraded to legacy. A key-only intent (create result
 * unknown) is NOT governed by this predicate — see `resolveCreateIntent`,
 * which never lets an unknown result be replayed, overwritten or rebuilt. */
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

/** Whether a persisted intent is attributed to the given user — the only
 * kind of intent that may be re-POSTed or cleared under that user's session.
 * An intent with no recorded uid (written by the previous build, which could
 * not tell who wrote it) or a null current uid never matches: such an intent
 * is never reused, replayed or cleared — and it holds the user only while its
 * result is unknown. */
export function isIntentForUser(
  intent: PersistedPendingRecharge | null,
  uid: string | null
): boolean {
  if (!intent || !uid) return false
  return intent.uid === uid
}

/** Why a create attempt is refused while an intent is unresolved:
 * `unknown-result` — the intent has a request key but no orderNo, so the
 * create outcome is unknown; `unresolved-order` — the orderNo is known but the
 * order could not be read on its own channel. */
export type HeldIntentReason = 'unknown-result' | 'unresolved-order'

export type CreateIntentDecision =
  | {
      kind: 'create'
      clientRequestId: string
      /** true when the persisted idempotency key is reused: the identical
       * re-POST of a key-only unified intent, or the same-amount re-fetch of a
       * resolved intent — the server answers with the original order, never a
       * duplicate. */
      reused: boolean
    }
  | { kind: 'blocked'; reason: HeldIntentReason }

/** Decide which clientRequestId to use for a create attempt on the given
 * channel (#244). Pure on purpose: this decision is the thing the tests lock
 * down.
 *
 * Invariants:
 *   - No intent → a fresh key.
 *   - Key-only intent (create result unknown) → the original key and channel
 *     are kept. The ONLY permitted request is the identical unified re-POST
 *     (same key, same channel, same amount — idempotent on the server). A
 *     legacy key-only intent is never replayed, and nothing may overwrite the
 *     intent or build a new one on any channel or amount.
 *   - OrderNo known but unresolved (`intentResolved === false`: the order
 *     could not be read on its channel) → blocked, the intent is not replaced.
 *   - Resolved intent → same amount on its own channel reuses the key
 *     (`canReuseIntentKey`); anything else is a genuinely new intent with a
 *     fresh key. */
export function resolveCreateIntent(
  persisted: PersistedPendingRecharge | null,
  amountCents: number,
  channel: WischoicerOrderChannel,
  intentResolved = false
): CreateIntentDecision {
  if (!persisted) {
    return {
      kind: 'create',
      clientRequestId: newClientRequestId(),
      reused: false,
    }
  }
  if (!persisted.orderNo) {
    if (
      persisted.unified === true &&
      channel === 'unified' &&
      persisted.amountCents === amountCents
    ) {
      return {
        kind: 'create',
        clientRequestId: persisted.clientRequestId,
        reused: true,
      }
    }
    return { kind: 'blocked', reason: 'unknown-result' }
  }
  if (!intentResolved) {
    return { kind: 'blocked', reason: 'unresolved-order' }
  }
  if (canReuseIntentKey(persisted, amountCents, channel)) {
    return {
      kind: 'create',
      clientRequestId: persisted.clientRequestId,
      reused: true,
    }
  }
  return {
    kind: 'create',
    clientRequestId: newClientRequestId(),
    reused: false,
  }
}

/** How to recover an in-flight intent on mount (#244). The intent always
 * recovers on its OWN channel, and only while the server reports that channel
 * available — a known orderNo is never read through a route that is not
 * mounted (`hold` keeps the intent instead of a blind GET whose 404 would be
 * indistinguishable from "order gone"). With the orderNo known the order is
 * GETted: a unified order through the unified façade, a legacy-origin order
 * through the NEW history detail endpoint (the legacy GET no longer exists).
 * A key-only intent (create response lost) is re-POSTed ONLY on the unified
 * chain while the server reports unified available, with the same key; a
 * key-only LEGACY intent is never re-POSTed on any chain — it stays persisted
 * for authorized verification (`pending-verification`). Pure on purpose: this
 * decision is what the tests lock down. */
export type RecoveryAction =
  | 'none'
  | 'get-history'
  | 'get-unified'
  | 'repost-unified'
  | 'pending-verification'
  | 'hold'

export function resolveRecoveryAction(
  persisted: PersistedPendingRecharge | null,
  capabilities: WischoicerRechargeCapabilities | null
): RecoveryAction {
  if (!persisted) return 'none'
  if (persisted.unified === true && !capabilities?.unifiedAvailable) {
    return 'hold'
  }
  if (persisted.orderNo) {
    return persisted.unified === true ? 'get-unified' : 'get-history'
  }
  if (persisted.unified === true) {
    return 'repost-unified'
  }
  return 'pending-verification'
}

/** A persisted intent this mount could not resolve (#244). While it is held
 * no new order may be created and the intent is never overwritten or cleared:
 * `unknown-result` — the create response was lost, so an order may already
 * exist under the original key (kept verbatim for authorized verification);
 * `unresolved-order` — the orderNo is known but the order could not be read
 * (its channel is switched off, or the read failed transiently). */
export interface HeldRechargeIntent {
  clientRequestId: string
  amountCents: number
  channel: WischoicerOrderChannel
  reason: HeldIntentReason
  orderNo?: string
  /** #244 R3: the record cannot be shown to be the current user's (it was
   * written by the previous build and names no user). Not even the identical
   * unified re-POST is permitted for it, so the UI offers no retry. */
  unattributed?: true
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

/** Discriminated outcome of a history DETAIL call. `notFound` is the one
 * AUTHORITATIVE "this order does not exist for you" answer (the machine
 * envelope `ORDER_NOT_FOUND`); `unavailable` / `error` are not answers at all. */
export type WischoicerHistoryDetailResult =
  | { kind: 'order'; order: WischoicerWalletRechargeView }
  | { kind: 'notFound' }
  | { kind: 'unavailable' }
  | { kind: 'error' }

/** An object JSON body. A proxy error page, an empty body or a network
 * failure (status 0) never produce one. A route miss under `/api` does — the
 * generic `{error:{message,type,param,code}}` not-found envelope — which is
 * why the readers below key on the handlers' own envelope shapes. */
function asRecord(payload: unknown): Record<string, unknown> | null {
  return typeof payload === 'object' &&
    payload !== null &&
    !Array.isArray(payload)
    ? (payload as Record<string, unknown>)
    : null
}

/** The request never reached a usable service: no response (network /
 * timeout → 0), a proxy/gateway 5xx, or an explicit "try later" status. */
function isServiceUnavailableStatus(status: number): boolean {
  return (
    status === 0 ||
    status === 408 ||
    status === 425 ||
    status === 429 ||
    status >= 500
  )
}

/** Project a history-detail HTTP response (#244). The only definitive answer
 * "absent or not yours" is a 404 written by the handler itself — the browser
 * envelope `{success:false,message}` (billing said ORDER_NOT_FOUND; the code
 * itself stays server-side). A route miss never has that shape: under `/api`
 * the server's not-found fallback answers the generic `{error:{…}}` envelope,
 * which carries no `success` key. Any other non-200 — a route 404 (the
 * endpoint is not mounted), 503, a timeout, a malformed body — is NOT an
 * answer: callers must keep the recovery intent persisted instead of dropping
 * it. */
export function parseWischoicerHistoryDetail(
  status: number,
  payload: unknown
): WischoicerHistoryDetailResult {
  if (status === 200) {
    const o = asRecord(payload)
    const data = o ? asRecord(o.data) : null
    if (o?.success === true && data) {
      const order = toSafeRechargeView(data)
      if (order.orderNo) return { kind: 'order', order }
    }
    return { kind: 'error' }
  }
  const body = asRecord(payload)
  if (status === 404 && body?.success === false) {
    return { kind: 'notFound' }
  }
  if (status === 404 || isServiceUnavailableStatus(status)) {
    return { kind: 'unavailable' }
  }
  return { kind: 'error' }
}

/** Discriminated outcome of the unified order GET
 * (`/api/wallet/unified-recharges/:orderNo`, flat WAC protocol). `notFound` is
 * authoritative only when the flat body says so. */
export type WischoicerUnifiedOrderResult =
  | { kind: 'order'; order: WischoicerWalletRechargeView }
  | { kind: 'notFound' }
  | { kind: 'unavailable' }
  | { kind: 'error' }

/** Project the unified order GET (#244). The façade is mounted only while the
 * unified switch is on: when it is off the route itself is gone and the answer
 * is a route miss — the server's generic `{error:{…}}` not-found envelope,
 * with no top-level `code`: a service that is not available, NOT "order
 * gone". Only the flat `{code:"NOT_FOUND"}` envelope is the authoritative
 * not-found; 503 / timeout / anything else is not an answer. */
export function parseWischoicerUnifiedOrder(
  status: number,
  payload: unknown
): WischoicerUnifiedOrderResult {
  if (status === 200) {
    const body = asRecord(payload)
    if (body && typeof body.orderNo === 'string' && body.orderNo) {
      return { kind: 'order', order: toSafeRechargeView(body) }
    }
    return { kind: 'error' }
  }
  const body = asRecord(payload)
  if (status === 404 && body?.code === 'NOT_FOUND') {
    return { kind: 'notFound' }
  }
  if (status === 404 || isServiceUnavailableStatus(status)) {
    return { kind: 'unavailable' }
  }
  return { kind: 'error' }
}

/** Discriminated outcome of a create-order call on either chain.
 *
 *   - `order`    — the server answered with the order (created, or the
 *                  original one returned for a repeated key).
 *   - `rejected` — AUTHORITATIVE refusal: the server states no order exists
 *                  under this request key, so the intent may be dropped.
 *   - `unknown`  — the request may have been persisted (timeout / network /
 *                  5xx / unreadable answer): the intent MUST be kept.
 */
export type WischoicerCreateOutcome =
  | { kind: 'order'; order: WischoicerWalletRechargeView }
  | { kind: 'rejected'; message: string | null }
  | { kind: 'unknown'; message: string | null }

/** The only statuses an authoritative refusal of a FIRST request can carry.
 * Both façades run every gate BEFORE the order is persisted: parameter /
 * amount / session checks (400 / 401), the route being withdrawn (404 — compat
 * switch off, no handler ran), the rate limiter (429), and the server-mapped
 * business refusals 403 / 409 (`CREDIT_USER_UNAVAILABLE`, `ORDER_CONFLICT`,
 * `QUOTA_CAPACITY_EXCEEDED`, `PRICE_VERSION_CHANGED`,
 * `WALLET_MAPPING_NOT_FOUND`, `BUSINESS_ORDER_CONFLICT`) — each of which
 * leaves no live order under the key. Everything else (5xx, 408, no response,
 * a 2xx without an order) may follow a persisted order and is `unknown`. */
const CREATE_REFUSED_STATUSES: ReadonlySet<number> = new Set([
  400, 401, 403, 404, 409, 429,
])

/** Project a create-order HTTP response (#244). The legacy façade answers
 * `200 {success:true,data}` and refuses with `{success:false,message}`; the
 * unified façade answers `201` with the flat order resource and refuses with
 * the flat `{code,message}`. Only browser-safe fields survive.
 *
 * `repeated` marks a request whose key an earlier attempt already used (its
 * answer was lost). Such an attempt is NEVER `rejected`: every refusal speaks
 * only for the request that just ran. Auth (401), routing (404) and the rate
 * limiter (429) answer before the create logic is reached, and the read-phase
 * refusals (400 / 409) sit on both sides of the server's idempotent lookup
 * (the façade's own parameter and identity checks run before it), so none of
 * them proves the lost attempt left no order. Only an order answers a
 * repeated request; anything else keeps the intent on its original key. */
export function classifyWischoicerCreateOutcome(
  channel: WischoicerOrderChannel,
  status: number,
  payload: unknown,
  repeated = false
): WischoicerCreateOutcome {
  const body = asRecord(payload)
  let order: WischoicerWalletRechargeView | null = null
  if (status >= 200 && status < 300 && body) {
    if (channel === 'unified') {
      if (typeof body.orderNo === 'string' && body.orderNo) {
        order = toSafeRechargeView(body)
      }
    } else {
      const data = asRecord(body.data)
      if (
        body.success === true &&
        data &&
        typeof data.orderNo === 'string' &&
        data.orderNo
      ) {
        order = toSafeRechargeView(data)
      }
    }
  }
  if (order) return { kind: 'order', order }
  const message =
    body && typeof body.message === 'string' && body.message
      ? body.message
      : null
  const refused = !repeated && CREATE_REFUSED_STATUSES.has(status)
  return refused ? { kind: 'rejected', message } : { kind: 'unknown', message }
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
