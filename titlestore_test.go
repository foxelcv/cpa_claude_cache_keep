package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// simulateRestart drops everything held in memory, as a CPA restart does,
// but keeps the title file.
func simulateRestart(t *testing.T, path string) {
	t.Helper()
	resetSessionsForTest()
	titlesPath = path
	mu.Lock()
	savedTitles = loadSavedTitles()
	mu.Unlock()
}

func TestTitlesSurviveRestart(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	path := filepath.Join(t.TempDir(), defaultTitlesFile)
	titlesPath = path

	mainTurn("sid-r1", "第一句")
	applyAITitle("sid-r1", "排查页面加载", time.Now())
	mainTurn("sid-r2", "另一个会话")
	renameSession(listSessionByTitle(t, "另一个会话").ID, "我起的名字")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("title file not written: %v", err)
	}

	simulateRestart(t, path)
	// The long-running session comes back without a new naming request.
	mainTurn("sid-r1", "第一句")
	mainTurn("sid-r2", "另一个会话")
	if s := listSessionByTitle(t, "排查页面加载"); s.AITitle != "排查页面加载" {
		t.Fatalf("AI title lost: %+v", s)
	}
	if title, src := listSessionByTitle(t, "我起的名字").displayTitle(); src != "custom" || title != "我起的名字" {
		t.Fatalf("custom name lost: %q %s", title, src)
	}

	// Clearing the custom name is saved too.
	renameSession(listSessionByTitle(t, "我起的名字").ID, "")
	simulateRestart(t, path)
	mainTurn("sid-r2", "另一个会话")
	if title, src := listSessions()[0].displayTitle(); src == "custom" || title != "另一个会话" {
		t.Fatalf("cleared name came back: %q %s", title, src)
	}
}

func TestTitleBeforeSessionIsSavedForRestart(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	path := filepath.Join(t.TempDir(), defaultTitlesFile)
	titlesPath = path
	applyAITitle("sid-p", "早到的标题", time.Now())
	simulateRestart(t, path)
	mainTurn("sid-p", "你好呀")
	if got := listSessions()[0].AITitle; got != "早到的标题" {
		t.Fatalf("got %q", got)
	}
}

func TestBrokenTitleFileIsIgnored(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	path := filepath.Join(t.TempDir(), defaultTitlesFile)
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	titlesPath = path
	if got := loadSavedTitles(); len(got) != 0 {
		t.Fatalf("broken file should load nothing: %v", got)
	}
}

func TestSavedTitlesArePruned(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	now := time.Now()
	mu.Lock()
	savedTitles["old"] = savedTitle{AI: "x", At: now.Add(-titleStoreMaxAge - time.Hour)}
	for i := 0; i < titleStoreMax+5; i++ {
		savedTitles[strings.Repeat("k", 1)+string(rune('a'+i%26))+time.Duration(i).String()] = savedTitle{AI: "t", At: now.Add(time.Duration(i) * time.Second)}
	}
	pruneSavedTitlesLocked(now.Add(time.Hour))
	n := len(savedTitles)
	_, oldKept := savedTitles["old"]
	mu.Unlock()
	if n != titleStoreMax || oldKept {
		t.Fatalf("n=%d oldKept=%v", n, oldKept)
	}
}

func TestSessionLabelSkipsSystemReminders(t *testing.T) {
	body := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"<system-reminder>\nAttribution for git commits ...\n</system-reminder>"},` +
		`{"type":"text","text":"<system-reminder>Codebase and user instructions</system-reminder>"},` +
		`{"type":"text","text":"帮我查一下页面为什么加载慢"}]}]}`)
	if got := sessionLabel(body); got != "帮我查一下页面为什么加载慢" {
		t.Fatalf("label=%q", got)
	}
	inline := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"<system-reminder>ctx</system-reminder>\n修一下登录"}]}`)
	if got := sessionLabel(inline); got != "修一下登录" {
		t.Fatalf("inline label=%q", got)
	}
	// Reminders in the first turn and the prompt in the next user turn.
	split := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"<system-reminder>ctx</system-reminder>"},{"role":"assistant","content":"ok"},{"role":"user","content":"真正的问题"}]}`)
	if got := sessionLabel(split); got != "真正的问题" {
		t.Fatalf("split label=%q", got)
	}
	// Only reminders: keep the old fallback rather than an empty name.
	only := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":"<system-reminder>ctx</system-reminder>"}]}`)
	if got := sessionLabel(only); got == "" || got == "未命名对话" {
		t.Fatalf("only-reminder label=%q", got)
	}
}

func TestSessionLabelAfterLongReminder(t *testing.T) {
	long := strings.Repeat("规则", 9000)
	body := []byte(`{"model":"claude-opus-5","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"<system-reminder>` + long + `</system-reminder>"},` +
		`{"type":"text","text":"第一句真正的话"}]},{"role":"assistant","content":"ok"},{"role":"user","content":"第二句"}]}`)
	if got := sessionLabel(body); got != "第一句真正的话" {
		t.Fatalf("label=%q", got)
	}
}

func listSessionByTitle(t *testing.T, title string) session {
	t.Helper()
	for _, s := range listSessions() {
		if got, _ := s.displayTitle(); got == title {
			return s
		}
	}
	t.Fatalf("no session titled %q in %d sessions", title, len(listSessions()))
	return session{}
}
