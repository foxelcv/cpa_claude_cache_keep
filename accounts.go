package main

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// unownedAccountKey holds usage CPA reported without an account, and
// sessions whose owning account is not known yet.
const unownedAccountKey = ""

const (
	quotaSourceHeader   = "header"
	quotaSourceSnapshot = "snapshot"

	accountStatusUnknown   = "unknown"
	accountStatusOK        = "ok"
	accountStatusAtLine    = "at_line"
	accountStatusExhausted = "exhausted"
)

// accountLedger is one account's 5h/7d quota view and local usage window.
// It only ever stores numbers derived from headers or the quota snapshot;
// never auth JSON or tokens.
type accountLedger struct {
	Key       string
	AuthID    string
	AuthIndex string
	Label     string
	LastSeen  time.Time

	usageEvents    []usageEvent
	observedBudget int64
	limitHitUntil  time.Time
	fiveHourUtil   float64
	fiveHourUtilOK bool
	fiveHourStatus string
	fiveHourReset  time.Time
	// snapshotUntil bounds a seeded 5h snapshot that carried no reset time,
	// so it cannot outlive its own window. Header samples clear it.
	snapshotUntil  time.Time
	lastCalibUtil  float64
	lastCalibOK    bool
	unitsPerUtil   float64 // weighted units that move utilization by 1.0 (100%)
	quotaSamples   []quotaSample
	sevenDayUtil   float64
	sevenDayUtilOK bool
	sevenDayStatus string
	sevenDayReset  time.Time
	quotaProbeUsed bool // one chat probe after both chat+keepalive stopped with no Reset time
	quotaSource    string
	quotaAt        time.Time
}

type hostCapabilities struct {
	ModelExecute  bool
	RoutingPolicy bool
	Probed        bool
}

var (
	ledgers  = map[string]*accountLedger{}
	hostCaps hostCapabilities
)

func accountKey(authID, authIndex string) string {
	if id := strings.TrimSpace(authID); id != "" {
		return id
	}
	if idx := strings.TrimSpace(authIndex); idx != "" {
		return "idx:" + idx
	}
	return unownedAccountKey
}

func sessionAccountKey(item *session) string {
	if item == nil {
		return unownedAccountKey
	}
	return accountKey(item.AuthID, item.AuthIndex)
}

func (l *accountLedger) displayLabel() string {
	switch {
	case l == nil:
		return ""
	case strings.TrimSpace(l.Label) != "":
		return l.Label
	case l.AuthIndex != "":
		return "#" + l.AuthIndex
	default:
		return l.Key
	}
}

func ledgerLocked(key string) *accountLedger {
	if ledgers == nil {
		ledgers = map[string]*accountLedger{}
	}
	l := ledgers[key]
	if l == nil {
		l = &accountLedger{Key: key}
		ledgers[key] = l
	}
	return l
}

func ledgerForRecordLocked(rec pluginapi.UsageRecord, now time.Time) *accountLedger {
	l := ledgerLocked(accountKey(rec.AuthID, rec.AuthIndex))
	if id := strings.TrimSpace(rec.AuthID); id != "" {
		l.AuthID = id
	}
	if idx := strings.TrimSpace(rec.AuthIndex); idx != "" {
		l.AuthIndex = idx
	}
	if now.After(l.LastSeen) {
		l.LastSeen = now
	}
	return l
}

func accountStatus(key string, now time.Time) string {
	mu.Lock()
	l := ledgers[key]
	mu.Unlock()
	if l == nil {
		return accountStatusUnknown
	}
	snap := accountBudget(key, now)
	switch {
	case snap.KeepalivePaused:
		return accountStatusExhausted
	case snap.ChatOverLimit:
		return accountStatusAtLine
	case !snap.UsedKnown:
		return accountStatusUnknown
	default:
		return accountStatusOK
	}
}

// keepaliveGate is the single answer to "may this session be kept alive",
// shared by the ping loop, the manual ping and the status page.
type keepaliveGate struct {
	Auto   bool
	Manual bool
	Reason string
}

func effectiveKeepalive(id string, now time.Time) keepaliveGate {
	mu.Lock()
	item := sessions[id]
	var (
		enabled, expensive bool
		key                string
	)
	if item != nil {
		enabled, expensive, key = item.Enabled, item.PingExpensive, sessionAccountKey(item)
	}
	caps := hostCaps
	setting := resolvedAccountSettingsLocked(key)
	mu.Unlock()
	switch {
	case item == nil:
		return keepaliveGate{Reason: "没有这个会话"}
	case !caps.ModelExecute:
		return keepaliveGate{Reason: "当前 CPA 不支持按账号发保活（缺 host.model.execute），保活已停用"}
	case !enabled:
		return keepaliveGate{Reason: "会话没勾选保活"}
	case key == unownedAccountKey:
		return keepaliveGate{Reason: "还没看到这个对话走哪个账号，下次对话后才能保活"}
	}
	snap := accountBudget(key, now)
	if snap.KeepalivePaused {
		reason := snap.PauseReason
		if reason == "" {
			reason = "账号额度已用尽，保活先停"
		}
		return keepaliveGate{Reason: reason}
	}
	gate := keepaliveGate{Manual: true, Auto: setting.AutoKeepalive && !expensive}
	switch {
	case !setting.AutoKeepalive:
		gate.Reason = "这个账号的自动保活没开，可以手动保活"
	case expensive:
		gate.Reason = "连续两次保活都没命中缓存，自动保活暂停"
	}
	return gate
}

