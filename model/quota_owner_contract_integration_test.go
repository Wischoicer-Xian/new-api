//go:build integration

package model

import "testing"

// 真库上的归属核实契约：行锁、唯一索引与列宽按 MySQL / PostgreSQL 语义执行时，
// fail-closed、提交不明不重放与热路径查询预算与 SQLite 逐条一致。
func TestQuotaOwnerContract_RealDB(t *testing.T) {
	setupWischoicerIntegrationDB(t)
	t.Run("FailClosed", checkQuotaOwnerContractFailClosed)
	t.Run("CommitUnknownNeverReplays", checkQuotaOwnerContractCommitUnknownNeverReplays)
	t.Run("WarmRouteQueryBudget", checkQuotaOwnerContractWarmRouteQueryBudget)
}
