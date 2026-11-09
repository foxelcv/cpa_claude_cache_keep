package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestLimitOutputKeepsPrefix(t *testing.T) {
	in := []byte(`{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"}],"max_tokens":32000,"stream":true}`)
	out, err := limitOutput(in, 1)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["max_tokens"].(float64) != 1 {
		t.Fatalf("max_tokens=%v", parsed["max_tokens"])
	}
	if parsed["stream"].(bool) {
		t.Fatal("stream should be false")
	}
	if parsed["model"] != "claude-sonnet-5" {
		t.Fatalf("model=%v", parsed["model"])
	}
}

func TestIsClaudeUpstream(t *testing.T) {
	if !isClaudeUpstream("claude", "claude-opus-5") {
		t.Fatal("expected claude upstream")
	}
	if isClaudeUpstream("codex", "gpt-5.6-sol") {
		t.Fatal("codex should skip")
	}
}

func TestInspectBody(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5","max_tokens":32000,"stream":true,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"}],"system":[{"type":"text","text":"x","cache_control":{"type":"ephemeral","ttl":"1h"}}]}`)
	info := inspectBody(body)
	if !info.HasMaxTokens {
		t.Fatal("expected max_tokens")
	}
	if !info.Stream {
		t.Fatal("expected stream")
	}
	if info.MessageCount != 2 {
		t.Fatalf("messages=%d", info.MessageCount)
	}
	if info.CacheTTL != "1h" {
		t.Fatalf("ttl=%q", info.CacheTTL)
	}
	if info.CacheControlCount < 1 {
		t.Fatal("expected cache_control")
	}
}

func TestInspectBodyCountTokensShape(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"hi"}]}`)
	info := inspectBody(body)
	if info.HasMaxTokens {
		t.Fatal("count_tokens-like body should not have max_tokens")
	}
}

func TestSessionNextPingAtAnchoredToLastRequest(t *testing.T) {
	lastSeen := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	interval := 50 * time.Minute

	now := lastSeen.Add(10 * time.Minute)
	got := sessionNextPingAt(lastSeen, time.Time{}, now, interval)
	want := lastSeen.Add(interval)
	if !got.Equal(want) {
		t.Fatalf("before first slot: got %s want %s", got, want)
	}

	now = lastSeen.Add(50 * time.Minute)
	got = sessionNextPingAt(lastSeen, time.Time{}, now, interval)
	if !got.Equal(lastSeen.Add(interval)) {
		t.Fatalf("due first slot should stay at lastSeen+interval, got %s", got)
	}

	pinged := lastSeen.Add(20 * time.Minute)
	now = lastSeen.Add(21 * time.Minute)
	got = sessionNextPingAt(lastSeen, pinged, now, interval)
	if !got.Equal(pinged.Add(interval)) {
		t.Fatalf("manual ping should refresh next auto slot, got %s want %s", got, pinged.Add(interval))
	}

	now = lastSeen.Add(85 * time.Minute)
	laterPing := lastSeen.Add(80 * time.Minute)
	got = sessionNextPingAt(lastSeen, laterPing, now, interval)
	if !got.Equal(laterPing.Add(interval)) {
		t.Fatalf("after a ping, next should be ping+interval, got %s", got)
	}
}

func TestFormatTimeBeijing(t *testing.T) {
	got := formatTime(time.Date(2026, 9, 12, 18, 10, 0, 0, time.UTC))
	if got != "2026-09-13 02:10:00 北京时间" {
		t.Fatalf("got %q", got)
	}
}

func TestSessionDue(t *testing.T) {
	lastSeen := time.Now().Add(-51 * time.Minute)
	if !sessionDue(lastSeen, time.Time{}, time.Now(), 50*time.Minute) {
		t.Fatal("expected due after interval with no ping")
	}
	if sessionDue(time.Now(), time.Time{}, time.Now(), 50*time.Minute) {
		t.Fatal("fresh request should not be due")
	}
	if sessionDue(lastSeen, lastSeen.Add(50*time.Minute), time.Now(), 50*time.Minute) {
		t.Fatal("already pinged this slot should not be due")
	}
}

