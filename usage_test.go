package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestWeightedUnitsPrefersCacheRead(t *testing.T) {
	d := pluginapi.UsageDetail{
		InputTokens:         5000, // raw input_tokens: already excludes cache
		CacheReadTokens:     90000,
		CacheCreationTokens: 5000,
		OutputTokens:        1,
	}
	got := weightedUnits("claude-sonnet-5", d)
	// uncached 5000 + write 10000 + read 9000 + out 5
	if got != 24005 {
		t.Fatalf("units=%d", got)
	}
	opus := weightedUnits("claude-opus-5", d)
	if opus != 24005*5 {
		t.Fatalf("opus units=%d", opus)
	}
}

func TestCacheVerdict(t *testing.T) {
	if got := cacheVerdict(0, 0); got != "—" {
		t.Fatalf("empty=%q", got)
	}
	if got := cacheVerdict(298409, 799); !strings.Contains(got, "命中") || !strings.Contains(got, "298.4K") {
		t.Fatalf("hit=%q", got)
	}
	if got := cacheVerdict(0, 302619); !strings.Contains(got, "未命中") {
		t.Fatalf("miss=%q", got)
	}
}

// pingWithReply runs one keepalive for a fresh owned session whose
// host.model.execute reply carries the given usage block.
func pingWithReply(t *testing.T, f *fakeHost, prompt, usage string) string {
	t.Helper()
	upsertSessionOwned("claude-opus-5", "claude", "claude", nil, claudeBody(prompt, "sys"), "auth-a", "1")
	var id string
	mu.Lock()
	for k, item := range sessions {
		if item.AuthID == "auth-a" {
			id = k
		}
	}
	mu.Unlock()
	return pingAgain(t, f, id, usage)
}

func pingAgain(t *testing.T, f *fakeHost, id, usage string) string {
	t.Helper()
	f.mu.Lock()
	f.execBody = `{"type":"message","usage":` + usage + `}`
	f.mu.Unlock()
	snap, ok := cloneSessionByID(id)
	if !ok {
		t.Fatal("session missing")
	}
	if err := pingSession(snap, 1); err != nil {
		t.Fatalf("ping: %v", err)
	}
	return id
}

func TestKeepaliveCacheShowsOnStatus(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{}
	installFakeHost(t, f)
	pingWithReply(t, f, "保活缓存", `{"input_tokens":2,"cache_read_input_tokens":298409,"cache_creation_input_tokens":799,"output_tokens":1}`)
	html := renderStatusHTML()
	if !strings.Contains(html, "命中") {
		t.Fatal("status should show cache hit")
	}
	if !strings.Contains(html, "缓存") {
		t.Fatal("quota table should have a cache column")
	}

	resetSessionsForTest()
	installFakeHost(t, f)
	id := pingWithReply(t, f, "保活未命中", `{"input_tokens":2,"cache_creation_input_tokens":302619,"output_tokens":1}`)
	html = renderStatusHTML()
	if !strings.Contains(html, "未命中") {
		t.Fatal("status should show cache miss")
	}
	if strings.Contains(html, "已暂停") {
		t.Fatal("first expensive ping must keep the next slot so the paid rewrite can refresh")
	}
	pingAgain(t, f, id, `{"input_tokens":2,"cache_creation_input_tokens":298100,"output_tokens":1}`)
	html = renderStatusHTML()
	if !strings.Contains(html, "已暂停") {
		t.Fatal("second expensive ping should pause the next slot")
	}
}

func TestEstimatePingUnitsIgnoresMissWrite(t *testing.T) {
	got := estimatePingUnits(session{
		LastPingUnits:      600000,
		LastPingCacheRead:  30301,
		LastPingCacheWrite: 628001,
		LastChatUnits:      80000,
	})
	if got != 10000 {
		t.Fatalf("next ping after a miss rewrite should look cheap, got %d", got)
	}
}

func TestKeepaliveReserveBlocksChatWhenBudgetKnown(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	mu.Lock()
	cfg.FiveHourBudget = 100000
	cfg.ReservePercent = 10
	ledgerLocked(unownedAccountKey).usageEvents = []usageEvent{{At: time.Now(), Units: 91000, Keepalive: false}}
	mu.Unlock()
	snap := currentBudget(time.Now())
	if !snap.ChatBlocked {
		t.Fatal("expected CPA chat to stop before eating keepalive reserve")
	}
	if snap.KeepalivePaused {
		t.Fatal("keepalive must keep running in the reserved slice")
	}
}

