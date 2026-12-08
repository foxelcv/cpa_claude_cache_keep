package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func afterRequest(t *testing.T, authID, authIndex string, headers http.Header, body []byte) []byte {
	t.Helper()
	meta := map[string]any{}
	if authID != "" {
		meta["selected_auth_id"] = authID
	}
	if authIndex != "" {
		meta["selected_auth_index"] = authIndex
	}
	raw, err := json.Marshal(pluginapi.RequestInterceptRequest{
		SourceFormat: "claude", ToFormat: "claude", Model: "claude-sonnet-5",
		Headers: headers, Body: body, Metadata: meta,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func interceptResult(t *testing.T, raw []byte) pluginapi.RequestInterceptResponse {
	t.Helper()
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	var out pluginapi.RequestInterceptResponse
	if err := json.Unmarshal(env.Result, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func onlySession(t *testing.T) session {
	t.Helper()
	list := listSessions()
	if len(list) != 1 {
		t.Fatalf("sessions=%d", len(list))
	}
	return list[0]
}

func TestInterceptAfterRecordsOwnerFromMetadata(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	resp, err := handleInterceptAfter(afterRequest(t, "auth-a", "1", nil, claudeBody("归属测试", "sys")))
	if err != nil {
		t.Fatal(err)
	}
	if interceptResult(t, resp).Terminate {
		t.Fatal("healthy account must pass")
	}
	got := onlySession(t)
	if got.AuthID != "auth-a" || got.AuthIndex != "1" {
		t.Fatalf("owner=%q/%q", got.AuthID, got.AuthIndex)
	}
	if !got.CacheRebuildAt.IsZero() {
		t.Fatal("first owner is not a switch")
	}
}

func TestSelectedAuthIndexAcceptsNumber(t *testing.T) {
	id, idx := selectedAuthFromMetadata(map[string]any{"selected_auth_index": float64(3)})
	if id != "" || idx != "3" {
		t.Fatalf("id=%q idx=%q", id, idx)
	}
}

func TestOwnerChangeMarksCacheRebuild(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	body := claudeBody("切号测试", "sys")
	if _, err := handleInterceptAfter(afterRequest(t, "auth-a", "1", http.Header{"X-Claude-Code-Session-Id": []string{"sid-move"}}, body)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	for _, item := range sessions {
		item.PingMissStreak = 1
	}
	mu.Unlock()
	if _, err := handleInterceptAfter(afterRequest(t, "auth-b", "2", http.Header{"X-Claude-Code-Session-Id": []string{"sid-move"}}, body)); err != nil {
		t.Fatal(err)
	}
	got := onlySession(t)
	if got.AuthID != "auth-b" {
		t.Fatalf("owner=%q", got.AuthID)
	}
	if got.CacheRebuildAt.IsZero() || got.PreviousAuthID != "auth-a" {
		t.Fatalf("switch not marked: %+v", got.CacheRebuildAt)
	}
}

func TestUnknownOwnerKeepsExistingOwner(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	body := claudeBody("无元数据", "sys")
	_, _ = handleInterceptAfter(afterRequest(t, "auth-a", "1", http.Header{"X-Claude-Code-Session-Id": []string{"sid-move"}}, body))
	_, _ = handleInterceptAfter(afterRequest(t, "", "", http.Header{"X-Claude-Code-Session-Id": []string{"sid-move"}}, body))
	if got := onlySession(t); got.AuthID != "auth-a" {
		t.Fatalf("owner lost: %q", got.AuthID)
	}
}

func TestInterceptAfterBlocksOnlyBlockModeOverLine(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(usageFor("auth-a", "1", "0.97"))
	recordUsage(usageFor("auth-b", "2", "0.20"))
	withRouting()
	body := claudeBody("停线测试", "sys")

	out := interceptResult(t, mustAfter(t, "auth-a", "1", body))
	if !out.Terminate || out.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("block mode over line should 429: %+v", out)
	}
	if len(listSessions()) != 0 {
		t.Fatal("blocked request must not overwrite the snapshot")
	}
	if interceptResult(t, mustAfter(t, "auth-b", "2", body)).Terminate {
		t.Fatal("account B must pass")
	}
}

func TestInterceptAfterMigrateAndOffDoNotBlock(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(usageFor("auth-a", "1", "0.97"))
	body := claudeBody("迁移测试", "sys")
	for _, mode := range []string{guardModeMigrate, guardModeOff} {
		m := mode
		setAccountSettings("auth-a", accountSettingsPatch{GuardMode: &m})
		if interceptResult(t, mustAfter(t, "auth-a", "1", body)).Terminate {
			t.Fatalf("mode %s must not terminate", mode)
		}
	}
}

func TestInterceptAfterCompactPasses(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(usageFor("auth-a", "1", "0.97"))
	body := claudeBody("This session is being continued from a previous conversation that ran out of context. The conversation is summarized below:", "sys")
	if interceptResult(t, mustAfter(t, "auth-a", "1", body)).Terminate {
		t.Fatal("/compact must pass")
	}
}

func TestInterceptBeforeNeverBlocks(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	rec := usageFor("", "", "0.99")
	recordUsage(rec)
	raw, _ := json.Marshal(pluginapi.RequestInterceptRequest{ToFormat: "claude", Model: "claude-sonnet-5", Body: claudeBody("hi", "sys")})
	resp, err := handleInterceptBefore(raw)
	if err != nil {
		t.Fatal(err)
	}
	if interceptResult(t, resp).Terminate {
		t.Fatal("before-auth does not know the account and must not block")
	}
}

func mustAfter(t *testing.T, authID, authIndex string, body []byte) []byte {
	t.Helper()
	resp, err := handleInterceptAfter(afterRequest(t, authID, authIndex, nil, body))
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// dueOwnedSession seeds a due, enabled session for authID with auto keepalive on.
func dueOwnedSession(t *testing.T, authID, authIndex, text string) string {
	t.Helper()
	headers := http.Header{"Authorization": {"Bearer cpa-key"}, "Anthropic-Beta": {"prompt-caching-2024-07-31"}}
	if _, err := handleInterceptAfter(afterRequest(t, authID, authIndex, headers, claudeBody(text, "sys"))); err != nil {
		t.Fatal(err)
	}
	on := true
	setAccountSettings(authID, accountSettingsPatch{AutoKeepalive: &on})
	mu.Lock()
	defer mu.Unlock()
	for id, item := range sessions {
		if item.AuthID == authID {
			item.Enabled = true
			item.LastSeen = time.Now().Add(-2 * time.Hour)
			return id
		}
	}
	t.Fatal("session not saved")
	return ""
}

func TestKeepalivePinsAuthIDViaModelExecute(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{}
	installFakeHost(t, f)
	mu.Lock()
	hostCaps = hostCapabilities{ModelExecute: true, Probed: true}
	mu.Unlock()
	id := dueOwnedSession(t, "auth-a", "1", "锁号保活")
	if err := pingSessionNow(id); err != nil {
		t.Fatal(err)
	}
	if len(f.execCalls) != 1 {
		t.Fatalf("exec calls=%d", len(f.execCalls))
	}
	req := f.execCalls[0]
	if req.AuthID != "auth-a" || req.Stream {
		t.Fatalf("auth=%q stream=%v", req.AuthID, req.Stream)
	}
	if req.EntryProtocol != "claude" || req.ExitProtocol != "claude" || req.Model == "" {
		t.Fatalf("protocols %q→%q model=%q", req.EntryProtocol, req.ExitProtocol, req.Model)
	}
	if !strings.Contains(string(req.Body), `"max_tokens":1`) || strings.Contains(string(req.Body), `"stream":true`) {
		t.Fatalf("body=%s", req.Body)
	}
	if req.Headers.Get(keepaliveHeaderKey) != keepaliveHeaderVal {
		t.Fatal("keepalive header missing")
	}
	if req.Headers.Get("Authorization") != "" || req.Headers.Get("Anthropic-Beta") == "" {
		t.Fatalf("headers=%v", req.Headers)
	}
}

func TestKeepaliveUpstreamErrorPassesThrough(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{execErr: errors.New(`plugin_error: {"type":"error","error":{"type":"rate_limit_error","message":"exact upstream text"}}`)}
	installFakeHost(t, f)
	mu.Lock()
	hostCaps = hostCapabilities{ModelExecute: true, Probed: true}
	mu.Unlock()
	id := dueOwnedSession(t, "auth-a", "1", "错误透传")
	err := pingSessionNow(id)
	if err == nil || !strings.Contains(err.Error(), "exact upstream text") {
		t.Fatalf("err=%v", err)
	}
}

func TestKeepaliveUnownedSessionIsGated(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	mu.Lock()
	hostCaps = hostCapabilities{ModelExecute: true, Probed: true}
	mu.Unlock()
	upsertSession("claude-opus-5", "claude", "claude", nil, claudeBody("没归属", "sys"))
	id := listSessions()[0].ID
	setSessionEnabled(id, true)
	gate := effectiveKeepalive(id, time.Now())
	if gate.Auto || gate.Manual || gate.Reason == "" {
		t.Fatalf("unowned session must not be kept alive: %+v", gate)
	}
}

func TestPingOnceUsesPerAccountGate(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{}
	installFakeHost(t, f)
	mu.Lock()
	hostCaps = hostCapabilities{ModelExecute: true, Probed: true}
	mu.Unlock()
	dueOwnedSession(t, "auth-a", "1", "额度满的号")
	dueOwnedSession(t, "auth-b", "2", "健康的号")
	rec := usageFor("auth-a", "1", "1.0")
	rec.ResponseHeaders = quotaHeaders("1.0", "rejected")
	recordUsage(rec)
	recordUsage(usageFor("auth-b", "2", "0.10"))
	sent, n, err := pingOnce()
	if err != nil || !sent || n != 1 {
		t.Fatalf("sent=%v n=%d err=%v", sent, n, err)
	}
	if len(f.execCalls) != 1 || f.execCalls[0].AuthID != "auth-b" {
		t.Fatalf("calls=%+v", f.execCalls)
	}
}

func TestPingOnceSkipsAccountWithAutoOff(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	f := &fakeHost{}
	installFakeHost(t, f)
	mu.Lock()
	hostCaps = hostCapabilities{ModelExecute: true, Probed: true}
	mu.Unlock()
	dueOwnedSession(t, "auth-a", "1", "手动号")
	off := false
	setAccountSettings("auth-a", accountSettingsPatch{AutoKeepalive: &off})
	if sent, _, _ := pingOnce(); sent || len(f.execCalls) != 0 {
		t.Fatalf("auto-off account pinged: %d", len(f.execCalls))
	}
}

func managementCall(t *testing.T, q url.Values) pluginapi.ManagementResponse {
	t.Helper()
	raw, _ := json.Marshal(actionRequest(q))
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

func TestBulkEndpointTogglesOnlyThatAccount(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	dueOwnedSession(t, "auth-a", "1", "A 会话")
	dueOwnedSession(t, "auth-b", "2", "B 会话")
	out := managementCall(t, url.Values{"bulk": {"auth-a"}, "on": {"0"}})
	if out.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", out.StatusCode)
	}
	for _, item := range listSessions() {
		want := item.AuthID == "auth-b"
		if item.Enabled != want {
			t.Fatalf("%s enabled=%v", item.AuthID, item.Enabled)
		}
	}
}

func TestAccountSettingsEndpoint(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	recordUsage(usageFor("auth-a", "1", "0.10"))
	managementCall(t, url.Values{"account": {"auth-a"}, "acc_stop": {"80"}, "acc_guard": {"migrate"}, "acc_auto": {"1"}})
	got := resolvedAccountSettingsFor("auth-a")
	if got.StopPercent != 80 || got.GuardMode != guardModeMigrate || !got.AutoKeepalive {
		t.Fatalf("settings=%+v", got)
	}
	managementCall(t, url.Values{"account": {"auth-zzz"}, "acc_stop": {"70"}})
	mu.Lock()
	_, made := settingsState.Accounts["auth-zzz"]
	mu.Unlock()
	if made {
		t.Fatal("unknown account must not get a settings block")
	}
}
