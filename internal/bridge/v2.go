// v2 is the account-generic API: GET /v2/usage answers every provider and
// every account in one request, GET /v2/events every alert. The wire types are
// in internal/protocol/v2.go and the contract is README -> Endpoints.
package bridge

import (
	"aiusagebar/internal/protocol"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	schemaV2        = 2
	maxHistoryHours = 14 * 24
)

// usageV2 serves GET /v2/usage[?history=<hours>].
func usageV2(token string, m *monitor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r, token, m) {
			unauthorized(w)
			return
		}
		hours := 0
		if v := r.URL.Query().Get("history"); v != "" {
			n, err := strconv.Atoi(strings.TrimSuffix(v, "h"))
			if err != nil || n < 0 || n > maxHistoryHours {
				http.Error(w, "history must be 0 to 336 hours", http.StatusBadRequest)
				return
			}
			hours = n
		}
		// Asking is refreshing. Each source has its own lock and rate limit,
		// so they run side by side and the answer waits for the slowest.
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if m.hub != nil {
				m.pollHub()
			} else {
				m.freshen()
			}
		}()
		go func() { defer wg.Done(); m.pollCodex() }()
		wg.Wait()
		m.recordPools()

		u := m.usageV2(time.Now(), hours)
		etag := etagV2(u)
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		if matchesETag(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		writeJSON(w, u)
	}
}

func (m *monitor) usageV2(now time.Time, historyHours int) protocol.Usage {
	claude, claudeErr := m.claudeAccounts()
	u := protocol.Usage{
		Schema:      schemaV2,
		Host:        hostname(),
		GeneratedAt: now.UTC().Format(time.RFC3339),
		Providers: []protocol.Provider{
			providerV2("claude", claude, claudeErr),
			providerV2("codex", []wireSnapshot{m.codexAccount()}, ""),
		},
	}
	if len(claude) > 0 {
		c := claude[0]
		u.Providers[0].Cost = &protocol.Cost{Today: c.CostToday, Session: c.CostSession, Week: c.CostWeek}
	}
	if historyHours > 0 {
		for i := range u.Providers {
			p := &u.Providers[i]
			hist := m.pools[p.ID].since(now.Add(-time.Duration(historyHours) * time.Hour))
			p.History = shareSamples(hist, legacyKeys(p.ID, m.poolSnaps(p.ID)), len(p.Accounts))
		}
	}
	return u
}

func providerV2(id string, accts []wireSnapshot, provErr string) protocol.Provider {
	p := protocol.Provider{ID: id, SourceError: provErr, Accounts: []protocol.Account{}}
	for _, a := range accts {
		p.Accounts = append(p.Accounts, protocol.Account{
			ID:             a.AccountID,
			Label:          a.Account,
			SourceError:    a.SourceError,
			CacheFetchedAt: a.CacheFetchedAt,
			FiveHour:       refreshCountdown(a.FiveHour),
			SevenDay:       refreshCountdown(a.SevenDay),
		})
	}
	if ms := poolMembers(accts); len(ms) > 0 {
		s := sampleOf(ms, time.Now())
		n := float64(len(ms))
		p.Pool = &protocol.Pool{
			Accounts:          len(ms),
			FiveHourRemaining: round(s.FiveHourRemainingPct/n, 1),
			SevenDayRemaining: round(s.RemainingPct/n, 1),
			NowRemaining:      round(s.EffectiveRemainingPct/n, 1),
		}
	}
	return p
}

// etagV2 hashes everything but generated_at and the countdowns, as etagOf
// does for one snapshot, so an idle server answers 304.
func etagV2(u protocol.Usage) string {
	h := sha256.New()
	fmt.Fprintf(h, "v%d|%s|", u.Schema, u.Host)
	for _, p := range u.Providers {
		fmt.Fprintf(h, "%s|%s|", p.ID, p.SourceError)
		if p.Cost != nil {
			fmt.Fprintf(h, "%.2f|%.2f|%.2f|", p.Cost.Today, p.Cost.Session, p.Cost.Week)
		}
		for _, a := range p.Accounts {
			fmt.Fprintf(h, "%s|%s|%s|%s|", a.ID, a.Label, a.SourceError, a.CacheFetchedAt)
			for _, win := range []*wireWindow{a.FiveHour, a.SevenDay} {
				if win == nil {
					fmt.Fprint(h, "nil|")
					continue
				}
				fmt.Fprintf(h, "%d@%s/%d|", win.Utilization, win.ResetsAt, win.WindowMinutes)
			}
		}
		fmt.Fprintf(h, "h%d", len(p.History))
		if n := len(p.History); n > 0 {
			fmt.Fprintf(h, "@%d-%d", p.History[0].T, p.History[n-1].T)
		}
	}
	return `"` + hex.EncodeToString(h.Sum(nil))[:16] + `"`
}

// eventsV2 serves GET /v2/events[?since=]: every provider's and account's
// alerts, with one high-water mark.
func eventsV2(token string, m *monitor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !authorized(r, token, m) {
			unauthorized(w)
			return
		}
		events, high := m.eventsSince(r.URL.Query().Get("since"))
		claude, _ := m.claudeAccounts()
		legacy := legacyKeys("claude", claude)
		for i, e := range events {
			events[i] = normalizeEvent(e, legacy)
		}
		writeJSON(w, map[string]any{"schema": schemaV2, "events": events, "high_water": high})
	}
}

// normalizeEvent gives an event from before account ids its provider and
// account. legacy maps the old Claude names to account ids.
func normalizeEvent(e event, legacy map[string]string) event {
	if e.Account != "" {
		return e
	}
	switch e.Provider {
	case "codex":
		e.Account = localID
	case "", "claude", "claude2":
		name := e.Provider
		if name == "" {
			name = "claude"
		}
		e.Provider, e.Account = "claude", legacy[name]
	}
	return e
}
