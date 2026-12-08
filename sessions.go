package main

import (
	"net/http"
	"sort"
	"strings"
	"time"
)

type session struct {
	ID                 string
	AuthID             string
	AuthIndex          string
	PreviousAuthID     string
	CacheRebuildAt     time.Time
	Label              string
	CustomLabel        bool
	AITitle            string
	Enabled            bool
	Model              string
	SourceFormat       string
	ToFormat           string
	Headers            http.Header
	Body               []byte
	SavedAt            time.Time
	LastSeen           time.Time
	LastPingAt         time.Time
	LastPingError      string
	LastChatUnits      int64
	LastPingUnits      int64
	LastPingCacheRead  int64
	LastPingCacheWrite int64
	PingMissStreak     int
	PingHits           int
	PingMisses         int
	PingExpensive      bool
	CompactOffAt       time.Time
	// ColdAt marks a restored session whose cache expired while CPA was
	// down: it stays checked but is not replayed until the next real turn.
	ColdAt time.Time
	// Probe marks a one-shot request without a Claude Code session id
	// (account probes, onboarding tests). Probes are listed apart and
	// evicted first.
	Probe   bool
	Info    bodyInfo
	bodyVer uint64
}

func upsertSession(model, sourceFormat, toFormat string, headers http.Header, body []byte) {
	upsertSessionOwned(model, sourceFormat, toFormat, headers, body, "", "")
}

// upsertSessionOwned saves the snapshot and records which account CPA picked.
// An empty owner keeps the known one; a different owner marks the cache as
// needing a rebuild on the new account.
func upsertSessionOwned(model, sourceFormat, toFormat string, headers http.Header, body []byte, authID, authIndex string) {
	if !isKeepaliveCandidate(body) {
		return
	}
	if isTitleRequest(body) {
		// Claude Code's naming request shares the session id; keep it out
		// of the snapshot so keepalive keeps replaying the real turn.
		return
	}
	if isCompactSummaryBody(body) {
		// The /compact (or auto-compact) summary request itself. The user
		// may compact and walk away for hours, so stop keepalive right now
		// instead of waiting for a next turn that may never come. The
		// snapshot keeps the last real turn.
		compactSessionOff(claudeSessionID(headers, body), contentSessionKeyFor(model, body, accountKey(authID, authIndex)), time.Now())
		return
	}
	kind := subagentKind(headers, body)
	now := time.Now()
	info := inspectBody(body)
	label := sessionLabel(body)
	compact := looksLikeCompact(firstUserText(body))
	sid := claudeSessionID(headers, body)
	contentID := contentSessionKeyFor(model, body, accountKey(authID, authIndex))
	probe := sid == "" && isProbeBody(body)
	flush := false
	defer func() {
		if flush {
			writeSavedTitles()
		}
	}()
	mu.Lock()
	defer mu.Unlock()
	if kind != "" {
		subagentSkipped++
		lastSubagentAt = now
		lastSubagentKind = kind
		lastSubagentLabel = label
		return
	}
	id := resolveSessionIDLocked(sid, contentID)
	flush, titlesDirty = titlesDirty, false
	if existing, ok := sessions[id]; ok {
		if !existing.CustomLabel && !(compact && strings.TrimSpace(existing.Label) != "" && !isWrapperLabel(existing.Label)) {
			existing.Label = label
		}
		existing.Model = model
		existing.SourceFormat = sourceFormat
		existing.ToFormat = toFormat
		existing.Headers = cloneHeader(headers)
		existing.Body = append([]byte(nil), body...)
		existing.SavedAt = now
		existing.LastSeen = now
		existing.Info = info
		existing.PingMissStreak = 0
		existing.PingExpensive = false
		existing.ColdAt = time.Time{}
		existing.Probe = probe
		existing.bodyVer = nextBodyVerLocked()
		setSessionOwnerLocked(existing, authID, authIndex, sid != "", now)
		sessionsDirty = true
		return
	}
	if sessions == nil {
		sessions = map[string]*session{}
	}
	evictSessionsLocked(now, cfg.MaxSessions-1)
	sessions[id] = &session{
		ID:           id,
		Label:        label,
		Enabled:      false,
		Model:        model,
		SourceFormat: sourceFormat,
		ToFormat:     toFormat,
		Headers:      cloneHeader(headers),
		Body:         append([]byte(nil), body...),
		SavedAt:      now,
		LastSeen:     now,
		Info:         info,
		AuthID:       authID,
		AuthIndex:    authIndex,
		AITitle:      takePendingTitleLocked(id),
		Probe:        probe,
		bodyVer:      nextBodyVerLocked(),
	}
	restoreTitleLocked(sessions[id])
	sessionsDirty = true
}