func TestRenderStatusHTMLEmptyAndArmed(t *testing.T) {
	resetSessionsForTest()
	empty := renderStatusHTML()
	if !strings.Contains(empty, "还没有") {
		t.Fatalf("empty page missing status: %s", empty)
	}

	loopStartedAt = time.Now()
	upsertSession("claude-opus-5", "claude", "claude", nil, claudeBody("写一篇论文大纲", "opus-sys"))
	upsertSession("claude-sonnet-5", "claude", "claude", nil, claudeBody("改这段文案", "sonnet-sys"))
	t.Cleanup(resetSessionsForTest)

	html := renderStatusHTML()
	if !strings.Contains(html, "未开启") || !strings.Contains(html, `aria-checked="false"`) {
		t.Fatalf("new sessions should start unchecked: %s", html)
	}
	items := listSessions()
	if len(items) != 2 {
		t.Fatalf("sessions=%d", len(items))
	}
	for _, item := range items {
		if item.Enabled {
			t.Fatalf("new session should start unchecked: %+v", item)
		}
		setSessionEnabled(item.ID, true)
	}
	html = renderStatusHTML()
	if !strings.Contains(html, `data-on="1"`) {
		t.Fatalf("armed page missing enabled rows: %s", html)
	}
	if !strings.Contains(html, "写一篇论文大纲") {
		t.Fatal("missing first session label")
	}
	if !strings.Contains(html, "改这段文案") {
		t.Fatal("missing second session label")
	}
	if !strings.Contains(html, "claude-opus-5") || !strings.Contains(html, "claude-sonnet-5") {
		t.Fatal("missing models")
	}
	if !strings.Contains(html, "TTL 1h") {
		t.Fatal("missing ttl")
	}
	if !strings.Contains(html, "保活时间") {
		t.Fatal("missing per-session next ping")
	}
	if !strings.Contains(html, "立即保活") || !strings.Contains(html, `data-act="ping"`) {
		t.Fatal("missing per-session manual ping")
	}
	if strings.Contains(html, `http-equiv="refresh"`) {
		t.Fatal("full page refresh causes flicker")
	}
	if !strings.Contains(html, `id="view"`) {
		t.Fatal("missing view root for silent updates")
	}

	setSessionEnabled(items[0].ID, false)
	setSessionEnabled(items[1].ID, false)
	paused := renderStatusHTML()
	if strings.Contains(paused, `data-on="1"`) || !strings.Contains(paused, "未开启") {
		t.Fatalf("paused page missing status: %s", paused)
	}
}

func TestPluginRegistrationHasRequiredMetadata(t *testing.T) {
	reg := pluginRegistration()
	if strings.TrimSpace(reg.Metadata.Name) == "" {
		t.Fatal("name required")
	}
	if strings.TrimSpace(reg.Metadata.Version) == "" {
		t.Fatal("version required")
	}
	if strings.TrimSpace(reg.Metadata.Author) == "" {
		t.Fatal("author required")
	}
	if strings.TrimSpace(reg.Metadata.GitHubRepository) == "" {
		t.Fatal("github repository required by CPA validPlugin")
	}
	if !reg.Capabilities.RequestInterceptor || !reg.Capabilities.ManagementAPI || !reg.Capabilities.UsagePlugin {
		t.Fatal("expected request interceptor, management api, and usage plugin")
	}
	raw, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	var decoded registration
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Metadata.GitHubRepository == "" || !decoded.Capabilities.RequestInterceptor {
		t.Fatalf("round-trip lost required fields: %+v", decoded)
	}
}

func TestNormalizeMessagesURL(t *testing.T) {
	if got := normalizeMessagesURL(""); got != defaultMessagesURL {
		t.Fatalf("empty=%q", got)
	}
	if got := normalizeMessagesURL(" /v1/messages "); got != "http://127.0.0.1:8317/v1/messages" {
		t.Fatalf("path=%q", got)
	}
	if got := normalizeMessagesURL("http://127.0.0.1:9000/v1/messages"); got != "http://127.0.0.1:9000/v1/messages" {
		t.Fatalf("full=%q", got)
	}
}

