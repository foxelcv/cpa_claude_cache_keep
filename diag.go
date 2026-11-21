package main

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// Title diagnostics (0.9.5 observation build). For every Claude request the
// plugin sees, and for every title reply it reads, it keeps a short record
// in a ring buffer shown in the 「诊断」 section of the status page and, when
// diag_log is on, writes one host log line. It never stores credentials or
// prompt bodies: only header presence, ids shortened to 8 characters, and a
// prompt preview of at most diagPreviewRunes runes.

const (
	diagRingSize     = 50
	diagPreviewRunes = 40
)

type diagEntry struct {
	At         time.Time
	Event      string // request | title
	Model      string
	UA         string
	XApp       string
	SidHeader  bool
	UserIDSid  bool
	SidShort   string
	KeyKind    string // sid | content-hash
	Title      bool   // carries Claude Code's naming prompt
	TitleLike  bool   // looks like some other title prompt
	Compact    string // summary | continuation | continuation(hidden) | -
	Skip       string // why no session row: subagent/background/title/compact/...
	Messages   int
	Tools      int
	CacheCtl   int
	CacheTTL   string
	Beta       string
	CCHeaders  string // x-claude-code-* request-class style headers, values only
	Preview    string
	Result     string // title: applied / parsed empty / no text / no sid
	DeltaTypes string
	RequestID  string
}

var (
	diagMu   sync.Mutex
	diagRing []diagEntry
	diagNext int
	diagSeen int64
)

func diagLogEnabled() bool {
	mu.Lock()
	defer mu.Unlock()
	if settingsState.DiagLog != nil {
		return *settingsState.DiagLog
	}
	return cfg.DiagLog == nil || *cfg.DiagLog
}

func setDiagLog(on bool) {
	mu.Lock()
	settingsState.DiagLog = &on
	mu.Unlock()
	writePersistedSettings()
}

func pushDiag(e diagEntry) {
	diagMu.Lock()
	if len(diagRing) < diagRingSize {
		diagRing = append(diagRing, e)
	} else {
		diagRing[diagNext] = e
	}
	diagNext = (diagNext + 1) % diagRingSize
	diagSeen++
	diagMu.Unlock()
	if diagLogEnabled() {
		_ = hostLog("claude-cache-keepalive diag: " + e.logLine())
	}
}

