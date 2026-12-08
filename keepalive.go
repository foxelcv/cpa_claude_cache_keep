package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"gopkg.in/yaml.v3"
)

type bodyInfo struct {
	HasMaxTokens      bool
	Stream            bool
	MessageCount      int
	CacheControlCount int
	CacheTTL          string
	FirstUser         string
}

type pluginConfig struct {
	IntervalMinutes  int `yaml:"interval_minutes"`
	MaxTokens        int `yaml:"max_tokens"`
	MaxSessions      int `yaml:"max_sessions"`
	IdleEvictMinutes int `yaml:"idle_evict_minutes"`
	// SessionRetentionHours drops any session whose last real chat is
	// older than this, checked or not. 0 keeps them until replaced.
	SessionRetentionHours int    `yaml:"session_retention_hours"`
	WindowMinutes         int    `yaml:"window_minutes"`
	ReservePercent        int    `yaml:"reserve_percent"`
	StopPercent           int    `yaml:"stop_percent"`
	FiveHourBudget        int64  `yaml:"five_hour_budget"`
	GuardChat             *bool  `yaml:"guard_chat"`
	MessagesURL           string `yaml:"messages_url"`
	DiagLog               *bool  `yaml:"diag_log"`
}

const (
	defaultMaxSessions = 30
	maxSessionsCap     = 100
)

func defaultConfig() pluginConfig {
	return pluginConfig{IntervalMinutes: 50, MaxTokens: 1, MaxSessions: defaultMaxSessions, IdleEvictMinutes: 0, SessionRetentionHours: defaultRetentionHours, WindowMinutes: defaultWindowMin, ReservePercent: defaultReservePct, MessagesURL: defaultMessagesURL}
}

func parseConfig(raw []byte) pluginConfig {
	cfg := defaultConfig()
	if len(raw) == 0 {
		return cfg
	}
	_ = yaml.Unmarshal(raw, &cfg)
	if cfg.IntervalMinutes <= 0 {
		cfg.IntervalMinutes = 50
	}
	if cfg.MaxTokens < 0 {
		cfg.MaxTokens = 1
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = defaultMaxSessions
	}
	if cfg.MaxSessions > maxSessionsCap {
		cfg.MaxSessions = maxSessionsCap
	}
	if cfg.IdleEvictMinutes < 0 {
		cfg.IdleEvictMinutes = 0
	}
	if cfg.SessionRetentionHours < 0 {
		cfg.SessionRetentionHours = defaultRetentionHours
	}
	if cfg.WindowMinutes <= 0 {
		cfg.WindowMinutes = defaultWindowMin
	}
	if cfg.WindowMinutes > 24*60 {
		cfg.WindowMinutes = 24 * 60
	}
	if cfg.StopPercent > 0 {
		cfg.ReservePercent = 100 - clampStopPercent(cfg.StopPercent)
	}
	if cfg.ReservePercent <= 0 {
		cfg.ReservePercent = defaultReservePct
	}
	if cfg.ReservePercent > 40 {
		cfg.ReservePercent = 40
	}
	if cfg.FiveHourBudget < 0 {
		cfg.FiveHourBudget = 0
	}
	cfg.MessagesURL = normalizeMessagesURL(cfg.MessagesURL)
	return cfg
}

func (c pluginConfig) guardChat() bool {
	return c.GuardChat == nil || *c.GuardChat
}

func isClaudeUpstream(toFormat, model string) bool {
	f := strings.ToLower(toFormat)
	m := strings.ToLower(model)
	for _, token := range []string{"claude", "opus", "sonnet", "haiku", "fable"} {
		if strings.Contains(m, token) {
			return true
		}
	}
	skip := []string{"codex", "gemini", "openai", "grok", "gpt-", "chatgpt"}
	for _, token := range skip {
		if strings.Contains(f, token) || strings.Contains(m, token) {
			return false
		}
	}
	if strings.Contains(f, "claude") || strings.Contains(f, "anthropic") {
		return true
	}
	for _, token := range []string{"claude", "opus", "sonnet", "haiku", "fable"} {
		if strings.Contains(m, token) {
			return true
		}
	}
	return f == "" && m == ""
}

