package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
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
	h := http.Header{"X-Claude-Code-Session-Id": []string{"sid-move"}}
	upsertSessionOwned("claude-opus-5", "claude", "claude", h, body, "auth-a", "1")
	id := listSessions()[0].ID
	snap, _ := cloneSessionByID(id)
	upsertSessionOwned("claude-opus-5", "claude", "claude", h, body, "auth-b", "2")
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

func TestPublicStatusIsStaticAndReadOnly(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	upsertSessionOwned("claude-opus-5", "claude", "claude", nil, claudeBody("机密会话标题", "sys"), "auth-a", "1")
	id := listSessions()[0].ID
	call := func(req pluginapi.ManagementRequest) pluginapi.ManagementResponse {
		raw, _ := json.Marshal(req)
		resp, err := handleStatusRequest(raw)
		if err != nil {
			t.Fatal(err)
		}
		var env envelope
		_ = json.Unmarshal(resp, &env)
		var out pluginapi.ManagementResponse
		_ = json.Unmarshal(env.Result, &out)
		return out
	}
	resource := "/v0/resource/plugins/claude-cache-keepalive/status"
	plain := call(pluginapi.ManagementRequest{Method: http.MethodGet, Path: resource})
	if plain.StatusCode != http.StatusOK {
		t.Fatalf("resource page status %d", plain.StatusCode)
	}
	for _, leak := range []string{"机密会话标题", id} {
		if strings.Contains(string(plain.Body), leak) {
			t.Fatalf("public page leaks session data %q", leak)
		}
	}
	// Old-style GET writes, even with the old page header, change nothing.
	h := http.Header{"X-Cck-Action": []string{"1"}, "Sec-Fetch-Site": []string{"same-origin"}}
	evil := call(pluginapi.ManagementRequest{Method: http.MethodGet, Path: resource, Headers: h,
		Query: map[string][]string{"rename": {id}, "name": {"x"}, "forget": {id}}})
	if string(evil.Body) != string(plain.Body) {
		t.Fatal("query string must not change the public page")
	}
	if len(listSessions()) != 1 || listSessions()[0].CustomLabel {
		t.Fatal("public GET must not change anything")
	}
	if got := call(pluginapi.ManagementRequest{Method: http.MethodPost, Path: resource}); got.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST to resource must be refused, got %d", got.StatusCode)
	}
	// The actions route is POST only and rejects unknown keys.
	if got := call(pluginapi.ManagementRequest{Method: http.MethodGet, Path: managementActionsPath}); got.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET actions must be refused, got %d", got.StatusCode)
	}
	bad, _ := json.Marshal(map[string]any{"params": map[string]string{"evil": "1"}})
	if got := call(pluginapi.ManagementRequest{Method: http.MethodPost, Path: managementActionsPath, Body: bad}); got.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown key must be refused, got %d", got.StatusCode)
	}
	// Authenticated view carries the data; authenticated action applies.
	view := call(pluginapi.ManagementRequest{Method: http.MethodGet, Path: managementViewPath})
	if view.StatusCode != http.StatusOK || !strings.Contains(string(view.Body), "机密会话标题") {
		t.Fatal("management view should render sessions")
	}
	if got := call(actionRequest(url.Values{"rename": {id}, "name": {"x"}})); got.StatusCode != http.StatusOK || !listSessions()[0].CustomLabel {
		t.Fatalf("management action should apply, got %d", got.StatusCode)
	}
}

func TestManagementRegistersAuthenticatedRoutes(t *testing.T) {
	raw, err := handleMethod(pluginabi.MethodManagementRegister, nil)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(raw, &env)
	var reg struct {
		Routes    []map[string]string `json:"routes"`
		Resources []map[string]string `json:"resources"`
	}
	_ = json.Unmarshal(env.Result, &reg)
	if len(reg.Routes) != 2 || reg.Routes[0]["Path"] != managementViewPath || reg.Routes[1]["Path"] != managementActionsPath {
		t.Fatalf("routes %+v", reg.Routes)
	}
	for _, r := range reg.Routes {
		if r["Menu"] != "" {
			t.Fatal("management routes must not declare Menu (that would expose them as resources)")
		}
	}
	if len(reg.Resources) != 1 || reg.Resources[0]["Path"] != "/status" {
		t.Fatalf("resources %+v", reg.Resources)
	}
}

func TestPageScriptNeverReplaysWrites(t *testing.T) {
	html := renderStatusHTML()
	if strings.Contains(html, "location.assign") {
		t.Fatal("a failed write must not be replayed by navigation")
	}
	if !strings.Contains(html, "opt.method='POST'") || !strings.Contains(html, "/v0/management/plugins/claude-cache-keepalive") {
		t.Fatal("page writes must POST to the authenticated management route")
	}
	if !strings.Contains(html, "localStorage.getItem('cli-proxy-auth')") || !strings.Contains(html, "enc::v2::") {
		t.Fatal("page should reuse the key the CPA panel remembers")
	}
	if !strings.Contains(html, "if(!mkey){ askKey('')") {
		t.Fatal("page must not call the management API without a key")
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
