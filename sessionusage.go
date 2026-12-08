package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// Per-session token totals, keyed like the session rows (sidSessionKey of
// Claude Code's session id). CPA tags every usage record with SessionID
// "claude:<sid>" (main thread) or "claude:<sid>:agent:<id>" (Task/Agent
// child), so attribution never guesses by model or time. Subagent tokens
// are included in the session totals and also counted on their own.
//
// The usage.handle payload uses CPA v8.0.80's PascalCase JSON fields.
// Hosts that omit session identity produce no per-session totals.

const (
	defaultUsageFile = "claude-cache-keepalive.usage.json"
	usageStoreMax    = 500
	usageStoreMaxAge = 30 * 24 * time.Hour
	usageStoreVer    = 1
	traceKindTTL     = 15 * time.Minute
	traceKindMax     = 4096
)

type sessionUsage struct {
	Model      string `json:"model,omitempty"`
	Input      int64  `json:"input"`
	Output     int64  `json:"output"`
	CacheRead  int64  `json:"cache_read"`
	CacheWrite int64  `json:"cache_write"`
	// Cache write split by TTL, from hosts that report it (CPA v8.0.80+).
	CacheWrite5m int64     `json:"cache_write_5m,omitempty"`
	CacheWrite1h int64     `json:"cache_write_1h,omitempty"`
	Requests     int64     `json:"requests"`
	SubRequests  int64     `json:"sub_requests,omitempty"`
	SubTokens    int64     `json:"sub_tokens,omitempty"`
	LastContext  int64     `json:"last_context,omitempty"`
	LastModel    string    `json:"last_model,omitempty"`
	LongContext  bool      `json:"long_context,omitempty"`
	Workdir      string    `json:"workdir,omitempty"`
	First        time.Time `json:"first"`
	Last         time.Time `json:"last"`
}

type persistedUsage struct {
	Version  int                     `json:"version"`
	Sessions map[string]sessionUsage `json:"sessions"`
}

// Request classes noted at request.intercept_after, looked up again when
// the request's usage record arrives.
const (
	reqKindMain    = "main"
	reqKindTitle   = "title"
	reqKindCompact = "compact"
	reqKindSub     = "subagent"
)

type traceKind struct {
	kind string
	at   time.Time
}

type usageCounters struct {
	Records    int64
	Main       int64
	Subagent   int64
	Helper     int64
	NoSession  int64
	Keepalive  int64
	LastKind   string
	LastPrefix string
}

var (
	usageMu      sync.Mutex // never take mu while holding usageMu
	usageStore   = map[string]sessionUsage{}
	usageDirty   bool
	usagePath    string // tests set this
	usageWriteMu sync.Mutex
	traceKinds   = map[string]traceKind{}
	usageCounts  usageCounters
)

func resolvedUsagePath() string {
	if usagePath != "" {
		return usagePath
	}
	settings := resolvedSettingsPath()
	if settings == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(settings), defaultUsageFile)
}

func loadSessionUsage() {
	usageWriteMu.Lock()
	defer usageWriteMu.Unlock()
	path := resolvedUsagePath()
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return
	}
	var state persistedUsage
	if json.Unmarshal(raw, &state) != nil {
		return
	}
	usageMu.Lock()
	defer usageMu.Unlock()
	for id, u := range state.Sessions {
		if id == "" {
			continue
		}
		if cur, ok := usageStore[id]; ok && cur.Last.After(u.Last) {
			continue
		}
		usageStore[id] = u
	}
}

// flushSessionUsage writes the store when something changed. The ping
// loop calls it every 30 s, and shutdown calls it once.
func flushSessionUsage() {
	usageWriteMu.Lock()
	defer usageWriteMu.Unlock()
	usageMu.Lock()
	if !usageDirty {
		usageMu.Unlock()
		return
	}
	pruneUsageLocked(time.Now())
	state := persistedUsage{Version: usageStoreVer, Sessions: make(map[string]sessionUsage, len(usageStore))}
	for id, u := range usageStore {
		state.Sessions[id] = u
	}
	usageDirty = false
	usageMu.Unlock()
	path := resolvedUsagePath()
	if path == "" {
		return
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return
	}
	if writeFileAtomic(path, raw, 0o644) != nil {
		usageMu.Lock()
		usageDirty = true
		usageMu.Unlock()
	}
}

