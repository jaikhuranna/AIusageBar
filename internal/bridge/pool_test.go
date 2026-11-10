package bridge

import (
	"aiusagebar/internal/protocol"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func snapOf(id, account string, util5, util7 int, resetIn time.Duration) wireSnapshot {
	reset := t0.Add(resetIn).Format(time.RFC3339)
	return wireSnapshot{
		Provider: "claude", AccountID: id, Account: account,
		FiveHour: &wireWindow{Utilization: util5, Remaining: 100 - util5, ResetsAt: reset},
		SevenDay: &wireWindow{Utilization: util7, Remaining: 100 - util7, ResetsAt: reset},
	}
}

func TestPoolMembersClampAndFillMissingWindows(t *testing.T) {
	over := snapOf("a", "a@x.com", 130, 100, time.Hour) // upstream says over 100%
	only5 := wireSnapshot{AccountID: "b", FiveHour: &wireWindow{Utilization: 25}}
	none := wireSnapshot{AccountID: "c", SourceError: "down"}
	s := sampleOf(poolMembers([]wireSnapshot{over, only5, none}), t0)
	// over: 0 / 0 / 0. only5: its one window stands in for the other. none: left out.
	if s.RemainingPct != 75 || s.FiveHourRemainingPct != 75 || s.EffectiveRemainingPct != 75 {
		t.Errorf("sample = %+v", s)
	}
}

func TestSampleOfRecordsEachAccountsSession(t *testing.T) {
	snaps := []wireSnapshot{
		snapOf("a1", "a@x.com", 40, 20, 2*time.Hour),
		snapOf("b2", "b@x.com", 10, 70, 3*time.Hour),
		// Only a weekly window: it stands in for the pooled 5h sum but has no session of its own.
		{AccountID: "c3", SevenDay: &wireWindow{Utilization: 50, Remaining: 50}},
	}
	unused := snapOf("d4", "d@x.com", 0, 0, 5*time.Hour) // its reset moves with the clock
	s := sampleOf(poolMembers(append(snaps, unused)), t0)
	if _, ok := s.FiveHourResetsAt["d4"]; ok || s.FiveHourRemaining["d4"] != 100 {
		t.Errorf("unused window: %v %v", s.FiveHourResetsAt, s.FiveHourRemaining)
	}
	delete(s.FiveHourRemaining, "d4")
	s.FiveHourRemainingPct -= 100
	if s.FiveHourRemainingPct != 200 {
		t.Errorf("pooled 5h = %v, want 200", s.FiveHourRemainingPct)
	}
	if want := map[string]float64{"a1": 60, "b2": 90}; !reflect.DeepEqual(s.FiveHourRemaining, want) {
		t.Errorf("five_hour_remaining = %v, want %v", s.FiveHourRemaining, want)
	}
	if want := map[string]int64{"a1": t0.Add(2 * time.Hour).Unix(), "b2": t0.Add(3 * time.Hour).Unix()}; !reflect.DeepEqual(s.FiveHourResetsAt, want) {
		t.Errorf("five_hour_resets_at = %v, want %v", s.FiveHourResetsAt, want)
	}
	b, _ := json.Marshal(s)
	if !strings.Contains(string(b), `"five_hour_remaining":{"a1":60,"b2":90}`) {
		t.Errorf("JSON = %s", b)
	}
	// An older sample without the maps still reads, and writes without them.
	var old protocol.PoolSample
	if err := json.Unmarshal([]byte(`{"t":1,"remaining_pct":1,"five_hour_remaining_pct":2,"effective_remaining_pct":1}`), &old); err != nil || old.FiveHourRemaining != nil {
		t.Errorf("old sample = %+v, %v", old, err)
	}
	if b, _ := json.Marshal(old); strings.Contains(string(b), `"five_hour_remaining"`) || strings.Contains(string(b), `"five_hour_resets_at"`) {
		t.Errorf("old sample writes the maps: %s", b)
	}
}

func TestPoolHistoryRecordsAccountChangesTheSumHides(t *testing.T) {
	h := loadPoolHistory("", t0)
	at := func(d time.Duration, a, b float64, reset int64) protocol.PoolSample {
		s := sampleAt(t0.Add(d), a+b)
		s.FiveHourRemaining = map[string]float64{"claude": a, "claude2": b}
		s.FiveHourResetsAt = map[string]int64{"claude": reset}
		return s
	}
	if !h.record(at(0, 50, 50, 1)) {
		t.Fatal("first sample rejected")
	}
	// Same pooled sum, different accounts: still a change.
	if !h.record(at(10*time.Minute, 40, 60, 1)) {
		t.Error("an account change with the same sum was dropped")
	}
	// Same numbers, a new window: a change too.
	if !h.record(at(20*time.Minute, 40, 60, 2)) {
		t.Error("a new reset time was dropped")
	}
	if h.record(at(30*time.Minute, 40, 60, 2)) {
		t.Error("an unchanged sample was recorded before the heartbeat")
	}
}

// ---------- history ----------

func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func sampleAt(at time.Time, rem float64) protocol.PoolSample {
	return protocol.PoolSample{T: at.Unix(), RemainingPct: rem, FiveHourRemainingPct: rem, EffectiveRemainingPct: rem}
}

func TestPoolHistoryPersistsAndReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "pool-history-claude.jsonl")
	h := loadPoolHistory(path, t0)
	for i, rem := range []float64{100, 90, 80} {
		if !h.record(sampleAt(t0.Add(time.Duration(i)*10*time.Minute), rem)) {
			t.Fatalf("sample %d not recorded", i)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}
	again := loadPoolHistory(path, t0.Add(time.Hour))
	got := again.since(time.Time{})
	if len(got) != 3 || got[0].RemainingPct != 100 || !reflect.DeepEqual(got[2], sampleAt(t0.Add(20*time.Minute), 80)) {
		t.Errorf("reloaded = %+v", got)
	}
}

