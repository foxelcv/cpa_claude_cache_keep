package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	keepaliveHeaderKey = "X-Claude-Cache-Keepalive"
	keepaliveHeaderVal = "1"
	defaultWindowMin   = 300
	defaultReservePct  = 5
	maxQuotaSamples    = 5
)

type usageEvent struct {
	At        time.Time
	Units     int64
	Keepalive bool
}

type quotaSample struct {
	Seq           uint64
	Account       string
	At            time.Time
	Keepalive     bool
	Failed        bool
	Model         string
	HeaderOK      bool
	Util5h        float64
	Status5h      string
	Reset5h       time.Time
	RawUtil5h     string
	RawStatus5h   string
	RawReset5h    string
	Header7dOK    bool
	Util7d        float64
	Status7d      string
	Reset7d       time.Time
	RawUtil7d     string
	RawStatus7d   string
	RawReset7d    string
	UnifiedStatus string
	Units         int64
	CacheRead     int64
	CacheWrite    int64
}

type budgetSnapshot struct {
	AccountKey      string
	GuardMode       string
	QuotaSource     string
	WindowMin       int
	ReservePercent  int
	Budget          int64
	ObservedBudget  bool
	ChatUnits       int64
	KeepaliveUnits  int64
	ChatCap         int64
	KeepaliveCap    int64
	KeepaliveRemain int64
	ChatBlocked     bool
	ChatOverLimit   bool
	KeepalivePaused bool
	PauseReason     string
	LimitHitUntil   time.Time
	ResetAt         time.Time
	GuardChat       bool
	UsedPercent     float64
	UsedKnown       bool
	Used7dPercent   float64
	Used7dKnown     bool
	Reset7d         time.Time
	Status7d        string
	BlockAtPercent  int
}

var (
	// keepaliveInFlight counts keepalives running per account+model;
	// pingInFlight holds session ids with a ping running.
	keepaliveInFlight = map[string]int{}
	pingInFlight      = map[string]bool{}
	quotaSampleSeq    uint64
)

func isKeepaliveRequest(headers http.Header) bool {
	if headers == nil {
		return false
	}
	return strings.TrimSpace(headers.Get(keepaliveHeaderKey)) != ""
}

func withKeepaliveHeader(headers http.Header) http.Header {
	out := cloneHeader(headers)
	if out == nil {
		out = make(http.Header)
	}
	out.Set(keepaliveHeaderKey, keepaliveHeaderVal)
	return out
}

// weightedUnits follows CPA's Claude usage parsing: InputTokens is the raw
// input_tokens field, which already excludes cache reads and cache writes
// (0.9.4 and earlier subtracted the cache a second time).
func weightedUnits(model string, d pluginapi.UsageDetail) int64 {
	cacheRead, cacheWrite := cacheTokensFromDetail(d)
	uncached := d.InputTokens
	if uncached < 0 {
		uncached = 0
	}
	out := d.OutputTokens + d.ReasoningTokens
	if out < 0 {
		out = 0
	}
	// Approximate Anthropic/Claude Code session weighting:
	// uncached 1x, 1h cache write ~2x, cache read 0.1x, output/reasoning ~5x.
	units := uncached + cacheWrite*2 + cacheRead/10 + out*5
	return units * modelWeight(model)
}

// cacheTokensFromDetail returns cache read and cache write tokens. CPA sets
// CachedTokens to CacheCreationTokens when nothing was read, so it is only a
// fallback for hosts that report neither split field; a full cache miss is
// never counted as a read.
func cacheTokensFromDetail(d pluginapi.UsageDetail) (read, write int64) {
	read, write = d.CacheReadTokens, d.CacheCreationTokens
	if read == 0 && write == 0 && d.CachedTokens > 0 {
		read = d.CachedTokens
	}
	return read, write
}

func expensiveCacheWrite(read, write int64) bool {
	return write > 20000 && write > read
}