func TestParseConfigMessagesURL(t *testing.T) {
	got := parseConfig(nil)
	if got.MessagesURL != defaultMessagesURL {
		t.Fatalf("default=%q", got.MessagesURL)
	}
	got = parseConfig([]byte("messages_url: http://127.0.0.1:9000/v1/messages\n"))
	if got.MessagesURL != "http://127.0.0.1:9000/v1/messages" {
		t.Fatalf("parsed=%q", got.MessagesURL)
	}
}

func TestCopyPingHeaders(t *testing.T) {
	in := http.Header{
		"Authorization":            []string{"Bearer test"},
		"Content-Length":           []string{"99"},
		"Connection":               []string{"keep-alive"},
		"Anthropic-Beta":           []string{"prompt-caching-2024-07-31"},
		"Accept-Encoding":          []string{"gzip"},
		"X-Claude-Code-Session-Id": []string{"sess-1"},
	}
	out := copyPingHeaders(in)
	if out.Get("Authorization") != "" {
		t.Fatal("client CPA key must not be forwarded to host.model.execute")
	}
	if out.Get("Anthropic-Beta") == "" || out.Get("X-Claude-Code-Session-Id") != "sess-1" {
		t.Fatal("keep claude headers")
	}
	if out.Get(keepaliveHeaderKey) != keepaliveHeaderVal {
		t.Fatal("keepalive header")
	}
	if out.Get("Content-Length") != "" || out.Get("Connection") != "" || out.Get("Accept-Encoding") != "" {
		t.Fatalf("hop-by-hop leaked: %v", out)
	}
	if out.Get("Content-Type") != "application/json" {
		t.Fatal("content-type")
	}
}

func TestPingSessionRejectsNonOK(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	installFakeHost(t, &fakeHost{execStatus: http.StatusUnauthorized})
	upsertSessionOwned("claude-opus-5", "claude", "claude", nil, claudeBody("hi", "sys"), "auth-a", "1")
	var snap session
	for _, item := range listSessions() {
		snap, _ = cloneSessionByID(item.ID)
	}
	err := pingSession(snap, 1)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err=%v", err)
	}
}

func TestPingSessionRequiresOwner(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{}
	installFakeHost(t, f)
	if err := pingSession(session{Body: claudeBody("hi", "sys")}, 1); err == nil {
		t.Fatal("unowned ping must fail")
	}
	if len(f.execCalls) != 0 {
		t.Fatal("unowned ping must not reach the host")
	}
}

func TestIsCompactRequest(t *testing.T) {
	cont := claudeBody("This session is being continued from a previous conversation that ran out of context. The conversation is summarized below:", "sys")
	if !isCompactRequest(nil, cont) {
		t.Fatal("post-compact continuation should match")
	}
	summary := []byte(`{"model":"claude-opus-5","max_tokens":64000,"stream":true,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"ok"},{"role":"user","content":"CRITICAL: Respond with TEXT ONLY. Do NOT call any tools.\nYour task is to create a detailed summary of the conversation so far\nWrite an <analysis> block followed by a <summary> block"}]}`)
	if !isCompactRequest(nil, summary) {
		t.Fatal("compact summarization prompt should match")
	}
	api := []byte(`{"model":"claude-opus-5","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"context_management":{"edits":[{"type":"compact_20260112"}]}}`)
	if !isCompactRequest(nil, api) {
		t.Fatal("compact API edit should match")
	}
	beta := http.Header{"Anthropic-Beta": []string{"prompt-caching-2024-07-31,compact-2026-01-12"}}
	if !isCompactRequest(beta, claudeBody("普通一问", "sys")) {
		t.Fatal("compact beta header should match")
	}
	if isCompactRequest(nil, claudeBody("How does /compact work?", "sys")) {
		t.Fatal("talking about compact should not match")
	}
}
