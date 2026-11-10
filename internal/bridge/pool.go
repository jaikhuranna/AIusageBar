// pool turns a provider's accounts into one pooled limit and records it, so
// /v2/usage can serve the totals and the history behind the session graph.
//
// The recorded samples are in "account-percent" (one account = 100); the
// wire shares (0-100 of all accounts together) are computed when served.
package bridge

import (
	"aiusagebar/internal/protocol"
	"bufio"
	"encoding/json"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	poolMinSpacing = 5 * time.Minute // history is never denser than this
	poolHeartbeat  = time.Hour       // an unchanged pool is still sampled this often
	poolKeep       = 14 * 24 * time.Hour
	poolCompactAt  = 256 // dead lines in the file before it is rewritten
)

var poolFamilies = []string{"claude", "codex"}

// ---------- members and totals ----------

// poolMember is one account's contribution, in account-percent remaining.
type poolMember struct {
	snap      wireSnapshot
	r5, r7    float64
	effective float64
}

func remainingOf(w *wireWindow) (float64, bool) {
	if w == nil {
		return 0, false
	}
	return math.Min(math.Max(100-float64(w.Utilization), 0), 100), true
}

// poolMembers keeps the snapshots that carry limit data. A window an account
// does not report stands in for the other one, so a Codex plan with a single
// window still pools.
func poolMembers(snaps []wireSnapshot) []poolMember {
	var out []poolMember
	for _, s := range snaps {
		r5, ok5 := remainingOf(s.FiveHour)
		r7, ok7 := remainingOf(s.SevenDay)
		if !ok5 && !ok7 {
			continue
		}
		if !ok5 {
			r5 = r7
		}
		if !ok7 {
			r7 = r5
		}
		out = append(out, poolMember{snap: s, r5: r5, r7: r7, effective: math.Min(r5, r7)})
	}
	return out
}

func sampleOf(ms []poolMember, now time.Time) protocol.PoolSample {
	s := protocol.PoolSample{T: now.Unix()}
	for _, m := range ms {
		s.RemainingPct += m.r7
		s.FiveHourRemainingPct += m.r5
		s.EffectiveRemainingPct += m.effective
		if w := m.snap.FiveHour; w != nil {
			if s.FiveHourRemaining == nil {
				s.FiveHourRemaining = map[string]float64{}
			}
			s.FiveHourRemaining[m.snap.AccountID] = round(m.r5, 1)
			// An unused window's reset moves with the clock (Codex), which
			// would be a new sample and a fake reset every few minutes.
			if t, err := time.Parse(time.RFC3339, w.ResetsAt); err == nil && w.Utilization > 0 {
				if s.FiveHourResetsAt == nil {
					s.FiveHourResetsAt = map[string]int64{}
				}
				s.FiveHourResetsAt[m.snap.AccountID] = t.Unix()
			}
		}
	}
	s.RemainingPct, s.FiveHourRemainingPct, s.EffectiveRemainingPct =
		round(s.RemainingPct, 1), round(s.FiveHourRemainingPct, 1), round(s.EffectiveRemainingPct, 1)
	return s
}

func round(v float64, places int) float64 {
	p := math.Pow10(places)
	return math.Round(v*p) / p
}

// ---------- history ----------

// poolHistory is a family's recorded samples, mirrored to a JSON-lines file.
type poolHistory struct {
	mu      sync.Mutex
	path    string // "" = memory only
	samples []protocol.PoolSample
	dead    int // lines in the file that samples no longer holds
}

func poolHistoryPath(family string) string {
	p := statePath()
	if p == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(p), "pool-history-"+family+".jsonl")
}

// loadPoolHistory reads the file, dropping samples older than the retention
// period and any line that is unreadable or out of order, and rewrites it
// compacted when something was dropped.
func loadPoolHistory(path string, now time.Time) *poolHistory {
	h := &poolHistory{path: path}
	if path == "" {
		return h
	}
	f, err := os.Open(path)
	if err != nil {
		return h
	}
	defer f.Close()
	cutoff := now.Add(-poolKeep).Unix()
	lines, last := 0, int64(0)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines++
		var s protocol.PoolSample
		if json.Unmarshal(sc.Bytes(), &s) != nil || s.T < cutoff || s.T < last {
			continue
		}
		last = s.T
		h.samples = append(h.samples, s)
	}
	if dead := lines - len(h.samples); dead > 0 {
		h.dead = dead
		h.compactLocked()
	}
	return h
}