func pruneUsageLocked(now time.Time) {
	for id, u := range usageStore {
		if now.Sub(u.Last) > usageStoreMaxAge {
			delete(usageStore, id)
		}
	}
	for len(usageStore) > usageStoreMax {
		var oldID string
		var oldAt time.Time
		for id, u := range usageStore {
			if oldID == "" || u.Last.Before(oldAt) {
				oldID, oldAt = id, u.Last
			}
		}
		delete(usageStore, oldID)
	}
}

// noteRequestKind remembers what an outbound request was, by both of the
// ids CPA may put on its usage record.
func noteRequestKind(requestID, traceID, kind string, now time.Time) {
	if requestID == "" && traceID == "" {
		return
	}
	usageMu.Lock()
	defer usageMu.Unlock()
	if len(traceKinds) >= traceKindMax {
		for k, v := range traceKinds {
			if now.Sub(v.at) > traceKindTTL {
				delete(traceKinds, k)
			}
		}
		if len(traceKinds) >= traceKindMax {
			traceKinds = map[string]traceKind{}
		}
	}
	for _, id := range []string{requestID, traceID} {
		if id != "" {
			traceKinds[id] = traceKind{kind: kind, at: now}
		}
	}
}

func takeRequestKindLocked(requestID, traceID string) string {
	for _, id := range []string{requestID, traceID} {
		if id == "" {
			continue
		}
		if v, ok := traceKinds[id]; ok && time.Since(v.at) <= traceKindTTL {
			return v.kind
		}
	}
	return ""
}

// noteSessionMeta records the working directory and model of a main turn.
func noteSessionMeta(sid, model, workdir string, longContext bool, now time.Time) {
	if sid == "" {
		return
	}
	id := sidSessionKey(sid)
	usageMu.Lock()
	defer usageMu.Unlock()
	u := usageStore[id]
	changed := false
	if workdir != "" && u.Workdir != workdir {
		u.Workdir, changed = workdir, true
	}
	if model != "" && u.Model != model {
		u.Model, changed = model, true
	}
	if u.LongContext != longContext {
		u.LongContext, changed = longContext, true
	}
	if !changed {
		return
	}
	if u.First.IsZero() {
		u.First = now
	}
	if u.Last.IsZero() {
		u.Last = now
	}
	usageStore[id] = u
	usageDirty = true
}

// splitClaudeSessionID reads CPA's normalized session id. root is Claude
// Code's own session id; sub reports a Task/Agent child.
func splitClaudeSessionID(sessionID string) (root string, sub bool, ok bool) {
	s := strings.TrimSpace(sessionID)
	if !strings.HasPrefix(s, "claude:") {
		return "", false, false
	}
	s = strings.TrimPrefix(s, "claude:")
	if i := strings.Index(s, ":agent:"); i >= 0 {
		return strings.TrimSpace(s[:i]), true, s[:i] != ""
	}
	return s, false, s != ""
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
				return false
			}
		}
	}
	return true
}

func sessionPrefix(sessionID string) string {
	s := strings.TrimSpace(sessionID)
	if s == "" {
		return "none"
	}
	if i := strings.Index(s, ":"); i > 0 {
		return s[:i]
	}
	return "other"
}