// setAccountSessionsEnabled rewrites Enabled on every session the account
// owns. It does not touch the account's auto-keepalive gate.
func setAccountSessionsEnabled(key string, on bool) int {
	mu.Lock()
	defer mu.Unlock()
	n := 0
	for _, item := range sessions {
		if item == nil || sessionAccountKey(item) != key {
			continue
		}
		item.Enabled = on
		item.CompactOffAt = time.Time{}
		n++
	}
	return n
}

// quotaSnapshot mirrors CPA's setup_token_quota auth metadata. Utilization
// is in percent (0-100).
type quotaSnapshot struct {
	CapturedAt time.Time
	FiveHour   *quotaWindow
	SevenDay   *quotaWindow
}

type quotaWindow struct {
	Utilization float64
	ResetsAt    time.Time
}

// parseQuotaSnapshot reads only the setup_token_quota key out of an auth
// JSON document; every other field is ignored and never retained.
func parseQuotaSnapshot(authJSON []byte) (quotaSnapshot, bool) {
	var doc struct {
		Quota *struct {
			CapturedAt string `json:"captured_at"`
			Windows    map[string]struct {
				Utilization *float64 `json:"utilization"`
				ResetsAt    *string  `json:"resets_at"`
			} `json:"windows"`
		} `json:"setup_token_quota"`
	}
	if err := json.Unmarshal(authJSON, &doc); err != nil || doc.Quota == nil {
		return quotaSnapshot{}, false
	}
	captured, err := time.Parse(time.RFC3339, strings.TrimSpace(doc.Quota.CapturedAt))
	if err != nil {
		return quotaSnapshot{}, false
	}
	snap := quotaSnapshot{CapturedAt: captured}
	for name, w := range doc.Quota.Windows {
		if w.Utilization == nil {
			continue
		}
		win := &quotaWindow{Utilization: *w.Utilization}
		if w.ResetsAt != nil {
			if t, errT := time.Parse(time.RFC3339, strings.TrimSpace(*w.ResetsAt)); errT == nil {
				win.ResetsAt = t
			}
		}
		switch name {
		case "five_hour":
			snap.FiveHour = win
		case "seven_day":
			snap.SevenDay = win
		}
	}
	return snap, snap.FiveHour != nil || snap.SevenDay != nil
}

func windowStillLive(w *quotaWindow, captured time.Time, span time.Duration, now time.Time) bool {
	if w == nil {
		return false
	}
	if !w.ResetsAt.IsZero() {
		return now.Before(w.ResetsAt)
	}
	return now.Before(captured.Add(span))
}

// applyQuotaSnapshot seeds an account from CPA's persisted quota so the
// guard knows where each account stands right after a restart. A live
// header sample newer than the snapshot always wins; an expired window is
// ignored (fail open).
func applyQuotaSnapshot(authID, authIndex, label string, snap quotaSnapshot, now time.Time) {
	mu.Lock()
	defer mu.Unlock()
	l := ledgerLocked(accountKey(authID, authIndex))
	if authID != "" {
		l.AuthID = authID
	}
	if authIndex != "" {
		l.AuthIndex = authIndex
	}
	if label != "" {
		l.Label = label
	}
	if l.quotaSource == quotaSourceHeader && !l.quotaAt.Before(snap.CapturedAt) {
		return
	}
	if w := snap.FiveHour; windowStillLive(w, snap.CapturedAt, 5*time.Hour, now) {
		util := clampFraction(w.Utilization / 100)
		l.fiveHourUtil = util
		l.fiveHourUtilOK = true
		l.fiveHourStatus = ""
		if util >= 0.995 {
			l.fiveHourStatus = "rejected"
		}
		l.fiveHourReset = w.ResetsAt
		l.snapshotUntil = time.Time{}
		if w.ResetsAt.IsZero() {
			l.snapshotUntil = snap.CapturedAt.Add(5 * time.Hour)
		}
		l.lastCalibUtil = util
		l.lastCalibOK = true
		l.quotaSource = quotaSourceSnapshot
		l.quotaAt = snap.CapturedAt
	}
	if w := snap.SevenDay; windowStillLive(w, snap.CapturedAt, 7*24*time.Hour, now) {
		l.sevenDayUtil = clampFraction(w.Utilization / 100)
		l.sevenDayUtilOK = true
		l.sevenDayReset = w.ResetsAt
	}
}

func clampFraction(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