// Only a session with a Claude Code session id can really move: without one
// the key already includes the account, so the same text on another account
// is another session, never a migration.
func setSessionOwnerLocked(item *session, authID, authIndex string, hasSID bool, now time.Time) {
	if authID == "" && authIndex == "" {
		return
	}
	if prev := sessionAccountKey(item); hasSID && prev != unownedAccountKey && prev != accountKey(authID, authIndex) {
		item.PreviousAuthID = prev
		item.CacheRebuildAt = now
	}
	item.AuthID = authID
	item.AuthIndex = authIndex
}

func resolveSessionIDLocked(sid, contentID string) string {
	id := contentID
	if sid != "" {
		id = sidSessionKey(sid)
	}
	if _, ok := sessions[id]; ok {
		return id
	}
	if sid != "" {
		if old, ok := sessions[contentID]; ok && contentID != id {
			rekeySessionLocked(old, id)
			return id
		}
	}
	return id
}

func rekeySessionLocked(item *session, newID string) {
	if item == nil || newID == "" || item.ID == newID {
		return
	}
	oldID := item.ID
	if moveSavedTitleLocked(oldID, newID) {
		titlesDirty = true
	}
	if dest, ok := sessions[newID]; ok && dest != item {
		if !dest.CustomLabel && item.CustomLabel {
			dest.CustomLabel = true
			dest.Label = item.Label
		}
		if dest.AITitle == "" {
			dest.AITitle = item.AITitle
		}
		if item.Enabled {
			dest.Enabled = true
			dest.CompactOffAt = time.Time{}
		}
		if dest.LastPingAt.Before(item.LastPingAt) {
			dest.LastPingAt = item.LastPingAt
		}
		delete(sessions, oldID)
		sessionsDirty = true
		return
	}
	delete(sessions, oldID)
	sessionsDirty = true
	item.ID = newID
	if t := takePendingTitleLocked(newID); t != "" {
		item.AITitle = t
	}
	restoreTitleLocked(item)
	if sessions == nil {
		sessions = map[string]*session{}
	}
	sessions[newID] = item
}

// compactSessionOff turns keepalive off for the session a compact summary
// request belongs to. It never creates or rekeys a session.
func compactSessionOff(sid, contentID string, now time.Time) bool {
	mu.Lock()
	defer mu.Unlock()
	item, ok := sessions[contentID]
	if sid != "" {
		if byID, found := sessions[sidSessionKey(sid)]; found {
			item, ok = byID, true
		}
	}
	if !ok || item == nil {
		return false
	}
	item.LastSeen = now
	if !item.Enabled {
		return false
	}
	item.Enabled = false
	item.CompactOffAt = now
	sessionsDirty = true
	return true
}

func setSessionEnabled(id string, enabled bool) bool {
	mu.Lock()
	defer mu.Unlock()
	item, ok := sessions[id]
	if !ok {
		return false
	}
	item.Enabled = enabled
	item.CompactOffAt = time.Time{}
	sessionsDirty = true
	if enabled {
		item.LastPingError = ""
	}
	return true
}

func forgetSession(id string) bool {
	mu.Lock()
	defer mu.Unlock()
	if _, ok := sessions[id]; !ok {
		return false
	}
	delete(sessions, id)
	sessionsDirty = true
	return true
}

func renameSession(id, name string) bool {
	name = sanitizeSessionName(name)
	mu.Lock()
	item, ok := sessions[id]
	if !ok {
		mu.Unlock()
		return false
	}
	if name == "" {
		item.CustomLabel = false
		item.Label = sessionLabel(item.Body)
	} else {
		item.CustomLabel = true
		item.Label = name
	}
	sessionsDirty = true
	changed := rememberTitleLocked(id, nil, &name, time.Now())
	mu.Unlock()
	if changed {
		writeSavedTitles()
	}
	return true
}

func sanitizeSessionName(name string) string {
	name = strings.TrimSpace(name)
	var b strings.Builder
	for _, r := range name {
		if r < 32 || r == 127 {
			continue
		}
		b.WriteRune(r)
	}
	return truncateRunes(b.String(), 42)
}