func TestPoolHistoryTrimsOldAndSkipsBadLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.jsonl")
	old := func(days float64, rem float64) string {
		b, _ := json.Marshal(sampleAt(t0.Add(-time.Duration(days*24)*time.Hour), rem))
		return string(b)
	}
	writeLines(t, path, old(20, 1), old(15, 2), "not json", old(13, 3), old(12, 4), old(13.5, 99) /* out of order */, old(1, 5))
	h := loadPoolHistory(path, t0)
	got := h.since(time.Time{})
	var rems []float64
	for _, s := range got {
		rems = append(rems, s.RemainingPct)
	}
	if fmt.Sprint(rems) != "[3 4 5]" {
		t.Errorf("kept %v, want [3 4 5]", rems)
	}
	// Loading compacted the file: reading it again drops nothing more.
	data, _ := os.ReadFile(path)
	if n := strings.Count(string(data), "\n"); n != 3 {
		t.Errorf("file has %d lines after load, want 3:\n%s", n, data)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("compacted mode = %v", info.Mode().Perm())
	}
}

func TestPoolHistoryDownsamples(t *testing.T) {
	h := loadPoolHistory("", t0)
	steps := []struct {
		at   time.Duration
		rem  float64
		want bool
	}{
		{0, 100, true},
		{time.Minute, 99, false}, // changed, but under 5 min since the last sample
		{4*time.Minute + 59*time.Second, 98, false},
		{5 * time.Minute, 98, true},   // change, spacing satisfied: the dropped changes are not lost
		{20 * time.Minute, 98, false}, // no change, no heartbeat yet
		{64 * time.Minute, 98, false}, // 59 min since the last sample: no heartbeat yet
		{65 * time.Minute, 98, true},  // heartbeat: an hour since the last sample
		{66 * time.Minute, 97, false}, // spacing again
		{70 * time.Minute, 97, true},
	}
	for _, s := range steps {
		if got := h.record(sampleAt(t0.Add(s.at), s.rem)); got != s.want {
			t.Errorf("record at +%v (%v) = %v, want %v", s.at, s.rem, got, s.want)
		}
	}
	if n := len(h.since(time.Time{})); n != 4 {
		t.Errorf("kept %d samples, want 4", n)
	}
}

