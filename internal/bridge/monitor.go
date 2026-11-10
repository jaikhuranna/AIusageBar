// monitor is the single sampler. One poll loop reads provider data, caches
// the wire snapshot, and evaluates alert thresholds; every HTTP handler reads
// that cache instead of re-scanning the transcripts themselves.
//
// It is also the single writer of alert events: clients render events, they
// never derive them.
package bridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	pairCodeTTL      = 2 * time.Minute
	maxPairFailures  = 10          // wrong codes before every pending code is burned
	defaultThreshold = "80,95,100" // 100 = the window is exhausted
)

type monitor struct {
	mu        sync.Mutex
	codexMu   sync.Mutex
	codex     *codexSource
	codexSnap wireSnapshot
	hub       *hubSource
	// claude is every Claude account in order (one without a hub); the first
	// carries the pooled cost. claudeErr says why it is empty.
	claude    []wireSnapshot
	claudeErr string
	pools     map[string]*poolHistory // per provider, see pool.go
	st        *state

	thresholds []int
	hysteresis int

	pending  map[string]time.Time // pairing code -> expiry
	failures int

	// publicURL is where a tunnel serves this bridge. Set means reachable from
	// the internet, so every request needs a credential, paired or not.
	publicURL string

	// shareOrigins, when set, opens GET /share: the two limits and nothing
	// else, readable without a token by pages on these origins ("*" = any).
	shareOrigins []string

	// refresh, when set, has the official CLI refresh Claude Code's usage
	// cache before a client is answered from it. See refresh.go.
	refresh *refresher

	started time.Time
}

// localID is the account id of a provider's only account when the server
// reads it from this machine (Claude without a hub, Codex).
const localID = "local"

func newMonitor(thresholds []int, hysteresis int) *monitor {
	pools := map[string]*poolHistory{}
	for _, f := range poolFamilies {
		pools[f] = loadPoolHistory(poolHistoryPath(f), time.Now())
	}
	return &monitor{
		claudeErr:  "Waiting for the first server sample.",
		st:         loadState(statePath()),
		thresholds: thresholds,
		hysteresis: hysteresis,
		pending:    map[string]time.Time{},
		pools:      pools,
		started:    time.Now(),
	}
}

// parseThresholds turns "80,95" into a sorted-as-given []int, ignoring junk.
func parseThresholds(s string) []int {
	var out []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil || n <= 0 || n > 100 {
			log.Printf("ignoring bad threshold %q", part)
			continue
		}
		out = append(out, n)
	}
	return out
}

func (m *monitor) run(ctx context.Context) {
	m.poll()
	m.pollCodex()
	m.pollHub()
	m.recordPools()
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.poll()
			m.pollCodex()
			m.pollHub()
			m.recordPools()
		}
	}
}

// poll samples every Claude account and the pooled cost. It is the sampler
// loop's Claude round and the only caller of gather().
func (m *monitor) poll() {
	var accts []snapshot
	provErr := ""
	if m.hub != nil {
		accts, provErr = m.hub.all()
		if len(accts) > 0 {
			// The transcripts are pooled; the first account's windows date the cost.
			accts[0] = withCost(accts[0])
		}
	} else {
		s := gather() // the only place the transcripts get scanned
		s.provider, s.id = "claude", localID
		accts = []snapshot{s}
	}
	m.storeClaude(accts, provErr, false)
}

// pollHub re-reads the hub's accounts without rescanning the transcripts for
// the cost. The hub itself limits how often it is really asked.
func (m *monitor) pollHub() {
	if m.hub == nil {
		return
	}
	accts, provErr := m.hub.all()
	m.storeClaude(accts, provErr, true)
}

func (m *monitor) storeClaude(accts []snapshot, provErr string, keepCost bool) {
	wires := make([]wireSnapshot, len(accts))
	for i, s := range accts {
		wires[i] = wireOf(s)
		wires[i].CostAvailable = i == 0
	}
	now := time.Now()
	m.mu.Lock()
	if keepCost && len(wires) > 0 && len(m.claude) > 0 {
		old := m.claude[0]
		wires[0].CostToday, wires[0].CostSession, wires[0].CostWeek = old.CostToday, old.CostSession, old.CostWeek
	}
	m.claude, m.claudeErr = wires, provErr
	var fired []event
	for i, s := range accts {
		if s.sourceError != "" {
			continue
		}
		// The first two accounts were the old "claude" and "claude2"
		// providers; their alert state moves to the account id once.
		var legacy []string
		switch i {
		case 0:
			legacy = []string{""}
		case 1:
			legacy = []string{"claude2:"}
		}
		fired = append(fired, m.evaluateLocked(s, now, legacy...)...)
	}
	m.saveIfFiredLocked(fired)
	m.mu.Unlock()
	logEvents(fired)
}