func TestFiveHourHeaderBlocksChatNotKeepalive(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-opus-5",
		Detail:   pluginapi.UsageDetail{InputTokens: 100, OutputTokens: 1},
		ResponseHeaders: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.96"},
		},
	})
	snap := currentBudget(time.Now())
	if !snap.UsedKnown || snap.UsedPercent < 95 {
		t.Fatalf("util=%v known=%v", snap.UsedPercent, snap.UsedKnown)
	}
	if !snap.ChatBlocked {
		t.Fatal("CPA chat should stop at 95% so a long turn cannot punch through 100%")
	}
	if snap.KeepalivePaused {
		t.Fatal("keepalive should still run in the last 5%")
	}
	if snap.BlockAtPercent != 95 {
		t.Fatalf("block at %d", snap.BlockAtPercent)
	}
}

func TestDefaultReserveDoesNotTripAtNinetyPercent(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-opus-5",
		Detail:   pluginapi.UsageDetail{InputTokens: 100, OutputTokens: 1},
		ResponseHeaders: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.91"},
		},
	})
	snap := currentBudget(time.Now())
	if snap.ChatBlocked {
		t.Fatal("91% should still allow CPA chat when stopping at 95%")
	}
}

func TestDefaultReserveBlocksNinetyEightPercent(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-opus-5",
		Detail:   pluginapi.UsageDetail{InputTokens: 100, OutputTokens: 1},
		ResponseHeaders: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.98"},
		},
	})
	snap := currentBudget(time.Now())
	if !snap.ChatBlocked {
		t.Fatal("98% is past the 95% stop line")
	}
	if snap.KeepalivePaused {
		t.Fatal("keepalive should still run between 95% and ~100%")
	}
}

func TestExplicitReserveStillBlocksChatEarly(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	mu.Lock()
	cfg.ReservePercent = 2
	mu.Unlock()
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-opus-5",
		Detail:   pluginapi.UsageDetail{InputTokens: 100, OutputTokens: 1},
		ResponseHeaders: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.985"},
		},
	})
	snap := currentBudget(time.Now())
	if !snap.ChatBlocked {
		t.Fatal("reserve_percent 2 should still stop CPA chat at 98%")
	}
	if snap.KeepalivePaused {
		t.Fatal("keepalive should keep running in an explicit reserved slice")
	}
}

func TestKeepaliveNotPausedJustBecauseItUsedASlice(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	mu.Lock()
	cfg.ReservePercent = 10
	ledgerLocked(unownedAccountKey).usageEvents = []usageEvent{
		{At: time.Now(), Units: 90000, Keepalive: false},
		{At: time.Now(), Units: 20000, Keepalive: true},
	}
	mu.Unlock()
	snap := currentBudget(time.Now())
	if snap.KeepalivePaused {
		t.Fatal("do not pause keepalive to give the window back to CPA chat")
	}
}

func TestSessionLimitTeachesBudget(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	mu.Lock()
	ledgerLocked(unownedAccountKey).usageEvents = []usageEvent{{At: time.Now(), Units: 50000, Keepalive: false}}
	mu.Unlock()
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-opus-5",
		Failed:   true,
		Failure:  pluginapi.UsageFailure{StatusCode: 429, Body: "You've hit your session limit"},
	})
	mu.Lock()
	got := ledgerLocked(unownedAccountKey).observedBudget
	until := ledgerLocked(unownedAccountKey).limitHitUntil
	mu.Unlock()
	if got != 50000 {
		t.Fatalf("observed=%d", got)
	}
	if until.IsZero() {
		t.Fatal("expected backoff")
	}
	if !currentBudget(time.Now()).KeepalivePaused {
		t.Fatal("keepalive should pause after session limit")
	}
}

