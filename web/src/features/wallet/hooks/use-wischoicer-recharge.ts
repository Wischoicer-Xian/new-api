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
import i18next from 'i18next'
import { useCallback, useEffect, useRef, useState } from 'react'
import { toast } from 'sonner'

import { useAuthStore } from '@/stores/auth-store'

import {
  createWischoicerRecharge,
  createWischoicerUnifiedPaymentAttempt,
  createWischoicerUnifiedRecharge,
  getWischoicerRechargeCapabilities,
  getWischoicerRechargeHistoryDetail,
  getWischoicerRechargePromotion,
  getWischoicerUnifiedRecharge,
} from '../api'
import {
  clearPendingRecharge,
  classifyWischoicerCreateOutcome,
  getCountdown,
  getWischoicerRechargePhase,
  inspectPendingRecharge,
  isIntentForUser,
  isLaterPaymentCode,
  isWischoicerRechargeTerminal,
  isWischoicerUnifiedAmountCents,
  markPendingRechargeRetried,
  onPendingRechargeChange,
  parseWischoicerHistoryDetail,
  parseWischoicerPaymentAttempt,
  parseWischoicerUnifiedOrder,
  readPendingRecharge,
  resolveCreateIntent,
  resolveRecoveryAction,
  resolveWischoicerOrderChannel,
  toSafePromotion,
  toSafeRechargeCapabilities,
  toSafeRechargeView,
  withPaymentCodeSwitch,
  withPendingRechargeSlot,
  writePendingRecharge,
  type HeldIntentReason,
  type HeldRechargeIntent,
  type PersistedPendingRecharge,
  type WischoicerCreateOutcome,
  type WischoicerPaymentAttemptResult,
  type WischoicerRechargeCapabilities,
  type WischoicerRechargePhase,
  type WischoicerRechargePromotion,
  type WischoicerWalletRechargeView,
} from '../lib/wischoicer-recharge'

// Poll the order status this often while waiting for payment / crediting.
const POLL_INTERVAL_MS = 3000

const nowSeconds = () => Math.floor(Date.now() / 1000)

/** The logged-in user the wallet façade authenticates — the identity behind
 * `Authorization: Bearer` — or null while the identity is not ready (no user,
 * or no access token to send as that user).
 *
 * #244 R3: the subject of an intent is read from the auth store, never from a
 * localStorage cache. The legacy `uid` key is no longer written by the login
 * flow, so most sessions have none — reading it made a user's own intent look
 * foreign, and the intent was cleared and rebuilt under a new request key. */
function identityOf(auth: {
  user: { id: number } | null
  accessToken: string | null
}): string | null {
  const { user, accessToken } = auth
  if (!user || !accessToken || !Number.isInteger(user.id) || user.id <= 0) {
    return null
  }
  return String(user.id)
}

export function getCurrentWischoicerUserId(): string | null {
  return identityOf(useAuthStore.getState().auth)
}

/** #244 R3: what an async answer must still match to be written back — the
 * login state and the intent that issued the request. */
interface IntentStamp {
  subject: string
  version: number
}

/** #244 R3: what the locked read of the slot settled for a create. */
type CreatePlan =
  | {
      kind: 'send'
      clientRequestId: string
      reused: boolean
      ownIntent: PersistedPendingRecharge | null
    }
  | { kind: 'blocked'; reason: HeldIntentReason }
  | { kind: 'unavailable' }
  | { kind: 'not-stored' }
  | { kind: 'held' }

/** The live code of one order as the slot holds it. */
interface LiveCode {
  codeUrl: string
  attemptSeq?: number
}

type CodeResult = WischoicerPaymentAttemptResult & { kind: 'code' }

/** #244 R3: what the slot did with the code a switch answered — put on
 * record; or left in favour of the code already on record, which is shown
 * instead; or neither (no record of this order to write, or the write failed). */
type LandedCode =
  | { verdict: 'stored' }
  | { verdict: 'kept'; shown: CodeResult }
  | { verdict: 'none' }

const sameCode = (a: LiveCode | null, b: LiveCode | null): boolean =>
  a?.codeUrl === b?.codeUrl && a?.attemptSeq === b?.attemptSeq

export interface UseWischoicerRechargeResult {
  /** null while probing; true once an ordering channel is confirmed available
   * (#244: unifiedAvailable || legacyAvailable), false otherwise. */
  available: boolean | null
  /** #244: the server-reported ordering capabilities, or null while probing /
   * when the capabilities endpoint could not be read (404 / 5xx / malformed —
   * fail-closed: no ordering, no legacy attempt). */
  capabilities: WischoicerRechargeCapabilities | null
  /** The active (in-flight or just-resolved) order, or null. */
  order: WischoicerWalletRechargeView | null
  phase: WischoicerRechargePhase
  /** Remaining seconds on the QR pay window (0 when none / expired). */
  remainingSeconds: number
  /** Client-side QR window has elapsed (order not yet confirmed paid). */
  expired: boolean
  creating: boolean
  /** #125: true while a QR-code fetch/re-fetch is in flight. */
  fetchingCode: boolean
  /** #125 R1 (m2): the latest payment-attempt outcome (automatic or manual). */
  attemptResult: WischoicerPaymentAttemptResult | null
  /** #125 R1 (m10): whether the active order lives on the unified façade —
   * the fetch-code entry is only meaningful for unified orders. */
  isUnified: boolean
  /** #244: true while `heldIntent` is a key-only intent (create response
   * lost) — the original key and channel stay persisted and are never
   * overwritten or rebuilt by the browser; the UI shows a safe notice and the
   * request key for authorized verification. */
  pendingVerification: boolean
  /** #244: a persisted intent this session could not resolve. While it is
   * held `createOrder` refuses every request except the identical unified
   * re-POST of a key-only unified intent, and `reset` never clears it. */
  heldIntent: HeldRechargeIntent | null
  /** #244: true while recovery of a persisted intent is in flight — at mount,
   * and again for each user who signs in while the hook stays mounted. The
   * intent is neither resolved nor held yet, so no order may be created
   * (a create racing the recovery could double-POST the same intent). */
  recovering: boolean
  /** Safe, user-facing error message (never an internal code). */
  error: string | null
  /** Read-only promotion config; null while probing or when unavailable
   * (availability gated by `promotionUnavailable`). */
  promotion: WischoicerRechargePromotion | null
  /** True while the promotion config request is still in flight: the price is
   * not yet confirmed, so ordering stays disabled (fail-closed). */
  promotionLoading: boolean
  /** True when the promotion config could not be read: ordering is disabled. */
  promotionUnavailable: boolean
  /** Create an order for a tier (amountCents). Returns true on success. */
  createOrder: (amountCents: number) => Promise<boolean>
  /** #125: fetch/re-fetch the QR code for the active unified order (§E.4
   * first-code/re-code entry). Resolves the discriminated protocol outcome so
   * the dialog can message precisely; legacy orders always carry a code and
   * never need this. */
  fetchQrCode: (
    orderNo: string
  ) => Promise<WischoicerPaymentAttemptResult>
  /** Drop the active order so the user can pick another tier. A held intent
   * (unknown create result / unreadable order) is kept — it is never the UI's
   * call to discard an order that may exist. */
  reset: () => void
  clearError: () => void
}