func (m *monitor) saveIfFiredLocked(fired []event) {
	if len(fired) == 0 {
		return
	}
	if err := m.st.save(); err != nil {
		log.Printf("state save: %v", err)
	}
}

func logEvents(fired []event) {
	for _, e := range fired {
		log.Printf("event %s %s %s/%s %s (%d%%)", e.ID, e.Kind, e.Provider, e.Account, e.Window, e.Snapshot.Utilization)
	}
}

// evaluateLocked compares an account's new sample against the persisted
// arming state and returns any events it appended. Hysteresis lives here and
// nowhere else. legacy, when given, is the state-key prefix the account had
// before accounts had ids; that state is adopted the first time.
func (m *monitor) evaluateLocked(s snapshot, now time.Time, legacy ...string) []event {
	provider, id := s.provider, s.id
	if provider == "" {
		provider = "claude"
	}
	if id == "" {
		id = localID
	}
	prefix := provider + "/" + id + ":"
	if len(legacy) > 0 {
		m.st.adopt(legacy[0], prefix)
	}
	var fired []event
	at := now.UTC().Format(time.RFC3339)

	for _, win := range []struct {
		name string
		w    *limitWindow
	}{{"five_hour", s.fiveHour}, {"seven_day", s.sevenDay}} {
		if win.w == nil {
			continue
		}
		stateKey := prefix + win.name
		util := win.w.Utilization
		resetsAt := ""
		var resetsIn int64
		if t := win.w.resetTime(); !t.IsZero() {
			resetsAt = t.UTC().Format(time.RFC3339)
			if d := time.Until(t); d > 0 {
				resetsIn = int64(d.Seconds())
			}
		}
		snap := eventSnap{Utilization: util, ResetsInSec: resetsIn}

		// A window whose resets_at moved has rolled over: good news, and the
		// thresholds below re-arm on the same signal. An untouched window is
		// the exception: Codex moves its reset along with the clock until it
		// is used, which is no rollover until the old reset time has passed.
		if prev := m.st.LastReset[stateKey]; prev != "" && resetsAt != "" && resetsAt != prev && (util > 0 || !now.Before(parseTime(prev))) {
			fired = append(fired, m.st.appendEvent(event{
				Provider:  provider,
				Account:   id,
				DedupeKey: stateKey + ":reset:" + resetsAt,
				Kind:      "window_reset",
				Window:    win.name,
				Severity:  "info",
				At:        at,
				Snapshot:  snap,
			}))
		}
		if resetsAt != "" {
			m.st.LastReset[stateKey] = resetsAt
		}

		for _, th := range m.thresholds {
			key := stateKey + ":" + strconv.Itoa(th)
			firedFor, armed := m.st.Fired[key]
			if armed && (firedFor != resetsAt || util <= th-m.hysteresis) {
				delete(m.st.Fired, key) // new window, or dropped far enough back
				armed = false
			}
			if armed || util < th {
				continue
			}
			sev := "warn"
			if th >= 95 {
				sev = "critical"
			}
			fired = append(fired, m.st.appendEvent(event{
				Provider:  provider,
				Account:   id,
				DedupeKey: fmt.Sprintf("%s:%d:%s", stateKey, th, resetsAt),
				Kind:      "threshold_crossed",
				Window:    win.name,
				Threshold: th,
				Severity:  sev,
				At:        at,
				Snapshot:  snap,
			}))
			m.st.Fired[key] = resetsAt
		}
	}
	return fired
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// freshen is called before answering a client: if Claude Code's cache was
// stale and the CLI just refreshed it, resample now rather than serve the old
// sample for up to pollInterval. The refresher's lock keeps this to one extra
// sample per refresh, however many clients are waiting.
func (m *monitor) freshen() {
	if m.refresh.ensureFresh() {
		m.poll()
	}
}

// eventsSince returns events with an id strictly greater than since ("" = all
// we still hold), plus the new high-water mark to pass back next time.
func (m *monitor) eventsSince(since string) ([]event, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []event{}
	for _, e := range m.st.Events {
		if since == "" || e.ID > since {
			out = append(out, e)
		}
	}
	high := since
	if n := len(m.st.Events); n > 0 {
		high = m.st.Events[n-1].ID
	}
	return out, high
}

// ---------- pairing ----------

// newPairCode mints a single-use 6-digit code, valid for pairCodeTTL.
func (m *monitor) newPairCode() string {
	code := randomDigits(6)
	m.mu.Lock()
	defer m.mu.Unlock()
	for c, exp := range m.pending {
		if time.Now().After(exp) {
			delete(m.pending, c)
		}
	}
	m.pending[code] = time.Now().Add(pairCodeTTL)
	return code
}

// redeem exchanges a valid code for a per-device token. Codes are single-use,
// and a run of wrong guesses burns every pending code rather than letting a
// LAN attacker walk the 6-digit space.
func (m *monitor) redeem(code, name string) (device, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	exp, ok := m.pending[code]
	if !ok || time.Now().After(exp) {
		delete(m.pending, code)
		m.failures++
		if m.failures >= maxPairFailures {
			m.pending = map[string]time.Time{}
			m.failures = 0
			log.Printf("pairing: too many bad codes, pending codes invalidated")
		}
		return device{}, false
	}
	delete(m.pending, code)
	m.failures = 0

	if name == "" {
		name = "device"
	}
	d := device{
		ID:       randomHex(8),
		Name:     name,
		Token:    randomToken(),
		PairedAt: time.Now().UTC().Format(time.RFC3339),
	}
	m.st.Devices = append(m.st.Devices, d)
	if err := m.st.save(); err != nil {
		log.Printf("state save: %v", err)
	}
	log.Printf("paired device %q (%s); the bridge now requires a token", d.Name, d.ID)
	return d, true
}

// tokenOK accepts the shared secret or any paired device token.
func (m *monitor) tokenOK(shared, tok string) bool {
	if tok == "" {
		return false
	}
	if shared != "" && subtle.ConstantTimeCompare([]byte(shared), []byte(tok)) == 1 {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.st.Devices {
		if subtle.ConstantTimeCompare([]byte(d.Token), []byte(tok)) == 1 {
			return true
		}
	}
	return false
}

// authRequired is true once there is any credential to check: a shared secret,
// or at least one paired device. Pairing a watch closes the bridge. A public
// bridge is closed from the start.
func (m *monitor) authRequired(shared string) bool {
	if shared != "" || m.publicURL != "" {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.st.Devices) > 0
}

// ---------- helpers ----------

// etagOf hashes the fields that carry meaning. generated_at and resets_in_sec
// are deliberately excluded: they change on every poll but say nothing new, so
// including them would make every request a full body over a Bluetooth proxy.
// A 304 means "your copy is still current as of now".
func etagOf(w wireSnapshot) string {
	h := sha256.New()
	fmt.Fprintf(h, "v%d|%s|%s|%s|%s|%s|%t|", schemaVersion, w.Host, w.Provider, w.SourceError, w.Account, w.AccountID, w.CostAvailable)
	// Source age is visible data. A successful upstream refresh must reach
	// clients even when utilization is unchanged, or they eventually dim a
	// perfectly fresh quota snapshot.
	fmt.Fprint(h, w.CacheFetchedAt)
	for _, win := range []*wireWindow{w.FiveHour, w.SevenDay} {
		if win == nil {
			fmt.Fprint(h, "nil|")
			continue
		}
		fmt.Fprintf(h, "%d@%s/%d|", win.Utilization, win.ResetsAt, win.WindowMinutes)
	}
	fmt.Fprintf(h, "%.2f|%.2f|%.2f", w.CostToday, w.CostSession, w.CostWeek)
	return `"` + hex.EncodeToString(h.Sum(nil))[:16] + `"`
}

func randomDigits(n int) string {
	b := make([]byte, n)
	for i := range b {
		v, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			v = big.NewInt(int64(time.Now().UnixNano() % 10))
		}
		b[i] = byte('0' + v.Int64())
	}
	return string(b)
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (m *monitor) pollCodex() {
	if m.codex == nil {
		return
	}
	m.codexMu.Lock()
	defer m.codexMu.Unlock()
	s := m.codex.sample()
	s.provider, s.id = "codex", localID
	m.mu.Lock()
	m.codexSnap = wireOf(s)
	var fired []event
	if s.sourceError == "" {
		fired = m.evaluateLocked(s, time.Now(), "codex:")
	}
	m.saveIfFiredLocked(fired)
	m.mu.Unlock()
	logEvents(fired)
}

// claudeAccounts is a copy of every Claude account's latest snapshot.
func (m *monitor) claudeAccounts() ([]wireSnapshot, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.claude), m.claudeErr
}

func (m *monitor) codexAccount() wireSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.codexSnap.Provider == "" {
		return wireOf(snapshot{provider: "codex", id: localID, sourceError: "Waiting for Codex on the desktop."})
	}
	return m.codexSnap
}
