// legacy keeps the schema-1 routes (/usage, /events, /share with
// ?provider=claude|claude2|codex) answering for clients that predate
// /v2/usage. Claude account N is "claudeN" there ("claude" for the first).
// New clients use /v2; nothing new goes here.
package bridge

import (
	"net/http"
	"strconv"
	"strings"
)

// legacyName is the schema-1 provider name of Claude account i.
func legacyName(i int) string {
	if i == 0 {
		return "claude"
	}
	return "claude" + strconv.Itoa(i+1)
}

// legacyIndex is the Claude account a schema-1 name stands for.
func legacyIndex(name string) (int, bool) {
	if name == "claude" {
		return 0, true
	}
	n, err := strconv.Atoi(strings.TrimPrefix(name, "claude"))
	if !strings.HasPrefix(name, "claude") || err != nil || n < 2 {
		return 0, false
	}
	return n - 1, true
}

// requestProvider reads ?provider= for the legacy routes; omitted is claude.
func requestProvider(w http.ResponseWriter, r *http.Request) (string, bool) {
	p := r.URL.Query().Get("provider")
	if p == "" {
		p = "claude"
	}
	if _, ok := legacyIndex(p); p != "codex" && !ok {
		http.Error(w, "unknown provider", http.StatusBadRequest)
		return "", false
	}
	return p, true
}

// latestFor is a legacy provider's snapshot, named as that client expects.
func (m *monitor) latestFor(provider string) (wireSnapshot, string) {
	if provider == "codex" {
		s := m.codexAccount()
		return s, etagOf(s)
	}
	i, _ := legacyIndex(provider)
	accts, provErr := m.claudeAccounts()
	var s wireSnapshot
	switch {
	case i < len(accts):
		s = accts[i]
	case provErr != "":
		s = wireOf(snapshot{sourceError: provErr})
	case m.hub == nil:
		s = wireOf(snapshot{sourceError: "Needs the CLIProxyAPI hub: start the server with -cliproxy-url."})
	default:
		s = wireOf(snapshot{sourceError: "No Claude account " + strconv.Itoa(i+1) + " is signed in to the hub."})
	}
	s.Provider, s.CostAvailable = provider, i == 0
	return s, etagOf(s)
}

// legacyEventName is the schema-1 provider an event belongs to, or "" when
// it is for an account those clients can't name.
func legacyEventName(e event, claude []wireSnapshot) string {
	switch {
	case e.Account == "" && e.Provider == "":
		return "claude"
	case e.Account == "" || e.Provider == "codex":
		return e.Provider
	}
	for i, a := range claude {
		if a.AccountID == e.Account {
			return legacyName(i)
		}
	}
	return ""
}
