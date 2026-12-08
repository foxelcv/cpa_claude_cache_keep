package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The session list used to live only in memory, so every CPA restart (a
// deploy, a crash) dropped every checked session. The session store keeps
// it on disk: a small index with each session's state, and one gzip file
// per request body, rewritten only when that body changed. Bodies hold the
// whole conversation, so the directory is 0700 and its files 0600, request
// credentials are never written, and the name stays outside the
// claude-cache-keepalive.*.json glob the box backup copies.

const (
	defaultSessionsDir    = "claude-cache-keepalive.sessions"
	sessionsIndexFile     = "index.json"
	sessionStoreVersion   = 1
	defaultRetentionHours = 72
	// coldMargin treats a cache that is about to expire as already gone, so
	// a restart right at the edge never pays a full rewrite.
	coldMargin = 2 * time.Minute
	pruneEvery = time.Hour
)

type persistedSession struct {
	ID                 string              `json:"id"`
	AuthID             string              `json:"auth_id,omitempty"`
	AuthIndex          string              `json:"auth_index,omitempty"`
	PreviousAuthID     string              `json:"previous_auth_id,omitempty"`
	CacheRebuildAt     time.Time           `json:"cache_rebuild_at,omitempty"`
	Label              string              `json:"label,omitempty"`
	CustomLabel        bool                `json:"custom_label,omitempty"`
	AITitle            string              `json:"ai_title,omitempty"`
	Enabled            bool                `json:"enabled,omitempty"`
	Model              string              `json:"model,omitempty"`
	SourceFormat       string              `json:"source_format,omitempty"`
	ToFormat           string              `json:"to_format,omitempty"`
	Headers            map[string][]string `json:"headers,omitempty"`
	SavedAt            time.Time           `json:"saved_at"`
	LastSeen           time.Time           `json:"last_seen"`
	LastPingAt         time.Time           `json:"last_ping_at,omitempty"`
	LastPingError      string              `json:"last_ping_error,omitempty"`
	LastChatUnits      int64               `json:"last_chat_units,omitempty"`
	LastPingUnits      int64               `json:"last_ping_units,omitempty"`
	LastPingCacheRead  int64               `json:"last_ping_cache_read,omitempty"`
	LastPingCacheWrite int64               `json:"last_ping_cache_write,omitempty"`
	PingMissStreak     int                 `json:"ping_miss_streak,omitempty"`
	PingHits           int                 `json:"ping_hits,omitempty"`
	PingMisses         int                 `json:"ping_misses,omitempty"`
	PingExpensive      bool                `json:"ping_expensive,omitempty"`
	CompactOffAt       time.Time           `json:"compact_off_at,omitempty"`
	ColdAt             time.Time           `json:"cold_at,omitempty"`
	Probe              bool                `json:"probe,omitempty"`
}

type persistedSessions struct {
	Version  int                `json:"version"`
	SavedAt  time.Time          `json:"saved_at"`
	Sessions []persistedSession `json:"sessions"`
}

var (
	sessionsDir      string                // tests set this
	sessionsDirty    bool                  // guarded by mu
	sessionsLoaded   bool                  // guarded by mu
	lastSessionPrune time.Time             // guarded by mu
	sessionStoreMu   sync.Mutex            // order: sessionStoreMu, then mu
	writtenBodyVer   = map[string]uint64{} // guarded by sessionStoreMu
	bodyVerSeq       uint64                // guarded by mu
)

var sessionFileID = regexp.MustCompile(`^[0-9a-f]{16}$`)

func resolvedSessionsDir() string {
	if sessionsDir != "" {
		return sessionsDir
	}
	settings := resolvedSettingsPath()
	if settings == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(settings), defaultSessionsDir)
}

func markSessionsDirtyLocked() { sessionsDirty = true }

// nextBodyVerLocked gives a fresh body version; flush rewrites a body file
// only when its version moved.
func nextBodyVerLocked() uint64 {
	bodyVerSeq++
	return bodyVerSeq
}

func retentionLocked() time.Duration {
	if cfg.SessionRetentionHours <= 0 {
		return 0
	}
	return time.Duration(cfg.SessionRetentionHours) * time.Hour
}

// pruneExpiredLocked drops every session, checked or not, whose last real
// chat is older than the retention. Callers hold mu.
func pruneExpiredLocked(now time.Time) {
	keep := retentionLocked()
	if keep <= 0 {
		return
	}
	for id, item := range sessions {
		if item == nil || now.Sub(item.LastSeen) > keep {
			delete(sessions, id)
			sessionsDirty = true
		}
	}
}

