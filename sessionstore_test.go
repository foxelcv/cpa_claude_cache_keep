package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sidHeader(sid string) http.Header {
	return http.Header{"X-Claude-Code-Session-Id": []string{sid}, "Authorization": []string{"Bearer sk-client"}, "X-Api-Key": []string{"sk-client"}}
}

// restartWith simulates a CPA restart: memory is cleared, the directory is kept.
func restartWith(t *testing.T, dir string) {
	t.Helper()
	resetSessionsForTest()
	sessionsDir = dir
}

func freshStore(t *testing.T) string {
	t.Helper()
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	dir := filepath.Join(t.TempDir(), defaultSessionsDir)
	sessionsDir = dir
	loadSavedSessions(time.Now())
	return dir
}

func TestSessionsSurviveRestart(t *testing.T) {
	dir := freshStore(t)
	body := claudeBody("持久化测试", "sys")
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-1"), body, "auth-a", "1")
	id := listSessions()[0].ID
	setSessionEnabled(id, true)
	renameSession(id, "我的会话")
	flushSessions(false)

	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("dir perm: %v %v", err, info)
	}
	idx, _ := os.ReadFile(filepath.Join(dir, sessionsIndexFile))
	if strings.Contains(string(idx), "sk-client") || strings.Contains(string(idx), "Authorization") {
		t.Fatal("client credentials must never be written")
	}
	if strings.Contains(string(idx), "持久化测试") {
		t.Fatal("bodies belong in the gzip files, not the index")
	}

	restartWith(t, dir)
	if n := loadSavedSessions(time.Now()); n != 1 {
		t.Fatalf("restored %d", n)
	}
	got := onlySession(t)
	if got.ID != id || !got.Enabled || got.AuthID != "auth-a" || got.Label != "我的会话" || string(got.Body) != string(body) {
		t.Fatalf("restored wrong: %+v", got)
	}
	if !got.ColdAt.IsZero() {
		t.Fatal("a quick restart keeps the session warm")
	}
	if got.Headers.Get("Authorization") != "" || got.Headers.Get("X-Claude-Code-Session-Id") != "sid-1" {
		t.Fatalf("headers: %v", got.Headers)
	}
}

func TestRestoreMarksExpiredCacheCold(t *testing.T) {
	dir := freshStore(t)
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-cold"), claudeBody("冷会话", "sys"), "auth-a", "1")
	id := listSessions()[0].ID
	setSessionEnabled(id, true)
	mu.Lock()
	sessions[id].LastSeen = time.Now().Add(-90 * time.Minute) // 1h cache gone
	mu.Unlock()
	flushSessions(true)

	restartWith(t, dir)
	loadSavedSessions(time.Now())
	got := onlySession(t)
	if got.ColdAt.IsZero() || !got.Enabled {
		t.Fatalf("expired cache must restore checked but cold: %+v", got.ColdAt)
	}
	if due := dueSnapshots(time.Now(), 40*time.Minute); len(due) != 0 {
		t.Fatal("a cold session must not be auto-pinged")
	}
	// The next real turn warms it again.
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-cold"), claudeBody("冷会话", "sys"), "auth-a", "1")
	if got := onlySession(t); !got.ColdAt.IsZero() {
		t.Fatal("a real turn must clear the cold mark")
	}
}

func TestRestoreWarmPastIntervalPingsAtOnce(t *testing.T) {
	dir := freshStore(t)
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-warm"), claudeBody("温会话", "sys"), "auth-a", "1")
	id := listSessions()[0].ID
	setSessionEnabled(id, true)
	mu.Lock()
	sessions[id].LastSeen = time.Now().Add(-45 * time.Minute) // past 40 min, inside 1h
	mu.Unlock()
	flushSessions(true)
	restartWith(t, dir)
	loadSavedSessions(time.Now())
	if due := dueSnapshots(time.Now(), 40*time.Minute); len(due) != 1 {
		t.Fatal("a warm session that missed its slot during the restart should ping now")
	}
}

