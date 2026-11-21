package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func quotaHeaders(util5h string, status string) http.Header {
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-5h-Utilization", util5h)
	if status != "" {
		h.Set("Anthropic-Ratelimit-Unified-5h-Status", status)
	}
	return h
}

func usageFor(authID, authIndex, util5h string) pluginapi.UsageRecord {
	return pluginapi.UsageRecord{
		Provider:        "claude",
		Model:           "claude-sonnet-5",
		AuthID:          authID,
		AuthIndex:       authIndex,
		RequestedAt:     time.Now(),
		ResponseHeaders: quotaHeaders(util5h, "allowed"),
		Detail:          pluginapi.UsageDetail{InputTokens: 1000, OutputTokens: 10},
	}
}

func TestAccountAOverStop_DoesNotBlockAccountB(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(usageFor("auth-a", "1", "0.97"))
	recordUsage(usageFor("auth-b", "2", "0.20"))

	now := time.Now()
	a := accountBudget("auth-a", now)
	b := accountBudget("auth-b", now)
	if !a.ChatOverLimit || !a.ChatBlocked {
		t.Fatalf("account A should be over the stop line: %+v", a)
	}
	if b.ChatOverLimit || b.ChatBlocked {
		t.Fatalf("account B must not inherit A's state: %+v", b)
	}
	if a.UsedPercent < 96 || b.UsedPercent > 21 {
		t.Fatalf("per-account utilization mixed: a=%v b=%v", a.UsedPercent, b.UsedPercent)
	}
	body := claudeBody("hello", "sys")
	if !shouldBlockChatForAccount(now, "auth-a", "claude-sonnet-5", nil, body) {
		t.Fatal("A should be blocked")
	}
	if shouldBlockChatForAccount(now, "auth-b", "claude-sonnet-5", nil, body) {
		t.Fatal("B must not be blocked")
	}
}

func TestAccountLimitHitStaysOnThatAccount(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	rec := usageFor("auth-a", "1", "1.0")
	rec.ResponseHeaders = quotaHeaders("1.0", "rejected")
	recordUsage(rec)
	recordUsage(usageFor("auth-b", "2", "0.10"))
	now := time.Now()
	if !accountBudget("auth-a", now).KeepalivePaused {
		t.Fatal("A keepalive should pause")
	}
	if accountBudget("auth-b", now).KeepalivePaused {
		t.Fatal("B keepalive must keep running")
	}
	if accountStatus("auth-a", now) != accountStatusExhausted {
		t.Fatalf("A status=%q", accountStatus("auth-a", now))
	}
	if accountStatus("auth-b", now) != accountStatusOK {
		t.Fatalf("B status=%q", accountStatus("auth-b", now))
	}
}

func TestAccountKeyFallsBackToAuthIndex(t *testing.T) {
	if got := accountKey(" a ", "3"); got != "a" {
		t.Fatalf("key=%q", got)
	}
	if got := accountKey("", "3"); got != "idx:3" {
		t.Fatalf("key=%q", got)
	}
	if got := accountKey("", ""); got != unownedAccountKey {
		t.Fatalf("key=%q", got)
	}
}

func TestPerAccountStopPercentOverridesDefault(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	setAccountSettings("auth-a", accountSettingsPatch{StopPercent: intPtr(80)})
	recordUsage(usageFor("auth-a", "1", "0.85"))
	recordUsage(usageFor("auth-b", "2", "0.85"))
	now := time.Now()
	if !accountBudget("auth-a", now).ChatOverLimit {
		t.Fatal("A stops at 80")
	}
	if accountBudget("auth-b", now).ChatOverLimit {
		t.Fatal("B uses default 95")
	}
}

func TestGuardModeOffNeverBlocks(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	setAccountSettings("auth-a", accountSettingsPatch{GuardMode: strPtr(guardModeOff)})
	recordUsage(usageFor("auth-a", "1", "0.97"))
	if shouldBlockChatForAccount(time.Now(), "auth-a", "claude-sonnet-5", nil, claudeBody("hi", "sys")) {
		t.Fatal("guard off must not block")
	}
}