// record stores s unless it adds nothing: no change since the last sample and
// the heartbeat is not due, or the last sample is less than the minimum
// spacing old (a change within that is picked up by a later call).
func (h *poolHistory) record(s protocol.PoolSample) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := len(h.samples); n > 0 {
		last := h.samples[n-1]
		gap := time.Duration(s.T-last.T) * time.Second
		same := last.RemainingPct == s.RemainingPct && last.FiveHourRemainingPct == s.FiveHourRemainingPct &&
			last.EffectiveRemainingPct == s.EffectiveRemainingPct &&
			maps.Equal(last.FiveHourRemaining, s.FiveHourRemaining) && maps.Equal(last.FiveHourResetsAt, s.FiveHourResetsAt)
		if gap < poolMinSpacing || (same && gap < poolHeartbeat) {
			return false
		}
	}
	h.samples = append(h.samples, s)
	cutoff := s.T - int64(poolKeep.Seconds())
	drop := sort.Search(len(h.samples), func(i int) bool { return h.samples[i].T >= cutoff })
	if drop > 0 {
		h.samples = append([]protocol.PoolSample(nil), h.samples[drop:]...)
		h.dead += drop
	}
	if h.path == "" {
		return true
	}
	if h.dead >= poolCompactAt {
		h.compactLocked()
		return true
	}
	if err := os.MkdirAll(filepath.Dir(h.path), 0o700); err != nil {
		log.Printf("pool history: %v", err)
		return true
	}
	f, err := os.OpenFile(h.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		log.Printf("pool history: %v", err)
		return true
	}
	defer f.Close()
	line, _ := json.Marshal(s)
	if _, err := f.Write(append(line, '\n')); err != nil {
		log.Printf("pool history: %v", err)
	}
	return true
}

// compactLocked rewrites the file atomically from memory.
func (h *poolHistory) compactLocked() {
	if h.path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(h.path), 0o700); err != nil {
		log.Printf("pool history: %v", err)
		return
	}
	var buf []byte
	for _, s := range h.samples {
		line, _ := json.Marshal(s)
		buf = append(append(buf, line...), '\n')
	}
	tmp := h.path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o600); err != nil {
		log.Printf("pool history: %v", err)
		return
	}
	if err := os.Rename(tmp, h.path); err != nil {
		log.Printf("pool history: %v", err)
		return
	}
	h.dead = 0
}

// since returns a copy of the samples at or after t, oldest first.
func (h *poolHistory) since(t time.Time) []protocol.PoolSample {
	h.mu.Lock()
	defer h.mu.Unlock()
	i := sort.Search(len(h.samples), func(i int) bool { return h.samples[i].T >= t.Unix() })
	return append([]protocol.PoolSample{}, h.samples[i:]...)
}

// ---------- monitor glue ----------

// poolSnaps is the provider's current account snapshots.
func (m *monitor) poolSnaps(provider string) []wireSnapshot {
	if provider == "codex" {
		return []wireSnapshot{m.codexAccount()}
	}
	accts, _ := m.claudeAccounts()
	return accts
}

// recordPools samples every provider into its history. The poll loop calls
// it after each round, and /v2/usage before answering, so a request never
// serves a point newer than the history it plots.
func (m *monitor) recordPools() {
	for _, f := range poolFamilies {
		ms := poolMembers(m.poolSnaps(f))
		if len(ms) > 0 {
			m.pools[f].record(sampleOf(ms, time.Now()))
		}
	}
}

// legacyKeys maps the history keys written before account ids (claude,
// claude2, codex) to the ids of the accounts they were.
func legacyKeys(provider string, accts []wireSnapshot) map[string]string {
	if provider == "codex" {
		return map[string]string{"codex": localID}
	}
	out := map[string]string{}
	for i, a := range accts {
		if i < 2 {
			out[legacyName(i)] = a.AccountID
		}
	}
	return out
}

// shareSamples turns recorded samples (sums in account-percent) into wire
// samples (shares of every account together), renaming legacy keys.
func shareSamples(hist []protocol.PoolSample, legacy map[string]string, accounts int) []protocol.Sample {
	out := make([]protocol.Sample, 0, len(hist))
	for _, h := range hist {
		n := len(h.FiveHourRemaining)
		if n == 0 {
			n = max(accounts, 1)
		}
		s := protocol.Sample{
			T:                 h.T,
			FiveHourRemaining: round(h.FiveHourRemainingPct/float64(n), 1),
			SevenDayRemaining: round(h.RemainingPct/float64(n), 1),
		}
		for k, v := range h.FiveHourRemaining {
			if id, ok := legacy[k]; ok {
				k = id
			}
			if s.Accounts == nil {
				s.Accounts = map[string]protocol.SampleAccount{}
			}
			s.Accounts[k] = protocol.SampleAccount{FiveHourRemaining: v, FiveHourResetsAt: h.FiveHourResetsAt[k]}
		}
		// Reset times were keyed like the remaining values.
		for k, at := range h.FiveHourResetsAt {
			if id, ok := legacy[k]; ok {
				if a, ok := s.Accounts[id]; ok {
					a.FiveHourResetsAt = at
					s.Accounts[id] = a
				}
			}
		}
		out = append(out, s)
	}
	return out
}
