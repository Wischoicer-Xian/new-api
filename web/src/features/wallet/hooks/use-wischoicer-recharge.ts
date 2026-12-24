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
  getWischoicerRecharge,
  getWischoicerRechargePromotion,
  getWischoicerUnifiedRecharge,
  isWischoicerRechargeAvailable,
  type WischoicerUnifiedCall,
} from '../api'
import {
  clearPendingRecharge,
  getCountdown,
  getCurrentWischoicerUserId,
  getWischoicerRechargePhase,
  isIntentForUser,
  isWischoicerRechargeTerminal,
  isWischoicerUnifiedAmountCents,
  isWischoicerUnifiedUnavailable,
  markWischoicerUnifiedUnavailable,
  parseWischoicerPaymentAttempt,
  readPendingRecharge,
  resolveCreateIntent,
  resolveRecoveryAction,
  toSafePromotion,
  toSafeRechargeView,
  writePendingRecharge,
  type WischoicerPaymentAttemptResult,
  type WischoicerRechargePhase,
  type WischoicerRechargePromotion,
  type WischoicerWalletRechargeView,
} from '../lib/wischoicer-recharge'

// Poll the order status this often while waiting for payment / crediting.
const POLL_INTERVAL_MS = 3000

const nowSeconds = () => Math.floor(Date.now() / 1000)