func listDiag() ([]diagEntry, int64) {
	diagMu.Lock()
	defer diagMu.Unlock()
	out := append([]diagEntry(nil), diagRing...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out, diagSeen
}

func shortSID(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

func yn(v bool) string {
	if v {
		return "y"
	}
	return "n"
}

func (e diagEntry) logLine() string {
	if e.Event == "title" {
		return fmt.Sprintf("event=title sid=%s req=%s result=%q types=%q", dash(e.SidShort), shortSID(e.RequestID), e.Result, e.DeltaTypes)
	}
	return fmt.Sprintf("event=request model=%s ua=%q x-app=%s sid_header=%s user_id_sid=%s sid=%s key=%s title=%s title_like=%s compact=%s skip=%s msgs=%d tools=%d cache_control=%d ttl=%s beta=%s cc_headers=%q preview=%q",
		dash(e.Model), e.UA, dash(e.XApp), yn(e.SidHeader), yn(e.UserIDSid), dash(e.SidShort), e.KeyKind, yn(e.Title), yn(e.TitleLike), dash(e.Compact), dash(e.Skip), e.Messages, e.Tools, e.CacheCtl, dash(e.CacheTTL), e.Beta, e.CCHeaders, e.Preview)
}

// userIDSessionID reads session_id from Claude Code's metadata.user_id,
// either the JSON form or the legacy "..._session_<uuid>" form.
func userIDSessionID(body []byte) string {
	uid := strings.TrimSpace(gjson.GetBytes(body, "metadata.user_id").String())
	if uid == "" {
		return ""
	}
	if strings.HasPrefix(uid, "{") {
		return strings.TrimSpace(gjson.Get(uid, "session_id").String())
	}
	if i := strings.LastIndex(uid, "_session_"); i >= 0 {
		return strings.TrimSpace(uid[i+len("_session_"):])
	}
	return ""
}

// ccHeaderSummary lists Claude Code's request classification headers when a
// client sends them (seen in the 2.1.32x bundle; not yet in CPA dumps).
func ccHeaderSummary(h http.Header) string {
	var parts []string
	for _, k := range []string{"X-Claude-Code-Request-Class", "X-Claude-Code-Auxiliary-Type", "X-Claude-Code-Agent-Type", "X-Claude-1p-Request-Class", "X-Claude-Code-Agent-Id", "X-Claude-Code-Parent-Agent-Id"} {
		if v := strings.TrimSpace(headerGetCI(h, k)); v != "" {
			name := strings.TrimPrefix(strings.ToLower(k), "x-claude-code-")
			if strings.HasPrefix(name, "x-claude-1p") {
				name = "1p-request-class"
			}
			if strings.HasSuffix(name, "agent-id") {
				v = shortSID(v)
			}
			parts = append(parts, name+"="+truncateRunes(v, 40))
		}
	}
	return strings.Join(parts, " ")
}

func betaSummary(beta string) string {
	b := strings.ToLower(beta)
	var out []string
	for _, k := range []string{"context-1m", "extended-cache-ttl", "prompt-caching-scope", "cache-keepalive", "compact", "context-management"} {
		if strings.Contains(b, k) {
			out = append(out, k)
		}
	}
	return strings.Join(out, ",")
}

// looksLikeOtherTitlePrompt catches title prompts other than Claude Code's
// own (for example the Claude desktop app's "succinct title" prompt).
func looksLikeOtherTitlePrompt(body []byte) bool {
	if isTitleRequest(body) {
		return false
	}
	if gjson.GetBytes(body, "tools.#").Int() > 0 || gjson.GetBytes(body, "messages.#").Int() > 2 {
		return false
	}
	t := strings.ToLower(systemText(body) + "\n" + firstUserText(body))
	return strings.Contains(t, "title") && (strings.Contains(t, "session") || strings.Contains(t, "conversation") || strings.Contains(t, "chat"))
}

// continuationAnywhere checks the first user turn block by block, so long
// reminder blocks cannot hide Claude Code's compact continuation text the
// way the 8000-character firstUserText cap can.
func continuationAnywhere(body []byte) bool {
	found := false
	gjson.GetBytes(body, "messages").ForEach(func(_, msg gjson.Result) bool {
		if !strings.EqualFold(msg.Get("role").String(), "user") {
			return true
		}
		content := msg.Get("content")
		if content.Type == gjson.String {
			found = looksLikeCompact(content.String())
			return false
		}
		content.ForEach(func(_, block gjson.Result) bool {
			if looksLikeCompact(block.Get("text").String()) {
				found = true
				return false
			}
			return true
		})
		return false
	})
	return found
}

func diagForRequest(model string, headers http.Header, body []byte, requestID string) diagEntry {
	headerSID := strings.TrimSpace(headerGetCI(headers, "X-Claude-Code-Session-Id"))
	uidSID := userIDSessionID(body)
	sid := claudeSessionID(headers, body)
	info := inspectBody(body)
	e := diagEntry{
		At:        time.Now(),
		Event:     "request",
		Model:     model,
		UA:        truncateRunes(headerGetCI(headers, "User-Agent"), 90),
		XApp:      headerGetCI(headers, "X-App"),
		SidHeader: headerSID != "",
		UserIDSid: uidSID != "",
		Title:     isTitleRequest(body),
		Messages:  info.MessageCount,
		Tools:     int(gjson.GetBytes(body, "tools.#").Int()),
		CacheCtl:  info.CacheControlCount,
		CacheTTL:  info.CacheTTL,
		Beta:      betaSummary(headerGetCI(headers, "Anthropic-Beta")),
		CCHeaders: ccHeaderSummary(headers),
		RequestID: requestID,
		Compact:   "-",
		KeyKind:   "content-hash",
	}
	if sid != "" {
		e.KeyKind = "sid"
		e.SidShort = shortSID(sid)
	} else if uidSID != "" {
		e.SidShort = shortSID(uidSID)
	}
	e.TitleLike = looksLikeOtherTitlePrompt(body)
	cur := looksLikeCompact(firstUserText(body))
	any := continuationAnywhere(body)
	switch {
	case isCompactSummaryBody(body):
		e.Compact = "summary"
	case cur:
		e.Compact = "continuation"
	case any:
		e.Compact = "continuation(hidden)"
	}
	e.Preview = truncateRunes(strings.Join(strings.Fields(firstUserPrompt(body)), " "), diagPreviewRunes-1)
	return e
}

// diagTitleResult records how a title reply was read.
func diagTitleResult(source string, diagOnly bool, sid, requestID, text, title string, types []string) {
	result := "applied: " + truncateRunes(title, 30)
	switch {
	case strings.TrimSpace(text) == "":
		result = "no text"
	case title == "":
		result = "parsed empty"
	case diagOnly:
		result = "title-like (not applied): " + truncateRunes(title, 30)
	case sid == "":
		result = "no sid: " + truncateRunes(title, 30)
	}
	if strings.TrimSpace(text) != "" && title == "" {
		result += " (raw " + truncateRunes(strings.Join(strings.Fields(text), " "), 24) + ")"
	}
	result = source + " · " + result
	pushDiag(diagEntry{At: time.Now(), Event: "title", SidShort: shortSID(sid), RequestID: requestID, Result: result, DeltaTypes: strings.Join(types, ",")})
}

type typeSet struct{ seen []string }

func (t *typeSet) add(v string) {
	if v == "" {
		return
	}
	for _, s := range t.seen {
		if s == v {
			return
		}
	}
	if len(t.seen) < 12 {
		t.seen = append(t.seen, v)
	}
}

func resetDiagForTest() {
	diagMu.Lock()
	diagRing = nil
	diagNext = 0
	diagSeen = 0
	diagMu.Unlock()
}

func buildDiagRows(now time.Time) ([]diagRow, int64) {
	entries, seen := listDiag()
	rows := make([]diagRow, 0, len(entries))
	for _, e := range entries {
		r := diagRow{At: shortClock(e.At), Event: e.Event}
		if e.Event == "title" {
			r.Event = "标题回复"
			r.Main = fmt.Sprintf("sid %s · %s", dash(e.SidShort), e.Result)
			r.Extra = "types " + dash(e.DeltaTypes)
			if !strings.Contains(e.Result, "applied") {
				r.Class = "fail"
			}
			rows = append(rows, r)
			continue
		}
		r.Event = "请求"
		kind := "主线程"
		switch {
		case e.Title:
			kind = "标题请求"
		case e.TitleLike:
			kind = "类标题请求"
		case e.Skip != "":
			kind = e.Skip
		}
		r.Main = fmt.Sprintf("%s · %s · sid %s（%s）· 头 %s / user_id %s · %d 条", kind, dash(e.Model), dash(e.SidShort), e.KeyKind, yn(e.SidHeader), yn(e.UserIDSid), e.Messages)
		if e.Compact != "-" {
			r.Main += " · 压缩 " + e.Compact
		}
		var extra []string
		extra = append(extra, "UA "+dash(e.UA), "x-app "+dash(e.XApp))
		if e.CCHeaders != "" {
			extra = append(extra, e.CCHeaders)
		}
		if e.Beta != "" {
			extra = append(extra, "beta "+e.Beta)
		}
		extra = append(extra, fmt.Sprintf("tools %d · cache_control %d · ttl %s", e.Tools, e.CacheCtl, dash(e.CacheTTL)))
		if e.Preview != "" {
			extra = append(extra, "「"+e.Preview+"」")
		}
		r.Extra = strings.Join(extra, " · ")
		if e.KeyKind != "sid" && !e.Title {
			r.Class = "fail"
		}
		rows = append(rows, r)
	}
	_ = now
	return rows, seen
}