func TestPickDueWithinBudgetSkipsExpensive(t *testing.T) {
	cheap := session{ID: "a", LastPingUnits: 1000}
	costly := session{ID: "b", LastPingUnits: 50000, PingExpensive: true}
	got := pickDueWithinBudget([]session{costly, cheap}, 4000)
	if len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("got=%+v", got)
	}
	if pickDueWithinBudget([]session{cheap}, 0) != nil {
		t.Fatal("no remaining budget should skip pings")
	}
}

func TestGuardChatIntercept(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	mu.Lock()
	cfg.FiveHourBudget = 1000
	cfg.ReservePercent = 10
	ledgerLocked(unownedAccountKey).usageEvents = []usageEvent{{At: time.Now(), Units: 950, Keepalive: false}}
	mu.Unlock()
	body := claudeBody("别把额度用光", "sys")
	withRouting()
	raw, _ := json.Marshal(pluginapi.RequestInterceptRequest{
		ToFormat: "claude",
		Model:    "claude-opus-5",
		Body:     body,
	})
	resp, err := handleInterceptAfter(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(resp, &env); err != nil {
		t.Fatal(err)
	}
	var out pluginapi.RequestInterceptResponse
	if err := json.Unmarshal(env.Result, &out); err != nil {
		t.Fatal(err)
	}
	if !out.Terminate || out.StatusCode != 429 {
		t.Fatalf("terminate=%v status=%d", out.Terminate, out.StatusCode)
	}
}

func TestGuardChatAllowsCompact(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordFiveHour("0.96", "")
	cont := claudeBody("This session is being continued from a previous conversation that ran out of context. The conversation is summarized below:", "sys")
	out := interceptChat(t, cont)
	if out.Terminate {
		t.Fatal("compact continuation must not be quota-blocked")
	}
	if shouldBlockChat(time.Now(), "claude-opus-5", nil, cont) {
		t.Fatal("shouldBlockChat should skip compact")
	}
	summary := []byte(`{"model":"claude-opus-5","max_tokens":64000,"messages":[{"role":"user","content":"hi"},{"role":"user","content":"CRITICAL: Respond with TEXT ONLY. Do NOT call any tools.\nYour task is to create a detailed summary of the conversation so far\nWrite an <analysis> block followed by a <summary> block"}]}`)
	if interceptChat(t, summary).Terminate {
		t.Fatal("/compact summarization must not be quota-blocked")
	}
	normal := interceptChat(t, claudeBody("别把额度用光", "sys"))
	if !normal.Terminate || normal.StatusCode != 429 {
		t.Fatalf("normal chat should still stop, terminate=%v status=%d", normal.Terminate, normal.StatusCode)
	}
}

// withRouting marks the host as supporting session routing; the block guard
// only applies then (decision card 5.8).
func withRouting() {
	mu.Lock()
	hostCaps.RoutingPolicy = true
	mu.Unlock()
}

// actionRequest builds a status-page write as the authenticated management
// actions route receives it (CPA has already checked the management key).
func actionRequest(q url.Values) pluginapi.ManagementRequest {
	params := map[string]string{}
	for k := range q {
		params[k] = q.Get(k)
	}
	body, _ := json.Marshal(map[string]any{"params": params})
	return pluginapi.ManagementRequest{Method: http.MethodPost, Path: managementActionsPath, Body: body}
}

func interceptChat(t *testing.T, body []byte) pluginapi.RequestInterceptResponse {
	t.Helper()
	withRouting()
	raw, _ := json.Marshal(pluginapi.RequestInterceptRequest{
		ToFormat: "claude",
		Model:    "claude-opus-5",
		Body:     body,
	})
	resp, err := handleInterceptAfter(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(resp, &env); err != nil {
		t.Fatal(err)
	}
	var out pluginapi.RequestInterceptResponse
	if err := json.Unmarshal(env.Result, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func recordFiveHour(util string, reset string) {
	h := http.Header{
		"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
		"Anthropic-Ratelimit-Unified-5h-Utilization": []string{util},
	}
	if reset != "" {
		h.Set("Anthropic-Ratelimit-Unified-5h-Reset", reset)
	}
	recordUsage(pluginapi.UsageRecord{
		Provider:        "claude",
		Model:           "claude-opus-5",
		Detail:          pluginapi.UsageDetail{InputTokens: 100, OutputTokens: 1},
		ResponseHeaders: h,
	})
}

func TestChatStopSticksUntilUtilDrops(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordFiveHour("0.96", "")
	body := claudeBody("停线后继续拦", "sys")
	first := interceptChat(t, body)
	if !first.Terminate || first.StatusCode != 429 {
		t.Fatalf("first terminate=%v status=%d", first.Terminate, first.StatusCode)
	}
	if !strings.Contains(string(first.ResponseBody), "等到") || !strings.Contains(string(first.ResponseBody), "/compact") {
		t.Fatalf("guard message=%s", first.ResponseBody)
	}
	if !interceptChat(t, body).Terminate {
		t.Fatal("second chat must stay blocked while over the stop line")
	}
	snap := currentBudget(time.Now())
	if !snap.ChatBlocked || !snap.ChatOverLimit {
		t.Fatalf("status should stay blocked over=%v blocked=%v", snap.ChatOverLimit, snap.ChatBlocked)
	}
	recordFiveHour("0.20", "")
	if snap := currentBudget(time.Now()); snap.ChatBlocked {
		t.Fatal("util drop should unblock chat")
	}
	if interceptChat(t, body).Terminate {
		t.Fatal("chat must pass after util drops below the stop line")
	}
	recordFiveHour("0.97", "")
	if out := interceptChat(t, body); !out.Terminate || out.StatusCode != 429 {
		t.Fatal("crossing the stop line again should block")
	}
}

func TestKeepaliveUtilDropUnblocksChat(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordFiveHour("0.96", "")
	body := claudeBody("保活用量掉下来", "sys")
	if out := interceptChat(t, body); !out.Terminate {
		t.Fatal("expected stop while over")
	}
	slot := keepaliveSlot(unownedAccountKey, "claude-opus-5")
	mu.Lock()
	keepaliveInFlight[slot] = 1
	mu.Unlock()
	recordFiveHour("0.40", "")
	mu.Lock()
	delete(keepaliveInFlight, slot)
	mu.Unlock()
	if snap := currentBudget(time.Now()); snap.ChatBlocked {
		t.Fatal("keepalive header drop should unblock chat")
	}
	if interceptChat(t, body).Terminate {
		t.Fatal("chat must pass after keepalive reports lower util")
	}
}

// An exhausted account (100% / rejected) is not soft-stopped by the plugin:
// CPA rebinds its sessions, and a request that still lands there goes
// upstream so Anthropic's own error comes back unchanged.
func TestExhaustedAccountPassesThroughToUpstream(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordFiveHour("0.996", "")
	body := claudeBody("没有刷新时间时探一次", "sys")
	for i := 0; i < 2; i++ {
		if out := interceptChat(t, body); out.Terminate {
			t.Fatalf("exhausted account must not get a plugin 429 (try %d)", i)
		}
	}
}

func TestNoQuotaProbeWhenResetKnown(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	future := fmt.Sprintf("%d", time.Now().Add(2*time.Hour).Unix())
	recordFiveHour("0.996", future)
	body := claudeBody("有刷新时间就不探", "sys")
	if out := interceptChat(t, body); out.Terminate {
		t.Fatal("exhausted account goes upstream, not a plugin 429")
	}
	now := time.Now()
	if !shouldBlockChat(now, "claude-opus-5", nil, body) {
		t.Fatal("still blocked before reset")
	}
	if shouldBlockChat(now.Add(3*time.Hour), "claude-opus-5", nil, body) {
		t.Fatal("must unblock after reset time")
	}
}

func TestChatStopClearsAfterFiveHourReset(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	past := fmt.Sprintf("%d", time.Now().Add(-time.Minute).Unix())
	recordFiveHour("0.96", past)
	snap := currentBudget(time.Now())
	if snap.ChatBlocked || snap.ChatOverLimit || snap.UsedKnown {
		t.Fatalf("expired 5h window must not keep chat stopped blocked=%v over=%v known=%v", snap.ChatBlocked, snap.ChatOverLimit, snap.UsedKnown)
	}
	body := claudeBody("窗口已经刷新", "sys")
	if out := interceptChat(t, body); out.Terminate {
		t.Fatal("chat must pass after 5h reset even if last header was 96%")
	}
}

func TestSaveSnapshotSkipsKeepaliveReplay(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	body := claudeBody("保活自己", "sys")
	raw, _ := json.Marshal(pluginapi.RequestInterceptRequest{
		ToFormat: "claude",
		Model:    "claude-opus-5",
		Body:     body,
		Headers:  withKeepaliveHeader(nil),
	})
	_, _ = handleInterceptAfter(raw)
	if len(listSessions()) != 0 {
		t.Fatal("keepalive replay must not reset last request time")
	}
}

func TestParseReservePercent(t *testing.T) {
	got := parseConfig([]byte("reserve_percent: 80\nwindow_minutes: 300\n"))
	if got.ReservePercent != 40 {
		t.Fatalf("reserve=%d", got.ReservePercent)
	}
	if got.WindowMinutes != 300 {
		t.Fatalf("window=%d", got.WindowMinutes)
	}
	if !got.guardChat() {
		t.Fatal("guard_chat should default on")
	}
	zero := parseConfig(nil)
	if zero.ReservePercent != 5 {
		t.Fatalf("default reserve=%d", zero.ReservePercent)
	}
	explicitZero := parseConfig([]byte("reserve_percent: 0\n"))
	if explicitZero.ReservePercent != 5 {
		t.Fatalf("explicit 0 became %d", explicitZero.ReservePercent)
	}
}

func TestRenderStatusHTMLIncludesBudget(t *testing.T) {
	resetSessionsForTest()
	html := renderStatusHTML()
	if !strings.Contains(html, "默认设置") {
		t.Fatalf("missing defaults panel: %s", html)
	}
	if !strings.Contains(html, "额度与缓存记录") {
		t.Fatal("missing quota log section")
	}
	if !strings.Contains(html, pluginVersion) {
		t.Fatal("missing plugin version")
	}
	if !strings.Contains(html, `id="cck-def-stop" name="stop" type="number" min="60" max="99" value="95"`) {
		t.Fatalf("default should stop chat at 95%%: %s", html)
	}
	if !strings.Contains(html, `data-stop`) || !strings.Contains(html, `name="stop"`) {
		t.Fatal("status page should let you change the stop percent")
	}
	if strings.Contains(html, "对话用到 100% 才停") {
		t.Fatal("98/100 is too thin; default must stop earlier")
	}
	if strings.Contains(html, "下一发会放行") {
		t.Fatal("sticky stop must not promise the next chat")
	}
}

func TestStatusShowsFiveHourReset(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	future := fmt.Sprintf("%d", time.Now().Add(90*time.Minute).Unix())
	recordFiveHour("0.96", future)
	html := renderStatusHTML()
	if !strings.Contains(html, "刷新") {
		t.Fatalf("missing reset on 5h card: %s", html)
	}
	if !strings.Contains(html, "到线") || !strings.Contains(html, "拦截到刷新") {
		t.Fatalf("should show sticky block: %s", html)
	}
	if strings.Contains(html, "下一发会放行") {
		t.Fatal("blocked banner must stay sticky")
	}
}

func TestStatusShowsSevenDayUsage(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	future := fmt.Sprintf("%d", time.Now().Add(40*time.Hour).Unix())
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-opus-5",
		Detail:   pluginapi.UsageDetail{InputTokens: 100, OutputTokens: 1},
		ResponseHeaders: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.28"},
			"Anthropic-Ratelimit-Unified-7d-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-7d-Utilization": []string{"0.54"},
			"Anthropic-Ratelimit-Unified-7d-Reset":       []string{future},
		},
	})
	html := renderStatusHTML()
	if !strings.Contains(html, "7 天用量 54%") {
		t.Fatalf("missing 7d meter: %s", html)
	}
	if !strings.Contains(html, "54%") {
		t.Fatalf("missing 7d percent: %s", html)
	}
	if !strings.Contains(html, "刷新") {
		t.Fatalf("missing 7d reset: %s", html)
	}
}

func TestSevenDayClearsAfterReset(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	past := fmt.Sprintf("%d", time.Now().Add(-2*time.Hour).Unix())
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-opus-5",
		Detail:   pluginapi.UsageDetail{InputTokens: 100, OutputTokens: 1},
		ResponseHeaders: http.Header{
			"Anthropic-Ratelimit-Unified-7d-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-7d-Utilization": []string{"0.80"},
			"Anthropic-Ratelimit-Unified-7d-Reset":       []string{past},
		},
	})
	snap := currentBudget(time.Now())
	if snap.Used7dKnown {
		t.Fatalf("expired 7d window should clear: %+v", snap)
	}
}