func storableHeaders(h http.Header) map[string][]string {
	if len(h) == 0 {
		return nil
	}
	out := map[string][]string{}
	for key, values := range h {
		canon := http.CanonicalHeaderKey(key)
		if clientCredentialHeaders[canon] || hopByHopHeaders[canon] || strings.EqualFold(canon, "Cookie") {
			continue
		}
		out[canon] = append([]string(nil), values...)
	}
	return out
}

func toPersisted(item *session) persistedSession {
	return persistedSession{
		ID: item.ID, AuthID: item.AuthID, AuthIndex: item.AuthIndex,
		PreviousAuthID: item.PreviousAuthID, CacheRebuildAt: item.CacheRebuildAt,
		Label: item.Label, CustomLabel: item.CustomLabel, AITitle: item.AITitle,
		Enabled: item.Enabled, Model: item.Model, SourceFormat: item.SourceFormat, ToFormat: item.ToFormat,
		Headers: storableHeaders(item.Headers), SavedAt: item.SavedAt, LastSeen: item.LastSeen,
		LastPingAt: item.LastPingAt, LastPingError: item.LastPingError,
		LastChatUnits: item.LastChatUnits, LastPingUnits: item.LastPingUnits,
		LastPingCacheRead: item.LastPingCacheRead, LastPingCacheWrite: item.LastPingCacheWrite,
		PingMissStreak: item.PingMissStreak, PingHits: item.PingHits, PingMisses: item.PingMisses,
		PingExpensive: item.PingExpensive, CompactOffAt: item.CompactOffAt, ColdAt: item.ColdAt,
		Probe: item.Probe,
	}
}

func fromPersisted(p persistedSession, body []byte) *session {
	h := http.Header{}
	for k, v := range p.Headers {
		h[http.CanonicalHeaderKey(k)] = append([]string(nil), v...)
	}
	return &session{
		ID: p.ID, AuthID: p.AuthID, AuthIndex: p.AuthIndex,
		PreviousAuthID: p.PreviousAuthID, CacheRebuildAt: p.CacheRebuildAt,
		Label: p.Label, CustomLabel: p.CustomLabel, AITitle: p.AITitle,
		Enabled: p.Enabled, Model: p.Model, SourceFormat: p.SourceFormat, ToFormat: p.ToFormat,
		Headers: h, Body: body, SavedAt: p.SavedAt, LastSeen: p.LastSeen,
		LastPingAt: p.LastPingAt, LastPingError: p.LastPingError,
		LastChatUnits: p.LastChatUnits, LastPingUnits: p.LastPingUnits,
		LastPingCacheRead: p.LastPingCacheRead, LastPingCacheWrite: p.LastPingCacheWrite,
		PingMissStreak: p.PingMissStreak, PingHits: p.PingHits, PingMisses: p.PingMisses,
		PingExpensive: p.PingExpensive, CompactOffAt: p.CompactOffAt, ColdAt: p.ColdAt,
		Probe: p.Probe,
		Info:  inspectBody(body),
	}
}

// cacheLifetime is how long the upstream keeps this snapshot's prompt
// cache after the last hit. A 1h (or mixed) breakpoint lives an hour;
// anything else is treated as the 5-minute default.
func cacheLifetime(info bodyInfo) time.Duration {
	switch info.CacheTTL {
	case "1h", "mixed":
		return time.Hour
	default:
		return 5 * time.Minute
	}
}

// cacheLikelyExpired reports whether the last chat or keepalive is too far
// back for the cache to still be there.
func cacheLikelyExpired(item *session, now time.Time) bool {
	anchor := sessionAnchor(item.LastSeen, item.LastPingAt)
	if anchor.IsZero() {
		return true
	}
	return now.Sub(anchor) >= cacheLifetime(item.Info)-coldMargin
}

func readBodyFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(io.LimitReader(zr, 64<<20))
}

