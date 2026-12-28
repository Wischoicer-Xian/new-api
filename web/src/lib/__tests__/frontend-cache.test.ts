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
import { afterEach, expect, it } from 'vitest'

import {
  WISCHOICER_PENDING_RECHARGE_KEY,
  pendingRechargeStorageKey,
} from '@/features/wallet/lib/wischoicer-recharge'
import { initializeFrontendCache } from '@/lib/frontend-cache'

afterEach(() => {
  localStorage.clear()
})

it('removes stale UI cache keys when the frontend cache version changes', () => {
  localStorage.setItem('stale-ui-cache', 'old')

  initializeFrontendCache()

  expect(localStorage.getItem('stale-ui-cache')).toBeNull()
})

it('keeps every recharge intent across the cache sweep: its request key is the only pointer to an order that may exist (#244)', () => {
  const intent = JSON.stringify({
    clientRequestId: 'rc-unverified',
    amountCents: 5000,
    uid: '1',
    unified: true,
  })
  localStorage.setItem(pendingRechargeStorageKey('1'), intent)
  // The previous build's single slot holds records that are nobody's copy
  // yet — it survives the sweep exactly the same way.
  const legacy = JSON.stringify({
    clientRequestId: 'rc-legacy',
    amountCents: 5000,
  })
  localStorage.setItem(WISCHOICER_PENDING_RECHARGE_KEY, legacy)
  localStorage.setItem('stale-ui-cache', 'old')

  initializeFrontendCache()

  expect(localStorage.getItem(pendingRechargeStorageKey('1'))).toBe(intent)
  expect(localStorage.getItem(WISCHOICER_PENDING_RECHARGE_KEY)).toBe(legacy)
  expect(localStorage.getItem('stale-ui-cache')).toBeNull()
})
