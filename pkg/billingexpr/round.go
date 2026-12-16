package billingexpr

import "github.com/QuantumNous/new-api/common"

// QuotaRound converts a float64 quota value to int using half-away-from-zero
// rounding with int32 saturation. Every tiered billing path (pre-consume,
// settlement, breakdown validation, log fields) MUST use this function to
// avoid +-1 discrepancies.
//
// It delegates to common.QuotaRound so all quota rounding/conversion shares
// one saturation + logging policy (see common/quota_math.go).
func QuotaRound(f float64) int {
	return common.QuotaRound(f)
}

// QuotaRoundStrict rejects an unrepresentable pre-consume estimate.
func QuotaRoundStrict(f float64) (int, error) {
	return common.QuotaRoundStrict(f)
}

// TokenPreConsumeQuota converts one token-billing expression run into the
// reservation quota. Expression coefficients are $/1M tokens; token-priced
// leaves are scaled by the reservation multiplier while request-priced leaves
// are not. It returns the pre-group quota as well, because billing snapshots
// record it. Pre-consume estimation and any caller that re-estimates a frozen
// snapshot MUST use this function so the conversion has a single definition.
func TokenPreConsumeQuota(rawCost float64, trace TraceResult, quotaPerUnit, preConsumeMultiplier, groupRatio float64) (beforeGroup float64, quota int, err error) {
	beforeGroup = rawCost / 1_000_000 * quotaPerUnit
	if trace.BillingUnit != BillingUnitRequest {
		beforeGroup *= preConsumeMultiplier
	}
	quota, err = QuotaRoundStrict(beforeGroup * groupRatio)
	return beforeGroup, quota, err
}
