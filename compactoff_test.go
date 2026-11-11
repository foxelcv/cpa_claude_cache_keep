package main

import (
	"fmt"
	"net/http"
	"testing"
)

func soleSession(t *testing.T) session {
	t.Helper()
	got := listSessions()
	if len(got) != 1 {
		t.Fatalf("want 1 session, got %d", len(got))
	}
	return got[0]
}

// summaryRequest mimics Claude Code's compact request: the chat so far plus
// a last user turn holding reminder blocks and then the summary prompt.
func summaryRequest(firstUser, intro, block string) []byte {
	prompt := "CRITICAL: Respond with TEXT ONLY. Do NOT call any tools.\n- Do NOT use Read, Bash.\n\n" + intro + "\n\nWrap it in " + block + "."
	return []byte(fmt.Sprintf(`{"model":"claude-opus-5","max_tokens":20000,"messages":[{"role":"user","content":%q},{"role":"assistant","content":"ok"},{"role":"user","content":[{"type":"text","text":"<system-reminder>ctx</system-reminder>"},{"type":"text","text":%q}]}],"system":[{"type":"text","text":"sys"}]}`,
		firstUser, prompt))
}

func TestCompactRequestTurnsKeepaliveOffAtOnce(t *testing.T) {
	variants := []struct{ intro, block string }{
		{"Your task is to create a detailed summary of the conversation so far, paying close attention to the user's explicit requests.", "an <analysis> block followed by a <summary> block"},
		{"Your task is to create a detailed summary of this conversation. This summary will be placed at the start of a continuing session.", "a <summary> block"},
		{"Your task is to create a detailed summary of the RECENT portion of the conversation — the messages that follow earlier retained context.", "an <analysis> block followed by a <summary> block"},
	}
	for i, v := range variants {
		resetSessionsForTest()
		h := http.Header{"X-Claude-Code-Session-Id": []string{fmt.Sprintf("sess-compact-%d", i)}}
		first := claudeBody("写插件", "sys")
		upsertSession("claude-opus-5", "claude", "claude", h, first)
		id := soleSession(t).ID
		setSessionEnabled(id, true)

		req := summaryRequest("写插件", v.intro, v.block)
		if !isCompactRequest(h, req) {
			t.Fatalf("variant %d: compact request not recognised", i)
		}
		upsertSession("claude-opus-5", "claude", "claude", h, req)
		s := soleSession(t)
		if s.Enabled || s.CompactOffAt.IsZero() {
			t.Fatalf("variant %d: compact request must turn keepalive off with no later turn", i)
		}
		if string(s.Body) != string(first) {
			t.Fatalf("variant %d: compact request must not replace the keepalive snapshot", i)
		}

		// Re-enable sticks across later post-compact turns.
		setSessionEnabled(id, true)
		if !soleSession(t).CompactOffAt.IsZero() {
			t.Fatalf("variant %d: re-enable must clear the compact note", i)
		}
		upsertSession("claude-opus-5", "claude", "claude", h, claudeBody("This session is being continued from a previous conversation that ran out of context. The conversation is summarized below:\n- x", "sys"))
		if !soleSession(t).Enabled {
			t.Fatalf("variant %d: turns after a compact must not turn keepalive off again", i)
		}
	}
	resetSessionsForTest()
}

func TestCompactRequestWithoutSessionIDUsesContentKey(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	upsertSession("claude-opus-5", "claude", "claude", nil, claudeBody("写插件", "sys"))
	setSessionEnabled(soleSession(t).ID, true)
	req := summaryRequest("写插件", "Your task is to create a detailed summary of the conversation so far.", "a <summary> block")
	upsertSession("claude-opus-5", "claude", "claude", nil, req)
	if soleSession(t).Enabled {
		t.Fatal("compact without session id must still find the chat by content")
	}
}

func TestCompactRequestForUnknownSessionCreatesNothing(t *testing.T) {
	resetSessionsForTest()
	t.Cleanup(resetSessionsForTest)
	h := http.Header{"X-Claude-Code-Session-Id": []string{"sess-unknown"}}
	upsertSession("claude-opus-5", "claude", "claude", h, summaryRequest("写插件", "Your task is to create a detailed summary of the conversation so far.", "a <summary> block"))
	if n := len(listSessions()); n != 0 {
		t.Fatalf("compact request must not create a session, got %d", n)
	}
}

func TestTalkingAboutCompactIsNotCompact(t *testing.T) {
	body := claudeBody("how do I write a prompt that says create a detailed summary with a <summary> block?", "sys")
	if isCompactSummaryBody(body) {
		t.Fatal("a normal chat about summaries must not count as compact")
	}
}
