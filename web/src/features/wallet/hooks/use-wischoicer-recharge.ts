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
  getCountdown,
  getCurrentWischoicerUserId,
  getWischoicerRechargePhase,
  isIntentForUser,
  isWischoicerRechargeTerminal,
  isWischoicerUnifiedAmountCents,
  parseWischoicerHistoryDetail,
  parseWischoicerPaymentAttempt,
  readPendingRecharge,
  resolveCreateIntent,
  resolveRecoveryAction,
  resolveWischoicerOrderChannel,
  toSafePromotion,
  toSafeRechargeCapabilities,
  toSafeRechargeView,
  writePendingRecharge,
  type WischoicerPaymentAttemptResult,
  type WischoicerRechargeCapabilities,
  type WischoicerRechargePhase,
  type WischoicerRechargePromotion,
  type WischoicerWalletRechargeView,
} from '../lib/wischoicer-recharge'

// Poll the order status this often while waiting for payment / crediting.
const POLL_INTERVAL_MS = 3000

const nowSeconds = () => Math.floor(Date.now() / 1000)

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
  /** #244: true when a persisted intent has a request key but NO orderNo that
   * must not be re-POSTed (a key-only legacy intent, or a unified one while
   * unified is unavailable). The intent stays persisted for authorized
   * verification; the UI shows a safe notice instead of silently retrying. */
  pendingVerification: boolean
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
  /** Drop the active order so the user can pick another tier. */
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
 * Idempotency invariant: one recharge intent reuses a single clientRequestId
 * across its first POST, any result-unknown retry, and page-refresh recovery —
 * so a create response that was lost (server created the order, client never saw
 * it) never turns into a duplicate order. The intent is persisted to localStorage
 * BEFORE the POST, and only rotated when the user starts a genuinely new intent.
 * On mount, a legacy-origin intent with an orderNo is read through the NEW
 * history detail endpoint; a key-only LEGACY intent is never re-POSTed on any
 * chain — it stays persisted for authorized verification with a safe notice.
 * A key-only UNIFIED intent re-POSTs with the same key on the unified chain
 * only while the server reports unified available; otherwise it is kept the
 * same way (never downgraded to legacy).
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
  // #244: a kept key-only intent awaiting authorized verification (no auto
  // replay, no rebuild).
  const [pendingVerification, setPendingVerification] = useState(false)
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

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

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

  // Shared terminal handling: SUCCESS clears the intent and refreshes the
  // balance exactly once (whether reached by poll or by mount recovery); other
  // terminal phases just clear the intent.
  const handleTerminalPhase = useCallback(
    (nextPhase: WischoicerRechargePhase) => {
      if (nextPhase === 'success') {
        clearPendingRecharge()
        if (!successFiredRef.current) {
          successFiredRef.current = true
          onRechargeSuccess?.()
          toast.success(i18next.t('Recharge successful'))
        }
      } else if (isWischoicerRechargeTerminal(nextPhase)) {
        clearPendingRecharge()
      }
    },
    [onRechargeSuccess]
  )

  const pollOnce = useCallback(
    async (orderNo: string) => {
      try {
        // #125: a unified intent polls its own façade — the history view cannot
        // see pay_orders rows (only billing's two-table adapter can).
        // #244: a legacy-origin order is read through the NEW history detail
        // endpoint — the legacy order GET no longer exists.
        let view: unknown = null
        if (unifiedRef.current) {
          const res = await getWischoicerUnifiedRecharge(orderNo)
          if (res.status !== 200 || !res.body) return
          view = res.body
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
        handleTerminalPhase(nextPhase)
      } catch {
        // Transient fetch failure — keep polling; never surface internal details.
      }
    },
    [applyOrder, handleTerminalPhase, tickCountdown]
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
  const fetchPaymentAttempt = useCallback(
    async (orderNo: string): Promise<WischoicerPaymentAttemptResult> => {
      let result: WischoicerPaymentAttemptResult
      try {
        const res = await createWischoicerUnifiedPaymentAttempt(orderNo)
        result = parseWischoicerPaymentAttempt(res.status, res.body)
      } catch {
        result = { kind: 'error' }
      }
      if (!mountedRef.current) return result
      setAttemptResult(result)

      const current = orderRef.current
      if (result.kind === 'code') {
        if (current && current.orderNo === orderNo) {
          const merged = toSafeRechargeView({
            ...current,
            codeUrl: result.codeUrl,
            ...(result.expireTime !== undefined
              ? { expireTime: result.expireTime }
              : {}),
          })
          orderRef.current = merged
          setOrder(merged)
          // #125 R1 (B-1): persist the live code so a page refresh recovers it
          // instead of issuing a new one (every call may close the old code).
          attemptSeqRef.current = result.attemptSeq
          const pending = readPendingRecharge()
          if (pending && pending.orderNo === orderNo) {
            writePendingRecharge({
              ...pending,
              codeUrl: result.codeUrl,
              attemptSeq: result.attemptSeq,
            })
          }
          // #125 R2 (S2): a code now renders in the dialog — clear the stale
          // "QR fetch failed" copy from an earlier failed attempt.
          setError(null)
        }
        return result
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
          handleTerminalPhase(nextPhase)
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
    [applyOrder, attemptErrorMessage, handleTerminalPhase, tickCountdown]
  )

  // Mount: probe the ordering capabilities (#244) + recover an in-flight
  // intent (read it on its own channel, or keep it for verification when the
  // protocol forbids a re-POST). A transient failure here KEEPS the intent so
  // the next mount/retry can still recover it.
  useEffect(() => {
    let cancelled = false
    // Snapshot the intent + current user at mount (before any await) so recovery
    // only processes an intent that existed when the page loaded — never one a
    // concurrent createOrder is mid-flight on (avoids a double-POST race).
    const pending = readPendingRecharge()
    const uid = getCurrentWischoicerUserId()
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

      if (!pending) return
      // Cross-user guard: never re-POST/GET another user's leftover intent —
      // that would turn A's clientRequestId into B's order under B's session.
      if (!isIntentForUser(pending, uid)) {
        clearPendingRecharge()
        return
      }
      const action = resolveRecoveryAction(pending, caps)
      if (action === 'none') return

      try {
        let data: WischoicerWalletRechargeView | null = null
        // #125/#244: an intent recovers on its own channel only.
        const isUnified = pending.unified === true
        unifiedRef.current = isUnified
        // #125 R1 (B-1/m3): the code persisted before the refresh is still the
        // live one — reusing it avoids a real switch (which would close the
        // code the user may already be scanning).
        attemptSeqRef.current = pending.attemptSeq
        if (action === 'get-unified') {
          const res = await getWischoicerUnifiedRecharge(
            pending.orderNo as string
          )
          if (res.status === 200 && res.body) {
            data = toSafeRechargeView(res.body)
          }
        } else if (action === 'get-history') {
          // #244: a legacy-origin orderNo is read through the NEW history
          // detail endpoint — the legacy order GET no longer exists.
          const res = await getWischoicerRechargeHistoryDetail(
            pending.orderNo as string
          )
          const detail = parseWischoicerHistoryDetail(res.status, res.body)
          if (detail.kind === 'order') {
            data = detail.order
          } else if (detail.kind === 'unavailable' || detail.kind === 'error') {
            // Transient (503 / unknown shape): this is not a lost order —
            // keep the intent persisted for the next mount.
            return
          }
          // 'notFound' falls through: definitive — the stale intent is dropped
          // below.
        } else if (action === 'repost-unified') {
          // Same-key unified re-fetch of an order whose create response
          // dropped; allowed only while the server reports unified available
          // (checked by resolveRecoveryAction above).
          const res = await createWischoicerUnifiedRecharge({
            clientRequestId: pending.clientRequestId,
            amountCents: pending.amountCents,
          })
          if (res.status === 201 && res.body) {
            data = toSafeRechargeView(res.body)
          } else {
            // #244: a failed unified recovery is an UNKNOWN result — never
            // downgrade to legacy, never drop the intent.
            setPendingVerification(true)
            return
          }
        } else {
          // 'pending-verification': a key-only LEGACY intent (or a unified one
          // while unified is unavailable) must NOT be re-POSTed on any chain.
          // Keep it persisted and let authorized staff verify it by the
          // original request key; the recharge-history dialog re-reads the new
          // history endpoint on open. Never guess a match by amount, never
          // auto-clear or rebuild (#244).
          setPendingVerification(true)
          return
        }
        if (cancelled || !mountedRef.current) return

        if (!data) {
          // Definitive non-success (not found / conflict / ...): drop stale intent.
          clearPendingRecharge()
          return
        }

        // #125 R1 (B-1/m3): a unified detail never carries codeUrl — if the
        // persisted code belongs to this same still-pending order, show it
        // instead of hitting the switch entry again.
        if (
          isUnified &&
          data &&
          !data.codeUrl &&
          pending.codeUrl &&
          pending.orderNo === data.orderNo
        ) {
          data = toSafeRechargeView({ ...data, codeUrl: pending.codeUrl })
        }
        const { safe, nextPhase } = applyOrder(data)
        setIsUnified(isUnified)
        // Upgrade the persisted intent with orderNo / expireTime, keeping its
        // owner so a later recovery still recognizes it as this user's.
        writePendingRecharge({
          clientRequestId: pending.clientRequestId,
          amountCents: pending.amountCents,
          uid: pending.uid,
          orderNo: safe.orderNo,
          expireTime: safe.expireTime,
          ...(isUnified ? { unified: true } : {}),
          ...(isUnified && safe.codeUrl
            ? { codeUrl: safe.codeUrl, attemptSeq: attemptSeqRef.current }
            : {}),
        })
        clientRequestIdRef.current = pending.clientRequestId
        // Only a recovered unified order with NO reusable code needs its QR
        // fetched; with a code this mount does not touch the switch entry.
        if (isUnified && safe.orderNo && !safe.codeUrl) {
          const attempt = await fetchPaymentAttempt(safe.orderNo)
          if (cancelled || !mountedRef.current) return
          if (attempt.kind !== 'code' && attempt.kind !== 'alreadyPaid') {
            const msg = attemptErrorMessage(attempt)
            if (msg) setError(msg)
          }
        }
        tickCountdown(nowSeconds())
        handleTerminalPhase(nextPhase)
      } catch {
        // Transient failure — leave the intent persisted for the next recovery.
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

      // Same intent (same amount, result unknown) reuses the persisted
      // clientRequestId — but only when the #244 rules allow it on the chosen
      // channel (a key-only legacy intent is never replayed or re-routed).
      // Never reuse another user's leftover intent (A→B switch).
      const uid = getCurrentWischoicerUserId()
      const persisted = readPendingRecharge()
      const ownIntent = isIntentForUser(persisted, uid) ? persisted : null
      if (persisted && !ownIntent) {
        clearPendingRecharge()
      }
      const { clientRequestId } = resolveCreateIntent(
        ownIntent,
        amountCents,
        channel
      )
      clientRequestIdRef.current = clientRequestId

      // Persist the intent BEFORE the POST so a lost response is recoverable:
      // unified intents re-POST with the same key while unified stays
      // available; the channel flag goes in now, not after the response.
      writePendingRecharge({
        clientRequestId,
        amountCents,
        uid: uid ?? undefined,
        ...(channel === 'unified' ? { unified: true } : {}),
      })

      orderRef.current = null
      setOrder(null)
      setPhase('pending_payment')
      setExpired(false)
      setRemainingSeconds(0)
      setAttemptResult(null)
      setPendingVerification(false)
      successFiredRef.current = false
      attemptSeqRef.current = undefined

      setCreating(true)
      try {
        let view: WischoicerWalletRechargeView | null = null
        let failedMessage: string | null = null
        const isUnified = channel === 'unified'
        if (isUnified) {
          const unifiedRes = await createWischoicerUnifiedRecharge({
            clientRequestId,
            amountCents,
          })
          if (!mountedRef.current) return false
          if (unifiedRes.status === 201 && unifiedRes.body) {
            view = toSafeRechargeView(unifiedRes.body)
          } else {
            // #244: ANY unified failure (404, 5xx, timeout, business error) is
            // final — the legacy POST is never attempted as a fallback. The
            // flat protocol body carries the safe user message.
            const flatMessage =
              typeof unifiedRes.body?.message === 'string'
                ? unifiedRes.body.message
                : null
            failedMessage =
              (unifiedRes.status >= 400 && flatMessage) ||
              i18next.t('Recharge failed, please try again')
          }
        } else {
          // Explicit legacy compat mode: the server reported
          // unifiedAvailable:false AND legacyAvailable:true.
          const res = await createWischoicerRecharge({
            clientRequestId,
            amountCents,
          })
          if (!mountedRef.current) return false
          if (res?.success && res.data) {
            view = toSafeRechargeView(res.data)
          } else {
            failedMessage =
              res?.message || i18next.t('Recharge failed, please try again')
          }
        }

        if (!view) {
          // Server already mapped any internal code to a safe message. Keep the
          // persisted intent — a retry MUST reuse the same clientRequestId.
          const msg = failedMessage || i18next.t('Recharge failed, please try again')
          setError(msg)
          toast.error(msg)
          return false
        }

        const { safe, nextPhase } = applyOrder(view)
        unifiedRef.current = isUnified
        setIsUnified(isUnified)
        // Only keep the intent for a still-live order; a terminal response
        // (incl. an immediate SUCCESS returned on retry) is handled below.
        if (!isWischoicerRechargeTerminal(nextPhase)) {
          writePendingRecharge({
            clientRequestId,
            amountCents,
            uid: uid ?? undefined,
            orderNo: safe.orderNo,
            expireTime: safe.expireTime,
            ...(isUnified ? { unified: true } : {}),
          })
        }
        // A unified order carries no QR code: fetch it right away so the
        // dialog can render. Failure keeps the order (polling continues) and
        // surfaces a safe retryable message.
        if (isUnified && !isWischoicerRechargeTerminal(nextPhase) && safe.orderNo) {
          const attempt = await fetchPaymentAttempt(safe.orderNo)
          if (!mountedRef.current) return false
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
        handleTerminalPhase(nextPhase)
        return true
      } catch {
        if (!mountedRef.current) return false
        // Lost response is the key case: the intent stays persisted with this
        // clientRequestId, so the next click / refresh recovers instead of dupes.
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
      promotionLoading,
      promotionUnavailable,
      tickCountdown,
    ]
  )

  const reset = useCallback(() => {
    clearPendingRecharge()
    clientRequestIdRef.current = null
    unifiedRef.current = false
    attemptSeqRef.current = undefined
    setAttemptResult(null)
    setPendingVerification(false)
    successFiredRef.current = false
    orderRef.current = null
    setOrder(null)
    setIsUnified(false)
    setPhase('pending_payment')
    setRemainingSeconds(0)
    setExpired(false)
    setError(null)
  }, [])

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
    pendingVerification,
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
