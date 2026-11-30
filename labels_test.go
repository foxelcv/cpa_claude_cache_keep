package main

import "testing"

func TestSessionLabelSkipsClaudeCodeWrappers(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"local command then prompt", `{"messages":[` +
			`{"role":"user","content":"<local-command-caveat>The command below was run directly in Claude Code, not sent to you as a request.</local-command-caveat>"},` +
			`{"role":"user","content":"<command-name>/config</command-name>\n<command-message>config</command-message>\n<command-args></command-args>"},` +
			`{"role":"user","content":"<local-command-stdout>Config dialog dismissed</local-command-stdout>"},` +
			`{"role":"user","content":[{"type":"text","text":"<system-reminder>x</system-reminder>"},{"type":"text","text":"修复订单同步"}]}]}`, "修复订单同步"},
		{"only a slash command", `{"messages":[` +
			`{"role":"user","content":"<local-command-caveat>Caveat</local-command-caveat>"},` +
			`{"role":"user","content":"<command-name>/model</command-name><command-args>opus</command-args>"}]}`, "/model"},
		{"claude.md block", `{"messages":[{"role":"user","content":[` +
			`{"type":"text","text":"The following is the user's CLAUDE.md content. Follow it."},` +
			`{"type":"text","text":"看下为什么没回复"}]}]}`, "看下为什么没回复"},
		{"continuation with later prompt", `{"messages":[` +
			`{"role":"user","content":"This session is being continued from a previous conversation that ran out of context. Summary:\n1. Primary Request and Intent:\n   - 给千牛加多店铺切换\n2. Key"},` +
			`{"role":"assistant","content":"ok"},` +
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"done"}]},` +
			`{"role":"user","content":"再加一个导出按钮"}]}`, "再加一个导出按钮"},
		{"continuation only", `{"messages":[` +
			`{"role":"user","content":"This session is being continued from a previous conversation that ran out of context. The summary below covers the earlier portion.\n\nSummary:\n1. **Primary Request and Intent:**\n   - **给千牛加多店铺切换**\n2. Key"}]}`, "续接：给千牛加多店铺切换"},
	}
	for _, c := range cases {
		if got := sessionLabel([]byte(c.body)); got != c.want {
			t.Errorf("%s: label=%q want %q", c.name, got, c.want)
		}
	}
}

func TestWrapperLabelIsReplacedAfterCompact(t *testing.T) {
	for _, l := range []string{"<local-command-caveat>The command below wa…", "The following is the user's CLAU…", "This session is being continued from a pre…"} {
		if !isWrapperLabel(l) {
			t.Errorf("%q not seen as wrapper", l)
		}
	}
	if isWrapperLabel("修复订单同步") {
		t.Error("real label seen as wrapper")
	}
}