func limitOutput(body []byte, maxTokens int) ([]byte, error) {
	out, err := sjson.SetBytes(body, "max_tokens", maxTokens)
	if err != nil {
		return nil, err
	}
	out, err = sjson.SetBytes(out, "stream", false)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func inspectBody(body []byte) bodyInfo {
	info := bodyInfo{
		HasMaxTokens:      gjson.GetBytes(body, "max_tokens").Exists(),
		Stream:            gjson.GetBytes(body, "stream").Bool(),
		MessageCount:      int(gjson.GetBytes(body, "messages.#").Int()),
		CacheControlCount: strings.Count(string(body), `"cache_control"`),
		FirstUser:         firstUserText(body),
	}
	info.CacheTTL = declaredCacheTTL(body)
	return info
}

func isKeepaliveCandidate(body []byte) bool {
	return inspectBody(body).HasMaxTokens
}

// subagentKind reports whether this Claude request is a Claude Code Task/Agent
// child. Confirmed against CPA request dumps on the live gateway:
// parent-agent-id, x-app=cli-bg, and task_budget were absent; subagent turns
// always had X-Claude-Code-Agent-Id and system text `cc_is_subagent=true`.
// Main turns shared the same X-Claude-Code-Session-Id and x-app=cli.
func subagentKind(headers http.Header, body []byte) string {
	if headerGetCI(headers, "X-Claude-Code-Parent-Agent-Id") != "" {
		return "subagent"
	}
	if strings.EqualFold(headerGetCI(headers, "X-App"), "cli-bg") {
		return "background"
	}
	if headerGetCI(headers, "X-Claude-Code-Agent-Id") != "" {
		return "subagent"
	}
	if gjson.GetBytes(body, "task_budget").Exists() {
		return "subagent"
	}
	if strings.Contains(strings.ToLower(systemText(body)), "cc_is_subagent=true") {
		return "subagent"
	}
	return ""
}

func sessionKey(model string, headers http.Header, body []byte) string {
	if sid := claudeSessionID(headers, body); sid != "" {
		return sidSessionKey(sid)
	}
	return contentSessionKey(model, body)
}

func claudeSessionID(headers http.Header, body []byte) string {
	// Claude Code's own header and metadata win, so session keys (titles,
	// usage, keepalive state) stay stable across this merge.
	if sid := strings.TrimSpace(headerGetCI(headers, "X-Claude-Code-Session-Id")); sid != "" {
		return sid
	}
	if sid := strings.TrimSpace(gjson.GetBytes(body, "metadata.session_id").String()); sid != "" {
		return sid
	}
	for _, key := range []string{"Session_id", "X-Session-Id", "X-Codex-Session-Id"} {
		if sid := strings.TrimSpace(headerGetCI(headers, key)); sid != "" {
			return sid
		}
	}
	uid := gjson.GetBytes(body, "metadata.user_id").String()
	if gjson.Valid(uid) {
		if sid := gjson.Get(uid, "session_id").String(); sid != "" {
			return sid
		}
	}
	return ""
}

func sidSessionKey(sid string) string {
	sum := sha256.Sum256([]byte("cc-session\n" + strings.TrimSpace(sid)))
	return hex.EncodeToString(sum[:8])
}

func contentSessionKey(model string, body []byte) string {
	first := firstUserText(body)
	system := systemText(body)
	if len(system) > 2048 {
		system = system[:2048]
	}
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(model)) + "\n" + first + "\n" + system))
	return hex.EncodeToString(sum[:8])
}

// contentSessionKeyFor keys a request that has no Claude Code session id.
// The account is part of the key: identical one-shot requests sent to
// several accounts (Keep Rolling's "hi", onboarding tests) are separate
// sessions, not one session hopping between accounts.
func contentSessionKeyFor(model string, body []byte, account string) string {
	if account == "" || account == unownedAccountKey {
		return contentSessionKey(model, body)
	}
	first := firstUserText(body)
	system := systemText(body)
	if len(system) > 2048 {
		system = system[:2048]
	}
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(model)) + "\n" + first + "\n" + system + "\nacct\n" + account))
	return hex.EncodeToString(sum[:8])
}

// isProbeBody reports a one-shot request: one user message, no system
// prompt, no tools. Real Claude Code turns always carry a system prompt.
func isProbeBody(body []byte) bool {
	if gjson.GetBytes(body, "messages.#").Int() > 1 {
		return false
	}
	if strings.TrimSpace(systemText(body)) != "" {
		return false
	}
	return gjson.GetBytes(body, "tools.#").Int() == 0
}