func TestShortCacheRestoresCold(t *testing.T) {
	dir := freshStore(t)
	body := []byte(`{"model":"claude-opus-5","max_tokens":100,"messages":[{"role":"user","content":"五分钟"},{"role":"assistant","content":"ok"}],"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}]}`)
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-5m"), body, "auth-a", "1")
	setSessionEnabled(listSessions()[0].ID, true)
	mu.Lock()
	for _, s := range sessions {
		s.LastSeen = time.Now().Add(-4 * time.Minute)
	}
	mu.Unlock()
	flushSessions(true)
	restartWith(t, dir)
	loadSavedSessions(time.Now())
	if onlySession(t).ColdAt.IsZero() {
		t.Fatal("a 5m cache 4 minutes old is treated as gone")
	}
}

func TestRetentionDropsOldSessions(t *testing.T) {
	dir := freshStore(t)
	for i, sid := range []string{"sid-old", "sid-new"} {
		upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader(sid), claudeBody("保留"+sid, "sys"), "auth-a", "1")
		_ = i
	}
	mu.Lock()
	for _, s := range sessions {
		s.Enabled = true
		if strings.Contains(string(s.Body), "sid-old") {
			s.LastSeen = time.Now().Add(-73 * time.Hour)
		}
	}
	mu.Unlock()
	flushSessions(true)
	restartWith(t, dir)
	loadSavedSessions(time.Now())
	list := listSessions()
	if len(list) != 1 || !strings.Contains(string(list[0].Body), "sid-new") {
		t.Fatalf("retention: %d sessions", len(list))
	}
	flushSessions(true)
	entries, _ := os.ReadDir(dir)
	bodies := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".body.gz") {
			bodies++
		}
	}
	if bodies != 1 {
		t.Fatalf("stale body files left: %d", bodies)
	}
}

func TestRetentionIsConfigurable(t *testing.T) {
	c := parseConfig([]byte("session_retention_hours: 24\n"))
	if c.SessionRetentionHours != 24 || c.MaxSessions != 30 || c.IdleEvictMinutes != 0 {
		t.Fatalf("cfg %+v", c)
	}
	if d := parseConfig(nil); d.SessionRetentionHours != 72 {
		t.Fatalf("default retention %d", d.SessionRetentionHours)
	}
	if d := parseConfig([]byte("max_sessions: 500\n")); d.MaxSessions != maxSessionsCap {
		t.Fatalf("cap %d", d.MaxSessions)
	}
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	cfg.SessionRetentionHours = 1
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-x"), claudeBody("x", "sys"), "auth-a", "1")
	mu.Lock()
	for _, s := range sessions {
		s.LastSeen = time.Now().Add(-2 * time.Hour)
	}
	pruneExpiredLocked(time.Now())
	n := len(sessions)
	mu.Unlock()
	if n != 0 {
		t.Fatal("1h retention must drop a 2h-old session")
	}
}

func TestUncheckedSessionsKeptForRetention(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-u"), claudeBody("未勾选", "sys"), "auth-a", "1")
	mu.Lock()
	for _, s := range sessions {
		s.LastSeen = time.Now().Add(-10 * time.Hour)
	}
	evictSessionsLocked(time.Now(), cfg.MaxSessions)
	n := len(sessions)
	mu.Unlock()
	if n != 1 {
		t.Fatal("unchecked sessions stay for the retention, not 3 hours")
	}
}

func TestCompactOffSurvivesRestart(t *testing.T) {
	dir := freshStore(t)
	h := sidHeader("sid-c")
	upsertSessionOwned("claude-opus-5", "claude", "claude", h, claudeBody("压缩", "sys"), "auth-a", "1")
	id := listSessions()[0].ID
	setSessionEnabled(id, true)
	compactSessionOff("sid-c", "", time.Now())
	mu.Lock()
	sessions[id].PingExpensive = true
	mu.Unlock()
	flushSessions(false)
	restartWith(t, dir)
	loadSavedSessions(time.Now())
	got := onlySession(t)
	if got.Enabled || got.CompactOffAt.IsZero() || !got.PingExpensive {
		t.Fatalf("compact-off / paused state lost: %+v", got)
	}
}