/**
 * Drives the WeChat Native wallet recharge lifecycle against the new-api wallet
 * façade.
 *
 * Channel selection (#244): the mount probe reads the capabilities endpoint,
 * never the legacy list. While the server reports unified available, orders
 * are placed on the unified chain ONLY — a unified failure (non-201, 404, 5xx,
 * network) never falls back to the legacy POST. A new legacy order exists only
 * in the explicit compat mode (unifiedAvailable:false + legacyAvailable:true).
 * Capabilities missing / 404 / 5xx / malformed → no order is created at all.
 *
 * Idempotency invariant: one recharge intent owns one clientRequestId, and an
 * intent whose outcome is unknown is never overwritten. The intent is
 * persisted to localStorage BEFORE the POST. When the create answer is lost
 * (timeout / network / 5xx — the server may already hold the order) the
 * original key AND channel stay persisted and the intent is held for
 * verification: a legacy key-only intent is never re-POSTed on any chain, and
 * a unified key-only intent is only ever re-POSTed as the identical request
 * (same key, channel and amount — idempotent on the server). No retry, page
 * refresh or channel switch may mint a new key while the intent is unresolved.
 *
 * Mount recovery reads a known orderNo on its own channel only, and only
 * while that channel is available; a read that is not an authoritative answer
 * (route 404, 503, timeout) holds the intent instead of dropping it.
 *
 * Subject (#244 R3): an intent belongs to the logged-in user of the auth store
 * and is kept in that user's own storage slot. Nothing is read, replayed or
 * cleared while the identity is not ready, an intent is placed only once it is
 * reliably on record, and a record that cannot be shown to be the current
 * user's is never cleared. Among the previous build's records only one whose
 * result is unknown holds the user who signs in; one that names an order is
 * read for adoption and otherwise left alone.
 *
 * The slot decides (#244 R3): every read-decide-write and every conditional
 * delete of the user's slot runs under that user's lock — across the user's
 * tabs by the Web Locks API, at least within this tab. A slot that cannot be
 * READ is not an empty one: nothing is decided, written or sent on a guess.
 * The slot is what every tab of the user goes by: a record never goes
 * backwards, and an answer that lands after the slot moved on to another
 * intent — or was cleared — puts nothing on screen and writes nothing back.
 *
 * Codes (#244 R3): switches of one order are serialized, the code on record is
 * what every tab of the user shows, and it gives way only to a code that is
 * provably later.
 *
 * Late answers (#244 R3): every async answer carries the login state and the
 * intent it was issued for, and is written back only while both are still the
 * current ones — and, for an order read, only while that order is still the
 * one on screen. Clearing removes only the record of the intent the answer was
 * about, never a newer intent that since took over the slot.
 *
 * Login state (#244 R3): busy state, holds and recovery belong to the login
 * state that started them. A user who signs in while the hook stays mounted
 * gets the recovery for their own slot and nothing of the previous user's.
 *
 * Balance refresh fires exactly once per user and order on SUCCESS, whichever
 * path announces it — polling, recovery, a create answer or a late one. Never
 * surfaces quota / token / internal codes — the server maps those to safe
 * messages, and `toSafeRechargeView` strips anything else.
 */