func TestQuotaLogKeepsFiveNewest(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	hdr := func(u string) http.Header {
		return http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{u},
		}
	}
	for i := 1; i <= 6; i++ {
		recordUsage(pluginapi.UsageRecord{
			Provider:        "claude",
			Model:           "claude-sonnet-5",
			Detail:          pluginapi.UsageDetail{InputTokens: 100, OutputTokens: 1},
			ResponseHeaders: hdr(fmt.Sprintf("0.%d0", i)),
		})
	}
	got := listQuotaSamples()
	if len(got) != 5 {
		t.Fatalf("len=%d", len(got))
	}
	if got[0].RawUtil5h != "0.60" {
		t.Fatalf("newest=%s", got[0].RawUtil5h)
	}
	if got[4].RawUtil5h != "0.20" {
		t.Fatalf("oldest kept=%s", got[4].RawUtil5h)
	}
}

func TestQuotaSectionRendersBelowSessions(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	upsertSession("claude-opus-5", "claude", "claude", nil, claudeBody("主对话", "sys"))
	html := renderStatusHTML()
	sess := strings.Index(html, `class="rows"`)
	quota := strings.Index(html, "额度与缓存记录")
	if sess < 0 || quota < 0 || quota < sess {
		t.Fatalf("quota should sit below sessions: sess=%d quota=%d", sess, quota)
	}
}

