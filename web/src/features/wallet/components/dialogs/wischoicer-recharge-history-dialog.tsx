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
import { Check, Copy, Loader2 } from 'lucide-react'
import { useCallback, useEffect, useState, type ReactNode } from 'react'
import { useTranslation } from 'react-i18next'

import { StatusBadge } from '@/components/status-badge'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Skeleton } from '@/components/ui/skeleton'
import { useCopyToClipboard } from '@/hooks/use-copy-to-clipboard'
import { formatTimestampToDate } from '@/lib/format'

import { listWischoicerRechargeHistory } from '../../api'
import {
  authoritativePayAmountCents,
  formatCentsAsYuan,
  getWischoicerRechargePhase,
  parseWischoicerHistoryPage,
  type WischoicerWalletRechargeView,
} from '../../lib/wischoicer-recharge'
import { getWischoicerPhaseStatus } from '../../lib/wischoicer-recharge-ui'

const PAGE_SIZE = 20
const SKELETON_KEYS = ['skel-1', 'skel-2', 'skel-3', 'skel-4']

interface WischoicerRechargeHistoryDialogProps {
  open: boolean
  onOpenChange: (open: boolean) => void
}

export function WischoicerRechargeHistoryDialog(
  props: WischoicerRechargeHistoryDialogProps
) {
  const { t } = useTranslation()
  const { copyToClipboard, copiedText } = useCopyToClipboard({ notify: false })

  const [items, setItems] = useState<WischoicerWalletRechargeView[]>([])
  const [nextCursor, setNextCursor] = useState<string | undefined>(undefined)
  const [loading, setLoading] = useState(false)
  const [loadingMore, setLoadingMore] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const loadFirst = useCallback(async () => {
    setLoading(true)
    setError(null)
    try {
      // #244: the read-only history endpoint replaced the legacy order list.
      // Only cursor + limit are ever sent; the server scopes by session.
      const res = await listWischoicerRechargeHistory({ limit: PAGE_SIZE })
      const page = parseWischoicerHistoryPage(res.status, res.body)
      if (page.kind === 'page') {
        setItems(page.items)
        setNextCursor(page.nextCursor)
      } else if (page.kind === 'unavailable') {
        // 503 UPSTREAM_UNAVAILABLE: billing is temporarily unreachable — this
        // must NOT render as an empty "no records" list.
        setError(
          t(
            'Recharge history is temporarily unavailable, please try again later'
          )
        )
        setItems([])
        setNextCursor(undefined)
      } else {
        setError(t('Failed to load history'))
        setItems([])
        setNextCursor(undefined)
      }
    } catch {
      setError(t('Failed to load history'))
    } finally {
      setLoading(false)
    }
  }, [t])

  useEffect(() => {
    if (props.open) {
      void loadFirst()
    }
  }, [props.open, loadFirst])

  const loadMore = useCallback(async () => {
    if (!nextCursor || loadingMore) return
    setLoadingMore(true)
    try {
      const res = await listWischoicerRechargeHistory({
        cursor: nextCursor,
        limit: PAGE_SIZE,
      })
      const page = parseWischoicerHistoryPage(res.status, res.body)
      if (page.kind === 'page') {
        setItems((prev) => [...prev, ...page.items])
        setNextCursor(page.nextCursor)
      } else if (page.kind === 'invalidCursor') {
        // #244: the opaque cursor expired or the listing scope changed — the
        // server says to restart from the first page, not to show a broken
        // tail. Reload the whole list.
        setNextCursor(undefined)
        await loadFirst()
      }
      // 'unavailable' / 'error': a transient failure keeps the existing items
      // instead of clearing the list.
    } catch {
      // keep existing items; a transient failure does not clear the list
    } finally {
      setLoadingMore(false)
    }
  }, [nextCursor, loadingMore, loadFirst])

  const renderContent = (): ReactNode => {
    if (loading) {
      return (
        <div className='space-y-2'>
          {SKELETON_KEYS.map((key) => (
            <div
              key={key}
              className='flex items-center justify-between rounded-lg border p-3'
            >
              <Skeleton className='h-4 w-24' />
              <Skeleton className='h-4 w-16' />
            </div>
          ))}
        </div>
      )
    }
    if (error) {
      return (
        <div className='text-muted-foreground py-8 text-center text-sm'>
          {error}
        </div>
      )
    }
    if (items.length === 0) {
      return (
        <div className='text-muted-foreground flex min-h-32 flex-col items-center justify-center py-8 text-center text-sm'>
          <p className='font-medium'>{t('No recharge records found')}</p>
          <p className='mt-1 text-xs'>
            {t('Your recharge history will appear here')}
          </p>
        </div>
      )
    }
    return (
      <div className='space-y-2'>
        {items.map((item) => {
          const status = getWischoicerPhaseStatus(
            getWischoicerRechargePhase(item.status),
            t
          )
          // Label each timestamp by what it actually is — never pass the QR
          // expiry off as a create/pay time. createTime (#99) is the real
          // creation instant every record carries (including unpaid closed
          // orders and recharges completed on the other product); paidTime is
          // shown only when the order was actually paid; the QR window is only
          // meaningful for an in-flight order started on this product.
          const timeLabels: { label: string; value: string }[] = []
          if (item.createTime) {
            timeLabels.push({
              label: t('Created'),
              value: formatTimestampToDate(item.createTime),
            })
          }
          if (item.paidTime) {
            timeLabels.push({
              label: t('Payment time'),
              value: formatTimestampToDate(item.paidTime),
            })
          } else if (!item.createTime && item.expireTime) {
            // Legacy façade without createTime: keep the validity window but
            // label it honestly, never as a create time.
            timeLabels.push({
              label: t('Valid until'),
              value: formatTimestampToDate(item.expireTime),
            })
          }
          return (
            <div key={item.orderNo} className='rounded-lg border p-3'>
              <div className='flex items-start justify-between gap-2'>
                <div className='min-w-0'>
                  <div className='text-foreground text-sm font-semibold'>
                    ¥{formatCentsAsYuan(item.amountCents)}
                  </div>
                  <div className='text-muted-foreground mt-0.5 flex items-center gap-1 text-xs'>
                    <code className='truncate font-mono'>{item.orderNo}</code>
                    <Button
                      variant='ghost'
                      size='sm'
                      className='h-5 w-5 p-0'
                      onClick={() => copyToClipboard(item.orderNo)}
                    >
                      {copiedText === item.orderNo ? (
                        <Check className='h-3 w-3' />
                      ) : (
                        <Copy className='h-3 w-3' />
                      )}
                    </Button>
                  </div>
                </div>
                <StatusBadge
                  label={status.label}
                  variant={status.variant}
                  showDot
                  copyable={false}
                />
              </div>
              {timeLabels.map((timeLabel) => (
                <div
                  key={timeLabel.label}
                  className='text-muted-foreground mt-1 text-xs'
                >
                  {timeLabel.label}: {timeLabel.value}
                </div>
              ))}
              {/* 有折扣订单补一行实付；无折扣订单不重复显示，且不标充值来源。 */}
              {item.discountBasisPoints &&
              item.discountBasisPoints !== 10000 ? (
                <div className='text-muted-foreground mt-1 text-xs'>
                  {t('Actual payment')}: ¥
                  {formatCentsAsYuan(authoritativePayAmountCents(item))}
                </div>
              ) : null}
            </div>
          )
        })}
      </div>
    )
  }

  return (
    <Dialog open={props.open} onOpenChange={props.onOpenChange}>
      <DialogContent className='sm:max-w-lg'>
        <DialogHeader>
          <DialogTitle>{t('Recharge History')}</DialogTitle>
          <DialogDescription>
            {t('Your WeChat recharge orders')}
          </DialogDescription>
        </DialogHeader>

        <div className='max-h-[60vh] overflow-y-auto pr-1'>
          {renderContent()}
        </div>

        {!loading && !error && nextCursor ? (
          <div className='flex justify-center'>
            <Button
              variant='outline'
              size='sm'
              onClick={loadMore}
              disabled={loadingMore}
            >
              {loadingMore ? (
                <Loader2 className='h-4 w-4 animate-spin' />
              ) : (
                t('Load more')
              )}
            </Button>
          </div>
        ) : null}
      </DialogContent>
    </Dialog>
  )
}