func TestSettingsV1MigratesToDefaults(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	dir := t.TempDir()
	path := filepath.Join(dir, "s.json")
	if err := os.WriteFile(path, []byte(`{"stop_percent": 88, "guard_chat": false}`), 0o644); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	settingsPath = path
	persistSettings = true
	mu.Unlock()
	applyConfig(nil)

	d := resolvedAccountSettingsFor("anything")
	if d.StopPercent != 88 || d.GuardMode != guardModeOff || !d.AutoKeepalive {
		t.Fatalf("migrated defaults=%+v", d)
	}
	bak, err := os.ReadFile(path + ".v1.bak")
	if err != nil || !strings.Contains(string(bak), `"stop_percent": 88`) {
		t.Fatalf("v1 backup missing: %v %s", err, bak)
	}
	raw, _ := os.ReadFile(path)
	var v2 persistedSettingsV2
	if err := json.Unmarshal(raw, &v2); err != nil || v2.Version != 2 {
		t.Fatalf("not v2: %v %s", err, raw)
	}
	if v2.Defaults.GuardMode != guardModeOff || v2.Defaults.AutoKeepalive == nil || !*v2.Defaults.AutoKeepalive {
		t.Fatalf("v2 defaults=%s", raw)
	}
}

func TestSettingsFreshInstallAutoKeepaliveOff(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	applyConfig(nil)
	d := resolvedAccountSettingsFor("x")
	if d.AutoKeepalive || d.GuardMode != guardModeBlock || d.StopPercent != 95 {
		t.Fatalf("fresh defaults=%+v", d)
	}
}

func TestSettingsV2AccountOverridesPersist(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	path := filepath.Join(t.TempDir(), "s.json")
	mu.Lock()
	settingsPath = path
	persistSettings = true
	mu.Unlock()
	setAccountSettings("auth-a", accountSettingsPatch{GuardMode: strPtr(guardModeMigrate), AutoKeepalive: boolPtr(true), StopPercent: intPtr(70)})
	resetSettingsStateForTest()
	applyConfig(nil)
	got := resolvedAccountSettingsFor("auth-a")
	if got.GuardMode != guardModeMigrate || !got.AutoKeepalive || got.StopPercent != 70 {
		t.Fatalf("reloaded=%+v", got)
	}
	if other := resolvedAccountSettingsFor("auth-b"); other.GuardMode != guardModeBlock || other.AutoKeepalive {
		t.Fatalf("other=%+v", other)
	}
}

func ownedSession(t *testing.T, authID, text string) string {
	t.Helper()
	upsertSession("claude-sonnet-5", "claude", "claude", nil, claudeBody(text, "sys"))
	mu.Lock()
	defer mu.Unlock()
	for id, item := range sessions {
		if item.AuthID == "" && item.Label != "" && strings.Contains(item.Label, text) {
			item.AuthID = authID
			return id
		}
	}
	t.Fatalf("session %q not found", text)
	return ""
}

func TestBulkToggleRewritesSessionEnabled_AutoGateSeparate(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	hostCaps = hostCapabilities{ModelExecute: true, RoutingPolicy: true}
	a1 := ownedSession(t, "auth-a", "alpha one")
	a2 := ownedSession(t, "auth-a", "alpha two")
	b1 := ownedSession(t, "auth-b", "beta one")

	if n := setAccountSessionsEnabled("auth-a", true); n != 2 {
		t.Fatalf("toggled=%d", n)
	}
	mu.Lock()
	if !sessions[a1].Enabled || !sessions[a2].Enabled || sessions[b1].Enabled {
		mu.Unlock()
		t.Fatal("bulk on must only touch account A sessions")
	}
	mu.Unlock()
	if setting := resolvedAccountSettingsFor("auth-a"); setting.AutoKeepalive {
		t.Fatal("bulk toggle must not flip the account auto gate")
	}
	now := time.Now()
	gate := effectiveKeepalive(a1, now)
	if gate.Auto || !gate.Manual {
		t.Fatalf("auto off, manual on expected: %+v", gate)
	}
	setAccountSettings("auth-a", accountSettingsPatch{AutoKeepalive: boolPtr(true)})
	if gate := effectiveKeepalive(a1, now); !gate.Auto || !gate.Manual {
		t.Fatalf("auto on expected: %+v", gate)
	}
	setAccountSessionsEnabled("auth-a", false)
	if gate := effectiveKeepalive(a2, now); gate.Auto || gate.Manual {
		t.Fatalf("disabled session gate=%+v", gate)
	}
}

