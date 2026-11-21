package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Tests for the fixes from code-review1 (2026-11-09).

func TestKeepaliveOnOneAccountDoesNotClaimAnotherAccountsUsage(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	upsertSessionOwned("claude-sonnet-5", "claude", "claude", nil, claudeBody("A 的会话", "sys"), "auth-a", "1")
	slot := keepaliveSlot(accountKey("auth-a", "1"), "claude-sonnet-5")
	mu.Lock()
	keepaliveInFlight[slot] = 1
	mu.Unlock()
	rec := usageFor("auth-b", "2", "0.30")
	rec.Detail = pluginapi.UsageDetail{InputTokens: 500000, CacheCreationTokens: 400000, OutputTokens: 10}
	recordUsage(rec)
	mu.Lock()
	defer mu.Unlock()
	for _, item := range sessions {
		if item.PingMisses != 0 || item.LastPingCacheWrite != 0 {
			t.Fatalf("B's chat leaked into A's ping result: %+v", item)
		}
	}
	lb := ledgers[accountKey("auth-b", "2")]
	if lb == nil || len(lb.usageEvents) == 0 || lb.usageEvents[len(lb.usageEvents)-1].Keepalive {
		t.Fatal("B's chat must be recorded as chat, not keepalive")
	}
}

func TestPingSkipsWhenOwnerChangedAfterSnapshot(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{}
	installFakeHost(t, f)
	body := claudeBody("换号了", "sys")
	upsertSessionOwned("claude-opus-5", "claude", "claude", nil, body, "auth-a", "1")
	id := listSessions()[0].ID
	snap, _ := cloneSessionByID(id)
	upsertSessionOwned("claude-opus-5", "claude", "claude", nil, body, "auth-b", "2")
	if err := pingSession(snap, 1); err == nil || !strings.Contains(err.Error(), "换到别的账号") {
		t.Fatalf("stale snapshot must not ping the old account: %v", err)
	}
	if len(f.execCalls) != 0 {
		t.Fatalf("no host call expected, got %d", len(f.execCalls))
	}
}

func TestPingRefusesSecondConcurrentPing(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{}
	installFakeHost(t, f)
	upsertSessionOwned("claude-opus-5", "claude", "claude", nil, claudeBody("并发", "sys"), "auth-a", "1")
	id := listSessions()[0].ID
	snap, _ := cloneSessionByID(id)
	mu.Lock()
	pingInFlight[id] = true
	mu.Unlock()
	if err := pingSession(snap, 1); err == nil || !strings.Contains(err.Error(), "正在保活") {
		t.Fatalf("want in-flight refusal, got %v", err)
	}
}

func TestBlockModeIsOffWithoutRoutingSupport(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(usageFor("auth-a", "1", "0.97"))
	out := interceptResult(t, mustAfter(t, "auth-a", "1", claudeBody("没有分流", "sys")))
	if out.Terminate {
		t.Fatal("without CPA session routing the plugin must not 429 after selection")
	}
	withRouting()
	out = interceptResult(t, mustAfter(t, "auth-a", "1", claudeBody("有分流", "sys")))
	if !out.Terminate || out.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("with routing, block mode at the line should 429: %+v", out)
	}
}

func TestExhaustedBlockAccountGoesUpstream(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	withRouting()
	recordUsage(usageFor("auth-a", "1", "1.0"))
	out := interceptResult(t, mustAfter(t, "auth-a", "1", claudeBody("用尽", "sys")))
	if out.Terminate {
		t.Fatal("an exhausted account must get upstream's own error, not a plugin 429")
	}
}

func TestSnapshotWithoutResetExpiresWithItsWindow(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	now := time.Now()
	captured := now.Add(-4*time.Hour - 50*time.Minute)
	applyQuotaSnapshot("auth-a", "1", "A", quotaSnapshot{CapturedAt: captured, FiveHour: &quotaWindow{Utilization: 97}}, now)
	key := accountKey("auth-a", "1")
	if snap := accountBudget(key, now); !snap.UsedKnown {
		t.Fatal("fresh snapshot should be used")
	}
	later := captured.Add(5*time.Hour + time.Minute)
	if snap := accountBudget(key, later); snap.UsedKnown || snap.ChatOverLimit {
		t.Fatalf("snapshot without reset must expire after its window: %+v", snap)
	}
}