func TestQuotaLogShowsRawFiveHourHeaders(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-opus-5",
		Detail:   pluginapi.UsageDetail{InputTokens: 100, OutputTokens: 1},
		ResponseHeaders: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.37"},
			"Anthropic-Ratelimit-Unified-7d-Utilization": []string{"0.12"},
			"Anthropic-Ratelimit-Unified-Status":         []string{"allowed"},
		},
	})
	html := renderStatusHTML()
	if !strings.Contains(html, "5h-utilization=0.37") {
		t.Fatalf("missing raw 5h utilization: %s", html)
	}
	if !strings.Contains(html, "37.0%") && !strings.Contains(html, "37%") {
		t.Fatalf("missing parsed 5h percent: %s", html)
	}
	if !strings.Contains(html, "7 天用量 12%") {
		t.Fatalf("top card should show weekly usage: %s", html)
	}
	got := listQuotaSamples()
	if len(got) != 1 || !got[0].HeaderOK || got[0].Util5h < 0.36 {
		t.Fatalf("samples=%+v", got)
	}
}

func TestQuotaLogKeepsChatWithoutHeaders(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-sonnet-5",
		Detail:   pluginapi.UsageDetail{InputTokens: 200, OutputTokens: 8},
	})
	got := listQuotaSamples()
	if len(got) != 1 || got[0].HeaderOK {
		t.Fatalf("expected one missing-header sample, got=%+v", got)
	}
	html := renderStatusHTML()
	if !strings.Contains(html, "未读到") {
		t.Fatalf("missing missing-header label: %s", html)
	}
}

