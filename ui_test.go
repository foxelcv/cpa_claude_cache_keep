package main

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func sectionFor(t *testing.T, html, key string) string {
	t.Helper()
	i := strings.Index(html, `data-key="`+key+`"`)
	if i < 0 {
		t.Fatalf("no section for %s", key)
	}
	start := strings.LastIndex(html[:i], "<section")
	end := strings.Index(html[i:], "</section>")
	return html[start : i+end]
}

func TestUIGroupsSessionsByAccountAndOrdersAtLineFirst(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	hostCaps = hostCapabilities{ModelExecute: true, RoutingPolicy: true}
	ownedSession(t, "auth-a", "甲号的会话")
	ownedSession(t, "auth-b", "乙号的会话")
	recordUsage(usageFor("auth-a", "1", "0.30"))
	recordUsage(usageFor("auth-b", "2", "0.97"))
	html := renderStatusHTML()
	a, b := sectionFor(t, html, "auth-a"), sectionFor(t, html, "auth-b")
	if !strings.Contains(a, "甲号的会话") || strings.Contains(a, "乙号的会话") {
		t.Fatal("account A card must hold only its own session")
	}
	if !strings.Contains(b, "乙号的会话") || !strings.Contains(b, "到线") {
		t.Fatal("account B should be at line and hold its session")
	}
	if strings.Index(html, `data-key="auth-b"`) > strings.Index(html, `data-key="auth-a"`) {
		t.Fatal("at-line account should be listed first")
	}
	if !strings.Contains(a, "5 小时用量 30%") {
		t.Fatalf("missing per-account 5h meter: %s", a)
	}
}

func TestUIExhaustedCollapsedAndBulkDisabled(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	hostCaps = hostCapabilities{ModelExecute: true, RoutingPolicy: true}
	ownedSession(t, "auth-x", "用尽号会话")
	rec := usageFor("auth-x", "1", "1.0")
	rec.ResponseHeaders = quotaHeaders("1.0", "rejected")
	recordUsage(rec)
	sec := sectionFor(t, renderStatusHTML(), "auth-x")
	if !strings.Contains(sec, `data-default-collapsed="1"`) || !strings.Contains(sec, "collapsed") {
		t.Fatal("exhausted card should start collapsed")
	}
	if !regexp.MustCompile(`<button class="btn sm" type="button" disabled title="[^"]*刷新后再开[^"]*">全部开启保活`).MatchString(sec) {
		t.Fatalf("bulk-on should be disabled with reason: %s", sec)
	}
	if strings.Contains(sec, `data-act="bulk" data-on="1"`) {
		t.Fatal("exhausted account must not offer enabled bulk-on")
	}
}

func TestUIAccountSettingsFormAndReset(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	hostCaps = hostCapabilities{ModelExecute: true, RoutingPolicy: true}
	ownedSession(t, "auth-a", "设置测试")
	sec := sectionFor(t, renderStatusHTML(), "auth-a")
	if !strings.Contains(sec, "继承默认值") {
		t.Fatal("fresh account should inherit defaults")
	}
	managementCall(t, url.Values{"account": {"auth-a"}, "acc_stop": {"80"}, "acc_guard": {"migrate"}})
	sec = sectionFor(t, renderStatusHTML(), "auth-a")
	if !strings.Contains(sec, `value="80"`) || !strings.Contains(sec, `value="migrate" checked`) || !strings.Contains(sec, "恢复默认") {
		t.Fatalf("form should reflect overrides: %s", sec)
	}
	managementCall(t, url.Values{"account": {"auth-a"}, "acc_reset": {"1"}})
	if got := resolvedAccountSettingsFor("auth-a"); got.StopPercent != 95 || got.GuardMode != guardModeBlock {
		t.Fatalf("reset should restore defaults: %+v", got)
	}
}

func TestUIDefaultsEndpoint(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	managementCall(t, url.Values{"def_stop": {"88"}, "def_guard": {"off"}, "def_auto": {"1"}})
	got := resolvedAccountSettingsFor("auth-new")
	if got.StopPercent != 88 || got.GuardMode != guardModeOff || !got.AutoKeepalive {
		t.Fatalf("defaults not applied: %+v", got)
	}
	if !strings.Contains(renderStatusHTML(), `value="88"`) {
		t.Fatal("defaults form should show new stop")
	}
}

func TestUIPingReasonWhenAutoOff(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	hostCaps = hostCapabilities{ModelExecute: true, RoutingPolicy: true}
	id := ownedSession(t, "auth-a", "手动号")
	setSessionEnabled(id, true)
	sec := sectionFor(t, renderStatusHTML(), "auth-a")
	if !strings.Contains(sec, "手动") {
		t.Fatalf("auto-off account should show manual state: %s", sec)
	}
	if strings.Contains(sec, `data-act="ping" disabled`) {
		t.Fatal("manual ping must stay available when auto is off")
	}
}

func TestUIMigratedChipClearsOnHit(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	hostCaps = hostCapabilities{ModelExecute: true, RoutingPolicy: true}
	recordUsage(usageFor("auth-a", "1", "0.20"))
	id := ownedSession(t, "auth-b", "迁移会话")
	mu.Lock()
	sessions[id].PreviousAuthID = "auth-a"
	sessions[id].CacheRebuildAt = sessions[id].LastSeen
	mu.Unlock()
	if !strings.Contains(renderStatusHTML(), "已迁移自") {
		t.Fatal("missing migrated chip")
	}
	mu.Lock()
	applyKeepaliveCacheResult(sessions[id], 5000, 0)
	hits := sessions[id].PingHits
	rebuilt := sessions[id].CacheRebuildAt.IsZero()
	mu.Unlock()
	if hits != 1 || !rebuilt {
		t.Fatalf("hit should count and clear rebuild: hits=%d cleared=%v", hits, rebuilt)
	}
	if strings.Contains(renderStatusHTML(), "已迁移自") {
		t.Fatal("chip should clear after first hit")
	}
}

func TestUIThemeAndNoGetLinks(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	id := ownedSession(t, "auth-a", "<script>alert(1)</script>")
	_ = id
	html := renderStatusHTML()
	for _, want := range []string{"cli-proxy-theme", "cpa:theme", "prefers-color-scheme", `[data-theme="dark"]`} {
		if !strings.Contains(html, want) {
			t.Fatalf("theme handling missing %q", want)
		}
	}
	if strings.Contains(html, `href="?toggle=`) || strings.Contains(html, `href="?forget=`) {
		t.Fatal("writes must not be plain GET links")
	}
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Fatal("session title must be escaped")
	}
}
