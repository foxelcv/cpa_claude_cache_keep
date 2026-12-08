package main

import (
	"bytes"
	"fmt"
	"hash/fnv"
	"html/template"
	"sort"
	"strconv"
	"strings"
	"time"
)

// pageView is everything the account-centric status page renders. Times
// are sent as RFC3339 so the panel browser formats them in its own zone;
// the *Text fields are a server-side fallback when scripts do not run.
type pageView struct {
	Version      string
	NowISO       string
	NowText      string
	IntervalMin  int
	MaxTokens    int
	MaxSessions  int
	IdleEvictMin int
	Retention    string
	ProbeCount   int

	AccountCount   int
	OKCount        int
	AtLineCount    int
	ExhaustedCount int
	SessionCount   int
	EnabledCount   int
	OffCount       int
	ErrorCount     int
	NextPingISO    string
	NextPingText   string
	HasNextPing    bool
	SubagentNote   string
	SummaryRev     string

	Banners  []bannerView
	NoAccts  bool
	NoSess   bool
	Accounts []accountView

	Defaults    settingsView
	HasQuotaLog bool
	QuotaLog    []quotaRow

	DiagLog   bool
	DiagSeen  int64
	DiagRows  []diagRow
	DiagUsage string
}

type diagRow struct {
	At    string
	Event string
	Main  string // one-line summary
	Extra string // second line: headers, preview, types
	Class string
}

type quotaRow struct {
	At       string
	Ago      string
	Kind     string
	Model    string
	HeaderOK bool
	Util5h   string
	Status5h string
	Reset5h  string
	Util7d   string
	Status7d string
	Unified  string
	Raw      string
	Cache    string
	RowClass string
}

type bannerView struct {
	Class string
	Role  string
	Text  string
}

type settingsView struct {
	StopPercent   int
	GuardMode     string
	GuardOff      bool
	GuardBlock    bool
	GuardMigrate  bool
	AutoKeepalive bool
}

type accountView struct {
	Key        string
	DomID      string
	Label      string
	Index      string
	Unowned    bool
	Status     string
	BadgeClass string
	BadgeIcon  string
	BadgeText  string
	Collapsed  bool

	Known       bool
	Util5h      int
	Util5hText  string
	BarClass    string
	HasReset5h  bool
	Reset5hISO  string
	Reset5hText string
	Known7d     bool
	Util7d      int
	Util7dText  string
	HasReset7d  bool
	Reset7dISO  string
	Reset7dText string
	StatusLine  string
	LineClass   string
	BudgetNote  string

	ShowMeters bool
	Settings   settingsView
	Inherited  bool

	SessionsN  int
	EnabledN   int
	OffN       int
	HitRate    string
	CanBulkOn  bool
	BulkOnN    int
	BulkOnOff  string
	CanBulkOff bool

	Sessions []sessionView
	Rev      string
	rank     int
	util     float64
}

type sessionView struct {
	ID          string
	Title       string
	TitleSource string
	Model       string
	Messages    string
	ShortID     string
	Enabled     bool
	RowClass    string
	Filter      string
	ChipText    string
	ChipClass   string
	ChipIcon    string
	ChipTitle   string
	Error       string
	HitText     string
	HitClass    string
	Verdict     string
	HasLastPing bool
	LastPingISO string
	LastPingTxt string
	NextState   string
	HasNext     bool
	NextISO     string
	NextText    string
	CanPing     bool
	PingReason  string
	CacheTTL    string
	BodySize    string
	SeenISO     string
	SeenText    string
	UsageLine   string
	UsageTip    string
	rank        int
	next        time.Time
	seen        time.Time
}

func renderStatusHTML() string {
	view := buildPageView(time.Now())
	var buf bytes.Buffer
	if err := statusTemplate.Execute(&buf, view); err != nil {
		return `<!doctype html><meta charset="utf-8"><title>缓存保活</title><p>页面渲染失败</p>`
	}
	return buf.String()
}

// renderShellHTML is the public resource page: the same page chrome with an
// empty view. The script fills it from the authenticated management route.
func renderShellHTML() string {
	page := renderStatusHTML()
	start := strings.Index(page, `<main id="view">`)
	end := strings.Index(page, `</main>`)
	if start < 0 || end < start {
		return `<!doctype html><meta charset="utf-8"><title>缓存保活</title><p>页面渲染失败</p>`
	}
	return page[:start] + `<main id="view" data-shell="1"><p class="cck-loading">正在连接管理接口…</p></main>` + page[end+len(`</main>`):]
}

func isoTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func shortClock(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.In(beijingZone).Format("01-02 15:04")
}

func settingsViewOf(s resolvedAccountSettings) settingsView {
	return settingsView{
		StopPercent:   s.StopPercent,
		GuardMode:     s.GuardMode,
		GuardOff:      s.GuardMode == guardModeOff,
		GuardBlock:    s.GuardMode == guardModeBlock,
		GuardMigrate:  s.GuardMode == guardModeMigrate,
		AutoKeepalive: s.AutoKeepalive,
	}
}

func revOf(v any) string {
	h := fnv.New64a()
	fmt.Fprintf(h, "%+v", v)
	return fmt.Sprintf("%x", h.Sum64())
}

func buildPageView(now time.Time) pageView {
	refreshMissingLabels(now)
	st := currentStatus()
	interval := time.Duration(st.IntervalMin) * time.Minute

	mu.Lock()
	type acctMeta struct {
		label, index string
	}
	metas := map[string]acctMeta{}
	for key, l := range ledgers {
		if l == nil {
			continue
		}
		metas[key] = acctMeta{label: l.displayLabel(), index: l.AuthIndex}
	}
	overridden := map[string]bool{}
	for key := range settingsState.Accounts {
		overridden[key] = true
	}
	labels := map[string]string{}
	for key, m := range metas {
		labels[key] = m.label
	}
	caps := hostCaps
	defaults := settingsViewOf(resolvedAccountSettingsLocked("\x00defaults"))
	mu.Unlock()

	view := pageView{
		Version:      st.Version,
		NowISO:       isoTime(now),
		NowText:      now.In(beijingZone).Format("15:04:05"),
		IntervalMin:  st.IntervalMin,
		MaxTokens:    st.MaxTokens,
		MaxSessions:  st.MaxSessions,
		IdleEvictMin: st.IdleEvictMin,
		Retention:    retentionText(st.RetentionHours, st.IdleEvictMin),
		SessionCount: len(st.Sessions),
		EnabledCount: st.EnabledCount,
		OffCount:     len(st.Sessions) - st.EnabledCount,
		HasNextPing:  !st.NextPingAt.IsZero(),
		NextPingISO:  isoTime(st.NextPingAt),
		NextPingText: shortClock(st.NextPingAt),
		Defaults:     defaults,
		HasQuotaLog:  len(st.QuotaLog) > 0,
		DiagLog:      diagLogEnabled(),
	}
	for _, item := range st.Sessions {
		if item.Probe && !item.Enabled {
			view.ProbeCount++
		}
	}
	view.SessionCount -= view.ProbeCount
	view.OffCount -= view.ProbeCount
	view.DiagRows, view.DiagSeen = buildDiagRows(now)
	c := usageCountersSnapshot()
	view.DiagUsage = fmt.Sprintf("用量记录 %d：主线程 %d · 子代理 %d · 辅助 %d · 无会话 %d · 保活 %d · 最近前缀 %s", c.Records, c.Main, c.Subagent, c.Helper, c.NoSession, c.Keepalive, dash(c.LastPrefix))
	if st.SubagentSkipped > 0 {
		view.SubagentNote = fmt.Sprintf("已跳过 %d 次子代理请求，不进保活名单（最近：%s %s）", st.SubagentSkipped, dash(st.LastSubagentKind), st.LastSubagentLabel)
	}
	for _, sample := range st.QuotaLog {
		view.QuotaLog = append(view.QuotaLog, buildQuotaRow(now, sample))
	}

	byAcct := map[string][]session{}
	for _, item := range st.Sessions {
		key := sessionAccountKey(&item)
		byAcct[key] = append(byAcct[key], item)
	}
	keys := map[string]bool{}
	for key := range metas {
		keys[key] = true
	}
	for key := range byAcct {
		keys[key] = true
	}
	ownedSeen := false
	for key := range keys {
		if key != unownedAccountKey {
			ownedSeen = true
		}
	}
	for key := range keys {
		if key == unownedAccountKey && len(byAcct[key]) == 0 && ownedSeen {
			continue // usage without an account, nothing to act on
		}
		acct := buildAccountView(key, metas[key].label, metas[key].index, byAcct[key], now, interval, labels, overridden[key])
		view.Accounts = append(view.Accounts, acct)
	}
	sort.SliceStable(view.Accounts, func(i, j int) bool {
		a, b := view.Accounts[i], view.Accounts[j]
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		if a.util != b.util {
			return a.util > b.util
		}
		return a.Label < b.Label
	})

	blocked, owned := 0, 0
	for _, a := range view.Accounts {
		if !a.Unowned {
			view.AccountCount++
			owned++
		}
		switch a.Status {
		case accountStatusOK:
			view.OKCount++
		case accountStatusAtLine:
			view.AtLineCount++
			blocked++
		case accountStatusExhausted:
			view.ExhaustedCount++
			blocked++
		}
		for _, s := range a.Sessions {
			if s.Error != "" {
				view.ErrorCount++
			}
		}
	}
	view.NoAccts = len(view.Accounts) == 0
	view.NoSess = len(st.Sessions) == 0

	if caps.Probed && !caps.ModelExecute {
		view.Banners = append(view.Banners, bannerView{Class: "danger", Role: "alert", Text: "当前 CPA 不支持按账号发保活（缺 host.model.execute），保活已停用。请升级 CPA。"})
	}
	if owned > 0 && blocked == owned {
		earliest := ""
		var at time.Time
		for _, a := range view.Accounts {
			if a.Unowned || !a.HasReset5h {
				continue
			}
			t, err := time.Parse(time.RFC3339, a.Reset5hISO)
			if err == nil && (at.IsZero() || t.Before(at)) {
				at, earliest = t, a.Label
			}
		}
		text := "所有账号都已到线或用尽，新对话会收到 429。"
		if earliest != "" {
			text += fmt.Sprintf("最早 %s（%s）恢复。", shortClock(at), earliest)
		}
		view.Banners = append(view.Banners, bannerView{Class: "danger", Role: "alert", Text: text})
	}
	if caps.Probed && !caps.RoutingPolicy {
		view.Banners = append(view.Banners, bannerView{Class: "warn", Role: "status", Text: "当前 CPA 版本不支持按账号分流：到线账号既不会自动换号，也不会被插件拦截（拦截方式暂不生效）。请升级 CPA。"})
	}
	if view.ErrorCount > 0 {
		view.Banners = append(view.Banners, bannerView{Class: "warn", Role: "status", Text: fmt.Sprintf("上一轮保活有 %d 路出错，见下方红字。", view.ErrorCount)})
	}
	view.SummaryRev = revOf([]any{view.AccountCount, view.OKCount, view.AtLineCount, view.ExhaustedCount, view.SessionCount, view.EnabledCount, view.ErrorCount, view.NextPingISO, view.Banners})
	return view
}