func TestManualPingRequiresEnabled_RespectsExhausted(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	hostCaps = hostCapabilities{ModelExecute: true, RoutingPolicy: true}
	id := ownedSession(t, "auth-a", "manual one")
	now := time.Now()
	if gate := effectiveKeepalive(id, now); gate.Manual {
		t.Fatal("unchecked session cannot be pinged manually")
	}
	setSessionEnabled(id, true)
	if gate := effectiveKeepalive(id, now); !gate.Manual {
		t.Fatalf("checked session should allow manual: %+v", gate)
	}
	// At the stop line keepalive is still allowed.
	recordUsage(usageFor("auth-a", "1", "0.96"))
	if gate := effectiveKeepalive(id, time.Now()); !gate.Manual {
		t.Fatalf("at-line should still allow keepalive: %+v", gate)
	}
	rec := usageFor("auth-a", "1", "1.0")
	rec.ResponseHeaders = quotaHeaders("1.0", "rejected")
	recordUsage(rec)
	gate := effectiveKeepalive(id, time.Now())
	if gate.Manual || gate.Auto || gate.Reason == "" {
		t.Fatalf("exhausted must block keepalive with a reason: %+v", gate)
	}
}

func TestNoModelExecute_DisablesKeepalive(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	hostCaps = hostCapabilities{}
	id := ownedSession(t, "auth-a", "no exec")
	setSessionEnabled(id, true)
	setAccountSettings("auth-a", accountSettingsPatch{AutoKeepalive: boolPtr(true)})
	gate := effectiveKeepalive(id, time.Now())
	if gate.Auto || gate.Manual || gate.Reason == "" {
		t.Fatalf("no model execute must disable keepalive: %+v", gate)
	}
}

func TestQuotaSnapshotReconcileOnStartup(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	reset := time.Now().Add(90 * time.Minute).UTC().Truncate(time.Second)
	authJSON := []byte(`{"access_token":"SECRET-DO-NOT-KEEP","email":"a@example.com","setup_token_quota":{"captured_at":"` +
		time.Now().Add(-5*time.Minute).UTC().Format(time.RFC3339) + `","windows":{"five_hour":{"utilization":97.5,"resets_at":"` +
		reset.Format(time.RFC3339) + `"},"seven_day":{"utilization":40,"resets_at":null}}}}`)
	snap, ok := parseQuotaSnapshot(authJSON)
	if !ok {
		t.Fatal("snapshot should parse")
	}
	applyQuotaSnapshot("auth-a", "1", "a@example.com", snap, time.Now())
	b := accountBudget("auth-a", time.Now())
	if !b.UsedKnown || b.UsedPercent < 97 || !b.ChatOverLimit {
		t.Fatalf("reconciled budget=%+v", b)
	}
	if !b.ResetAt.Equal(reset) {
		t.Fatalf("reset=%v want %v", b.ResetAt, reset)
	}
	if !b.Used7dKnown || b.Used7dPercent != 40 {
		t.Fatalf("7d=%+v", b)
	}
	mu.Lock()
	l := ledgers["auth-a"]
	mu.Unlock()
	raw, _ := json.Marshal(l)
	if strings.Contains(string(raw), "SECRET") {
		t.Fatal("ledger must never keep auth JSON")
	}
	// An expired snapshot window must not mark the account as over the line.
	old := []byte(`{"setup_token_quota":{"captured_at":"2026-01-01T00:00:00Z","windows":{"five_hour":{"utilization":99,"resets_at":"2026-01-01T01:00:00Z"}}}}`)
	snap, ok = parseQuotaSnapshot(old)
	if !ok {
		t.Fatal("old snapshot still parses")
	}
	applyQuotaSnapshot("auth-b", "2", "", snap, time.Now())
	if accountBudget("auth-b", time.Now()).ChatOverLimit {
		t.Fatal("expired snapshot must fail open")
	}
	// A live header sample newer than the snapshot wins.
	recordUsage(usageFor("auth-a", "1", "0.10"))
	if accountBudget("auth-a", time.Now()).ChatOverLimit {
		t.Fatal("live header should override snapshot")
	}
}

func TestQuotaSnapshotMissingFailsOpen(t *testing.T) {
	if _, ok := parseQuotaSnapshot([]byte(`{"access_token":"x"}`)); ok {
		t.Fatal("no quota key means unknown")
	}
	if _, ok := parseQuotaSnapshot([]byte(`not json`)); ok {
		t.Fatal("bad json means unknown")
	}
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	if accountBudget("never-seen", time.Now()).ChatOverLimit {
		t.Fatal("unknown account fails open")
	}
}

func intPtr(v int) *int       { return &v }
func strPtr(v string) *string { return &v }
func boolPtr(v bool) *bool    { return &v }