func TestPoolHistoryTrimsWhileRunningAndCompacts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.jsonl")
	h := loadPoolHistory(path, t0)
	// poolCompactAt+10 samples spread over more than the retention period.
	n := poolCompactAt + 10
	step := (poolKeep + 24*time.Hour) / time.Duration(n)
	var last time.Time
	for i := 0; i < n; i++ {
		last = t0.Add(time.Duration(i) * step)
		if !h.record(sampleAt(last, float64(i))) {
			t.Fatalf("sample %d rejected", i)
		}
	}
	kept := h.since(time.Time{})
	if len(kept) >= n || kept[0].T < last.Add(-poolKeep).Unix() {
		t.Errorf("kept %d of %d, oldest %d vs cutoff %d", len(kept), n, kept[0].T, last.Add(-poolKeep).Unix())
	}
	// The file stays bounded: compaction ran once the dead lines piled up.
	data, _ := os.ReadFile(path)
	if lines := strings.Count(string(data), "\n"); lines > len(kept)+poolCompactAt {
		t.Errorf("file has %d lines for %d samples", lines, len(kept))
	}
	if got := loadPoolHistory(path, last).since(time.Time{}); len(got) != len(kept) {
		t.Errorf("reload kept %d, want %d", len(got), len(kept))
	}
}

// ---------- /pool ----------

func TestShareSamplesRenamesLegacyKeysAndAverages(t *testing.T) {
	hist := []protocol.PoolSample{
		// Written before account ids: keyed by the old provider names.
		{T: 1, RemainingPct: 110, FiveHourRemainingPct: 150,
			FiveHourRemaining: map[string]float64{"claude": 60, "claude2": 90},
			FiveHourResetsAt:  map[string]int64{"claude": 100, "claude2": 200}},
		// Before the per-account maps: the current account count divides.
		{T: 2, RemainingPct: 60, FiveHourRemainingPct: 100},
	}
	got := shareSamples(hist, map[string]string{"claude": "id1", "claude2": "id2"}, 2)
	want := []protocol.Sample{
		{T: 1, FiveHourRemaining: 75, SevenDayRemaining: 55, Accounts: map[string]protocol.SampleAccount{
			"id1": {FiveHourRemaining: 60, FiveHourResetsAt: 100},
			"id2": {FiveHourRemaining: 90, FiveHourResetsAt: 200},
		}},
		{T: 2, FiveHourRemaining: 50, SevenDayRemaining: 30},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func getV2(t *testing.T, mux http.Handler, path string, header ...string) (*httptest.ResponseRecorder, protocol.Usage) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var u protocol.Usage
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &u); err != nil {
			t.Fatalf("bad JSON: %v\n%s", err, rec.Body)
		}
	}
	return rec, u
}

// Three hub accounts come back from one request, with stable ids, the pool,
// and Claude's cost; the legacy routes still find accounts 1..3 by name.
func TestUsageV2ServesEveryAccountInOneRequest(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no transcripts, no ~/.claude.json
	reset := time.Now().Add(30 * time.Hour).UTC().Format(time.RFC3339)
	f := &fakeHub{
		files: []hubAuthFile{
			{ID: "1", AuthIndex: "a", Provider: "claude", Email: "a@x.com"},
			{ID: "2", AuthIndex: "b", Provider: "claude", Email: "b@x.com"},
			{ID: "3", AuthIndex: "c", Provider: "claude", Email: "c@x.com"},
		},
		usage: map[string]string{"a": usageBody(40, 20, reset), "b": usageBody(10, 70, reset), "c": usageBody(100, 30, reset)},
	}
	m := newTestMonitor(t)
	m.hub = f.start(t)
	m.poll()
	mux := newMux("", m)

	rec, u := getV2(t, mux, "/v2/usage")
	if rec.Code != 200 || u.Schema != 2 || len(u.Providers) != 2 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	c := u.Providers[0]
	if c.ID != "claude" || len(c.Accounts) != 3 || c.Cost == nil || c.SourceError != "" {
		t.Fatalf("claude = %+v", c)
	}
	for i, email := range []string{"a@x.com", "b@x.com", "c@x.com"} {
		if a := c.Accounts[i]; a.ID != accountID(email) || a.Label != email || a.FiveHour == nil {
			t.Errorf("account %d = %+v", i, a)
		}
	}
	// 5h left 60, 90, 0; 7d left 80, 30, 70; now 60, 30, 0.
	if p := c.Pool; p == nil || p.Accounts != 3 || p.FiveHourRemaining != 50 || p.SevenDayRemaining != 60 || p.NowRemaining != 30 {
		t.Errorf("pool = %+v", c.Pool)
	}
	if c.History != nil {
		t.Error("history sent without ?history=")
	}
	if x := u.Providers[1]; x.ID != "codex" || x.Cost != nil || len(x.Accounts) != 1 || x.Accounts[0].ID != localID {
		t.Errorf("codex = %+v", x)
	}

	etag := rec.Header().Get("ETag")
	if rec2, _ := getV2(t, mux, "/v2/usage", "If-None-Match", etag); rec2.Code != http.StatusNotModified {
		t.Errorf("If-None-Match: %d", rec2.Code)
	}
	_, withHist := getV2(t, mux, "/v2/usage?history=12")
	if h := withHist.Providers[0].History; len(h) != 1 || h[0].FiveHourRemaining != 50 || len(h[0].Accounts) != 3 {
		t.Errorf("history = %+v", h)
	}
	for _, bad := range []string{"?history=x", "?history=-1", "?history=337"} {
		if rec, _ := getV2(t, mux, "/v2/usage"+bad); rec.Code != 400 {
			t.Errorf("%s: %d", bad, rec.Code)
		}
	}

	// Legacy names still reach accounts 2 and 3; 4 doesn't exist.
	for name, want := range map[string]string{"claude2": "b@x.com", "claude3": "c@x.com"} {
		s, _ := m.latestFor(name)
		if s.Provider != name || s.Account != want || s.CostAvailable {
			t.Errorf("%s = %+v", name, s)
		}
	}
	if s, _ := m.latestFor("claude4"); s.SourceError == "" {
		t.Error("claude4 has data")
	}

	// Every account's alerts in one feed, each naming its account.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/v2/events", nil))
	var page struct{ Events []event }
	json.Unmarshal(w.Body.Bytes(), &page)
	got := map[string]bool{}
	for _, e := range page.Events {
		got[e.Account+":"+e.Window] = true
	}
	if !got[accountID("c@x.com")+":five_hour"] || len(page.Events) != 2 { // c at 100%: 80 and 95
		t.Errorf("events = %+v", page.Events)
	}
}