// recordSessionUsage adds one successful, non-keepalive usage record to its
// session. raw is the usage.handle payload.
// It returns the session key and whether the record was a main turn.
func recordSessionUsage(raw []byte, model string, failed, keepalive bool, input, output, read, write int64, at time.Time) (string, bool) {
	sessionID := gjson.GetBytes(raw, "SessionID").String()
	parentID := gjson.GetBytes(raw, "ParentSessionID").String()
	requestID := gjson.GetBytes(raw, "RequestID").String()
	traceID := gjson.GetBytes(raw, "TraceID").String()
	if at.IsZero() {
		at = time.Now()
	}
	usageMu.Lock()
	defer usageMu.Unlock()
	usageCounts.Records++
	usageCounts.LastPrefix = sessionPrefix(sessionID)
	// Prefer exact request correlation over the account/model in-flight
	// fallback, so a concurrent main turn is not hidden by a keepalive.
	correlatedKind := takeRequestKindLocked(requestID, traceID)
	if correlatedKind != "" {
		keepalive = correlatedKind == "keepalive"
	}
	if keepalive {
		usageCounts.Keepalive++
		return "", false
	}
	if failed {
		return "", false
	}
	root, sub, ok := splitClaudeSessionID(sessionID)
	if !ok {
		// A child whose own id is not Claude-shaped still belongs to its
		// parent when the parent is.
		if proot, _, pok := splitClaudeSessionID(parentID); pok {
			root, sub, ok = proot, true, true
		}
	}
	if !ok {
		usageCounts.NoSession++
		usageCounts.LastKind = "no-session"
		return "", false
	}
	kind := correlatedKind
	if sub {
		kind = reqKindSub
	}
	if kind == "" {
		kind = reqKindMain
	}
	usageCounts.LastKind = kind
	switch kind {
	case reqKindSub:
		usageCounts.Subagent++
	case reqKindMain:
		usageCounts.Main++
	default:
		usageCounts.Helper++
	}
	id := sidSessionKey(root)
	u := usageStore[id]
	u.Input += input
	u.Output += output
	u.CacheRead += read
	u.CacheWrite += write
	u.CacheWrite5m += gjson.GetBytes(raw, "Detail.CacheCreation5mTokens").Int()
	u.CacheWrite1h += gjson.GetBytes(raw, "Detail.CacheCreation1hTokens").Int()
	u.Requests++
	if kind == reqKindSub {
		u.SubRequests++
		u.SubTokens += input + output + read + write
	}
	if kind == reqKindMain {
		u.LastContext = input + read + write
		u.LastModel = model
		if u.Model == "" {
			u.Model = model
		}
	}
	if u.First.IsZero() || at.Before(u.First) {
		u.First = at
	}
	if at.After(u.Last) {
		u.Last = at
	}
	usageStore[id] = u
	usageDirty = true
	return id, kind == reqKindMain
}

func sessionUsageFor(id string) (sessionUsage, bool) {
	usageMu.Lock()
	defer usageMu.Unlock()
	u, ok := usageStore[id]
	return u, ok
}

func usageCountersSnapshot() usageCounters {
	usageMu.Lock()
	defer usageMu.Unlock()
	return usageCounts
}

// contextWindow is the model's input window. Older models reach 1M only
// with the context-1m beta; newer Opus/Sonnet/Fable have it natively.
func contextWindow(model string, longContext bool, used int64) int64 {
	m := strings.ToLower(model)
	win := int64(200000)
	switch {
	case strings.Contains(m, "haiku"):
		win = 200000
	case strings.Contains(m, "fable"),
		strings.Contains(m, "opus-5"), strings.Contains(m, "opus-4-7"), strings.Contains(m, "opus-4-8"), strings.Contains(m, "opus-4-9"),
		strings.Contains(m, "sonnet-5"):
		win = 1000000
	}
	if longContext && win < 1000000 && !strings.Contains(m, "haiku") {
		win = 1000000
	}
	if used > win && win < 1000000 {
		win = 1000000 // observed more than the table allows: it is a 1M window
	}
	return win
}

// workdirFromBody reads "Primary working directory:" from the system
// prompt or the first user turn (Claude Code's environment block).
func workdirFromBody(body []byte) string {
	for _, text := range []string{systemText(body), firstUserTextFull(body)} {
		if wd := workdirFromText(text); wd != "" {
			return wd
		}
	}
	return ""
}