func looksLikeCompact(text string) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	if t == "" {
		return false
	}
	for _, marker := range []string{
		"this session is being continued from a previous conversation",
		"conversation is summarized below",
		"the conversation summary",
		"please continue the conversation from where it left off",
		"ran out of context",
		"compacted conversation",
		"此会话从之前的对话继续",
		"对话摘要如下",
		"上下文已满",
		"会话因上下文",
	} {
		if strings.Contains(t, marker) {
			return true
		}
	}
	return strings.Contains(t, "<summary>") && strings.Contains(t, "continue")
}

// isCompactSummaryBody reports whether this is Claude Code's compact
// request: the last user turn carries the summary prompt. Blocks are checked
// one by one so long reminder blocks cannot push the prompt past a cap.
func isCompactSummaryBody(body []byte) bool {
	var last gjson.Result
	gjson.GetBytes(body, "messages").ForEach(func(_, msg gjson.Result) bool {
		if strings.EqualFold(msg.Get("role").String(), "user") {
			last = msg.Get("content")
		}
		return true
	})
	if !last.Exists() {
		return false
	}
	if last.Type == gjson.String {
		return isCompactSummaryPrompt(strings.ToLower(last.String()))
	}
	found := false
	last.ForEach(func(_, block gjson.Result) bool {
		if isCompactSummaryPrompt(strings.ToLower(block.Get("text").String())) {
			found = true
			return false
		}
		return true
	})
	return found || isCompactSummaryPrompt(contentText(last))
}

func lastUserText(body []byte) string {
	var found string
	gjson.GetBytes(body, "messages").ForEach(func(_, msg gjson.Result) bool {
		role := strings.ToLower(msg.Get("role").String())
		if role == "user" {
			found = contentText(msg.Get("content"))
		}
		return true
	})
	return strings.TrimSpace(found)
}

func isCompactSummaryPrompt(text string) bool {
	t := strings.ToLower(text)
	if t == "" {
		return false
	}
	// Checked against Claude Code 2.1.302: full compact ("of the
	// conversation so far"), compact for a continuing session ("of this
	// conversation"), partial compact ("of the RECENT portion"), each with
	// or without the <analysis> block.
	markers := []string{
		"critical: respond with text only. do not call any tools.",
		"your task is to create a detailed summary of ",
		"<summary>",
	}
	for _, marker := range markers {
		if !strings.Contains(t, marker) {
			return false
		}
	}
	return true
}

func hasCompactAPIEdit(body []byte) bool {
	found := false
	gjson.GetBytes(body, "context_management.edits").ForEach(func(_, edit gjson.Result) bool {
		if strings.Contains(strings.ToLower(edit.Get("type").String()), "compact") {
			found = true
			return false
		}
		return true
	})
	return found
}

func isCompactRequest(headers http.Header, body []byte) bool {
	if looksLikeCompact(firstUserText(body)) || looksLikeCompact(lastUserText(body)) || looksLikeCompact(systemText(body)) {
		return true
	}
	if isCompactSummaryBody(body) {
		return true
	}
	if hasCompactAPIEdit(body) {
		return true
	}
	beta := strings.ToLower(headerGetCI(headers, "Anthropic-Beta"))
	return strings.Contains(beta, "compact-2026")
}

func sessionLabel(body []byte) string {
	text := strings.Join(strings.Fields(labelPrompt(body)), " ")
	if text == "" {
		text = strings.Join(strings.Fields(firstUserPrompt(body)), " ")
	}
	if text == "" {
		return "未命名对话"
	}
	return truncateRunes(text, 42)
}

func firstUserText(body []byte) string {
	if !gjson.GetBytes(body, "messages").Exists() {
		input := gjson.GetBytes(body, "input")
		if input.Type == gjson.String {
			return input.String()
		}
		var text string
		input.ForEach(func(_, item gjson.Result) bool {
			if item.Get("role").String() == "user" {
				text = contentText(item.Get("content"))
				return text == ""
			}
			return true
		})
		return text
	}
	var fallback, found string
	gjson.GetBytes(body, "messages").ForEach(func(idx, msg gjson.Result) bool {
		text := contentText(msg.Get("content"))
		if idx.Int() == 0 {
			fallback = text
		}
		role := strings.ToLower(msg.Get("role").String())
		if role == "user" || (role == "" && idx.Int() == 0) {
			found = text
			return false
		}
		return true
	})
	if strings.TrimSpace(found) != "" {
		return strings.TrimSpace(found)
	}
	return strings.TrimSpace(fallback)
}

