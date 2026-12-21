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

/**
 * 知言云策工作台与 API 平台是并列产品，客户在 API 平台内直接充值，
 * 因此钱包入口不按登录态的 user.group 区分。微信充值 façade 仍只在
 * Token A 与 billing 基址齐备时挂载，与本入口门禁相互独立。
 */
export function canAccessNewApiWallet(_group: unknown): boolean {
  return true
}
