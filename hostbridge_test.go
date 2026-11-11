package main

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeHost struct {
	mu          sync.Mutex
	noRouting   bool
	noExec      bool
	affinityOff bool
	authJSON    map[string]string
	policyCalls []routingPolicyRequest
	files       []hostAuthFile
	execCalls   []hostModelExecRequest
	execErr     error
	execStatus  int
	execBody    string
}

func (f *fakeHost) call(method string, payload any) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch method {
	case methodHostModelExecute:
		if f.noExec {
			return nil, errors.New("plugin_error: unsupported host callback " + method)
		}
		req, ok := payload.(hostModelExecRequest)
		if !ok {
			return nil, errors.New("decode host model execution request: bad")
		}
		f.execCalls = append(f.execCalls, req)
		if f.execErr != nil {
			return nil, f.execErr
		}
		status := f.execStatus
		if status == 0 {
			status = 200
		}
		body := f.execBody
		if body == "" {
			body = `{"type":"message"}`
		}
		return json.Marshal(map[string]any{"status_code": status, "body": []byte(body)})
	case methodHostAuthList:
		return json.Marshal(map[string]any{"files": f.files})
	case methodHostAuthGet:
		idx := payload.(map[string]string)["auth_index"]
		return json.Marshal(map[string]any{"auth_index": idx, "json": json.RawMessage(f.authJSON[idx])})
	case methodHostRoutingSetSessionPolicy:
		if f.noRouting {
			return nil, errors.New("plugin_error: unsupported host callback " + method)
		}
		req := payload.(routingPolicyRequest)
		f.policyCalls = append(f.policyCalls, req)
		return json.Marshal(routingPolicyResponse{Supported: !f.affinityOff, Active: !req.Clear})
	case "host.log":
		return json.RawMessage(`{}`), nil
	}
	return nil, errors.New("unsupported host callback " + method)
}

func installFakeHost(t *testing.T, f *fakeHost) {
	t.Helper()
	mu.Lock()
	hostCall = f.call
	mu.Unlock()
}

func snapshotJSON(util float64, reset time.Time) string {
	return `{"refresh_token":"SECRET","setup_token_quota":{"captured_at":"` + time.Now().Add(-time.Minute).UTC().Format(time.RFC3339) +
		`","windows":{"five_hour":{"utilization":` + strings.TrimRight(strings.TrimRight(jsonFloat(util), "0"), ".") + `,"resets_at":"` + reset.UTC().Format(time.RFC3339) + `"}}}}`
}

func jsonFloat(v float64) string { b, _ := json.Marshal(v); return string(b) }

func TestRefreshHostStateSeedsAccountsAndProbes(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	reset := time.Now().Add(time.Hour)
	f := &fakeHost{
		files: []hostAuthFile{
			{ID: "auth-a", AuthIndex: "1", Provider: "claude", Email: "a@x"},
			{ID: "auth-b", AuthIndex: "2", Provider: "claude", Label: "B"},
			{ID: "gem", AuthIndex: "3", Provider: "gemini"},
		},
		authJSON: map[string]string{"1": snapshotJSON(97, reset), "2": `{"access_token":"x"}`},
	}
	installFakeHost(t, f)
	caps, seeded := refreshHostState(time.Now())
	if !caps.ModelExecute || !caps.RoutingPolicy || seeded != 1 {
		t.Fatalf("caps=%+v seeded=%d", caps, seeded)
	}
	if !accountBudget("auth-a", time.Now()).ChatOverLimit {
		t.Fatal("A seeded over the line")
	}
	if accountBudget("auth-b", time.Now()).UsedKnown {
		t.Fatal("B has no snapshot, stays unknown")
	}
	mu.Lock()
	_, gem := ledgers["gem"]
	label := ledgers["auth-b"].Label
	mu.Unlock()
	if gem || label != "B" {
		t.Fatalf("gemini ledger=%v label=%q", gem, label)
	}
}

func TestLateEnabledCredentialGetsLabel(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{files: []hostAuthFile{
		{ID: "auth-a", AuthIndex: "1", Provider: "claude", Email: "a@x"},
		{ID: "auth-b", AuthIndex: "2", Provider: "claude", Email: "b@x", Disabled: true},
		{ID: "auth-c", AuthIndex: "3", Provider: "claude", Email: "c@x", Disabled: true},
	}}
	installFakeHost(t, f)
	refreshHostState(time.Now())
	// auth-b is enabled later and starts serving; the startup scan skipped it.
	f.mu.Lock()
	f.files[1].Disabled = false
	f.mu.Unlock()
	recordUsage(usageFor("auth-b", "2", "0.10"))
	mu.Lock()
	before := ledgers["auth-b"].displayLabel()
	mu.Unlock()
	if before != "#2" {
		t.Fatalf("precondition: label=%q", before)
	}
	now := time.Now()
	refreshMissingLabels(now)
	mu.Lock()
	got := ledgers["auth-b"].displayLabel()
	_, ghost := ledgers["auth-c"]
	mu.Unlock()
	if got != "b@x" {
		t.Fatalf("late-enabled label=%q", got)
	}
	if ghost {
		t.Fatal("a disabled credential with no traffic must not get a card")
	}
	// Rate limited: a second missing label within the window waits.
	recordUsage(usageFor("auth-c", "3", "0.10"))
	refreshMissingLabels(now.Add(5 * time.Second))
	mu.Lock()
	early := ledgers["auth-c"].Label
	mu.Unlock()
	if early != "" {
		t.Fatalf("refresh must be rate limited, label=%q", early)
	}
	refreshMissingLabels(now.Add(labelRefreshEvery + time.Second))
	mu.Lock()
	late := ledgers["auth-c"].Label
	mu.Unlock()
	if late != "c@x" {
		t.Fatalf("disabled credential that served traffic label=%q", late)
	}
}