func TestProbesOnTwoAccountsAreNotAMigration(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	probe := []byte(`{"model":"claude-haiku-4-5","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`)
	upsertSessionOwned("claude-haiku-4-5", "claude", "claude", nil, probe, "auth-a", "1")
	upsertSessionOwned("claude-haiku-4-5", "claude", "claude", nil, probe, "auth-b", "2")
	list := listSessions()
	if len(list) != 2 {
		t.Fatalf("same probe on two accounts must be two rows, got %d", len(list))
	}
	for _, s := range list {
		if !s.CacheRebuildAt.IsZero() || s.PreviousAuthID != "" {
			t.Fatalf("probe marked as migrated: %+v", s)
		}
		if !s.Probe {
			t.Fatal("one-shot request should be a probe")
		}
	}
	html := renderStatusHTML()
	if strings.Contains(html, "迁到") {
		t.Fatal("no migration chip for probes")
	}
	if !strings.Contains(html, `data-filter="probe"`) {
		t.Fatal("probes need their own filter")
	}
}

func TestRealTurnIsNotAProbe(t *testing.T) {
	if isProbeBody(claudeBody("任务", "You are Claude Code")) {
		t.Fatal("a turn with a system prompt is not a probe")
	}
}

func TestProbesEvictedFirst(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	cfg.MaxSessions = 2
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-r1"), claudeBody("真会话一", "sys"), "auth-a", "1")
	upsertSessionOwned("claude-haiku-4-5", "claude", "claude", nil, []byte(`{"model":"claude-haiku-4-5","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`), "auth-a", "1")
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-r2"), claudeBody("真会话二", "sys"), "auth-a", "1")
	for _, s := range listSessions() {
		if s.Probe {
			t.Fatal("the probe should be evicted before a real session")
		}
	}
}

func TestRealTurnCacheReadClearsRebuildChip(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	h := sidHeader("sid-mv")
	upsertSessionOwned("claude-opus-5", "claude", "claude", h, claudeBody("迁移", "sys"), "auth-a", "1")
	upsertSessionOwned("claude-opus-5", "claude", "claude", h, claudeBody("迁移", "sys"), "auth-b", "2")
	got := onlySession(t)
	if got.CacheRebuildAt.IsZero() {
		t.Fatal("a real session moving accounts is still marked")
	}
	if !strings.Contains(renderStatusHTML(), "迁到") {
		t.Fatal("chip should name both accounts")
	}
	clearCacheRebuild(got.ID)
	if !onlySession(t).CacheRebuildAt.IsZero() {
		t.Fatal("chip must clear on a real cache hit")
	}
}

func TestOrphanOwnerDropped(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-o"), claudeBody("孤儿", "sys"), "auth-gone", "9")
	mu.Lock()
	dropOrphanOwnersLocked(map[string]bool{"auth-a": true})
	mu.Unlock()
	if got := onlySession(t); got.AuthID != "" {
		t.Fatal("owner of a removed account must be cleared")
	}
	if err := pingSession(onlySession(t), 1); err == nil {
		t.Fatal("an unowned session must not ping")
	}
}

func TestFlushBeforeLoadNeverClobbers(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	dir := filepath.Join(t.TempDir(), defaultSessionsDir)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, sessionsIndexFile), []byte(`{"version":1,"sessions":[]}`), 0o600)
	sessionsDir = dir
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-z"), claudeBody("z", "sys"), "auth-a", "1")
	flushSessions(true)
	raw, _ := os.ReadFile(filepath.Join(dir, sessionsIndexFile))
	if strings.Contains(string(raw), "auth-a") {
		t.Fatal("flush must wait for the restore")
	}
}

func TestOnlyChangedBodiesRewritten(t *testing.T) {
	dir := freshStore(t)
	upsertSessionOwned("claude-opus-5", "claude", "claude", sidHeader("sid-b"), claudeBody("b", "sys"), "auth-a", "1")
	flushSessions(false)
	id := listSessions()[0].ID
	path := filepath.Join(dir, id+".body.gz")
	st1, _ := os.Stat(path)
	time.Sleep(20 * time.Millisecond)
	recordSessionPing(id, time.Now(), nil) // metadata only
	flushSessions(false)
	st2, _ := os.Stat(path)
	if !st1.ModTime().Equal(st2.ModTime()) {
		t.Fatal("an unchanged body must not be rewritten")
	}
	if st2.Mode().Perm() != 0o600 {
		t.Fatalf("body perm %v", st2.Mode().Perm())
	}
}
