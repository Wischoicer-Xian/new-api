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
import { Check, Copy, Loader2, RefreshCw } from 'lucide-react'
import { QRCodeSVG } from 'qrcode.react'
import { useEffect, useState, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'

import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { useCopyToClipboard } from '@/hooks/use-copy-to-clipboard'

import {
  formatCountdown,
  type WischoicerPaymentAttemptResult,
  type WischoicerRechargePhase,
  type WischoicerWalletRechargeView,
} from '../../lib/wischoicer-recharge'
import {
  getWischoicerPhaseStatus,
  getWischoicerRechargeAmountLines,
} from '../../lib/wischoicer-recharge-ui'

interface WischoicerRechargeQrDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  order: WischoicerWalletRechargeView | null
  phase: WischoicerRechargePhase
  remainingSeconds: number
  expired: boolean
  onReset: () => void
  /** #125: fetch/re-fetch the QR code for a unified order (first code or
   * re-code). Absent for legacy orders, which always carry a code already. */
  onFetchCode?: (
    orderNo: string
  ) => Promise<WischoicerPaymentAttemptResult>
  fetchingCode?: boolean
  /** #125 R1 (m2): the hook-level error from the LAST automatic fetch (e.g.
   * the create-time first attempt). The dialog prefers an explicit manual
   * attempt outcome, then this, then the neutral prompt. */
  fetchError?: string | null
  /** #125 R1 (m2): the hook's latest automatic outcome (first fetch), so the
   * precise copy and the switching backoff apply without a manual click. */
  attemptResult?: WischoicerPaymentAttemptResult | null
}