func workdirFromText(text string) string {
	for _, marker := range []string{"Primary working directory:", "Working directory:"} {
		i := strings.Index(text, marker)
		if i < 0 {
			continue
		}
		rest := text[i+len(marker):]
		if j := strings.IndexAny(rest, "\r\n"); j >= 0 {
			rest = rest[:j]
		}
		rest = strings.TrimSpace(rest)
		rest = strings.Trim(rest, "`")
		if rest != "" {
			return truncateRunes(rest, 160)
		}
	}
	return ""
}

// firstUserTextFull joins every text block of the first user turn without
// the 8000-character cap, stopping once a working directory line is seen.
func firstUserTextFull(body []byte) string {
	var b strings.Builder
	gjson.GetBytes(body, "messages").ForEach(func(_, msg gjson.Result) bool {
		if !strings.EqualFold(msg.Get("role").String(), "user") {
			return true
		}
		content := msg.Get("content")
		if content.Type == gjson.String {
			b.WriteString(content.String())
			return false
		}
		content.ForEach(func(_, block gjson.Result) bool {
			if t := block.Get("text").String(); t != "" {
				b.WriteString(t)
				b.WriteByte('\n')
				if strings.Contains(t, "working directory:") || b.Len() > 512*1024 {
					return false
				}
			}
			return true
		})
		return false
	})
	return b.String()
}

func hasLongContextBeta(beta string) bool {
	return strings.Contains(strings.ToLower(beta), "context-1m")
}

func resetSessionUsageForTest() {
	usageMu.Lock()
	usageStore = map[string]sessionUsage{}
	usageDirty = false
	usagePath = ""
	traceKinds = map[string]traceKind{}
	usageCounts = usageCounters{}
	usageMu.Unlock()
}

// usageLine renders the second meta line of a session row and its tooltip.
func usageLine(u sessionUsage) (string, string) {
	if u.Requests == 0 && u.Workdir == "" {
		return "", ""
	}
	var parts []string
	if u.LastContext > 0 {
		model := u.LastModel
		if model == "" {
			model = u.Model
		}
		win := contextWindow(model, u.LongContext, u.LastContext)
		parts = append(parts, fmt.Sprintf("上下文 %s/%s (%d%%)", formatUnits(u.LastContext), formatWindow(win), int(float64(u.LastContext)*100/float64(win)+0.5)))
	}
	if u.Requests > 0 {
		cacheBase := u.Input + u.CacheRead + u.CacheWrite
		pct := func(n int64) string {
			if cacheBase <= 0 {
				return "0%"
			}
			return fmt.Sprintf("%.1f%%", float64(n)*100/float64(cacheBase))
		}
		parts = append(parts,
			"输入 "+formatUnits(u.Input),
			"输出 "+formatUnits(u.Output),
			"读 "+formatUnits(u.CacheRead)+" ("+pct(u.CacheRead)+")",
			"写 "+formatUnits(u.CacheWrite)+" ("+pct(u.CacheWrite)+")")
	}
	if u.Workdir != "" {
		parts = append(parts, u.Workdir)
	}
	tip := fmt.Sprintf("请求 %d 次（含子代理 %d 次，%s token）· 上下文 = 最近一次主线程的 输入+缓存读+缓存写", u.Requests, u.SubRequests, formatUnits(u.SubTokens))
	if u.CacheWrite5m > 0 || u.CacheWrite1h > 0 {
		tip += fmt.Sprintf(" · 缓存写 5m %s / 1h %s", formatUnits(u.CacheWrite5m), formatUnits(u.CacheWrite1h))
	}
	if u.Model != "" {
		tip += " · 模型 " + u.Model
	}
	return strings.Join(parts, " · "), tip
}

func formatWindow(n int64) string {
	if n >= 1000000 && n%1000000 == 0 {
		return fmt.Sprintf("%dM", n/1000000)
	}
	if n%1000 == 0 {
		return fmt.Sprintf("%dK", n/1000)
	}
	return formatUnits(n)
}