// One miss already paid for a 1h rewrite; keep pinging so that write can
// refresh. Pause only after two expensive keepalives in a row.
func applyKeepaliveCacheResult(item *session, read, write int64) {
	item.LastPingCacheRead, item.LastPingCacheWrite = read, write
	if expensiveCacheWrite(read, write) {
		item.PingMisses++
		item.PingMissStreak++
		if item.PingMissStreak >= 2 {
			item.PingExpensive = true
		}
		return
	}
	if read > 0 {
		item.PingHits++
		// The first hit after an account switch means the cache is rebuilt.
		item.CacheRebuildAt = time.Time{}
	}
	item.PingMissStreak = 0
	item.PingExpensive = false
}

func cacheVerdict(read, write int64) string {
	if read <= 0 && write <= 0 {
		return "—"
	}
	if write > read && write >= 20000 {
		return "未命中 · 写 " + formatUnits(write)
	}
	if read > 0 && write > 0 {
		return "命中 " + formatUnits(read) + " · 写 " + formatUnits(write)
	}
	if read > 0 {
		return "命中 " + formatUnits(read)
	}
	return "写 " + formatUnits(write)
}

func modelWeight(model string) int64 {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "opus"):
		return 5
	case strings.Contains(m, "haiku"):
		return 1
	default:
		return 1
	}
}

func headerGetCI(headers http.Header, name string) string {
	if headers == nil {
		return ""
	}
	if v := strings.TrimSpace(headers.Get(name)); v != "" {
		return v
	}
	for k, vals := range headers {
		if strings.EqualFold(k, name) && len(vals) > 0 {
			return strings.TrimSpace(vals[0])
		}
	}
	return ""
}

func parseUtilFraction(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, false
	}
	if v > 1.5 {
		v = v / 100
	}
	if v < 0 {
		v = 0
	}
	if v > 1 {
		v = 1
	}
	return v, true
}

func parseUnixTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if sec, err := strconv.ParseFloat(raw, 64); err == nil && sec > 1e8 {
		return time.Unix(int64(sec), 0).UTC()
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func parseQuotaSample(rec pluginapi.UsageRecord, now time.Time, keepalive bool) quotaSample {
	h := rec.ResponseHeaders
	rawUtil5h := headerGetCI(h, "Anthropic-Ratelimit-Unified-5h-Utilization")
	rawStatus5h := headerGetCI(h, "Anthropic-Ratelimit-Unified-5h-Status")
	rawReset5h := headerGetCI(h, "Anthropic-Ratelimit-Unified-5h-Reset")
	rawUtil7d := headerGetCI(h, "Anthropic-Ratelimit-Unified-7d-Utilization")
	rawStatus7d := headerGetCI(h, "Anthropic-Ratelimit-Unified-7d-Status")
	rawReset7d := headerGetCI(h, "Anthropic-Ratelimit-Unified-7d-Reset")
	sample := quotaSample{
		At:            now,
		Keepalive:     keepalive,
		Failed:        rec.Failed,
		Model:         rec.Model,
		RawUtil5h:     rawUtil5h,
		RawStatus5h:   strings.ToLower(rawStatus5h),
		RawReset5h:    rawReset5h,
		RawUtil7d:     rawUtil7d,
		RawStatus7d:   strings.ToLower(rawStatus7d),
		RawReset7d:    rawReset7d,
		UnifiedStatus: strings.ToLower(headerGetCI(h, "Anthropic-Ratelimit-Unified-Status")),
		Reset5h:       parseUnixTime(rawReset5h),
		Reset7d:       parseUnixTime(rawReset7d),
	}
	sample.CacheRead, sample.CacheWrite = cacheTokensFromDetail(rec.Detail)
	if rec.Failed {
		sample.Units = 0
	} else {
		sample.Units = weightedUnits(rec.Model, rec.Detail)
	}
	if v, ok := parseUtilFraction(rawUtil5h); ok {
		sample.Util5h = v
		sample.HeaderOK = true
	}
	if sample.RawStatus5h != "" {
		sample.Status5h = sample.RawStatus5h
		sample.HeaderOK = true
		if rawUtil5h == "" && sample.Status5h == "rejected" {
			sample.Util5h = 1
		}
	}
	if v, ok := parseUtilFraction(rawUtil7d); ok {
		sample.Util7d = v
		sample.Header7dOK = true
	}
	if sample.RawStatus7d != "" {
		sample.Status7d = sample.RawStatus7d
		sample.Header7dOK = true
	}
	return sample
}

func parseFiveHourUtilization(headers http.Header) (util float64, status string, ok bool) {
	sample := parseQuotaSample(pluginapi.UsageRecord{ResponseHeaders: headers}, time.Time{}, false)
	return sample.Util5h, sample.Status5h, sample.HeaderOK
}

func appendQuotaSampleLocked(l *accountLedger, sample quotaSample) {
	if !sample.HeaderOK && !sample.Failed && sample.Units <= 0 {
		return
	}
	quotaSampleSeq++
	sample.Seq = quotaSampleSeq
	sample.Account = l.displayLabel()
	l.quotaSamples = append(l.quotaSamples, sample)
	if extra := len(l.quotaSamples) - maxQuotaSamples; extra > 0 {
		l.quotaSamples = append([]quotaSample(nil), l.quotaSamples[extra:]...)
	}
}

// listQuotaSamples merges every account's recent samples, newest first.
func listQuotaSamples() []quotaSample {
	mu.Lock()
	defer mu.Unlock()
	var all []quotaSample
	for _, l := range ledgers {
		all = append(all, l.quotaSamples...)
	}
	// Seq, not At: timestamps can tie on coarse clocks (Windows).
	sort.Slice(all, func(i, j int) bool { return all[i].Seq > all[j].Seq })
	if len(all) > maxQuotaSamples {
		all = all[:maxQuotaSamples]
	}
	return all
}

func estimatePingUnits(item session) int64 {
	if item.LastPingUnits > 0 && !expensiveCacheWrite(item.LastPingCacheRead, item.LastPingCacheWrite) {
		return item.LastPingUnits
	}
	if item.LastChatUnits > 0 {
		est := item.LastChatUnits / 8
		if est < 1000 {
			est = 1000
		}
		return est
	}
	est := int64(len(item.Body) / 40)
	if est < 1000 {
		est = 1000
	}
	return est
}

// recordUsage attributes one upstream result to the account CPA actually
// used (rec.AuthID / rec.AuthIndex). Every account keeps its own window,
// calibration and cool-down, so one exhausted account never trips another.
func recordUsage(rec pluginapi.UsageRecord) (keepalive bool) {
	if !isClaudeUpstream(rec.Provider, rec.Model) && !isClaudeUpstream("", rec.Model) {
		return false
	}
	now := rec.RequestedAt
	if now.IsZero() {
		now = time.Now()
	}
	units := weightedUnits(rec.Model, rec.Detail)
	sample := parseQuotaSample(rec, now, false)
	if !rec.Failed {
		sample.Units = units
	}
	mu.Lock()
	defer mu.Unlock()
	l := ledgerForRecordLocked(rec, now)
	if rec.Failed {
		noteUsageFailureLocked(l, rec, time.Now())
	}
	// Only a keepalive in flight on this same account and model can own this
	// record; a chat on another account is never mistaken for one.
	keep := keepaliveInFlight[keepaliveSlot(l.Key, rec.Model)] > 0
	keepalive = keep
	sample.Keepalive = keep
	appendQuotaSampleLocked(l, sample)
	if sample.HeaderOK {
		if l.fiveHourUtilOK && sample.Util5h+0.05 < l.fiveHourUtil {
			// Window rolled over; previous units-per-percent no longer applies.
			l.unitsPerUtil = 0
			l.lastCalibOK = false
			l.lastCalibUtil = 0
		}
		if units > 0 && !rec.Failed && !keep && l.lastCalibOK && sample.Util5h > l.lastCalibUtil {
			delta := sample.Util5h - l.lastCalibUtil
			if delta >= 0.005 {
				calib := float64(units) / delta
				if l.unitsPerUtil <= 0 {
					l.unitsPerUtil = calib
				} else {
					l.unitsPerUtil = l.unitsPerUtil*0.65 + calib*0.35
				}
			}
		}
		l.fiveHourUtil = sample.Util5h
		l.fiveHourStatus = sample.Status5h
		l.fiveHourUtilOK = true
		l.quotaSource = quotaSourceHeader
		l.quotaAt = now
		l.snapshotUntil = time.Time{}
		l.lastCalibUtil = sample.Util5h
		l.lastCalibOK = true
		if !sample.Reset5h.IsZero() {
			l.fiveHourReset = sample.Reset5h
		}
		blockAt := float64(resolvedAccountSettingsLocked(l.Key).StopPercent) / 100
		if sample.Util5h < blockAt {
			l.quotaProbeUsed = false
		}
		if sample.Status5h == "rejected" || sample.Util5h >= 0.995 {
			until := now.Add(20 * time.Minute)
			if l.limitHitUntil.Before(until) {
				l.limitHitUntil = until
			}
		}
	}
	if sample.Header7dOK {
		l.sevenDayUtil = sample.Util7d
		l.sevenDayStatus = sample.Status7d
		l.sevenDayUtilOK = true
		if !sample.Reset7d.IsZero() {
			l.sevenDayReset = sample.Reset7d
		}
	}
	if units <= 0 && !rec.Failed {
		return
	}
	if units > 0 {
		l.usageEvents = append(l.usageEvents, usageEvent{At: now, Units: units, Keepalive: keep})
		trimUsageLocked(l, now)
	}
	if rec.Failed {
		return
	}
	if keep {
		// The session's ping result comes from its own host.model.execute
		// response (see pingSession), not from this shared stream.
		return
	}
	l.limitHitUntil = time.Time{}
	for _, item := range sessions {
		if item == nil || !strings.EqualFold(item.Model, rec.Model) {
			continue
		}
		if item.AuthID != "" && l.AuthID != "" && item.AuthID != l.AuthID {
			continue
		}
		if now.Sub(item.LastSeen) <= 2*time.Minute {
			item.LastChatUnits = units
		}
	}
	return
}

func keepaliveSlot(accountKey, model string) string {
	return accountKey + "\n" + strings.ToLower(strings.TrimSpace(model))
}

func expireFiveHourLocked(l *accountLedger, now time.Time) {
	if l.fiveHourReset.IsZero() {
		if l.snapshotUntil.IsZero() || now.Before(l.snapshotUntil) {
			return
		}
	} else if now.Before(l.fiveHourReset) {
		return
	}
	l.snapshotUntil = time.Time{}
	l.fiveHourUtil = 0
	l.fiveHourUtilOK = false
	l.fiveHourStatus = ""
	l.fiveHourReset = time.Time{}
	l.unitsPerUtil = 0
	l.lastCalibOK = false
	l.lastCalibUtil = 0
	l.quotaProbeUsed = false
}

func expireSevenDayLocked(l *accountLedger, now time.Time) {
	if l.sevenDayReset.IsZero() || now.Before(l.sevenDayReset) {
		return
	}
	l.sevenDayUtil = 0
	l.sevenDayUtilOK = false
	l.sevenDayStatus = ""
	l.sevenDayReset = time.Time{}
}

// shouldBlockChat checks the unowned ledger; kept for callers that do not
// know the selected account yet.
func shouldBlockChat(now time.Time, model string, headers http.Header, body []byte) bool {
	return shouldBlockChatForAccount(now, unownedAccountKey, model, headers, body)
}

// shouldBlockChatForAccount is local: it never contacts Anthropic. Only the
// account's actual 5h utilization (or local unit cap when headers are
// missing) trips it. Compact is allowed through. If chat and keepalive are
// both paused and no Reset time is known, one chat probe is allowed so the
// window cannot deadlock. An account nobody has seen fails open.
func shouldBlockChatForAccount(now time.Time, key, model string, headers http.Header, body []byte) bool {
	if isCompactRequest(headers, body) {
		return false
	}
	mu.Lock()
	defer mu.Unlock()
	l := ledgers[key]
	if l == nil {
		return false
	}
	snap := currentBudgetLocked(l, now)
	if !snap.GuardChat {
		l.quotaProbeUsed = false
		return false
	}
	if !snap.ChatOverLimit {
		l.quotaProbeUsed = false
		return false
	}
	if shouldAllowQuotaProbeLocked(l, snap) {
		l.quotaProbeUsed = true
		return false
	}
	return true
}

func shouldAllowQuotaProbeLocked(l *accountLedger, snap budgetSnapshot) bool {
	if l.quotaProbeUsed || !snap.ChatOverLimit || !snap.KeepalivePaused {
		return false
	}
	return l.fiveHourReset.IsZero()
}

func noteUsageFailureLocked(l *accountLedger, rec pluginapi.UsageRecord, now time.Time) {
	body := strings.ToLower(rec.Failure.Body)
	status := rec.Failure.StatusCode
	sessionHit := status == 429 || strings.Contains(body, "session limit") || strings.Contains(body, "rate_limit")
	weeklyHit := strings.Contains(body, "weekly limit")
	if !sessionHit && !weeklyHit {
		return
	}
	trimUsageLocked(l, now)
	chat, keep := sumUsageLocked(l)
	total := chat + keep
	if sessionHit && !weeklyHit && total > 0 && (l.observedBudget == 0 || total > l.observedBudget) {
		l.observedBudget = total
	}
	backoff := 20 * time.Minute
	if weeklyHit {
		backoff = 2 * time.Hour
	}
	until := now.Add(backoff)
	if l.limitHitUntil.Before(until) {
		l.limitHitUntil = until
	}
}

func trimUsageLocked(l *accountLedger, now time.Time) {
	window := windowDurationLocked()
	cut := now.Add(-window)
	i := 0
	for i < len(l.usageEvents) && l.usageEvents[i].At.Before(cut) {
		i++
	}
	if i > 0 {
		l.usageEvents = append([]usageEvent(nil), l.usageEvents[i:]...)
	}
}

func windowDurationLocked() time.Duration {
	min := cfg.WindowMinutes
	if min <= 0 {
		min = defaultWindowMin
	}
	return time.Duration(min) * time.Minute
}

func sumUsageLocked(l *accountLedger) (chat, keepalive int64) {
	for _, ev := range l.usageEvents {
		if ev.Keepalive {
			keepalive += ev.Units
			continue
		}
		chat += ev.Units
	}
	return chat, keepalive
}

// currentBudget reports the unowned ledger under the default settings. The
// per-account view is accountBudget.
func currentBudget(now time.Time) budgetSnapshot {
	return accountBudget(unownedAccountKey, now)
}

// accountBudget reports one account. An account that has never been seen
// gets a fresh ledger view, which fails open.
func accountBudget(key string, now time.Time) budgetSnapshot {
	mu.Lock()
	defer mu.Unlock()
	l := ledgers[key]
	if l == nil {
		l = &accountLedger{Key: key}
	}
	return currentBudgetLocked(l, now)
}

func currentBudgetLocked(l *accountLedger, now time.Time) budgetSnapshot {
	expireFiveHourLocked(l, now)
	expireSevenDayLocked(l, now)
	trimUsageLocked(l, now)
	chat, keep := sumUsageLocked(l)
	setting := resolvedAccountSettingsLocked(l.Key)
	reserve := 100 - setting.StopPercent
	windowMin := cfg.WindowMinutes
	if windowMin <= 0 {
		windowMin = defaultWindowMin
	}
	budget := cfg.FiveHourBudget
	observed := false
	if budget <= 0 && l.observedBudget > 0 {
		budget = l.observedBudget
		observed = true
	}
	snap := budgetSnapshot{
		AccountKey:     l.Key,
		WindowMin:      windowMin,
		ReservePercent: reserve,
		Budget:         budget,
		ObservedBudget: observed,
		ChatUnits:      chat,
		KeepaliveUnits: keep,
		GuardChat:      setting.GuardMode != guardModeOff,
		GuardMode:      setting.GuardMode,
		LimitHitUntil:  l.limitHitUntil,
		ResetAt:        l.fiveHourReset,
		Reset7d:        l.sevenDayReset,
		BlockAtPercent: setting.StopPercent,
		QuotaSource:    l.quotaSource,
	}
	if l.sevenDayUtilOK {
		snap.Used7dKnown = true
		snap.Used7dPercent = l.sevenDayUtil * 100
		snap.Status7d = l.sevenDayStatus
	}
	blockAt := float64(snap.BlockAtPercent) / 100
	if l.fiveHourUtilOK {
		snap.UsedKnown = true
		snap.UsedPercent = l.fiveHourUtil * 100
		if snap.GuardChat && l.fiveHourUtil >= blockAt {
			snap.ChatOverLimit = true
		}
		if l.fiveHourStatus == "rejected" || l.fiveHourUtil >= 0.995 {
			snap.KeepalivePaused = true
			snap.PauseReason = "5 小时额度已经用尽，保活也先停，等窗口回落"
		}
	}
	if !l.limitHitUntil.IsZero() && now.Before(l.limitHitUntil) && (l.fiveHourStatus == "rejected" || !l.fiveHourUtilOK) {
		snap.KeepalivePaused = true
		if snap.PauseReason == "" {
			snap.PauseReason = "刚撞到用量上限，保活先停，等窗口回落"
		}
	}
	interval := time.Duration(cfg.IntervalMinutes) * time.Minute
	if interval <= 0 {
		interval = 50 * time.Minute
	}
	floor := keepaliveFloorLocked(l.Key, now, interval, windowMin)
	if budget > 0 {
		snap.KeepaliveCap = budget * int64(reserve) / 100
		if snap.KeepaliveCap < floor {
			snap.KeepaliveCap = floor
		}
		if snap.KeepaliveCap > budget/2 {
			snap.KeepaliveCap = budget / 2
		}
		snap.ChatCap = budget - snap.KeepaliveCap
		if snap.ChatCap < 0 {
			snap.ChatCap = 0
		}
		if !snap.UsedKnown && snap.GuardChat && chat >= snap.ChatCap {
			snap.ChatOverLimit = true
		}
	} else {
		snap.KeepaliveCap = floor
	}
	if snap.ChatOverLimit && snap.GuardChat {
		snap.ChatBlocked = true
	}
	snap.KeepaliveRemain = snap.KeepaliveCap - keep
	if snap.KeepaliveRemain < 0 {
		snap.KeepaliveRemain = 0
	}
	return snap
}

// keepaliveFloorLocked sums the expected ping cost of the account's checked
// sessions. Sessions whose owner is not known yet count toward the unowned
// ledger only.
func keepaliveFloorLocked(key string, now time.Time, interval time.Duration, windowMin int) int64 {
	if interval <= 0 {
		return 0
	}
	pings := int64(time.Duration(windowMin)*time.Minute/interval + 1)
	if pings < 1 {
		pings = 1
	}
	var floor int64
	for _, item := range sessions {
		if item == nil || !item.Enabled || item.PingExpensive {
			continue
		}
		if sessionAccountKey(item) != key {
			continue
		}
		floor += estimatePingUnits(*item) * pings
	}
	return floor
}

func pickDueWithinBudget(due []session, remain int64) []session {
	if remain <= 0 || len(due) == 0 {
		return nil
	}
	out := make([]session, 0, len(due))
	left := remain
	for _, item := range due {
		if item.PingExpensive {
			continue
		}
		est := estimatePingUnits(item)
		if est > left {
			continue
		}
		out = append(out, item)
		left -= est
	}
	return out
}

func chatGuardResponse() pluginapi.RequestInterceptResponse {
	return chatGuardResponseFor(unownedAccountKey)
}

func chatGuardResponseFor(key string) pluginapi.RequestInterceptResponse {
	mu.Lock()
	var reset time.Time
	if l := ledgers[key]; l != nil {
		reset = l.fiveHourReset
	}
	mu.Unlock()
	msg := "CPA 对话已停在停线，等到 5 小时额度刷新或用量掉回停线以下。/compact 不受影响。"
	if !reset.IsZero() {
		msg = fmt.Sprintf("CPA 对话已停在停线，等到 5 小时额度刷新（%s）或用量掉回停线以下。/compact 不受影响。", formatTime(reset))
	}
	body, _ := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]string{
			"type":    "rate_limit_error",
			"message": msg,
		},
	})
	return pluginapi.RequestInterceptResponse{
		Terminate:  true,
		StatusCode: http.StatusTooManyRequests,
		ResponseHeaders: http.Header{
			"Content-Type": []string{"application/json; charset=utf-8"},
		},
		ResponseBody: body,
	}
}