func contentText(content gjson.Result) string {
	if content.Type == gjson.String {
		return strings.TrimSpace(content.String())
	}
	if !content.IsArray() {
		return ""
	}
	var b strings.Builder
	content.ForEach(func(_, value gjson.Result) bool {
		if value.Get("type").String() == "text" || value.Get("text").Exists() {
			if t := strings.TrimSpace(value.Get("text").String()); t != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(t)
			}
		}
		return b.Len() < 8000
	})
	return b.String()
}

func systemText(body []byte) string {
	sys := gjson.GetBytes(body, "system")
	if !sys.Exists() {
		return ""
	}
	if sys.Type == gjson.String || sys.IsArray() {
		return contentText(sys)
	}
	return strings.TrimSpace(sys.Raw)
}

func truncateRunes(s string, n int) string {
	if n <= 0 || s == "" {
		return s
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	runes := []rune(s)
	return string(runes[:n]) + "…"
}

func sessionAnchor(lastSeen, lastPing time.Time) time.Time {
	if lastPing.After(lastSeen) {
		return lastPing
	}
	return lastSeen
}

// sessionNextPingAt is 50 minutes after the later of the last real chat
// (LastSeen) and the last successful keepalive (including 立刻保活).
func sessionNextPingAt(lastSeen, lastPing, now time.Time, interval time.Duration) time.Time {
	anchor := sessionAnchor(lastSeen, lastPing)
	if anchor.IsZero() || interval <= 0 {
		return time.Time{}
	}
	elapsed := now.Sub(anchor)
	if elapsed < interval {
		return anchor.Add(interval)
	}
	n := elapsed / interval
	slotStart := anchor.Add(n * interval)
	if lastPing.Before(slotStart) {
		return slotStart
	}
	return slotStart.Add(interval)
}

func sessionDue(lastSeen, lastPing, now time.Time, interval time.Duration) bool {
	anchor := sessionAnchor(lastSeen, lastPing)
	if anchor.IsZero() || interval <= 0 {
		return false
	}
	if now.Sub(anchor) < interval {
		return false
	}
	n := now.Sub(anchor) / interval
	slotStart := anchor.Add(n * interval)
	return lastPing.Before(slotStart)
}

// systemReminderTags are blocks Claude Code adds to user turns; they are not
// what the user typed, so a session name skips them.
var systemReminderTags = []string{"system-reminder"}

// stripSystemReminders removes <system-reminder>…</system-reminder> spans.
// An unclosed tag drops the rest of the text.
func stripSystemReminders(text string) string {
	for _, tag := range systemReminderTags {
		open, closeTag := "<"+tag+">", "</"+tag+">"
		for {
			i := strings.Index(text, open)
			if i < 0 {
				break
			}
			j := strings.Index(text[i:], closeTag)
			if j < 0 {
				text = text[:i]
				break
			}
			text = text[:i] + text[i+j+len(closeTag):]
		}
	}
	return strings.TrimSpace(text)
}

// firstUserPrompt is the first thing the user typed: the first user turn
// with text left once system reminders are removed. It falls back to
// firstUserText when every early turn is only reminders.
func firstUserPrompt(body []byte) string {
	var found string
	seen := 0
	gjson.GetBytes(body, "messages").ForEach(func(idx, msg gjson.Result) bool {
		role := strings.ToLower(msg.Get("role").String())
		if role != "user" && !(role == "" && idx.Int() == 0) {
			return true
		}
		seen++
		if t := promptText(msg.Get("content")); t != "" {
			found = t
			return false
		}
		return seen < 3
	})
	if found != "" {
		return found
	}
	return firstUserText(body)
}

// promptText reads one user turn block by block, so long reminder blocks
// (CLAUDE.md can be many KB) cannot push the typed text past a length cap.
func promptText(content gjson.Result) string {
	if content.Type == gjson.String {
		return stripSystemReminders(content.String())
	}
	var found string
	content.ForEach(func(_, block gjson.Result) bool {
		if block.Get("type").String() != "text" && !block.Get("text").Exists() {
			return true
		}
		if t := stripSystemReminders(block.Get("text").String()); t != "" {
			found = t
			return false
		}
		return true
	})
	return found
}
