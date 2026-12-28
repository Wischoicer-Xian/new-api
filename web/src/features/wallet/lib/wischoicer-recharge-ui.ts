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
import type { TFunction } from 'i18next'

import type { StatusVariant } from '@/components/status-badge'

import {
  authoritativePayAmountCents,
  formatCentsAsYuan,
  rechargeSavingsCents,
  type WischoicerRechargePhase,
  type WischoicerRechargePromotion,
  type WischoicerWalletRechargeView,
} from './wischoicer-recharge'

export interface WischoicerPhaseStatus {
  label: string
  variant: StatusVariant
  /** Optional longer user-facing hint shown under the status. */
  hint?: string
}

/**
 * Map a user-facing recharge phase to a localized label + badge variant + hint.
 * Every backend phase (and the neutral "unknown" fallback) gets a plain-language
 * user message; none of these strings reveal quota, tokens, internal codes or
 * service names.
 */
export function getWischoicerPhaseStatus(
  phase: WischoicerRechargePhase,
  t: TFunction
): WischoicerPhaseStatus {
  switch (phase) {
    case 'pending_payment':
      return {
        label: t('Awaiting payment'),
        variant: 'warning',
        hint: t('Scan the QR code with WeChat to pay'),
      }
    case 'crediting':
      return {
        label: t('Payment received, crediting'),
        variant: 'info',
        hint: t('Your balance is being updated, please wait'),
      }
    case 'success':
      return {
        label: t('Recharge successful'),
        variant: 'success',
      }
    case 'closed':
      return {
        label: t('Order closed'),
        variant: 'neutral',
        hint: t('This order has been closed. Please start a new recharge.'),
      }
    case 'credit_failed':
      return {
        label: t('Recharge failed'),
        variant: 'danger',
        hint: t(
          'Payment was received but crediting failed. Please contact support.'
        ),
      }
    case 'refunded':
      // Unified checkout only (#125): the payment was sent back to WeChat.
      return {
        label: t('Recharge refunded'),
        variant: 'neutral',
        hint: t('This payment has been refunded to your WeChat account.'),
      }
    default:
      return {
        label: t('Processing'),
        variant: 'info',
        hint: t('Updating order status, please wait'),
      }
  }
}

/** Whether the read-only promotion config describes a live campaign. */
export function hasActiveRechargePromotion(
  promotion: WischoicerRechargePromotion | null
): boolean {
  return !!promotion?.active && promotion.discountBasisPoints !== 10000
}

/** 活动截止时间文案（Unix 秒）。只展示服务端给的截止时间。 */
export function formatPromotionEndAt(
  endAt: number | undefined,
  t: TFunction
): string {
  if (typeof endAt !== 'number') return ''
  // 用本地可读格式，不做折扣或金额推算。
  return t('Promotion ends at {{time}}', {
    time: new Date(endAt * 1000).toLocaleString(),
  })
}

/** 订单展示口径：充值余额、微信实付、本次节省（全部来自服务端权威字段）。 */
export interface WischoicerRechargeAmountLines {
  balanceYuan: string
  payYuan: string
  savingsYuan: string
  hasSavings: boolean
}

export function getWischoicerRechargeAmountLines(
  order: WischoicerWalletRechargeView
): WischoicerRechargeAmountLines {
  const payCents = authoritativePayAmountCents(order)
  const savingsCents = rechargeSavingsCents(order)
  return {
    balanceYuan: formatCentsAsYuan(order.amountCents),
    payYuan: formatCentsAsYuan(payCents),
    savingsYuan: formatCentsAsYuan(savingsCents),
    hasSavings: savingsCents > 0,
  }
}