func TestQuotaLogSkipsEmptyCountTokens(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-sonnet-5",
	})
	if len(listQuotaSamples()) != 0 {
		t.Fatal("zero-unit requests without headers should not flood the quota log")
	}
}

func TestQuotaLogParsesLowercaseHeaders(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-opus-5",
		Detail:   pluginapi.UsageDetail{InputTokens: 10, OutputTokens: 1},
		ResponseHeaders: http.Header{
			"anthropic-ratelimit-unified-5h-utilization": []string{"0.2"},
			"anthropic-ratelimit-unified-5h-status":      []string{"allowed_warning"},
		},
	})
	got := listQuotaSamples()
	if len(got) != 1 || !got[0].HeaderOK || got[0].Status5h != "allowed_warning" {
		t.Fatalf("samples=%+v", got)
	}
}

func TestRecordUsageReadsHeaderWhenUnitsZero(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-sonnet-5",
		Detail:   pluginapi.UsageDetail{},
		ResponseHeaders: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.42"},
		},
	})
	snap := currentBudget(time.Now())
	if !snap.UsedKnown || snap.UsedPercent < 41 || snap.UsedPercent > 43 {
		t.Fatalf("util=%v known=%v", snap.UsedPercent, snap.UsedKnown)
	}
}

func TestCalibratesUnitsPerUtilFromChat(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	hdr := func(u string) http.Header {
		return http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{u},
		}
	}
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude", Model: "claude-sonnet-5",
		Detail:          pluginapi.UsageDetail{InputTokens: 10000, OutputTokens: 1},
		ResponseHeaders: hdr("0.80"),
	})
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude", Model: "claude-sonnet-5",
		Detail:          pluginapi.UsageDetail{InputTokens: 10000, OutputTokens: 1},
		ResponseHeaders: hdr("0.90"),
	})
	mu.Lock()
	got := ledgerLocked(unownedAccountKey).unitsPerUtil
	mu.Unlock()
	// 10000 uncached + 5 output = 10005 units over 0.10 utilization.
	if got < 90000 || got > 110000 {
		t.Fatalf("unitsPerUtil=%v", got)
	}
}