func buildAccountView(key, label, index string, items []session, now time.Time, interval time.Duration, labels map[string]string, overridden bool) accountView {
	snap := accountBudget(key, now)
	status := accountStatus(key, now)
	settings := resolvedAccountSettingsFor(key)
	a := accountView{
		Key:       key,
		DomID:     "acct-" + revOf(key)[:10],
		Label:     label,
		Index:     index,
		Unowned:   key == unownedAccountKey,
		Status:    status,
		Settings:  settingsViewOf(settings),
		Inherited: !overridden,
		Known:     snap.UsedKnown,
		Known7d:   snap.Used7dKnown,
	}
	if a.Label == "" {
		a.Label = key
	}
	if a.Index != "" && a.Label == "#"+a.Index {
		a.Index = ""
	}
	switch status {
	case accountStatusOK:
		a.BadgeClass, a.BadgeIcon, a.BadgeText, a.rank = "b-ok", "i-ok", "正常", 1
	case accountStatusAtLine:
		a.BadgeClass, a.BadgeIcon, a.BadgeText, a.rank = "b-warn", "i-warn", "到线", 0
	case accountStatusExhausted:
		a.BadgeClass, a.BadgeIcon, a.BadgeText, a.rank = "b-danger", "i-x", "已用尽", 2
		a.Collapsed = true
	default:
		a.BadgeClass, a.BadgeIcon, a.BadgeText, a.rank = "b-muted", "i-unknown", "待读取", 1
	}
	if a.Unowned {
		a.rank = 3
		a.Label = "未区分账号"
		if !snap.UsedKnown && !snap.Used7dKnown {
			a.BadgeClass, a.BadgeIcon, a.BadgeText = "b-muted", "i-unknown", "未归属"
			a.Label = "还没看到走哪个账号"
		}
	}
	a.ShowMeters = !a.Unowned || snap.UsedKnown || snap.Used7dKnown
	if snap.UsedKnown {
		a.util = snap.UsedPercent
		a.Util5h = clampPct(snap.UsedPercent)
		a.Util5hText = fmt.Sprintf("%.0f%%", snap.UsedPercent)
		switch {
		case snap.UsedPercent >= float64(settings.StopPercent):
			a.BarClass = "danger"
		case snap.UsedPercent >= float64(settings.StopPercent-10):
			a.BarClass = "warn"
		}
	} else {
		a.Util5hText = "待读取"
	}
	if !snap.ResetAt.IsZero() {
		a.HasReset5h, a.Reset5hISO, a.Reset5hText = true, isoTime(snap.ResetAt), shortClock(snap.ResetAt)
	}
	if snap.Used7dKnown {
		a.Util7d = clampPct(snap.Used7dPercent)
		a.Util7dText = fmt.Sprintf("%.0f%%", snap.Used7dPercent)
	} else {
		a.Util7dText = "—"
	}
	if !snap.Reset7d.IsZero() {
		a.HasReset7d, a.Reset7dISO, a.Reset7dText = true, isoTime(snap.Reset7d), shortClock(snap.Reset7d)
	}

	var hits, misses int
	for _, item := range items {
		sv := buildSessionView(item, now, interval, labels)
		if status == accountStatusAtLine && settings.GuardMode == guardModeBlock && sv.ChipText == "" {
			sv.ChipText, sv.ChipClass, sv.ChipIcon = "被拦截 · 等刷新", "b-warn", "i-pause"
		}
		a.Sessions = append(a.Sessions, sv)
		hits += item.PingHits
		misses += item.PingMisses
		a.SessionsN++
		if item.Enabled {
			a.EnabledN++
		} else {
			a.OffN++
		}
	}
	sort.SliceStable(a.Sessions, func(i, j int) bool {
		x, y := a.Sessions[i], a.Sessions[j]
		if x.rank != y.rank {
			return x.rank < y.rank
		}
		if x.rank == 1 && !x.next.Equal(y.next) {
			if x.next.IsZero() || y.next.IsZero() {
				return !x.next.IsZero()
			}
			return x.next.Before(y.next)
		}
		return x.seen.After(y.seen)
	})
	if hits+misses > 0 {
		a.HitRate = fmt.Sprintf("命中 %d%%", hits*100/(hits+misses))
	}
	a.BulkOnN = a.OffN
	a.CanBulkOn = a.OffN > 0 && !a.Unowned && status != accountStatusExhausted
	a.CanBulkOff = a.EnabledN > 0
	if status == accountStatusExhausted && a.OffN > 0 {
		a.BulkOnOff = "已用尽，刷新后再开"
	}

	blockedN := 0
	if status == accountStatusAtLine {
		blockedN = a.SessionsN
	}
	switch {
	case a.Unowned && a.SessionsN > 0:
		a.StatusLine, a.LineClass = "这些会话还没在 CPA 选号后出现过，下次对话后会归到对应账号，之后才能保活。", "info"
	case status == accountStatusAtLine && settings.GuardMode == guardModeBlock && blockedN == 0:
		a.StatusLine, a.LineClass = "已到停线：新会话改走其他号，此号上的对话会被拦截到刷新。/compact 仍放行。", "warn"
	case status == accountStatusAtLine && settings.GuardMode == guardModeBlock:
		a.StatusLine, a.LineClass = fmt.Sprintf("新会话已改走其他号；已在此号的 %d 个会话被拦截，等刷新保住缓存。/compact 仍放行。", blockedN), "warn"
	case status == accountStatusAtLine && settings.GuardMode == guardModeMigrate:
		a.StatusLine, a.LineClass = "新会话已改走其他号；已在此号的会话会迁到其他号（缓存需重建）。", "warn"
	case status == accountStatusAtLine:
		a.StatusLine, a.LineClass = "拦截已关：此号到线后仍会接收请求，由上游计费。", "warn"
	case status == accountStatusExhausted:
		line := snap.PauseReason
		if line == "" {
			line = "账号额度已用尽，保活先停。"
		}
		a.StatusLine, a.LineClass = line, "danger"
	}
	a.BudgetNote = fmt.Sprintf("对话 %s · 保活 %s（%d 小时窗口加权单位）", formatUnits(snap.ChatUnits), formatUnits(snap.KeepaliveUnits), (snap.WindowMin+59)/60)
	a.Rev = revOf(a)
	return a
}

func clampPct(v float64) int {
	switch {
	case v < 0:
		return 0
	case v > 100:
		return 100
	default:
		return int(v + 0.5)
	}
}

func buildSessionView(item session, now time.Time, interval time.Duration, labels map[string]string) sessionView {
	gate := effectiveKeepalive(item.ID, now)
	title, titleSource := item.displayTitle()
	sv := sessionView{
		ID:          item.ID,
		Title:       title,
		Model:       dash(item.Model),
		Messages:    dashInt(item.Info.MessageCount),
		ShortID:     shortID(item.ID),
		Enabled:     item.Enabled,
		Error:       item.LastPingError,
		Verdict:     cacheVerdict(item.LastPingCacheRead, item.LastPingCacheWrite),
		CanPing:     gate.Manual,
		PingReason:  gate.Reason,
		CacheTTL:    dash(item.Info.CacheTTL),
		BodySize:    formatBytes(len(item.Body)),
		SeenISO:     isoTime(item.LastSeen),
		SeenText:    shortClock(item.LastSeen),
		HasLastPing: !item.LastPingAt.IsZero(),
		LastPingISO: isoTime(item.LastPingAt),
		LastPingTxt: shortClock(item.LastPingAt),
		seen:        item.LastSeen,
	}
	sv.TitleSource = titleSource
	if u, ok := sessionUsageFor(item.ID); ok {
		sv.UsageLine, sv.UsageTip = usageLine(u)
	}
	if sv.Verdict == "—" {
		sv.Verdict = "尚无保活"
	}
	if n := item.PingHits + item.PingMisses; n > 0 {
		sv.HitText = fmt.Sprintf("命中 %d/%d", item.PingHits, n)
		pct := item.PingHits * 100 / n
		switch {
		case pct >= 80:
			sv.HitClass = "b-ok"
		case pct >= 50:
			sv.HitClass = "b-warn"
		default:
			sv.HitClass = "b-danger"
		}
	} else {
		sv.HitText, sv.HitClass = "—", "b-muted"
	}
	switch {
	case item.Enabled && !item.ColdAt.IsZero():
		sv.NextState = "缓存已过期，等下次对话"
	case !item.Enabled && !item.CompactOffAt.IsZero():
		sv.NextState = "压缩后已自动关闭"
	case !item.Enabled:
		sv.NextState = "未开启"
	case item.PingExpensive:
		sv.NextState = "已暂停"
	case !gate.Auto:
		sv.NextState = "手动"
		if !gate.Manual {
			sv.NextState = "已停"
		}
	default:
		next := sessionNextPingAt(item.LastSeen, item.LastPingAt, now, interval)
		sv.next = next
		if !next.IsZero() {
			sv.HasNext, sv.NextISO, sv.NextText = true, isoTime(next), shortClock(next)
		}
	}
	switch {
	case item.LastPingError != "":
		sv.ChipText, sv.ChipClass, sv.ChipIcon = "保活失败", "b-danger", "i-x"
	case !item.CacheRebuildAt.IsZero():
		from := labels[item.PreviousAuthID]
		if from == "" {
			from = "其他号"
		}
		to := labels[sessionAccountKey(&item)]
		if to == "" {
			to = "当前号"
		}
		sv.ChipText, sv.ChipClass, sv.ChipIcon = "已从 "+from+" 迁到 "+to+" · 缓存重建中", "b-info", "i-move"
		sv.ChipTitle = "同一个 Claude Code 会话这次被 CPA 分到了另一个号，新号上要重新写一次缓存；对话或保活第一次读到缓存后这个标记会消失。"
	case item.Enabled && !item.ColdAt.IsZero():
		sv.ChipText, sv.ChipClass, sv.ChipIcon = "重启期间缓存已过期", "b-warn", "i-pause"
		sv.ChipTitle = "CPA 重启时这段对话的缓存已经过期，自动保活先不打，免得整段重写缓存；下次对话后自动接上。也可以点立即保活手动续。"
	case item.PingExpensive:
		sv.ChipText, sv.ChipClass, sv.ChipIcon = "连续未命中，已暂停", "b-warn", "i-pause"
		sv.ChipTitle = "连续两次保活都没命中缓存，自动保活暂停，避免反复重写缓存；下次对话后恢复。"
	}
	switch {
	case item.Probe && !item.Enabled:
		sv.rank, sv.RowClass, sv.Filter = 3, "off", "probe"
	case item.LastPingError != "":
		sv.rank, sv.RowClass, sv.Filter = 0, "err", "err"
	case item.Enabled:
		sv.rank, sv.Filter = 1, "on"
	default:
		sv.rank, sv.RowClass, sv.Filter = 2, "off", "off"
	}
	return sv
}

func shortID(id string) string {
	r := []rune(id)
	if len(r) <= 6 {
		return id
	}
	return string(r[:4]) + "…"
}

func buildQuotaRow(now time.Time, sample quotaSample) quotaRow {
	row := quotaRow{
		At:       formatTime(sample.At),
		Ago:      formatAgo(now, sample.At),
		Model:    dash(sample.Model),
		HeaderOK: sample.HeaderOK,
		Util5h:   "未读到",
		Status5h: "—",
		Reset5h:  dash(formatTime(sample.Reset5h)),
		Util7d:   "—",
		Status7d: dash(sample.Status7d),
		Unified:  dash(sample.UnifiedStatus),
		RowClass: "miss",
	}
	switch {
	case sample.Failed:
		row.Kind = "失败"
		row.RowClass = "fail"
	case sample.Keepalive:
		row.Kind = "保活"
	default:
		row.Kind = "对话"
	}
	if sample.HeaderOK {
		row.Util5h = fmt.Sprintf("%.1f%%", sample.Util5h*100)
		row.Status5h = dash(sample.Status5h)
		row.RowClass = "ok"
		if sample.Failed || sample.Status5h == "rejected" {
			row.RowClass = "fail"
		}
	}
	if sample.Header7dOK {
		row.Util7d = fmt.Sprintf("%.1f%%", sample.Util7d*100)
	}
	var raw []string
	if sample.RawUtil5h != "" {
		raw = append(raw, "5h-utilization="+sample.RawUtil5h)
	}
	if sample.RawStatus5h != "" {
		raw = append(raw, "5h-status="+sample.RawStatus5h)
	}
	if sample.RawReset5h != "" {
		raw = append(raw, "5h-reset="+sample.RawReset5h)
	}
	if sample.RawUtil7d != "" {
		raw = append(raw, "7d-utilization="+sample.RawUtil7d)
	}
	if sample.RawStatus7d != "" {
		raw = append(raw, "7d-status="+sample.RawStatus7d)
	}
	if sample.RawReset7d != "" {
		raw = append(raw, "7d-reset="+sample.RawReset7d)
	}
	if sample.UnifiedStatus != "" {
		raw = append(raw, "unified="+sample.UnifiedStatus)
	}
	if len(raw) == 0 {
		row.Raw = "响应头里没有 Anthropic-Ratelimit-Unified-5h-*"
	} else {
		row.Raw = strings.Join(raw, " · ")
	}
	row.Cache = cacheVerdict(sample.CacheRead, sample.CacheWrite)
	return row
}

