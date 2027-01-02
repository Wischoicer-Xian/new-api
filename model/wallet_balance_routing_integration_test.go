//go:build integration

package model

import "testing"

// 真库上的钱包余额分流回归：MySQL 默认按 changed-rows 计数，直接账户零额扣款须保持 no-op；
// 继承账户非批量加额不得引入容量守卫与 SELECT ... FOR UPDATE 行锁。
func TestWalletBalanceRouting_RealDB(t *testing.T) {
	setupWischoicerIntegrationDB(t)
	t.Run("DirectZeroDelta", checkWalletBalanceRoutingDirectZeroDelta)
	t.Run("InheritNonBatchIncrease", checkWalletBalanceRoutingInheritNonBatchIncrease)
}