func TestRefreshHostStateOldHostDisablesFeatures(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{noRouting: true, noExec: true, files: []hostAuthFile{{ID: "auth-a", AuthIndex: "1", Provider: "claude"}}}
	installFakeHost(t, f)
	caps, _ := refreshHostState(time.Now())
	if caps.ModelExecute || caps.RoutingPolicy {
		t.Fatalf("old host caps=%+v", caps)
	}
	recordUsage(usageFor("auth-a", "1", "0.97"))
	if n := syncRoutingPolicies(time.Now()); n != 0 {
		t.Fatalf("must not push without routing support, pushed=%d", n)
	}
}

func TestSyncRoutingPoliciesPerMode(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{files: []hostAuthFile{{ID: "auth-a", AuthIndex: "1", Provider: "claude"}}}
	installFakeHost(t, f)
	refreshHostState(time.Now())
	f.mu.Lock()
	f.policyCalls = nil
	f.mu.Unlock()

	recordUsage(usageFor("auth-a", "1", "0.97")) // block mode, at line
	recordUsage(usageFor("auth-b", "2", "0.20")) // fine
	recordUsage(usageFor("auth-c", "3", "0.97"))
	setAccountSettings("auth-c", accountSettingsPatch{GuardMode: strPtr(guardModeMigrate)})
	recordUsage(usageFor("auth-d", "4", "0.97"))
	setAccountSettings("auth-d", accountSettingsPatch{GuardMode: strPtr(guardModeOff)})

	if n := syncRoutingPolicies(time.Now()); n != 2 {
		t.Fatalf("pushed=%d", n)
	}
	got := map[string]routingPolicyRequest{}
	f.mu.Lock()
	for _, c := range f.policyCalls {
		got[c.AuthID] = c
	}
	f.mu.Unlock()
	if a := got["auth-a"]; !a.ExcludeNew || a.ForceRebind || a.Until == nil {
		t.Fatalf("block → exclude only: %+v", a)
	}
	if c := got["auth-c"]; !c.ExcludeNew || !c.ForceRebind {
		t.Fatalf("migrate → exclude+rebind: %+v", c)
	}
	if _, ok := got["auth-b"]; ok {
		t.Fatal("healthy account needs no policy")
	}
	if _, ok := got["auth-d"]; ok {
		t.Fatal("guard off never steers")
	}
	if n := syncRoutingPolicies(time.Now()); n != 0 {
		t.Fatalf("unchanged policies must not be re-pushed, pushed=%d", n)
	}
	// A drops back below the line → clear.
	recordUsage(usageFor("auth-a", "1", "0.30"))
	if n := syncRoutingPolicies(time.Now()); n != 1 {
		t.Fatalf("clear push=%d", n)
	}
	f.mu.Lock()
	last := f.policyCalls[len(f.policyCalls)-1]
	f.mu.Unlock()
	if last.AuthID != "auth-a" || !last.Clear {
		t.Fatalf("expected clear for A: %+v", last)
	}
}

func TestSyncRoutingPoliciesExhaustedForcesRebind(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{files: []hostAuthFile{{ID: "auth-a", AuthIndex: "1", Provider: "claude"}}}
	installFakeHost(t, f)
	refreshHostState(time.Now())
	rec := usageFor("auth-a", "1", "1.0")
	rec.ResponseHeaders = quotaHeaders("1.0", "rejected")
	recordUsage(rec)
	syncRoutingPolicies(time.Now())
	f.mu.Lock()
	last := f.policyCalls[len(f.policyCalls)-1]
	f.mu.Unlock()
	if !last.ExcludeNew || !last.ForceRebind {
		t.Fatalf("exhausted in block mode still moves sessions: %+v", last)
	}
}

func TestAffinityOffTurnsRoutingOff(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{affinityOff: true, files: []hostAuthFile{{ID: "auth-a", AuthIndex: "1", Provider: "claude"}}}
	installFakeHost(t, f)
	if caps, _ := refreshHostState(time.Now()); caps.RoutingPolicy {
		t.Fatal("supported=false must turn routing off")
	}
}
