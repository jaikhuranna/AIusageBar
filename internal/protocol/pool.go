package protocol

// PoolSample is one recorded point of a provider's pool, as stored in the
// server's history file. T is Unix seconds. The three totals are sums in
// account-percent (one account = 100); /v2/usage turns them into shares.
type PoolSample struct {
	T                     int64   `json:"t"`
	RemainingPct          float64 `json:"remaining_pct"`
	FiveHourRemainingPct  float64 `json:"five_hour_remaining_pct"`
	EffectiveRemainingPct float64 `json:"effective_remaining_pct"`
	// FiveHourRemaining is each account's own five-hour remaining (0-100) and
	// FiveHourResetsAt when that window resets (Unix seconds), keyed by
	// account id. Samples written before account ids are keyed by the old
	// provider names (claude, claude2, codex). Only accounts that report a
	// five_hour window are present.
	FiveHourRemaining map[string]float64 `json:"five_hour_remaining,omitempty"`
	FiveHourResetsAt  map[string]int64   `json:"five_hour_resets_at,omitempty"`
}
