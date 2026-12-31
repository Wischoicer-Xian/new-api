//go:build integration

package model

import "testing"

// TestWalletConsentIntegration 由 WIS_INTEGRATION_DATABASE 选择 MySQL 或 PostgreSQL，
// 与 SQLite 用例共用同一套事务矩阵（见 wischoicer_wallet_consent_test.go）。
func TestWalletConsentIntegration(t *testing.T) {
	setupWischoicerIntegrationDB(t)
	walletConsentTransactionMatrix(t, DB)
}