func dash(v string) string {
	if strings.TrimSpace(v) == "" {
		return "—"
	}
	return v
}

func dashInt(v int) string {
	if v <= 0 {
		return "—"
	}
	return fmt.Sprintf("%d", v)
}

func formatPercent(v float64, known bool) string {
	if !known {
		return "—"
	}
	return fmt.Sprintf("%.0f%%", v)
}

func formatUnits(n int64) string {
	if n <= 0 {
		return "0"
	}
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	if n < 1000000 {
		return fmt.Sprintf("%.1fK", float64(n)/1000)
	}
	return fmt.Sprintf("%.2fM", float64(n)/1000000)
}

func formatBytes(n int) string {
	if n <= 0 {
		return "—"
	}
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	if n < 1024*1024 {
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	}
	return fmt.Sprintf("%.2f MB", float64(n)/(1024*1024))
}

var beijingZone = time.FixedZone("CST", 8*3600)

func formatTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.In(beijingZone).Format("2006-01-02 15:04:05") + " 北京时间"
}

func formatAgo(now, then time.Time) string {
	if then.IsZero() {
		return ""
	}
	d := now.Sub(then)
	if d < 0 {
		d = 0
	}
	return humanDuration(d) + "前"
}

func formatUntil(now, then time.Time) string {
	if then.IsZero() {
		return ""
	}
	d := then.Sub(now)
	if d <= 0 {
		return "即将"
	}
	return humanDuration(d) + "后"
}