func TestStatusWritesNeedPageHeader(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	upsertSessionOwned("claude-opus-5", "claude", "claude", nil, claudeBody("改名", "sys"), "auth-a", "1")
	id := listSessions()[0].ID
	call := func(h http.Header) int {
		raw, _ := json.Marshal(pluginapi.ManagementRequest{Headers: h, Path: "/status", Query: map[string][]string{"rename": {id}, "name": {"x"}}})
		resp, err := handleStatusRequest(raw)
		if err != nil {
			t.Fatal(err)
		}
		var env envelope
		_ = json.Unmarshal(resp, &env)
		var out struct{ StatusCode int }
		_ = json.Unmarshal(env.Result, &out)
		return out.StatusCode
	}
	if got := call(nil); got != http.StatusForbidden {
		t.Fatalf("plain link must be refused, got %d", got)
	}
	cross := pageActionHeaders()
	cross.Set("Sec-Fetch-Site", "cross-site")
	if got := call(cross); got != http.StatusForbidden {
		t.Fatalf("cross-site must be refused, got %d", got)
	}
	if listSessions()[0].CustomLabel {
		t.Fatal("refused write must not change anything")
	}
	same := pageActionHeaders()
	same.Set("Sec-Fetch-Site", "same-origin")
	if got := call(same); got != http.StatusSeeOther {
		t.Fatalf("page write should pass, got %d", got)
	}
	raw, _ := json.Marshal(pluginapi.ManagementRequest{Path: "/status"})
	resp, _ := handleStatusRequest(raw)
	if !strings.Contains(string(resp), `"StatusCode":200`) {
		t.Fatal("plain GET of the page must still work")
	}
}

func TestPageScriptNeverReplaysWrites(t *testing.T) {
	html := renderStatusHTML()
	if strings.Contains(html, "location.assign") {
		t.Fatal("a failed write must not be replayed by navigation")
	}
	if !strings.Contains(html, "'X-CCK-Action':'1'") {
		t.Fatal("page writes must carry the action header")
	}
}

func TestSettingsSavesAreAtomicAndOrdered(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	dir := t.TempDir()
	path := filepath.Join(dir, "s.json")
	mu.Lock()
	settingsPath = path
	persistSettings = true
	mu.Unlock()
	var wg sync.WaitGroup
	for i := 60; i < 80; i++ {
		wg.Add(1)
		go func(v int) { defer wg.Done(); setStopPercent(v) }(i)
	}
	wg.Wait()
	setStopPercent(88)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var st persistedSettingsV2
	if err := json.Unmarshal(raw, &st); err != nil || st.Defaults.StopPercent != 88 {
		t.Fatalf("last save must win: %v %+v", err, st.Defaults)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*"))
	if len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestSchemaNegotiation(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(func() { applyHostSchema([]byte(`{"schema_version":9}`)); resetSessionsForTest() })
	cases := []struct {
		host, want uint32
		stream     bool
	}{{0, 4, false}, {3, 3, false}, {4, 4, false}, {5, 5, true}, {9, 5, true}}
	for _, c := range cases {
		applyHostSchema([]byte(`{"schema_version":` + itoa(int(c.host)) + `}`))
		reg := pluginRegistration()
		if reg.SchemaVersion != c.want || reg.Capabilities.StreamChunkInterceptor != c.stream {
			t.Fatalf("host %d: got schema %d stream %v", c.host, reg.SchemaVersion, reg.Capabilities.StreamChunkInterceptor)
		}
	}
}

func TestPolicySyncIsSerialized(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{}
	installFakeHost(t, f)
	withRouting()
	recordUsage(usageFor("auth-a", "1", "0.97"))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); syncRoutingPolicies(time.Now()) }()
	}
	wg.Wait()
	f.mu.Lock()
	n := len(f.policyCalls)
	f.mu.Unlock()
	if n != 1 {
		t.Fatalf("one change should be pushed once, got %d pushes", n)
	}
}

func itoa(v int) string { b, _ := json.Marshal(v); return string(b) }