func TestOvershootPredictionDoesNotBlock(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	body := claudeBody("别把额度用光", "sys")
	mu.Lock()
	ledgerLocked(unownedAccountKey).fiveHourUtil = 0.90
	ledgerLocked(unownedAccountKey).fiveHourUtilOK = true
	ledgerLocked(unownedAccountKey).unitsPerUtil = 100000
	id := sessionKey("claude-opus-5", nil, body)
	sessions[id] = &session{ID: id, Model: "claude-opus-5", Body: body, LastChatUnits: 15000}
	mu.Unlock()
	if terminatedChat(t, body) {
		t.Fatal("90% must not block just because the last turn looked expensive")
	}
}

func TestGuardChatOffAllowsPastStopLine(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	setGuardChat(false)
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude",
		Model:    "claude-opus-5",
		Detail:   pluginapi.UsageDetail{InputTokens: 100, OutputTokens: 1},
		ResponseHeaders: http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{"0.98"},
		},
	})
	body := claudeBody("继续聊", "sys")
	if terminatedChat(t, body) {
		t.Fatal("guard off must not local-429 even at 98%")
	}
	html := renderStatusHTML()
	if !strings.Contains(html, `<input type="radio" name="guard" value="off" checked>`) {
		t.Fatalf("status should show guard off: %s", html)
	}
}

func TestWindowResetClearsCalibration(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	hdr := func(u string) http.Header {
		return http.Header{
			"Anthropic-Ratelimit-Unified-5h-Status":      []string{"allowed"},
			"Anthropic-Ratelimit-Unified-5h-Utilization": []string{u},
		}
	}
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude", Model: "claude-sonnet-5",
		Detail:          pluginapi.UsageDetail{InputTokens: 10000, OutputTokens: 1},
		ResponseHeaders: hdr("0.90"),
	})
	recordUsage(pluginapi.UsageRecord{
		Provider: "claude", Model: "claude-sonnet-5",
		Detail:          pluginapi.UsageDetail{InputTokens: 10000, OutputTokens: 1},
		ResponseHeaders: hdr("0.10"),
	})
	mu.Lock()
	got := ledgerLocked(unownedAccountKey).unitsPerUtil
	ok := ledgerLocked(unownedAccountKey).lastCalibOK
	mu.Unlock()
	if got != 0 {
		t.Fatalf("calibration should reset after window drop, ledgerLocked(unownedAccountKey).unitsPerUtil=%v", got)
	}
	if !ok {
		t.Fatal("new window should start calibrating from the reset reading")
	}
}

func terminatedChat(t *testing.T, body []byte) bool {
	t.Helper()
	raw, _ := json.Marshal(pluginapi.RequestInterceptRequest{
		ToFormat: "claude",
		Model:    "claude-opus-5",
		Body:     body,
	})
	resp, err := handleInterceptAfter(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(resp, &env); err != nil {
		t.Fatal(err)
	}
	var out pluginapi.RequestInterceptResponse
	if err := json.Unmarshal(env.Result, &out); err != nil {
		t.Fatal(err)
	}
	return out.Terminate && out.StatusCode == 429
}