export function WischoicerRechargeQrDialog(
  props: WischoicerRechargeQrDialogProps
) {
  const { t } = useTranslation()
  const { copyToClipboard, copiedText } = useCopyToClipboard({ notify: false })
  // #125 R1 (m2/I-2): the latest payment-attempt outcome is rendered, not
  // discarded — every protocol answer gets its own precise copy, and a
  // switch-in-progress starts the server-provided backoff countdown on the
  // button instead of allowing an immediate hammer. A manual click overrides
  // the hook's automatic outcome until the next result lands.
  const [manualAttempt, setManualAttempt] =
    useState<WischoicerPaymentAttemptResult | null>(null)
  const [retryIn, setRetryIn] = useState(0)
  const lastAttempt = manualAttempt ?? props.attemptResult ?? null

  // A different order (or a fresh code landing) drops the manual override.
  // React's official "adjust state during render" reset — no effect needed.
  const orderNo = props.order?.orderNo ?? ''
  const codeUrl = props.order?.codeUrl
  const chainKey = `${orderNo}|${codeUrl ?? ''}`
  const [seenChainKey, setSeenChainKey] = useState(chainKey)
  if (seenChainKey !== chainKey) {
    setSeenChainKey(chainKey)
    setManualAttempt(null)
  }

  // Server-provided backoff for ATTEMPT_SWITCH_IN_PROGRESS: EVERY new outcome
  // (object identity — automatic or manual) re-arms the countdown, so a second
  // switching answer after the first backoff expired disables the button again
  // with the fresh retryAfter. The countdown value itself is derived at render
  // time; only the ticking interval lives in an effect. Never persisted.
  const [seenAttempt, setSeenAttempt] =
    useState<WischoicerPaymentAttemptResult | null>(null)
  if (seenAttempt !== lastAttempt) {
    setSeenAttempt(lastAttempt)
    setRetryIn(
      lastAttempt?.kind === 'switching' && lastAttempt.retryAfterSeconds > 0
        ? lastAttempt.retryAfterSeconds
        : 0
    )
  }

  // Backoff countdown ticker: only the interval lives in an effect; the value
  // itself is derived at render time from the latest outcome. It lives with
  // the dialog, never persisted.
  useEffect(() => {
    if (retryIn <= 0) return
    const timer = setInterval(() => {
      setRetryIn((n) => (n <= 1 ? 0 : n - 1))
    }, 1000)
    return () => clearInterval(timer)
  }, [retryIn])

  const status = getWischoicerPhaseStatus(props.phase, t)
  // #125 R1 (m8): only a genuinely pending_payment order counts as "waiting
  // for the QR window". The refund-in-flight family lands on `unknown` — an expired
  // countdown there must NOT show "QR expired, start a new recharge".
  const pendingWindow = props.phase === 'pending_payment'
  const showQr = pendingWindow && !!codeUrl && !props.expired
  // A unified order whose code could not be fetched (switch in progress,
  // failure): offer an explicit retry instead of an indefinite spinner.
  const needsCodeFetch =
    pendingWindow && !codeUrl && !props.expired && !!props.onFetchCode
  const amountLines = props.order
    ? getWischoicerRechargeAmountLines(props.order)
    : null

  const handleFetchClick = () => {
    if (!orderNo || !props.onFetchCode) return
    const resultPromise = props.onFetchCode(orderNo)
    void resultPromise.then((result) => {
      setManualAttempt(result)
    })
  }

  const attemptMessage = (): string | null => {
    if (!lastAttempt) return props.fetchError ?? null
    switch (lastAttempt.kind) {
      case 'switching':
        return t('Switching QR code, please retry shortly')
      case 'expired':
        return t('Order expired, please start a new recharge')
      case 'notPayable':
        return t('This order cannot be paid right now. Please contact support.')
      case 'notFound':
        return t('Order not found')
      case 'alreadyPaid':
        return null // the phase area already shows the paid state
      default:
        return t('Failed to load the QR code, please retry')
    }
  }

  const renderStatusBody = (): ReactNode => {
    if (showQr && codeUrl) {
      return (
        <>
          <div className='rounded-xl border bg-white p-3'>
            <QRCodeSVG value={codeUrl} size={200} />
          </div>
          <div className='text-center'>
            <div className='text-muted-foreground text-xs'>
              {t('Scan with WeChat to pay')}
            </div>
            <div className='text-foreground mt-1 text-2xl font-semibold tabular-nums'>
              {formatCountdown(props.remainingSeconds)}
            </div>
            <div className='text-muted-foreground text-xs'>
              {t('QR code expires after the countdown')}
            </div>
          </div>
        </>
      )
    }
    if (props.expired && pendingWindow) {
      return (
        <div className='text-center'>
          <div className='text-foreground text-sm font-medium'>
            {t('QR code expired')}
          </div>
          <div className='text-muted-foreground mt-1 text-xs'>
            {t('The payment window has closed. Start a new recharge.')}
          </div>
        </div>
      )
    }
    if (needsCodeFetch) {
      const message = attemptMessage()
      return (
        <div className='flex flex-col items-center gap-3 py-4'>
          {props.fetchingCode ? (
            <Loader2 className='text-muted-foreground h-8 w-8 animate-spin' />
          ) : null}
          <div className='text-muted-foreground text-sm'>
            {message ?? t('The QR code is not ready yet. Fetch it to continue.')}
          </div>
          {lastAttempt?.kind === 'switching' && retryIn > 0 ? (
            <div className='text-muted-foreground text-xs tabular-nums'>
              {t('Retrying in {{seconds}}s', { seconds: retryIn })}
            </div>
          ) : null}
          <Button
            variant='outline'
            size='sm'
            disabled={props.fetchingCode || retryIn > 0}
            onClick={handleFetchClick}
          >
            <RefreshCw className='h-4 w-4' />
            {t('Get QR code')}
          </Button>
        </div>
      )
    }
    if (props.phase === 'crediting' || props.phase === 'unknown') {
      return (
        <div className='flex flex-col items-center gap-2 py-4'>
          <Loader2 className='text-muted-foreground h-8 w-8 animate-spin' />
          <div className='text-muted-foreground text-sm'>
            {status.hint ?? t('Processing')}
          </div>
        </div>
      )
    }
    if (props.phase === 'success') {
      return (
        <div className='flex flex-col items-center gap-2 py-4'>
          <div className='bg-success/10 flex h-12 w-12 items-center justify-center rounded-full'>
            <Check className='h-6 w-6 text-green-600' />
          </div>
          <div className='text-foreground text-sm font-medium'>
            {t('Recharge successful')}
          </div>
        </div>
      )
    }
    return (
      <div className='text-muted-foreground py-4 text-center text-sm'>
        {status.hint ?? status.label}
      </div>
    )
  }

  const handleReset = () => {
    props.onReset()
    props.onOpenChange(false)
  }

  const showRechargeAgain =
    (props.expired && props.phase !== 'success') || props.phase === 'closed'

  return (
    <Dialog open={props.open} onOpenChange={props.onOpenChange}>
      <DialogContent className='sm:max-w-md'>
        <DialogHeader>
          <DialogTitle>{t('WeChat Recharge')}</DialogTitle>
          <DialogDescription>
            {t('Scan the QR code with WeChat to pay')}
          </DialogDescription>
        </DialogHeader>

        {amountLines ? (
          <div className='bg-muted/50 flex flex-col gap-1 rounded-lg px-3 py-2'>
            <div className='flex items-center justify-between text-sm'>
              <span className='text-muted-foreground'>
                {t('Credited balance')}
              </span>
              <span className='font-semibold tabular-nums'>
                ¥{amountLines.balanceYuan}
              </span>
            </div>
            <div className='flex items-center justify-between text-sm'>
              <span className='text-muted-foreground'>
                {amountLines.hasSavings
                  ? t('Discounted WeChat payment')
                  : t('WeChat payment')}
              </span>
              <span className='font-semibold tabular-nums'>
                ¥{amountLines.payYuan}
              </span>
            </div>
          </div>
        ) : null}

        <div className='flex flex-col items-center gap-4 py-2'>
          <StatusBadge
            label={status.label}
            variant={status.variant}
            showDot
            copyable={false}
          />

          {renderStatusBody()}

          {orderNo ? (
            <div className='bg-muted/50 flex w-full items-center justify-between gap-2 rounded-lg px-3 py-2'>
              <div className='min-w-0'>
                <div className='text-muted-foreground text-xs'>
                  {t('Order number')}
                </div>
                <code className='text-foreground truncate font-mono text-xs'>
                  {orderNo}
                </code>
              </div>
              <Button
                variant='ghost'
                size='sm'
                className='h-7 shrink-0'
                onClick={() => copyToClipboard(orderNo)}
              >
                {copiedText === orderNo ? (
                  <Check className='h-3.5 w-3.5' />
                ) : (
                  <Copy className='h-3.5 w-3.5' />
                )}
                {t('Copy')}
              </Button>
            </div>
          ) : null}
        </div>

        <DialogFooter>
          {showRechargeAgain ? (
            <Button onClick={handleReset}>
              <RefreshCw className='h-4 w-4' />
              {t('Recharge again')}
            </Button>
          ) : null}
          <Button variant='outline' onClick={() => props.onOpenChange(false)}>
            {t('Close')}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
