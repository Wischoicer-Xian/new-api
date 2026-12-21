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
import { describe, expect, it } from 'vitest'

import { canAccessNewApiWallet } from '../new-api-wallet-access'

describe('new-api wallet access by user group', () => {
  it('keeps the wallet available to Wischoicer-managed users', () => {
    expect(canAccessNewApiWallet('知言云策')).toBe(true)
  })

  it.each([undefined, null, '', 'default', 'wis285-test-group'])(
    'keeps the wallet available for any other group %s',
    (group) => {
      expect(canAccessNewApiWallet(group)).toBe(true)
    }
  )

  it('does not hide unrelated group names', () => {
    expect(canAccessNewApiWallet('知言云策测试组')).toBe(true)
  })
})
