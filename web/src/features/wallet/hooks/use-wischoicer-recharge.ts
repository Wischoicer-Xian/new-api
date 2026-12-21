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
  getWischoicerRecharge,
  getWischoicerRechargePromotion,
  isWischoicerRechargeAvailable,
} from '../api'
import {
  clearPendingRecharge,
  getCountdown,
  getCurrentWischoicerUserId,
  getWischoicerRechargePhase,
  isIntentForUser,
  isWischoicerRechargeTerminal,
  isWischoicerRechargeTier,
  readPendingRecharge,
  resolveCreateIntent,
  resolveRecoveryAction,
  toSafePromotion,
  toSafeRechargeView,
  writePendingRecharge,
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
  const [promotion, setPromotion] = useState<WischoicerRechargePromotion | null>(null)
  // Start as loading: until the config lands, the price is unconfirmed and no
  // order may be created (#98 acceptance ④).
  const [promotionLoading, setPromotionLoading] = useState(true)
  const [promotionUnavailable, setPromotionUnavailable] = useState(false)

  // Latest order without re-subscribing the polling effect on every poll tick.
  const orderRef = useRef<WischoicerWalletRechargeView | null>(null)
  // clientRequestId for the current intent; rotated only on a new intent.
  const clientRequestIdRef = useRef<string | null>(null)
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
        const res = await getWischoicerRecharge(orderNo)
        if (!mountedRef.current) return
        if (!res?.success || !res.data) return

        const { nextPhase } = applyOrder(res.data)
        tickCountdown(nowSeconds())
        handleTerminalPhase(nextPhase)
      } catch {
        // Transient fetch failure — keep polling; never surface internal details.
      }
    },
    [applyOrder, handleTerminalPhase, tickCountdown]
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
        if (action === 'get' && pending.orderNo) {
          const res = await getWischoicerRecharge(pending.orderNo)
          if (res?.success && res.data) data = res.data
        } else {
          // repost: idempotent re-fetch of an order whose create response dropped
          const res = await createWischoicerRecharge({
            clientRequestId: pending.clientRequestId,
            amountCents: pending.amountCents,
          })
          if (res?.success && res.data) data = res.data
        }
        if (cancelled || !mountedRef.current) return

        if (!data) {
          // Definitive non-success (not found / conflict / ...): drop stale intent.
          clearPendingRecharge()
          return
        }

        const { safe, nextPhase } = applyOrder(data)
        // Upgrade the persisted intent with orderNo / expireTime, keeping its
        // owner so a later recovery still recognizes it as this user's.
        writePendingRecharge({
          clientRequestId: pending.clientRequestId,
          amountCents: pending.amountCents,
          uid: pending.uid,
          orderNo: safe.orderNo,
          expireTime: safe.expireTime,
        })
        clientRequestIdRef.current = pending.clientRequestId
        tickCountdown(nowSeconds())
        handleTerminalPhase(nextPhase)
      } catch {
        // Transient failure — leave the intent persisted for the next recovery.
      }
    })()
    return () => {
      cancelled = true
    }
  }, [applyOrder, handleTerminalPhase, tickCountdown])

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

      // UI guard only — the server still authoritatively enforces the tiers.
      if (!isWischoicerRechargeTier(amountCents)) {
        const msg = i18next.t('Recharge amount is not available')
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
      // mount recovery will re-POST with this same key and get the original order.
      writePendingRecharge({
        clientRequestId,
        amountCents,
        uid: uid ?? undefined,
      })

      orderRef.current = null
      setOrder(null)
      setPhase('pending_payment')
      setExpired(false)
      setRemainingSeconds(0)
      successFiredRef.current = false

      setCreating(true)
      try {
        const res = await createWischoicerRecharge({
          clientRequestId,
          amountCents,
        })
        if (!mountedRef.current) return false

        if (!res?.success || !res.data) {
          // Server already mapped any internal code to a safe message. Keep the
          // persisted intent — a retry MUST reuse the same clientRequestId.
          const msg =
            res?.message || i18next.t('Recharge failed, please try again')
          setError(msg)
          toast.error(msg)
          return false
        }

        const { safe, nextPhase } = applyOrder(res.data)
        // Only keep the intent for a still-live order; a terminal response
        // (incl. an immediate SUCCESS returned on retry) is handled below.
        if (!isWischoicerRechargeTerminal(nextPhase)) {
          writePendingRecharge({
            clientRequestId,
            amountCents,
            uid: uid ?? undefined,
            orderNo: safe.orderNo,
            expireTime: safe.expireTime,
          })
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
    [applyOrder, handleTerminalPhase, promotionLoading, promotionUnavailable, tickCountdown]
  )

  const reset = useCallback(() => {
    clearPendingRecharge()
    clientRequestIdRef.current = null
    successFiredRef.current = false
    orderRef.current = null
    setOrder(null)
    setPhase('pending_payment')
    setRemainingSeconds(0)
    setExpired(false)
    setError(null)
  }, [])

  const clearError = useCallback(() => setError(null), [])

  return {
    available,
    order,
    phase,
    remainingSeconds,
    expired,
    creating,
    error,
    promotion,
    promotionLoading,
    promotionUnavailable,
    createOrder,
    reset,
    clearError,
  }
}
