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
import { History, Loader2 } from 'lucide-react'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { SiWechat } from 'react-icons/si'

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { TitledCard } from '@/components/ui/titled-card'

import { useWischoicerRecharge } from '../hooks/use-wischoicer-recharge'
import {
  WISCHOICER_RECHARGE_MAX_CENTS,
  WISCHOICER_RECHARGE_MIN_CENTS,
  WISCHOICER_RECHARGE_TIERS_CENTS,
  WISCHOICER_UNIFIED_MAX_CENTS,
  WISCHOICER_UNIFIED_MIN_CENTS,
  formatCentsAsYuan,
  isWischoicerRechargeTerminal,
} from '../lib/wischoicer-recharge'
import {
  formatPromotionEndAt,
  getWischoicerPhaseStatus,
  getWischoicerRechargeAmountLines,
  hasActiveRechargePromotion,
} from '../lib/wischoicer-recharge-ui'
import { WischoicerRechargeHistoryDialog } from './dialogs/wischoicer-recharge-history-dialog'
import { WischoicerRechargeQrDialog } from './dialogs/wischoicer-recharge-qr-dialog'

interface WischoicerRechargeCardProps {
  onRechargeSuccess: () => void
}

export function WischoicerRechargeCard(props: WischoicerRechargeCardProps) {
  const { t } = useTranslation()
  const [qrOpen, setQrOpen] = useState(false)
  const [historyOpen, setHistoryOpen] = useState(false)
  // #125: the six tiers are quick-fill shortcuts; the amount actually ordered
  // comes from this input, so the user can enter any whole yuan value.
  const [amountYuan, setAmountYuan] = useState('')

  const recharge = useWischoicerRecharge(props.onRechargeSuccess)

  // #244 read-only stop-order (wallet mounted, unified off, legacy compat
  // off): the server withdrew BOTH ordering chains but kept the read-only
  // history. Ordering is impossible — yet the section must not disappear:
  // history and any stock in-flight order stay visible, and nothing may be
  // created or switched.
  const caps = recharge.capabilities
  const readOnly =
    caps !== null && !caps.unifiedAvailable && !caps.legacyAvailable

  // #244: a held key-only UNIFIED intent may only be re-POSTed as the identical
  // request (same key / channel / amount — idempotent). Any other held intent
  // forbids ordering outright; mount recovery in flight blocks it until the
  // intent is either resolved or held. #244 R3: a held intent that cannot be
  // shown to be the current user's is never re-POSTed, not even as the
  // identical request — offering that retry would only ever fail. Nor while
  // the unified chain is off: the hook refuses the re-POST and never re-routes
  // a unified intent to the legacy chain.
  const held = recharge.heldIntent
  const unifiedRetryOnly =
    held?.reason === 'unknown-result' &&
    held.channel === 'unified' &&
    !held.unattributed &&
    caps?.unifiedAvailable === true
      ? held
      : null
  // Pre-fill the amount so the visible "Recharge" sends exactly the kept
  // request. React's "adjust state during render" reset (the QR dialog's
  // pattern): re-armed only when a different intent is held, so the user's
  // own edits are not overwritten on every render.
  const [prefilledIntent, setPrefilledIntent] = useState<string | null>(null)
  if (prefilledIntent !== (unifiedRetryOnly?.clientRequestId ?? null)) {
    setPrefilledIntent(unifiedRetryOnly?.clientRequestId ?? null)
    if (unifiedRetryOnly) {
      setAmountYuan(String(unifiedRetryOnly.amountCents / 100))
    }
  }

  // While availability is being probed (null), or once probed without a
  // readable answer (the wallet façade is fail-closed; capabilities 404 / 5xx
  // / malformed), the WeChat Native section stays hidden so legacy payment
  // methods are unaffected.
  if (recharge.available !== true && !readOnly) {
    return null
  }

  // #244: capability posture. Unified available → unified posture (quick-fill
  // + custom whole-yuan input); explicit compat mode (unified off, legacy on)
  // → legacy posture (six tiers order directly, no custom input), so the UI
  // never invites amounts the legacy gate will reject.
  const legacyPosture = recharge.capabilities
    ? !recharge.capabilities.unifiedAvailable
    : false

  const handleQuickPick = (cents: number) => {
    if (legacyPosture) {
      // Legacy posture: one click orders, matching the pre-#125 interaction.
      void handleDirectOrder(cents)
      return
    }
    setAmountYuan(String(cents / 100))
    recharge.clearError()
  }

  const handleDirectOrder = async (cents: number) => {
    const ok = await recharge.createOrder(cents)
    if (ok) {
      setQrOpen(true)
    }
  }

  const handleRecharge = async () => {
    // Whole yuan only (the server gate enforces it too — this keeps a
    // fractional entry from silently truncating via parseInt).
    if (!/^-?\d+$/.test(amountYuan.trim())) {
      return
    }
    const cents = Number.parseInt(amountYuan, 10) * 100
    await handleDirectOrder(cents)
  }

  const promotion = recharge.promotion
  const showPromotion = hasActiveRechargePromotion(promotion)
  // 选定档位 = 已有活动订单：充值余额、微信实付与本次节省都取订单响应的权威实付。
  const amountLines = recharge.order
    ? getWischoicerRechargeAmountLines(recharge.order)
    : null
  const orderingDisabled =
    recharge.creating ||
    recharge.promotionUnavailable ||
    recharge.promotionLoading ||
    recharge.recovering ||
    (held !== null && !unifiedRetryOnly)
  // #244: the identical unified re-POST is the one permitted request for a
  // held key-only unified intent — any other amount is refused.
  const heldAmountCents = unifiedRetryOnly ? unifiedRetryOnly.amountCents : null
  const hasActiveOrder =
    !!recharge.order && !isWischoicerRechargeTerminal(recharge.phase)
  const status = recharge.order
    ? getWischoicerPhaseStatus(recharge.phase, t)
    : null

  return (
    <>
      <TitledCard
        title={t('WeChat Recharge')}
        description={t('Recharge your balance via WeChat scan')}
        icon={<SiWechat className='h-5 w-5' style={{ color: '#07C160' }} />}
        action={
          <Button
            variant='outline'
            size='sm'
            onClick={() => setHistoryOpen(true)}
          >
            <History className='h-4 w-4' />
            <span className='hidden sm:inline'>{t('History')}</span>
          </Button>
        }
      >
        <div className='flex flex-col gap-4'>
          {/* #244: read-only stop-order — ordering is withdrawn, but the
              history (card action) and any stock in-flight order below stay
              visible. */}
          {readOnly ? (
            <p className='text-muted-foreground text-xs'>
              {t('Recharge is temporarily unavailable, please try again later')}
            </p>
          ) : (
            <>
              <div className='grid grid-cols-3 gap-2 sm:grid-cols-6'>
                {WISCHOICER_RECHARGE_TIERS_CENTS.map((cents) => (
                  <Button
                    key={cents}
                    variant='outline'
                    disabled={orderingDisabled}
                    onClick={() => handleQuickPick(cents)}
                    className='h-12 text-base font-semibold'
                  >
                    ¥{cents / 100}
                  </Button>
                ))}
              </div>

              {legacyPosture ? null : (
                <div className='grid grid-cols-[minmax(0,1fr)_auto] gap-2'>
                  <Input
                    id='wischoicer-recharge-amount'
                    type='number'
                    inputMode='numeric'
                    min={1}
                    max={100000}
                    step={1}
                    value={amountYuan}
                    onChange={(e) => {
                      setAmountYuan(e.target.value)
                      recharge.clearError()
                    }}
                    placeholder={t('Custom amount (¥1 - ¥100000)')}
                    aria-label={t('Custom amount (¥1 - ¥100000)')}
                    className='h-12 text-base'
                  />
                  <Button
                    onClick={() => void handleRecharge()}
                    disabled={
                      orderingDisabled ||
                      amountYuan.trim() === '' ||
                      !Number.isInteger(Number(amountYuan)) ||
                      Number(amountYuan) < 1 ||
                      Number(amountYuan) > 100000 ||
                      (heldAmountCents !== null &&
                        Number.parseInt(amountYuan, 10) * 100 !==
                          heldAmountCents)
                    }
                    className='h-12 px-6 text-base font-semibold'
                  >
                    {recharge.creating ? (
                      <Loader2 className='h-4 w-4 animate-spin' />
                    ) : null}
                    {t('Recharge')}
                  </Button>
                </div>
              )}

              <p className='text-muted-foreground text-xs'>
                {legacyPosture
                  ? t('Min ¥{{min}}, max ¥{{max}} per recharge', {
                      min: WISCHOICER_RECHARGE_MIN_CENTS / 100,
                      max: WISCHOICER_RECHARGE_MAX_CENTS / 100,
                    })
                  : t('Any whole yuan from ¥{{min}} to ¥{{max}} per recharge', {
                      min: WISCHOICER_UNIFIED_MIN_CENTS / 100,
                      max: WISCHOICER_UNIFIED_MAX_CENTS / 100,
                    })}
              </p>

              {showPromotion && promotion ? (
                <div className='border-success/30 bg-success/5 flex flex-col gap-1 rounded-lg border p-3'>
                  <div className='flex items-center gap-2'>
                    <span className='bg-success/15 text-success rounded px-2 py-0.5 text-xs font-semibold'>
                      {t('Promotion')}
                    </span>
                    <span className='text-foreground text-sm font-medium'>
                      {promotion.campaignName || t('Recharge promotion')}
                    </span>
                  </div>
                  {promotion.endAt ? (
                    <div className='text-muted-foreground text-xs'>
                      {formatPromotionEndAt(promotion.endAt, t)}
                    </div>
                  ) : null}
                  <div className='text-muted-foreground text-xs'>
                    {t('Credited balance is never discounted')}
                  </div>
                </div>
              ) : null}
            </>
          )}

          {amountLines ? (
            <div className='flex flex-col gap-1 rounded-lg border border-dashed p-3'>
              <div className='flex items-center justify-between text-sm'>
                <span className='text-muted-foreground'>
                  {t('Credited balance')}
                </span>
                <span className='text-foreground font-semibold tabular-nums'>
                  ¥{amountLines.balanceYuan}
                </span>
              </div>
              <div className='flex items-center justify-between text-sm'>
                <span className='text-muted-foreground'>
                  {t('WeChat payment')}
                </span>
                <span className='text-foreground font-semibold tabular-nums'>
                  ¥{amountLines.payYuan}
                </span>
              </div>
              {amountLines.hasSavings ? (
                <div className='text-success flex items-center justify-between text-xs'>
                  <span>{t('You save this time')}</span>
                  <span className='font-semibold tabular-nums'>
                    ¥{amountLines.savingsYuan}
                  </span>
                </div>
              ) : null}
            </div>
          ) : null}

          {!readOnly && recharge.promotionUnavailable ? (
            <p className='text-destructive text-xs'>
              {t('Price unavailable, please try again later')}
            </p>
          ) : null}

          {/* #244: a persisted intent this session could not resolve — kept
              verbatim (never rebuilt), so its amount, order number and, for an
              unknown create result, the original request key stay visible for
              authorized verification. */}
          {held && !hasActiveOrder ? (
            <div className='flex flex-col gap-1 rounded-lg border border-dashed p-3'>
              <div className='flex items-center justify-between gap-2 text-sm'>
                <span className='text-muted-foreground'>
                  {t('Credited balance')}
                </span>
                <span className='text-foreground font-semibold tabular-nums'>
                  ¥{formatCentsAsYuan(held.amountCents)}
                </span>
              </div>
              {held.orderNo ? (
                <div className='flex items-center justify-between gap-2 text-xs'>
                  <span className='text-muted-foreground'>
                    {t('Order number')}
                  </span>
                  <code className='text-foreground truncate font-mono text-xs'>
                    {held.orderNo}
                  </code>
                </div>
              ) : null}
              {held.reason === 'unknown-result' ? (
                <div className='flex items-center justify-between gap-2 text-xs'>
                  <span className='text-muted-foreground'>
                    {t('Request ID')}
                  </span>
                  <code className='text-foreground truncate font-mono text-xs'>
                    {held.clientRequestId}
                  </code>
                </div>
              ) : null}
            </div>
          ) : null}

          {/* #244: a kept key-only intent awaiting authorized verification —
              the browser neither replays nor rebuilds it; the history dialog
              re-reads the new history endpoint on open. */}
          {recharge.pendingVerification ? (
            <p className='text-muted-foreground text-xs'>
              {t(
                'Your previous recharge is pending verification. Please check your recharge history or contact support.'
              )}
            </p>
          ) : null}

          {!readOnly && recharge.creating ? (
            <div className='text-muted-foreground flex items-center gap-2 text-sm'>
              <Loader2 className='h-4 w-4 animate-spin' />
              {t('Creating order...')}
            </div>
          ) : null}

          {hasActiveOrder && status ? (
            <div className='flex items-center justify-between gap-2 rounded-lg border border-dashed p-3'>
              <div className='min-w-0'>
                <div className='text-foreground text-sm font-medium'>
                  {status.label}
                </div>
                {status.hint ? (
                  <div className='text-muted-foreground truncate text-xs'>
                    {status.hint}
                  </div>
                ) : null}
              </div>
              <Button size='sm' onClick={() => setQrOpen(true)}>
                {t('Continue')}
              </Button>
            </div>
          ) : null}

          {recharge.error ? (
            <p className='text-destructive text-xs'>{recharge.error}</p>
          ) : null}
        </div>
      </TitledCard>

      {/* #244: the get-code entry is a write on the unified chain — it exists
          only while the probe confirmed unified available (read-only
          stop-order forbids switching codes). */}
      <WischoicerRechargeQrDialog
        open={qrOpen}
        onOpenChange={setQrOpen}
        order={recharge.order}
        phase={recharge.phase}
        remainingSeconds={recharge.remainingSeconds}
        expired={recharge.expired}
        onReset={recharge.reset}
        onFetchCode={
          recharge.isUnified && caps?.unifiedAvailable
            ? recharge.fetchQrCode
            : undefined
        }
        fetchingCode={recharge.fetchingCode}
        fetchError={recharge.error}
        attemptResult={recharge.attemptResult}
      />

      <WischoicerRechargeHistoryDialog
        open={historyOpen}
        onOpenChange={setHistoryOpen}
      />
    </>
  )
}
