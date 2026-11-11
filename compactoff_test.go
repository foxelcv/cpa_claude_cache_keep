package main

import (
	"fmt"
	"net/http"
	"testing"
)

func compactTurns(summary string, turns int) []byte {
	msgs := fmt.Sprintf(`{"role":"user","content":[{"type":"text","text":%q},{"type":"text","text":"<system-reminder>ctx</system-reminder>"}]}`, summary)
	for i := 0; i < turns; i++ {
		msgs += fmt.Sprintf(`,{"role":"assistant","content":"ok"},{"role":"user","content":"turn %d"}`, i)
	}
	return []byte(`{"model":"claude-opus-5","max_tokens":16000,"messages":[` + msgs + `],"system":[{"type":"text","text":"sys"}]}`)
}

func soleSession(t *testing.T) session {
	t.Helper()
	got := listSessions()
	if len(got) != 1 {
		t.Fatalf("want 1 session, got %d", len(got))
	}
	return got[0]
}

func TestCompactTurnsKeepaliveOff(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	h := http.Header{"X-Claude-Code-Session-Id": []string{"sess-compact-off"}}
	upsertSession("claude-opus-5", "claude", "claude", h, claudeBody("写插件", "sys"))
	id := soleSession(t).ID
	setSessionEnabled(id, true)

	// Ordinary follow-up turns leave keepalive on.
	upsertSession("claude-opus-5", "claude", "claude", h, claudeBody("写插件", "sys"))
	if !soleSession(t).Enabled {
		t.Fatal("normal turn must not turn keepalive off")
	}

	sum1 := "This session is being continued from a previous conversation that ran out of context. The conversation is summarized below:\n- first"
	upsertSession("claude-opus-5", "claude", "claude", h, compactTurns(sum1, 0))
	s := soleSession(t)
	if s.Enabled || s.CompactOffAt.IsZero() {
		t.Fatalf("first post-compact turn must turn keepalive off: %+v", s.Enabled)
	}

	// User re-enables; later turns on the same summary keep it on.
	setSessionEnabled(id, true)
	if !soleSession(t).CompactOffAt.IsZero() {
		t.Fatal("re-enable must clear the compact note")
	}
	upsertSession("claude-opus-5", "claude", "claude", h, compactTurns(sum1, 2))
	if !soleSession(t).Enabled {
		t.Fatal("same compact summary must not turn keepalive off again")
	}

	// A second compaction turns it off again.
	sum2 := "This session is being continued from a previous conversation that ran out of context. The conversation is summarized below:\n- second"
	upsertSession("claude-opus-5", "claude", "claude", h, compactTurns(sum2, 0))
	if soleSession(t).Enabled {
		t.Fatal("second compaction must turn keepalive off")
	}
}

func TestCompactFirstSeenStaysOffQuietly(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	h := http.Header{"X-Claude-Code-Session-Id": []string{"sess-compact-new"}}
	sum := "This session is being continued from a previous conversation that ran out of context. The conversation is summarized below:\n- x"
	upsertSession("claude-opus-5", "claude", "claude", h, compactTurns(sum, 1))
	id := soleSession(t).ID
	setSessionEnabled(id, true)
	upsertSession("claude-opus-5", "claude", "claude", h, compactTurns(sum, 2))
	if !soleSession(t).Enabled {
		t.Fatal("a session first seen after compact must keep a manual enable")
	}
}
