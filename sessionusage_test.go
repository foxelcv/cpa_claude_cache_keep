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

func usageRaw(t *testing.T, sessionID, parent, requestID string, d pluginapi.UsageDetail) []byte {
	t.Helper()
	rec := pluginapi.UsageRecord{Provider: "claude", Model: "claude-opus-4-8", RequestID: requestID, TraceID: "t-" + requestID, SessionID: sessionID, ParentSessionID: parent, RequestedAt: time.Now(), Detail: d}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestCacheTokensFullMissIsNotRead(t *testing.T) {
	d := pluginapi.UsageDetail{InputTokens: 10, CacheCreationTokens: 5000, CachedTokens: 5000}
	read, write := cacheTokensFromDetail(d)
	if read != 0 || write != 5000 {
		t.Fatalf("read=%d write=%d", read, write)
	}
	read, _ = cacheTokensFromDetail(pluginapi.UsageDetail{CachedTokens: 700})
	if read != 700 {
		t.Fatalf("legacy CachedTokens fallback read=%d", read)
	}
	// raw input only: 10 + 5000*2
	if got := weightedUnits("claude-sonnet-5", d); got != 10010 {
		t.Fatalf("units=%d", got)
	}
}

func TestParseKeepaliveUsageRawInput(t *testing.T) {
	u := parseKeepaliveUsage([]byte(`{"usage":{"input_tokens":3,"cache_read_input_tokens":900,"cache_creation_input_tokens":20,"output_tokens":1}}`))
	if u.Detail.InputTokens != 3 || u.Detail.CacheReadTokens != 900 || u.Detail.CacheCreationTokens != 20 {
		t.Fatalf("%+v", u.Detail)
	}
}

func TestSessionUsageAttribution(t *testing.T) {
	t.Cleanup(resetSessionsForTest)
	resetSessionsForTest()
	sid := "11111111-2222-4333-8444-555555555555"
	noteRequestKind("r1", "t-r1", reqKindMain, time.Now())
	handleUsage(usageRaw(t, "claude:"+sid, "", "r1", pluginapi.UsageDetail{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 400000, CacheCreationTokens: 2000, CacheCreation1hTokens: ptr64(2000)}))
	// title request: counted in totals, not context
	noteRequestKind("r2", "t-r2", reqKindTitle, time.Now())
	handleUsage(usageRaw(t, "claude:"+sid, "", "r2", pluginapi.UsageDetail{InputTokens: 300, OutputTokens: 10}))
	// subagent rolls into parent
	handleUsage(usageRaw(t, "claude:"+sid+":agent:abc", "claude:"+sid, "r3", pluginapi.UsageDetail{InputTokens: 7, OutputTokens: 3, CacheReadTokens: 90}))
	// non-claude identity ignored
	handleUsage(usageRaw(t, "lcp:v1:deadbeef", "", "r4", pluginapi.UsageDetail{InputTokens: 9}))

	u, ok := sessionUsageFor(sidSessionKey(sid))
	if !ok {
		t.Fatal("no usage")
	}
	if u.Input != 407 || u.Output != 63 || u.CacheRead != 400090 || u.CacheWrite != 2000 || u.CacheWrite1h != 2000 {
		t.Fatalf("%+v", u)
	}
	if u.Requests != 3 || u.SubRequests != 1 || u.SubTokens != 100 {
		t.Fatalf("%+v", u)
	}
	if u.LastContext != 402100 {
		t.Fatalf("context=%d", u.LastContext)
	}
	line, tip := usageLine(u)
	for _, want := range []string{"上下文 402.1K/1M (40%)", "输入 407", "读 400.1K"} {
		if !strings.Contains(line, want) {
			t.Fatalf("line %q missing %q", line, want)
		}
	}
	if !strings.Contains(tip, "1h 2.0K") {
		t.Fatalf("tip %q", tip)
	}
	c := usageCountersSnapshot()
	if c.NoSession != 1 || c.Subagent != 1 || c.Main != 1 || c.Helper != 1 {
		t.Fatalf("%+v", c)
	}
}

func TestSessionUsageKeepaliveExcluded(t *testing.T) {
	t.Cleanup(resetSessionsForTest)
	resetSessionsForTest()
	sid := "aaaaaaaa-2222-4333-8444-555555555555"
	noteRequestKind("k1", "t-k1", "keepalive", time.Now())
	handleUsage(usageRaw(t, "claude:"+sid, "", "k1", pluginapi.UsageDetail{InputTokens: 1, CacheReadTokens: 1000}))
	if _, ok := sessionUsageFor(sidSessionKey(sid)); ok {
		t.Fatal("keepalive usage counted")
	}
}

func TestSessionUsagePersistence(t *testing.T) {
	t.Cleanup(resetSessionsForTest)
	resetSessionsForTest()
	dir := t.TempDir()
	usagePath = filepath.Join(dir, defaultUsageFile)
	sid := "bbbbbbbb-2222-4333-8444-555555555555"
	handleUsage(usageRaw(t, "claude:"+sid, "", "p1", pluginapi.UsageDetail{InputTokens: 5, OutputTokens: 6}))
	flushSessionUsage()
	if _, err := os.Stat(usagePath); err != nil {
		t.Fatal(err)
	}
	path := usagePath
	resetSessionUsageForTest()
	usagePath = path
	loadSessionUsage()
	u, ok := sessionUsageFor(sidSessionKey(sid))
	if !ok || u.Input != 5 || u.Output != 6 {
		t.Fatalf("%+v %v", u, ok)
	}
}

func TestUsageStorePruned(t *testing.T) {
	t.Cleanup(resetSessionsForTest)
	resetSessionsForTest()
	now := time.Now()
	usageMu.Lock()
	for i := 0; i < usageStoreMax+20; i++ {
		usageStore[string(rune('a'+i%26))+time.Duration(i).String()] = sessionUsage{Last: now.Add(-time.Duration(i) * time.Minute)}
	}
	usageStore["old"] = sessionUsage{Last: now.Add(-usageStoreMaxAge - time.Hour)}
	pruneUsageLocked(now)
	n := len(usageStore)
	_, old := usageStore["old"]
	usageMu.Unlock()
	if n != usageStoreMax || old {
		t.Fatalf("n=%d old=%v", n, old)
	}
}

func TestContextWindowTable(t *testing.T) {
	cases := []struct {
		model string
		long  bool
		used  int64
		want  int64
	}{
		{"claude-haiku-4-5", false, 1000, 200000},
		{"claude-sonnet-4-6", false, 1000, 200000},
		{"claude-sonnet-4-6", true, 1000, 1000000},
		{"claude-opus-4-8", false, 1000, 1000000},
		{"claude-fable-5", false, 1000, 1000000},
		{"claude-sonnet-4-5", false, 300000, 1000000},
	}
	for _, c := range cases {
		if got := contextWindow(c.model, c.long, c.used); got != c.want {
			t.Fatalf("%s long=%v used=%d: %d", c.model, c.long, c.used, got)
		}
	}
}

func TestWorkdirFromBody(t *testing.T) {
	body := []byte(`{"system":[{"type":"text","text":"x\nPrimary working directory: /home/me/proj\nIs a git repo: true"}],"messages":[{"role":"user","content":"hi"}]}`)
	if got := workdirFromBody(body); got != "/home/me/proj" {
		t.Fatalf("%q", got)
	}
	body = []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"<env>\nWorking directory: F:\\code\\x\n</env>"}]}]}`)
	if got := workdirFromBody(body); got != `F:\code\x` {
		t.Fatalf("%q", got)
	}
}

func TestObserveRequestDiagAndMeta(t *testing.T) {
	t.Cleanup(resetSessionsForTest)
	resetSessionsForTest()
	sid := "cccccccc-2222-4333-8444-555555555555"
	h := http.Header{}
	h.Set("X-Claude-Code-Session-Id", sid)
	h.Set("User-Agent", "claude-cli/2.1.325 (external, cli)")
	h.Set("X-App", "cli")
	h.Set("Anthropic-Beta", "context-1m-2025-08-07,extended-cache-ttl-2025-04-11")
	h.Set("Authorization", "Bearer secret-token")
	body := []byte(`{"model":"claude-sonnet-4-6","max_tokens":100,"system":"Primary working directory: /srv/app","messages":[{"role":"user","content":"secret prompt body that is long enough to be truncated by the preview cap"}]}`)
	observeRequest("q1", "t-q1", "claude-sonnet-4-6", h, body)
	entries, seen := listDiag()
	if seen != 1 || len(entries) != 1 {
		t.Fatalf("seen=%d", seen)
	}
	e := entries[0]
	if !e.SidHeader || e.KeyKind != "sid" || e.SidShort != sid[:8] || e.XApp != "cli" || !strings.Contains(e.Beta, "context-1m") {
		t.Fatalf("%+v", e)
	}
	if n := len([]rune(e.Preview)); n > diagPreviewRunes {
		t.Fatalf("preview %d runes", n)
	}
	if strings.Contains(e.logLine(), "secret-token") || strings.Contains(e.logLine(), "truncated by the preview cap") {
		t.Fatalf("leak: %s", e.logLine())
	}
	u, _ := sessionUsageFor(sidSessionKey(sid))
	if u.Workdir != "/srv/app" || !u.LongContext {
		t.Fatalf("%+v", u)
	}
}

func TestDiagRingBounded(t *testing.T) {
	t.Cleanup(resetSessionsForTest)
	resetSessionsForTest()
	off := false
	mu.Lock()
	settingsState.DiagLog = &off
	mu.Unlock()
	for i := 0; i < diagRingSize+15; i++ {
		pushDiag(diagEntry{At: time.Now(), Event: "request"})
	}
	entries, seen := listDiag()
	if len(entries) != diagRingSize || seen != int64(diagRingSize+15) {
		t.Fatalf("len=%d seen=%d", len(entries), seen)
	}
}

func TestTitleDiagResults(t *testing.T) {
	t.Cleanup(resetSessionsForTest)
	resetSessionsForTest()
	sid := "dddddddd-2222-4333-8444-555555555555"
	h := map[string][]string{"X-Claude-Code-Session-Id": {sid}}
	orig := []byte(`{"system":"You are naming a coding session","messages":[{"role":"user","content":"<session>x</session>"}]}`)
	startTitleCapture("tt1", h, orig)
	feedTitleChunk("tt1", []byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"text\"}}\n\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"{\\\"title\\\":\\\"Fix login\\\"}\"}}\n\ndata: {\"type\":\"message_stop\"}\n"))
	startTitleCapture("tt2", h, orig)
	feedTitleChunk("tt2", []byte("data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\ndata: {\"type\":\"message_stop\"}\n"))
	entries, _ := listDiag()
	var results []string
	for _, e := range entries {
		results = append(results, e.Result+" | "+e.DeltaTypes)
	}
	all := strings.Join(results, "\n")
	if !strings.Contains(all, "applied: Fix login") || !strings.Contains(all, "no text") || !strings.Contains(all, "delta:input_json_delta") {
		t.Fatalf("%s", all)
	}
}

func ptr64(v int64) *int64 { return &v }