export interface UseWischoicerRechargeResult {
  /** null while probing; true once the wallet façade is mounted, false otherwise. */
  available: boolean | null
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
  /** #125 R1 (I-1): null = unified posture unknown (render unified), false =
   * this session saw the unified façade answer 404 (render legacy posture). */
  unifiedAvailable: boolean | null
  /** #125 R1 (m10): whether the active order lives on the unified façade —
   * the fetch-code entry is only meaningful for unified orders. */
  isUnified: boolean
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
 * Idempotency invariant: one recharge intent reuses a single clientRequestId
 * across its first POST, any result-unknown retry, and page-refresh recovery —
 * so a create response that was lost (server created the order, client never saw
 * it) never turns into a duplicate order. The intent is persisted to localStorage
 * BEFORE the POST, and only rotated when the user starts a genuinely new intent.
 * On mount, an intent without an orderNo is recovered by re-POSTing with the
 * same key (billing returns the original order); one with an orderNo is GETted.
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
  const [order, setOrder] = useState<WischoicerWalletRechargeView | null>(null)
  const [phase, setPhase] = useState<WischoicerRechargePhase>('pending_payment')
  const [remainingSeconds, setRemainingSeconds] = useState(0)
  const [expired, setExpired] = useState(false)
  const [creating, setCreating] = useState(false)
  const [error, setError] = useState<string | null>(null)
  // #125: true while a QR-code fetch/re-fetch is in flight (dialog spinner).
  const [fetchingCode, setFetchingCode] = useState(false)
  // #125 R1 (I-1): null = unknown (unified posture), false = this browsing
  // session already saw the unified façade answer 404 (legacy posture).
  const [unifiedAvailable, setUnifiedAvailable] = useState<boolean | null>(() =>
    isWischoicerUnifiedUnavailable() ? false : null
  )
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
  // #125 R1 (I-1): synchronous mirror of the session capability probe, so a
  // create right after a 404 goes straight to legacy without an extra probe.
  const unifiedUnavailableRef = useRef(isWischoicerUnifiedUnavailable())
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
        // #125: a unified intent polls its own façade — the legacy GET cannot
        // see pay_orders rows (only billing's two-table adapter can).
        let view: unknown = null
        if (unifiedRef.current) {
          const res = await getWischoicerUnifiedRecharge(orderNo)
          if (res.status !== 200 || !res.body) return
          view = res.body
        } else {
          const res = await getWischoicerRecharge(orderNo)
          if (!res?.success || !res.data) return
          view = res.data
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

  // Mount: probe availability + recover an in-flight intent (re-POST if its
  // response was lost, GET if we already have the orderNo). A transient failure
  // here KEEPS the intent so the next mount/retry can still recover it.
  useEffect(() => {
    let cancelled = false
    // Snapshot the intent + current user at mount (before any await) so recovery
    // only processes an intent that existed when the page loaded — never one a
    // concurrent createOrder is mid-flight on (avoids a double-POST race).
    const pending = readPendingRecharge()
    const uid = getCurrentWischoicerUserId()
    void (async () => {
      const ok = await isWischoicerRechargeAvailable()
      if (cancelled || !mountedRef.current) return
      setAvailable(ok)
      if (!ok) return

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
      const action = resolveRecoveryAction(pending)
      if (action === 'none') return

      try {
        let data: WischoicerWalletRechargeView | null = null
        // #125: a unified intent recovers on its own façade (re-POST is
        // idempotent via billing's two-layer key, same as legacy).
        const isUnified = pending.unified === true
        unifiedRef.current = isUnified
        // #125 R1 (B-1/m3): the code persisted before the refresh is still the
        // live one — reusing it avoids a real switch (which would close the
        // code the user may already be scanning).
        attemptSeqRef.current = pending.attemptSeq
        if (action === 'get' && pending.orderNo) {
          if (isUnified) {
            const res = await getWischoicerUnifiedRecharge(pending.orderNo)
            if (res.status === 200 && res.body) {
              data = toSafeRechargeView(res.body)
            }
          } else {
            const res = await getWischoicerRecharge(pending.orderNo)
            if (res?.success && res.data) data = toSafeRechargeView(res.data)
          }
        } else if (isUnified) {
          // repost: idempotent re-fetch of an order whose create response dropped
          const res = await createWischoicerUnifiedRecharge({
            clientRequestId: pending.clientRequestId,
            amountCents: pending.amountCents,
          })
          if (res.status === 201 && res.body) {
            data = toSafeRechargeView(res.body)
          }
        } else {
          // repost: idempotent re-fetch of an order whose create response dropped
          const res = await createWischoicerRecharge({
            clientRequestId: pending.clientRequestId,
            amountCents: pending.amountCents,
          })
          if (res?.success && res.data) data = toSafeRechargeView(res.data)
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
      // clientRequestId; a different amount / first attempt mints a fresh one.
      // Never reuse another user's leftover intent (A→B switch).
      const uid = getCurrentWischoicerUserId()
      const persisted = readPendingRecharge()
      const ownIntent = isIntentForUser(persisted, uid) ? persisted : null
      if (persisted && !ownIntent) {
        clearPendingRecharge()
      }
      const { clientRequestId } = resolveCreateIntent(ownIntent, amountCents)
      clientRequestIdRef.current = clientRequestId

      // Persist the intent BEFORE the POST so a lost response is recoverable:
      // mount recovery will re-POST with this same key and get the original
      // order. #125 R1 (I1/II-4): the unified flag goes in now, not after the
      // response — a lost unified create response must recover on the unified
      // channel; a 404 below rewrites the flag to legacy.
      writePendingRecharge({
        clientRequestId,
        amountCents,
        uid: uid ?? undefined,
        ...(unifiedUnavailableRef.current ? {} : { unified: true }),
      })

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
        // #125: unified checkout first; only an unmounted façade (404) falls
        // back to the legacy six-tier chain. Any other outcome is a real
        // answer from a mounted façade and must not silently re-route.
        // #125 R1 (I-1): once a 404 was seen this session, skip the doomed
        // probe entirely and order on the legacy chain straight away.
        let view: WischoicerWalletRechargeView | null = null
        let failedMessage: string | null = null
        let isUnified = !unifiedUnavailableRef.current
        let unifiedRes: WischoicerUnifiedCall | null = null
        if (isUnified) {
          unifiedRes = await createWischoicerUnifiedRecharge({
            clientRequestId,
            amountCents,
          })
          if (!mountedRef.current) return false
        }
        if (unifiedRes && unifiedRes.status === 201 && unifiedRes.body) {
          view = toSafeRechargeView(unifiedRes.body)
        } else if (!unifiedRes || unifiedRes.status === 404) {
          // Façade unmounted (unified switch off, seen live or earlier this
          // session): legacy chain, same intent. Record the fact for this
          // browsing session so the card renders the honest legacy posture and
          // later creates skip the probe; rewrite the persisted intent to the
          // legacy shape so a refresh recovers on the legacy channel too.
          if (unifiedRes) {
            isUnified = false
            unifiedUnavailableRef.current = true
            setUnifiedAvailable(false)
            markWischoicerUnifiedUnavailable()
            const stale = readPendingRecharge()
            if (stale && stale.clientRequestId === clientRequestId) {
              writePendingRecharge({
                clientRequestId: stale.clientRequestId,
                amountCents: stale.amountCents,
                uid: stale.uid,
              })
            }
          }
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
        } else {
          // The unified façade speaks the flat protocol: the body is the safe
          // user message; anything else falls back to the generic text.
          const flatMessage =
            typeof unifiedRes.body?.message === 'string'
              ? unifiedRes.body.message
              : null
          failedMessage =
            (unifiedRes.status >= 400 && flatMessage) ||
            i18next.t('Recharge failed, please try again')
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
    order,
    phase,
    remainingSeconds,
    expired,
    creating,
    fetchingCode,
    attemptResult,
    unifiedAvailable,
    isUnified,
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
