package service

import (
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/require"
)

func TestDirectChatUsageSnapshots(t *testing.T) {
	const initial = `{"prompt_tokens":100,"total_tokens":100,"prompt_tokens_details":{"cached_tokens":40}}`
	const zero = `{"total_tokens":0}`
	for _, tc := range []struct {
		name, first, last string
		review            bool
		cost              int
	}{
		{"只有早期零值", zero, "", true, 0},
		{"空末帧不是零用量", zero, "{}", true, 0},
		{"末帧确认零用量", zero, zero, false, 0},
		{"末帧确认实际用量", zero, initial, false, 80},
		{"末帧仅撤销折扣", initial, `{"prompt_tokens_details":{"cached_tokens":0}}`, false, 100},
		{"末帧没有修正", initial, "{}", false, 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := operationFixture(t, 19480)
			info.ChannelMeta = &relaycommon.ChannelMeta{}
			info.PriceData.ModelRatio, info.PriceData.GroupRatioInfo.GroupRatio, info.PriceData.CacheRatio = 1, 1, 0.5
			info.StartTime, info.IsStream = time.Now(), true
			info.StreamStatus = relaycommon.NewStreamStatus()
			info.StreamStatus.RequireTerminal()
			require.Nil(t, PreConsumeBilling(ctx, 20, info))
			require.NoError(t, MarkDirectSending(info))

			for i, raw := range []string{tc.first, tc.last} {
				if i == 1 {
					// Chat 先读取完成原因，随后才合并同帧用量。
					info.StreamStatus.MarkCompleted()
				}
				if raw != "" {
					var usage dto.Usage
					require.NoError(t, common.UnmarshalJsonStr(raw, &usage))
					ObserveChatUsage(info, &usage, ojson.Parse(raw))
				}
			}
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
			PostTextConsumeQuota(ctx, info, info.Generation.Usage, nil)
			r := operationReceiptFor(t, info)
			if tc.review {
				require.Equal(t, ReceiptStateManualReview, r.State)
				require.False(t, r.Final)
				require.Equal(t, 80, getUserQuota(t, info.UserId))
				return
			}
			require.True(t, r.Final && r.Authoritative)
			require.NotNil(t, r.NetChargedQuota)
			require.Equal(t, tc.cost, *r.NetChargedQuota)
			require.Equal(t, 100-tc.cost, getUserQuota(t, info.UserId))
		})
	}
}