func TestUsageV2WithoutHubAccounts(t *testing.T) {
	m := newTestMonitor(t)
	m.hub = (&fakeHub{}).start(t)
	m.pollHub()
	rec, u := getV2(t, newMux("", m), "/v2/usage")
	c := u.Providers[0]
	if rec.Code != 200 || c.SourceError == "" || c.Pool != nil || c.Cost != nil || c.Accounts == nil || len(c.Accounts) != 0 {
		t.Errorf("%d %+v", rec.Code, c)
	}
}

func TestUsageV2RequiresToken(t *testing.T) {
	mux := newMux("secret", newTestMonitor(t))
	for _, path := range []string{"/v2/usage", "/v2/events"} {
		if rec, _ := getV2(t, mux, path); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without token: %d", path, rec.Code)
		}
		if rec, _ := getV2(t, mux, path, "Authorization", "Bearer secret"); rec.Code != 200 {
			t.Errorf("%s with token: %d", path, rec.Code)
		}
	}
	if rec, _ := getV2(t, mux, "/pool", "Authorization", "Bearer secret"); rec.Code != http.StatusNotFound {
		t.Errorf("/pool still served: %d", rec.Code)
	}
}

// Upgrading keeps the alert state of the old provider names, so nothing
// re-fires or fakes a reset.
func TestLegacyAlertStateIsAdopted(t *testing.T) {
	m := newTestMonitor(t)
	reset := time.Now().Add(time.Hour).UTC().Truncate(time.Minute).Format(time.RFC3339)
	m.st.Fired = map[string]string{"five_hour:80": reset, "claude2:five_hour:80": reset, "codex:five_hour:80": reset}
	m.st.LastReset = map[string]string{"five_hour": reset, "claude2:five_hour": reset, "codex:five_hour": reset}
	s := snapshot{provider: "claude", id: "id2", fiveHour: &limitWindow{Utilization: 85, ResetsAt: reset}}
	m.mu.Lock()
	fired := m.evaluateLocked(s, time.Now(), "claude2:")
	m.mu.Unlock()
	if len(fired) != 0 {
		t.Errorf("re-fired: %+v", fired)
	}
	if _, ok := m.st.Fired["claude/id2:five_hour:80"]; !ok || m.st.Fired["claude2:five_hour:80"] != "" {
		t.Errorf("fired = %v", m.st.Fired)
	}
	if _, ok := m.st.Fired["five_hour:80"]; !ok {
		t.Error("account 1's state was taken by account 2")
	}
}
