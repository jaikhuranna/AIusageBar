package protocol

// Usage is GET /v2/usage: every provider and every account in one answer.
// A provider can have any number of accounts; clients loop over them and
// never name one.
type Usage struct {
	Schema      int        `json:"schema"` // 2
	Host        string     `json:"host"`
	GeneratedAt string     `json:"generated_at"`
	Providers   []Provider `json:"providers"`
}

// Provider is one service (claude, codex) and the accounts it pools.
type Provider struct {
	ID string `json:"id"`
	// SourceError is set when the server can't list this provider's accounts
	// at all, e.g. no account is signed in. Accounts is then empty.
	SourceError string `json:"source_error,omitempty"`
	// Pool is the provider's accounts together; null when none has data.
	Pool *Pool `json:"pool"`
	// Cost is an estimate of the API value of the work, not a bill. Only
	// Claude has one (from local transcripts, pooled across accounts).
	Cost     *Cost     `json:"cost"`
	Accounts []Account `json:"accounts"`
	// History is the provider's recorded pool, oldest first, only when the
	// request asks for it with ?history=.
	History []Sample `json:"history,omitempty"`
}

// Pool is what is left across a provider's accounts, as a share (0-100) of
// all of them together: two accounts at 45% and 82% left are 63.5%.
type Pool struct {
	// Accounts is how many accounts report limits (the denominator).
	Accounts          int     `json:"accounts"`
	FiveHourRemaining float64 `json:"five_hour_remaining"`
	SevenDayRemaining float64 `json:"seven_day_remaining"`
	// NowRemaining is what can be spent right now: per account the tighter
	// of its two windows.
	NowRemaining float64 `json:"now_remaining"`
}

type Cost struct {
	Today   float64 `json:"today"`
	Session float64 `json:"session"`
	Week    float64 `json:"week"`
}

// Account is one subscription. ID is stable across restarts and account
// order; Label is its email when the server knows it.
type Account struct {
	ID          string `json:"id"`
	Label       string `json:"label,omitempty"`
	SourceError string `json:"source_error,omitempty"`
	// CacheFetchedAt is when the provider last supplied these limits.
	CacheFetchedAt string  `json:"cache_fetched_at,omitempty"`
	FiveHour       *Window `json:"five_hour"`
	SevenDay       *Window `json:"seven_day"`
}

// Sample is one recorded point of a provider's pool. T is Unix seconds; the
// shares are as in Pool.
type Sample struct {
	T                 int64                    `json:"t"`
	FiveHourRemaining float64                  `json:"five_hour_remaining"`
	SevenDayRemaining float64                  `json:"seven_day_remaining"`
	Accounts          map[string]SampleAccount `json:"accounts,omitempty"`
}

// SampleAccount is one account's five-hour window at a sample, so a client
// can mark each account's session resets.
type SampleAccount struct {
	FiveHourRemaining float64 `json:"five_hour_remaining"`
	FiveHourResetsAt  int64   `json:"five_hour_resets_at,omitempty"`
}
