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
  isIntentForUser,
  isWischoicerRechargeTerminal,
  isWischoicerUnifiedAmountCents,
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
export function getCurrentWischoicerUserId(): string | null {
  const { user, accessToken } = useAuthStore.getState().auth
  if (!user || !accessToken || !Number.isInteger(user.id) || user.id <= 0) {
    return null
  }
  return String(user.id)
}

/** #244 R3: what an async answer must still match to be written back — the
 * login state and the intent that issued the request. */
interface IntentStamp {
  subject: string
  version: number
}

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
   * replayed, overwritten or rebuilt by the browser; the UI shows a safe
   * notice and the request key for authorized verification. */
  pendingVerification: boolean
  /** #244: a persisted intent this session could not resolve. While it is
   * held `createOrder` refuses every request except the identical unified
   * re-POST of a key-only unified intent, and `reset` never clears it. */
  heldIntent: HeldRechargeIntent | null
  /** #244: true while mount recovery of a persisted intent is in flight —
   * the intent is neither resolved nor held yet, so no order may be created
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
 * Late answers (#244 R3): every async answer carries the login state and the
 * intent it was issued for, and is written back only while both are still the
 * current ones — and, for an order read, only while that order is still the
 * one on screen. Clearing removes only the record of the intent the answer was
 * about, never a newer intent that since took over the slot.
 *
 * Balance refresh fires exactly once on SUCCESS, whether the success is learned
 * from polling or from mount recovery. Never surfaces quota / token / internal
 * codes — the server maps those to safe messages, and `toSafeRechargeView`
 * strips anything else.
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
  const successFiredRef = useRef(false)
  // #244 R3: bumped whenever ANOTHER intent becomes the current one (a fresh
  // request key, or a persisted intent adopted on mount). An async answer
  // carries the version it was issued under; one that no longer matches
  // belongs to an earlier intent and is never written back.
  const intentVersionRef = useRef(0)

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

  // #244 R3: every intent of this mount whose credit was already reported —
  // by the ordinary success path or by a late answer. An answer that arrives
  // late for one of them never repeats the balance refresh.
  const staleCreditedRef = useRef<Set<number> | null>(null)

  // Shared terminal handling: SUCCESS clears the intent and refreshes the
  // balance exactly once (whether reached by poll or by mount recovery); other
  // terminal phases just clear the intent. #244 R3: only the record of the
  // intent that reached the terminal phase is cleared — never a newer intent
  // that may hold the slot by now.
  const handleTerminalPhase = useCallback(
    (
      nextPhase: WischoicerRechargePhase,
      intent: { clientRequestId: string }
    ) => {
      const success = nextPhase === 'success'
      if (!success && !isWischoicerRechargeTerminal(nextPhase)) return
      clearPendingRecharge(intent, getCurrentWischoicerUserId())
      if (success && !successFiredRef.current) {
        successFiredRef.current = true
        const creditedIntents = (staleCreditedRef.current ??= new Set<number>())
        creditedIntents.add(intentVersionRef.current)
        onRechargeSuccess?.()
        toast.success(i18next.t('Recharge successful'))
      }
    },
    [onRechargeSuccess]
  )

  // #244 R3: a stale answer is never written back. One thing it reports may
  // still be true for the user on screen — an earlier order of THIS user was
  // credited — and then the balance is really there: it refreshes, silently,
  // once per earlier intent however many of its reads answer late. An order
  // that is only paid (still crediting) is not a credit yet.
  const settleStaleAnswer = useCallback(
    (stamp: IntentStamp, credited: boolean) => {
      if (!credited) return
      if (getCurrentWischoicerUserId() !== stamp.subject) return
      const creditedIntents = (staleCreditedRef.current ??= new Set<number>())
      if (creditedIntents.has(stamp.version)) return
      creditedIntents.add(stamp.version)
      onRechargeSuccess?.()
    },
    [onRechargeSuccess]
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
        if (isStaleAnswer(stamp) || orderRef.current?.orderNo !== orderNo) {
          // #244 R3: the answer belongs to an earlier intent (the user moved
          // on to another order, or dismissed this one) or to an earlier
          // login state. Nothing of it is written back.
          settleStaleAnswer(
            stamp,
            getWischoicerRechargePhase(toSafeRechargeView(view).status) ===
              'success'
          )
          return
        }
        const merged = toSafeRechargeView(view)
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
        handleTerminalPhase(nextPhase, { clientRequestId })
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

  // #125: fetch (or re-fetch) the QR code for the active unified order. The
  // first code and every re-code share one server entry; retries are explicit
  // (user action) so a lost response can never blindly advance a switch.
  // #244 R3: the live code the slot holds for an order of this very request
  // key — null when there is none. A create answer and a unified detail never
  // carry codeUrl; a code that is already live is shown again instead of
  // switching a new one (every switch closes the previous code).
  const liveCodeFor = useCallback(
    (
      clientRequestId: string,
      orderNo: string
    ): { codeUrl: string; attemptSeq?: number } | null => {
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
      let result: WischoicerPaymentAttemptResult
      try {
        const res = await createWischoicerUnifiedPaymentAttempt(orderNo)
        result = parseWischoicerPaymentAttempt(res.status, res.body)
      } catch {
        result = { kind: 'error' }
      }
      if (!mountedRef.current) return result
      if (isStaleAnswer(stamp) || orderRef.current?.orderNo !== orderNo) {
        // Only a CREDITED order changed the balance; "paid, still crediting"
        // is not a credit yet.
        settleStaleAnswer(
          stamp,
          result.kind === 'alreadyPaid' &&
            getWischoicerRechargePhase(result.status) === 'success'
        )
        return result
      }
      setAttemptResult(result)

      const current = orderRef.current
      if (result.kind === 'code') {
        // #244 R3: two switches of one order can answer out of order (two
        // tabs, or two requests in flight). The server numbers them: a code
        // OLDER than the one the slot already holds was closed by that newer
        // switch — the newer one is shown and kept, the late answer is
        // written nowhere.
        const held = liveCodeFor(clientRequestId, orderNo)
        const older =
          !!held &&
          typeof result.attemptSeq === 'number' &&
          typeof held.attemptSeq === 'number' &&
          held.attemptSeq > result.attemptSeq
        const shown =
          older && held
            ? { ...result, codeUrl: held.codeUrl, attemptSeq: held.attemptSeq }
            : result
        if (older) setAttemptResult(shown)
        if (current && current.orderNo === orderNo) {
          const expireUpdate =
            !older && result.expireTime !== undefined
              ? { expireTime: result.expireTime }
              : {}
          const merged = toSafeRechargeView({
            ...current,
            codeUrl: shown.codeUrl,
            ...expireUpdate,
          })
          orderRef.current = merged
          setOrder(merged)
          // #125 R1 (B-1): persist the live code so a page refresh recovers it
          // instead of issuing a new one (every call may close the old code).
          attemptSeqRef.current = shown.attemptSeq
          // #244 R3: only the record of this very intent is upgraded.
          if (!older) {
            const pending = readPendingRecharge(stamp.subject)
            if (
              pending &&
              pending.clientRequestId === clientRequestId &&
              pending.orderNo === orderNo
            ) {
              writePendingRecharge({
                ...pending,
                uid: stamp.subject,
                codeUrl: result.codeUrl,
                attemptSeq: result.attemptSeq,
              })
            }
          }
          // #125 R2 (S2): a code now renders in the dialog — clear the stale
          // "QR fetch failed" copy from an earlier failed attempt.
          setError(null)
        }
        return shown
      }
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
          handleTerminalPhase(nextPhase, { clientRequestId })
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

  // Mount: probe the ordering capabilities (#244) + recover an in-flight
  // intent. The intent recovers on its own channel only while that channel is
  // available, and only an AUTHORITATIVE answer may drop it (the order is
  // gone for good, or the server states no order exists under the key). A
  // route 404 / 503 / timeout is not an answer: the intent is held, never
  // cleared, so the next mount can still recover it.
  useEffect(() => {
    let cancelled = false
    // Snapshot the subject and its intent at mount (before any await) so recovery
    // only processes an intent that existed when the page loaded — never one a
    // concurrent createOrder is mid-flight on (avoids a double-POST race).
    // #244 R3: the subject is the login state. While it is not ready nothing
    // is read — and so nothing is replayed or cleared either.
    const subject = getCurrentWischoicerUserId()
    const own = subject ? readPendingRecharge(subject) : null
    // Only an intent attributed to this very user may be REPLAYED. A record of
    // the previous build that has no subject can only be read (GET) or held.
    const replayable = isIntentForUser(own, subject)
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

      if (!own || !subject) return

      // #244: until recovery settles the intent is neither resolved nor held —
      // createOrder refuses in that window (a create racing its own recovery
      // could double-POST the same intent).
      recoveringRef.current = true
      setRecovering(true)
      // #244 R3: from here on the persisted intent is THE current one — an
      // answer this session is still holding for an earlier intent is stale.
      intentVersionRef.current += 1
      const stamp: IntentStamp = {
        subject,
        version: intentVersionRef.current,
      }
      // #244 R3: a record that cannot be shown to be this user's holds this
      // user only while its result is UNKNOWN. One that names an order risks
      // nothing by being left alone — it is never replayed, and its owner
      // still finds the order in the history — so it must not block whoever
      // signs in on this browser.
      const holdsUser = replayable || !own.orderNo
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
          // #244 R3: the repeat is on record BEFORE it is sent — a refusal that
          // arrives late for the FIRST request under this key must then leave
          // the record alone (see createOrder): this request may have been
          // served. Not on record, not sent.
          const slotNow = readPendingRecharge(subject)
          if (slotNow?.clientRequestId !== own.clientRequestId) {
            // Another tab finished this intent while the probes ran — nothing
            // is left to repeat.
            return
          }
          // The CURRENT record is rewritten, not the snapshot taken at mount:
          // another tab may have upgraded it (and hold the code it fetched).
          if (
            !slotNow.orderNo &&
            !writePendingRecharge({ ...slotNow, uid: subject, retried: true })
          ) {
            if (holdsUser) {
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
            clearPendingRecharge(
              { clientRequestId: own.clientRequestId },
              subject
            )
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
        if (isUnified && data && !data.codeUrl) {
          const recovered = data
          const kept =
            liveCodeFor(own.clientRequestId, recovered.orderNo) ??
            (own.orderNo === recovered.orderNo && own.codeUrl ? own : null)
          if (kept?.codeUrl) {
            data = toSafeRechargeView({ ...data, codeUrl: kept.codeUrl })
            attemptSeqRef.current = kept.attemptSeq
          }
        }
        const recoveredView = toSafeRechargeView(data)
        // #244 R3: the slot decides which intent is the current one — in every
        // tab of this user. Another tab may have moved it on to another intent
        // while this read was in flight: this answer then belongs to an intent
        // that is no longer the current one and is not applied. Only a credit
        // of that earlier order still refreshes the balance, silently.
        const slotNow = readPendingRecharge(subject)
        if (slotNow && slotNow.clientRequestId !== own.clientRequestId) {
          settleStaleAnswer(
            stamp,
            getWischoicerRechargePhase(recoveredView.status) === 'success'
          )
          return
        }
        const { safe, nextPhase } = applyOrder(recoveredView)
        unifiedRef.current = isUnified
        setIsUnified(isUnified)
        releaseHold()
        clientRequestIdRef.current = own.clientRequestId
        // Upgrade the persisted intent with orderNo / expireTime. #244 R3: the
        // record names this user as its subject — the server has just answered
        // for this order under this very session — which is also what moves a
        // record of the previous build into this user's own slot.
        writePendingRecharge({
          clientRequestId: own.clientRequestId,
          amountCents: own.amountCents,
          uid: subject,
          orderNo: safe.orderNo,
          expireTime: safe.expireTime,
          ...(isUnified ? { unified: true } : {}),
          ...(isUnified && safe.codeUrl
            ? { codeUrl: safe.codeUrl, attemptSeq: attemptSeqRef.current }
            : {}),
        })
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
        recoveringRef.current = false
        if (mountedRef.current) setRecovering(false)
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

  const createOrder = useCallback(
    async (amountCents: number) => {
      setError(null)

      // #244 R3: the subject is the logged-in user. Without a ready identity
      // no order may be placed — it could be neither attributed to a user nor
      // kept apart from another user's intent, so a lost answer could never
      // be recovered safely.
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

      // Idempotency decision (#244). An intent whose outcome is unknown keeps
      // its ORIGINAL key and channel: a key-only legacy intent is never
      // replayed, and no retry / amount change / channel switch may overwrite
      // the intent or build a new one — only the identical unified re-POST is
      // permitted. Only an intent attributed to the current user is ever
      // reused; another user's intent lives in that user's own slot and is
      // never seen here.
      const persisted = readPendingRecharge(subject)
      const ownIntent = isIntentForUser(persisted, subject) ? persisted : null
      // #244 R3: a record of the previous build that cannot be shown to be
      // this user's. While its result is UNKNOWN it is never cleared and never
      // replayed under this session, and no new order may replace it. A record
      // that names an order is only a pointer to that order: left alone it
      // holds nobody, and this user's new intent goes to this user's own slot.
      if (persisted && !ownIntent && !persisted.orderNo) {
        holdIntent(persisted, 'unknown-result')
        const msg = unresolvedIntentMessage('unknown-result')
        setError(msg)
        toast.error(msg)
        return false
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
        const msg = unresolvedIntentMessage(decision.reason)
        setError(msg)
        toast.error(msg)
        return false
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
        if (!stored) {
          const msg = i18next.t(
            'Recharge is temporarily unavailable, please try again later'
          )
          setError(msg)
          toast.error(msg)
          return false
        }
        // A fresh key is a new intent: whatever this session issued for an
        // earlier intent is stale against its answers from here on.
        intentVersionRef.current += 1
      } else if (ownIntent && !ownIntent.orderNo) {
        // #244 R3: the identical request goes out a second time. That is put
        // on record first, so a refusal arriving late for the FIRST request
        // leaves the record alone (see below): this request may have been
        // served. Not on record, not sent.
        if (
          !writePendingRecharge({ ...ownIntent, uid: subject, retried: true })
        ) {
          const msg = i18next.t(
            'Recharge is temporarily unavailable, please try again later'
          )
          setError(msg)
          toast.error(msg)
          return false
        }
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
        decision.reused && ownIntent?.orderNo ? ownIntent : null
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
      successFiredRef.current = false
      attemptSeqRef.current = undefined

      setCreating(true)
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
              decision.reused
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
              decision.reused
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
          const staleSuccess =
            outcome.kind === 'order' &&
            getWischoicerRechargePhase(outcome.order.status) === 'success'
          settleStaleAnswer(stamp, staleSuccess)
          return false
        }

        if (outcome.kind !== 'order') {
          // A resolved intent whose known order is merely re-fetched keeps its
          // orderNo: whatever this attempt answered, that order is still known.
          const knownOrderKept = knownOrder !== null
          if (outcome.kind === 'rejected') {
            // #244: AUTHORITATIVE refusal of a FIRST request — the server
            // states no order exists under this key (every gate runs before
            // the order is persisted), so the key-only intent is not an
            // unknown result and is dropped. (A repeated request is never
            // `rejected`; a known order is never dropped by a re-fetch.)
            if (!knownOrderKept) {
              // #244 R3: a refusal speaks for THIS request only. The slot is
              // read again: once an identical request under the same key went
              // out again (another tab, or a retry while this one was in
              // flight), its result is unknown — the record stays and is held.
              const current = readPendingRecharge(subject)
              const onRecord =
                current?.clientRequestId === clientRequestId ? current : null
              if (onRecord && !onRecord.orderNo && onRecord.retried !== true) {
                clearPendingRecharge({ clientRequestId }, subject)
                // A hold without its persisted record is already orphaned.
                releaseHold()
              } else if (onRecord) {
                holdIntent(
                  onRecord,
                  onRecord.orderNo ? 'unresolved-order' : 'unknown-result'
                )
              } else {
                releaseHold()
              }
            }
          } else if (!knownOrderKept) {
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

        // The answer puts this intent back on screen — the user may have
        // dismissed it while the request was in flight — so it is the current
        // one again for the code fetch and the terminal handling below.
        clientRequestIdRef.current = clientRequestId
        // #244 R3: a code the slot already holds for this very order is still
        // the live one — the same rule as mount recovery (a switch closes the
        // code the user may already be scanning).
        const live = isUnified
          ? liveCodeFor(clientRequestId, outcome.order.orderNo)
          : null
        const { safe, nextPhase } = applyOrder(
          live
            ? toSafeRechargeView({ ...outcome.order, codeUrl: live.codeUrl })
            : outcome.order
        )
        attemptSeqRef.current = live?.attemptSeq
        unifiedRef.current = isUnified
        setIsUnified(isUnified)
        releaseHold()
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
              ? { codeUrl: safe.codeUrl, attemptSeq: attemptSeqRef.current }
              : {}),
          })
        }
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
        handleTerminalPhase(nextPhase, { clientRequestId })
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
        if (mountedRef.current) setCreating(false)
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

  // Forget the order on screen — and nothing else: no persisted record is
  // touched here.
  const forgetOrder = useCallback(() => {
    clientRequestIdRef.current = null
    unifiedRef.current = false
    attemptSeqRef.current = undefined
    setAttemptResult(null)
    successFiredRef.current = false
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
    if (!heldIntentRef.current) {
      // #244 R3: only the RESOLVED intent this session adopted goes — never a
      // record that merely sits in the slot, and never one whose result is
      // still unknown.
      const clientRequestId = clientRequestIdRef.current
      const subject = getCurrentWischoicerUserId()
      const persisted = clientRequestId ? readPendingRecharge(subject) : null
      if (
        clientRequestId &&
        persisted?.clientRequestId === clientRequestId &&
        persisted.orderNo
      ) {
        clearPendingRecharge({ clientRequestId }, subject)
      }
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
      releaseHold()
      forgetOrder()
    })
  }, [forgetOrder, releaseHold])

  const clearError = useCallback(() => setError(null), [])

  const fetchQrCode = useCallback(
    async (orderNo: string): Promise<WischoicerPaymentAttemptResult> => {
      setFetchingCode(true)
      try {
        return await fetchPaymentAttempt(orderNo)
      } finally {
        if (mountedRef.current) setFetchingCode(false)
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
