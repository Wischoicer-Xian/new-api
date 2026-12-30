package controller

import (
	"errors"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirectTaskQuotaReserveErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		err     error
		status  int
		code    types.ErrorCode
		refunds int
	}{
		{"即时账户余额不足", model.QuotaWriteDirect, types.NewErrorWithStatusCode(errors.New("insufficient balance"), types.ErrorCodeInsufficientUserQuota, http.StatusForbidden), http.StatusForbidden, types.ErrorCodeInsufficientUserQuota, 1},
		{"即时账户写库失败", model.QuotaWriteDirect, errors.New("synthetic write error"), http.StatusInternalServerError, types.ErrorCodeUpdateDataError, 1},
		{"即时账户提交待核", model.QuotaWriteDirect, model.ErrSettlementCommitUnknown, http.StatusInternalServerError, types.ErrorCodeUpdateDataError, 0},
		{"继承账户保持原响应", model.QuotaWriteInherit, errors.New("synthetic write error"), http.StatusForbidden, types.ErrorCodeInsufficientUserQuota, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := []string{}
			db := setupTaskSubmissionDatabase(t, true, &events)
			migrateTaskFixtureTables(t, db, &model.User{}, &model.Token{})
			require.NoError(t, db.Create(&model.User{Id: 1, Username: "lcqa-test", AffCode: "lcqa1"}).Error)
			require.NoError(t, db.Create(&model.Token{Id: 2, UserId: 1, Key: "synthetic-task-key"}).Error)
			require.NoError(t, db.Table(db.NamingStrategy.TableName("WischoicerIdentity")).Create(&model.WischoicerIdentity{
				UserID: 1, TokenID: 2, CloudID: "p:lcqa:0000000000000001", QuotaWriteMode: tc.mode,
			}).Error)
			billing := &taskSubmissionTestBilling{events: &events, reserveErr: tc.err}
			info := taskSubmissionRelayInfo(billing)
			info.TokenId = 2
			c := taskSubmissionTestContext()
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			outcome, failure := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				return &relay.TaskSubmitResult{Platform: "plugin", Quota: 22}, nil
			})
			require.Nil(t, outcome)
			require.NotNil(t, failure)
			assert.Equal(t, tc.status, failure.StatusCode)
			assert.Equal(t, string(tc.code), failure.Code)
			assert.Equal(t, tc.refunds, billing.refunds)
			if errors.Is(tc.err, model.ErrSettlementCommitUnknown) {
				assert.True(t, failure.NoRetry)
			}
		})
	}
}

func TestDirectTaskQuotaDurableUnknownStopsTerminalBilling(t *testing.T) {
	events := []string{}
	db := setupTaskSubmissionDatabase(t, true, &events)
	migrateTaskFixtureTables(t, db, &model.User{}, &model.Token{})
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "lcqa-durable", AffCode: "lcqa2"}).Error)
	require.NoError(t, db.Create(&model.Token{Id: 2, UserId: 1, Key: "synthetic-durable-key"}).Error)
	require.NoError(t, db.Table(db.NamingStrategy.TableName("WischoicerIdentity")).Create(&model.WischoicerIdentity{
		UserID: 1, TokenID: 2, CloudID: "p:lcqa:0000000000000002", QuotaWriteMode: model.QuotaWriteDirect,
	}).Error)
	billing := &taskSubmissionTestBilling{events: &events, settleErr: model.ErrSettlementCommitUnknown}
	info := taskSubmissionRelayInfo(billing)
	info.TokenId = 2
	c := taskSubmissionTestContext()
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	outcome, failure := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{Platform: "plugin", Quota: 22, UpstreamTaskID: "synthetic-upstream"}, nil
	})
	require.Nil(t, outcome)
	require.NotNil(t, failure)
	assert.True(t, failure.NoRetry)
	assert.Zero(t, billing.refunds)
	var task model.Task
	require.NoError(t, db.Take(&task, "task_id = ?", "task_public").Error)
	ledger, err := model.GetTaskTerminalLedger(task.ID)
	require.NoError(t, err)
	require.NotNil(t, ledger)
	assert.Equal(t, model.BillingStateManualReview, ledger.State)
	plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
	require.NoError(t, err)
	assert.Equal(t, model.TaskTerminalPhaseSubmit, plan.Phase)
	assert.Equal(t, model.TaskTerminalFundingStepMoving, plan.FundingStep)
}