// loadSavedSessions restores the list once per process. A session the
// list already has (a request that beat the restore) is kept as is.
func loadSavedSessions(now time.Time) int {
	sessionStoreMu.Lock()
	defer sessionStoreMu.Unlock()
	mu.Lock()
	if sessionsLoaded {
		mu.Unlock()
		return 0
	}
	sessionsLoaded = true
	keep := retentionLocked()
	mu.Unlock()
	dir := resolvedSessionsDir()
	if dir == "" {
		return 0
	}
	raw, err := os.ReadFile(filepath.Join(dir, sessionsIndexFile))
	if err != nil || len(raw) == 0 {
		return 0
	}
	var state persistedSessions
	if json.Unmarshal(raw, &state) != nil || state.Version != sessionStoreVersion {
		return 0
	}
	restored := 0
	for _, p := range state.Sessions {
		if !sessionFileID.MatchString(p.ID) {
			continue
		}
		if keep > 0 && now.Sub(p.LastSeen) > keep {
			continue
		}
		body, err := readBodyFile(filepath.Join(dir, p.ID+".body.gz"))
		if err != nil || len(body) == 0 {
			continue
		}
		item := fromPersisted(p, body)
		if item.Enabled && item.ColdAt.IsZero() && cacheLikelyExpired(item, now) {
			// The cache died while CPA was down. Replaying now would
			// rewrite the whole prompt; wait for the next real turn.
			item.ColdAt = now
		}
		mu.Lock()
		if _, exists := sessions[item.ID]; !exists {
			if sessions == nil {
				sessions = map[string]*session{}
			}
			item.bodyVer = nextBodyVerLocked()
			sessions[item.ID] = item
			restoreTitleLocked(item)
			writtenBodyVer[item.ID] = item.bodyVer
			restored++
		}
		mu.Unlock()
	}
	mu.Lock()
	evictSessionsLocked(now, cfg.MaxSessions)
	sessionsDirty = true
	mu.Unlock()
	return restored
}

func writeBodyFile(path string, body []byte) error {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(body); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return writeFileAtomic(path, buf.Bytes(), 0o600)
}

// flushSessions writes the store when something changed. The ping loop
// calls it every 30 s, and shutdown calls it once. force skips the dirty
// check.
func flushSessions(force bool) {
	sessionStoreMu.Lock()
	defer sessionStoreMu.Unlock()
	now := time.Now()
	mu.Lock()
	if !sessionsLoaded {
		// Never overwrite a store we have not read yet.
		mu.Unlock()
		return
	}
	if now.Sub(lastSessionPrune) >= pruneEvery {
		lastSessionPrune = now
		pruneExpiredLocked(now)
	}
	if !sessionsDirty && !force {
		mu.Unlock()
		return
	}
	sessionsDirty = false
	state := persistedSessions{Version: sessionStoreVersion, SavedAt: now, Sessions: make([]persistedSession, 0, len(sessions))}
	type bodyJob struct {
		id   string
		ver  uint64
		body []byte
	}
	var jobs []bodyJob
	live := map[string]bool{}
	for id, item := range sessions {
		if item == nil || len(item.Body) == 0 || !sessionFileID.MatchString(id) {
			continue
		}
		live[id] = true
		state.Sessions = append(state.Sessions, toPersisted(item))
		if writtenBodyVer[id] != item.bodyVer || item.bodyVer == 0 {
			jobs = append(jobs, bodyJob{id: id, ver: item.bodyVer, body: append([]byte(nil), item.Body...)})
		}
	}
	mu.Unlock()
	dir := resolvedSessionsDir()
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		markDirty()
		return
	}
	_ = os.Chmod(dir, 0o700)
	failed := false
	for _, j := range jobs {
		if err := writeBodyFile(filepath.Join(dir, j.id+".body.gz"), j.body); err != nil {
			failed = true
			continue
		}
		writtenBodyVer[j.id] = j.ver
	}
	raw, err := json.Marshal(state)
	if err == nil {
		err = writeFileAtomic(filepath.Join(dir, sessionsIndexFile), raw, 0o600)
	}
	if err != nil || failed {
		markDirty()
	}
	// Remove bodies of sessions that are gone.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".body.gz") {
			continue
		}
		id := strings.TrimSuffix(name, ".body.gz")
		if !live[id] {
			_ = os.Remove(filepath.Join(dir, name))
			delete(writtenBodyVer, id)
		}
	}
}

func markDirty() {
	mu.Lock()
	sessionsDirty = true
	mu.Unlock()
}

// dropOrphanOwnersLocked clears the owner of sessions whose account CPA no
// longer has, so a restored session never pings a removed credential.
// known holds every auth id CPA listed. Callers hold mu.
func dropOrphanOwnersLocked(known map[string]bool) {
	if len(known) == 0 {
		return
	}
	for _, item := range sessions {
		if item == nil || item.AuthID == "" || known[item.AuthID] {
			continue
		}
		item.AuthID, item.AuthIndex = "", ""
		item.PreviousAuthID, item.CacheRebuildAt = "", time.Time{}
		sessionsDirty = true
	}
}

func resetSessionStoreForTest() {
	sessionStoreMu.Lock()
	writtenBodyVer = map[string]uint64{}
	sessionStoreMu.Unlock()
	sessionsDir = ""
	sessionsDirty = false
	sessionsLoaded = false
	lastSessionPrune = time.Time{}
	bodyVerSeq = 0
}
