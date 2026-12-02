package billingexpr

import (
	"fmt"
	"math"
)

// QuotaRound converts a float64 quota value to int using half-away-from-zero
// rounding. Every tiered billing path (pre-consume, settlement, breakdown
// validation, log fields) MUST use this function to avoid +-1 discrepancies.
func QuotaRound(f float64) int {
	return int(math.Round(f))
}

// QuotaRoundStrict rejects an unrepresentable pre-consume estimate. Quota
// columns are 32-bit integers in the database, so a NaN or out-of-range
// estimate must fail fast instead of wrapping around.
func QuotaRoundStrict(f float64) (int, error) {
	if math.IsNaN(f) || f >= math.MaxInt32 || f <= math.MinInt32 {
		return 0, fmt.Errorf("quota estimate out of int32 range: %g", f)
	}
	return QuotaRound(f), nil
}