func humanDuration(d time.Duration) string {
	if d < time.Minute {
		sec := int(d.Seconds())
		if sec < 1 {
			sec = 1
		}
		return fmt.Sprintf("%d 秒", sec)
	}
	if d < time.Hour {
		return fmt.Sprintf("%d 分钟", int(d.Minutes()))
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	if m == 0 {
		return fmt.Sprintf("%d 小时", h)
	}
	return fmt.Sprintf("%d 小时 %d 分钟", h, m)
}

var statusTemplate = template.Must(template.New("status").Parse(statusHTML))

const statusHTML = `<!doctype html>
<html lang="zh-CN" data-theme="light">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Claude 缓存保活</title>
<script>
/* 主题只跟随面板：?theme= > postMessage > 同源面板 data-theme > 面板 localStorage > 浅色 */
(function(){
  var D=document.documentElement, mq=window.matchMedia?matchMedia('(prefers-color-scheme: dark)'):null;
  function norm(t){ if(t==='auto') return (mq&&mq.matches)?'dark':'light'; return t==='dark'?'dark':'light'; }
  function panelTheme(){
    var t=null;
    try{ var q=new URLSearchParams(location.search).get('theme'); if(q&&/^(light|white|dark|auto)$/.test(q)) return q; }catch(e){}
    try{ if(window.parent!==window){ t=window.parent.document.documentElement.getAttribute('data-theme'); } }catch(e){}
    if(!t){ try{ var s=JSON.parse(localStorage.getItem('cli-proxy-theme')||'null'); if(s&&s.state&&s.state.theme) t=s.state.theme; }catch(e){} }
    return t||'light';
  }
  var pushed=null;
  function apply(){ D.setAttribute('data-theme', norm(pushed||panelTheme())); }
  apply();
  window.cckTheme={apply:apply,set:function(t){pushed=t;apply();}};
  try{ if(window.parent!==window){ new MutationObserver(apply).observe(window.parent.document.documentElement,{attributes:true,attributeFilter:['data-theme','class']}); } }catch(e){}
  window.addEventListener('storage',function(e){ if(e.key==='cli-proxy-theme') apply(); });
  if(mq&&mq.addEventListener) mq.addEventListener('change',apply);
  window.addEventListener('message',function(e){
    if(e.source!==window.parent) return;
    try{ if(document.referrer && e.origin!==new URL(document.referrer).origin) return; }catch(x){ return; }
    var d=e.data; if(d&&d.type==='cpa:theme'&&/^(light|white|dark|auto)$/.test(d.theme)) window.cckTheme.set(d.theme);
  });
})();
</script>
<style>
:root, html[data-theme="light"]{
  color-scheme: light;
  --cck-bg:#ffffff; --cck-surface:#ffffff; --cck-surface-head:#f7f7f5; --cck-sunken:#f3f2ef;
  --cck-border:#e4e2dd; --cck-control-border:#8a857e;
  --cck-text:#2d2a26; --cck-text-2:#5f5a54; --cck-text-3:#6f6a63;
  --cck-primary:#2d2a26; --cck-on-primary:#ffffff; --cck-accent:#2f5fd0; --cck-focus:#2f5fd0;
  --cck-ok:#047857; --cck-ok-bg:#ecfdf3; --cck-warn:#8a4b08; --cck-warn-bg:#fff7e6;
  --cck-danger:#b42318; --cck-danger-bg:#fef1ef; --cck-info:#1d4ed8; --cck-info-bg:#eef3ff;
  --cck-track:#e9e7e2; --cck-bar-ok:#059669; --cck-bar-warn:#b45309; --cck-bar-danger:#b42318;
  --cck-stopline:#2d2a26; --cck-switch-on:#047857; --cck-switch-thumb-on:#ffffff;
  --cck-shadow:0 1px 2px rgb(0 0 0 / .06); --cck-pop-shadow:0 12px 26px rgb(0 0 0 / .14);
}
html[data-theme="dark"]{
  color-scheme: dark;
  --cck-bg:#151412; --cck-surface:#1d1b18; --cck-surface-head:#24211e; --cck-sunken:#191714;
  --cck-border:#3a3530; --cck-control-border:#7d766e;
  --cck-text:#f6f4f1; --cck-text-2:#c9c3bb; --cck-text-3:#a39c94;
  --cck-primary:#f6f4f1; --cck-on-primary:#151412; --cck-accent:#8fb0ff; --cck-focus:#8fb0ff;
  --cck-ok:#4ade80; --cck-ok-bg:#11281c; --cck-warn:#fbbf24; --cck-warn-bg:#2d2210;
  --cck-danger:#ff8a80; --cck-danger-bg:#341a17; --cck-info:#93b4ff; --cck-info-bg:#18213a;
  --cck-track:#34302b; --cck-bar-ok:#34d399; --cck-bar-warn:#f59e0b; --cck-bar-danger:#f87171;
  --cck-stopline:#f6f4f1; --cck-switch-on:#4ade80; --cck-switch-thumb-on:#151412;
  --cck-shadow:none; --cck-pop-shadow:0 14px 30px rgb(0 0 0 / .45);
}
*{box-sizing:border-box}
html,body{margin:0;background:var(--cck-bg);color:var(--cck-text)}
body{font:14px/1.5 system-ui,-apple-system,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif}
.num{font-variant-numeric:tabular-nums}
button,input{font:inherit;color:inherit}
button{cursor:pointer}
button:disabled{cursor:not-allowed;opacity:.55}
:focus-visible{outline:2px solid var(--cck-focus);outline-offset:2px}
svg.i{width:14px;height:14px;flex:none;vertical-align:-2px}
.sr{position:absolute;width:1px;height:1px;overflow:hidden;clip:rect(0 0 0 0);white-space:nowrap}
[hidden]{display:none!important}
main{max-width:1120px;margin:0 auto;padding:20px 24px 32px}
.top{display:flex;align-items:flex-start;justify-content:space-between;gap:16px;margin-bottom:12px}
h1{font-size:20px;font-weight:600;margin:0 0 4px;letter-spacing:-.01em}
.summary{display:flex;flex-wrap:wrap;gap:6px 14px;color:var(--cck-text-2);font-size:13px;align-items:center}
.summary b{color:var(--cck-text);font-weight:600}
.dot{display:inline-flex;align-items:center;gap:4px;font-weight:600}
.dot.ok{color:var(--cck-ok)} .dot.warn{color:var(--cck-warn)} .dot.danger{color:var(--cck-danger)}
.tools{display:flex;gap:8px;align-items:center;color:var(--cck-text-3);font-size:12px;white-space:nowrap}
.tools.stale{color:var(--cck-warn)}
.iconbtn{display:inline-grid;place-items:center;min-width:32px;height:32px;border-radius:8px;border:1px solid var(--cck-border);background:var(--cck-surface);color:var(--cck-text-2);padding:0 8px}
.iconbtn:hover{background:var(--cck-sunken)}
.iconbtn.busy svg{animation:spin 1s linear infinite}
@keyframes spin{to{transform:rotate(360deg)}}
.banner{display:flex;gap:10px;align-items:center;padding:10px 14px;border-radius:10px;margin:0 0 12px;font-size:13px}
.banner.warn{background:var(--cck-warn-bg);color:var(--cck-warn)}
.banner.danger{background:var(--cck-danger-bg);color:var(--cck-danger);font-weight:600}
.banner.info{background:var(--cck-info-bg);color:var(--cck-info)}
.filters{display:flex;gap:12px;align-items:center;margin:0 0 16px;flex-wrap:wrap}
.seg{display:inline-flex;border:1px solid var(--cck-control-border);border-radius:8px;overflow:hidden}
.seg button,.seg label{padding:5px 12px;font-size:13px;color:var(--cck-text-2);border:0;border-right:1px solid var(--cck-border);background:var(--cck-surface);cursor:pointer;display:inline-flex;align-items:center}
.seg>:last-child{border-right:0}
.seg [aria-pressed="true"],.seg label.on,.seg input:checked+span{background:var(--cck-primary);color:var(--cck-on-primary)}
.seg label{padding:0} .seg label span{padding:5px 10px}
.seg input{position:absolute;opacity:0;pointer-events:none}
.seg label:focus-within{outline:2px solid var(--cck-focus);outline-offset:-2px}
.seg .n{opacity:.8;margin-left:4px}
.select,.search{height:32px;border:1px solid var(--cck-control-border);border-radius:8px;background:var(--cck-surface);color:var(--cck-text);padding:0 10px;font-size:13px}
.search{margin-left:auto;min-width:220px}
.empty{border:1px dashed var(--cck-control-border);border-radius:10px;padding:16px;margin-bottom:14px;color:var(--cck-text-2);font-size:13px}
.empty b{color:var(--cck-text)}
code{background:var(--cck-sunken);border-radius:4px;padding:0 4px;font-size:12px}
.acct{background:var(--cck-surface);border:1px solid var(--cck-border);border-radius:10px;box-shadow:var(--cck-shadow);margin-bottom:14px}
.acct-head{background:var(--cck-surface-head);border-bottom:1px solid var(--cck-border);padding:14px 16px;border-radius:10px 10px 0 0;display:grid;grid-template-columns:1fr auto;gap:10px 24px}
.acct.collapsed .acct-head{border-bottom:0;border-radius:10px}
.acct.collapsed .acct-body,.acct.collapsed .meters,.acct.collapsed .bulk{display:none}
.acct-title{display:flex;align-items:center;gap:10px;flex-wrap:wrap;min-width:0}
.acct-title h2{font-size:16px;font-weight:600;margin:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;max-width:420px}
.acct.unowned h2{font-weight:500;color:var(--cck-text-2)}
.idx{color:var(--cck-text-3);font-size:12px}
.sub{color:var(--cck-text-2);font-size:13px}
.badge{display:inline-flex;align-items:center;gap:5px;font-size:12px;font-weight:600;padding:2px 8px;border-radius:999px;white-space:nowrap}
.b-ok{color:var(--cck-ok);background:var(--cck-ok-bg)}
.b-warn{color:var(--cck-warn);background:var(--cck-warn-bg)}
.b-danger{color:var(--cck-danger);background:var(--cck-danger-bg)}
.b-info{color:var(--cck-info);background:var(--cck-info-bg)}
.b-muted{color:var(--cck-text-2);background:var(--cck-sunken)}
.meters{grid-column:1/2;display:grid;grid-template-columns:28px minmax(160px,1fr) 64px auto;gap:6px 10px;align-items:center}
.mlabel{color:var(--cck-text-3);font-size:12px}
.meter{position:relative;height:8px;border-radius:999px;background:var(--cck-track)}
.meter.thin{height:4px}
.meter.unknown{background:repeating-linear-gradient(45deg,var(--cck-track) 0 6px,var(--cck-sunken) 6px 12px)}
.meter .fill{position:absolute;inset:0 auto 0 0;border-radius:999px;background:var(--cck-bar-ok)}
.meter .fill.warn{background:var(--cck-bar-warn)} .meter .fill.danger{background:var(--cck-bar-danger)}
.meter .stop{position:absolute;top:-4px;bottom:-4px;width:2px;margin-left:-1px;background:var(--cck-stopline);border-radius:1px}
.pct{font-weight:600;font-size:15px;text-align:right}
.pct.small{font-size:13px;font-weight:500;color:var(--cck-text-2)}
.mnote{color:var(--cck-text-2);font-size:13px}
.acct-actions{grid-column:2/3;grid-row:1/3;display:flex;gap:8px;align-items:flex-start;justify-content:flex-end;flex-wrap:wrap}
.statusline{grid-column:1/3;font-size:13px;display:flex;gap:6px;align-items:center}
.statusline.warn{color:var(--cck-warn)} .statusline.danger{color:var(--cck-danger)} .statusline.info{color:var(--cck-info)}
.btn{height:32px;padding:0 12px;border-radius:8px;border:1px solid var(--cck-control-border);background:var(--cck-surface);color:var(--cck-text);font-size:13px;display:inline-flex;align-items:center;gap:6px;white-space:nowrap}
.btn:hover:not(:disabled){background:var(--cck-sunken)}
.btn.primary{background:var(--cck-primary);color:var(--cck-on-primary);border-color:var(--cck-primary)}
.btn.ghost{border-color:transparent;background:transparent;color:var(--cck-text-2)}
.btn.danger{background:var(--cck-danger);border-color:var(--cck-danger);color:#ffffff}
html[data-theme="dark"] .btn.danger{color:#151412}
.btn.sm{height:28px;padding:0 10px;font-size:12px}
.btn[aria-expanded="true"]{background:var(--cck-sunken)}
.btn[aria-busy="true"]{opacity:.7}
.settings{border-bottom:1px solid var(--cck-border);background:var(--cck-sunken);padding:14px 16px;display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:16px}
.field .k{display:block;font-size:12px;color:var(--cck-text-2);margin-bottom:6px;font-weight:600}
.field .help{font-size:12px;color:var(--cck-text-3);margin-top:6px}
.field .help a,.field .help button{color:var(--cck-accent);background:none;border:0;padding:0;text-decoration:underline;font-size:12px}
.stepper{display:inline-flex;align-items:center;border:1px solid var(--cck-control-border);border-radius:8px;background:var(--cck-surface);height:32px}
.stepper button{border:0;background:none;width:30px;height:30px;color:var(--cck-text-2)}
.stepper input{width:48px;text-align:center;border:0;background:none;font-weight:600;-moz-appearance:textfield}
.stepper input::-webkit-inner-spin-button{-webkit-appearance:none}
.settings-foot{grid-column:1/4;display:flex;gap:10px;align-items:center}
.settings-foot .pre{color:var(--cck-warn);font-size:12px;display:flex;gap:6px;align-items:center;margin-right:auto}
.rows{display:grid;grid-template-columns:56px minmax(0,1fr) 180px 150px auto}
.rh,.r{display:contents}
.rh>div{font-size:12px;color:var(--cck-text-3);padding:8px 12px;border-bottom:1px solid var(--cck-border)}
.r>div{padding:10px 12px;border-bottom:1px solid var(--cck-border);min-height:58px;display:flex;flex-direction:column;justify-content:center;min-width:0}
.rows .r:last-child>div{border-bottom:0}
.r.err>div:first-child{box-shadow:inset 3px 0 0 var(--cck-danger)}
.r.off .title .t{color:var(--cck-text-2);font-weight:500}
.title{font-weight:600;white-space:nowrap;overflow:hidden;display:flex;gap:8px;align-items:center}
.title .t{overflow:hidden;text-overflow:ellipsis;cursor:text;border-radius:4px}
.title .t:hover{background:var(--cck-sunken)}
.title input{flex:1;min-width:0;height:28px;border:1px solid var(--cck-control-border);border-radius:6px;background:var(--cck-surface);padding:0 8px}
.src{color:var(--cck-text-3);font-size:12px;font-weight:400;opacity:0}
.r:hover .src,.r:focus-within .src{opacity:1}
.meta{font-size:13px;color:var(--cck-text-2);white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.rowerr{font-size:13px;color:var(--cck-danger);margin-top:2px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.rowerr.open{white-space:normal;word-break:break-all}
.switch{width:44px;height:44px;display:grid;place-items:center;background:none;border:0;padding:0}
.switch .track{width:34px;height:20px;border-radius:999px;border:1px solid var(--cck-control-border);background:var(--cck-sunken);position:relative;transition:background .16s}
.switch .track::after{content:"";position:absolute;top:2px;left:2px;width:14px;height:14px;border-radius:50%;background:var(--cck-control-border);transition:transform .16s cubic-bezier(.23,1,.32,1)}
.switch[aria-checked="true"] .track{background:var(--cck-switch-on);border-color:var(--cck-switch-on)}
.switch[aria-checked="true"] .track::after{transform:translateX(14px);background:var(--cck-switch-thumb-on)}
.switch[aria-busy="true"] .track{opacity:.5}
.switch.inline{width:auto;height:32px;display:inline-flex;gap:8px}
.chip{display:inline-flex;align-items:center;gap:4px;font-size:12px;font-weight:600;padding:1px 8px;border-radius:6px;width:max-content;max-width:100%;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.c2{font-size:12px;color:var(--cck-text-2);margin-top:3px}
.times{font-size:13px;color:var(--cck-text-2)} .times b{color:var(--cck-text);font-weight:500}
.ops{flex-direction:row!important;align-items:center;justify-content:flex-end!important;gap:4px;position:relative}
.more{width:32px;height:32px;border-radius:8px;border:1px solid transparent;background:transparent;color:var(--cck-text-2);display:grid;place-items:center;padding:0}
.more:hover,.more[aria-expanded="true"]{border-color:var(--cck-border);background:var(--cck-sunken)}
.menu{position:absolute;right:0;top:40px;z-index:3;min-width:160px;background:var(--cck-surface);border:1px solid var(--cck-border);border-radius:10px;box-shadow:var(--cck-pop-shadow);padding:6px}
.menu button{display:block;width:100%;text-align:left;border:0;background:none;padding:8px 10px;border-radius:6px;font-size:13px}
.menu button:hover,.menu button:focus{background:var(--cck-sunken)}
.menu hr{border:0;border-top:1px solid var(--cck-border);margin:4px 0}
.menu .danger{color:var(--cck-danger)}
.pop{position:absolute;right:0;top:40px;z-index:4;width:300px;background:var(--cck-surface);border:1px solid var(--cck-border);border-radius:10px;box-shadow:var(--cck-pop-shadow);padding:14px}
.pop h3{margin:0 0 6px;font-size:14px;overflow-wrap:anywhere}
.pop p{margin:0 0 12px;font-size:13px;color:var(--cck-text-2)}
.pop .acts{display:flex;justify-content:flex-end;gap:8px}
.empty-row{grid-column:1/-1;padding:12px 16px;color:var(--cck-text-3);font-size:13px}
.chev{transition:transform .2s}
.acct:not(.collapsed) .collapse .chev{transform:rotate(180deg)}
details.log{border:1px solid var(--cck-border);border-radius:10px;margin-top:6px;background:var(--cck-surface);color:var(--cck-text-2);font-size:13px}
details.log summary{padding:12px 16px;cursor:pointer}
details.log summary b{color:var(--cck-text);font-weight:600}
.logwrap{overflow-x:auto;padding:0 16px 12px}
.logwrap table{border-collapse:collapse;width:100%;font-size:12px}
.logwrap th,.logwrap td{text-align:left;padding:6px 8px;border-top:1px solid var(--cck-border);vertical-align:top}
.logwrap th{color:var(--cck-text-3);font-weight:500}
.logwrap tr.fail td{color:var(--cck-danger)}
.logwrap .raw{color:var(--cck-text-3);word-break:break-all}
.meta.usage{color:var(--cck-text-3);font-size:12px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.diagbar{display:flex;flex-wrap:wrap;gap:8px 14px;align-items:center;justify-content:space-between;padding:0 16px 10px;color:var(--cck-text-3);font-size:12px}
footer{margin-top:14px;color:var(--cck-text-3);font-size:12px;display:flex;flex-wrap:wrap;gap:4px 14px;align-items:center}
footer button.link{color:var(--cck-accent);background:none;border:0;padding:0;text-decoration:underline;font-size:12px}
.defaults{margin-top:10px;border:1px solid var(--cck-border);border-radius:10px}
.defaults .settings{border-bottom:0;border-radius:10px}
.toast{position:fixed;right:24px;bottom:24px;z-index:6;background:var(--cck-primary);color:var(--cck-on-primary);border-radius:10px;padding:10px 14px;font-size:13px;display:flex;gap:14px;align-items:center;box-shadow:var(--cck-pop-shadow);max-width:min(480px,calc(100vw - 48px))}
.toast:empty{display:none}
.toast.warn{background:var(--cck-warn-bg);color:var(--cck-warn);border:1px solid var(--cck-warn)}
.toast button{background:none;border:0;color:inherit;text-decoration:underline;font-weight:600;padding:0}
@media (max-width:760px){
  main{padding:14px 12px 24px}
  .top{flex-direction:column;gap:6px}
  .search{margin-left:0;min-width:0;flex:1}
  .acct-head{grid-template-columns:1fr}
  .acct-actions{grid-column:1;grid-row:auto;justify-content:flex-start}
  .meters{grid-column:1;grid-template-columns:24px minmax(0,1fr) 52px}
  .meters .mnote{grid-column:2/4}
  .settings{grid-template-columns:1fr}
  .settings-foot{grid-column:1}
  .rows{display:block}
  .rh{display:none}
  .r{display:grid;grid-template-columns:44px minmax(0,1fr) auto;border-bottom:1px solid var(--cck-border)}
  .rows .r:last-child{border-bottom:0}
  .r>div{border-bottom:0;min-height:0;padding:6px 8px}
  .r>div:nth-child(1){grid-row:1/4}
  .r>div:nth-child(2){grid-column:2/3}
  .r>div:nth-child(3),.r>div:nth-child(4){grid-column:2/4;flex-direction:row;gap:8px;align-items:center;flex-wrap:wrap;justify-content:flex-start}
  .r>div:nth-child(3) .c2{margin-top:0}
  .r>div:nth-child(5){grid-column:3/4;grid-row:1}
  .times span{margin-right:8px}
}
@media (prefers-reduced-motion: reduce){*{transition:none!important;animation:none!important}}
#cck-auth{border:1px solid var(--line,#ddd);border-radius:12px;padding:18px 20px;max-width:420px;background:var(--card,#fff);color:inherit}#cck-auth h2{margin:0 0 8px;font-size:16px}#cck-auth p{font-size:13px;margin:0 0 10px;opacity:.85}#cck-auth input{width:100%;box-sizing:border-box;padding:8px 10px;margin-bottom:10px;border:1px solid var(--line,#ccc);border-radius:8px;background:transparent;color:inherit}.cck-auth-err{color:#c0392b;opacity:1!important}.cck-loading{padding:24px;opacity:.7}
</style>
</head>
<body>
<svg width="0" height="0" style="position:absolute" aria-hidden="true">
  <symbol id="i-ok" viewBox="0 0 16 16"><circle cx="8" cy="8" r="5" fill="currentColor"/></symbol>
  <symbol id="i-unknown" viewBox="0 0 16 16"><circle cx="8" cy="8" r="4.5" fill="none" stroke="currentColor" stroke-width="1.6"/></symbol>
  <symbol id="i-warn" viewBox="0 0 16 16"><path d="M8 2 15 14H1z" fill="currentColor"/></symbol>
  <symbol id="i-x" viewBox="0 0 16 16"><path d="M3.5 3.5l9 9m0-9-9 9" stroke="currentColor" stroke-width="2.2" stroke-linecap="round"/></symbol>
  <symbol id="i-refresh" viewBox="0 0 16 16"><path d="M13 8a5 5 0 1 1-1.5-3.6M13 2.5v3h-3" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></symbol>
  <symbol id="i-gear" viewBox="0 0 16 16"><circle cx="8" cy="8" r="2.2" fill="none" stroke="currentColor" stroke-width="1.5"/><path d="M8 1.5v2M8 12.5v2M1.5 8h2M12.5 8h2M3.4 3.4l1.4 1.4M11.2 11.2l1.4 1.4M3.4 12.6l1.4-1.4M11.2 4.8l1.4-1.4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></symbol>
  <symbol id="i-chev" viewBox="0 0 16 16"><path d="M4 6l4 4 4-4" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></symbol>
  <symbol id="i-more" viewBox="0 0 16 16"><circle cx="3.5" cy="8" r="1.4" fill="currentColor"/><circle cx="8" cy="8" r="1.4" fill="currentColor"/><circle cx="12.5" cy="8" r="1.4" fill="currentColor"/></symbol>
  <symbol id="i-move" viewBox="0 0 16 16"><path d="M2 5h10l-2.5-2.5M14 11H4l2.5 2.5" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"/></symbol>
  <symbol id="i-pause" viewBox="0 0 16 16"><path d="M5 3v10M11 3v10" stroke="currentColor" stroke-width="2.2" stroke-linecap="round"/></symbol>
  <symbol id="i-check" viewBox="0 0 16 16"><path d="M3 8.5l3 3 7-7" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/></symbol>
</svg>
<main id="view">
  <header class="top" data-region="summary" data-rev="{{.SummaryRev}}">
    <div>
      <h1>Claude 缓存保活</h1>
      <div class="summary num">
        <span>{{.AccountCount}} 个账号：</span>
        <span class="dot ok"><svg class="i" aria-hidden="true"><use href="#i-ok"/></svg>{{.OKCount}} 正常</span>
        {{if .AtLineCount}}<span class="dot warn"><svg class="i" aria-hidden="true"><use href="#i-warn"/></svg>{{.AtLineCount}} 到线</span>{{end}}
        {{if .ExhaustedCount}}<span class="dot danger"><svg class="i" aria-hidden="true"><use href="#i-x"/></svg>{{.ExhaustedCount}} 已用尽</span>{{end}}
        <span>· 保活 <b>{{.EnabledCount}}</b> / {{.SessionCount}} 路</span>
        {{if .ErrorCount}}<span class="dot danger">· {{.ErrorCount}} 路出错</span>{{end}}
        {{if .HasNextPing}}<span>· 下次保活 <b><time datetime="{{.NextPingISO}}" data-fmt="hm">{{.NextPingText}}</time></b>（<time datetime="{{.NextPingISO}}" data-fmt="rel">—</time>）</span>{{end}}
      </div>
    </div>
    <div class="tools num" id="cck-updated">
      <span id="cck-age" data-at="{{.NowISO}}">{{.NowText}} 更新</span>
      <button class="iconbtn" type="button" id="cck-refresh" aria-label="立即刷新" title="立即刷新"><svg class="i" aria-hidden="true"><use href="#i-refresh"/></svg></button>
    </div>
  </header>
  <div data-region="banners" data-rev="{{.SummaryRev}}">
    {{range .Banners}}<div class="banner {{.Class}}" role="{{.Role}}"><svg class="i" aria-hidden="true"><use href="#i-warn"/></svg>{{.Text}}</div>{{end}}
    {{if .NoAccts}}<div class="empty"><b>CPA 里还没有 Claude 账号，也还没记下会话。</b> 去面板「认证文件」添加 Claude 账号后，这里会按账号列出。</div>
    {{else if .NoSess}}<div class="empty"><b>还没有记下 Claude 对话。</b> 把 Claude Code 指到 CPA，设置 <code>promptCacheTtl: "1h"</code>，聊一轮后会话会出现在对应账号下面。新会话默认不保活，可在账号设置里打开「自动保活」。</div>{{end}}
  </div>
  {{if not .NoSess}}
  <div class="filters">
    <div class="seg" role="group" aria-label="按状态筛选">
      <button type="button" data-filter="all" aria-pressed="true">全部<span class="n num">{{.SessionCount}}</span></button><button type="button" data-filter="on" aria-pressed="false">保活中<span class="n num">{{.EnabledCount}}</span></button><button type="button" data-filter="off" aria-pressed="false">未保活<span class="n num">{{.OffCount}}</span></button><button type="button" data-filter="err" aria-pressed="false">异常<span class="n num">{{.ErrorCount}}</span></button><button type="button" data-filter="probe" aria-pressed="false" title="不带会话 ID 的单句探测请求（Keep Rolling、开号测试等），不计入全部">探测<span class="n num">{{.ProbeCount}}</span></button>
    </div>
    <label class="sr" for="cck-acct">按账号筛选</label>
    <select class="select" id="cck-acct"><option value="">账号：全部</option>{{range .Accounts}}<option value="{{.DomID}}">{{.Label}}</option>{{end}}</select>
    <label class="sr" for="cck-q">搜索会话标题</label>
    <input class="search" id="cck-q" type="search" placeholder="搜索会话标题" autocomplete="off">
  </div>
  <p class="empty" id="cck-nomatch" hidden>没有符合条件的会话 · <button type="button" class="btn sm ghost" id="cck-clear">清除筛选</button></p>
  {{end}}
  <div id="cck-accounts">
  {{range .Accounts}}
  <section class="acct{{if .Unowned}} unowned{{end}}{{if .Collapsed}} collapsed{{end}}" id="{{.DomID}}" data-region="{{.DomID}}" data-rev="{{.Rev}}" data-key="{{.Key}}" data-label="{{.Label}}" data-default-collapsed="{{if .Collapsed}}1{{else}}0{{end}}" data-util="{{.Util5h}}" data-known="{{if .Known}}1{{else}}0{{end}}" aria-labelledby="{{.DomID}}-t">
    <div class="acct-head">
      <div class="acct-title">
        <span class="badge {{.BadgeClass}}"><svg class="i" aria-hidden="true"><use href="#{{.BadgeIcon}}"/></svg>{{.BadgeText}}</span>
        <h2 id="{{.DomID}}-t" title="{{.Label}}">{{.Label}}</h2>{{if .Index}}<span class="idx">#{{.Index}}</span>{{end}}
        <span class="sub num">{{.SessionsN}} 会话 · {{.EnabledN}} 保活中{{if .HitRate}} · {{.HitRate}}{{end}}{{if .Collapsed}}{{if .HasReset5h}} · 刷新 <time datetime="{{.Reset5hISO}}" data-fmt="hm">{{.Reset5hText}}</time>（<time datetime="{{.Reset5hISO}}" data-fmt="rel">—</time>）{{end}}{{end}}</span>
      </div>
      <div class="acct-actions">
        {{if not .Unowned}}<span class="bulk" style="display:contents">
        {{if .BulkOnOff}}<button class="btn sm" type="button" disabled title="{{.BulkOnOff}}">全部开启保活 ({{.BulkOnN}})</button>
        {{else if .CanBulkOn}}<button class="btn sm" type="button" data-act="bulk" data-on="1">全部开启保活 ({{.BulkOnN}})</button>{{end}}
        {{if .CanBulkOff}}<button class="btn sm ghost" type="button" data-act="bulk" data-on="0">全部关闭</button>{{end}}
        <button class="btn sm" type="button" data-act="settings" aria-expanded="false" aria-controls="{{.DomID}}-set"><svg class="i" aria-hidden="true"><use href="#i-gear"/></svg>设置</button>
        </span>{{end}}
        <button class="more collapse" type="button" data-act="collapse" aria-expanded="{{if .Collapsed}}false{{else}}true{{end}}" aria-label="折叠或展开 {{.Label}}"><svg class="i chev" aria-hidden="true"><use href="#i-chev"/></svg></button>
      </div>
      {{if .ShowMeters}}
      <div class="meters num">
        <span class="mlabel">5h</span>
        <div class="meter{{if not .Known}} unknown{{end}}" role="meter" aria-valuenow="{{.Util5h}}" aria-valuemin="0" aria-valuemax="100" aria-label="5 小时用量 {{.Util5hText}}，停线 {{.Settings.StopPercent}}%">{{if .Known}}<div class="fill {{.BarClass}}" style="width: {{.Util5h}}%"></div>{{end}}{{if not .Unowned}}<div class="stop" style="left: {{.Settings.StopPercent}}%"></div>{{end}}</div>
        <span class="pct">{{.Util5hText}}</span>
        <span class="mnote">停线 {{.Settings.StopPercent}}%{{if .HasReset5h}} · <time datetime="{{.Reset5hISO}}" data-fmt="hm">{{.Reset5hText}}</time> 刷新（<time datetime="{{.Reset5hISO}}" data-fmt="rel">—</time>）{{end}}</span>
        <span class="mlabel">7d</span>
        <div class="meter thin{{if not .Known7d}} unknown{{end}}" role="meter" aria-valuenow="{{.Util7d}}" aria-valuemin="0" aria-valuemax="100" aria-label="7 天用量 {{.Util7dText}}">{{if .Known7d}}<div class="fill" style="width: {{.Util7d}}%"></div>{{end}}</div>
        <span class="pct small">{{.Util7dText}}</span>
        <span class="mnote">{{if .HasReset7d}}<time datetime="{{.Reset7dISO}}" data-fmt="wd">{{.Reset7dText}}</time> 刷新{{end}}</span>
      </div>
      {{end}}
      {{if .StatusLine}}<div class="statusline {{.LineClass}}"><svg class="i" aria-hidden="true"><use href="#i-warn"/></svg>{{.StatusLine}}</div>{{end}}
    </div>
    <div class="acct-body">
    {{if not .Unowned}}
    <form class="settings" id="{{.DomID}}-set" hidden data-stop="{{.Settings.StopPercent}}" data-guard="{{.Settings.GuardMode}}" data-auto="{{if .Settings.AutoKeepalive}}1{{else}}0{{end}}" aria-label="{{.Label}} 的设置">
      <div class="field">
        <label class="k" for="{{.DomID}}-stop">停线</label>
        <span class="stepper num"><button type="button" data-step="-1" aria-label="停线减 1">−</button><input id="{{.DomID}}-stop" name="stop" type="number" min="60" max="99" value="{{.Settings.StopPercent}}" inputmode="numeric"><button type="button" data-step="1" aria-label="停线加 1">+</button></span> <span class="sub">%</span>
        <div class="help">用量真到这条线才拦；最后的额度留给保活。</div>
      </div>
      <fieldset class="field" style="border:0;margin:0;padding:0">
        <legend class="k">到线后已在此号的会话</legend>
        <div class="seg">
          <label><input type="radio" name="guard" value="off"{{if .Settings.GuardOff}} checked{{end}}><span>关闭拦截</span></label><label><input type="radio" name="guard" value="block"{{if .Settings.GuardBlock}} checked{{end}}><span>拦截等待</span></label><label><input type="radio" name="guard" value="migrate"{{if .Settings.GuardMigrate}} checked{{end}}><span>迁移到其他号</span></label>
        </div>
        <div class="help" data-guard-help>拦截等待：保住缓存，对话要等到刷新。迁移：马上换号，缓存要重建。关闭：到线也照常放行，由上游计费。</div>
      </fieldset>
      <div class="field">
        <span class="k">自动保活</span>
        <button class="switch inline" type="button" role="switch" name="auto" aria-checked="{{if .Settings.AutoKeepalive}}true{{else}}false{{end}}"><span class="track"></span><span class="sub">此号会话自动定时保活</span></button>
        <div class="help">{{if .Inherited}}继承默认值{{else}}此号单独设置 · <button type="button" data-act="acc-reset">恢复默认</button>{{end}}</div>
      </div>
      <div class="settings-foot">
        <span class="pre" data-precheck hidden><svg class="i" aria-hidden="true"><use href="#i-warn"/></svg><span></span></span>
        <button class="btn sm ghost" type="button" data-act="settings-cancel">取消</button><button class="btn sm primary" type="submit">保存</button>
      </div>
      <div class="help" style="grid-column:1/-1;font-size:12px;color:var(--cck-text-3)">{{.BudgetNote}}</div>
    </form>
    {{end}}
    {{if .Sessions}}
    <div class="rows" role="table" aria-label="{{.Label}} 的会话">
      <div class="rh" role="row"><div role="columnheader">保活</div><div role="columnheader">会话</div><div role="columnheader">缓存</div><div role="columnheader">保活时间</div><div role="columnheader"><span class="sr">操作</span></div></div>
      {{range .Sessions}}
      <div class="r {{.RowClass}}" role="row" id="s-{{.ID}}" data-id="{{.ID}}" data-filter="{{.Filter}}" data-title="{{.Title}}" data-on="{{if .Enabled}}1{{else}}0{{end}}">
        <div role="cell"><button class="switch" type="button" role="switch" data-act="toggle" aria-checked="{{if .Enabled}}true{{else}}false{{end}}" aria-label="保活：{{.Title}}"><span class="track"></span></button></div>
        <div role="cell">
          <div class="title"><span class="t" data-act="rename" title="{{.Title}}（点击改名）" tabindex="0">{{.Title}}</span>{{if eq .TitleSource "custom"}}<span class="src" title="自定义名">✎</span>{{else if eq .TitleSource "ai"}}<span class="src" title="Claude Code 生成的标题">AI</span>{{end}}{{if .ChipText}}<span class="chip {{.ChipClass}}"{{if .ChipTitle}} title="{{.ChipTitle}}"{{end}}><svg class="i" aria-hidden="true"><use href="#{{.ChipIcon}}"/></svg>{{.ChipText}}</span>{{end}}</div>
          <div class="meta num" title="TTL {{.CacheTTL}} · 请求体 {{.BodySize}} · 最近请求 {{.SeenText}}">{{.Model}} · {{.Messages}} 条 · {{.ShortID}} · 最近 <time datetime="{{.SeenISO}}" data-fmt="rel">{{.SeenText}}</time></div>
          {{if .UsageLine}}<div class="meta usage num" title="{{.UsageTip}}">{{.UsageLine}}</div>{{end}}
          {{if .Error}}<div class="rowerr" role="button" tabindex="0" data-act="err" title="{{.Error}}">{{.Error}}</div>{{end}}
        </div>
        <div role="cell"><span class="chip {{.HitClass}}">{{if eq .HitClass "b-ok"}}<svg class="i" aria-hidden="true"><use href="#i-check"/></svg>{{end}}{{.HitText}}</span><div class="c2 num" data-verdict>上次 {{.Verdict}}</div></div>
        <div role="cell" class="times num">
          <span>上次 <b>{{if .HasLastPing}}<time datetime="{{.LastPingISO}}" data-fmt="rel">{{.LastPingTxt}}</time>{{else}}—{{end}}</b></span>
          <span>{{if .HasNext}}下次 <b><time datetime="{{.NextISO}}" data-fmt="rel">{{.NextText}}</time></b>{{else}}{{.NextState}}{{end}}</span>
        </div>
        <div role="cell" class="ops">
          <button class="btn sm" type="button" data-act="ping"{{if not .CanPing}} disabled{{end}} title="{{if .PingReason}}{{.PingReason}}{{else}}立即续一次缓存{{end}}">立即保活</button>
          <button class="more" type="button" data-act="menu" aria-haspopup="menu" aria-expanded="false" aria-label="更多操作：{{.Title}}"><svg class="i" aria-hidden="true"><use href="#i-more"/></svg></button>
          <div class="menu" role="menu" hidden>
            <button type="button" role="menuitem" data-act="rename">改名</button>
            <button type="button" role="menuitem" data-act="copy">复制会话 ID</button>
            <hr>
            <button type="button" role="menuitem" class="danger" data-act="forget-ask">忘记…</button>
          </div>
          <div class="pop" role="alertdialog" aria-label="确认忘记" hidden>
            <h3>忘记「{{.Title}}」？</h3>
            <p>会删除保存的请求快照并停止保活；下次在 Claude Code 里对话时会重新记录。</p>
            <div class="acts"><button class="btn sm" type="button" data-act="pop-cancel">取消</button><button class="btn sm danger" type="button" data-act="forget">忘记</button></div>
          </div>
        </div>
      </div>
      {{end}}
    </div>
    {{else}}<div class="empty-row">暂无会话</div>{{end}}
    </div>
  </section>
  {{end}}
  </div>
  <details class="log" id="cck-log">
    <summary><b>额度与缓存记录</b> · {{if .HasQuotaLog}}最近 {{len .QuotaLog}} 条 · 含原始响应头{{else}}暂无记录{{end}}</summary>
    {{if .HasQuotaLog}}<div class="logwrap">
      <table>
        <thead><tr><th>时间</th><th>类型</th><th>模型</th><th>5h</th><th>7d</th><th>缓存</th><th>原始头</th></tr></thead>
        <tbody>{{range .QuotaLog}}<tr class="{{.RowClass}}"><td class="num">{{.At}}</td><td>{{.Kind}}</td><td>{{.Model}}</td><td class="num">{{.Util5h}} {{.Status5h}}</td><td class="num">{{.Util7d}}</td><td>{{.Cache}}</td><td class="raw">{{.Raw}}</td></tr>{{end}}</tbody>
      </table>
    </div>{{end}}
  </details>
  <details class="log" id="cck-diag">
    <summary><b>诊断</b> · 标题与会话识别 · 最近 {{len .DiagRows}} 条（共 {{.DiagSeen}}）· 日志 {{if .DiagLog}}开{{else}}关{{end}}</summary>
    <div class="diagbar"><span>{{.DiagUsage}}</span> <button class="btn sm" type="button" data-act="diag-log" data-on="{{if .DiagLog}}0{{else}}1{{end}}">{{if .DiagLog}}关闭诊断日志{{else}}开启诊断日志{{end}}</button></div>
    {{if .DiagRows}}<div class="logwrap">
      <table>
        <thead><tr><th>时间</th><th>类型</th><th>摘要</th><th>细节</th></tr></thead>
        <tbody>{{range .DiagRows}}<tr class="{{.Class}}"><td class="num">{{.At}}</td><td>{{.Event}}</td><td>{{.Main}}</td><td class="raw">{{.Extra}}</td></tr>{{end}}</tbody>
      </table>
    </div>{{end}}
  </details>
  <footer class="num">
    <span>间隔 {{.IntervalMin}} 分钟 · max_tokens {{.MaxTokens}} · 上限 {{.MaxSessions}} 路 · {{.Retention}}</span>
    <button type="button" class="link" data-act="defaults" aria-expanded="false" aria-controls="cck-defaults">默认设置</button>
    {{if .SubagentNote}}<span>{{.SubagentNote}}</span>{{end}}
    <span>v{{.Version}}</span>
    <span>不会显示 prompt 正文</span>
  </footer>
  <div class="defaults" id="cck-defaults" hidden>
    <form class="settings" data-defaults="1" data-stop="{{.Defaults.StopPercent}}" data-guard="{{.Defaults.GuardMode}}" data-auto="{{if .Defaults.AutoKeepalive}}1{{else}}0{{end}}" aria-label="默认设置">
      <div class="field">
        <label class="k" for="cck-def-stop">默认停线</label>
        <span class="stepper num"><button type="button" data-step="-1" aria-label="停线减 1">−</button><input id="cck-def-stop" name="stop" type="number" min="60" max="99" value="{{.Defaults.StopPercent}}"><button type="button" data-step="1" aria-label="停线加 1">+</button></span> <span class="sub">%</span>
      </div>
      <fieldset class="field" style="border:0;margin:0;padding:0">
        <legend class="k">默认拦截模式</legend>
        <div class="seg"><label><input type="radio" name="guard" value="off"{{if .Defaults.GuardOff}} checked{{end}}><span>关闭拦截</span></label><label><input type="radio" name="guard" value="block"{{if .Defaults.GuardBlock}} checked{{end}}><span>拦截等待</span></label><label><input type="radio" name="guard" value="migrate"{{if .Defaults.GuardMigrate}} checked{{end}}><span>迁移到其他号</span></label></div>
      </fieldset>
      <div class="field">
        <span class="k">默认自动保活</span>
        <button class="switch inline" type="button" role="switch" name="auto" aria-checked="{{if .Defaults.AutoKeepalive}}true{{else}}false{{end}}"><span class="track"></span><span class="sub">没单独设置的账号自动保活</span></button>
      </div>
      <div class="settings-foot"><span class="pre"></span><button class="btn sm ghost" type="button" data-act="defaults">取消</button><button class="btn sm primary" type="submit">保存默认</button></div>
    </form>
  </div>
</main>
<dialog id="cck-auth"><form method="dialog"><h2>连接管理接口</h2><p>此页面的数据和操作需要 CPA 管理密钥（登录 CPA 面板用的那个）。在面板里登录并勾选记住密码后会自动读取；手动输入一次后会保存在这个浏览器里。</p><p id="cck-auth-msg" class="cck-auth-err" hidden></p><input id="cck-key" type="password" autocomplete="off" placeholder="CPA Management Key" aria-label="CPA Management Key"><div class="settings-foot"><button class="btn sm primary" value="ok" type="submit">连接</button></div></form></dialog>
<div class="toast" id="cck-toast" role="status" aria-atomic="true"></div>
<script>
` + statusJS + `
</script>
</body>
</html>`

// statusJS drives the page: in-place region updates, theme already handled
// in <head>. Kept as plain ES2017 with no backticks (Go raw string).
const statusJS = `
(function(){
  'use strict';
  var STRIP=['toggle','on','forget','rename','name','ping','bulk','account','acc_stop','acc_guard','acc_auto','acc_reset','def_stop','def_guard','def_auto','stop','guard','diag_log'];
  var toastEl=document.getElementById('cck-toast'), toastTimer=0, lastOK=Date.now(), fails=0, inflight=null;
  var filt={f:'all',acct:'',q:''};
  try{ var sv=JSON.parse(sessionStorage.getItem('cck-filter')||'null'); if(sv) filt=Object.assign(filt,sv); }catch(e){}
  function $(s,r){ return (r||document).querySelector(s); }
  function $$(s,r){ return Array.prototype.slice.call((r||document).querySelectorAll(s)); }
  function urlWith(params){
    var u=new URL(location.href);
    STRIP.forEach(function(k){ u.searchParams.delete(k); });
    Object.keys(params||{}).forEach(function(k){ u.searchParams.set(k,params[k]); });
    return u.toString();
  }
  /* ---------- time formatting (panel browser's own zone) ---------- */
  function pad(n){ return (n<10?'0':'')+n; }
  function dur(ms){
    var m=Math.floor(Math.abs(ms)/60000);
    if(m<1) return '不到 1 分钟';
    if(m<60) return m+' 分钟';
    var h=Math.floor(m/60), r=m%60;
    if(h>=48) return Math.floor(h/24)+' 天';
    return r? h+' 小时 '+r+' 分' : h+' 小时';
  }
  function fmtTime(el,now){
    var d=new Date(el.getAttribute('datetime')); if(isNaN(d)) return;
    var kind=el.getAttribute('data-fmt'), t=new Date(now), txt;
    if(kind==='rel'){ var ms=d-t; txt=dur(ms)+(ms>=0?'后':'前'); }
    else if(kind==='wd'){ txt='周'+'日一二三四五六'.charAt(d.getDay())+' '+pad(d.getHours())+':'+pad(d.getMinutes()); }
    else { txt=pad(d.getHours())+':'+pad(d.getMinutes()); if(d.toDateString()!==t.toDateString()) txt=(d.getMonth()+1)+'/'+d.getDate()+' '+txt; }
    el.textContent=txt; el.title=d.toLocaleString();
  }
  function fmtAll(root){ var now=Date.now(); $$('time[data-fmt]',root).forEach(function(el){ fmtTime(el,now); }); }
  function tickAge(){
    var age=$('#cck-age'), tools=$('#cck-updated'); if(!age) return;
    var s=Math.max(0,Math.round((Date.now()-lastOK)/1000));
    var ago=s<60? s+' 秒前' : dur(s*1000)+'前';
    age.textContent=fails? '更新失败 · '+ago+'的数据' : ago+'更新';
    if(tools) tools.classList.toggle('stale',fails>0);
    var ban=$('#cck-offline');
    if(fails>=3 && !ban){
      ban=document.createElement('div'); ban.id='cck-offline'; ban.className='banner warn'; ban.setAttribute('role','status');
      var at=new Date(lastOK); ban.textContent='无法连接插件，显示的是 '+pad(at.getHours())+':'+pad(at.getMinutes())+' 的数据。';
      var top=$('header.top'); top.parentNode.insertBefore(ban,top.nextSibling);
    } else if(!fails && ban){ ban.remove(); }
    fmtAll(document);
  }
  /* ---------- collapse / filter state ---------- */
  function collapsedMap(){ try{ return JSON.parse(localStorage.getItem('cck-collapsed')||'{}')||{}; }catch(e){ return {}; } }
  function applyCollapsed(){
    var m=collapsedMap();
    $$('section.acct').forEach(function(sec){
      var k=sec.getAttribute('data-key')||'_unowned', v=m[k];
      var c= v===undefined ? sec.getAttribute('data-default-collapsed')==='1' : !!v;
      sec.classList.toggle('collapsed',c);
      var b=$('[data-act="collapse"]',sec); if(b) b.setAttribute('aria-expanded',c?'false':'true');
    });
  }
  function setCollapsed(sec,c){
    var m=collapsedMap(); m[sec.getAttribute('data-key')||'_unowned']=c?1:0;
    try{ localStorage.setItem('cck-collapsed',JSON.stringify(m)); }catch(e){}
    applyCollapsed();
  }
  function applyFilters(){
    try{ sessionStorage.setItem('cck-filter',JSON.stringify(filt)); }catch(e){}
    var q=(filt.q||'').trim().toLowerCase(), any=false, total=0, counts={all:0,on:0,off:0,err:0};
    $$('section.acct').forEach(function(sec){
      var rows=$$('.r',sec), shown=0;
      rows.forEach(function(r){
        var f=r.getAttribute('data-filter'); if(f!=='probe') counts.all++; counts[f]=(counts[f]||0)+1; if(f==='err' && r.getAttribute('data-on')==='1') counts.on++;
        var ok=((filt.f==='all'&&f!=='probe')||f===filt.f||(filt.f==='on'&&f==='err'&&r.getAttribute('data-on')==='1')) && (!q||(r.getAttribute('data-title')||'').toLowerCase().indexOf(q)>=0);
        r.hidden=!ok; if(ok) shown++;
      });
      total+=rows.length; if(shown) any=true;
      var hide=(filt.acct && sec.id!==filt.acct) || ((filt.f!=='all'||q) && !shown);
      sec.hidden=hide;
    });
    $$('[data-filter]').forEach(function(b){
      if(b.tagName!=='BUTTON') return;
      var k=b.getAttribute('data-filter'); b.setAttribute('aria-pressed',k===filt.f?'true':'false');
      var n=$('.n',b); if(n) n.textContent=counts[k]||0;
    });
    var acct=$('#cck-acct'); if(acct && acct.value!==filt.acct) acct.value=filt.acct;
    var qi=$('#cck-q'); if(qi && document.activeElement!==qi) qi.value=filt.q||'';
    var nm=$('#cck-nomatch'); if(nm) nm.hidden=!(total>0 && !any && (filt.f!=='all'||q||filt.acct));
  }
  /* ---------- region patching ---------- */
  function busy(el){
    return !!(el && ($('.menu:not([hidden])',el)||$('.pop:not([hidden])',el)||$('.title input',el)||$('form.settings:not([hidden])',el)));
  }
  function anyBusy(){ return busy(document.body) || !$('#cck-defaults').hidden; }
  function focusKey(){
    var a=document.activeElement; if(!a||a===document.body) return null;
    if(a.id) return {id:a.id};
    var row=a.closest('[data-id]'), sec=a.closest('section.acct');
    return {row:row&&row.id, sec:sec&&sec.id, act:a.getAttribute('data-act'), filter:a.getAttribute('data-filter')};
  }
  function restoreFocus(k){
    if(!k||document.activeElement&&document.activeElement!==document.body) return;
    var el=null;
    if(k.id) el=document.getElementById(k.id);
    else if(k.act){ var scope=(k.row&&document.getElementById(k.row))||(k.sec&&document.getElementById(k.sec)); if(scope) el=$('[data-act="'+k.act+'"]',scope); }
    if(el) el.focus({preventScroll:true});
  }
  function patch(nv){
    var fk=focusKey();
    var curIds=$$('section.acct').map(function(s){return s.id;}).join(','), newIds=$$('section.acct',nv).map(function(s){return s.id;}).join(',');
    var view=$('#view');
    if(view.hasAttribute('data-shell')){
      view.removeAttribute('data-shell'); view.innerHTML=nv.innerHTML;
      if($('#cck-defaults')) $('#cck-defaults').hidden=true;
    } else if(curIds!==newIds){
      if(anyBusy()) return;
      var defOpen=!$('#cck-defaults').hidden, logOpen=$('#cck-log')&&$('#cck-log').open, diagOpen=$('#cck-diag')&&$('#cck-diag').open;
      $('#view').innerHTML=nv.innerHTML;
      $('#cck-defaults').hidden=!defOpen; if($('#cck-log')) $('#cck-log').open=!!logOpen; if($('#cck-diag')) $('#cck-diag').open=!!diagOpen;
    } else {
      $$('[data-region]',nv).forEach(function(n){
        var id=n.getAttribute('data-region'), cur=$('[data-region="'+id+'"]');
        if(!cur||cur.getAttribute('data-rev')===n.getAttribute('data-rev')||busy(cur)) return;
        cur.replaceWith(document.importNode(n,true));
      });
      ['#cck-log','#cck-diag'].forEach(function(sel){
        var nl=$(sel,nv), cl=$(sel);
        if(nl&&cl){ var o=cl.open; cl.innerHTML=nl.innerHTML; cl.open=o; }
      });
    }
    applyCollapsed(); applyFilters(); fmtAll(document); restoreFocus(fk);
  }
  function load(resp){
    if(!resp.ok) throw new Error('HTTP '+resp.status);
    return resp.text().then(function(html){
      var doc=new DOMParser().parseFromString(html,'text/html'), nv=doc.getElementById('view');
      if(!nv) throw new Error('bad page');
      patch(nv); lastOK=Date.now(); fails=0; tickAge();
    });
  }
  function refresh(){
    if(inflight) return inflight;
    var rb=$('#cck-refresh'); if(rb) rb.classList.add('busy');
    inflight=mfetch('/view',null).then(load).catch(function(err){ if(err&&err.auth) return; fails++; tickAge(); })
      .then(function(){ inflight=null; var b=$('#cck-refresh'); if(b) b.classList.remove('busy'); });
    return inflight;
  }
  /* Reads and writes go to CPA's authenticated management routes (Bearer
     Management Key). The key comes, in order, from: this page's own saved key,
     the key the CPA panel remembers on this origin (cli-proxy-auth, enc::v2 or
     enc::v1), or a one-time prompt that is then saved in this browser. No
     request is sent without a key, so idle pages never count toward CPA's
     failed-login ban. Writes are POST and are never replayed by navigation. */
  var KEY_STORE='cck-mkey', mkey='', authOpen=false;
  var hostedPrefix=location.pathname.indexOf('/api/v1/plugin-host/')>=0?location.pathname.split('/api/v1/plugin-host/')[0]+'/api/v1/plugin-host':'';
  var mbase=hostedPrefix+'/v0/management/plugins/claude-cache-keepalive';
  function panelKey(){
    try{
      var raw=localStorage.getItem('cli-proxy-auth'); if(!raw) return '';
      var salt='cli-proxy-api-webui::secure-storage|'+location.host, pre=null;
      if(raw.indexOf('enc::v2::')===0) pre='enc::v2::';
      else if(raw.indexOf('enc::v1::')===0){ pre='enc::v1::'; salt+='|'+navigator.userAgent; }
      if(pre){
        var data=atob(raw.slice(pre.length)), mask=new TextEncoder().encode(salt), bytes=new Uint8Array(data.length);
        for(var i=0;i<data.length;i++) bytes[i]=data.charCodeAt(i)^mask[i%mask.length];
        raw=new TextDecoder().decode(bytes);
      }
      var o=JSON.parse(raw); o=o&&o.state?o.state:o;
      return o&&typeof o.managementKey==='string'?o.managementKey.trim():'';
    }catch(e){ return ''; }
  }
  function savedKey(){ try{ return localStorage.getItem(KEY_STORE)||''; }catch(e){ return ''; } }
  function askKey(msg){
    var d=document.getElementById('cck-auth'); if(!d||authOpen) return; authOpen=true;
    var m=document.getElementById('cck-auth-msg'); if(m){ m.textContent=msg||''; m.hidden=!msg; }
    d.addEventListener('close',function once(){ d.removeEventListener('close',once); authOpen=false;
      var k=document.getElementById('cck-key'); var v=(k.value||'').trim(); k.value='';
      if(v){ mkey=v; try{ localStorage.setItem(KEY_STORE,v); }catch(e){} refresh(); } });
    if(d.showModal) d.showModal(); else d.setAttribute('open','');
  }
  function mfetch(path,params){
    if(!mkey) mkey=savedKey()||panelKey();
    if(!mkey){ askKey(''); var e0=new Error('需要管理密钥'); e0.auth=true; return Promise.reject(e0); }
    var h={Authorization:'Bearer '+mkey};
    var opt={credentials:'same-origin',cache:'no-store',headers:h};
    if(params){ opt.method='POST'; h['Content-Type']='application/json'; opt.body=JSON.stringify({params:params}); }
    return fetch(mbase+path,opt).then(function(r){
      if(r.status===401||r.status===403){
        var bad=mkey; mkey=''; try{ if(localStorage.getItem(KEY_STORE)===bad) localStorage.removeItem(KEY_STORE); }catch(e){}
        return r.text().catch(function(){ return ''; }).then(function(t){
          var msg=r.status===403&&/banned/i.test(t)?'CPA 因多次密钥错误临时封禁了这个来源，请稍后再试。':'CPA 拒绝了这个管理密钥，请重新输入。';
          askKey(msg); var e=new Error('需要管理密钥'); e.auth=true; throw e; });
      }
      return r;
    });
  }
  function send(params){ var p={}; Object.keys(params||{}).forEach(function(k){ p[k]=String(params[k]); }); return mfetch('/actions',p); }
  function act(params){
    return send(params).then(load).catch(function(err){
      toast('操作失败：'+((err&&err.message)||'网络错误'),{warn:true}); return refresh();
    });
  }
  function toast(msg,opt){
    opt=opt||{}; clearTimeout(toastTimer); toastEl.className='toast'+(opt.warn?' warn':''); toastEl.textContent=msg;
    if(opt.undo){ var b=document.createElement('button'); b.type='button'; b.textContent='撤销'; b.onclick=function(){ toastEl.textContent=''; opt.undo(); }; toastEl.appendChild(b); }
    toastTimer=setTimeout(function(){ toastEl.textContent=''; },6000);
  }
  /* ---------- menus, rename, settings ---------- */
  function closePops(except){
    $$('.menu:not([hidden]),.pop:not([hidden])').forEach(function(m){
      if(m===except) return; m.hidden=true;
      var b=$('[data-act="menu"]',m.parentNode); if(b) b.setAttribute('aria-expanded','false');
    });
  }
  function startRename(row){
    var t=$('.title .t',row); if(!t||$('.title input',row)) return;
    var input=document.createElement('input'); input.value=row.getAttribute('data-title')||''; input.maxLength=120;
    input.setAttribute('aria-label','新名称（清空后恢复自动标题）');
    t.hidden=true; t.parentNode.insertBefore(input,t); input.focus(); input.select();
    var done=false;
    function finish(save){
      if(done) return; done=true;
      var v=input.value.trim(); input.remove(); t.hidden=false;
      if(save && v!==(row.getAttribute('data-title')||'')) act({rename:row.getAttribute('data-id'),name:v}).then(function(){ toast(v?'已改名':'已恢复自动标题'); });
      else t.focus();
    }
    input.addEventListener('keydown',function(e){ if(e.key==='Enter'){ e.preventDefault(); finish(true); } else if(e.key==='Escape'){ e.preventDefault(); finish(false); } });
    input.addEventListener('blur',function(){ finish(false); });
  }
  function formVals(form){
    var stop=parseInt($('input[name="stop"]',form).value,10);
    var g=$('input[name="guard"]:checked',form);
    return {stop:stop, guard:g?g.value:form.getAttribute('data-guard'), auto:$('[name="auto"]',form).getAttribute('aria-checked')==='true'?'1':'0'};
  }
  function resetForm(form){
    $('input[name="stop"]',form).value=form.getAttribute('data-stop');
    $$('input[name="guard"]',form).forEach(function(r){ r.checked=r.value===form.getAttribute('data-guard'); });
    $('[name="auto"]',form).setAttribute('aria-checked',form.getAttribute('data-auto')==='1'?'true':'false');
    precheck(form);
  }
  function precheck(form){
    var pre=$('[data-precheck]',form), sec=form.closest('section.acct'); if(!pre||!sec) return;
    var v=formVals(form), util=parseInt(sec.getAttribute('data-util'),10);
    var show=sec.getAttribute('data-known')==='1' && v.guard!=='off' && v.stop<=util && String(v.stop)!==form.getAttribute('data-stop');
    pre.hidden=!show; if(show) $('span',pre).textContent='当前已用 '+util+'%，保存后此号立即到线。';
  }
  function submitForm(form){
    var v=formVals(form), p={}, pre=form.getAttribute('data-defaults')?'def_':'acc_';
    if(isNaN(v.stop)||v.stop<60||v.stop>99){ toast('停线要在 60–99 之间',{warn:true}); return; }
    if(String(v.stop)!==form.getAttribute('data-stop')) p[pre+'stop']=v.stop;
    if(v.guard!==form.getAttribute('data-guard')) p[pre+'guard']=v.guard;
    if(v.auto!==form.getAttribute('data-auto')) p[pre+'auto']=v.auto;
    var close=function(){ form.hidden=true; var c=form.closest('section.acct'); var b=c?$('[data-act="settings"]',c):$('[data-act="defaults"]'); if(b) b.setAttribute('aria-expanded','false'); if(!c) $('#cck-defaults').hidden=true; };
    if(!Object.keys(p).length){ close(); return; }
    var sec=form.closest('section.acct');
    if(sec) p.account=sec.getAttribute('data-key');
    close();
    act(p).then(function(){ toast(sec?'已保存 '+sec.getAttribute('data-label')+' 的设置':'已保存默认设置'); });
  }
  document.addEventListener('submit',function(e){ var f=e.target.closest('form.settings'); if(!f) return; e.preventDefault(); submitForm(f); });
  document.addEventListener('input',function(e){
    if(e.target.id==='cck-q'){ filt.q=e.target.value; applyFilters(); return; }
    var f=e.target.closest('form.settings'); if(f) precheck(f);
  });
  document.addEventListener('change',function(e){
    if(e.target.id==='cck-acct'){ filt.acct=e.target.value; applyFilters(); return; }
    var f=e.target.closest('form.settings'); if(f) precheck(f);
  });
  document.addEventListener('click',function(e){
    var t=e.target;
    if(!t.closest('.menu,.pop,[data-act="menu"],[data-act="forget-ask"]')) closePops();
    if(t.closest('#cck-refresh')){ refresh(); return; }
    if(t.closest('#cck-clear')){ filt={f:'all',acct:'',q:''}; applyFilters(); return; }
    var fb=t.closest('button[data-filter]'); if(fb){ filt.f=fb.getAttribute('data-filter'); applyFilters(); return; }
    var step=t.closest('[data-step]');
    if(step){ var inp=$('input[name="stop"]',step.parentNode), n=(parseInt(inp.value,10)||90)+parseInt(step.getAttribute('data-step'),10); inp.value=Math.min(99,Math.max(60,n)); precheck(step.closest('form')); return; }
    var sw=t.closest('form.settings .switch[name="auto"]');
    if(sw){ sw.setAttribute('aria-checked',sw.getAttribute('aria-checked')==='true'?'false':'true'); return; }
    var el=t.closest('[data-act]'); if(!el||el.disabled) return;
    var a=el.getAttribute('data-act'), row=el.closest('[data-id]'), sec=el.closest('section.acct'), id=row&&row.getAttribute('data-id');
    switch(a){
    case 'toggle':
      var on=el.getAttribute('aria-checked')==='true';
      el.setAttribute('aria-busy','true');
      act({toggle:id,on:on?'0':'1'}); break;
    case 'ping':
      el.disabled=true; el.textContent='保活中…';
      act({ping:id}).then(function(){
        var r=document.getElementById('s-'+id); if(!r) return;
        var er=$('.rowerr',r), vd=$('[data-verdict]',r);
        if(er) toast('保活失败：'+er.textContent,{warn:true}); else toast('已保活 · '+(vd?vd.textContent:''));
      }); break;
    case 'bulk':
      var want=el.getAttribute('data-on'), prev={};
      $$('.r',sec).forEach(function(r){ prev[r.getAttribute('data-id')]=r.getAttribute('data-on'); });
      var changed=Object.keys(prev).filter(function(k){ return prev[k]!==want; });
      el.setAttribute('aria-busy','true'); el.textContent=want==='1'?'开启中…':'关闭中…';
      $$('.r .switch',sec).forEach(function(s){ s.setAttribute('aria-busy','true'); });
      var label=sec.getAttribute('data-label');
      act({bulk:sec.getAttribute('data-key'),on:want}).then(function(){
        toast('已为 '+label+(want==='1'?' 开启 ':' 关闭 ')+changed.length+' 路保活',{undo:function(){
          changed.reduce(function(p,k){ return p.then(function(){ return send({toggle:k,on:prev[k]}); }); },Promise.resolve())
            .then(refresh).then(function(){ toast('已撤销'); });
        }});
      }); break;
    case 'settings':
      var f=document.getElementById(sec.id+'-set'), open=f.hidden;
      f.hidden=!open; el.setAttribute('aria-expanded',open?'true':'false');
      if(open){ resetForm(f); if(sec.classList.contains('collapsed')) setCollapsed(sec,false); $('input[name="stop"]',f).focus(); }
      break;
    case 'settings-cancel':
      var fm=el.closest('form'); resetForm(fm); fm.hidden=true; var sb=$('[data-act="settings"]',sec); if(sb){ sb.setAttribute('aria-expanded','false'); sb.focus(); } break;
    case 'acc-reset':
      act({account:sec.getAttribute('data-key'),acc_reset:'1'}).then(function(){ toast('已恢复默认设置'); }); break;
    case 'collapse':
      setCollapsed(sec,!sec.classList.contains('collapsed')); break;
    case 'menu':
      var m=$('.menu',el.parentNode), willOpen=m.hidden; closePops(); m.hidden=!willOpen; el.setAttribute('aria-expanded',willOpen?'true':'false');
      if(willOpen) $('button',m).focus(); break;
    case 'rename':
      closePops(); startRename(row); break;
    case 'copy':
      closePops();
      if(navigator.clipboard) navigator.clipboard.writeText(id).then(function(){ toast('已复制会话 ID'); },function(){ toast('复制失败',{warn:true}); });
      break;
    case 'forget-ask':
      closePops(); var pop=$('.pop',row); pop.hidden=false; $('[data-act="pop-cancel"]',pop).focus(); break;
    case 'pop-cancel':
      el.closest('.pop').hidden=true; $('[data-act="menu"]',row).focus(); break;
    case 'forget':
      var title=row.getAttribute('data-title'); el.closest('.pop').hidden=true;
      act({forget:id}).then(function(){ toast('已忘记「'+title+'」'); }); break;
    case 'err':
      el.classList.toggle('open'); break;
    case 'diag-log':
      act({diag_log:el.getAttribute('data-on')}); break;
    case 'defaults':
      var d=$('#cck-defaults'), o=d.hidden; d.hidden=!o; $$('[data-act="defaults"]').forEach(function(b){ if(b.hasAttribute('aria-expanded')) b.setAttribute('aria-expanded',o?'true':'false'); });
      if(o){ resetForm($('form',d)); d.scrollIntoView({block:'nearest'}); } break;
    }
  });
  document.addEventListener('keydown',function(e){
    var t=e.target;
    if(e.key==='Escape'){
      var open=$('.menu:not([hidden]),.pop:not([hidden])');
      if(open){ var r=open.closest('[data-id]'); closePops(); var b=r&&$('[data-act="menu"]',r); if(b) b.focus(); e.preventDefault(); }
      return;
    }
    if((e.key==='Enter'||e.key===' ') && t.matches && t.matches('.title .t, .rowerr')){ e.preventDefault(); t.click(); return; }
    var menu=t.closest&&t.closest('.menu');
    if(menu && (e.key==='ArrowDown'||e.key==='ArrowUp')){
      var items=$$('button',menu), i=items.indexOf(t); e.preventDefault();
      items[(i+(e.key==='ArrowDown'?1:items.length-1))%items.length].focus();
    }
  });
  document.addEventListener('visibilitychange',function(){ if(!document.hidden) refresh(); });
  setInterval(function(){ if(!document.hidden && !anyBusy()) refresh(); },15000);
  setInterval(tickAge,5000);
  applyCollapsed(); applyFilters(); tickAge();
  if($('#view').hasAttribute('data-shell')) refresh();
})();
`

func retentionText(hours, idleMin int) string {
	out := "会话保留 " + strconv.Itoa(hours) + " 小时（重启不丢）"
	if hours <= 0 {
		out = "会话不按时间清理（重启不丢）"
	}
	if idleMin > 0 {
		out += " · 未勾选 " + strconv.Itoa(idleMin) + " 分钟后淘汰"
	}
	return out
}
