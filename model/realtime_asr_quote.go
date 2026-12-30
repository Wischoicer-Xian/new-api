package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
)

// ASRQuote 只描述独立试验渠道。换算是每元对应的网关内部额度，与产品积分分开。
// 每次开流冻结整份报价。现阶段仅接受明确核准的音频秒费率，无按次最低费。
type ASRQuote struct {
	Region                  string `json:"region"`
	ProviderMicrosPerSecond int64  `json:"providerMicrosPerSecond"`
	MultiplierPPM           int64  `json:"multiplierPpm"`
	QuotaNumerator          int64  `json:"quotaNumerator"`
	QuotaDenominator        int64  `json:"quotaDenominator"`
	Minimum                 string `json:"minimum"`
	Rounding                string `json:"rounding"`
	Unit                    string `json:"unit"`
}

func (q ASRQuote) supports(rate int64) bool {
	if !asrID.MatchString(q.Region) || len(q.Region) > 48 || q.Minimum != "none" || q.Rounding != "cumulative-half-up" || q.Unit != "audio-second" {
		return false
	}
	for _, n := range []int64{q.ProviderMicrosPerSecond, q.MultiplierPPM, q.QuotaNumerator, q.QuotaDenominator} {
		if n <= 0 || n > common.MaxWalletQuota {
			return false
		}
	}
	// 比较整数乘积，避免除法或浮点进位把不一致的报价当作相等。
	quoted := decimal.NewFromInt(q.ProviderMicrosPerSecond).Mul(decimal.NewFromInt(q.MultiplierPPM)).Mul(decimal.NewFromInt(q.QuotaNumerator))
	effective := decimal.NewFromInt(rate).Mul(decimal.NewFromInt(q.QuotaDenominator)).Mul(decimal.NewFromInt(1_000_000_000_000))
	return quoted.Equal(effective)
}

func (c ASRConfig) snapshot() (string, error) {
	if !c.Valid() {
		return "", ErrASRInvalid
	}
	data, err := common.Marshal(map[string]any{
		"version": 2, "meter": "connection-final-duration", "reservation": "cumulative-whole-seconds", "priceVersion": c.PriceVersion, "quote": c.Quote,
		"model": c.Model, "upstreamModel": c.Model, "channelId": c.ChannelID, "group": c.Group,
		"quotaPerSecond": c.QuotaPerSecond, "unitSamples": c.UnitSamples, "sampleRate": asrHz,
		"format": "pcm16le", "channels": 1,
	})
	if err != nil {
		return "", err
	}
	return string(data), nil
}