export function useWischoicerRecharge(
  onRechargeSuccess?: () => void
): UseWischoicerRechargeResult {
  const [available, setAvailable] = useState<boolean | null>(null)
  // #244: capabilities decide the ordering channel; null = probe failed or in
  // flight (fail-closed).
  const [capabilities, setCapabilities] =
    useState<WischoicerRechargeCapabilities | null>(null)
  const [order, setOrder] = useState<WischoicerWalletRechargeView | null>(null)
  const [phase, setPhase] = useState<WischoicerRechargePhase>('pending_payment')
  const [remainingSeconds, setRemainingSeconds] = useState(0)
  const [expired, setExpired] = useState(false)
  const [creating, setCreating] = useState(false)
  const [error, setError] = useState<string | null>(null)
  // #125: true while a QR-code fetch/re-fetch is in flight (dialog spinner).
  const [fetchingCode, setFetchingCode] = useState(false)
  // #244: the persisted intent this session could not resolve (create result
  // unknown, or a known order that could not be read). Never auto-cleared,
  // never rebuilt; the synchronous mirror lets createOrder / reset refuse
  // before any re-render.
  const [heldIntent, setHeldIntent] = useState<HeldRechargeIntent | null>(null)
  const heldIntentRef = useRef<HeldRechargeIntent | null>(null)
  // #244: true from mount until recovery of a persisted intent has settled.
  const [recovering, setRecovering] = useState(false)
  const recoveringRef = useRef(false)
  // #125 R1 (m10/II-3): whether the active order lives on the unified façade —
  // the card only exposes the fetch-code entry for unified orders.
  const [isUnified, setIsUnified] = useState(false)
  // #125 R1 (m2): latest payment-attempt outcome (automatic or manual) — the
  // dialog renders its precise copy and honours the server backoff.
  const [attemptResult, setAttemptResult] =
    useState<WischoicerPaymentAttemptResult | null>(null)
  const [promotion, setPromotion] = useState<WischoicerRechargePromotion | null>(null)
  // Start as loading: until the config lands, the price is unconfirmed and no
  // order may be created (#98 acceptance ④).
  const [promotionLoading, setPromotionLoading] = useState(true)
  const [promotionUnavailable, setPromotionUnavailable] = useState(false)
  // #244 R3: the probes (capabilities, price) ran once for this mount. From
  // then on the recovery runs for whoever is signed in — and again for each
  // user who signs in while the hook stays mounted.
  const [probed, setProbed] = useState(false)
  // #244 R3: the login state as React state, so what belongs to the subject
  // (the recovery of the subject's intent, the notice of changes to the
  // subject's slot) follows a login switch.
  const loginSubject = useAuthStore((state) => identityOf(state.auth))

  // Latest order without re-subscribing the polling effect on every poll tick.
  const orderRef = useRef<WischoicerWalletRechargeView | null>(null)
  // clientRequestId for the current intent; rotated only on a new intent.
  const clientRequestIdRef = useRef<string | null>(null)
  // #125: whether the active intent lives on the unified-checkout façade.
  // Decides the polling / recovery channel; absent = legacy chain.
  const unifiedRef = useRef(false)
  // #244: synchronous mirror of the capabilities probe, so createOrder cannot
  // place an order on a chain the server did not confirm. Never cached across
  // mounts — every mount re-probes.
  const capabilitiesRef = useRef<WischoicerRechargeCapabilities | null>(null)
  // #125 R1 (B-1): attempt sequence of the code in orderRef — persisted into
  // the intent so recovery knows which code the browser already holds.
  const attemptSeqRef = useRef<number | undefined>(undefined)
  const mountedRef = useRef(true)
  // #244 R3: the success callback is read through a ref. The recovery below
  // depends on the callbacks that report a credit, so a caller passing a new
  // function on every render would otherwise restart that recovery — and
  // fence out every answer in flight — on every render.
  const onRechargeSuccessRef = useRef(onRechargeSuccess)
  useEffect(() => {
    onRechargeSuccessRef.current = onRechargeSuccess
  }, [onRechargeSuccess])
  // #244 R3: bumped whenever ANOTHER intent becomes the current one (a fresh
  // request key, or a persisted intent adopted on mount). An async answer
  // carries the version it was issued under; one that no longer matches
  // belongs to an earlier intent and is never written back.
  const intentVersionRef = useRef(0)
  // #244 R3: every credit this mount already reported — once per user and
  // order, whether the ordinary success path or a late answer announces it.
  const creditedRef = useRef<Set<string> | null>(null)
  // #244 R3: the create still in flight in THIS tab, by amount. Two asks for
  // one amount while the first request is out are ONE request: the second
  // joins the first instead of repeating its key beside it.
  const inFlightCreateRef = useRef<{
    amountCents: number
    promise: Promise<boolean>
  } | null>(null)
  // Identifies the create that owns the `creating` flag, so a request of an
  // earlier login state cannot clear the flag of the current one.
  const createRunRef = useRef(0)
  // #244 R3: identifies the code fetch that owns the `fetchingCode` flag: an
  // earlier fetch settling — or one whose order was dismissed, or whose login
  // state changed — must not clear the flag of a later one still in flight,
  // and is no busy state of what comes after it.
  const fetchRunRef = useRef(0)
  // #244 R3: the login state of the first render — the subject the mount-time
  // snapshot of the intent belongs to.
  const mountedSubjectRef = useRef(loginSubject)
  // #244 R3: the intent a recovery starts from, read the moment its subject
  // became current (at mount, at a login switch) — before any await — so the
  // recovery only ever processes an intent that was on record then, never one
  // a concurrent createOrder or another tab is mid-flight on.
  const recoveryStartRef = useRef<{
    subject: string | null
    own: PersistedPendingRecharge | null
  } | null>(null)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  // #244 R3: stamp the intent an async request is issued for. Null while the
  // identity is not ready — no request may be issued then.
  const stampIntent = useCallback((): IntentStamp | null => {
    const subject = getCurrentWischoicerUserId()
    return subject ? { subject, version: intentVersionRef.current } : null
  }, [])

  // An answer is stale once the component unmounted, the login state changed
  // (signed out, or another user signed in) or a different intent became the
  // current one. A stale answer is never written back.
  const isStaleAnswer = useCallback((stamp: IntentStamp): boolean => {
    if (!mountedRef.current) return true
    if (intentVersionRef.current !== stamp.version) return true
    return getCurrentWischoicerUserId() !== stamp.subject
  }, [])

  // Refusal copy for an unresolved intent: an unknown create result asks for
  // verification (never an invitation to retry); an unreadable known order is
  // an availability problem.
  const unresolvedIntentMessage = useCallback(
    (reason: HeldIntentReason): string =>
      reason === 'unknown-result'
        ? i18next.t(
            'Your previous recharge is pending verification. Please check your recharge history or contact support.'
          )
        : i18next.t(
            'Recharge is temporarily unavailable, please try again later'
          ),
    []
  )

  const applyOrder = useCallback((view: WischoicerWalletRechargeView) => {
    // Defense in depth: only ever keep the browser-safe projection in state.
    const safe = toSafeRechargeView(view)
    const nextPhase = getWischoicerRechargePhase(safe.status)
    orderRef.current = safe
    setOrder(safe)
    setPhase(nextPhase)
    return { safe, nextPhase }
  }, [])

  const tickCountdown = useCallback((now: number) => {
    const current = orderRef.current
    if (!current?.expireTime) {
      return
    }
    const cd = getCountdown(current.expireTime, now)
    setRemainingSeconds(cd.remainingSeconds)
    setExpired(cd.expired)
  }, [])

  // #244: keep an unresolved intent (and its reason) in state + a synchronous
  // mirror. The persisted record itself is left exactly as it is.
  const holdIntent = useCallback(
    (
      intent: PersistedPendingRecharge,
      reason: HeldRechargeIntent['reason']
    ) => {
      const held: HeldRechargeIntent = {
        clientRequestId: intent.clientRequestId,
        amountCents: intent.amountCents,
        channel: intent.unified === true ? 'unified' : 'legacy',
        reason,
        ...(intent.orderNo ? { orderNo: intent.orderNo } : {}),
        // #244 R3: a record that cannot be shown to be this user's is never
        // re-POSTed under this session — not even as the identical request.
        ...(isIntentForUser(intent, getCurrentWischoicerUserId())
          ? {}
          : { unattributed: true as const }),
      }
      heldIntentRef.current = held
      setHeldIntent(held)
    },
    []
  )

  const releaseHold = useCallback(() => {
    heldIntentRef.current = null
    setHeldIntent(null)
  }, [])

  // #244 R3: report a credit to the balance — once per user and order,
  // whichever path announces it (the ordinary success path or a late answer)
  // and under whichever intent the order was reached. Returns whether it did.
  const reportCredit = useCallback(
    (subject: string, orderNo: string): boolean => {
      const credited = (creditedRef.current ??= new Set<string>())
      const credit = `${subject}:${orderNo}`
      if (credited.has(credit)) return false
      credited.add(credit)
      onRechargeSuccessRef.current?.()
      return true
    },
    []
  )

  // Shared terminal handling: SUCCESS clears the intent and refreshes the
  // balance exactly once (whether reached by poll, by mount recovery or by a
  // create answer); other terminal phases just clear the intent. #244 R3: only
  // the record of the intent that reached the terminal phase is cleared —
  // never a newer intent that may hold the slot by now — and the conditional
  // delete runs under the user's lock like every other change to the slot.
  const handleTerminalPhase = useCallback(
    (
      nextPhase: WischoicerRechargePhase,
      intent: { clientRequestId: string; orderNo?: string }
    ) => {
      const success = nextPhase === 'success'
      if (!success && !isWischoicerRechargeTerminal(nextPhase)) return
      const subject = getCurrentWischoicerUserId()
      if (!subject) return
      void withPendingRechargeSlot(subject, () => {
        clearPendingRecharge(intent, subject)
      })
      if (success && intent.orderNo && reportCredit(subject, intent.orderNo)) {
        toast.success(i18next.t('Recharge successful'))
      }
    },
    [reportCredit]
  )

  // #244 R3: a stale answer is never written back. One thing it reports may
  // still be true for the user on screen — an earlier order of THIS user was
  // credited — and then the balance is really there: it refreshes, silently,
  // once per order however many of its reads answer late. An order that is
  // only paid (still crediting) is not a credit yet, so no order number is
  // passed for it.
  const settleStaleAnswer = useCallback(
    (stamp: IntentStamp, creditedOrderNo: string | null) => {
      if (!creditedOrderNo) return
      if (getCurrentWischoicerUserId() !== stamp.subject) return
      reportCredit(stamp.subject, creditedOrderNo)
    },
    [reportCredit]
  )

  const pollOnce = useCallback(
    async (orderNo: string) => {
      const stamp = stampIntent()
      const clientRequestId = clientRequestIdRef.current
      if (!stamp || !clientRequestId) return
      try {
        // #125: a unified intent polls its own façade — the history view cannot
        // see pay_orders rows (only billing's two-table adapter can).
        // #244: a legacy-origin order is read through the NEW history detail
        // endpoint — the legacy order GET no longer exists.
        let view: unknown = null
        if (unifiedRef.current) {
          const res = await getWischoicerUnifiedRecharge(orderNo)
          // #244: only a real order resource is a status answer. A route 404
          // (the façade was just switched off), 503 or a timeout is not one —
          // keep polling, never treat it as "order gone".
          const parsed = parseWischoicerUnifiedOrder(res.status, res.body)
          if (parsed.kind !== 'order') return
          view = parsed.order
        } else {
          const res = await getWischoicerRechargeHistoryDetail(orderNo)
          const detail = parseWischoicerHistoryDetail(res.status, res.body)
          // 404 / 503 / unknown shape: not a status answer — keep polling; a
          // definitive 404 leaves the user to reset manually (as before).
          if (detail.kind !== 'order') return
          view = detail.order
        }
        if (!mountedRef.current) return
        const merged = toSafeRechargeView(view)
        if (isStaleAnswer(stamp) || orderRef.current?.orderNo !== orderNo) {
          // #244 R3: the answer belongs to an earlier intent (the user moved
          // on to another order, or dismissed this one) or to an earlier
          // login state. Nothing of it is written back.
          settleStaleAnswer(
            stamp,
            getWischoicerRechargePhase(merged.status) === 'success'
              ? merged.orderNo
              : null
          )
          return
        }
        // #244 R3: two reads of one order can answer out of order (a slow
        // request next to the next poll). Once the order reached a terminal
        // phase, an older answer that still shows it live must not put it back.
        if (
          isWischoicerRechargeTerminal(
            getWischoicerRechargePhase(orderRef.current?.status)
          ) &&
          !isWischoicerRechargeTerminal(
            getWischoicerRechargePhase(merged.status)
          )
        ) {
          return
        }
        // #125 R1 (B-1): the unified detail projection never carries codeUrl.
        // While the order is still in the same pending state, the code the
        // browser already holds is the live one — keep it instead of letting
        // the poll wipe the QR and bait the user into a real re-code.
        const current = orderRef.current
        if (
          unifiedRef.current &&
          current &&
          current.orderNo === merged.orderNo &&
          !merged.codeUrl &&
          current.codeUrl &&
          merged.status === current.status
        ) {
          merged.codeUrl = current.codeUrl
        }
        const { nextPhase } = applyOrder(merged)
        tickCountdown(nowSeconds())
        handleTerminalPhase(nextPhase, { clientRequestId, orderNo })
      } catch {
        // Transient fetch failure — keep polling; never surface internal details.
      }
    },
    [
      applyOrder,
      handleTerminalPhase,
      isStaleAnswer,
      settleStaleAnswer,
      stampIntent,
      tickCountdown,
    ]
  )

  const attemptErrorMessage = useCallback(
    (result: WischoicerPaymentAttemptResult): string | null => {
      switch (result.kind) {
        case 'switching':
          return i18next.t('Switching QR code, please retry shortly')
        case 'expired':
          return i18next.t('Order expired, please start a new recharge')
        case 'notPayable':
          return i18next.t(
            'This order cannot be paid right now. Please contact support.'
          )
        case 'notFound':
          return i18next.t('Order not found')
        default:
          return result.kind === 'error'
            ? i18next.t('Failed to load the QR code, please retry')
            : null
      }
    },
    []
  )

  // #244 R3: the live code the slot holds for an order of this very request
  // key — null when there is none. A create answer and a unified detail never
  // carry codeUrl; a code that is already live is shown again instead of
  // switching a new one (every switch closes the previous code).
  const liveCodeFor = useCallback(
    (clientRequestId: string, orderNo: string): LiveCode | null => {
      const subject = getCurrentWischoicerUserId()
      const record = subject ? readPendingRecharge(subject) : null
      if (
        !record ||
        record.clientRequestId !== clientRequestId ||
        record.orderNo !== orderNo ||
        !record.codeUrl
      ) {
        return null
      }
      return {
        codeUrl: record.codeUrl,
        ...(typeof record.attemptSeq === 'number'
          ? { attemptSeq: record.attemptSeq }
          : {}),
      }
    },
    []
  )

  // #125: fetch (or re-fetch) the QR code for the active unified order. The
  // first code and every re-code share one server entry; retries are explicit
  // (user action) so a lost response can never blindly advance a switch.
  const fetchPaymentAttempt = useCallback(
    async (orderNo: string): Promise<WischoicerPaymentAttemptResult> => {
      // #244: the switch entry is a WRITE on the unified chain — read-only
      // stop-order (unified switch off) forbids it. The mounted-probe answer
      // gates it here; the server refuses the route as well.
      if (capabilitiesRef.current?.unifiedAvailable !== true) {
        const refused: WischoicerPaymentAttemptResult = { kind: 'error' }
        if (mountedRef.current) setAttemptResult(refused)
        return refused
      }
      // #244 R3: an answer is only applied to the order it was asked for,
      // under the intent and the login state that asked.
      const stamp = stampIntent()
      const clientRequestId = clientRequestIdRef.current
      if (!stamp || !clientRequestId) {
        return { kind: 'error' }
      }

      // #244 R3: the code on record when this switch is asked for.
      const baseline = liveCodeFor(clientRequestId, orderNo)
      const asCode = (held: LiveCode): CodeResult => ({
        kind: 'code',
        codeUrl: held.codeUrl,
        ...(typeof held.attemptSeq === 'number'
          ? { attemptSeq: held.attemptSeq }
          : {}),
      })
      let result: WischoicerPaymentAttemptResult
      let landed: LandedCode = { verdict: 'none' }
      try {
        // #244 R3: switches of ONE order are serialized — across the user's
        // tabs by the Web Locks API, at least within this tab — and the lock
        // is held until the answer's code is on record. A switch that waited
        // for another one finds that one's code on record and adopts it
        // instead of switching again: every switch closes the code that was
        // live before, the one the user may be scanning in the other tab.
        const switched = await withPaymentCodeSwitch(orderNo, async () => {
          const waiting = liveCodeFor(clientRequestId, orderNo)
          if (waiting && !sameCode(waiting, baseline)) {
            return { result: asCode(waiting), landed }
          }
          const res = await createWischoicerUnifiedPaymentAttempt(orderNo)
          const answer = parseWischoicerPaymentAttempt(res.status, res.body)
          if (answer.kind !== 'code') return { result: answer, landed }
          // #244 R3: whether the answer's code goes on record is decided
          // against the slot as it is NOW, under the user's lock. It replaces
          // the code on record only when it is provably the later one: the
          // server numbers every code, and an answer that cannot be shown to
          // be later — one without a number, or one the slot has outgrown
          // (another tab switched again, or an older switch answered late) —
          // was closed by the code on record. That one is what the tab shows;
          // the answer is written nowhere.
          const settled = await withPendingRechargeSlot(
            stamp.subject,
            (): LandedCode => {
              const pending = readPendingRecharge(stamp.subject)
              if (
                !pending ||
                pending.clientRequestId !== clientRequestId ||
                pending.orderNo !== orderNo
              ) {
                // Not this order's record any more: nothing to write — and
                // nothing on record to trust over the answer.
                return { verdict: 'none' }
              }
              const onRecord: LiveCode | null = pending.codeUrl
                ? { codeUrl: pending.codeUrl, attemptSeq: pending.attemptSeq }
                : null
              if (onRecord && !isLaterPaymentCode(answer, onRecord)) {
                return { verdict: 'kept', shown: asCode(onRecord) }
              }
              // The login state or the intent changed while the request was
              // out: the answer is not this session's to write back.
              if (isStaleAnswer(stamp)) return { verdict: 'none' }
              return writePendingRecharge({
                ...pending,
                uid: stamp.subject,
                codeUrl: answer.codeUrl,
                attemptSeq: answer.attemptSeq,
              })
                ? { verdict: 'stored' }
                : { verdict: 'none' }
            }
          )
          return { result: answer, landed: settled }
        })
        result = switched.result
        landed = switched.landed
      } catch {
        result = { kind: 'error' }
        landed = { verdict: 'none' }
      }
      if (!mountedRef.current) return result
      if (isStaleAnswer(stamp) || orderRef.current?.orderNo !== orderNo) {
        // Only a CREDITED order changed the balance; "paid, still crediting"
        // is not a credit yet.
        settleStaleAnswer(
          stamp,
          result.kind === 'alreadyPaid' &&
            getWischoicerRechargePhase(result.status) === 'success'
            ? orderNo
            : null
        )
        return result
      }
      // #244 R3: an order that reached a terminal phase meanwhile (the poll
      // found it paid) has no code to show — the switch was closed with the
      // order — so a code answered for it is applied nowhere.
      if (
        result.kind === 'code' &&
        isWischoicerRechargeTerminal(
          getWischoicerRechargePhase(orderRef.current?.status)
        )
      ) {
        return result
      }
      setAttemptResult(result)

      if (result.kind !== 'code') {
        const current = orderRef.current
        if (result.kind === 'alreadyPaid') {
          // Authoritative paid discovery during the switch: push the order into
          // the matching phase; the poller takes over from here.
          if (current && current.orderNo === orderNo && result.status) {
            const merged = toSafeRechargeView({
              ...current,
              status: result.status,
            })
            const { nextPhase } = applyOrder(merged)
            tickCountdown(nowSeconds())
            handleTerminalPhase(nextPhase, { clientRequestId, orderNo })
          }
          return result
        }
        // #125 R1 (m2): a failed manual fetch must surface its protocol outcome —
        // never silently swallow it (the dialog renders the message too).
        const msg = attemptErrorMessage(result)
        if (msg && current && current.orderNo === orderNo) {
          setError(msg)
        }
        return result
      }

      // A code the slot held against the answer is what the tab shows.
      const shown = landed.verdict === 'kept' ? landed.shown : result
      const current = orderRef.current
      if (shown !== result) setAttemptResult(shown)
      if (current && current.orderNo === orderNo) {
        // An adopted code says nothing about the pay window: only the answer
        // to this very switch does.
        const expireUpdate =
          shown === result && result.expireTime !== undefined
            ? { expireTime: result.expireTime }
            : {}
        const merged = toSafeRechargeView({
          ...current,
          codeUrl: shown.codeUrl,
          ...expireUpdate,
        })
        orderRef.current = merged
        setOrder(merged)
        // #125 R1 (B-1): the live code is on record (written under the lock
        // above), so a page refresh recovers it instead of issuing a new one.
        attemptSeqRef.current = shown.attemptSeq
        // #125 R2 (S2): a code now renders in the dialog — clear the stale
        // "QR fetch failed" copy from an earlier failed attempt.
        setError(null)
      }
      return shown
    },
    [
      applyOrder,
      attemptErrorMessage,
      handleTerminalPhase,
      isStaleAnswer,
      liveCodeFor,
      settleStaleAnswer,
      stampIntent,
      tickCountdown,
    ]
  )

  // #244 R3: another tab of this user changed the slot — it switched the code
  // of the order on screen here (closing the one shown) — or the tab itself
  // wrote it. Whatever is on record for the order on screen is the live code;
  // the screen follows it.
  const syncLiveCode = useCallback(async () => {
    const stamp = stampIntent()
    const clientRequestId = clientRequestIdRef.current
    if (!stamp || !clientRequestId || !unifiedRef.current) return
    await withPendingRechargeSlot(stamp.subject, () => {
      const current = orderRef.current
      if (
        !current?.orderNo ||
        isWischoicerRechargeTerminal(getWischoicerRechargePhase(current.status))
      ) {
        return
      }
      const live = liveCodeFor(clientRequestId, current.orderNo)
      if (!live || live.codeUrl === current.codeUrl) return
      const merged = toSafeRechargeView({ ...current, codeUrl: live.codeUrl })
      orderRef.current = merged
      setOrder(merged)
      attemptSeqRef.current = live.attemptSeq
    })
  }, [liveCodeFor, stampIntent])

  useEffect(() => {
    if (!loginSubject) return
    return onPendingRechargeChange(loginSubject, () => {
      void syncLiveCode()
    })
  }, [loginSubject, syncLiveCode])

  // Mount: probe the ordering capabilities (#244) and the price — once per
  // mount. #244 R3: the recovery of a persisted intent is separate (below): it
  // belongs to the signed-in user, not to the mount.
  useEffect(() => {
    let cancelled = false
    // #244 R3: the intent on record at mount, for the user signed in at
    // mount — what the recovery below starts from once the probes settled.
    const atMount = mountedSubjectRef.current
    recoveryStartRef.current = {
      subject: atMount,
      own: atMount ? readPendingRecharge(atMount) : null,
    }
    void (async () => {
      // #244: the capability endpoint replaces the legacy-list probe. Anything
      // but a readable 200 envelope (404 / 5xx / timeout / malformed) is
      // fail-closed: no ordering, no recovery, never a legacy attempt.
      const capsRes = await getWischoicerRechargeCapabilities()
      if (cancelled || !mountedRef.current) return
      const caps = toSafeRechargeCapabilities(capsRes.status, capsRes.body)
      capabilitiesRef.current = caps
      setCapabilities(caps)
      setAvailable(caps ? caps.unifiedAvailable || caps.legacyAvailable : false)
      if (!caps) return

      // Read-only promotion config. Fail-closed: any failure disables ordering
      // so no order is created at an unverified price.
      try {
        const res = await getWischoicerRechargePromotion()
        if (cancelled || !mountedRef.current) return
        setPromotionLoading(false)
        if (res?.success && res.data) {
          const promotion = toSafePromotion(res.data)
          if (promotion) {
            setPromotion(promotion)
          } else {
            // Invalid config (e.g. out-of-range basis points on HTTP 200):
            // fail closed instead of assuming full price.
            setPromotionUnavailable(true)
          }
        } else {
          setPromotionUnavailable(true)
        }
      } catch {
        if (!cancelled && mountedRef.current) {
          setPromotionLoading(false)
          setPromotionUnavailable(true)
        }
      }
      if (cancelled || !mountedRef.current) return
      setProbed(true)
    })()
    return () => {
      cancelled = true
    }
  }, [])

  // Recover an in-flight intent — for the user who is signed in (#244 R3),
  // once the probes settled, and again for each user who signs in while the
  // hook stays mounted. The intent recovers on its own channel only while that
  // channel is available, and only an AUTHORITATIVE answer may drop it (the
  // order is gone for good, or the server states no order exists under the
  // key). A route 404 / 503 / timeout is not an answer: the intent is held,
  // never cleared, so the next mount can still recover it.
  useEffect(() => {
    if (!probed || !loginSubject) return
    const subject = loginSubject
    let cancelled = false
    // The intent that was on record when this subject became current — never
    // one a concurrent createOrder or another tab wrote since (that would be
    // a double-POST race). An identity that became ready without a user
    // switch has no snapshot: it is read now, before any await.
    const start = recoveryStartRef.current
    const own =
      start && start.subject === subject
        ? start.own
        : readPendingRecharge(subject)
    // #244: until recovery settles the intent is neither resolved nor held —
    // createOrder refuses in that window (a create racing its own recovery
    // could double-POST the same intent).
    recoveringRef.current = own !== null
    setRecovering(own !== null)
    if (!own) return
    // Only an intent attributed to this very user may be REPLAYED. A record of
    // the previous build that has no subject can only be read (GET) or held.
    const replayable = isIntentForUser(own, subject)
    // #244 R3: a record that cannot be shown to be this user's holds this
    // user only while its result is UNKNOWN. One that names an order risks
    // nothing by being left alone — it is never replayed, and its owner
    // still finds the order in the history — so it must not block whoever
    // signs in on this browser.
    const holdsUser = replayable || !own.orderNo
    // #244 R3: from here on the persisted intent is THE current one — an
    // answer this session is still holding for an earlier intent is stale.
    intentVersionRef.current += 1
    const stamp: IntentStamp = {
      subject,
      version: intentVersionRef.current,
    }
    void (async () => {
      try {
        // The probes above were async: the login state may have changed meanwhile.
        if (cancelled || isStaleAnswer(stamp)) return
        const action = resolveRecoveryAction(own, capabilitiesRef.current)
        if (action === 'none') return
        if (
          action === 'pending-verification' ||
          action === 'hold' ||
          (action === 'repost-unified' && !replayable)
        ) {
          // key-only LEGACY intent (never replayed), a unified intent while
          // the unified chain is not available (no blind GET / re-POST onto a
          // route that may not be mounted), or — #244 R3 — a key-only record
          // of the previous build that cannot be shown to be this user's
          // (re-POSTing it could turn another user's request key into an
          // order of this session). Keep it persisted and let authorized staff
          // verify it by the original request key; the recharge-history dialog
          // re-reads the new history endpoint on open. Never guess a match by
          // amount, never auto-clear or rebuild (#244).
          if (holdsUser) {
            holdIntent(own, own.orderNo ? 'unresolved-order' : 'unknown-result')
          }
          return
        }

        let data: WischoicerWalletRechargeView | null = null
        // #125/#244: an intent recovers on its own channel only.
        const isUnified = own.unified === true
        // #125 R1 (B-1/m3): the code persisted before the refresh is still the
        // live one — reusing it avoids a real switch (which would close the
        // code the user may already be scanning).
        attemptSeqRef.current = own.attemptSeq
        if (action === 'get-unified') {
          const res = await getWischoicerUnifiedRecharge(own.orderNo as string)
          // #244 R3: the login state may have changed while the read was in
          // flight — its answer is then not this session's to apply.
          if (cancelled || isStaleAnswer(stamp)) return
          const parsed = parseWischoicerUnifiedOrder(res.status, res.body)
          if (parsed.kind === 'order') {
            data = parsed.order
          } else if (parsed.kind !== 'notFound') {
            // Route 404 (the façade was switched off after the probe), 503 or
            // a timeout: the service did not answer — NOT a lost order. Keep
            // the intent persisted and show the stored order as unresolved.
            if (holdsUser) {
              holdIntent(own, 'unresolved-order')
            }
            return
          }
          // 'notFound' falls through: authoritative — see below.
        } else if (action === 'get-history') {
          // #244: a legacy-origin orderNo is read through the NEW history
          // detail endpoint — the legacy order GET no longer exists.
          const res = await getWischoicerRechargeHistoryDetail(
            own.orderNo as string
          )
          if (cancelled || isStaleAnswer(stamp)) return
          const detail = parseWischoicerHistoryDetail(res.status, res.body)
          if (detail.kind === 'order') {
            data = detail.order
          } else if (detail.kind !== 'notFound') {
            // Transient (503 / timeout / route 404 / unknown shape): this is
            // not a lost order — keep the intent persisted for the next mount.
            if (holdsUser) {
              holdIntent(own, 'unresolved-order')
            }
            return
          }
          // 'notFound' falls through: definitive — see below.
        } else {
          // 'repost-unified': the IDENTICAL request (same key, channel and
          // amount — idempotent on the server) for an order whose create
          // response dropped; allowed only while the server reports unified
          // available (checked by resolveRecoveryAction above).
          // #244 R3: the repeat is put on record BEFORE it is sent — under
          // the user's lock, against the record as the slot holds it now
          // (never the snapshot taken at mount: another tab may have
          // upgraded it since). A refusal that arrives late for the FIRST
          // request under this key then leaves the record alone (see
          // createOrder). Not on record, not sent.
          const marked = await withPendingRechargeSlot(subject, () =>
            markPendingRechargeRetried(own.clientRequestId, subject)
          )
          if (cancelled || isStaleAnswer(stamp)) return
          if (!marked) {
            // Another tab finished or dropped this intent while the probes
            // ran — nothing is left to repeat — unless the record is merely
            // not writable: then it stays, held like any unknown result.
            if (
              readPendingRecharge(subject)?.clientRequestId ===
                own.clientRequestId &&
              holdsUser
            ) {
              holdIntent(own, 'unknown-result')
            }
            return
          }
          const res = await createWischoicerUnifiedRecharge({
            clientRequestId: own.clientRequestId,
            amountCents: own.amountCents,
          })
          if (cancelled || isStaleAnswer(stamp)) return
          // `repeated`: no refusal of this attempt can speak for the lost one.
          const outcome = classifyWischoicerCreateOutcome(
            'unified',
            res.status,
            res.body,
            true
          )
          if (outcome.kind === 'order') {
            data = outcome.order
          } else {
            // #244: anything short of an order — a refusal, a route 404/503,
            // a timeout — is an UNKNOWN result for the lost attempt: never
            // downgrade to legacy, never drop the intent. (A repeated request
            // is never classified `rejected`; only an order answers it.)
            holdIntent(own, 'unknown-result')
            return
          }
        }

        if (!data) {
          // Authoritative not-found for a known orderNo. The current user's
          // OWN record is definitively gone: drop it, and only its own record
          // (#244 R3). A record without a subject is not this session's to
          // drop — the server gives the same answer for "not yours" as for
          // "gone". (Anything that merely failed to answer returned above.)
          if (replayable) {
            await withPendingRechargeSlot(subject, () => {
              // Checked again inside the lock: the login state may have
              // changed while this waited for it — then nothing is cleared.
              if (cancelled || isStaleAnswer(stamp)) return false
              return clearPendingRecharge(
                { clientRequestId: own.clientRequestId },
                subject
              )
            })
          }
          return
        }

        // #125 R1 (B-1/m3): a unified detail never carries codeUrl — if a
        // persisted code belongs to this same order, show it instead of
        // hitting the switch entry again. #244 R3: the slot is read again
        // here, not just the snapshot taken at mount — another tab of this
        // user may have recovered this very intent meanwhile and holds the
        // code it fetched, which is still the live one (a switch closes the
        // code the user may already be scanning over there).
        const recovered = data
        const recoveredView = toSafeRechargeView(data)
        // #244 R3: the slot decides which intent is the current one — in every
        // tab of this user. The record this recovery started from must still
        // be on record under its key when the answer lands: one that another
        // tab moved on from, or dropped (the order was dismissed over there)
        // while this read was in flight, is not brought back by a late answer.
        // Only a credit of that earlier order still refreshes the balance,
        // silently. The checks run again inside the lock: this answer may have
        // waited for it while the login state changed.
        const landed = await withPendingRechargeSlot(subject, () => {
          if (cancelled || isStaleAnswer(stamp)) {
            return { landed: false, kept: null }
          }
          if (
            readPendingRecharge(subject)?.clientRequestId !==
            own.clientRequestId
          ) {
            return { landed: false, kept: null }
          }
          const kept =
            liveCodeFor(own.clientRequestId, recovered.orderNo) ??
            (own.orderNo === recovered.orderNo && own.codeUrl ? own : null)
          // Upgrade the persisted intent with orderNo / expireTime. #244 R3: the
          // record names this user as its subject — the server has just answered
          // for this order under this very session — which is also what moves a
          // record of the previous build into this user's own slot.
          writePendingRecharge({
            clientRequestId: own.clientRequestId,
            amountCents: own.amountCents,
            uid: subject,
            orderNo: recoveredView.orderNo,
            expireTime: recoveredView.expireTime,
            ...(isUnified ? { unified: true } : {}),
            ...(isUnified && kept?.codeUrl
              ? { codeUrl: kept.codeUrl, attemptSeq: kept.attemptSeq }
              : {}),
          })
          return { landed: true, kept }
        })
        if (cancelled || isStaleAnswer(stamp)) return
        if (!landed.landed) {
          settleStaleAnswer(
            stamp,
            getWischoicerRechargePhase(recoveredView.status) === 'success'
              ? recoveredView.orderNo
              : null
          )
          return
        }
        if (isUnified && !recovered.codeUrl && landed.kept?.codeUrl) {
          data = toSafeRechargeView({ ...data, codeUrl: landed.kept.codeUrl })
          attemptSeqRef.current = landed.kept.attemptSeq
        }
        const { safe, nextPhase } = applyOrder(data)
        unifiedRef.current = isUnified
        setIsUnified(isUnified)
        releaseHold()
        clientRequestIdRef.current = own.clientRequestId
        // Only a recovered unified order that is still payable and has NO
        // reusable code needs its QR fetched; with a code this mount does not
        // touch the switch entry — nor for an order that is already terminal
        // (nothing can be paid with a code for it).
        if (
          isUnified &&
          safe.orderNo &&
          !safe.codeUrl &&
          !isWischoicerRechargeTerminal(nextPhase)
        ) {
          const attempt = await fetchPaymentAttempt(safe.orderNo)
          if (cancelled || isStaleAnswer(stamp)) return
          if (attempt.kind !== 'code' && attempt.kind !== 'alreadyPaid') {
            const msg = attemptErrorMessage(attempt)
            if (msg) setError(msg)
          }
        }
        tickCountdown(nowSeconds())
        handleTerminalPhase(nextPhase, {
          clientRequestId: own.clientRequestId,
          orderNo: safe.orderNo,
        })
      } catch {
        // Transport failure (timeout / network): the service did not answer.
        // The intent is neither dropped nor retried here — hold it so no new
        // order can replace one that may exist, and let the next mount (or a
        // later refresh, once the channel is back) recover it.
        if (!cancelled && !isStaleAnswer(stamp) && holdsUser) {
          holdIntent(own, own.orderNo ? 'unresolved-order' : 'unknown-result')
        }
      } finally {
        // A run that was cancelled (the subject changed, or the hook went
        // away) leaves the busy state to the run that follows it.
        if (!cancelled) {
          recoveringRef.current = false
          if (mountedRef.current) setRecovering(false)
        }
      }
    })()
    return () => {
      cancelled = true
    }
  }, [
    applyOrder,
    attemptErrorMessage,
    fetchPaymentAttempt,
    handleTerminalPhase,
    holdIntent,
    isStaleAnswer,
    liveCodeFor,
    loginSubject,
    probed,
    releaseHold,
    settleStaleAnswer,
    tickCountdown,
  ])

  // Polling + 1s countdown clock while an order is live and non-terminal.
  // Depends on orderNo + phase only, so it does not tear down on every poll.
  useEffect(() => {
    const orderNo = order?.orderNo
    if (!orderNo) return
    if (isWischoicerRechargeTerminal(phase)) return

    let cancelled = false
    const clock = setInterval(() => {
      if (!cancelled && mountedRef.current) {
        tickCountdown(nowSeconds())
      }
    }, 1000)
    const poll = setInterval(() => {
      if (!cancelled && mountedRef.current) {
        void pollOnce(orderNo)
      }
    }, POLL_INTERVAL_MS)

    return () => {
      cancelled = true
      clearInterval(clock)
      clearInterval(poll)
    }
  }, [order?.orderNo, phase, pollOnce, tickCountdown])

  const placeOrder = useCallback(
    async (amountCents: number): Promise<boolean> => {
      setError(null)

      // #244 R3: the subject is the logged-in user. Without a ready identity
      // no order may be placed — it could be neither attributed to a user nor
      // kept apart from another user's intent, so a lost answer could never be
      // recovered safely.
      const subject = getCurrentWischoicerUserId()
      if (!subject) {
        const msg = i18next.t(
          'Recharge is temporarily unavailable, please try again later'
        )
        setError(msg)
        toast.error(msg)
        return false
      }

      // #244 fail-closed channel selection: an order is placed ONLY on a chain
      // the capabilities endpoint confirmed. Unknown capabilities or both
      // chains off → no order at all; the legacy POST is never a fallback of a
      // failed unified attempt. Checked before the price gates so a direct
      // call against a closed wallet surfaces the honest refusal.
      const channel = resolveWischoicerOrderChannel(capabilitiesRef.current)
      if (!channel) {
        const msg = i18next.t(
          'Recharge is temporarily unavailable, please try again later'
        )
        setError(msg)
        toast.error(msg)
        return false
      }

      // Fail-closed: never create an order when pricing is unavailable.
      if (promotionUnavailable) {
        const msg = i18next.t('Price unavailable, please try again later')
        setError(msg)
        toast.error(msg)
        return false
      }
      // Still in flight: the price is not confirmed yet, so silently refuse
      // (the disabled tier buttons make this a backstop for direct calls).
      if (promotionLoading) {
        return false
      }

      // UI guard only (#125): any whole yuan within the unified bounds — the
      // server still enforces its authoritative gate per chain (the legacy
      // six-tier gate rejects non-tier amounts when the unified façade is off).
      if (!isWischoicerUnifiedAmountCents(amountCents)) {
        const msg = i18next.t(
          'Recharge amount must be a whole number between 1 and 100000 yuan'
        )
        setError(msg)
        toast.error(msg)
        return false
      }

      // #244: while mount recovery of a persisted intent is still in flight the
      // intent is neither resolved nor held — refuse (the card disables the
      // ordering controls meanwhile; this is the backstop for direct calls).
      if (recoveringRef.current) {
        return false
      }

      // ---- the slot decides, under this user's lock (#244 R3): read, decide
      // and write are one step, so two tabs of this user never interleave
      // here — a first write landing between another tab's check and its own
      // write, a retry registered between another tab's check and its removal.
      const plan = await withPendingRechargeSlot(subject, (): CreatePlan => {
        // A slot that cannot be READ is not an empty one: whether an
        // unresolved intent is in it is then unknown — no key is minted and
        // no order is placed over it.
        const slot = inspectPendingRecharge(subject)
        if (slot.state === 'unavailable') return { kind: 'unavailable' }
        const persisted = slot.state === 'record' ? slot.record : null
        const ownIntent = isIntentForUser(persisted, subject) ? persisted : null
        // #244 R3: a record of the previous build that cannot be shown to be
        // this user's. While its result is UNKNOWN it is never cleared and never
        // replayed under this session, and no new order may replace it. A record
        // that names an order is only a pointer to that order: left alone it
        // holds nobody, and this user's new intent goes to this user's own slot.
        if (persisted && !ownIntent && !persisted.orderNo) {
          holdIntent(persisted, 'unknown-result')
          return { kind: 'held' }
        }
        // A hold lives on its persisted record: once that record is gone, or was
        // replaced by another intent (resolved in another tab), the hold is
        // orphaned.
        const held = heldIntentRef.current
        if (held && held.clientRequestId !== persisted?.clientRequestId) {
          releaseHold()
        }
        const decision = resolveCreateIntent(
          ownIntent,
          amountCents,
          channel,
          heldIntentRef.current === null
        )
        if (decision.kind === 'blocked') {
          return { kind: 'blocked', reason: decision.reason }
        }
        const { clientRequestId } = decision

        // Persist the intent BEFORE the POST so a lost response is recoverable.
        // A reused key already has its record and is left untouched: a key-only
        // intent is re-POSTed as the identical request, and a resolved intent
        // keeps its orderNo (its re-fetch is idempotent, and the known order must
        // stay recoverable if that re-fetch itself fails). For a new intent the
        // channel flag goes in now, not after the response.
        if (!decision.reused) {
          // #244 R3: "not stored" is "not sent". An intent that is not reliably
          // on record before the request could never be recovered if the answer
          // were lost — so no order is placed at all.
          const stored = writePendingRecharge({
            clientRequestId,
            amountCents,
            uid: subject,
            ...(channel === 'unified' ? { unified: true } : {}),
          })
          if (!stored) return { kind: 'not-stored' }
          // A fresh key is a new intent: whatever this session issued for an
          // earlier intent is stale against its answers from here on.
          intentVersionRef.current += 1
          return { kind: 'send', clientRequestId, reused: false, ownIntent }
        }
        if (ownIntent && !ownIntent.orderNo) {
          // #244 R3: the identical request goes out a second time. That is put
          // on record first — against the record as the slot holds it NOW — so
          // a refusal arriving late for the FIRST request leaves the record
          // alone (see below): this request may have been served. Not on
          // record, not sent.
          if (!markPendingRechargeRetried(clientRequestId, subject)) {
            return { kind: 'not-stored' }
          }
        }
        return { kind: 'send', clientRequestId, reused: true, ownIntent }
      })
      if (!mountedRef.current) return false

      if (plan.kind === 'held' || plan.kind === 'blocked') {
        const msg = unresolvedIntentMessage(
          plan.kind === 'held' ? 'unknown-result' : plan.reason
        )
        setError(msg)
        toast.error(msg)
        return false
      }
      if (plan.kind === 'unavailable' || plan.kind === 'not-stored') {
        const msg = i18next.t(
          'Recharge is temporarily unavailable, please try again later'
        )
        setError(msg)
        toast.error(msg)
        return false
      }
      const { clientRequestId, reused, ownIntent } = plan

      // #244 R3: the login state may have changed while the section waited for
      // the lock. Nothing is sent under a session that is no longer the
      // caller's, and the record written for it goes away again — only that
      // one: still key-only, never sent.
      if (getCurrentWischoicerUserId() !== subject) {
        if (!reused) {
          void withPendingRechargeSlot(subject, () => {
            const written = readPendingRecharge(subject)
            if (
              written?.clientRequestId === clientRequestId &&
              !written.orderNo &&
              written.retried !== true
            ) {
              clearPendingRecharge({ clientRequestId }, subject)
            }
          })
        }
        return false
      }

      const stamp: IntentStamp = {
        subject,
        version: intentVersionRef.current,
      }
      clientRequestIdRef.current = clientRequestId

      // A resolved intent is only ever re-fetched for its KNOWN order; remember
      // that order so a failed re-fetch can keep it on screen. #244 R3: only
      // when it is the order this tab actually has on screen — the slot may
      // meanwhile name another tab's order (same amount, other key), and that
      // order must never be shown, polled or cleared under another one's
      // number.
      const knownRecord =
        reused && ownIntent?.orderNo ? ownIntent : null
      const knownOrder =
        knownRecord && orderRef.current?.orderNo === knownRecord.orderNo
          ? orderRef.current
          : null

      orderRef.current = null
      setOrder(null)
      setPhase('pending_payment')
      setExpired(false)
      setRemainingSeconds(0)
      setAttemptResult(null)
      attemptSeqRef.current = undefined

      setCreating(true)
      // Only a create that took the busy flag takes a run number: a call that
      // returned early above must not take the flag from the one in flight.
      const run = ++createRunRef.current
      try {
        const isUnified = channel === 'unified'
        let outcome: WischoicerCreateOutcome
        try {
          if (isUnified) {
            const unifiedRes = await createWischoicerUnifiedRecharge({
              clientRequestId,
              amountCents,
            })
            // A reused key repeats an earlier attempt: only an order answers
            // it (see classifyWischoicerCreateOutcome).
            outcome = classifyWischoicerCreateOutcome(
              'unified',
              unifiedRes.status,
              unifiedRes.body,
              reused
            )
          } else {
            // Explicit legacy compat mode: the server reported
            // unifiedAvailable:false AND legacyAvailable:true.
            const res = await createWischoicerRecharge({
              clientRequestId,
              amountCents,
            })
            outcome = classifyWischoicerCreateOutcome(
              'legacy',
              res.status,
              res.body,
              reused
            )
          }
        } catch {
          // Not even an HTTP status came back (network / timeout): the request
          // may still have reached the server — an unknown result, never "no
          // order".
          outcome = { kind: 'unknown', message: null }
        }
        // #244 R3: an answer that arrives for an earlier intent or an earlier
        // login state is not this one's to apply — nothing is written back.
        if (isStaleAnswer(stamp)) {
          settleStaleAnswer(
            stamp,
            outcome.kind === 'order' &&
              getWischoicerRechargePhase(outcome.order.status) === 'success'
              ? outcome.order.orderNo
              : null
          )
          return false
        }

        if (outcome.kind !== 'order') {
          // A resolved intent whose known order is merely re-fetched keeps its
          // orderNo: whatever this attempt answered, that order is still known.
          const knownOrderKept = knownOrder !== null
          if (outcome.kind === 'rejected' && !knownOrderKept) {
            // #244: AUTHORITATIVE refusal of a FIRST request — the server
            // states no order exists under this key (every gate runs before
            // the order is persisted), so the key-only intent is not an
            // unknown result and is dropped. (A repeated request is never
            // `rejected`; a known order is never dropped by a re-fetch.)
            // #244 R3: a refusal speaks for THIS request only, and the slot
            // is read again — under the user's lock, so that the read and the
            // conditional removal are one step. A retry another tab registers
            // meanwhile waits for it: it either finds the key gone (nothing
            // left to repeat) or is already on record when the read happens
            // (once an identical request under the same key went out again,
            // the record stays and is held for verification. The check runs
            // again inside the lock: the login state may have changed while
            // the refusal waited for it — an answer of an earlier login state
            // clears nothing.
            const refusal = await withPendingRechargeSlot(subject, () => {
              if (!mountedRef.current || isStaleAnswer(stamp)) {
                return { verdict: 'none' as const }
              }
              const current = readPendingRecharge(subject)
              if (current?.clientRequestId !== clientRequestId) {
                return { verdict: 'none' as const }
              }
              if (!current.orderNo && current.retried !== true) {
                // Did the storage let the record go? One that stays behind is
                // still an unresolved intent: it is held like any unknown
                // result, never reported as cleared.
                return clearPendingRecharge({ clientRequestId }, subject)
                  ? { verdict: 'cleared' as const }
                  : {
                      verdict: 'held' as const,
                      record: current,
                      reason: 'unknown-result' as const,
                    }
              }
              return {
                verdict: 'held' as const,
                record: current,
                reason: (current.orderNo
                  ? 'unresolved-order'
                  : 'unknown-result') as HeldIntentReason,
              }
            })
            if (!mountedRef.current) return false
            if (isStaleAnswer(stamp)) return false
            // A hold without its persisted record is already orphaned.
            if (refusal.verdict === 'cleared') {
              releaseHold()
            } else if (refusal.verdict === 'held') {
              holdIntent(refusal.record, refusal.reason)
            } else {
              releaseHold()
            }
          } else if (outcome.kind !== 'rejected' && !knownOrderKept) {
            // #244: UNKNOWN result — the server may already hold an order under
            // this key. The record written before the POST already carries the
            // original key and channel; hold the intent on them so no ordinary
            // retry, refresh or channel switch can overwrite it or place a
            // second order.
            // #244 R3: a record that names an order this tab does NOT have on
            // screen is no unknown result — that order is still known: it is
            // held as unreadable, and the record is left exactly as it is.
            holdIntent(
              knownRecord ?? {
                clientRequestId,
                amountCents,
                uid: subject,
                ...(isUnified ? { unified: true } : {}),
              },
              knownRecord ? 'unresolved-order' : 'unknown-result'
            )
          }
          if (knownOrder) {
            // The failed re-fetch says nothing about the known order: keep it
            // on screen (its intent still carries the orderNo).
            orderRef.current = knownOrder
            setOrder(knownOrder)
            setPhase(getWischoicerRechargePhase(knownOrder.status))
            tickCountdown(nowSeconds())
          }
          // Server already mapped any internal code to a safe message. The one
          // exception is an unknown result on a key-only LEGACY intent: the
          // server copy says "try again later", which is exactly what must not
          // be done — the verification notice replaces it.
          const fallback =
            isUnified || knownOrderKept
              ? i18next.t('Recharge failed, please try again')
              : i18next.t(
                  'Your previous recharge is pending verification. Please check your recharge history or contact support.'
                )
          const msg =
            (isUnified || outcome.kind === 'rejected') && outcome.message
              ? outcome.message
              : fallback
          setError(msg)
          toast.error(msg)
          return false
        }

        // The answer names this request's order. #244 R3: before anything of
        // it is applied, the slot is checked and the record written under the
        // user's lock — the slot decides which intent is the current one, in
        // every tab of this user. One that another tab moved on to another
        // intent while this request was out makes this answer a stale one:
        // nothing goes on screen, no code is switched, nothing is written.
        // Only a credit of that earlier order still refreshes the balance.
        // The check runs again inside the lock: an answer may have waited for
        // it while the login state changed.
        const answered = outcome.order
        const landed = await withPendingRechargeSlot(subject, () => {
          if (!mountedRef.current || isStaleAnswer(stamp)) {
            return { applied: false as const }
          }
          // The record this request was sent under must still be on record.
          // One that is gone — the order was dismissed in another tab of this
          // user, which resolved this very intent meanwhile — is not brought
          // back by a late answer, and neither is the order.
          if (
            readPendingRecharge(subject)?.clientRequestId !== clientRequestId
          ) {
            return { applied: false as const }
          }
          // #244 R3: a code the slot already holds for this very order is
          // still the live one — the same rule as mount recovery (a switch
          // closes the code the user may already be scanning).
          const live = isUnified
            ? liveCodeFor(clientRequestId, answered.orderNo)
            : null
          const safe = toSafeRechargeView(
            live ? { ...answered, codeUrl: live.codeUrl } : answered
          )
          const nextPhase = getWischoicerRechargePhase(safe.status)
          // Only keep the intent for a still-live order; a terminal response
          // (incl. an immediate SUCCESS returned on retry) is handled below.
          if (!isWischoicerRechargeTerminal(nextPhase)) {
            writePendingRecharge({
              clientRequestId,
              amountCents,
              uid: subject,
              orderNo: safe.orderNo,
              expireTime: safe.expireTime,
              ...(isUnified ? { unified: true } : {}),
              ...(isUnified && safe.codeUrl
                ? { codeUrl: safe.codeUrl, attemptSeq: live?.attemptSeq }
                : {}),
            })
          }
          return { applied: true as const, live, safe, nextPhase }
        })
        if (isStaleAnswer(stamp)) return false
        if (!landed.applied) {
          settleStaleAnswer(
            stamp,
            getWischoicerRechargePhase(answered.status) === 'success'
              ? answered.orderNo
              : null
          )
          return false
        }
        // The answer puts this intent back on screen — the user may have
        // dismissed it while the request was in flight — so it is the current
        // one again for the code fetch and the terminal handling below.
        clientRequestIdRef.current = clientRequestId
        const { safe, nextPhase } = applyOrder(landed.safe)
        attemptSeqRef.current = landed.live?.attemptSeq
        unifiedRef.current = isUnified
        setIsUnified(isUnified)
        releaseHold()
        // A unified order carries no QR code: fetch it right away so the
        // dialog can render — unless the live code the slot already held was
        // kept above. Failure keeps the order (polling continues) and
        // surfaces a safe retryable message.
        if (
          isUnified &&
          !isWischoicerRechargeTerminal(nextPhase) &&
          safe.orderNo &&
          !safe.codeUrl
        ) {
          const attempt = await fetchPaymentAttempt(safe.orderNo)
          if (isStaleAnswer(stamp)) return false
          if (attempt.kind !== 'code' && attempt.kind !== 'alreadyPaid') {
            const msg = attemptErrorMessage(attempt)
            if (msg) {
              setError(msg)
              toast.error(msg)
            }
          }
        }
        tickCountdown(nowSeconds())
        // Route every create/retry response through the unified terminal
        // handling so an immediate SUCCESS refreshes the balance once and
        // clears the intent (same path the poller and recovery use).
        handleTerminalPhase(nextPhase, {
          clientRequestId,
          orderNo: safe.orderNo,
        })
        return true
      } catch {
        if (!mountedRef.current) return false
        // Unexpected failure after the request was classified (the request
        // itself never throws past the classification above).
        const msg = i18next.t('Recharge failed, please try again')
        setError(msg)
        toast.error(msg)
        return false
      } finally {
        if (createRunRef.current === run && mountedRef.current) {
          setCreating(false)
        }
      }
    },
    [
      applyOrder,
      attemptErrorMessage,
      fetchPaymentAttempt,
      handleTerminalPhase,
      holdIntent,
      isStaleAnswer,
      liveCodeFor,
      promotionLoading,
      promotionUnavailable,
      releaseHold,
      settleStaleAnswer,
      tickCountdown,
      unresolvedIntentMessage,
    ]
  )

  // #244 R3: a second ask for the amount of the create still in flight joins
  // that request. Sent beside it, the second one would repeat the key blind —
  // and its answer could not be told from the first one's (two refusals would
  // leave a "pending verification" behind for an intent the server refused).
  const createOrder = useCallback(
    (amountCents: number): Promise<boolean> => {
      const inFlight = inFlightCreateRef.current
      if (inFlight && inFlight.amountCents === amountCents) {
        return inFlight.promise
      }
      const promise = placeOrder(amountCents)
      inFlightCreateRef.current = { amountCents, promise }
      const release = () => {
        if (inFlightCreateRef.current?.promise === promise) {
          inFlightCreateRef.current = null
        }
      }
      void promise.then(release, release)
      return promise
    },
    [placeOrder]
  )

  // Forget the order on screen — and nothing else: no persisted record is
  // touched here.
  const forgetOrder = useCallback(() => {
    // #244 R3: a code fetch still out for that order is no busy state of what
    // comes next — its settling clears no later fetch's flag (see fetchQrCode).
    setFetchingCode(false)
    clientRequestIdRef.current = null
    unifiedRef.current = false
    attemptSeqRef.current = undefined
    setAttemptResult(null)
    orderRef.current = null
    setOrder(null)
    setIsUnified(false)
    setPhase('pending_payment')
    setRemainingSeconds(0)
    setExpired(false)
    setError(null)
  }, [])

  const reset = useCallback(() => {
    // #244: a held intent (unknown create result / unreadable order) is never
    // discarded by the UI — an order may exist under its key. Only a resolved
    // intent is cleared, as before.
    const clientRequestId = clientRequestIdRef.current
    const subject = getCurrentWischoicerUserId()
    if (!heldIntentRef.current && clientRequestId && subject) {
      // #244 R3: only the RESOLVED intent this session adopted goes — never a
      // record that merely sits in the slot, and never one whose result is
      // still unknown. Like every conditional delete of the slot it runs under
      // the user's lock.
      void withPendingRechargeSlot(subject, () => {
        const persisted = readPendingRecharge(subject)
        if (
          persisted?.clientRequestId === clientRequestId &&
          persisted.orderNo
        ) {
          clearPendingRecharge({ clientRequestId }, subject)
        }
      })
    }
    forgetOrder()
  }, [forgetOrder])

  // #244 R3: the login state changed while this hook stayed mounted (the app
  // normally unmounts or reloads on a switch — this is the backstop). It is
  // handled the moment the store changes, before anything of the new subject
  // happens: nothing of the previous subject stays on screen, no record is
  // touched, and every answer still in flight for the previous login state is
  // fenced out — also when the same user signs back in before it arrives.
  // (Only a changed user counts: a token renewal of the same user does not.)
  useEffect(() => {
    return useAuthStore.subscribe((state, previous) => {
      if (state.auth.user?.id === previous.auth.user?.id) return
      intentVersionRef.current += 1
      // #244 R3: nothing of the previous subject keeps the new one waiting
      // either: a create or a recovery still out for the previous login state
      // is not busy state of this one. Whether the new subject is busy is
      // read from the new subject's own slot — the recovery that follows this
      // switch (below) settles it.
      inFlightCreateRef.current = null
      setCreating(false)
      const next = identityOf(state.auth)
      const own = next ? readPendingRecharge(next) : null
      recoveryStartRef.current = { subject: next, own }
      const busy = own !== null
      recoveringRef.current = busy
      setRecovering(busy)
      releaseHold()
      forgetOrder()
    })
  }, [forgetOrder, releaseHold])

  const clearError = useCallback(() => setError(null), [])

  const fetchQrCode = useCallback(
    async (orderNo: string): Promise<WischoicerPaymentAttemptResult> => {
      const run = ++fetchRunRef.current
      setFetchingCode(true)
      try {
        return await fetchPaymentAttempt(orderNo)
      } finally {
        // Only the fetch that owns the flag clears it.
        if (mountedRef.current && fetchRunRef.current === run) {
          setFetchingCode(false)
        }
      }
    },
    [fetchPaymentAttempt]
  )

  return {
    available,
    capabilities,
    order,
    phase,
    remainingSeconds,
    expired,
    creating,
    fetchingCode,
    attemptResult,
    isUnified,
    pendingVerification: heldIntent?.reason === 'unknown-result',
    heldIntent,
    recovering,
    error,
    promotion,
    promotionLoading,
    promotionUnavailable,
    createOrder,
    fetchQrCode,
    reset,
    clearError,
  }
}