func dueSnapshots(now time.Time, interval time.Duration) []session {
	mu.Lock()
	defer mu.Unlock()
	out := make([]session, 0, len(sessions))
	for _, item := range sessions {
		if item == nil || !item.Enabled || len(item.Body) == 0 {
			continue
		}
		if item.PingExpensive || !item.ColdAt.IsZero() {
			continue
		}
		if !sessionDue(item.LastSeen, item.LastPingAt, now, interval) {
			continue
		}
		out = append(out, cloneSession(item))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LastSeen.After(out[j].LastSeen)
	})
	return out
}

func cloneSessionByID(id string) (session, bool) {
	mu.Lock()
	defer mu.Unlock()
	item, ok := sessions[id]
	if !ok || item == nil {
		return session{}, false
	}
	return cloneSession(item), true
}

func listSessions() []session {
	mu.Lock()
	defer mu.Unlock()
	out := make([]session, 0, len(sessions))
	for _, item := range sessions {
		if item == nil {
			continue
		}
		out = append(out, cloneSession(item))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LastSeen.After(out[j].LastSeen)
	})
	return out
}

func recordSessionPing(id string, pingedAt time.Time, pingErr error) {
	mu.Lock()
	defer mu.Unlock()
	item, ok := sessions[id]
	if !ok {
		return
	}
	sessionsDirty = true
	if pingErr != nil {
		item.LastPingError = pingErr.Error()
		return
	}
	item.LastPingAt = pingedAt
	item.LastPingError = ""
}

func evictSessionsLocked(now time.Time, keep int) {
	if keep < 0 {
		keep = 0
	}
	before := len(sessions)
	defer func() {
		if len(sessions) != before {
			sessionsDirty = true
		}
	}()
	pruneExpiredLocked(now)
	idle := time.Duration(cfg.IdleEvictMinutes) * time.Minute
	if idle > 0 {
		for id, item := range sessions {
			if item == nil {
				delete(sessions, id)
				continue
			}
			if item.Enabled {
				continue
			}
			if now.Sub(item.LastSeen) >= idle {
				delete(sessions, id)
			}
		}
	}
	// Over the cap, drop probes first, then unchecked (not keepalive),
	// then the least-recently-seen session. Keepalive rows stay until
	// nothing else can be replaced.
	for len(sessions) > keep {
		probeID := ""
		var probeSeen time.Time
		for id, item := range sessions {
			if item != nil && item.Probe && !item.Enabled && (probeID == "" || item.LastSeen.Before(probeSeen)) {
				probeID, probeSeen = id, item.LastSeen
			}
		}
		if probeID != "" {
			delete(sessions, probeID)
			continue
		}
		dropID := ""
		var dropSeen time.Time
		dropEnabled := true
		for id, item := range sessions {
			if item == nil {
				dropID = id
				break
			}
			if dropID == "" {
				dropID = id
				dropSeen = item.LastSeen
				dropEnabled = item.Enabled
				continue
			}
			if item.Enabled != dropEnabled {
				if !item.Enabled && dropEnabled {
					dropID = id
					dropSeen = item.LastSeen
					dropEnabled = false
				}
				continue
			}
			if item.LastSeen.Before(dropSeen) {
				dropID = id
				dropSeen = item.LastSeen
				dropEnabled = item.Enabled
			}
		}
		if dropID == "" {
			break
		}
		delete(sessions, dropID)
	}
}

func cloneSession(item *session) session {
	copied := *item
	copied.Body = append([]byte(nil), item.Body...)
	copied.Headers = cloneHeader(item.Headers)
	return copied
}

func resetSessionsForTest() {
	mu.Lock()
	sessions = map[string]*session{}
	lastPingAt = time.Time{}
	lastErr = ""
	loopStartedAt = time.Time{}
	pinging = false
	ledgers = map[string]*accountLedger{}
	hostCaps = hostCapabilities{}
	lastPushedPolicy = map[string]routingPolicy{}
	lastLabelRefresh = time.Time{}
	hostCall = callHost
	keepaliveInFlight = map[string]int{}
	pingInFlight = map[string]bool{}
	settingsState = persistedSettingsV2{}
	subagentSkipped = 0
	lastSubagentAt = time.Time{}
	lastSubagentKind = ""
	lastSubagentLabel = ""
	pendingTitles = map[string]pendingTitle{}
	savedTitles = map[string]savedTitle{}
	titlesPath = ""
	titlesDirty = false
	cfg = defaultConfig()
	settingsPath = ""
	persistSettings = false
	mu.Unlock()
	titleMu.Lock()
	titleCaptures = map[string]*titleCapture{}
	titleMu.Unlock()
	resetSessionUsageForTest()
	resetDiagForTest()
	resetSessionStoreForTest()
}
